package hermes

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/croutoncreations/redline/internal/domain"
)

// ErrUnconfirmed marks a run whose work Hermes may have accepted without
// Redline learning how it ended. The next run of the same task must look the
// work up in Hermes instead of starting it again.
var ErrUnconfirmed = errors.New("Hermes outcome unconfirmed")

// ErrRefused marks a run stopped because Hermes asked a person something.
// Nobody watches a dispatched run, so Redline refuses and never approves.
var ErrRefused = errors.New("Hermes needed a person")

// ErrCancelled is the cancellation cause of a run stopped through Redline.
var ErrCancelled = errors.New("run cancelled")

// OutcomeUnconfirmed reports whether a stored run error leaves open what
// happened in Hermes: ErrUnconfirmed, or Redline itself stopped mid-run.
func OutcomeUnconfirmed(runError string) bool {
	return strings.Contains(runError, ErrUnconfirmed.Error()) ||
		runError == "service restarted while run was active"
}

const (
	// submissionPrefix marks external run ids that Hermes also knows as the
	// idempotency key of the submitted prompt.
	submissionPrefix = "redline:"

	defaultStartWait    = 90 * time.Second
	defaultOfflineLimit = 10 * time.Minute
	defaultStopLimit    = 2 * time.Minute
	callTimeout         = 60 * time.Second
	maxReconnectDelay   = 15 * time.Second
)

func orDefault(value, fallback time.Duration) time.Duration {
	if value > 0 {
		return value
	}
	return fallback
}

// rpcError is an answer from Hermes, as opposed to a lost connection.
type rpcError struct {
	Method  string
	Code    int
	Message string
	Data    struct {
		Reason string   `json:"reason"`
		Field  string   `json:"field"`
		Detail string   `json:"detail"`
		Fields []string `json:"fields"`
	}
}

func (e *rpcError) Error() string {
	text := fmt.Sprintf("hermes RPC %s: %s", e.Method, e.Message)
	if fields := append(append([]string(nil), e.Data.Fields...), e.Data.Field); strings.Join(fields, "") != "" {
		text += " (" + strings.Trim(strings.Join(fields, ", "), ", ") + ")"
	}
	if e.Data.Detail != "" {
		text += ": " + e.Data.Detail
	}
	return text
}

func rpcReason(err error) string {
	var answer *rpcError
	if !errors.As(err, &answer) {
		return ""
	}
	return emptyFallback(answer.Data.Reason, answer.Message)
}

// refusedByHermes is true for a final answer. A lost connection and the
// reasons Hermes gives while it restarts are worth another attempt.
func refusedByHermes(err error) bool {
	switch rpcReason(err) {
	case "", "runtime_draining", "runtime_retired", "storage_unavailable":
		return false
	}
	return true
}

// personPrompt is a question only a person can answer.
type personPrompt struct {
	Kind        string `json:"kind"`
	ID          string `json:"prompt_id"`
	Generation  int    `json:"execution_generation"`
	Command     string `json:"command"`
	Description string `json:"description"`
	Question    string `json:"question"`
	Optional    bool   `json:"optional"`
}

func (p personPrompt) refusal() error {
	subject := p.Kind
	if detail := emptyFallback(p.Description, p.Question); detail != "" {
		subject += " (" + detail + ")"
	}
	if p.Command != "" {
		subject += " for: " + p.Command
	}
	if len(subject) > 500 {
		subject = strings.ToValidUTF8(subject[:500], "") + "..."
	}
	return fmt.Errorf("%w: it asked for %s. Nobody is available, so Redline refused and stopped the session", ErrRefused, subject)
}

// personRequest reads a question from an event or a server-to-client request.
func personRequest(frame rpcFrame, sessionID string) (personPrompt, bool) {
	var params struct {
		personPrompt
		Type      string       `json:"type"`
		SessionID string       `json:"session_id"`
		Payload   personPrompt `json:"payload"`
	}
	if json.Unmarshal(frame.Params, &params) != nil || params.SessionID != sessionID {
		return personPrompt{}, false
	}
	if frame.Method == "event" {
		prompt := params.Payload
		switch params.Type {
		case "approval.request", "clarify.request", "sudo.request", "secret.request":
			prompt.Kind = strings.TrimSuffix(params.Type, ".request")
			return prompt, true
		}
		return personPrompt{}, false
	}
	switch frame.Method {
	case "approval", "clarify", "sudo", "secret", "vault.unlock_prompt", "vault.code", "vault.save_login":
		params.Kind = frame.Method
		return params.personPrompt, true
	}
	return personPrompt{}, false
}

type receipt struct {
	AdmissionID string `json:"admission_id"`
	Status      string `json:"status"`
	Outcome     string `json:"outcome"`
	Result      *struct {
		FinalResponse string `json:"final_response"`
		Error         any    `json:"error"`
	} `json:"result"`
	Usage map[string]any `json:"usage"`
}

// durableRun follows one prompt on a Gateway that keeps durable receipts
// (Hermes 1.x with dashboard.sessions: gateway). Every request that starts
// something carries the same key on each attempt, so repeating it after a lost
// reply returns the first result instead of starting the work again.
type durableRun struct {
	client    Client
	request   RunRequest
	gateway   *gatewayClient
	key       string
	sessionID string
	admission string
	adopted   bool // key and session belong to an earlier, unconfirmed run
	submitted bool // the prompt may have reached Hermes
	stop      error
	stopSent  bool
}

func (c Client) runDurable(ctx context.Context, request RunRequest, gateway *gatewayClient) (RunResult, error) {
	run := &durableRun{client: c, request: request, gateway: gateway}
	defer func() { run.disconnect() }()
	if request.Previous.SessionID != "" {
		run.key, run.sessionID = request.Previous.RunID, request.Previous.SessionID
		run.adopted, run.submitted = true, true
	} else {
		run.fresh()
	}
	return run.follow(ctx)
}

func (r *durableRun) fresh() {
	r.key, r.sessionID, r.admission = submissionPrefix+r.request.RunID, "", ""
	r.adopted, r.submitted = false, false
	if r.gateway != nil {
		// This connection is subscribed to the earlier session, not to the
		// one that must be created now.
		r.gateway.attached = false
	}
}

func (r *durableRun) disconnect() {
	if r.gateway != nil {
		r.gateway.close()
		r.gateway = nil
	}
	r.stopSent = false
}

func (r *durableRun) fail(err error) error {
	if !r.submitted {
		return fmt.Errorf("%w; no work was started", err)
	}
	if r.stop != nil {
		err = errors.Join(r.stop, err)
	}
	return fmt.Errorf("%w: session %s may still be working; check it in Hermes. Retrying looks this session up and does not start the work twice: %w",
		ErrUnconfirmed, r.sessionID, err)
}

func (r *durableRun) follow(ctx context.Context) (RunResult, error) {
	interval := orDefault(r.client.PollInterval, 5*time.Second)
	work, cancelled := ctx, ctx.Done()
	var stopBy time.Time
	lastContact, delay := time.Now(), time.Second
	stopping := func(reason error) {
		if r.stop == nil {
			r.stop, stopBy = reason, time.Now().Add(orDefault(r.client.StopLimit, defaultStopLimit))
		}
	}
	for {
		if cancelled != nil && ctx.Err() != nil {
			// Keep talking to Hermes after the cancellation: the remote
			// turn has to be stopped, not only the wait for it.
			work, cancelled = context.WithoutCancel(ctx), nil
			stopping(context.Cause(ctx))
		}
		if r.stop != nil && !r.submitted {
			return RunResult{}, r.fail(r.stop)
		}
		if r.stop != nil && time.Now().After(stopBy) {
			return RunResult{}, r.fail(errors.New("Hermes did not confirm the stop in time"))
		}
		state, err := r.advance(work, stopping)
		switch {
		case err == nil:
			lastContact, delay = time.Now(), time.Second
		case cancelled != nil && ctx.Err() != nil:
			r.disconnect()
			continue
		case r.adopted && rpcReason(err) == "not_found":
			return RunResult{}, unresolvable(r.request.Previous, r.request.OnExternalStarted)
		case refusedByHermes(err) || errors.Is(err, errPersist):
			return RunResult{}, r.fail(err)
		default:
			r.disconnect()
			limit := orDefault(r.client.OfflineLimit, defaultOfflineLimit)
			if !r.submitted {
				limit = min(limit, orDefault(r.client.StartWait, defaultStartWait))
			}
			if time.Since(lastContact) > limit {
				return RunResult{}, r.fail(fmt.Errorf("Hermes has been unreachable for %s: %w", limit, err))
			}
			sleep(work, cancelled, delay)
			delay = min(2*delay, maxReconnectDelay)
			continue
		}
		switch state.Status {
		case "terminal":
			if r.adopted && r.stop == nil && state.Outcome != "completed" {
				// The earlier attempt is over and did not finish the work.
				r.fresh()
				continue
			}
			return r.finish(work, state)
		case "unknown":
			return RunResult{}, r.fail(errors.New("Hermes restarted during the work and cannot tell how far it got"))
		}
		// From here on this run is waiting for the turn itself, so a failed
		// ending is this run's result rather than a reason to start over.
		r.adopted = false
		r.await(cancelled, interval, stopping)
	}
}

func sleep(ctx context.Context, cancelled <-chan struct{}, delay time.Duration) {
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-timer.C:
	case <-cancelled:
	case <-ctx.Done():
	}
}

// await returns at the next poll, or early when Hermes reports something.
func (r *durableRun) await(cancelled <-chan struct{}, interval time.Duration, stopping func(error)) {
	timer := time.NewTimer(interval)
	defer timer.Stop()
	for {
		select {
		case <-timer.C:
			return
		case <-cancelled:
			return
		case err := <-r.gateway.errs:
			r.gateway.errs <- err // the next call reports it
			return
		case frame := <-r.gateway.events:
			if prompt, ok := personRequest(frame, r.sessionID); ok && !prompt.Optional {
				stopping(prompt.refusal())
				r.deny(prompt)
				return
			}
			if completedSession(frame) == r.sessionID {
				// The receipt settles just after the event.
				timer.Reset(min(interval, 200*time.Millisecond))
			}
		}
	}
}

func completedSession(frame rpcFrame) string {
	var event struct {
		Type      string `json:"type"`
		SessionID string `json:"session_id"`
	}
	if frame.Method != "event" || json.Unmarshal(frame.Params, &event) != nil || event.Type != "message.complete" {
		return ""
	}
	return event.SessionID
}

// deny refuses an approval at once. Its failure is harmless: the turn is
// stopped next, and Hermes itself refuses an approval nobody answers.
func (r *durableRun) deny(prompt personPrompt) {
	if prompt.Kind == "approval" && prompt.ID != "" {
		_ = r.call(context.Background(), "approval.respond", map[string]any{
			"session_id": r.sessionID, "execution_generation": prompt.Generation,
			"prompt_id": prompt.ID, "choice": "deny",
		}, nil)
	}
}

func (r *durableRun) call(ctx context.Context, method string, params, result any) error {
	ctx, cancel := context.WithTimeout(ctx, callTimeout)
	defer cancel()
	return r.gateway.call(ctx, method, params, result)
}

var errPersist = errors.New("persist Hermes session identity")

func (r *durableRun) record() error {
	if r.request.OnExternalStarted == nil {
		return nil
	}
	if err := r.request.OnExternalStarted(domain.ExternalRun{
		RuntimeConnectionID: r.request.Connection.ID, RunID: r.key, SessionID: r.sessionID,
	}); err != nil {
		return fmt.Errorf("%w: %w", errPersist, err)
	}
	return nil
}

// advance reconnects if needed, makes sure the prompt is submitted exactly
// once, passes on a stop, and returns the current receipt.
func (r *durableRun) advance(ctx context.Context, stopping func(error)) (receipt, error) {
	if r.gateway == nil {
		httpClient, baseURL, err := r.client.httpClient(ctx, r.request.Connection)
		if err != nil {
			return receipt{}, err
		}
		dialCtx, cancel := context.WithTimeout(ctx, callTimeout)
		defer cancel()
		if r.gateway, err = dialGateway(dialCtx, httpClient, baseURL, r.request.Context.Profile, r.request.Connection); err != nil {
			r.gateway = nil
			return receipt{}, err
		}
	}
	if !r.gateway.attached {
		if err := r.attach(ctx, stopping); err != nil {
			return receipt{}, err
		}
	}
	if r.admission == "" && r.stop == nil {
		if err := r.submit(ctx); err != nil {
			return receipt{}, err
		}
	}
	if r.stop != nil && !r.stopSent {
		target := map[string]any{"session_id": r.sessionID, "admission_id": r.admission}
		if r.admission == "" {
			target = map[string]any{"session_id": r.sessionID, "input_id": r.key}
		}
		var stopped receipt
		if err := r.call(ctx, "prompt.cancel", target, &stopped); err != nil && !refusedByHermes(err) {
			return receipt{}, err
		}
		if r.admission == "" {
			r.admission = stopped.AdmissionID
		}
		r.stopSent = true
		if stopped.Status == "terminal" {
			return stopped, nil
		}
	}
	var state receipt
	err := r.call(ctx, "prompt.receipt", map[string]any{
		"session_id": r.sessionID, "admission_id": r.admission,
	}, &state)
	return state, err
}

// attach creates the session, or subscribes again to the one already created.
func (r *durableRun) attach(ctx context.Context, stopping func(error)) error {
	if r.sessionID == "" {
		create := map[string]any{
			// "tool" is Hermes' label for sessions opened by integrations.
			"source": "tool", "title": "Redline " + r.request.RunID, "request_id": r.key,
		}
		for name, value := range map[string]string{
			"profile": r.request.Context.Profile, "cwd": r.request.Context.WorkingDirectory,
			"provider": r.request.Provider, "model": r.request.Model,
		} {
			if value != "" && (name != "model" || value != "default") {
				create[name] = value
			}
		}
		var session struct {
			SessionID string `json:"session_id"`
		}
		if err := r.call(ctx, "session.create", create, &session); err != nil {
			return fmt.Errorf("create Hermes session: %w", err)
		}
		if session.SessionID == "" {
			return &rpcError{Method: "session.create", Message: "empty session id"}
		}
		r.sessionID = session.SessionID
		r.gateway.attached = true
		return r.record()
	}
	var snapshot struct {
		Pending []receipt      `json:"pending"`
		Prompts []personPrompt `json:"prompts"`
		Open    []struct {
			ID     string          `json:"id"`
			Method string          `json:"method"`
			Params json.RawMessage `json:"params"`
		} `json:"open_requests"`
	}
	if err := r.call(ctx, "session.resume", map[string]any{
		"session_id": r.sessionID, "omit_messages": true,
	}, &snapshot); err != nil {
		return fmt.Errorf("reopen Hermes session %s: %w", r.sessionID, err)
	}
	r.gateway.attached = true
	r.gateway.turns = snapshot.Pending
	for _, prompt := range snapshot.Prompts {
		if !prompt.Optional {
			stopping(prompt.refusal())
			r.deny(prompt)
		}
	}
	for _, open := range snapshot.Open {
		if prompt, ok := personRequest(rpcFrame{Method: open.Method, Params: open.Params}, r.sessionID); ok {
			stopping(prompt.refusal())
		}
	}
	if r.adopted {
		return r.record()
	}
	return nil
}

func (r *durableRun) submit(ctx context.Context) error {
	r.submitted = true
	var accepted receipt
	err := r.call(ctx, "prompt.submit", map[string]any{
		"session_id": r.sessionID, "text": r.request.Prompt, "submission_id": r.key,
	}, &accepted)
	if r.adopted && rpcReason(err) == "admission_conflict" {
		// The task's prompt was edited since, so this is new work. It must
		// still not run beside the old one.
		for _, pending := range r.gateway.turns {
			if pending.Status == "queued" || pending.Status == "started" {
				return fmt.Errorf("the task's previous session %s is still working on the earlier prompt: %w", r.sessionID, err)
			}
		}
		r.fresh()
		if err := r.attach(ctx, nil); err != nil {
			return err
		}
		return r.submit(ctx)
	}
	if err != nil {
		return fmt.Errorf("submit Hermes prompt: %w", err)
	}
	if accepted.AdmissionID == "" {
		return &rpcError{Method: "prompt.submit", Message: "no admission receipt"}
	}
	r.admission = accepted.AdmissionID
	return nil
}

// finish turns a terminal receipt into this run's result.
func (r *durableRun) finish(ctx context.Context, state receipt) (RunResult, error) {
	// Work that finished before the stop reached Hermes is finished: failing it
	// would drop its result and let a retry repeat it. A refused question still
	// fails the run. An adopted session may belong to an earlier prompt, which
	// only a retry can tell.
	finished := state.Outcome == "completed" && !errors.Is(r.stop, ErrRefused)
	if finished && r.stop != nil && r.adopted {
		return RunResult{}, r.fail(errors.New("the earlier session has finished; retry to collect its result"))
	}
	if r.stop != nil && !finished {
		return RunResult{SessionID: r.sessionID}, fmt.Errorf("%w (Hermes session %s ended: %s)", r.stop, r.sessionID, state.Outcome)
	}
	// The turn is over, so a cancellation from here on must not lose its result.
	r.stop, ctx = nil, context.WithoutCancel(ctx)
	full, stats, err := r.result(ctx)
	if err != nil && !finished {
		return RunResult{}, r.fail(fmt.Errorf("read Hermes result: %w", err))
	}
	result := RunResult{SessionID: r.sessionID, Usage: turnUsage(full.Usage, stats)}
	result.Model, _ = stats["model"].(string)
	result.Provider, _ = stats["provider"].(string)
	if err != nil {
		// The result carries the turn's whole transcript, which can be too
		// large to read. The work is still done, so read only its last message.
		result.Output = r.lastMessage(ctx)
	}
	var reason string
	if full.Result != nil {
		result.Output = full.Result.FinalResponse
		if full.Result.Error != nil {
			reason = fmt.Sprint(full.Result.Error)
		}
	}
	if state.Outcome != "completed" {
		return result, fmt.Errorf("hermes session %s ended with %s: %s", r.sessionID,
			emptyFallback(state.Outcome, "an unknown outcome"), emptyFallback(reason, "no reason given"))
	}
	return result, nil
}

func (r *durableRun) lastMessage(ctx context.Context) string {
	httpClient, baseURL, err := r.client.httpClient(ctx, r.request.Connection)
	if err == nil {
		var text string
		if text, err = lastAssistantMessage(ctx, httpClient, baseURL, r.sessionID, r.request.Context.Profile); err == nil && text != "" {
			return text
		}
	}
	return "Hermes finished this work, but its answer could not be read. Open session " + r.sessionID + " in Hermes."
}

// turnUsage prefers the session's counters: a receipt counts cached input as
// ordinary input. They are used only while they describe this one turn.
func turnUsage(turn, session map[string]any) map[string]any {
	if len(turn) > 0 && turn["input_tokens"] != session["prompt_tokens"] {
		return turn
	}
	if _, ok := session["cache_read_tokens"]; !ok {
		if len(turn) > 0 {
			return turn
		}
		return session
	}
	return map[string]any{
		"input": session["input_tokens"], "output": session["output_tokens"],
		"cache_read": session["cache_read_tokens"], "cache_write": session["cache_write_tokens"],
		"reasoning": session["reasoning_tokens"],
	}
}

func (r *durableRun) result(ctx context.Context) (receipt, map[string]any, error) {
	var lastErr error
	var stats map[string]any
	for attempt := range 4 {
		if attempt > 0 {
			r.disconnect()
			sleep(ctx, nil, time.Duration(attempt)*time.Second)
		}
		if _, err := r.advance(ctx, func(error) {}); err != nil {
			lastErr = err
			continue
		}
		_ = r.call(ctx, "session.stats", map[string]any{"session_id": r.sessionID}, &stats)
		var full receipt
		if err := r.call(ctx, "prompt.receipt", map[string]any{
			"session_id": r.sessionID, "admission_id": r.admission, "include_result": true,
		}, &full); err != nil {
			lastErr = err
			continue
		}
		return full, stats, nil
	}
	return receipt{}, stats, lastErr
}

// openGateway connects and reports whether the Gateway keeps durable receipts.
// Hermes starts its session gateway on demand and closes accepted sockets until
// it is up. Nothing has been sent by then, so waiting is safe. A Hermes that
// refuses the connection or the sign-in fails immediately.
func (c Client) openGateway(ctx context.Context, connection domain.RuntimeConnection, profile string) (*gatewayClient, bool, error) {
	deadline := time.Now().Add(orDefault(c.StartWait, defaultStartWait))
	for {
		gateway, durable, err := c.probeGateway(ctx, connection, profile)
		if err == nil {
			return gateway, durable, nil
		}
		if !errors.Is(err, errGatewayStarting) || time.Now().After(deadline) {
			return nil, false, fmt.Errorf("connect to Hermes: %w; no work was started", err)
		}
		sleep(ctx, nil, 2*time.Second)
		if ctx.Err() != nil {
			return nil, false, fmt.Errorf("connect to Hermes: %w; no work was started", context.Cause(ctx))
		}
	}
}

var errGatewayStarting = errors.New("the Hermes gateway is not ready")

func (c Client) probeGateway(ctx context.Context, connection domain.RuntimeConnection, profile string) (*gatewayClient, bool, error) {
	httpClient, baseURL, err := c.httpClient(ctx, connection)
	if err != nil {
		return nil, false, err
	}
	ctx, cancel := context.WithTimeout(ctx, callTimeout)
	defer cancel()
	gateway, err := dialGateway(ctx, httpClient, baseURL, profile, connection)
	if err != nil {
		return nil, false, err
	}
	var described struct {
		Capabilities []string `json:"capabilities"`
	}
	err = gateway.call(ctx, "runtime.describe", map[string]any{}, &described)
	var answer *rpcError
	if err != nil && (!errors.As(err, &answer) || !refusedByHermes(err)) {
		gateway.close()
		return nil, false, fmt.Errorf("%w: %w", errGatewayStarting, err)
	}
	// Older versions, and dashboard.sessions: legacy, do not know the method.
	for _, capability := range described.Capabilities {
		if capability == "durable-admission-v1" {
			return gateway, true, nil
		}
	}
	return gateway, false, nil
}

// unresolvable stops the first retry of work that this Hermes cannot look up.
// It records the old session on this run, so a second retry, made after the
// message was read, starts the work again.
func unresolvable(previous domain.ExternalRun, record func(domain.ExternalRun) error) error {
	if record != nil {
		if err := record(domain.ExternalRun{RuntimeConnectionID: previous.RuntimeConnectionID, SessionID: previous.SessionID}); err != nil {
			return err
		}
	}
	return fmt.Errorf("the previous run's Hermes session %s may have done this work, and Hermes cannot confirm it. Check it in Hermes; retrying once more starts the work again",
		emptyFallback(previous.SessionID, "(unknown)"))
}

// postDetached sends one POST without the client's 20-second limit: Hermes may
// answer a job trigger only when the job has ended.
func postDetached(ctx context.Context, client *http.Client, target string, result any) error {
	patient := *client
	patient.Timeout = 0
	return postJSON(ctx, &patient, target, result)
}
