package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/croutoncreations/redline/internal/config"
	"github.com/croutoncreations/redline/internal/decision"
	"github.com/croutoncreations/redline/internal/domain"
	"github.com/croutoncreations/redline/internal/store"
	"github.com/croutoncreations/redline/internal/usage"
)

var sharedNow = time.Date(2026, 9, 10, 12, 0, 0, 0, time.UTC)

// sharedUsage serves one reading per provider type.
type sharedUsage map[string]decision.UsageSnapshot

func (u sharedUsage) Name() string { return "native" }
func (u sharedUsage) Fetch(_ context.Context, provider config.Provider) (decision.UsageSnapshot, []byte, error) {
	snapshot, ok := u[provider.Provider]
	if !ok {
		return snapshot, nil, errors.New("no reading")
	}
	return snapshot, nil, nil
}

// sharedRuns records which profile each job started with. Runs never finish,
// so the account stays busy.
type sharedRuns struct {
	mu      sync.Mutex
	started map[string]string
}

func (r *sharedRuns) Execute(_ context.Context, _ domain.Run, task domain.Task, profile domain.ExecutionProfile) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.started[task.ID] = profile.ID
	return nil
}

type sharedFixture struct {
	*Server
	db    *store.DB
	usage sharedUsage
	runs  *sharedRuns
}

// reading leaves a quarter of the week to go, so an account with 65% left has
// 40 points spare.
func reading(provider string, weekly, short float64) decision.UsageSnapshot {
	return decision.UsageSnapshot{
		Provider: provider, Account: provider + "-main", Source: "native", Confidence: "high", ObservedAt: sharedNow,
		Weekly: decision.UsageWindow{Remaining: weekly, ResetsAt: sharedNow.Add(42 * time.Hour)},
		Short:  &decision.UsageWindow{Remaining: short, ResetsAt: sharedNow.Add(2 * time.Hour)},
	}
}

func newSharedFixture(t *testing.T, shared bool, claude, codex decision.UsageSnapshot) sharedFixture {
	t.Helper()
	db, err := store.Open(filepath.Join(t.TempDir(), "redline.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	cfg := config.Config{
		ActivePolicy: "standard", MaxSnapshotAge: "15m",
		Providers: map[string]config.Provider{
			"claude-main": {Provider: "claude", UsageSource: "native", WindowWeeklyCost: .08},
			"codex-main":  {Provider: "codex", UsageSource: "native", WindowWeeklyCost: .08},
		},
		Policies: map[string]config.Policy{"standard": {
			TriggerMargin: .02, RollingReserve: .25,
			PaceThresholds: []config.PaceThreshold{{TimeRemaining: "72h", MinWeeklyRemaining: .5}},
		}},
	}
	if shared {
		cfg.SharedProfiles = []string{"claude-worktree", "codex-full"}
	}
	runs := &sharedRuns{started: map[string]string{}}
	s := NewServerWithDependencies(cfg, db, func() time.Time { return sharedNow }, runs, nil)
	readings := sharedUsage{"claude": claude, "codex": codex}
	s.usageSources = usage.NewManager(readings, readings, s.now)
	for _, profile := range []domain.ExecutionProfile{
		{ID: "claude-worktree", ProviderAccountID: "claude-main", HarnessType: "claude-code", WorkspaceProvider: "git-worktree", BaseBranch: "main"},
		{ID: "codex-full", ProviderAccountID: "codex-main", HarnessType: "codex-cli", WorkspaceProvider: "git-worktree", BaseBranch: "main"},
	} {
		if err := db.CreateProfile(t.Context(), profile, sharedNow); err != nil {
			t.Fatal(err)
		}
	}
	for _, snapshot := range readings {
		if err := db.SaveSnapshot(t.Context(), snapshot, nil); err != nil {
			t.Fatal(err)
		}
	}
	return sharedFixture{Server: s, db: db, usage: readings, runs: runs}
}

// request calls a handler as a local client and decodes the reply.
func (f sharedFixture) request(t *testing.T, method, path, body string, want int, into any) string {
	t.Helper()
	server := httptest.NewServer(f.Server)
	defer server.Close()
	request, err := http.NewRequest(method, server.URL+path, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("Content-Type", "application/json")
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	var raw json.RawMessage
	_ = json.NewDecoder(response.Body).Decode(&raw)
	if response.StatusCode != want {
		t.Fatalf("%s %s = %d %s, want %d", method, path, response.StatusCode, raw, want)
	}
	if into != nil {
		if err := json.Unmarshal(raw, into); err != nil {
			t.Fatal(err)
		}
	}
	return string(raw)
}

func (f sharedFixture) add(t *testing.T, id, profile, extra string) domain.Task {
	t.Helper()
	var task domain.Task
	f.request(t, http.MethodPost, "/v1/tasks",
		`{"id":"`+id+`","name":"`+id+`","prompt":"go","type":"one_off","priority":50,"execution_profile_id":"`+profile+`"`+extra+`}`,
		http.StatusCreated, &task)
	return task
}

func (f sharedFixture) check(t *testing.T, account string) {
	t.Helper()
	if err := f.dispatchAutomatic(t.Context(), account); err != nil {
		t.Fatal(err)
	}
	f.workers.Wait()
}

func (f sharedFixture) wantRuns(t *testing.T, want map[string]string) {
	t.Helper()
	f.runs.mu.Lock()
	defer f.runs.mu.Unlock()
	if len(f.runs.started) != len(want) {
		t.Fatalf("started %v, want %v", f.runs.started, want)
	}
	for task, profile := range want {
		if f.runs.started[task] != profile {
			t.Fatalf("started %v, want %v", f.runs.started, want)
		}
	}
}

// reason is the selection reason in an account's newest decision.
func (f sharedFixture) reason(t *testing.T, account string) string {
	t.Helper()
	decisions, err := f.db.ListSchedulerDecisions(t.Context(), account, 1)
	if err != nil || len(decisions) != 1 {
		t.Fatalf("decisions = %v, %v", decisions, err)
	}
	var recorded schedulerResponse
	if err := json.Unmarshal(decisions[0].DecisionJSON, &recorded); err != nil {
		t.Fatal(err)
	}
	return recorded.Result.TaskSelectionReason
}

func TestSharingOffKeepsJobsWithTheirAccount(t *testing.T) {
	f := newSharedFixture(t, false, reading("claude", .65, .8), reading("codex", .60, .8))
	if task := f.add(t, "job", "codex-full", ""); task.AllowedProfileIDs != nil {
		t.Fatalf("shared without the setting: %+v", task)
	}
	f.request(t, http.MethodPost, "/v1/tasks", `{"name":"x","prompt":"go","type":"one_off","execution_profile_id":"codex-full","shared":true}`,
		http.StatusBadRequest, nil)
	f.check(t, "claude-main")
	f.wantRuns(t, map[string]string{})
	f.check(t, "codex-main")
	f.wantRuns(t, map[string]string{"job": "codex-full"})
	if got := f.reason(t, "codex-main"); got != defaultSelectionReason {
		t.Fatalf("reason = %q", got)
	}
}

func TestSharedJobsAreTheDefaultAndCanBeKeptToOneAI(t *testing.T) {
	f := newSharedFixture(t, true, reading("claude", .65, .8), reading("codex", .60, .8))
	if got := f.add(t, "either", "codex-full", "").AllowedProfileIDs; !slices.Equal(got, []string{"codex-full", "claude-worktree"}) {
		t.Fatalf("allowed = %v", got)
	}
	if got := f.add(t, "only", "codex-full", `,"shared":false`).AllowedProfileIDs; got != nil {
		t.Fatalf("allowed = %v", got)
	}
	var task domain.Task
	f.request(t, http.MethodPatch, "/v1/tasks/either", `{"priority":60}`, http.StatusOK, &task)
	if len(task.AllowedProfileIDs) != 2 {
		t.Fatalf("an unrelated edit changed sharing: %+v", task)
	}
	task = domain.Task{}
	f.request(t, http.MethodPatch, "/v1/tasks/either", `{"execution_profile_id":"claude-worktree"}`, http.StatusOK, &task)
	if !slices.Equal(task.AllowedProfileIDs, []string{"claude-worktree", "codex-full"}) {
		t.Fatalf("changing first choice: %+v", task)
	}
	task = domain.Task{}
	f.request(t, http.MethodPatch, "/v1/tasks/either", `{"shared":false}`, http.StatusOK, &task)
	if task.AllowedProfileIDs != nil {
		t.Fatalf("still shared: %+v", task)
	}
	f.request(t, http.MethodPatch, "/v1/tasks/either", `{"shared":true}`, http.StatusOK, nil)

	var dashboard struct {
		SharedProfiles []string        `json:"shared_profiles"`
		Tasks          []dashboardTask `json:"tasks"`
	}
	f.request(t, http.MethodGet, "/v1/dashboard", "", http.StatusOK, &dashboard)
	if len(dashboard.SharedProfiles) != 2 || len(dashboard.Tasks) != 2 {
		t.Fatalf("dashboard = %+v", dashboard)
	}
	for _, item := range dashboard.Tasks {
		if want := map[string]int{"either": 2, "only": 0}[item.ID]; len(item.SharedAccountIDs) != want {
			t.Fatalf("%s: accounts = %v", item.ID, item.SharedAccountIDs)
		}
	}
	for account, want := range map[string]int{"claude-main": 1, "codex-main": 2} {
		var queue candidatesResponse
		f.request(t, http.MethodGet, "/v1/providers/"+account+"/candidates", "", http.StatusOK, &queue)
		if len(queue.Candidates) != want || !queue.Candidates[0].Shared {
			t.Fatalf("%s queue = %+v", account, queue.Candidates)
		}
	}
}

// Turning the setting off returns shared jobs to their first choice.
func TestRemovingTheSettingStopsSharing(t *testing.T) {
	f := newSharedFixture(t, true, reading("claude", .65, .8), reading("codex", .60, .8))
	f.add(t, "job", "codex-full", "")
	f.config.SharedProfiles = nil
	f.check(t, "claude-main")
	f.wantRuns(t, map[string]string{})
	f.check(t, "codex-main")
	f.wantRuns(t, map[string]string{"job": "codex-full"})
}

func TestSharedJobTieBreak(t *testing.T) {
	for _, tc := range []struct {
		name          string
		claude, codex decision.UsageSnapshot
		first         string
		winner        string
		reason        string
	}{
		{"more to spare", reading("claude", .65, .8), reading("codex", .60, .9), "codex-full",
			"claude-worktree", "Claude took this: 40 points spare, ChatGPT had 35"},
		{"more to spare, checked second", reading("claude", .60, .9), reading("codex", .65, .8), "claude-worktree",
			"codex-full", "ChatGPT took this: 40 points spare, Claude had 35"},
		{"level, more 5-hour window", reading("claude", .65, .6), reading("codex", .65, .8), "claude-worktree",
			"codex-full", "ChatGPT took this: level with Claude on 40 points spare, but 80% of its 5-hour window left against 60%"},
		{"level on both", reading("claude", .65, .8), reading("codex", .65, .8), "codex-full",
			"codex-full", "ChatGPT took this: level with Claude on 40 points spare, and it is the job's first choice"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newSharedFixture(t, true, tc.claude, tc.codex)
			f.add(t, "job", tc.first, "")
			f.check(t, "claude-main")
			f.check(t, "codex-main")
			f.wantRuns(t, map[string]string{"job": tc.winner})
			account := map[string]string{"claude-worktree": "claude-main", "codex-full": "codex-main"}[tc.winner]
			if account == "claude-main" {
				// ChatGPT's own check afterwards has nothing to take.
				if got := f.reason(t, "codex-main"); got != "no queued tasks are eligible" {
					t.Fatalf("other account's reason = %q", got)
				}
			} else if got := f.reason(t, "claude-main"); !strings.HasPrefix(got, "left for ChatGPT: ") {
				t.Fatalf("other account's reason = %q", got)
			}
			if got := f.reason(t, account); got != tc.reason {
				t.Fatalf("reason = %q, want %q", got, tc.reason)
			}
			runs, err := f.db.ListRuns(t.Context(), 5)
			if err != nil || len(runs) != 1 || runs[0].ExecutionProfileID != tc.winner || runs[0].ProviderAccountID != account {
				t.Fatalf("runs = %+v, %v", runs, err)
			}
			attempts, err := f.db.ListDispatchAttempts(t.Context(), account, 1)
			if err != nil || len(attempts) != 1 || attempts[0].Reason != tc.reason {
				t.Fatalf("attempts = %+v, %v", attempts, err)
			}
		})
	}
}

// With two shared jobs the account without first call takes the second.
func TestTwoSharedJobsUseBothAccounts(t *testing.T) {
	f := newSharedFixture(t, true, reading("claude", .60, .8), reading("codex", .65, .8))
	f.add(t, "one", "claude-worktree", `,"dispatch_tier":"behind"`)
	f.add(t, "two", "claude-worktree", "")
	f.check(t, "claude-main")
	f.wantRuns(t, map[string]string{"two": "claude-worktree"})
	f.check(t, "codex-main")
	f.wantRuns(t, map[string]string{"one": "codex-full", "two": "claude-worktree"})
}

// The account with first call never turns up, so the other takes the job at
// its next check rather than leaving it for ever.
func TestSharedJobIsNotLeftTwice(t *testing.T) {
	f := newSharedFixture(t, true, reading("claude", .60, .8), reading("codex", .65, .8))
	f.add(t, "job", "claude-worktree", "")
	f.check(t, "claude-main")
	f.wantRuns(t, map[string]string{})
	f.check(t, "claude-main")
	f.wantRuns(t, map[string]string{"job": "claude-worktree"})
	if got := f.reason(t, "claude-main"); got != "Claude took this: ChatGPT had first call but had not started it by the next check" {
		t.Fatalf("reason = %q", got)
	}
}

// ChatGPT has more to spare in every case, but cannot start the job now.
func TestAccountsThatCannotStartDoNotCount(t *testing.T) {
	stale := reading("codex", .65, .8)
	stale.ObservedAt = sharedNow.Add(-16 * time.Minute)
	for _, tc := range []struct {
		name    string
		codex   decision.UsageSnapshot
		prepare func(*testing.T, sharedFixture)
	}{
		{"paused", reading("codex", .65, .8), func(t *testing.T, f sharedFixture) {
			if err := f.db.SetProviderPaused(t.Context(), "codex-main", true); err != nil {
				t.Fatal(err)
			}
		}},
		{"stale", stale, func(*testing.T, sharedFixture) {}},
		{"held by its reserve", reading("codex", .65, .2), func(*testing.T, sharedFixture) {}},
		{"busy", reading("codex", .65, .8), func(t *testing.T, f sharedFixture) {
			f.add(t, "running", "codex-full", `,"shared":false`)
			if _, err := f.db.AdmitTask(t.Context(), "run", "running", "codex-main", "", sharedNow); err != nil {
				t.Fatal(err)
			}
		}},
		{"about to be busy with its own job", reading("codex", .65, .8), func(t *testing.T, f sharedFixture) {
			f.add(t, "own", "codex-full", `,"shared":false`)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newSharedFixture(t, true, reading("claude", .60, .8), tc.codex)
			tc.prepare(t, f)
			f.add(t, "job", "codex-full", "")
			f.check(t, "claude-main")
			f.wantRuns(t, map[string]string{"job": "claude-worktree"})
			if got := f.reason(t, "claude-main"); got != defaultSelectionReason {
				t.Fatalf("reason = %q", got)
			}
		})
	}
}

func TestRunNowUsesTheFirstChoice(t *testing.T) {
	f := newSharedFixture(t, true, reading("claude", .65, .8), reading("codex", .60, .8))
	f.add(t, "job", "codex-full", "")
	f.request(t, http.MethodPost, "/v1/tasks/job/dispatch", "", http.StatusAccepted, nil)
	f.workers.Wait()
	f.wantRuns(t, map[string]string{"job": "codex-full"})
}

// Profiles that work in different places are never shared.
func TestMismatchedProfilesAreNotShared(t *testing.T) {
	f := newSharedFixture(t, true, reading("claude", .65, .8), reading("codex", .60, .8))
	profile, err := f.db.GetProfile(t.Context(), "codex-full")
	if err != nil {
		t.Fatal(err)
	}
	profile.BaseBranch = "develop"
	if err := f.db.UpdateProfile(t.Context(), profile); err != nil {
		t.Fatal(err)
	}
	if got := f.add(t, "job", "codex-full", "").AllowedProfileIDs; got != nil {
		t.Fatalf("allowed = %v", got)
	}
	reply := f.request(t, http.MethodPatch, "/v1/tasks/job", `{"shared":true}`, http.StatusBadRequest, nil)
	if !strings.Contains(reply, "base branch must be the same") {
		t.Fatalf("reply = %s", reply)
	}
}
