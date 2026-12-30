package harness_test

import (
	"testing"

	"github.com/croutoncreations/redline/internal/domain"
	"github.com/croutoncreations/redline/internal/harness"
	"github.com/croutoncreations/redline/internal/hermes"
)

func TestHermesRetryPassesOnlyUnconfirmedWorkOnTheSameConnection(t *testing.T) {
	contexts := fakeContexts{
		context:    domain.AgentContext{ID: "c", RuntimeConnectionID: "h"},
		connection: domain.RuntimeConnection{ID: "h", Runtime: "hermes"},
	}
	for _, test := range []struct {
		name, connection, err string
		state                 domain.RunState
		want                  bool
	}{
		{"unconfirmed", "h", "run Hermes agent: " + hermes.ErrUnconfirmed.Error() + ": x", domain.RunFailed, true},
		{"redline restarted", "h", "service restarted while run was active", domain.RunFailed, true},
		{"definite failure", "h", "run Hermes agent: refused", domain.RunFailed, false},
		{"completed", "h", "", domain.RunCompleted, false},
		{"other connection", "other", "service restarted while run was active", domain.RunFailed, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			runner := &fakeHermesRunner{}
			external := domain.ExternalRun{RuntimeConnectionID: test.connection, RunID: "redline:r1", SessionID: "s"}
			_, _ = (harness.Adapter{Contexts: contexts, Hermes: runner}).Run(t.Context(), harness.Request{
				RunID: "r2", OutputDirectory: t.TempDir(), Task: domain.Task{ID: "t", RuntimeJobID: "j"},
				Profile:     domain.ExecutionProfile{AgentContextID: "c", HarnessType: "hermes"},
				Workspace:   domain.Workspace{Directory: "/srv"},
				PreviousRun: &domain.Run{State: test.state, Error: test.err, External: external},
			})
			if got := runner.jobRequest.Previous == external; got != test.want {
				t.Fatalf("previous passed = %v, want %v", got, test.want)
			}
		})
	}
}
