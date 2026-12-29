package api_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/croutoncreations/redline/internal/api"
	"github.com/croutoncreations/redline/internal/artifacts"
	"github.com/croutoncreations/redline/internal/domain"
	"github.com/croutoncreations/redline/internal/harness"
	"github.com/croutoncreations/redline/internal/store"
)

func getRunLog(t *testing.T, serverURL, runID, stream string) (int, artifacts.Tail) {
	t.Helper()
	resp, err := http.Get(serverURL + "/v1/runs/" + url.PathEscape(runID) + "/logs?stream=" + stream)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var tail artifacts.Tail
	if err := json.NewDecoder(resp.Body).Decode(&tail); err != nil {
		t.Fatal(err)
	}
	return resp.StatusCode, tail
}

// A run's output must be readable while its harness is still writing, including
// a last line that has no newline yet.
func TestRunLogsAreReadableWhileTheRunIsActive(t *testing.T) {
	t.Parallel()
	usage := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = fmt.Fprint(w, codexPayload)
	}))
	defer usage.Close()
	db, err := store.Open(filepath.Join(t.TempDir(), "redline.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	cfg := testConfig(usage.URL)
	cfg.RunArtifactsDir = filepath.Join(t.TempDir(), "runs")
	handler := api.NewServer(cfg, db, func() time.Time { return apiNow })
	defer handler.Wait()
	server := httptest.NewServer(handler)
	defer server.Close()

	repository := t.TempDir()
	release := filepath.Join(repository, "release")
	defer func() { _ = os.WriteFile(release, nil, 0o600) }()
	postJSON[domain.ExecutionProfile](t, server.URL+"/v1/profiles", map[string]any{
		"id": "live", "provider_account_id": "codex-main", "harness_type": "command",
		"harness_command": `printf '{"n":1}\n{"n":'; printf 'live warning\n' >&2; ` +
			`while [ ! -e release ]; do sleep 0.02; done; printf '2}\n'`,
		"workspace_provider": "existing-directory", "repository": repository,
	})
	postJSON[domain.Task](t, server.URL+"/v1/tasks", map[string]any{
		"id": "live-task", "name": "Live task", "prompt": "safe prompt", "priority": 80,
		"execution_profile_id": "live", "type": "one_off",
	})
	response := postJSON[struct {
		Run *domain.Run `json:"run"`
	}](t, server.URL+"/v1/scheduler/execute", map[string]any{"provider_account_id": "codex-main"})
	if response.Run == nil {
		t.Fatal("expected admitted run")
	}
	runID := response.Run.ID

	waitForLog := func(stream, want string) {
		t.Helper()
		var status int
		var tail artifacts.Tail
		for deadline := time.Now().Add(asyncWait); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
			if status, tail = getRunLog(t, server.URL, runID, stream); status == http.StatusOK && tail.Content == want {
				return
			}
		}
		t.Fatalf("%s: status=%d content=%q, want %q", stream, status, tail.Content, want)
	}
	waitForLog("stdout", "{\"n\":1}\n{\"n\":")
	waitForLog("stderr", "live warning\n")
	run, err := db.GetRun(t.Context(), runID)
	if err != nil {
		t.Fatal(err)
	}
	if run.State != domain.RunRunning {
		t.Fatalf("state = %q, want running: the log was not read live", run.State)
	}

	if err := os.WriteFile(release, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	for deadline := time.Now().Add(asyncWait); run.State != domain.RunCompleted; time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("run did not complete: %q", run.State)
		}
		if run, err = db.GetRun(t.Context(), runID); err != nil {
			t.Fatal(err)
		}
	}
	waitForLog("stdout", "{\"n\":1}\n{\"n\":2}\n")
	waitForLog("stderr", "live warning\n")
}

// The derived path must keep the checks a recorded path gets.
func TestLiveRunLogPathStaysInsideTheArtifactRoot(t *testing.T) {
	t.Parallel()
	for name, test := range map[string]struct {
		runID  string
		status int
		setup  func(t *testing.T, root, outside string)
	}{
		"no output yet":        {"pending", http.StatusNotFound, func(*testing.T, string, string) {}},
		"run ID is not a name": {"../outside", http.StatusNotFound, func(*testing.T, string, string) {}},
		"symlink leaves root": {"linked", http.StatusForbidden, func(t *testing.T, root, outside string) {
			for _, link := range []string{"linked.stdout.jsonl", "linked.stderr.log"} {
				if err := os.Symlink(outside, filepath.Join(root, link)); err != nil {
					t.Skipf("symlinks unavailable: %v", err)
				}
			}
		}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			db, err := store.Open(filepath.Join(t.TempDir(), "redline.db"))
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			parent := t.TempDir()
			root := filepath.Join(parent, "runs")
			if err := os.Mkdir(root, 0o700); err != nil {
				t.Fatal(err)
			}
			outsideStdout, outsideStderr := harness.OutputPaths(parent, "outside")
			for _, path := range []string{outsideStdout, outsideStderr} {
				if err := os.WriteFile(path, []byte("private\n"), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			test.setup(t, root, outsideStdout)
			if err := db.CreateProfile(t.Context(), domain.ExecutionProfile{
				ID: "p", ProviderAccountID: "codex-main", HarnessType: "command", WorkspaceProvider: "existing-directory",
			}, apiNow); err != nil {
				t.Fatal(err)
			}
			if err := db.CreateTask(t.Context(), domain.Task{
				ID: "t", Name: "Task", ExecutionProfileID: "p", Type: domain.OneOff,
			}, apiNow); err != nil {
				t.Fatal(err)
			}
			if _, err := db.AdmitTask(t.Context(), test.runID, "t", "codex-main", "", apiNow); err != nil {
				t.Fatal(err)
			}
			cfg := testConfig("http://127.0.0.1:1")
			cfg.RunArtifactsDir = root
			server := httptest.NewServer(api.NewServer(cfg, db, func() time.Time { return apiNow }))
			defer server.Close()
			for _, stream := range []string{"stdout", "stderr"} {
				if status, tail := getRunLog(t, server.URL, test.runID, stream); status != test.status || tail.Content != "" {
					t.Errorf("%s: status=%d content=%q, want %d and no content", stream, status, tail.Content, test.status)
				}
			}
		})
	}
}
