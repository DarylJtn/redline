package api

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"github.com/croutoncreations/redline/internal/config"
	"github.com/croutoncreations/redline/internal/domain"
	"github.com/croutoncreations/redline/internal/execution"
	"github.com/croutoncreations/redline/internal/hermes"
	"github.com/croutoncreations/redline/internal/store"
)

func TestRunCancelsReachOnlyActiveHermesRuns(t *testing.T) {
	var cancels runCancels
	local, _ := cancels.harnessContext(context.Background(), domain.Run{ID: "local"}, domain.ExecutionProfile{HarnessType: "codex-cli"})
	remote, ended := cancels.harnessContext(context.Background(), domain.Run{ID: "remote"}, domain.ExecutionProfile{HarnessType: "hermes"})
	if cancels.cancel("local") || local.Err() != nil {
		t.Fatal("a local run must not be cancelled through Hermes cancellation")
	}
	if !cancels.cancel("remote") || !errors.Is(context.Cause(remote), hermes.ErrCancelled) {
		t.Fatalf("cause = %v, want the cancellation", context.Cause(remote))
	}
	ended()
	if cancels.cancel("remote") {
		t.Fatal("an ended run must not be cancellable")
	}
}

func TestCancelEndpointReachesTheServersOwnExecutor(t *testing.T) {
	db, err := store.Open(filepath.Join(t.TempDir(), "redline.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	now := time.Now()
	profile := domain.ExecutionProfile{ID: "p", ProviderAccountID: "a", HarnessType: "codex-cli", WorkspaceProvider: "existing-directory"}
	if err := db.CreateProfile(t.Context(), profile, now); err != nil {
		t.Fatal(err)
	}
	if err := db.CreateTask(t.Context(), domain.Task{ID: "t", Name: "t", ExecutionProfileID: "p", Type: domain.OneOff}, now); err != nil {
		t.Fatal(err)
	}
	run, err := db.AdmitTask(t.Context(), "r", "t", "a", "", now)
	if err != nil {
		t.Fatal(err)
	}
	server := NewServer(config.Config{Database: filepath.Join(t.TempDir(), "unused.db")}, db, time.Now)
	post := func(id string) int {
		request := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:7436/v1/runs/"+id+"/cancel", nil)
		response := httptest.NewRecorder()
		server.ServeHTTP(response, request)
		return response.Code
	}
	if code := post("missing"); code != http.StatusNotFound {
		t.Fatalf("unknown run: HTTP %d", code)
	}
	if code := post("r"); code != http.StatusConflict {
		t.Fatalf("run without a Hermes harness: HTTP %d", code)
	}
	executor, ok := server.executor.(execution.Executor)
	if !ok || executor.HarnessContext == nil {
		t.Fatal("the server's executor cannot be cancelled")
	}
	profile.HarnessType = "hermes"
	ctx, ended := executor.HarnessContext(t.Context(), run, profile)
	defer ended()
	if code := post("r"); code != http.StatusAccepted || !errors.Is(context.Cause(ctx), hermes.ErrCancelled) {
		t.Fatalf("active Hermes run: HTTP %d, cause = %v", code, context.Cause(ctx))
	}
}
