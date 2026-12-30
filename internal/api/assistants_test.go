package api_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/croutoncreations/redline/internal/api"
	"github.com/croutoncreations/redline/internal/config"
	"github.com/croutoncreations/redline/internal/decision"
	"github.com/croutoncreations/redline/internal/domain"
	"github.com/croutoncreations/redline/internal/store"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type assistantFixture struct {
	t      *testing.T
	server *api.Server
	db     *store.DB
	cfg    config.Config
	now    atomic.Pointer[time.Time]
	ran    atomic.Int32
	key    string
	id     string
}

func newAssistantFixture(t *testing.T, change func(*config.Config)) *assistantFixture {
	t.Helper()
	db, err := store.Open(filepath.Join(t.TempDir(), "redline.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	f := &assistantFixture{t: t, db: db, cfg: testConfig("http://unused")}
	now := apiNow
	f.now.Store(&now)
	f.cfg.APIToken = "owner-secret"
	if change != nil {
		change(&f.cfg)
	}
	f.server = f.newServer(f.cfg)
	t.Cleanup(f.server.Wait)
	for _, body := range []string{
		`{"id":"safe","provider_account_id":"codex-main","harness_type":"codex-cli","workspace_provider":"devx","harness_args":["--sandbox","workspace-write"]}`,
		`{"id":"other","provider_account_id":"claude-main","harness_type":"claude-code","workspace_provider":"devx"}`,
		`{"id":"full","provider_account_id":"codex-main","harness_type":"codex-cli","workspace_provider":"devx","harness_args":["--sandbox","danger-full-access"]}`,
	} {
		f.want(201, "POST", "/v1/profiles", body, f.cfg.APIToken)
	}
	f.want(201, "POST", "/v1/tasks", `{"id":"owned","name":"Owner job","execution_profile_id":"full","type":"one_off","prompt":"Owner text","enabled":false}`, f.cfg.APIToken)
	f.key, f.id = f.add(`{"name":"Hermes","profiles":["safe"]}`)
	return f
}

func (f *assistantFixture) newServer(cfg config.Config) *api.Server {
	snapshot := decision.UsageSnapshot{Provider: "codex", ObservedAt: apiNow, Weekly: decision.UsageWindow{Remaining: .6, ResetsAt: apiNow.Add(48 * time.Hour)}, Source: "test", Confidence: "high"}
	return api.NewDemoServer(cfg, f.db, func() time.Time { return *f.now.Load() }, map[string]decision.UsageSnapshot{"codex-main": snapshot}, &fakeHarnessDiscoverer{},
		fakeExecutor{execute: func(context.Context, domain.Run, domain.Task, domain.ExecutionProfile) error {
			f.ran.Add(1)
			return nil
		}})
}

func (f *assistantFixture) call(method, path, body, token string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, "http://localhost"+path, strings.NewReader(body))
	if token != "" {
		r.Header.Set("Authorization", "Bearer "+token)
	}
	w := httptest.NewRecorder()
	f.server.ServeHTTP(w, r)
	return w
}

func (f *assistantFixture) want(code int, method, path, body, token string) string {
	f.t.Helper()
	w := f.call(method, path, body, token)
	if w.Code != code {
		f.t.Fatalf("%s %s %s = %d %s, want %d", method, path, body, w.Code, w.Body, code)
	}
	return w.Body.String()
}

func (f *assistantFixture) add(body string) (string, string) {
	f.t.Helper()
	var created struct {
		Token     string          `json:"token"`
		Assistant store.Assistant `json:"assistant"`
	}
	if err := json.Unmarshal([]byte(f.want(201, "POST", "/v1/assistants", body, f.cfg.APIToken)), &created); err != nil || created.Token == "" {
		f.t.Fatalf("assistant = %#v, %v", created, err)
	}
	return created.Token, created.Assistant.ID
}

const draftBody = `{"name":"Tidy docs","prompt":"Do it","execution_profile_id":"safe"}`

func TestAssistantReadsBacklogAndAddsDraftOnly(t *testing.T) {
	f := newAssistantFixture(t, nil)
	if list := f.want(200, "GET", "/v1/tasks", "", f.key); !strings.Contains(list, "Owner job") {
		t.Fatalf("backlog = %s", list)
	}
	if job := f.want(200, "GET", "/v1/tasks/owned", "", f.key); !strings.Contains(job, "Owner text") {
		t.Fatalf("job = %s", job)
	}
	if profiles := f.want(200, "GET", "/v1/profiles", "", f.key); !strings.Contains(profiles, `"safe"`) || strings.Contains(profiles, `"full"`) || strings.Contains(profiles, `"other"`) {
		t.Fatalf("profiles = %s", profiles)
	}
	var draft struct{ ID string }
	if err := json.Unmarshal([]byte(f.want(201, "POST", "/v1/tasks", draftBody, f.key)), &draft); err != nil {
		t.Fatal(err)
	}
	task, err := f.db.GetTask(context.Background(), draft.ID)
	if err != nil || task.Enabled || task.State != domain.Disabled || task.Name != "[Hermes] Tidy docs" || task.Type != domain.OneOff || task.Asap {
		t.Fatalf("draft = %#v, %v", task, err)
	}
	// Only the owner can approve it, and then it is an ordinary queued job.
	f.want(403, "POST", "/v1/tasks/"+draft.ID+"/enable", "", f.key)
	f.want(200, "POST", "/v1/tasks/"+draft.ID+"/enable", "", f.cfg.APIToken)
	if task, _ = f.db.GetTask(context.Background(), draft.ID); !task.Enabled || task.State != domain.Queued {
		t.Fatalf("approved = %#v", task)
	}
	f.want(403, "PATCH", "/v1/tasks/"+draft.ID, `{"prompt":"changed after approval"}`, f.key)
	f.want(403, "DELETE", "/v1/tasks/"+draft.ID, "", f.key)
	if f.ran.Load() != 0 {
		t.Fatal("an assistant started a run")
	}
}

// Reads the routes from the source, so a route added later is covered too.
func TestAssistantIsRefusedEveryOtherRoute(t *testing.T) {
	f := newAssistantFixture(t, nil)
	source, err := os.ReadFile("server.go")
	if err != nil {
		t.Fatal(err)
	}
	allowed := map[string]bool{
		"GET /v1/tasks": true, "GET /v1/tasks/{task}": true, "POST /v1/tasks": true,
		"GET /v1/runs": true, "GET /v1/runs/{run}": true, "GET /v1/profiles": true,
	}
	// The pairing page and the redeem call need no key from anybody.
	public := map[string]bool{"GET /pair": true, "POST /v1/pairing/redeem": true}
	routes := regexp.MustCompile(`mux\.HandleFunc\("([A-Z]+) ([^"]+)"`).FindAllStringSubmatch(string(source), -1)
	if len(routes) < 100 {
		t.Fatalf("found only %d routes", len(routes))
	}
	checked := 0
	for _, route := range routes {
		name := route[1] + " " + route[2]
		if allowed[name] || public[name] {
			continue
		}
		path := strings.ReplaceAll(route[2], "{$}", "")
		path = regexp.MustCompile(`\{[a-z]+\}`).ReplaceAllString(path, "owned")
		want := 403
		if name == "GET /v1/runs/completions" {
			want = 404 // read as a run with the ID "completions", which does not exist
		}
		if w := f.call(route[1], path, "{}", f.key); w.Code != want {
			t.Errorf("%s = %d %s", name, w.Code, w.Body)
		}
		checked++
	}
	if checked < 90 {
		t.Fatalf("checked only %d routes", checked)
	}
	for _, request := range [][2]string{
		{"PUT", "/v1/tasks/owned"}, {"POST", "/v1/tasks/owned"}, {"DELETE", "/v1/runs/x"}, {"PATCH", "/v1/profiles"},
		{"GET", "/v1/devices"}, {"GET", "//v1/devices"}, {"GET", "/v1/tasks/../devices"}, {"GET", "/v1/tasks/%2e%2e/devices"},
		{"GET", "/v1/tasks/..%2fdevices"}, {"GET", "/V1/devices"}, {"HEAD", "/v1/devices"}, {"GET", "/v1/runs/x/logs"},
	} {
		if w := f.call(request[0], request[1], "{}", f.key); w.Code < 300 || strings.Contains(w.Body.String(), "last_used_at") {
			t.Errorf("%v = %d %s", request, w.Code, w.Body)
		}
	}
	// Neither a method-override header nor an owner key in the query helps.
	r := httptest.NewRequest("GET", "http://localhost/v1/devices?access_token="+f.cfg.APIToken, nil)
	r.Header.Set("Authorization", "Bearer "+f.key)
	r.Header.Set("X-HTTP-Method-Override", "DELETE")
	w := httptest.NewRecorder()
	f.server.ServeHTTP(w, r)
	if w.Code != 403 {
		t.Errorf("query credential = %d %s", w.Code, w.Body)
	}
}

func TestAssistantDraftRefusesEverythingExtra(t *testing.T) {
	f := newAssistantFixture(t, nil)
	for _, extra := range []string{
		`"enabled":true`, `"Enabled":true`, `"state":"queued"`, `"id":"owned"`, `"prompt_file":"/data/api-token"`, `"runtime_job_id":"x"`,
		`"type":"recurring"`, `"asap":true`, `"shared":true`, `"priority":999`, `"dispatch_tier":"firesale"`, `"allowed_profile_ids":["full"]`,
	} {
		f.want(400, "POST", "/v1/tasks", strings.TrimSuffix(draftBody, "}")+","+extra+"}", f.key)
	}
	for _, profile := range []string{"full", "other", "missing", "", "SAFE", "safe "} {
		f.want(403, "POST", "/v1/tasks", fmt.Sprintf(`{"name":"x","prompt":"x","execution_profile_id":%q}`, profile), f.key)
	}
	f.want(400, "POST", "/v1/tasks", `{"name":" ","prompt":"x","execution_profile_id":"safe"}`, f.key)
	f.want(400, "POST", "/v1/tasks", `{"name":"x","prompt":" ","execution_profile_id":"safe"}`, f.key)
	f.want(400, "POST", "/v1/tasks", fmt.Sprintf(`{"name":"x","prompt":%q,"execution_profile_id":"safe"}`, strings.Repeat("a", 65*1024)), f.key)
	tasks, err := f.db.ListTasks(context.Background())
	if err != nil || len(tasks) != 1 {
		t.Fatalf("refused requests left %d jobs, %v", len(tasks), err)
	}
	// A profile the owner opens up after creating the key is refused as well.
	f.want(200, "PATCH", "/v1/profiles/safe", `{"harness_args":["--dangerously-bypass-approvals-and-sandbox"]}`, f.cfg.APIToken)
	f.want(403, "POST", "/v1/tasks", draftBody, f.key)
	f.want(400, "POST", "/v1/assistants", `{"name":"x","profiles":["full"]}`, f.cfg.APIToken)
	f.want(400, "POST", "/v1/assistants", `{"name":"x","profiles":[]}`, f.cfg.APIToken)
}

func TestAssistantSharingStaysInsideItsProfiles(t *testing.T) {
	f := newAssistantFixture(t, func(cfg *config.Config) { cfg.SharedProfiles = []string{"safe", "other"} })
	both, _ := f.add(`{"name":"Both","profiles":["safe","other"]}`)
	for key, want := range map[string]int{f.key: 0, both: 2} {
		var draft struct{ ID string }
		if err := json.Unmarshal([]byte(f.want(201, "POST", "/v1/tasks", draftBody, key)), &draft); err != nil {
			t.Fatal(err)
		}
		task, err := f.db.GetTask(context.Background(), draft.ID)
		if err != nil || len(task.AllowedProfileIDs) != want {
			t.Errorf("shared with %v, want %d profiles, %v", task.AllowedProfileIDs, want, err)
		}
	}
}

func TestAssistantDraftLimitHoldsUnderParallelRequests(t *testing.T) {
	f := newAssistantFixture(t, nil)
	var created, limited atomic.Int32
	var group sync.WaitGroup
	for range 40 {
		group.Go(func() {
			switch w := f.call("POST", "/v1/tasks", draftBody, f.key); w.Code {
			case 201:
				created.Add(1)
			case 429:
				limited.Add(1)
			default:
				t.Errorf("draft = %d %s", w.Code, w.Body)
			}
		})
	}
	group.Wait()
	if created.Load() != 20 || limited.Load() != 20 {
		t.Fatalf("created %d, limited %d", created.Load(), limited.Load())
	}
	later := apiNow.Add(25 * time.Hour)
	f.now.Store(&later)
	f.want(201, "POST", "/v1/tasks", draftBody, f.key)
}

func TestAssistantKeyEnds(t *testing.T) {
	f := newAssistantFixture(t, nil)
	r := httptest.NewRequest("GET", "http://localhost/v1/tasks", nil)
	r.AddCookie(&http.Cookie{Name: "redline_api_session", Value: f.key})
	w := httptest.NewRecorder()
	f.server.ServeHTTP(w, r)
	if w.Code != 401 {
		t.Fatalf("key as cookie = %d", w.Code)
	}
	if list := f.want(200, "GET", "/v1/assistants", "", f.cfg.APIToken); !strings.Contains(list, "Hermes") || strings.Contains(list, f.key) || strings.Contains(list, "hash") {
		t.Fatalf("list = %s", list)
	}
	if devices := f.want(200, "GET", "/v1/devices", "", f.cfg.APIToken); strings.Contains(devices, "Hermes") {
		t.Fatalf("assistant is listed as a device: %s", devices)
	}
	rotated := f.cfg
	rotated.APIToken = "new-owner-secret"
	other := f.newServer(rotated)
	defer other.Wait()
	r = httptest.NewRequest("GET", "http://localhost/v1/tasks", nil)
	r.Header.Set("Authorization", "Bearer "+f.key)
	w = httptest.NewRecorder()
	other.ServeHTTP(w, r)
	if w.Code != 401 {
		t.Fatalf("after owner key rotation = %d", w.Code)
	}
	f.want(204, "DELETE", "/v1/assistants/"+f.id, "", f.cfg.APIToken)
	f.want(401, "GET", "/v1/tasks", "", f.key)
	f.want(401, "POST", "/mcp", "{}", f.key)
	f.want(404, "DELETE", "/v1/assistants/missing", "", f.cfg.APIToken)
}

type bearerTransport string

func (b bearerTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header.Set("Authorization", "Bearer "+string(b))
	return http.DefaultTransport.RoundTrip(r)
}

func TestAssistantUsesMCPOverHTTP(t *testing.T) {
	f := newAssistantFixture(t, nil)
	listener := httptest.NewServer(f.server)
	defer listener.Close()
	ctx := context.Background()
	connect := func(key string) (*mcp.ClientSession, error) {
		return mcp.NewClient(&mcp.Implementation{Name: "test", Version: "1"}, nil).Connect(ctx, &mcp.StreamableClientTransport{
			Endpoint: listener.URL + "/mcp", HTTPClient: &http.Client{Transport: bearerTransport(key)}, DisableStandaloneSSE: true,
		}, nil)
	}
	if session, err := connect("wrong"); err == nil {
		session.Close()
		t.Fatal("connected with a wrong key")
	}
	session, err := connect(f.key)
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()
	tools, err := session.ListTools(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	names := map[string]bool{}
	for _, tool := range tools.Tools {
		names[tool.Name] = true
	}
	if len(names) != 6 {
		t.Fatalf("tools = %v", names)
	}
	call := func(name string, args map[string]any) (string, bool) {
		t.Helper()
		result, err := session.CallTool(ctx, &mcp.CallToolParams{Name: name, Arguments: args})
		if err != nil {
			return err.Error(), true
		}
		encoded, _ := json.Marshal(result)
		return string(encoded), result.IsError
	}
	for name, args := range map[string]map[string]any{
		"redline_backlog": {}, "redline_job": {"id": "owned"}, "redline_runs": {}, "redline_profiles": {},
	} {
		if out, bad := call(name, args); bad {
			t.Errorf("%s = %s", name, out)
		}
	}
	if out, bad := call("redline_backlog", nil); bad || !strings.Contains(out, "Owner job") {
		t.Errorf("backlog = %s", out)
	}
	if out, bad := call("redline_add_draft", map[string]any{"name": "From MCP", "prompt": "Do it", "execution_profile_id": "safe"}); bad || !strings.Contains(out, "[Hermes] From MCP") {
		t.Errorf("draft = %s", out)
	}
	if out, bad := call("redline_add_draft", map[string]any{"name": "x", "prompt": "x", "execution_profile_id": "full"}); !bad {
		t.Errorf("full profile accepted: %s", out)
	}
	for _, id := range []string{"../devices", "..", "../../v1/assistants", "owned/enable"} {
		if out, bad := call("redline_job", map[string]any{"id": id}); !bad {
			t.Errorf("job %q = %s", id, out)
		}
	}
	for _, name := range []string{"redline_task_control", "redline_scheduler_dispatch", "redline_task_create"} {
		if out, bad := call(name, map[string]any{"id": "owned", "control": "enable"}); !bad {
			t.Errorf("%s = %s", name, out)
		}
	}
	f.want(204, "DELETE", "/v1/assistants/"+f.id, "", f.cfg.APIToken)
	if out, bad := call("redline_backlog", nil); !bad {
		t.Errorf("revoked key still works: %s", out)
	}
}
