package store_test

import (
	"database/sql"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/croutoncreations/redline/internal/domain"
	"github.com/croutoncreations/redline/internal/store"
)

func cancelDB(t *testing.T) (*store.DB, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "redline.db")
	db, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.CreateProfile(t.Context(), sharingProfile("claude", "claude-main", "claude-code"), sharingNow); err != nil {
		t.Fatal(err)
	}
	return db, path
}

func TestCancelledTaskNeverRunsUntilRestoredAndEnabled(t *testing.T) {
	db, _ := cancelDB(t)
	defer db.Close()
	for _, state := range []domain.TaskState{domain.Queued, domain.Failed, domain.Disabled} {
		id := string(state)
		if err := db.CreateTask(t.Context(), domain.Task{ID: id, Name: id, ExecutionProfileID: "claude", Type: domain.OneOff, State: state}, sharingNow); err != nil {
			t.Fatal(err)
		}
		at := sharingNow.Add(time.Minute)
		if err := db.SetTaskControl(t.Context(), id, "cancel", at); err != nil {
			t.Fatal(err)
		}
		task, err := db.GetTask(t.Context(), id)
		if err != nil || task.State != domain.Disabled || task.Enabled || task.CancelledAt == nil || !task.CancelledAt.Equal(at) {
			t.Fatalf("cancelled %s = %+v, %v", id, task, err)
		}
		if _, err := db.AdmitTask(t.Context(), "run-"+id, id, "claude-main", "", at); err == nil {
			t.Fatalf("cancelled %s was admitted", id)
		}
		for _, control := range []string{"cancel", "retry"} {
			if err := db.SetTaskControl(t.Context(), id, control, at); !errors.Is(err, store.ErrNotFound) {
				t.Fatalf("%s on cancelled %s: %v", control, id, err)
			}
		}
		if err := db.SetTaskControl(t.Context(), id, "restore", at); err != nil {
			t.Fatal(err)
		}
		if task, err = db.GetTask(t.Context(), id); err != nil || task.State != domain.Disabled || task.CancelledAt != nil {
			t.Fatalf("restored %s = %+v, %v", id, task, err)
		}
		if err := db.SetTaskControl(t.Context(), id, "restore", at); !errors.Is(err, store.ErrNotFound) {
			t.Fatalf("second restore of %s: %v", id, err)
		}
	}
	if candidates, err := db.DispatchCandidates(t.Context(), "claude-main"); err != nil || len(candidates) != 0 {
		t.Fatalf("candidates = %+v, %v", candidates, err)
	}
}

func TestEnablingCancelledTaskClearsTheCancellation(t *testing.T) {
	db, _ := cancelDB(t)
	defer db.Close()
	addSharingTask(t, db, "job")
	for _, control := range []string{"cancel", "enable"} {
		if err := db.SetTaskControl(t.Context(), "job", control, sharingNow); err != nil {
			t.Fatal(err)
		}
	}
	if task, err := db.GetTask(t.Context(), "job"); err != nil || task.State != domain.Queued || !task.Enabled || task.CancelledAt != nil {
		t.Fatalf("task = %+v, %v", task, err)
	}
}

func TestRunningAndCompletedTasksCannotBeCancelled(t *testing.T) {
	db, _ := cancelDB(t)
	defer db.Close()
	addSharingTask(t, db, "job")
	if _, err := db.AdmitTask(t.Context(), "run", "job", "claude-main", "", sharingNow); err != nil {
		t.Fatal(err)
	}
	if err := db.CreateTask(t.Context(), domain.Task{ID: "done", Name: "done", ExecutionProfileID: "claude", Type: domain.OneOff, State: domain.Completed}, sharingNow); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"job", "done"} {
		if err := db.SetTaskControl(t.Context(), id, "cancel", sharingNow); !errors.Is(err, store.ErrNotFound) {
			t.Fatalf("cancel %s: %v", id, err)
		}
	}
}

func TestOpenAddsCancelledColumnToAnOlderDatabase(t *testing.T) {
	db, path := cancelDB(t)
	addSharingTask(t, db, "old")
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	raw, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := raw.Exec(`ALTER TABLE tasks DROP COLUMN cancelled_at`); err != nil {
		t.Fatal(err)
	}
	if err := raw.Close(); err != nil {
		t.Fatal(err)
	}
	if db, err = store.Open(path); err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if task, err := db.GetTask(t.Context(), "old"); err != nil || task.State != domain.Queued || task.CancelledAt != nil {
		t.Fatalf("task = %+v, %v", task, err)
	}
}
