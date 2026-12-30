package api

import (
	"context"
	"errors"
	"testing"

	"github.com/croutoncreations/redline/internal/domain"
	"github.com/croutoncreations/redline/internal/hermes"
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
