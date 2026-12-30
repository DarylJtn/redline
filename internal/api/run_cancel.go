package api

import (
	"context"
	"net/http"
	"sync"

	"github.com/croutoncreations/redline/internal/domain"
	"github.com/croutoncreations/redline/internal/hermes"
)

// runCancels holds the active runs that can be stopped. Only Hermes runs are
// registered: their work happens elsewhere and no local process can be killed.
type runCancels struct {
	mu     sync.Mutex
	active map[string]context.CancelCauseFunc
}

func (c *runCancels) harnessContext(
	ctx context.Context, run domain.Run, profile domain.ExecutionProfile,
) (context.Context, func()) {
	if profile.HarnessType != "hermes" {
		return ctx, func() {}
	}
	ctx, cancel := context.WithCancelCause(ctx)
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.active == nil {
		c.active = make(map[string]context.CancelCauseFunc)
	}
	c.active[run.ID] = cancel
	return ctx, func() {
		c.mu.Lock()
		defer c.mu.Unlock()
		delete(c.active, run.ID)
		cancel(nil)
	}
}

func (c *runCancels) cancel(runID string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	cancel, ok := c.active[runID]
	if ok {
		cancel(hermes.ErrCancelled)
	}
	return ok
}

// cancelRun asks for a stop and returns at once. The run ends as failed when
// Hermes confirms it.
func (s *Server) cancelRun(w http.ResponseWriter, r *http.Request) {
	run, err := s.store.GetRun(r.Context(), r.PathValue("run"))
	if err != nil {
		writeError(w, err)
		return
	}
	if !s.runCancels.cancel(run.ID) {
		writeJSON(w, http.StatusConflict, problem{Error: "only an active Hermes run can be cancelled"})
		return
	}
	writeJSON(w, http.StatusAccepted, run)
}
