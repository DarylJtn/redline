package store_test

import (
	"database/sql"
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/croutoncreations/redline/internal/domain"
	"github.com/croutoncreations/redline/internal/store"
)

var sharingNow = time.Date(2026, 9, 10, 12, 0, 0, 0, time.UTC)

func sharingProfile(id, account, harness string) domain.ExecutionProfile {
	return domain.ExecutionProfile{ID: id, ProviderAccountID: account, HarnessType: harness,
		WorkspaceProvider: "git-worktree", Repository: "/srv/work", BaseBranch: "main"}
}

func openSharingDB(t *testing.T) *store.DB {
	t.Helper()
	db := openTaskDB(t)
	for _, profile := range []domain.ExecutionProfile{
		sharingProfile("claude", "claude-main", "claude-code"),
		sharingProfile("codex", "codex-main", "codex-cli"),
	} {
		if err := db.CreateProfile(t.Context(), profile, sharingNow); err != nil {
			t.Fatal(err)
		}
	}
	return db
}

func addSharingTask(t *testing.T, db *store.DB, id string, allowed ...string) {
	t.Helper()
	if err := db.CreateTask(t.Context(), domain.Task{ID: id, Name: id, Prompt: "go", Type: domain.OneOff,
		ExecutionProfileID: "claude", AllowedProfileIDs: allowed}, sharingNow); err != nil {
		t.Fatal(err)
	}
}

func candidateIDs(t *testing.T, db *store.DB, account string) []string {
	t.Helper()
	tasks, err := db.DispatchCandidates(t.Context(), account)
	if err != nil {
		t.Fatal(err)
	}
	ids := make([]string, 0, len(tasks))
	for _, task := range tasks {
		ids = append(ids, task.ID)
	}
	return ids
}

func TestSharedTasksAreCandidatesForBothAccounts(t *testing.T) {
	db := openSharingDB(t)
	addSharingTask(t, db, "own")
	addSharingTask(t, db, "shared", "codex", "claude")
	if got := candidateIDs(t, db, "claude-main"); !slices.Equal(got, []string{"own", "shared"}) {
		t.Fatalf("claude = %v", got)
	}
	if got := candidateIDs(t, db, "codex-main"); !slices.Equal(got, []string{"shared"}) {
		t.Fatalf("codex = %v", got)
	}
	task, err := db.GetTask(t.Context(), "shared")
	if err != nil || !slices.Equal(task.AllowedProfileIDs, []string{"claude", "codex"}) {
		t.Fatalf("task = %+v, %v", task, err)
	}
}

func TestOnlyOneAccountClaimsASharedTask(t *testing.T) {
	db := openSharingDB(t)
	addSharingTask(t, db, "shared", "claude", "codex")
	addSharingTask(t, db, "own")
	accounts := map[string]string{"claude": "claude-main", "codex": "codex-main"}
	results := map[string]error{}
	var mu sync.Mutex
	var group sync.WaitGroup
	for profile, account := range accounts {
		group.Add(1)
		go func() {
			defer group.Done()
			_, err := db.AdmitTaskWithLimits(t.Context(), "run-"+profile, "shared", account, "", nil,
				store.AdmissionLimits{Provider: 1, ExecutionProfileID: profile}, sharingNow)
			mu.Lock()
			defer mu.Unlock()
			results[profile] = err
		}()
	}
	group.Wait()
	winner, loser := "claude", "codex"
	if results["claude"] != nil {
		winner, loser = loser, winner
	}
	if results[winner] != nil || !errors.Is(results[loser], store.ErrTaskClaimed) || !errors.Is(results[loser], store.ErrConflict) {
		t.Fatalf("results = %v", results)
	}
	runs, err := db.ListRuns(t.Context(), 5)
	if err != nil || len(runs) != 1 || runs[0].ExecutionProfileID != winner || runs[0].ProviderAccountID != accounts[winner] {
		t.Fatalf("runs = %+v, %v", runs, err)
	}
	// A profile the task was never opened to is refused.
	if _, err := db.AdmitTaskWithLimits(t.Context(), "run-own", "own", "codex-main", "", nil,
		store.AdmissionLimits{Provider: 5, ExecutionProfileID: "codex"}, sharingNow); !errors.Is(err, store.ErrTaskClaimed) {
		t.Fatalf("err = %v", err)
	}
}

func TestSharedProfilesMustMatch(t *testing.T) {
	db := openSharingDB(t)
	addSharingTask(t, db, "shared", "claude", "codex")
	for name, change := range map[string]func(*domain.ExecutionProfile){
		"repository":         func(p *domain.ExecutionProfile) { p.Repository = "/srv/other" },
		"base branch":        func(p *domain.ExecutionProfile) { p.BaseBranch = "develop" },
		"workspace provider": func(p *domain.ExecutionProfile) { p.WorkspaceProvider = "devx" },
		"workspace args":     func(p *domain.ExecutionProfile) { p.WorkspaceArgs = []string{"--x"} },
		"require-clean":      func(p *domain.ExecutionProfile) { p.RequireClean = true },
		"cleanup policy":     func(p *domain.ExecutionProfile) { p.CleanupPolicy = "always" },
		"prepare command":    func(p *domain.ExecutionProfile) { p.PrepareCommand = "x" },
		"finalize command":   func(p *domain.ExecutionProfile) { p.FinalizeCommand = "x" },
		"remote":             func(p *domain.ExecutionProfile) { p.HarnessType = "hermes" },
	} {
		profile := sharingProfile("codex", "codex-main", "codex-cli")
		change(&profile)
		if err := db.UpdateProfile(t.Context(), profile); !errors.Is(err, store.ErrConflict) || !strings.Contains(err.Error(), name) {
			t.Errorf("edit %s: err = %v", name, err)
		}
		profile.ID = "other " + name
		if err := db.CreateProfile(t.Context(), profile, sharingNow); err != nil {
			t.Fatal(err)
		}
		err := db.CreateTask(t.Context(), domain.Task{ID: "bad", Name: "bad", Type: domain.OneOff,
			ExecutionProfileID: "claude", AllowedProfileIDs: []string{"claude", profile.ID}}, sharingNow)
		if !errors.Is(err, store.ErrConflict) || !strings.Contains(err.Error(), name) {
			t.Errorf("share %s: err = %v", name, err)
		}
	}
	// The model may differ, and a job kept to one AI frees the profile.
	profile := sharingProfile("codex", "codex-main", "codex-cli")
	profile.Model = "another"
	if err := db.UpdateProfile(t.Context(), profile); err != nil {
		t.Fatal(err)
	}
	if err := db.DeleteProfile(t.Context(), "codex"); !errors.Is(err, store.ErrConflict) {
		t.Fatalf("delete a shared profile: %v", err)
	}
	task, err := db.GetTask(t.Context(), "shared")
	if err != nil {
		t.Fatal(err)
	}
	task.AllowedProfileIDs = nil
	if err := db.UpdateTask(t.Context(), task, sharingNow); err != nil {
		t.Fatal(err)
	}
	if err := db.DeleteProfile(t.Context(), "codex"); err != nil {
		t.Fatal(err)
	}
}

func TestSharedRunUsageBelongsToTheProfileThatRan(t *testing.T) {
	db := openSharingDB(t)
	addSharingTask(t, db, "shared", "claude", "codex")
	if _, err := db.AdmitTaskWithLimits(t.Context(), "run", "shared", "codex-main", "", nil,
		store.AdmissionLimits{ExecutionProfileID: "codex"}, sharingNow); err != nil {
		t.Fatal(err)
	}
	if err := db.CompleteRun(t.Context(), "run", domain.RunCompletion{State: domain.RunCompleted}, sharingNow); err != nil {
		t.Fatal(err)
	}
	records, err := db.ListRunUsage(t.Context(), sharingNow.Add(-time.Hour), sharingNow.Add(time.Hour))
	if err != nil || len(records) != 1 || records[0].ProfileID != "codex" || records[0].HarnessType != "codex-cli" || records[0].ProfileInferred {
		t.Fatalf("records = %+v, %v", records, err)
	}
}

// A database from before sharing keeps every job with the AI it has.
func TestJobsFromBeforeSharingAreUnchanged(t *testing.T) {
	path := filepath.Join(t.TempDir(), "redline.db")
	db, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.CreateProfile(t.Context(), sharingProfile("claude", "claude-main", "claude-code"), sharingNow); err != nil {
		t.Fatal(err)
	}
	addSharingTask(t, db, "old")
	if _, err := db.AdmitTask(t.Context(), "run", "old", "claude-main", "", sharingNow); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	raw, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	for _, statement := range []string{
		`ALTER TABLE tasks DROP COLUMN allowed_profiles_json`,
		`ALTER TABLE runs DROP COLUMN execution_profile_id`,
	} {
		if _, err := raw.Exec(statement); err != nil {
			t.Fatal(err)
		}
	}
	if err := raw.Close(); err != nil {
		t.Fatal(err)
	}
	db, err = store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	task, err := db.GetTask(t.Context(), "old")
	if err != nil || task.ExecutionProfileID != "claude" || task.AllowedProfileIDs != nil {
		t.Fatalf("task = %+v, %v", task, err)
	}
	run, err := db.GetRun(t.Context(), "run")
	if err != nil || run.ExecutionProfileID != "" {
		t.Fatalf("run = %+v, %v", run, err)
	}
}
