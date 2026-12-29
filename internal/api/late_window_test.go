package api_test

import (
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/croutoncreations/redline/internal/config"
	"github.com/croutoncreations/redline/internal/decision"
	"github.com/croutoncreations/redline/internal/domain"
)

func withLateWindow(cfg *config.Config) {
	policy := cfg.Policies["standard"]
	policy.LateWindow = &config.LateWindow{Percent: 30, Timezone: "Europe/London"}
	cfg.Policies["standard"] = policy
}

// lateWindowPayload has a 5-hour window resetting at 23:00 BST, so the last
// 30% opens at 21:30 BST. apiNow is 19:00 BST.
func lateWindowPayload(fable, weekly float64) string {
	payload := claudeAllowancePayload(fable, weekly, 48*time.Hour)
	payload = strings.Replace(payload, apiNow.Add(5*time.Hour).Format(time.RFC3339Nano), apiNow.Add(4*time.Hour).Format(time.RFC3339Nano), 1)
	return strings.Replace(payload, `"used":0,`, `"used":10,`, 1)
}

const lateWindowHeld = "holding until 21:30 BST (last 30% of the 5-hour window)"

func evaluateClaude(t *testing.T, url string) schedulerResponseForTest {
	t.Helper()
	return postJSON[schedulerResponseForTest](t, url+"/v1/scheduler/evaluate", map[string]any{"provider_account_id": "claude-main"})
}

func TestLateWindowHoldsJobsAndSaysWhy(t *testing.T) {
	t.Parallel()
	server, db := newAPIServerConfigured(t, lateWindowPayload(.9, .9), withLateWindow)
	createClaudeCandidate(t, db, "opus", "claude-opus-5-6", "", "normal", 50)

	got := evaluateClaude(t, server.URL)
	if got.SelectedTask != nil || got.Result.Decision != decision.Wait || got.Result.Mode != decision.ModeLateWindow || got.Result.Reason != lateWindowHeld {
		t.Fatalf("evaluate: %+v", got)
	}
	if one := postJSON[decisionResponseForTest](t, server.URL+"/v1/providers/claude-main/decision", map[string]any{}); one.Result.Decision != decision.Wait || one.Result.Reason != lateWindowHeld {
		t.Fatalf("decision: %+v", one.Result)
	}
	var queue struct {
		SelectedTaskID string `json:"selected_task_id"`
		Candidates     []struct {
			Reason     string     `json:"reason"`
			Eligible   bool       `json:"eligible"`
			EligibleAt *time.Time `json:"eligible_at"`
		} `json:"candidates"`
	}
	getJSON(t, server.URL+"/v1/providers/claude-main/candidates", &queue)
	if len(queue.Candidates) != 1 || queue.SelectedTaskID != "" || queue.Candidates[0].Eligible ||
		queue.Candidates[0].Reason != lateWindowHeld || queue.Candidates[0].EligibleAt != nil {
		t.Fatalf("candidates: %+v", queue)
	}
	var dashboard struct {
		Providers []struct {
			ID             string `json:"id"`
			LatestDecision *struct {
				Mode, Reason       string
				ProjectedTriggerAt *time.Time `json:"projected_trigger_at"`
			} `json:"latest_decision"`
		} `json:"providers"`
	}
	getJSON(t, server.URL+"/v1/dashboard", &dashboard)
	for _, provider := range dashboard.Providers {
		if provider.ID != "claude-main" {
			continue
		}
		if d := provider.LatestDecision; d == nil || d.Mode != "late_window" || d.Reason != lateWindowHeld ||
			d.ProjectedTriggerAt == nil || !d.ProjectedTriggerAt.Equal(apiNow.Add(150*time.Minute)) {
			t.Fatalf("dashboard: %+v", d)
		}
	}
}

func TestLateWindowAsapJobSkipsOnlyTheRule(t *testing.T) {
	t.Parallel()
	server, db := newAPIServerConfigured(t, lateWindowPayload(.9, .9), withLateWindow)
	createClaudeCandidate(t, db, "opus", "claude-opus-5-6", "", "normal", 90)
	urgent := postJSON[domain.Task](t, server.URL+"/v1/tasks", map[string]any{
		"id": "urgent", "name": "Urgent", "prompt": "Go", "priority": 10, "type": "one_off", "execution_profile_id": "opus", "asap": true})
	if !urgent.Asap {
		t.Fatalf("asap was not stored: %+v", urgent)
	}
	got := evaluateClaude(t, server.URL)
	if got.SelectedTask == nil || got.SelectedTask.ID != "urgent" || got.Result.Decision != decision.Admit || got.Result.Hold != nil {
		t.Fatalf("the urgent job should pass the held one: %+v", got)
	}
	if r := got.Result.CandidateRejections; len(r) != 1 || r[0].TaskID != "normal" || r[0].Reason != lateWindowHeld {
		t.Fatalf("rejections: %+v", r)
	}

	// A pause still stops it.
	requestStatus(t, http.MethodPost, server.URL+"/v1/providers/claude-main/pause", "", http.StatusOK)
	if got := evaluateClaude(t, server.URL); got.SelectedTask != nil {
		t.Fatalf("asap ignored a pause: %+v", got)
	}
	requestStatus(t, http.MethodPost, server.URL+"/v1/providers/claude-main/resume", "", http.StatusOK)

	var updated domain.Task
	patchJSON(t, server.URL+"/v1/tasks/urgent", map[string]any{"priority": 20}, &updated)
	if !updated.Asap {
		t.Fatal("an unrelated edit cleared asap")
	}
	updated = domain.Task{} // asap is omitted from JSON when false
	patchJSON(t, server.URL+"/v1/tasks/urgent", map[string]any{"asap": false}, &updated)
	if updated.Asap {
		t.Fatal("asap was not cleared")
	}
	if got := evaluateClaude(t, server.URL); got.SelectedTask != nil {
		t.Fatalf("still selected: %+v", got)
	}
}

// The account is ahead of pace, but Fable's own pool would admit its job.
func TestLateWindowHoldsJobsAdmittedByAModelPool(t *testing.T) {
	t.Parallel()
	for _, on := range []bool{false, true} {
		t.Run(fmt.Sprint(on), func(t *testing.T) {
			server, db := newAPIServerConfigured(t, lateWindowPayload(.9, .1), func(cfg *config.Config) {
				if on {
					withLateWindow(cfg)
				}
			})
			createClaudeCandidate(t, db, "fable", "claude-fable-5", "", "fable-job", 50)
			got := evaluateClaude(t, server.URL)
			if (got.SelectedTask == nil) != on {
				t.Fatalf("selected %+v, result %+v", got.SelectedTask, got.Result)
			}
			if on && (got.Result.Mode != decision.ModeLateWindow || got.Result.Reason != lateWindowHeld) {
				t.Fatalf("result %+v", got.Result)
			}
		})
	}
}
