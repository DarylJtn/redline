package hermes

import (
	"bytes"
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
	"github.com/croutoncreations/redline/internal/domain"
	_ "modernc.org/sqlite"
)

const (
	defaultDesktopConfig  = "Library/Application Support/Hermes/connection.json"
	defaultDesktopCookies = "Library/Application Support/Hermes/Partitions/hermes-remote-oauth/Cookies"
)

type Profile struct {
	Name        string `json:"name"`
	Path        string `json:"path,omitempty"`
	IsDefault   bool   `json:"is_default,omitempty"`
	Model       string `json:"model,omitempty"`
	Provider    string `json:"provider,omitempty"`
	Description string `json:"description,omitempty"`
}

type Project struct {
	ID          string   `json:"id"`
	Name        string   `json:"name"`
	Description string   `json:"description,omitempty"`
	PrimaryPath string   `json:"primary_path,omitempty"`
	Folders     []string `json:"folders,omitempty"`
}

type ModelProvider struct {
	Slug            string         `json:"slug"`
	Name            string         `json:"name"`
	IsCurrent       bool           `json:"is_current"`
	Models          []string       `json:"models,omitempty"`
	ModelCount      int            `json:"model_count,omitempty"`
	ModelOffset     int            `json:"model_offset,omitempty"`
	ModelsTruncated bool           `json:"models_truncated,omitempty"`
	Authenticated   bool           `json:"authenticated"`
	Capabilities    map[string]any `json:"capabilities,omitempty"`
}

type ProfileOptions struct {
	Profile   Profile         `json:"profile"`
	Projects  []Project       `json:"projects"`
	Providers []ModelProvider `json:"providers"`
	Model     string          `json:"model,omitempty"`
	Provider  string          `json:"provider,omitempty"`
}

type Discovery struct {
	Version        string           `json:"version"`
	ReleaseDate    string           `json:"release_date,omitempty"`
	AuthRequired   bool             `json:"auth_required"`
	AuthProviders  []string         `json:"auth_providers,omitempty"`
	Profiles       []Profile        `json:"profiles"`
	ProfileOptions []ProfileOptions `json:"profile_options"`
	Truncated      bool             `json:"truncated,omitempty"`
}

type DiscoveryOptions struct {
	Profile       string `json:"profile,omitempty"`
	Provider      string `json:"provider,omitempty"`
	IncludeModels bool   `json:"include_models,omitempty"`
	ModelOffset   int    `json:"model_offset,omitempty"`
	ModelLimit    int    `json:"model_limit,omitempty"`
}

type Job struct {
	ID          string         `json:"id"`
	Name        string         `json:"name,omitempty"`
	Prompt      string         `json:"prompt,omitempty"`
	Schedule    map[string]any `json:"schedule,omitempty"`
	Skills      []string       `json:"skills,omitempty"`
	State       string         `json:"state,omitempty"`
	Enabled     bool           `json:"enabled"`
	NextRunAt   string         `json:"next_run_at,omitempty"`
	LastRunAt   string         `json:"last_run_at,omitempty"`
	LastStatus  string         `json:"last_status,omitempty"`
	Model       string         `json:"model,omitempty"`
	Provider    string         `json:"provider,omitempty"`
	Deliver     string         `json:"deliver,omitempty"`
	RunCount    int            `json:"run_count,omitempty"`
	LastError   string         `json:"last_error,omitempty"`
	Description string         `json:"description,omitempty"`
}

const (
	defaultDiscoveryModelLimit = 50
	maxDiscoveryModelLimit     = 200
)

// View returns a bounded discovery representation suitable for APIs and agent
// tools. Raw gateway discovery remains complete so runtime execution can use
// the provider's authoritative catalog.
func (d Discovery) View(options DiscoveryOptions) Discovery {
	profileFilter := strings.TrimSpace(options.Profile)
	providerFilter := strings.TrimSpace(options.Provider)
	offset := max(0, options.ModelOffset)
	limit := options.ModelLimit
	if limit <= 0 {
		limit = defaultDiscoveryModelLimit
	}
	limit = min(limit, maxDiscoveryModelLimit)

	result := d
	result.Profiles = nil
	result.ProfileOptions = nil
	result.Truncated = false
	for _, profile := range d.Profiles {
		if profileFilter == "" || profile.Name == profileFilter {
			result.Profiles = append(result.Profiles, profile)
		}
	}
	for _, profileOptions := range d.ProfileOptions {
		if profileFilter != "" && profileOptions.Profile.Name != profileFilter {
			continue
		}
		view := profileOptions
		view.Providers = nil
		for _, provider := range profileOptions.Providers {
			if providerFilter != "" && provider.Slug != providerFilter {
				continue
			}
			providerView := provider
			providerView.ModelCount = len(provider.Models)
			providerView.Models = nil
			providerView.Capabilities = nil
			providerView.ModelOffset = 0
			if options.IncludeModels {
				start := min(offset, len(provider.Models))
				end := min(start+limit, len(provider.Models))
				providerView.ModelOffset = start
				providerView.Models = append([]string(nil), provider.Models[start:end]...)
				providerView.ModelsTruncated = start > 0 || end < len(provider.Models)
				if len(provider.Capabilities) > 0 {
					providerView.Capabilities = make(map[string]any, len(providerView.Models))
					for _, model := range providerView.Models {
						if capability, ok := provider.Capabilities[model]; ok {
							providerView.Capabilities[model] = capability
						}
					}
				}
			} else {
				providerView.ModelsTruncated = len(provider.Models) > 0
			}
			result.Truncated = result.Truncated || providerView.ModelsTruncated
			view.Providers = append(view.Providers, providerView)
		}
		result.ProfileOptions = append(result.ProfileOptions, view)
	}
	return result
}

type RunRequest struct {
	RunID             string
	Prompt            string
	Connection        domain.RuntimeConnection
	Context           domain.AgentContext
	Model             string
	Provider          string
	OnExternalStarted func(domain.ExternalRun) error
	// Previous is an earlier run of the same task whose outcome is
	// unconfirmed. It is looked up before anything new is started.
	Previous domain.ExternalRun
}

type RunResult struct {
	SessionID string         `json:"session_id"`
	Output    string         `json:"output"`
	Usage     map[string]any `json:"usage,omitempty"`
	Model     string         `json:"model,omitempty"`
	Provider  string         `json:"provider,omitempty"`
}

type JobRunRequest struct {
	Connection        domain.RuntimeConnection
	JobID             string
	OnExternalStarted func(domain.ExternalRun) error
	// Previous is an earlier, unconfirmed run of the same task, started at
	// PreviousStartedAt.
	Previous          domain.ExternalRun
	PreviousStartedAt time.Time
}

type JobRun struct {
	ID               string   `json:"id"`
	StartedAt        float64  `json:"started_at"`
	EndedAt          *float64 `json:"ended_at,omitempty"`
	EndReason        string   `json:"end_reason,omitempty"`
	Model            string   `json:"model,omitempty"`
	BillingProvider  string   `json:"billing_provider,omitempty"`
	InputTokens      int64    `json:"input_tokens,omitempty"`
	OutputTokens     int64    `json:"output_tokens,omitempty"`
	CacheReadTokens  int64    `json:"cache_read_tokens,omitempty"`
	CacheWriteTokens int64    `json:"cache_write_tokens,omitempty"`
	ReasoningTokens  int64    `json:"reasoning_tokens,omitempty"`
	MessageCount     int      `json:"message_count,omitempty"`
	ToolCallCount    int      `json:"tool_call_count,omitempty"`
	Profile          string   `json:"profile,omitempty"`

	// Hermes 1.1.2 settles a run's verdict here, separately from EndedAt and
	// EndReason: EndReason is "cron_complete" for failed and cancelled runs
	// too, and a run whose Hermes crashed gets a verdict but never an end.
	ExecutionID string `json:"cron_execution_id,omitempty"`
	Outcome     *struct {
		Status string `json:"status"`
	} `json:"execution_outcome,omitempty"`
	Title string `json:"title,omitempty"`
}

// scriptRunPrefix marks runs of jobs without an agent. They have no session.
const scriptRunPrefix = "cron_output:"

// verdict is how Hermes says this run ended: completed, failed, cancelled or
// missed. It is empty while undecided and on versions that do not report it.
func (r JobRun) verdict() string {
	if r.Outcome != nil {
		return r.Outcome.Status
	}
	if label, _, ok := strings.Cut(r.Title, " · "); ok && strings.HasPrefix(r.ID, scriptRunPrefix) {
		switch status := strings.ToLower(label); status {
		case "completed", "failed", "cancelled", "missed":
			return status
		}
	}
	return ""
}

// finished is true for a run that did its work, as far as its own record tells.
func (r JobRun) finished() bool {
	return r.verdict() == "completed" || r.verdict() == "" && r.EndedAt != nil && successfulJobEnd(r.EndReason)
}

func (r JobRun) over() bool { return r.ID != "" && (r.EndedAt != nil || r.verdict() != "") }

type JobRunResult struct {
	Job    Job    `json:"job"`
	Run    JobRun `json:"run"`
	Output string `json:"output,omitempty"`
}

type HTTPClientFactory func(context.Context, domain.RuntimeConnection) (*http.Client, string, error)

type Client struct {
	HTTPClient   HTTPClientFactory
	PollInterval time.Duration
	// StartWait bounds waiting for a Gateway that reports it is starting,
	// OfflineLimit how long a started run survives an unreachable Hermes, and
	// StopLimit how long to wait for a stop to be confirmed. Zero: defaults.
	StartWait    time.Duration
	OfflineLimit time.Duration
	StopLimit    time.Duration
}

func (c Client) Discover(ctx context.Context, connection domain.RuntimeConnection) (Discovery, error) {
	httpClient, baseURL, err := c.httpClient(ctx, connection)
	if err != nil {
		return Discovery{}, err
	}
	var status struct {
		Version       string   `json:"version"`
		ReleaseDate   string   `json:"release_date"`
		AuthRequired  bool     `json:"auth_required"`
		AuthProviders []string `json:"auth_providers"`
	}
	if err := getJSON(ctx, httpClient, baseURL+"/api/status", &status); err != nil {
		return Discovery{}, fmt.Errorf("read Hermes status: %w", err)
	}
	var profiles struct {
		Profiles []Profile `json:"profiles"`
	}
	if err := getJSON(ctx, httpClient, baseURL+"/api/profiles", &profiles); err != nil {
		return Discovery{}, fmt.Errorf("list Hermes profiles: %w", err)
	}
	result := Discovery{
		Version: status.Version, ReleaseDate: status.ReleaseDate, AuthRequired: status.AuthRequired,
		AuthProviders: status.AuthProviders, Profiles: profiles.Profiles,
	}
	for _, profile := range profiles.Profiles {
		gateway, err := dialGateway(ctx, httpClient, baseURL, profile.Name, connection)
		if err != nil {
			return Discovery{}, fmt.Errorf("connect Hermes profile %q: %w", profile.Name, err)
		}
		var projectsPayload struct {
			Projects []Project `json:"projects"`
		}
		projectsErr := gateway.call(ctx, "projects.list", map[string]any{}, &projectsPayload)
		var models struct {
			Providers []ModelProvider `json:"providers"`
			Model     string          `json:"model"`
			Provider  string          `json:"provider"`
		}
		modelsErr := gateway.call(ctx, "model.options", map[string]any{}, &models)
		gateway.close()
		if projectsErr != nil {
			return Discovery{}, fmt.Errorf("list Hermes projects for %q: %w", profile.Name, projectsErr)
		}
		if modelsErr != nil {
			return Discovery{}, fmt.Errorf("list Hermes models for %q: %w", profile.Name, modelsErr)
		}
		result.ProfileOptions = append(result.ProfileOptions, ProfileOptions{
			Profile: profile, Projects: projectsPayload.Projects, Providers: models.Providers,
			Model: models.Model, Provider: models.Provider,
		})
	}
	return result, nil
}

func (c Client) ListJobs(ctx context.Context, connection domain.RuntimeConnection) ([]Job, error) {
	httpClient, baseURL, err := c.httpClient(ctx, connection)
	if err != nil {
		return nil, err
	}
	return listJobs(ctx, httpClient, baseURL)
}

func listJobs(ctx context.Context, httpClient *http.Client, baseURL string) ([]Job, error) {
	var gatewayPayload struct {
		Jobs []Job `json:"jobs"`
	}
	err := getJSON(ctx, httpClient, baseURL+"/api/jobs", &gatewayPayload)
	if err == nil {
		if gatewayPayload.Jobs == nil {
			gatewayPayload.Jobs = []Job{}
		}
		return gatewayPayload.Jobs, nil
	}
	if !isHTTPStatus(err, http.StatusNotFound) &&
		!isHTTPStatus(err, http.StatusMethodNotAllowed) {
		return nil, fmt.Errorf("list Hermes jobs: %w", err)
	}
	var desktopJobs []Job
	if err := getJSON(ctx, httpClient, baseURL+"/api/cron/jobs", &desktopJobs); err != nil {
		return nil, fmt.Errorf("list Hermes jobs: gateway API unavailable; desktop cron API: %w", err)
	}
	if desktopJobs == nil {
		desktopJobs = []Job{}
	}
	return desktopJobs, nil
}

// TriggerJob starts a job and returns once Hermes has accepted it. Hermes may
// answer only when the job has ended, so a silent trigger is checked against
// the job's runs instead of being reported as a failure.
func (c Client) TriggerJob(ctx context.Context, connection domain.RuntimeConnection, jobID string) (Job, error) {
	jobID = strings.TrimSpace(jobID)
	if jobID == "" {
		return Job{}, fmt.Errorf("hermes job id is required")
	}
	httpClient, baseURL, err := c.httpClient(ctx, connection)
	if err != nil {
		return Job{}, err
	}
	answer := triggerJob(context.WithoutCancel(ctx), httpClient, baseURL, jobID)
	timer := time.NewTimer(triggerAnswerWait)
	defer timer.Stop()
	select {
	case result := <-answer:
		return result.job, result.err
	case <-ctx.Done():
		return Job{}, ctx.Err()
	case <-timer.C:
	}
	runs, err := listJobRuns(ctx, httpClient, baseURL, jobID)
	if err == nil {
		for _, run := range runs {
			if run.EndedAt == nil {
				return Job{ID: jobID, State: "running", Enabled: true}, nil
			}
		}
	}
	return Job{}, fmt.Errorf("trigger Hermes job %q: %w: Hermes has not answered; check the job before triggering it again", jobID, ErrUnconfirmed)
}

const triggerAnswerWait = 15 * time.Second

type triggerResult struct {
	job Job
	err error
}

// triggerJob sends the trigger in the background and delivers its answer, which
// may come only when the job has ended.
func triggerJob(ctx context.Context, httpClient *http.Client, baseURL, jobID string) <-chan triggerResult {
	answer := make(chan triggerResult, 1)
	postCtx, cancel := context.WithTimeout(ctx, 24*time.Hour)
	go func() {
		defer cancel()
		job, err := postTrigger(postCtx, httpClient, baseURL, jobID)
		answer <- triggerResult{job, err}
	}()
	return answer
}

func postTrigger(ctx context.Context, httpClient *http.Client, baseURL, jobID string) (Job, error) {
	var payload struct {
		Job Job `json:"job"`
	}
	target := baseURL + "/api/jobs/" + url.PathEscape(jobID) + "/run"
	if err := postDetached(ctx, httpClient, target, &payload); err != nil {
		if !isHTTPStatus(err, http.StatusNotFound) &&
			!isHTTPStatus(err, http.StatusMethodNotAllowed) {
			return Job{}, fmt.Errorf("trigger Hermes job %q: %w", jobID, err)
		}
		target = baseURL + "/api/cron/jobs/" + url.PathEscape(jobID) + "/trigger"
		if err := postDetached(ctx, httpClient, target, &payload.Job); err != nil {
			return Job{}, fmt.Errorf("trigger Hermes job %q: gateway API unavailable; desktop cron API: %w", jobID, err)
		}
	}
	if payload.Job.ID == "" {
		return Job{}, fmt.Errorf("hermes returned an empty job id")
	}
	return payload.Job, nil
}

// triggerRejected is true when Hermes answered that it did not start the job.
// A 5xx or a lost connection says nothing about what happened.
func triggerRejected(err error) bool {
	var status httpStatusError
	return errors.As(err, &status) && status.code/100 != 5
}

func (c Client) RunJob(ctx context.Context, request JobRunRequest) (JobRunResult, error) {
	request.JobID = strings.TrimSpace(request.JobID)
	if request.JobID == "" {
		return JobRunResult{}, fmt.Errorf("hermes job id is required")
	}
	httpClient, baseURL, err := c.httpClient(ctx, request.Connection)
	if err != nil {
		return JobRunResult{}, fmt.Errorf("connect to Hermes: %w; no work was started", err)
	}
	before, err := listJobRuns(ctx, httpClient, baseURL, request.JobID)
	if err != nil {
		return JobRunResult{}, fmt.Errorf("read Hermes job baseline: %w; no work was started", err)
	}
	record := func(sessionID string) error {
		if request.OnExternalStarted == nil {
			return nil
		}
		return request.OnExternalStarted(domain.ExternalRun{
			RuntimeConnectionID: request.Connection.ID, RunID: request.JobID, SessionID: sessionID,
		})
	}
	watch := jobWatch{client: c, request: request, httpClient: httpClient, baseURL: baseURL, record: record,
		job: Job{ID: request.JobID}, known: make(map[string]struct{}, len(before)), knownExecutions: make(map[string]struct{}, len(before))}
	for _, run := range before {
		watch.known[run.ID] = struct{}{}
		if run.ExecutionID != "" {
			watch.knownExecutions[run.ExecutionID] = struct{}{}
		}
	}
	if request.Previous.RunID == request.JobID {
		earlierRuns := earlierJobRuns(before, request)
		if len(earlierRuns) == 0 && request.Previous.SessionID != "" {
			return JobRunResult{}, unresolvable(request.Previous, request.OnExternalStarted)
		}
		for _, earlier := range earlierRuns {
			if err := record(earlier.ID); err != nil {
				return JobRunResult{}, fmt.Errorf("record Hermes job session: %w", err)
			}
			watch.tracked = earlier
			result, err := watch.follow(ctx)
			if err == nil || !earlier.over() || ctx.Err() != nil || errors.Is(err, ErrUnconfirmed) {
				return result, err
			}
			// This run is over and failed. Start the job again only when no
			// other candidate did the work.
			watch.tracked, watch.superseded = JobRun{}, false
		}
	}
	if ctx.Err() != nil {
		return JobRunResult{}, fmt.Errorf("%w; no work was started", context.Cause(ctx))
	}
	// Recorded first, so a retry after a crash looks for this run.
	if err := record(""); err != nil {
		return JobRunResult{}, fmt.Errorf("record Hermes job: %w", err)
	}
	// A cancelled run still needs the answer, but nothing does once it is over.
	postCtx, stopPost := context.WithCancel(context.WithoutCancel(ctx))
	defer stopPost()
	watch.answer = triggerJob(postCtx, httpClient, baseURL, request.JobID)
	return watch.follow(ctx)
}

// earlierJobRuns finds the run an unconfirmed attempt started: the recorded
// session, or else every run since that attempt began, because nothing tells
// which of them it started. Finished work comes first, then the newest.
func earlierJobRuns(runs []JobRun, request JobRunRequest) []JobRun {
	var found []JobRun
	since := float64(request.PreviousStartedAt.Unix())
	for _, run := range runs {
		if request.Previous.SessionID != "" {
			if run.ID == request.Previous.SessionID {
				return []JobRun{run}
			}
			continue
		}
		if !run.over() || run.StartedAt >= since {
			found = append(found, run)
		}
	}
	slices.SortStableFunc(found, func(a, b JobRun) int {
		if a.finished() != b.finished() {
			if a.finished() {
				return -1
			}
			return 1
		}
		return cmp.Compare(b.StartedAt, a.StartedAt)
	})
	return found
}

// jobWatch follows one job run to its end. The trigger is sent once, before
// the watch; a lost answer or connection only ever leads to more reading.
type jobWatch struct {
	client     Client
	request    JobRunRequest
	httpClient *http.Client
	baseURL    string
	record     func(sessionID string) error
	job        Job
	known      map[string]struct{}
	// knownExecutions are the executions of the runs in known.
	knownExecutions map[string]struct{}
	// stopping is the execution a cancellation was sent for.
	stopping string
	tracked  JobRun
	// superseded is true once the job has a newer run than the tracked one.
	// The job's own status then describes that newer run.
	superseded bool
	answer     <-chan triggerResult
}

func (w *jobWatch) unconfirmed(err error) error {
	return fmt.Errorf("%w: Hermes job %q may still be running; check its status in Hermes before retrying: %w",
		ErrUnconfirmed, w.request.JobID, err)
}

func (w *jobWatch) follow(ctx context.Context) (JobRunResult, error) {
	interval := orDefault(w.client.PollInterval, 2*time.Second)
	work, cancelled := ctx, ctx.Done()
	var stop, lost error
	var stopBy, lostSince, endedSince time.Time
	startWait := orDefault(w.client.StartWait, defaultStartWait)
	lastContact, lastLive := time.Now(), time.Now()
	for {
		if cancelled != nil && ctx.Err() != nil {
			work, cancelled = context.WithoutCancel(ctx), nil
			stop, stopBy = context.Cause(ctx), time.Now().Add(orDefault(w.client.StopLimit, defaultStopLimit))
		}
		select {
		case result := <-w.answer:
			w.answer = nil
			switch {
			case result.err == nil:
				w.job = result.job
			case errors.Is(result.err, errResponseTooLarge):
				// An oversized 2xx acknowledgement still means the POST was
				// accepted. Monitor the job without trusting the body.
			case triggerRejected(result.err):
				return JobRunResult{}, result.err
			case w.tracked.ID == "":
				lost, lostSince = result.err, time.Now()
			}
		default:
		}
		if stop != nil {
			// Repeated until the run has ended: the first attempt can
			// arrive before Hermes has registered the run.
			if w.ownRunLive(work) {
				_ = postJSON(work, w.httpClient, w.baseURL+"/api/cron/jobs/"+url.PathEscape(w.request.JobID)+"/cancel", &struct{}{})
			}
			if time.Now().After(stopBy) {
				return JobRunResult{Job: w.job, Run: w.tracked}, w.unconfirmed(errors.Join(stop, errors.New("Hermes did not confirm the stop in time")))
			}
		}
		// Read before the runs, so that a run ending in between is seen below.
		idle := false
		if w.answer == nil && time.Since(lastLive) > startWait {
			idle, lastLive = w.idle(work), time.Now()
		}
		runs, err := listJobRuns(work, w.httpClient, w.baseURL, w.request.JobID)
		switch {
		case err == nil:
			lastContact = time.Now()
		case errors.Is(err, errResponseTooLarge):
			return JobRunResult{Job: w.job, Run: w.tracked}, w.unconfirmed(fmt.Errorf("Hermes accepted job %q but monitoring stopped: %w", w.job.ID, err))
		case cancelled != nil && ctx.Err() != nil:
			continue
		case time.Since(lastContact) > orDefault(w.client.OfflineLimit, defaultOfflineLimit):
			return JobRunResult{Job: w.job, Run: w.tracked}, w.unconfirmed(fmt.Errorf("monitor Hermes job: %w", err))
		default:
			sleep(work, cancelled, 5*interval/2)
			// The sign-in may have expired or been lost in a restart.
			if client, baseURL, loginErr := w.client.httpClient(work, w.request.Connection); loginErr == nil {
				w.httpClient, w.baseURL = client, baseURL
			}
			continue
		}
		if w.tracked.ID == "" {
			for _, run := range runs {
				if _, existed := w.known[run.ID]; !existed {
					w.tracked, lost = run, nil
					if err := w.record(run.ID); err != nil {
						return JobRunResult{}, w.unconfirmed(fmt.Errorf("record Hermes job session: %w", err))
					}
					break
				}
			}
		} else {
			for _, run := range runs {
				if run.ID == w.tracked.ID {
					w.tracked = run
					break
				}
			}
		}
		w.superseded = false
		for _, run := range runs {
			if run.ID != w.tracked.ID && run.StartedAt > w.tracked.StartedAt {
				w.superseded = true
			}
		}
		if w.tracked.over() {
			verdict := w.tracked.verdict()
			if endedSince.IsZero() {
				endedSince = time.Now()
			}
			reportsVerdict := w.tracked.ExecutionID != "" || strings.HasPrefix(w.tracked.ID, scriptRunPrefix)
			if verdict == "" && reportsVerdict && time.Since(endedSince) < startWait {
				sleep(work, cancelled, interval) // Hermes settles it just after the end
				continue
			}
			// Without a verdict, a stopped run counts as stopped: its end
			// reason is successful either way.
			if stop != nil && verdict != "completed" {
				return JobRunResult{Job: w.job, Run: w.tracked}, fmt.Errorf("%w (Hermes job run %s ended: %s)", stop, w.tracked.ID, emptyFallback(w.tracked.EndReason, "ended"))
			}
			// The run is over: a cancellation from here on must not lose its result.
			return w.finish(context.WithoutCancel(work), interval)
		}
		if lost != nil && time.Since(lostSince) > startWait {
			return JobRunResult{Job: w.job}, w.unconfirmed(lost)
		}
		if idle {
			return JobRunResult{Job: w.job, Run: w.tracked}, w.unconfirmed(errors.New("Hermes is no longer working on the job and lists no result for it"))
		}
		sleep(work, cancelled, interval)
	}
}

// ownRunLive is true while a cancellation would stop the followed run. Hermes
// cancels whatever run of the job is live, which can be a newer, scheduled one,
// so its live execution is compared first. Versions that do not report it are
// judged by the last known state of the run.
func (w *jobWatch) ownRunLive(ctx context.Context) bool {
	if w.tracked.over() {
		return false
	}
	var jobs []struct {
		ID   string          `json:"id"`
		Live json.RawMessage `json:"live_execution"`
	}
	if err := getJSON(ctx, w.httpClient, w.baseURL+"/api/cron/jobs", &jobs); err != nil {
		// A list too large to read must not make the run impossible to stop.
		return errors.Is(err, errResponseTooLarge)
	}
	for _, job := range jobs {
		if job.ID != w.request.JobID || len(job.Live) == 0 {
			continue
		}
		var live struct {
			ID string `json:"id"`
		}
		if json.Unmarshal(job.Live, &live) != nil || live.ID == "" {
			return false // nothing is running
		}
		if w.tracked.ExecutionID != "" {
			return live.ID == w.tracked.ExecutionID
		}
		// The run is not listed yet, so this is it, unless it was there before.
		if _, existed := w.knownExecutions[live.ID]; existed && w.tracked.ID == "" {
			return false
		}
		if w.stopping == "" {
			w.stopping = live.ID
		}
		return live.ID == w.stopping
	}
	return true
}

// idle is true when Hermes reports that nothing is working on the job. Versions
// that do not report it are never idle.
func (w *jobWatch) idle(ctx context.Context) bool {
	var jobs []struct {
		ID     string          `json:"id"`
		Latest json.RawMessage `json:"latest_execution"`
		Live   json.RawMessage `json:"live_execution"`
	}
	if getJSON(ctx, w.httpClient, w.baseURL+"/api/cron/jobs", &jobs) != nil {
		return false
	}
	for _, job := range jobs {
		if job.ID == w.request.JobID {
			return len(job.Latest) > 0 && string(job.Latest) != "null" && string(job.Live) == "null"
		}
	}
	return false
}

func (w *jobWatch) finish(ctx context.Context, interval time.Duration) (JobRunResult, error) {
	result := JobRunResult{Job: w.job, Run: w.tracked}
	current, err := waitForJobResult(ctx, w.httpClient, w.baseURL, w.job, interval)
	if err != nil {
		return result, fmt.Errorf("read Hermes job result: %w", err)
	}
	result.Job = current
	result.Output, _ = lastAssistantMessage(ctx, w.httpClient, w.baseURL, w.tracked.ID, w.tracked.Profile)
	// The job's status can still describe the run before this one, so it only
	// decides when the run has no verdict of its own.
	verdict := w.tracked.verdict()
	if verdict == "completed" {
		return result, nil
	}
	if verdict != "" {
		reason := verdict
		if !w.superseded && result.Job.LastError != "" {
			reason += ": " + result.Job.LastError
		}
		return result, fmt.Errorf("hermes job %q session %q ended with %s", w.request.JobID, w.tracked.ID, reason)
	}
	if !w.superseded && failedJobStatus(result.Job.LastStatus) {
		return result, fmt.Errorf("hermes job %q session %q failed: %s",
			w.request.JobID, w.tracked.ID, emptyFallback(result.Job.LastError, result.Job.LastStatus))
	}
	if !successfulJobEnd(w.tracked.EndReason) {
		return result, fmt.Errorf("hermes job %q session %q ended with %s",
			w.request.JobID, w.tracked.ID, emptyFallback(w.tracked.EndReason, "unknown status"))
	}
	return result, nil
}

func listJobRuns(
	ctx context.Context,
	client *http.Client,
	baseURL, jobID string,
) ([]JobRun, error) {
	var payload struct {
		Runs []JobRun `json:"runs"`
	}
	escaped := url.PathEscape(jobID)
	err := getJSON(ctx, client, baseURL+"/api/jobs/"+escaped+"/runs?limit=20", &payload)
	if err != nil {
		if !isHTTPStatus(err, http.StatusNotFound) &&
			!isHTTPStatus(err, http.StatusMethodNotAllowed) {
			return nil, err
		}
		if err := getJSON(ctx, client, baseURL+"/api/cron/jobs/"+escaped+"/runs?limit=20", &payload); err != nil {
			return nil, fmt.Errorf("gateway runs API unavailable; desktop cron runs API: %w", err)
		}
	}
	if payload.Runs == nil {
		payload.Runs = []JobRun{}
	}
	return payload.Runs, nil
}

func lastAssistantMessage(
	ctx context.Context,
	client *http.Client,
	baseURL, sessionID, profile string,
) (string, error) {
	var payload struct {
		Messages []struct {
			Role    string `json:"role"`
			Content any    `json:"content"`
		} `json:"messages"`
	}
	// An explicit limit pages from the start unless told otherwise, and long
	// tool output would push the page over the response limit.
	query := url.Values{"limit": {"500"}, "order": {"latest"}, "tool_preview_chars": {"200"}, "inline_images": {"false"}}
	if strings.TrimSpace(profile) != "" {
		query.Set("profile", profile)
	}
	target := baseURL + "/api/sessions/" + url.PathEscape(sessionID) + "/messages?" + query.Encode()
	if err := getJSON(ctx, client, target, &payload); err != nil {
		return "", err
	}
	for index := len(payload.Messages) - 1; index >= 0; index-- {
		message := payload.Messages[index]
		if message.Role != "assistant" {
			continue
		}
		switch content := message.Content.(type) {
		case string:
			if strings.TrimSpace(content) != "" {
				return content, nil
			}
		case []any:
			var parts []string
			for _, item := range content {
				block, ok := item.(map[string]any)
				if !ok {
					continue
				}
				if text, ok := block["text"].(string); ok && strings.TrimSpace(text) != "" {
					parts = append(parts, text)
				}
			}
			if len(parts) > 0 {
				return strings.Join(parts, "\n"), nil
			}
		}
	}
	return "", nil
}

func waitForJobResult(
	ctx context.Context,
	httpClient *http.Client,
	baseURL string,
	previous Job,
	interval time.Duration,
) (Job, error) {
	const attempts = 3
	for attempt := 0; attempt < attempts; attempt++ {
		jobs, err := listJobs(ctx, httpClient, baseURL)
		if err == nil {
			for _, job := range jobs {
				// Hermes Desktop's trigger response may already contain the
				// current run's last_run_at. Once the newly discovered session
				// has ended, a matching job with any last-run timestamp is the
				// result we just observed; waiting for the timestamp to change
				// again leaves the Redline run stuck forever.
				if job.ID == previous.ID && job.LastRunAt != "" {
					return job, nil
				}
			}
		}
		if attempt == attempts-1 {
			break
		}
		timer := time.NewTimer(interval)
		select {
		case <-ctx.Done():
			timer.Stop()
			return Job{}, ctx.Err()
		case <-timer.C:
		}
	}
	// Completed one-shot jobs are removed from Hermes's active job list. The
	// newly tracked session remains authoritative for completion and usage, so
	// retain the trigger response when no refreshed job record survives.
	return previous, nil
}

func failedJobStatus(status string) bool {
	switch strings.ToLower(strings.TrimSpace(status)) {
	case "error", "failed", "failure":
		return true
	default:
		return false
	}
}

func successfulJobEnd(reason string) bool {
	switch strings.ToLower(strings.TrimSpace(reason)) {
	case "cron_complete", "complete", "completed":
		return true
	default:
		return false
	}
}

func emptyFallback(value, fallback string) string {
	if strings.TrimSpace(value) == "" {
		return fallback
	}
	return value
}

func (c Client) Run(ctx context.Context, request RunRequest) (RunResult, error) {
	if strings.TrimSpace(request.Prompt) == "" {
		return RunResult{}, fmt.Errorf("hermes prompt is required")
	}
	gateway, durable, err := c.openGateway(ctx, request.Connection, request.Context.Profile)
	if err != nil {
		return RunResult{}, err
	}
	if request.Previous.SessionID != "" && (!durable || !strings.HasPrefix(request.Previous.RunID, submissionPrefix)) {
		gateway.close()
		return RunResult{}, unresolvable(request.Previous, request.OnExternalStarted)
	}
	if durable {
		return c.runDurable(ctx, request, gateway)
	}
	defer gateway.close()
	// Without this, Hermes tells the agent that nobody can answer an approval
	// and carries on, so the run would look finished. Versions that do not know
	// the method ask anyway.
	err = gateway.call(ctx, "client.capabilities", map[string]any{"server_requests": true}, nil)
	if answer := new(rpcError); err != nil && !errors.As(err, &answer) {
		return RunResult{}, fmt.Errorf("connect to Hermes: %w; no work was started", err)
	}
	create := map[string]any{
		"profile": request.Context.Profile, "cwd": request.Context.WorkingDirectory,
		"source": "redline", "title": "Redline " + request.RunID,
		"close_on_disconnect": false,
	}
	if request.Model != "" && request.Model != "default" {
		create["model"] = request.Model
	}
	if request.Provider != "" {
		create["provider"] = request.Provider
	}
	var session struct {
		SessionID       string `json:"session_id"`
		StoredSessionID string `json:"stored_session_id"`
		Info            struct {
			Model    string `json:"model"`
			Provider string `json:"provider"`
		} `json:"info"`
	}
	if err := gateway.call(ctx, "session.create", create, &session); err != nil {
		return RunResult{}, fmt.Errorf("create Hermes session: %w", err)
	}
	if session.SessionID == "" {
		return RunResult{}, fmt.Errorf("hermes returned an empty session id")
	}
	if request.OnExternalStarted != nil {
		if err := request.OnExternalStarted(domain.ExternalRun{
			RuntimeConnectionID: request.Connection.ID,
			RunID:               request.RunID, SessionID: session.StoredSessionID,
		}); err != nil {
			return RunResult{}, fmt.Errorf("persist Hermes session identity: %w", err)
		}
	}
	if err := gateway.call(ctx, "prompt.submit", map[string]any{
		"session_id": session.SessionID, "text": request.Prompt,
	}, nil); err != nil {
		if answer := new(rpcError); !errors.As(err, &answer) {
			err = fmt.Errorf("%w: %w", ErrUnconfirmed, err)
		}
		return RunResult{}, fmt.Errorf("submit Hermes prompt: %w", err)
	}
	output, err := gateway.waitForCompletion(ctx, session.SessionID)
	if err != nil {
		return RunResult{}, err
	}
	var usage map[string]any
	if err := gateway.call(ctx, "session.usage", map[string]any{"session_id": session.SessionID}, &usage); err != nil {
		return RunResult{}, fmt.Errorf("read Hermes session usage: %w", err)
	}
	info := struct {
		Model    string `json:"model"`
		Provider string `json:"provider"`
		Info     struct {
			Model    string `json:"model"`
			Provider string `json:"provider"`
		} `json:"info"`
	}{
		Model: session.Info.Model, Provider: session.Info.Provider,
	}
	_ = gateway.call(ctx, "session.status", map[string]any{"session_id": session.SessionID}, &info)
	if info.Info.Model != "" {
		info.Model = info.Info.Model
	}
	if info.Info.Provider != "" {
		info.Provider = info.Info.Provider
	}
	return RunResult{
		SessionID: session.StoredSessionID, Output: output, Usage: usage,
		Model: info.Model, Provider: info.Provider,
	}, nil
}

func (c Client) httpClient(ctx context.Context, connection domain.RuntimeConnection) (*http.Client, string, error) {
	factory := c.HTTPClient
	if factory == nil {
		factory = DesktopHTTPClient
	}
	return factory(ctx, connection)
}

type desktopConnectionFile struct {
	Mode   string `json:"mode"`
	Remote struct {
		URL      string `json:"url"`
		AuthMode string `json:"authMode"`
	} `json:"remote"`
}

type credentialDocument struct {
	SessionToken string `json:"session_token"`
	Provider     string `json:"provider"`
	Username     string `json:"username"`
	Password     string `json:"password"`
}

func loadCredential(connection domain.RuntimeConnection) (credentialDocument, error) {
	var data []byte
	switch connection.CredentialSource {
	case "", "hermes_desktop":
		return credentialDocument{}, nil
	case "environment":
		value, ok := os.LookupEnv(connection.CredentialRef)
		if !ok || strings.TrimSpace(value) == "" {
			return credentialDocument{}, fmt.Errorf("hermes credential environment variable %q is empty", connection.CredentialRef)
		}
		data = []byte(value)
	case "file":
		var err error
		info, statErr := os.Stat(connection.CredentialRef)
		if statErr != nil {
			return credentialDocument{}, fmt.Errorf("read Hermes credential file: %w", statErr)
		}
		if info.Mode().Perm()&0o077 != 0 {
			return credentialDocument{}, fmt.Errorf("hermes credential file permissions must not allow group or other access")
		}
		if info.Size() > 64*1024 {
			return credentialDocument{}, fmt.Errorf("hermes credential file exceeds 64 KiB")
		}
		data, err = os.ReadFile(connection.CredentialRef)
		if err != nil {
			return credentialDocument{}, fmt.Errorf("read Hermes credential file: %w", err)
		}
	default:
		return credentialDocument{}, fmt.Errorf("unsupported Hermes credential source %q", connection.CredentialSource)
	}
	var credential credentialDocument
	if err := json.Unmarshal(data, &credential); err != nil {
		return credentialDocument{}, fmt.Errorf("decode Hermes credential: %w", err)
	}
	hasToken := strings.TrimSpace(credential.SessionToken) != ""
	hasPassword := strings.TrimSpace(credential.Username) != "" && credential.Password != ""
	if hasToken == hasPassword {
		return credentialDocument{}, fmt.Errorf("hermes credential must contain either session_token or username and password")
	}
	if hasPassword && credential.Provider == "" {
		credential.Provider = "basic"
	}
	return credential, nil
}

func DiscoverDesktopConnection() (domain.RuntimeConnection, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return domain.RuntimeConnection{}, fmt.Errorf("resolve home directory: %w", err)
	}
	return LoadDesktopConnection(filepath.Join(home, defaultDesktopConfig))
}

func LoadDesktopConnection(path string) (domain.RuntimeConnection, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return domain.RuntimeConnection{}, fmt.Errorf("read Hermes Desktop connection: %w", err)
	}
	var configured desktopConnectionFile
	if err := json.Unmarshal(data, &configured); err != nil {
		return domain.RuntimeConnection{}, fmt.Errorf("decode Hermes Desktop connection: %w", err)
	}
	if configured.Mode != "remote" || strings.TrimSpace(configured.Remote.URL) == "" {
		return domain.RuntimeConnection{}, fmt.Errorf("hermes Desktop does not have a remote Gateway configured")
	}
	if _, err := normalizeBaseURL(configured.Remote.URL); err != nil {
		return domain.RuntimeConnection{}, err
	}
	return domain.RuntimeConnection{
		ID: "hermes-desktop", Runtime: "hermes", Transport: "gateway",
		URL: configured.Remote.URL, CredentialSource: "hermes_desktop",
		DesktopConfigPath: path, MaxConcurrentRuns: 1,
	}, nil
}

func DesktopHTTPClient(ctx context.Context, connection domain.RuntimeConnection) (*http.Client, string, error) {
	baseURL := connection.URL
	configPath := connection.DesktopConfigPath
	if connection.CredentialSource == "hermes_desktop" {
		if configPath == "" {
			discovered, err := DiscoverDesktopConnection()
			if err != nil {
				return nil, "", err
			}
			configPath, baseURL = discovered.DesktopConfigPath, discovered.URL
		}
		if strings.TrimSpace(baseURL) == "" {
			discovered, err := LoadDesktopConnection(configPath)
			if err != nil {
				return nil, "", err
			}
			baseURL = discovered.URL
		}
	}
	normalized, err := normalizeBaseURL(baseURL)
	if err != nil {
		return nil, "", err
	}
	jar, _ := cookiejar.New(nil)
	client := &http.Client{
		Jar:     jar,
		Timeout: 20 * time.Second,
		// The session token is attached by sessionTokenTransport on every
		// outgoing request, not read from the original request's headers, so
		// Go's cross-host Authorization-stripping does not protect it. A
		// malicious or compromised Gateway could otherwise redirect a request
		// to an attacker-controlled host and receive the token. Do not follow
		// redirects at all; no Gateway call in this client legitimately needs one.
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	if connection.CredentialSource == "hermes_desktop" {
		home, _ := os.UserHomeDir()
		cookiesPath := filepath.Join(home, defaultDesktopCookies)
		if configPath != "" {
			cookiesPath = filepath.Join(filepath.Dir(configPath), "Partitions", "hermes-remote-oauth", "Cookies")
		}
		if err := seedDesktopCookies(cookiesPath, normalized, jar); err != nil {
			return nil, "", err
		}
	}
	credential, err := loadCredential(connection)
	if err != nil {
		return nil, "", err
	}
	if credential.SessionToken != "" {
		client.Transport = sessionTokenTransport{token: credential.SessionToken, base: http.DefaultTransport}
	}
	if credential.Username != "" {
		payload, _ := json.Marshal(map[string]string{
			"provider": credential.Provider, "username": credential.Username,
			"password": credential.Password,
		})
		request, _ := http.NewRequestWithContext(ctx, http.MethodPost, normalized+"/auth/password-login", bytes.NewReader(payload))
		request.Header.Set("Content-Type", "application/json")
		response, loginErr := client.Do(request)
		if loginErr != nil {
			return nil, "", fmt.Errorf("authenticate to Hermes Gateway: %w", loginErr)
		}
		defer response.Body.Close()
		if response.StatusCode/100 != 2 {
			return nil, "", fmt.Errorf("authenticate to Hermes Gateway: HTTP %d", response.StatusCode)
		}
	}
	return client, normalized, nil
}

type sessionTokenTransport struct {
	token string
	base  http.RoundTripper
}

func (t sessionTokenTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	cloned := request.Clone(request.Context())
	cloned.Header.Set("X-Hermes-Session-Token", t.token)
	return t.base.RoundTrip(cloned)
}

func seedDesktopCookies(path, baseURL string, jar http.CookieJar) error {
	db, err := sql.Open("sqlite", "file:"+path+"?mode=ro")
	if err != nil {
		return fmt.Errorf("open Hermes Desktop session: %w", err)
	}
	defer db.Close()
	parsed, _ := url.Parse(baseURL)
	rows, err := db.Query(`SELECT name, value, encrypted_value FROM cookies
WHERE host_key = ? AND name IN ('hermes_session_at', 'hermes_session_rt')`, parsed.Hostname())
	if err != nil {
		return fmt.Errorf("read Hermes Desktop session: %w", err)
	}
	defer rows.Close()
	var cookies []*http.Cookie
	for rows.Next() {
		var name, value string
		var encrypted []byte
		if err := rows.Scan(&name, &value, &encrypted); err != nil {
			return fmt.Errorf("scan Hermes Desktop session: %w", err)
		}
		if value == "" && len(encrypted) > 0 {
			return fmt.Errorf("hermes Desktop session is encrypted and cannot be imported; configure a separate Redline credential")
		}
		if value != "" {
			if unquoted, err := strconv.Unquote(value); err == nil {
				value = unquoted
			}
			cookies = append(cookies, &http.Cookie{Name: name, Value: value, Path: "/"})
		}
	}
	if len(cookies) == 0 {
		return fmt.Errorf("hermes Desktop has no authenticated session for %s", parsed.Hostname())
	}
	jar.SetCookies(parsed, cookies)
	return rows.Err()
}

func normalizeBaseURL(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	parsed, err := url.Parse(trimmed)
	if err != nil {
		return "", fmt.Errorf("invalid Hermes Gateway URL %q: %w", trimmed, err)
	}
	if parsed.Host == "" {
		return "", fmt.Errorf("invalid Hermes Gateway URL %q: missing host", trimmed)
	}
	if parsed.Scheme != "http" && parsed.Scheme != "https" {
		return "", fmt.Errorf("invalid Hermes Gateway URL %q: scheme must be http or https, got %q", trimmed, parsed.Scheme)
	}
	parsed.RawQuery, parsed.Fragment = "", ""
	parsed.Path = strings.TrimRight(parsed.Path, "/")
	return strings.TrimRight(parsed.String(), "/"), nil
}

// maxGatewayResponseBytes bounds one Gateway HTTP response. The Gateway URL is
// editable through the API and the Gateway is a remote party, so an unbounded
// decode would let a hostile or compromised endpoint exhaust the service's
// memory. The WebSocket side applies the same idea with SetReadLimit.
const maxGatewayResponseBytes = 16 << 20

var errResponseTooLarge = fmt.Errorf("response exceeds %d bytes", maxGatewayResponseBytes)

func decodeBoundedJSON(body io.Reader, result any) error {
	limited := &io.LimitedReader{R: body, N: maxGatewayResponseBytes + 1}
	err := json.NewDecoder(limited).Decode(result)
	if err == nil {
		// The decoder can stop after the first JSON value, leaving trailing
		// bytes unread. Drain them through the same limiter so they count
		// toward the bound; reading stops at the cap, so memory stays bounded.
		// A read error here is irrelevant: only the byte count matters.
		_, _ = io.Copy(io.Discard, limited)
	}
	if limited.N <= 0 {
		return errResponseTooLarge
	}
	return err
}

func getJSON(ctx context.Context, client *http.Client, target string, result any) error {
	request, _ := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	response, err := client.Do(request)
	if err != nil {
		return fmt.Errorf("GET %s: %w", target, err)
	}
	defer response.Body.Close()
	if response.StatusCode/100 != 2 {
		return newHTTPStatusError(http.MethodGet, target, response)
	}
	if err := decodeBoundedJSON(response.Body, result); err != nil {
		return fmt.Errorf("decode response from GET %s: %w", target, err)
	}
	return nil
}

func postJSON(ctx context.Context, client *http.Client, target string, result any) error {
	request, _ := http.NewRequestWithContext(ctx, http.MethodPost, target, nil)
	response, err := client.Do(request)
	if err != nil {
		return fmt.Errorf("POST %s: %w", target, err)
	}
	defer response.Body.Close()
	if response.StatusCode/100 != 2 {
		return newHTTPStatusError(http.MethodPost, target, response)
	}
	if err := decodeBoundedJSON(response.Body, result); err != nil {
		return fmt.Errorf("decode response from POST %s: %w", target, err)
	}
	return nil
}

// httpStatusError carries enough detail to act on a non-2xx Gateway response:
// which request failed and what the Gateway said about it. isHTTPStatus type-asserts
// on it directly, so it must keep being returned unwrapped by getJSON/postJSON.
type httpStatusError struct {
	method string
	target string
	code   int
	body   string
}

func newHTTPStatusError(method, target string, response *http.Response) httpStatusError {
	const maxBody = 2048
	body, _ := io.ReadAll(io.LimitReader(response.Body, maxBody))
	return httpStatusError{
		method: method,
		target: target,
		code:   response.StatusCode,
		body:   strings.TrimSpace(string(body)),
	}
}

func (e httpStatusError) Error() string {
	if e.body == "" {
		return fmt.Sprintf("%s %s: HTTP %d", e.method, e.target, e.code)
	}
	return fmt.Sprintf("%s %s: HTTP %d: %s", e.method, e.target, e.code, e.body)
}

func isHTTPStatus(err error, code int) bool {
	status, ok := err.(httpStatusError)
	return ok && status.code == code
}

type rpcFrame struct {
	JSONRPC string          `json:"jsonrpc,omitempty"`
	ID      string          `json:"id,omitempty"`
	Method  string          `json:"method,omitempty"`
	Params  json.RawMessage `json:"params,omitempty"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *struct {
		Code    int             `json:"code"`
		Message string          `json:"message"`
		Data    json.RawMessage `json:"data"`
	} `json:"error,omitempty"`
}

type gatewayClient struct {
	ctx     context.Context
	cancel  context.CancelFunc
	socket  *websocket.Conn
	mu      sync.Mutex
	next    int
	pending map[string]chan rpcFrame
	events  chan rpcFrame
	errs    chan error
	// attached and turns belong to durableRun: whether this connection is
	// subscribed to the session, and the turns it had open at that point.
	attached bool
	turns    []receipt
}

func dialGateway(
	ctx context.Context,
	client *http.Client,
	baseURL, profile string,
	connection domain.RuntimeConnection,
) (*gatewayClient, error) {
	queryKey, queryValue := "ticket", ""
	credential, err := loadCredential(connection)
	if err != nil {
		return nil, err
	}
	if credential.SessionToken != "" {
		queryKey, queryValue = "token", credential.SessionToken
	} else {
		request, _ := http.NewRequestWithContext(ctx, http.MethodPost, baseURL+"/api/auth/ws-ticket", nil)
		response, requestErr := client.Do(request)
		if requestErr != nil {
			return nil, fmt.Errorf("mint Hermes WebSocket ticket: %w", requestErr)
		}
		defer response.Body.Close()
		if response.StatusCode/100 != 2 {
			return nil, fmt.Errorf("mint Hermes WebSocket ticket: HTTP %d", response.StatusCode)
		}
		var ticket struct {
			Ticket string `json:"ticket"`
		}
		if decodeErr := decodeBoundedJSON(response.Body, &ticket); decodeErr != nil {
			return nil, fmt.Errorf("decode Hermes WebSocket ticket: %w", decodeErr)
		}
		if ticket.Ticket == "" {
			return nil, fmt.Errorf("hermes WebSocket ticket response was missing the ticket field")
		}
		queryValue = ticket.Ticket
	}
	parsed, _ := url.Parse(baseURL)
	if parsed.Scheme == "https" {
		parsed.Scheme = "wss"
	} else {
		parsed.Scheme = "ws"
	}
	parsed.Path = strings.TrimRight(parsed.Path, "/") + "/api/ws"
	query := parsed.Query()
	query.Set(queryKey, queryValue)
	if profile != "" {
		query.Set("profile", profile)
	}
	parsed.RawQuery = query.Encode()
	socket, _, err := websocket.Dial(ctx, parsed.String(), nil)
	if err != nil {
		return nil, fmt.Errorf("open Hermes WebSocket at %s: %s", parsed.Host, redactDialError(err, queryValue))
	}
	socket.SetReadLimit(4 << 20)
	readCtx, cancel := context.WithCancel(context.Background())
	gateway := &gatewayClient{
		ctx: readCtx, cancel: cancel, socket: socket, pending: make(map[string]chan rpcFrame),
		events: make(chan rpcFrame, 64), errs: make(chan error, 1),
	}
	go gateway.readLoop()
	return gateway, nil
}

// redactDialError describes a failed WebSocket dial without the request URL,
// whose query carries the session token or ticket. net/http quotes that URL
// percent-encoded, so replacing the raw credential alone would miss it. The
// result is flattened to text so no caller can unwrap back to the URL.
func redactDialError(err error, credential string) string {
	var requestErr *url.Error
	if errors.As(err, &requestErr) {
		err = requestErr.Err
	}
	// The underlying cause can still echo what the Gateway sent back.
	return strings.NewReplacer(
		credential, "[REDACTED]",
		url.QueryEscape(credential), "[REDACTED]",
	).Replace(err.Error())
}

func (g *gatewayClient) call(ctx context.Context, method string, params any, result any) error {
	g.mu.Lock()
	g.next++
	id := fmt.Sprintf("redline-%d", g.next)
	response := make(chan rpcFrame, 1)
	g.pending[id] = response
	g.mu.Unlock()
	defer func() {
		g.mu.Lock()
		delete(g.pending, id)
		g.mu.Unlock()
	}()
	if err := wsjson.Write(ctx, g.socket, map[string]any{
		"jsonrpc": "2.0", "id": id, "method": method, "params": params,
	}); err != nil {
		return fmt.Errorf("send Hermes RPC %s: %w", method, err)
	}
	select {
	case frame := <-response:
		if frame.Error != nil {
			answer := &rpcError{Method: method, Code: frame.Error.Code, Message: frame.Error.Message}
			_ = json.Unmarshal(frame.Error.Data, &answer.Data)
			return answer
		}
		if result != nil && len(frame.Result) > 0 {
			if err := json.Unmarshal(frame.Result, result); err != nil {
				return fmt.Errorf("decode Hermes RPC %s: %w", method, err)
			}
		}
		return nil
	case err := <-g.errs:
		return err
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (g *gatewayClient) waitForCompletion(ctx context.Context, sessionID string) (string, error) {
	interrupt := func() error {
		stopCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
		defer cancel()
		return g.call(stopCtx, "session.interrupt", map[string]any{"session_id": sessionID}, nil)
	}
	stopped := func(reason error) error {
		if err := interrupt(); err != nil {
			return fmt.Errorf("%w; %w: stopping session %s failed: %w", reason, ErrUnconfirmed, sessionID, err)
		}
		return reason
	}
	for {
		select {
		case frame := <-g.events:
			if prompt, ok := personRequest(frame, sessionID); ok {
				g.denyLegacy(ctx, frame, sessionID)
				return "", stopped(prompt.refusal())
			}
			if frame.ID != "" {
				// A request for something only the Hermes app has, such as
				// its preview window.
				_ = wsjson.Write(ctx, g.socket, map[string]any{
					"jsonrpc": "2.0", "id": frame.ID,
					"error": map[string]any{"code": -32601, "message": "not supported by Redline"},
				})
				continue
			}
			var event struct {
				Type      string `json:"type"`
				SessionID string `json:"session_id"`
				Payload   struct {
					Text    string `json:"text"`
					Message string `json:"message"`
					Status  string `json:"status"`
				} `json:"payload"`
			}
			if json.Unmarshal(frame.Params, &event) != nil || event.SessionID != sessionID {
				continue
			}
			switch event.Type {
			case "message.complete":
				if status := event.Payload.Status; status == "error" || status == "interrupted" {
					return "", fmt.Errorf("hermes run ended with %s: %s", status, event.Payload.Text)
				}
				return event.Payload.Text, nil
			case "error":
				return "", fmt.Errorf("hermes run failed: %s", event.Payload.Message)
			}
		case err := <-g.errs:
			return "", fmt.Errorf("%w: connection to session %s was lost: %w", ErrUnconfirmed, sessionID, err)
		case <-ctx.Done():
			return "", stopped(context.Cause(ctx))
		}
	}
}

// denyLegacy refuses an approval on the older wire, which asks either with a
// request to answer or with an event naming a request_id.
func (g *gatewayClient) denyLegacy(ctx context.Context, frame rpcFrame, sessionID string) {
	callCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	switch {
	case frame.Method == "approval":
		_ = wsjson.Write(callCtx, g.socket, map[string]any{
			"jsonrpc": "2.0", "id": frame.ID, "result": map[string]any{"choice": "deny"},
		})
	case frame.Method == "event" && strings.Contains(string(frame.Params), `"approval.request"`):
		var event struct {
			Payload struct {
				RequestID string `json:"request_id"`
			} `json:"payload"`
		}
		_ = json.Unmarshal(frame.Params, &event)
		answer := map[string]any{"session_id": sessionID, "choice": "deny"}
		if event.Payload.RequestID != "" {
			answer["request_id"] = event.Payload.RequestID
		}
		_ = g.call(callCtx, "approval.respond", answer, nil)
	}
}

func (g *gatewayClient) readLoop() {
	for {
		var frame rpcFrame
		if err := wsjson.Read(g.ctx, g.socket, &frame); err != nil {
			select {
			case g.errs <- err:
			default:
			}
			return
		}
		if frame.ID != "" && frame.Method == "" {
			g.mu.Lock()
			target := g.pending[frame.ID]
			g.mu.Unlock()
			if target != nil {
				target <- frame
			}
		} else if frame.Method != "" && !streamingEvent(frame) {
			select {
			case g.events <- frame:
			case <-g.ctx.Done():
				return
			}
		}
	}
}

// streamingEvent is true for a turn's token and progress events. Nothing here
// uses them, and a long turn sends enough to fill the event buffer and block
// the replies behind them.
func streamingEvent(frame rpcFrame) bool {
	var event struct {
		Type string `json:"type"`
	}
	if frame.Method != "event" || json.Unmarshal(frame.Params, &event) != nil {
		return false
	}
	switch strings.SplitN(event.Type, ".", 2)[0] {
	case "thinking", "reasoning", "tool", "agent", "sessions", "platforms", "projects", "session":
		return true
	}
	return event.Type == "message.delta" || event.Type == "message.start"
}

func (g *gatewayClient) close() {
	g.cancel()
	_ = g.socket.Close(websocket.StatusNormalClosure, "redline completed")
}
