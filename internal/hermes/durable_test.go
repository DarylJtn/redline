package hermes_test

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
	"github.com/croutoncreations/redline/internal/domain"
	"github.com/croutoncreations/redline/internal/hermes"
)

// durableGateway imitates the parts of Hermes 1.1.2's session gateway that
// matter here: closed parameter sets, idempotent creation and submission, and
// receipts that outlive a connection.
type durableGateway struct {
	*httptest.Server
	mu         sync.Mutex
	sessions   map[string]string // request id -> session id
	prompts    map[string]string // submission id -> text
	status     string
	outcome    string
	started    int // turns that really ran
	calls      []string
	answers    []string // approval choices
	transcript string   // sent along with the result, as Hermes does
	onMethod   func(method string, socket *websocket.Conn) bool
	afterStart func(ctx context.Context, socket *websocket.Conn)
	down       atomic.Bool
}

type rpcFailure struct{ reason string }

func newDurableGateway(t *testing.T) *durableGateway {
	t.Helper()
	g := &durableGateway{sessions: map[string]string{}, prompts: map[string]string{}}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /api/auth/ws-ticket", func(w http.ResponseWriter, _ *http.Request) {
		if g.down.Load() {
			http.Error(w, "down", http.StatusBadGateway)
			return
		}
		writeJSON(w, map[string]any{"ticket": "t"})
	})
	mux.HandleFunc("GET /api/sessions/{id}/messages", func(w http.ResponseWriter, r *http.Request) {
		text := "first page"
		if r.URL.Query().Get("order") == "latest" {
			text = "final answer"
		}
		writeJSON(w, map[string]any{"messages": []any{map[string]any{"role": "assistant", "content": text}}})
	})
	mux.HandleFunc("/api/ws", func(w http.ResponseWriter, r *http.Request) {
		socket, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer socket.CloseNow()
		for {
			var request struct {
				ID     string         `json:"id"`
				Method string         `json:"method"`
				Params map[string]any `json:"params"`
			}
			if wsjson.Read(r.Context(), socket, &request) != nil {
				return
			}
			g.mu.Lock()
			g.calls = append(g.calls, request.Method)
			ran := g.started
			result := g.handle(request.Method, request.Params)
			ran = g.started - ran
			hook, after := g.onMethod, g.afterStart
			g.mu.Unlock()
			if hook != nil && hook(request.Method, socket) {
				return // the reply is lost with the connection
			}
			frame := map[string]any{"jsonrpc": "2.0", "id": request.ID, "result": result}
			if failure, ok := result.(rpcFailure); ok {
				frame = map[string]any{"jsonrpc": "2.0", "id": request.ID, "error": map[string]any{
					"code": 4001, "message": failure.reason, "data": map[string]any{"reason": failure.reason}}}
			}
			if wsjson.Write(r.Context(), socket, frame) != nil {
				return
			}
			if ran > 0 && after != nil {
				after(r.Context(), socket)
			}
		}
	})
	g.Server = httptest.NewServer(mux)
	t.Cleanup(g.Close)
	return g
}

func (g *durableGateway) handle(method string, params map[string]any) any {
	text := func(name string) string { value, _ := params[name].(string); return value }
	state := map[string]any{"admission_id": "adm-" + text("submission_id"), "status": g.status, "outcome": g.outcome}
	switch method {
	case "runtime.describe":
		return map[string]any{"capabilities": []string{"durable-admission-v1"}}
	case "session.create":
		for name := range params {
			if !slices.Contains([]string{"source", "title", "request_id", "profile", "cwd", "model", "provider"}, name) {
				return rpcFailure{"invalid_params"}
			}
		}
		if text("source") != "tool" {
			return rpcFailure{"invalid_params"}
		}
		if g.sessions[text("request_id")] == "" {
			g.sessions[text("request_id")] = "session-" + text("request_id")
		}
		return map[string]any{"session_id": g.sessions[text("request_id")]}
	case "session.resume":
		return map[string]any{"pending": []any{state}, "prompts": []any{}}
	case "prompt.submit":
		if !slices.Contains(slices.Collect(maps.Values(g.sessions)), text("session_id")) {
			return rpcFailure{"permission_denied"} // as Hermes answers for a session not opened here
		}
		old, known := g.prompts[text("submission_id")]
		if known && old != text("text") {
			return rpcFailure{"admission_conflict"}
		}
		if !known {
			g.prompts[text("submission_id")] = text("text")
			g.started++
			g.status, g.outcome = "started", ""
			state["status"], state["outcome"] = g.status, g.outcome
		}
		return state
	case "prompt.cancel":
		if g.status != "terminal" {
			g.status, g.outcome = "terminal", "interrupted"
		}
		return map[string]any{"admission_id": "a", "status": g.status, "outcome": g.outcome}
	case "approval.respond":
		g.answers = append(g.answers, text("choice"))
		return map[string]any{"status": "resolved"}
	case "prompt.receipt":
		if params["include_result"] == true {
			state["result"] = map[string]any{"final_response": "OK", "messages": g.transcript}
			state["usage"] = map[string]any{"input_tokens": 1008, "output_tokens": 1}
		}
		return state
	case "session.stats":
		return map[string]any{"model": "m", "provider": "p", "prompt_tokens": 1008, "input_tokens": 8, "output_tokens": 1,
			"cache_read_tokens": 1000, "cache_write_tokens": 0}
	}
	return rpcFailure{"unexpected method " + method}
}

func (g *durableGateway) set(status, outcome string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.status, g.outcome = status, outcome
}

func (g *durableGateway) turns() int {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.started
}

func (g *durableGateway) client() hermes.Client {
	return hermes.Client{HTTPClient: authenticatedClient(g.URL), PollInterval: 10 * time.Millisecond}
}

func (g *durableGateway) request(runID string) hermes.RunRequest {
	return hermes.RunRequest{
		RunID: runID, Prompt: "work", Context: domain.AgentContext{Profile: "default", WorkingDirectory: "/srv"},
		Connection: domain.RuntimeConnection{ID: "h", Runtime: "hermes", Transport: "gateway", URL: g.URL},
	}
}

func finishAfter(g *durableGateway, delay time.Duration) func(context.Context, *websocket.Conn) {
	return func(context.Context, *websocket.Conn) {
		time.AfterFunc(delay, func() { g.set("terminal", "completed") })
	}
}

func TestDurableRunStartsSessionAndReturnsResult(t *testing.T) {
	g := newDurableGateway(t)
	g.afterStart = finishAfter(g, 50*time.Millisecond)
	request := g.request("r1")
	var external domain.ExternalRun
	request.OnExternalStarted = func(value domain.ExternalRun) error {
		if g.turns() != 0 {
			t.Error("the prompt was submitted before the session was recorded")
		}
		external = value
		return nil
	}
	result, err := g.client().Run(t.Context(), request)
	if err != nil {
		t.Fatal(err)
	}
	if result.Output != "OK" || result.Model != "m" || result.Provider != "p" ||
		result.Usage["input"] != float64(8) || result.Usage["cache_read"] != float64(1000) {
		t.Fatalf("result = %#v", result)
	}
	if external.RunID != "redline:r1" || external.SessionID != "session-redline:r1" {
		t.Fatalf("external = %#v", external)
	}
}

func TestDurableRunSurvivesLostRepliesWithoutRepeatingWork(t *testing.T) {
	for _, method := range []string{"session.create", "prompt.submit", "prompt.receipt"} {
		t.Run(method, func(t *testing.T) {
			g := newDurableGateway(t)
			g.afterStart = nil
			var dropped atomic.Bool
			g.onMethod = func(called string, _ *websocket.Conn) bool {
				if called == method && dropped.CompareAndSwap(false, true) {
					time.AfterFunc(100*time.Millisecond, func() { g.set("terminal", "completed") })
					return true
				}
				return false
			}
			if method == "session.create" {
				g.afterStart = finishAfter(g, 20*time.Millisecond)
			}
			result, err := g.client().Run(t.Context(), g.request("r1"))
			if err != nil || result.Output != "OK" {
				t.Fatalf("result = %#v, err = %v", result, err)
			}
			if g.turns() != 1 || len(g.sessions) != 1 {
				t.Fatalf("turns = %d, sessions = %d, want one of each", g.turns(), len(g.sessions))
			}
		})
	}
}

func TestDurableRunCancellationStopsTheRemoteTurn(t *testing.T) {
	g := newDurableGateway(t)
	ctx, cancel := context.WithCancelCause(t.Context())
	g.afterStart = func(context.Context, *websocket.Conn) { cancel(hermes.ErrCancelled) }
	_, err := g.client().Run(ctx, g.request("r1"))
	if !errors.Is(err, hermes.ErrCancelled) || errors.Is(err, hermes.ErrUnconfirmed) {
		t.Fatalf("err = %v, want a confirmed cancellation", err)
	}
	if !slices.Contains(g.calls, "prompt.cancel") {
		t.Fatalf("calls = %v, want prompt.cancel", g.calls)
	}
}

func TestDurableRunFinishedBeforeCancellationKeepsItsResult(t *testing.T) {
	g := newDurableGateway(t)
	ctx, cancel := context.WithCancelCause(t.Context())
	g.afterStart = func(context.Context, *websocket.Conn) {
		g.set("terminal", "completed")
		cancel(hermes.ErrCancelled)
	}
	result, err := g.client().Run(ctx, g.request("r1"))
	if err != nil || result.Output != "OK" || g.turns() != 1 {
		t.Fatalf("result = %#v, err = %v, turns = %d, want the finished work", result, err, g.turns())
	}
}

// The result carries the turn's whole transcript, so long work can exceed the
// read limit. It is finished all the same.
func TestDurableRunKeepsFinishedWorkWhoseResultIsTooLarge(t *testing.T) {
	g := newDurableGateway(t)
	g.transcript = strings.Repeat("x", 5<<20)
	g.afterStart = finishAfter(g, 0)
	result, err := g.client().Run(t.Context(), g.request("r1"))
	if err != nil || result.Output != "final answer" || result.Usage["cache_read"] != float64(1000) {
		t.Fatalf("result = %#v, err = %v, want the finished work", result, err)
	}
}

func TestCancelledRetryDoesNotForgetFinishedWork(t *testing.T) {
	g := newDurableGateway(t)
	g.sessions["redline:r1"], g.prompts["redline:r1"] = "session-redline:r1", "work"
	g.started, g.status, g.outcome = 1, "terminal", "completed"
	ctx, cancel := context.WithCancelCause(t.Context())
	g.onMethod = func(method string, _ *websocket.Conn) bool {
		if method == "prompt.submit" {
			cancel(hermes.ErrCancelled)
			return true
		}
		return false
	}
	retry := g.request("r2")
	retry.Previous = domain.ExternalRun{RuntimeConnectionID: "h", RunID: "redline:r1", SessionID: "session-redline:r1"}
	if _, err := g.client().Run(ctx, retry); err == nil || !hermes.OutcomeUnconfirmed(err.Error()) {
		t.Fatalf("err = %v, want the next retry to look the finished work up", err)
	}
}

func TestDurableRunRefusalFailsEvenWhenTheTurnCompletes(t *testing.T) {
	g := newDurableGateway(t)
	g.onMethod = func(method string, _ *websocket.Conn) bool {
		if method == "approval.respond" {
			g.set("terminal", "completed")
		}
		return false
	}
	g.afterStart = func(ctx context.Context, socket *websocket.Conn) {
		writeRPCEvent(t, ctx, socket, map[string]any{
			"type": "approval.request", "session_id": "session-redline:r1",
			"payload": map[string]any{"prompt_id": "p1", "execution_generation": 1, "command": "rm -rf /"},
		})
	}
	if _, err := g.client().Run(t.Context(), g.request("r1")); !errors.Is(err, hermes.ErrRefused) {
		t.Fatalf("err = %v, want a refusal", err)
	}
}

func TestDurableRunRefusesApprovals(t *testing.T) {
	g := newDurableGateway(t)
	g.afterStart = func(ctx context.Context, socket *websocket.Conn) {
		writeRPCEvent(t, ctx, socket, map[string]any{
			"type": "approval.request", "session_id": "session-redline:r1",
			"payload": map[string]any{"prompt_id": "p1", "execution_generation": 1, "command": "rm -rf /", "description": "dangerous"},
		})
	}
	_, err := g.client().Run(t.Context(), g.request("r1"))
	if !errors.Is(err, hermes.ErrRefused) || !strings.Contains(err.Error(), "rm -rf /") || hermes.OutcomeUnconfirmed(err.Error()) {
		t.Fatalf("err = %v, want a clear, final refusal", err)
	}
	if !slices.Equal(g.answers, []string{"deny"}) || !slices.Contains(g.calls, "prompt.cancel") {
		t.Fatalf("answers = %v, calls = %v", g.answers, g.calls)
	}
}

func TestRunFailsFastWhenHermesIsOffline(t *testing.T) {
	g := newDurableGateway(t)
	g.Close()
	started := time.Now()
	_, err := g.client().Run(t.Context(), g.request("r1"))
	if err == nil || !strings.Contains(err.Error(), "no work was started") || hermes.OutcomeUnconfirmed(err.Error()) {
		t.Fatalf("err = %v", err)
	}
	if time.Since(started) > 5*time.Second {
		t.Fatal("an offline Hermes must fail promptly")
	}
}

func TestRunWaitsForAStartingGateway(t *testing.T) {
	g := newDurableGateway(t)
	g.afterStart = finishAfter(g, 0)
	var refused atomic.Bool
	g.onMethod = func(method string, socket *websocket.Conn) bool {
		if method == "runtime.describe" && refused.CompareAndSwap(false, true) {
			_ = socket.Close(4513, "gateway_unavailable: gateway_starting:deadline")
			return true
		}
		return false
	}
	if _, err := g.client().Run(t.Context(), g.request("r1")); err != nil {
		t.Fatal(err)
	}
}

func TestOfflineDuringWorkIsUnconfirmedAndRetryAdoptsIt(t *testing.T) {
	g := newDurableGateway(t)
	g.afterStart = func(_ context.Context, socket *websocket.Conn) {
		g.down.Store(true)
		_ = socket.CloseNow()
	}
	client := g.client()
	client.OfflineLimit = time.Millisecond
	var external domain.ExternalRun
	first := g.request("r1")
	first.OnExternalStarted = func(value domain.ExternalRun) error { external = value; return nil }
	_, err := client.Run(t.Context(), first)
	if err == nil || !hermes.OutcomeUnconfirmed(err.Error()) {
		t.Fatalf("err = %v, want an unconfirmed outcome", err)
	}

	g.down.Store(false)
	time.AfterFunc(100*time.Millisecond, func() { g.set("terminal", "completed") })
	retry := g.request("r2")
	retry.Previous = external
	result, err := g.client().Run(t.Context(), retry)
	if err != nil || result.SessionID != external.SessionID || g.turns() != 1 {
		t.Fatalf("result = %#v, err = %v, turns = %d, want the first run's result", result, err, g.turns())
	}
}

func TestRetryStartsAgainOnlyWhenThatIsSafe(t *testing.T) {
	for _, test := range []struct {
		name, status, outcome, prompt string
		wantTurns                     int
		wantErr                       string
	}{
		{"finished", "terminal", "completed", "work", 1, ""},
		{"failed", "terminal", "failed", "work", 2, ""},
		{"lost by Hermes", "unknown", "", "work", 1, "cannot tell"},
		{"edited while running", "started", "", "other work", 1, "still working"},
		{"edited after it ended", "terminal", "completed", "other work", 2, ""},
	} {
		t.Run(test.name, func(t *testing.T) {
			g := newDurableGateway(t)
			g.sessions["redline:r1"], g.prompts["redline:r1"] = "session-redline:r1", "work"
			g.started, g.status, g.outcome = 1, test.status, test.outcome
			g.afterStart = finishAfter(g, 0)
			retry := g.request("r2")
			retry.Prompt = test.prompt
			retry.Previous = domain.ExternalRun{RuntimeConnectionID: "h", RunID: "redline:r1", SessionID: "session-redline:r1"}
			_, err := g.client().Run(t.Context(), retry)
			if test.wantErr == "" && err != nil || test.wantErr != "" && (err == nil || !strings.Contains(err.Error(), test.wantErr)) {
				t.Fatalf("err = %v, want %q", err, test.wantErr)
			}
			if g.turns() != test.wantTurns {
				t.Fatalf("turns = %d, want %d", g.turns(), test.wantTurns)
			}
		})
	}
}

// Older versions have no receipts: the first retry of unconfirmed work stops
// with an explanation, and it leaves a record that lets the next one through.
func TestRetryOnOlderHermesAsksForACheckFirst(t *testing.T) {
	server := fakeGateway(t)
	defer server.Close()
	client := hermes.Client{HTTPClient: authenticatedClient(server.URL)}
	var external domain.ExternalRun
	_, err := client.Run(t.Context(), hermes.RunRequest{
		RunID: "r2", Prompt: "work", Connection: domain.RuntimeConnection{ID: "h", URL: server.URL},
		Previous:          domain.ExternalRun{RuntimeConnectionID: "h", RunID: "r1", SessionID: "old"},
		OnExternalStarted: func(value domain.ExternalRun) error { external = value; return nil },
	})
	if err == nil || !strings.Contains(err.Error(), "old") || hermes.OutcomeUnconfirmed(err.Error()) || external.SessionID != "old" {
		t.Fatalf("err = %v, external = %#v", err, external)
	}
}

func TestOlderHermesFailedTurnIsNotRecordedAsCompleted(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /api/auth/ws-ticket", func(w http.ResponseWriter, _ *http.Request) { writeJSON(w, map[string]any{"ticket": "t"}) })
	mux.HandleFunc("/api/ws", func(w http.ResponseWriter, r *http.Request) {
		socket, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer socket.CloseNow()
		for {
			var request struct{ ID, Method string }
			if wsjson.Read(r.Context(), socket, &request) != nil {
				return
			}
			writeRPC(t, r.Context(), socket, request.ID, map[string]any{"session_id": "s", "stored_session_id": "s"})
			if request.Method == "prompt.submit" {
				writeRPCEvent(t, r.Context(), socket, map[string]any{"type": "message.complete", "session_id": "s",
					"payload": map[string]any{"text": "the model refused", "status": "error"}})
			}
		}
	})
	server := httptest.NewServer(mux)
	defer server.Close()
	client := hermes.Client{HTTPClient: authenticatedClient(server.URL)}
	_, err := client.Run(t.Context(), hermes.RunRequest{RunID: "r", Prompt: "p", Connection: domain.RuntimeConnection{URL: server.URL}})
	if err == nil || !strings.Contains(err.Error(), "the model refused") {
		t.Fatalf("err = %v, want the failed turn", err)
	}
}

func TestOlderHermesApprovalIsRefusedAndStopped(t *testing.T) {
	var mu sync.Mutex
	var seen []string
	mux := http.NewServeMux()
	mux.HandleFunc("POST /api/auth/ws-ticket", func(w http.ResponseWriter, _ *http.Request) { writeJSON(w, map[string]any{"ticket": "t"}) })
	mux.HandleFunc("/api/ws", func(w http.ResponseWriter, r *http.Request) {
		socket, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer socket.CloseNow()
		capable := false
		for {
			var frame map[string]json.RawMessage
			if wsjson.Read(r.Context(), socket, &frame) != nil {
				return
			}
			var id, method string
			_ = json.Unmarshal(frame["id"], &id)
			_ = json.Unmarshal(frame["method"], &method)
			mu.Lock()
			seen = append(seen, method+string(frame["result"])+string(frame["error"]))
			mu.Unlock()
			if method == "" {
				continue
			}
			writeRPC(t, r.Context(), socket, id, map[string]any{"session_id": "s", "stored_session_id": "s"})
			if method == "client.capabilities" {
				capable = strings.Contains(string(frame["params"]), `"server_requests":true`)
			}
			// Hermes 1.1.2 asks only clients that said they answer.
			if method == "prompt.submit" && capable {
				_ = wsjson.Write(r.Context(), socket, map[string]any{"jsonrpc": "2.0", "id": "srq-0", "method": "preview.read",
					"params": map[string]any{"session_id": "s"}})
				_ = wsjson.Write(r.Context(), socket, map[string]any{"jsonrpc": "2.0", "id": "srq-1", "method": "approval",
					"params": map[string]any{"session_id": "s", "command": "rm -rf /"}})
			}
		}
	})
	server := httptest.NewServer(mux)
	defer server.Close()
	client := hermes.Client{HTTPClient: authenticatedClient(server.URL)}
	_, err := client.Run(t.Context(), hermes.RunRequest{RunID: "r", Prompt: "p", Connection: domain.RuntimeConnection{URL: server.URL}})
	if !errors.Is(err, hermes.ErrRefused) {
		t.Fatalf("err = %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if !slices.Contains(seen, `{"choice":"deny"}`) || !slices.Contains(seen, "session.interrupt") ||
		!strings.Contains(strings.Join(seen, " "), "-32601") {
		t.Fatalf("frames = %v", seen)
	}
}

// jobGateway serves one scheduled job whose trigger may answer late or never.
type jobGateway struct {
	*httptest.Server
	mu       sync.Mutex
	runs     []map[string]any
	triggers int
	trigger  func(w http.ResponseWriter, r *http.Request)
	failRuns atomic.Int32
	// cancelReason is how a cancelled run ends; Hermes may call it complete.
	cancelReason string
	lastStatus   string
	// liveExecutions makes the job list name the live run, as Hermes 1.1.2 does.
	liveExecutions bool
	unlisted       bool // the trigger is accepted but no run ever appears
	logins         int
	client         hermes.Client
}

func newJobGateway(t *testing.T) *jobGateway {
	t.Helper()
	g := &jobGateway{cancelReason: "cancelled", lastStatus: "ok"}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/cron/jobs/j/runs", func(w http.ResponseWriter, _ *http.Request) {
		if g.failRuns.Add(-1) >= 0 {
			http.Error(w, "restarting", http.StatusBadGateway)
			return
		}
		g.mu.Lock()
		defer g.mu.Unlock()
		writeJSON(w, map[string]any{"runs": g.runs})
	})
	mux.HandleFunc("GET /api/cron/jobs", func(w http.ResponseWriter, _ *http.Request) {
		job := map[string]any{"id": "j", "last_run_at": "now", "last_status": g.lastStatus}
		if g.unlisted {
			job["latest_execution"], job["live_execution"] = map[string]any{"status": "unknown"}, nil
		}
		if g.liveExecutions {
			job["live_execution"] = nil
			g.mu.Lock()
			for _, run := range g.runs {
				if run["ended_at"] == nil {
					job["live_execution"] = map[string]any{"id": run["cron_execution_id"]}
				}
			}
			g.mu.Unlock()
		}
		writeJSON(w, []map[string]any{job})
	})
	mux.HandleFunc("POST /api/cron/jobs/j/trigger", func(w http.ResponseWriter, r *http.Request) {
		g.mu.Lock()
		g.triggers++
		if !g.unlisted {
			g.runs = append(g.runs, map[string]any{"id": "new", "started_at": float64(time.Now().Unix()), "cron_execution_id": "e"})
		}
		g.mu.Unlock()
		if g.trigger != nil {
			g.trigger(w, r)
			return
		}
		writeJSON(w, map[string]any{"id": "j"})
	})
	mux.HandleFunc("POST /api/cron/jobs/j/cancel", func(w http.ResponseWriter, _ *http.Request) {
		live := g.live()
		if live {
			g.end(g.cancelReason)
			g.settle("cancelled")
		}
		writeJSON(w, map[string]any{"cancelled": live})
	})
	g.Server = httptest.NewServer(mux)
	t.Cleanup(g.Close)
	return g
}

func (g *jobGateway) live() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	return slices.ContainsFunc(g.runs, func(run map[string]any) bool { return run["ended_at"] == nil })
}

func (g *jobGateway) end(reason string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	for _, run := range g.runs {
		run["ended_at"], run["end_reason"] = float64(time.Now().Unix()), reason
		if _, settled := run["execution_outcome"]; !settled && reason == "cron_complete" {
			run["execution_outcome"] = map[string]any{"status": "completed"}
		}
	}
}

func (g *jobGateway) settle(verdict string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	for _, run := range g.runs {
		run["execution_outcome"] = map[string]any{"status": verdict}
	}
}

func (g *jobGateway) run(ctx context.Context, change func(*hermes.JobRunRequest)) (hermes.JobRunResult, error) {
	return g.runEvery(ctx, 10*time.Millisecond, change)
}

func (g *jobGateway) runEvery(ctx context.Context, interval time.Duration, change func(*hermes.JobRunRequest)) (hermes.JobRunResult, error) {
	client := g.client
	client.PollInterval = interval
	client.HTTPClient = func(context.Context, domain.RuntimeConnection) (*http.Client, string, error) {
		g.logins++
		return &http.Client{Timeout: 100 * time.Millisecond}, g.URL, nil
	}
	request := hermes.JobRunRequest{Connection: domain.RuntimeConnection{ID: "h", URL: g.URL}, JobID: "j"}
	if change != nil {
		change(&request)
	}
	return client.RunJob(ctx, request)
}

func TestRunJobOutlivesClientTimeoutLostAnswerAndOutage(t *testing.T) {
	for name, trigger := range map[string]func(*jobGateway) func(http.ResponseWriter, *http.Request){
		"answers at the end": func(g *jobGateway) func(http.ResponseWriter, *http.Request) {
			return func(w http.ResponseWriter, _ *http.Request) {
				time.Sleep(400 * time.Millisecond)
				g.end("cron_complete")
				writeJSON(w, map[string]any{"id": "j"})
			}
		},
		"answer lost": func(g *jobGateway) func(http.ResponseWriter, *http.Request) {
			return func(http.ResponseWriter, *http.Request) {
				g.failRuns.Store(3)
				time.AfterFunc(300*time.Millisecond, func() { g.end("cron_complete") })
				panic(http.ErrAbortHandler)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			g := newJobGateway(t)
			g.trigger = trigger(g)
			result, err := g.run(t.Context(), nil)
			if err != nil || result.Run.ID != "new" || g.triggers != 1 {
				t.Fatalf("result = %#v, err = %v, triggers = %d", result, err, g.triggers)
			}
		})
	}
}

func TestRunJobCancellationStopsTheJob(t *testing.T) {
	for _, reason := range []string{"cancelled", "cron_complete"} {
		t.Run(reason, func(t *testing.T) {
			g := newJobGateway(t)
			g.cancelReason = reason
			ctx, cancel := context.WithCancelCause(t.Context())
			time.AfterFunc(100*time.Millisecond, func() { cancel(hermes.ErrCancelled) })
			_, err := g.run(ctx, nil)
			if !errors.Is(err, hermes.ErrCancelled) || errors.Is(err, hermes.ErrUnconfirmed) {
				t.Fatalf("err = %v", err)
			}
		})
	}
}

func TestRunJobFinishedBeforeCancellationKeepsItsResult(t *testing.T) {
	g := newJobGateway(t)
	ctx, cancel := context.WithCancelCause(t.Context())
	g.trigger = func(w http.ResponseWriter, _ *http.Request) {
		// Hide the ending until the cancellation is in place.
		g.failRuns.Store(1 << 20)
		g.end("cron_complete")
		cancel(hermes.ErrCancelled)
		g.failRuns.Store(0)
		writeJSON(w, map[string]any{"id": "j"})
	}
	result, err := g.run(ctx, nil)
	if err != nil || result.Run.ID != "new" || g.triggers != 1 {
		t.Fatalf("result = %#v, err = %v, triggers = %d, want the finished run", result, err, g.triggers)
	}
}

// Hermes 1.1.2 ends the session before it settles the run's verdict, and calls
// the end "cron_complete" whatever the verdict. The job's own status still
// describes the previous run at that moment.
func TestRunJobFollowsTheRunsOwnVerdict(t *testing.T) {
	for _, test := range []struct{ verdict, lastStatus, wantErr string }{
		{"completed", "error", ""},
		{"failed", "ok", "ended with failed"},
	} {
		t.Run(test.verdict, func(t *testing.T) {
			g := newJobGateway(t)
			g.lastStatus = test.lastStatus
			g.trigger = func(w http.ResponseWriter, _ *http.Request) {
				g.mu.Lock()
				g.runs[0]["ended_at"], g.runs[0]["end_reason"] = float64(time.Now().Unix()), "cron_complete"
				g.mu.Unlock()
				time.AfterFunc(80*time.Millisecond, func() { g.settle(test.verdict) })
				writeJSON(w, map[string]any{"id": "j"})
			}
			_, err := g.run(t.Context(), nil)
			if test.wantErr == "" && err != nil || test.wantErr != "" && (err == nil || !strings.Contains(err.Error(), test.wantErr)) {
				t.Fatalf("err = %v, want %q", err, test.wantErr)
			}
			if g.logins != 1 {
				t.Fatalf("logins = %d, want 1: Hermes allows ten a minute", g.logins)
			}
		})
	}
}

// When Hermes dies during a run, it later settles the verdict but never ends
// the session.
func TestRunJobEndsWhenHermesCrashedDuringTheRun(t *testing.T) {
	g := newJobGateway(t)
	g.trigger = func(w http.ResponseWriter, _ *http.Request) {
		g.settle("failed")
		writeJSON(w, map[string]any{"id": "j"})
	}
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	if _, err := g.run(ctx, nil); err == nil || !strings.Contains(err.Error(), "ended with failed") {
		t.Fatalf("err = %v, want the crashed run's failure", err)
	}
	g.trigger = func(w http.ResponseWriter, _ *http.Request) {
		g.end("cron_complete")
		g.settle("completed")
		writeJSON(w, map[string]any{"id": "j"})
	}
	g.runs[0]["id"] = "crashed"
	if _, err := g.run(ctx, func(request *hermes.JobRunRequest) {
		request.Previous = domain.ExternalRun{RuntimeConnectionID: "h", RunID: "j", SessionID: "crashed"}
	}); err != nil || g.triggers != 2 {
		t.Fatalf("err = %v, triggers = %d, want the job started again", err, g.triggers)
	}
}

func TestRunJobGivesUpWhenHermesListsNoRun(t *testing.T) {
	g := newJobGateway(t)
	g.unlisted, g.client.StartWait = true, 50*time.Millisecond
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	if _, err := g.run(ctx, nil); ctx.Err() != nil || err == nil || !hermes.OutcomeUnconfirmed(err.Error()) {
		t.Fatalf("err = %v, want an unconfirmed outcome without waiting for a cancellation", err)
	}
}

// Jobs without an agent have no session: Hermes lists their output, and puts
// the verdict in its title once it is settled.
func TestRunJobAcceptsScriptOnlyJobs(t *testing.T) {
	for label, wantErr := range map[string]bool{"COMPLETED": false, "FAILED": true} {
		t.Run(label, func(t *testing.T) {
			g := newJobGateway(t)
			g.trigger = func(w http.ResponseWriter, _ *http.Request) {
				now := float64(time.Now().Unix())
				g.mu.Lock()
				g.runs[0] = map[string]any{"id": "cron_output:j:1", "started_at": now, "ended_at": now, "title": "# Cron Job"}
				g.mu.Unlock()
				time.AfterFunc(50*time.Millisecond, func() {
					g.mu.Lock()
					defer g.mu.Unlock()
					g.runs[0]["title"] = label + " · # Cron Job"
				})
				writeJSON(w, map[string]any{"id": "j"})
			}
			if _, err := g.run(t.Context(), nil); (err != nil) != wantErr {
				t.Fatalf("err = %v, want failure = %v", err, wantErr)
			}
		})
	}
}

func TestRunJobRetryDoesNotRepeatFinishedWorkAfterAnOutage(t *testing.T) {
	g := newJobGateway(t)
	g.client.OfflineLimit = 30 * time.Millisecond
	g.runs = []map[string]any{{"id": "old", "started_at": float64(time.Now().Unix())}}
	g.end("cron_complete")
	_, err := g.run(t.Context(), func(request *hermes.JobRunRequest) {
		request.Previous = domain.ExternalRun{RuntimeConnectionID: "h", RunID: "j", SessionID: "old"}
		request.OnExternalStarted = func(domain.ExternalRun) error { g.failRuns.Store(1 << 20); return nil }
	})
	if err == nil || !hermes.OutcomeUnconfirmed(err.Error()) || g.triggers != 0 {
		t.Fatalf("err = %v, triggers = %d, want no second start", err, g.triggers)
	}
}

func TestRunJobStopsWaitingForTheTriggerOnceTheRunIsOver(t *testing.T) {
	g := newJobGateway(t)
	released := make(chan struct{})
	g.trigger = func(_ http.ResponseWriter, r *http.Request) {
		g.end("cron_complete")
		<-r.Context().Done()
		close(released)
	}
	if _, err := g.run(t.Context(), nil); err != nil {
		t.Fatal(err)
	}
	select {
	case <-released:
	case <-time.After(2 * time.Second):
		t.Fatal("the trigger request is still open")
	}
}

// The job's own status describes its newest run, so a later failure says
// nothing about the finished run being followed.
func TestRunJobRetryIgnoresALaterFailedRun(t *testing.T) {
	g := newJobGateway(t)
	now := float64(time.Now().Unix())
	g.lastStatus = "error"
	g.runs = []map[string]any{
		{"id": "later", "started_at": now, "ended_at": now, "end_reason": "error"},
		{"id": "old", "started_at": now - 60, "ended_at": now - 30, "end_reason": "cron_complete"},
	}
	result, err := g.run(t.Context(), func(request *hermes.JobRunRequest) {
		request.Previous = domain.ExternalRun{RuntimeConnectionID: "h", RunID: "j", SessionID: "old"}
	})
	if err != nil || result.Run.ID != "old" || g.triggers != 0 {
		t.Fatalf("result = %#v, err = %v, triggers = %d, want the finished run", result, err, g.triggers)
	}
}

func TestRunJobRetryFollowsTheEarlierRun(t *testing.T) {
	for _, session := range []string{"", "old"} {
		for reason, wantTriggers := range map[string]int{"": 0, "cron_complete": 0, "error": 1} {
			t.Run(session+"/"+reason, func(t *testing.T) {
				g := newJobGateway(t)
				g.runs = []map[string]any{{"id": "old", "started_at": float64(time.Now().Unix())}}
				if reason != "" {
					g.end(reason)
				}
				time.AfterFunc(200*time.Millisecond, func() { g.end("cron_complete") })
				_, err := g.run(t.Context(), func(request *hermes.JobRunRequest) {
					request.Previous = domain.ExternalRun{RuntimeConnectionID: "h", RunID: "j", SessionID: session}
					request.PreviousStartedAt = time.Now().Add(-time.Minute)
				})
				if err != nil || g.triggers != wantTriggers {
					t.Fatalf("err = %v, triggers = %d, want %d", err, g.triggers, wantTriggers)
				}
			})
		}
	}
}

// Hermes cancels whatever run of the job is live. Once the followed run is
// over, that can only be somebody else's, such as a scheduled one.
func TestRunJobCancellationSparesALaterRun(t *testing.T) {
	g := newJobGateway(t)
	now := float64(time.Now().Unix())
	g.runs = []map[string]any{
		{"id": "scheduled", "started_at": now, "cron_execution_id": "e2"},
		{"id": "old", "started_at": now - 60, "ended_at": now - 1, "end_reason": "cron_complete", "cron_execution_id": "e1"},
	}
	ctx, cancel := context.WithCancelCause(t.Context())
	time.AfterFunc(50*time.Millisecond, func() { cancel(hermes.ErrCancelled) })
	time.AfterFunc(150*time.Millisecond, func() {
		g.mu.Lock()
		defer g.mu.Unlock()
		g.runs[1]["execution_outcome"] = map[string]any{"status": "completed"}
	})
	result, err := g.run(ctx, func(request *hermes.JobRunRequest) {
		request.Previous = domain.ExternalRun{RuntimeConnectionID: "h", RunID: "j", SessionID: "old"}
	})
	if err != nil || result.Run.ID != "old" || !g.live() {
		t.Fatalf("result = %#v, err = %v, scheduled run live = %v, want it left alone", result, err, g.live())
	}
}

// Older versions end a cancelled run as "cron_complete" and report no verdict,
// so it cannot be told apart from finished work and counts as cancelled.
func TestRunJobCancellationWithoutAVerdictCountsAsCancelled(t *testing.T) {
	g := newJobGateway(t)
	now := float64(time.Now().Unix())
	g.runs = []map[string]any{{"id": "old", "started_at": now}}
	ctx, cancel := context.WithCancelCause(t.Context())
	time.AfterFunc(50*time.Millisecond, func() {
		g.failRuns.Store(1 << 20)
		cancel(hermes.ErrCancelled)
		g.mu.Lock()
		g.runs[0]["ended_at"], g.runs[0]["end_reason"] = now, "cron_complete"
		g.mu.Unlock()
		g.failRuns.Store(0)
	})
	_, err := g.run(ctx, func(request *hermes.JobRunRequest) {
		request.Previous = domain.ExternalRun{RuntimeConnectionID: "h", RunID: "j", SessionID: "old"}
	})
	if !errors.Is(err, hermes.ErrCancelled) {
		t.Fatalf("err = %v, want a cancellation", err)
	}
}

// The followed run can end, and a scheduled one start, after Redline last read
// the runs. Hermes names the live run, so the cancellation must check it.
func TestRunJobCancellationSparesARunRedlineHasNotSeen(t *testing.T) {
	g := newJobGateway(t)
	g.liveExecutions = true
	now := float64(time.Now().Unix())
	g.runs = []map[string]any{{"id": "old", "started_at": now - 60, "cron_execution_id": "e1"}}
	ctx, cancel := context.WithCancelCause(t.Context())
	time.AfterFunc(50*time.Millisecond, func() {
		g.mu.Lock()
		defer g.mu.Unlock()
		g.runs[0]["ended_at"], g.runs[0]["end_reason"] = now, "cron_complete"
		g.runs[0]["execution_outcome"] = map[string]any{"status": "completed"}
		g.runs = append(g.runs, map[string]any{"id": "scheduled", "started_at": now, "cron_execution_id": "e2"})
		cancel(hermes.ErrCancelled)
	})
	result, err := g.runEvery(ctx, time.Minute, func(request *hermes.JobRunRequest) {
		request.Previous = domain.ExternalRun{RuntimeConnectionID: "h", RunID: "j", SessionID: "old"}
	})
	if err != nil || result.Run.ID != "old" || !g.live() {
		t.Fatalf("result = %#v, err = %v, scheduled run live = %v, want it left alone", result, err, g.live())
	}
}

func TestRunJobCancellationStopsTheLiveRunHermesNames(t *testing.T) {
	g := newJobGateway(t)
	g.liveExecutions = true
	ctx, cancel := context.WithCancelCause(t.Context())
	time.AfterFunc(50*time.Millisecond, func() { cancel(hermes.ErrCancelled) })
	if _, err := g.run(ctx, nil); !errors.Is(err, hermes.ErrCancelled) || errors.Is(err, hermes.ErrUnconfirmed) || g.live() {
		t.Fatalf("err = %v, live = %v, want the run stopped", err, g.live())
	}
}

// Redline stopped before it recorded which run it started. A later run that
// failed must not hide the one that did the work.
func TestRunJobRetryWithoutASessionFindsFinishedWorkBehindAFailedRun(t *testing.T) {
	now := float64(time.Now().Unix())
	run := func(id string, age float64, verdict string) map[string]any {
		return map[string]any{"id": id, "started_at": now - age, "ended_at": now - age + 1, "end_reason": "cron_complete",
			"cron_execution_id": "e-" + id, "execution_outcome": map[string]any{"status": verdict}}
	}
	for name, test := range map[string]struct {
		runs         []map[string]any
		wantRun      string
		wantTriggers int
	}{
		"finished, then failed": {[]map[string]any{run("later", 10, "failed"), run("ours", 30, "completed")}, "ours", 0},
		"all failed":            {[]map[string]any{run("later", 10, "failed"), run("ours", 30, "failed")}, "new", 1},
		"finished before":       {[]map[string]any{run("ours", 30, "failed"), run("before", 600, "completed")}, "new", 1},
	} {
		t.Run(name, func(t *testing.T) {
			g := newJobGateway(t)
			g.runs = test.runs
			g.trigger = func(w http.ResponseWriter, _ *http.Request) {
				g.mu.Lock()
				last := g.runs[len(g.runs)-1]
				last["ended_at"], last["execution_outcome"] = now, map[string]any{"status": "completed"}
				g.mu.Unlock()
				writeJSON(w, map[string]any{"id": "j"})
			}
			result, err := g.run(t.Context(), func(request *hermes.JobRunRequest) {
				request.Previous = domain.ExternalRun{RuntimeConnectionID: "h", RunID: "j"}
				request.PreviousStartedAt = time.Now().Add(-time.Minute)
			})
			if err != nil || result.Run.ID != test.wantRun || g.triggers != test.wantTriggers {
				t.Fatalf("run = %q, err = %v, triggers = %d, want %q and %d", result.Run.ID, err, g.triggers, test.wantRun, test.wantTriggers)
			}
		})
	}
}
