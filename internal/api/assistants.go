package api

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/croutoncreations/redline/internal/apiclient"
	"github.com/croutoncreations/redline/internal/domain"
	"github.com/croutoncreations/redline/internal/mcpserver"
	"github.com/croutoncreations/redline/internal/store"
	"github.com/google/uuid"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const (
	// maxAssistantDrafts is how many drafts one assistant may add in 24 hours.
	maxAssistantDrafts     = 20
	maxAssistantNameRunes  = 40
	maxAssistantTitleRunes = 200
	maxAssistantPrompt     = 64 * 1024
	maxAssistantRuns       = 100
)

// newAssistantMux holds everything an assistant key can reach. ServeHTTP sends
// assistants here and never to the main mux, so a route added there later is
// closed to them unless it is also added here.
func (s *Server) newAssistantMux() *http.ServeMux {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/tasks", s.assistantTasks)
	mux.HandleFunc("GET /v1/tasks/{task}", s.assistantTask)
	mux.HandleFunc("POST /v1/tasks", s.assistantCreateDraft)
	mux.HandleFunc("GET /v1/runs", s.assistantRuns)
	mux.HandleFunc("GET /v1/runs/{run}", s.assistantRun)
	mux.HandleFunc("GET /v1/profiles", s.assistantProfiles)
	mux.HandleFunc("/mcp", s.assistantMCP)
	mux.HandleFunc("/", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusForbidden, problem{Error: "assistant keys can only read jobs and add drafts"})
	})
	return mux
}

type assistantTaskView struct {
	ID                 string           `json:"id"`
	Name               string           `json:"name"`
	Prompt             string           `json:"prompt,omitempty"`
	Priority           int              `json:"priority"`
	ExecutionProfileID string           `json:"execution_profile_id"`
	Type               domain.TaskType  `json:"type"`
	State              domain.TaskState `json:"state"`
	Enabled            bool             `json:"enabled"`
	CancelledAt        *time.Time       `json:"cancelled_at,omitempty"`
	LastStartedAt      *time.Time       `json:"last_started_at,omitempty"`
	LastCompletedAt    *time.Time       `json:"last_completed_at,omitempty"`
	CreatedAt          time.Time        `json:"created_at"`
}

func viewAssistantTask(task domain.Task, prompt bool) assistantTaskView {
	view := assistantTaskView{
		ID: task.ID, Name: task.Name, Priority: task.Priority, ExecutionProfileID: task.ExecutionProfileID,
		Type: task.Type, State: task.State, Enabled: task.Enabled, CancelledAt: task.CancelledAt,
		LastStartedAt: task.LastStartedAt, LastCompletedAt: task.LastCompletedAt, CreatedAt: task.CreatedAt,
	}
	if prompt {
		view.Prompt = task.Prompt
	}
	return view
}

// assistantRunView leaves out log paths, the workspace and session IDs.
type assistantRunView struct {
	ID                 string          `json:"id"`
	TaskID             string          `json:"task_id"`
	ExecutionProfileID string          `json:"execution_profile_id,omitempty"`
	State              domain.RunState `json:"state"`
	StartedAt          time.Time       `json:"started_at"`
	CompletedAt        *time.Time      `json:"completed_at,omitempty"`
	ExitCode           *int            `json:"exit_code,omitempty"`
	Error              string          `json:"error,omitempty"`
	Summary            string          `json:"summary,omitempty"` // the job's final message
}

func viewAssistantRun(run domain.Run, summary bool) assistantRunView {
	view := assistantRunView{
		ID: run.ID, TaskID: run.TaskID, ExecutionProfileID: run.ExecutionProfileID, State: run.State,
		StartedAt: run.StartedAt, CompletedAt: run.CompletedAt, ExitCode: run.ExitCode,
	}
	if summary {
		view.Error, view.Summary = run.Error, run.Summary
	}
	return view
}

func (s *Server) assistantTasks(w http.ResponseWriter, r *http.Request) {
	tasks, err := s.store.ListTasks(r.Context())
	if err != nil {
		writeError(w, err)
		return
	}
	views := make([]assistantTaskView, 0, len(tasks))
	for _, task := range tasks {
		views = append(views, viewAssistantTask(task, false))
	}
	writeJSON(w, http.StatusOK, views)
}

func (s *Server) assistantTask(w http.ResponseWriter, r *http.Request) {
	task, err := s.store.GetTask(r.Context(), r.PathValue("task"))
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, viewAssistantTask(task, true))
}

func (s *Server) assistantRuns(w http.ResponseWriter, r *http.Request) {
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	if limit <= 0 || limit > maxAssistantRuns {
		limit = maxAssistantRuns
	}
	runs, err := s.store.ListRuns(r.Context(), limit)
	if err != nil {
		writeError(w, err)
		return
	}
	views := make([]assistantRunView, 0, len(runs))
	for _, run := range runs {
		views = append(views, viewAssistantRun(run, false))
	}
	writeJSON(w, http.StatusOK, views)
}

func (s *Server) assistantRun(w http.ResponseWriter, r *http.Request) {
	run, err := s.store.GetRun(r.Context(), r.PathValue("run"))
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, viewAssistantRun(run, true))
}

func (s *Server) assistantProfiles(w http.ResponseWriter, r *http.Request) {
	type view struct {
		ID          string `json:"id"`
		HarnessType string `json:"harness_type"`
		Model       string `json:"model,omitempty"`
		Repository  string `json:"repository,omitempty"`
	}
	views := []view{}
	for _, id := range requestPrincipal(r).assistant.Profiles {
		profile, err := s.store.GetProfile(r.Context(), id)
		if errors.Is(err, store.ErrNotFound) || (err == nil && unsandboxedProfile(profile)) {
			continue
		}
		if err != nil {
			writeError(w, err)
			return
		}
		views = append(views, view{profile.ID, profile.HarnessType, profile.Model, profile.Repository})
	}
	writeJSON(w, http.StatusOK, views)
}

// assistantCreateDraft accepts only a name, instructions and a profile.
// decodeJSON refuses any other field, so a caller cannot ask for an enabled
// job, a prompt file, a schedule or a chosen ID.
func (s *Server) assistantCreateDraft(w http.ResponseWriter, r *http.Request) {
	assistant := requestPrincipal(r).assistant
	var request struct {
		Name               string `json:"name"`
		Prompt             string `json:"prompt"`
		ExecutionProfileID string `json:"execution_profile_id"`
	}
	if err := decodeJSON(r, &request); err != nil {
		writeJSON(w, http.StatusBadRequest, problem{Error: err.Error()})
		return
	}
	name := cleanLabel(request.Name, maxAssistantTitleRunes)
	if name == "" || strings.TrimSpace(request.Prompt) == "" {
		writeJSON(w, http.StatusBadRequest, problem{Error: "name and prompt are required"})
		return
	}
	if len(request.Prompt) > maxAssistantPrompt {
		writeJSON(w, http.StatusBadRequest, problem{Error: fmt.Sprintf("prompt exceeds %d bytes", maxAssistantPrompt)})
		return
	}
	if !slices.Contains(assistant.Profiles, request.ExecutionProfileID) {
		writeJSON(w, http.StatusForbidden, problem{Error: "this key may only use these execution profiles: " + strings.Join(assistant.Profiles, ", ")})
		return
	}
	profile, err := s.store.GetProfile(r.Context(), request.ExecutionProfileID)
	if errors.Is(err, store.ErrNotFound) {
		writeJSON(w, http.StatusBadRequest, problem{Error: "execution_profile_id is not configured"})
		return
	}
	if err != nil {
		writeError(w, err)
		return
	}
	// Checked again here because the owner may edit a profile after allowing it.
	if unsandboxedProfile(profile) {
		writeJSON(w, http.StatusForbidden, problem{Error: "assistant keys cannot use a profile that runs without a sandbox"})
		return
	}
	task := domain.Task{
		ID: uuid.NewString(),
		// The name says who wrote it, so it is plain at approval time.
		Name:   "[" + assistant.Name + "] " + name,
		Prompt: request.Prompt, ExecutionProfileID: profile.ID,
		Type: domain.OneOff, State: domain.Disabled,
	}
	if _, err := s.chooseSharing(r.Context(), &task, nil); err != nil {
		writeError(w, err)
		return
	}
	// Never let sharing widen the choice beyond this key's own profiles.
	for _, id := range task.AllowedProfileIDs {
		shared, err := s.store.GetProfile(r.Context(), id)
		if err != nil {
			writeError(w, err)
			return
		}
		if !slices.Contains(assistant.Profiles, id) || unsandboxedProfile(shared) {
			task.AllowedProfileIDs = nil
			break
		}
	}
	now := s.now()
	err = s.store.ReserveAssistantDraft(r.Context(), assistant.ID, task.ID, now, now.Add(-24*time.Hour), maxAssistantDrafts)
	if errors.Is(err, store.ErrDraftLimit) {
		writeJSON(w, http.StatusTooManyRequests, problem{Error: fmt.Sprintf("this key has already added %d drafts in the last 24 hours", maxAssistantDrafts)})
		return
	}
	if err != nil {
		writeError(w, err)
		return
	}
	if err := s.store.CreateTask(r.Context(), task, now); err != nil {
		writeError(w, err)
		return
	}
	created, err := s.store.GetTask(r.Context(), task.ID)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, viewAssistantTask(created, true))
}

// unsandboxedProfile recognises the harness options that switch off sandboxing
// or permission checks. It backs up the per-key list of allowed profiles.
func unsandboxedProfile(profile domain.ExecutionProfile) bool {
	for _, value := range append([]string{profile.HarnessCommand}, profile.HarnessArgs...) {
		value = strings.ToLower(value)
		for _, marker := range []string{"danger-full-access", "dangerously", "bypasspermissions", "--yolo"} {
			if strings.Contains(value, marker) {
				return true
			}
		}
	}
	return false
}

// assistantMCP serves the assistant tools to an MCP client on another machine
// or in another container. Every tool call goes back through assistantMux as
// the same assistant, so the tools can do nothing the key itself cannot.
func (s *Server) assistantMCP(w http.ResponseWriter, r *http.Request) {
	caller := requestPrincipal(r)
	client := apiclient.Client{BaseURL: "http://redline.internal", HTTPClient: &http.Client{
		Transport: roundTripFunc(func(request *http.Request) (*http.Response, error) {
			request = request.WithContext(context.WithValue(request.Context(), principalContextKey{}, caller))
			if request.Body == nil {
				request.Body = http.NoBody
			}
			recorder := &responseBuffer{header: http.Header{}, code: http.StatusOK}
			s.assistantMux.ServeHTTP(recorder, request)
			return &http.Response{
				StatusCode: recorder.code, Header: recorder.header, Request: request,
				Body: io.NopCloser(&recorder.body), ContentLength: int64(recorder.body.Len()),
			}, nil
		}),
	}}
	// Stateless: every request is checked against the key again, so revoking
	// it takes effect at once.
	mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server {
		return mcpserver.NewAssistant(client)
	}, &mcp.StreamableHTTPOptions{Stateless: true, JSONResponse: true}).ServeHTTP(w, r)
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

type responseBuffer struct {
	header http.Header
	code   int
	body   bytes.Buffer
}

func (b *responseBuffer) Header() http.Header         { return b.header }
func (b *responseBuffer) WriteHeader(code int)        { b.code = code }
func (b *responseBuffer) Write(p []byte) (int, error) { return b.body.Write(p) }

func (s *Server) createAssistant(w http.ResponseWriter, r *http.Request) {
	var request struct {
		Name     string   `json:"name"`
		Profiles []string `json:"profiles"`
	}
	if err := decodeJSON(r, &request); err != nil {
		writeJSON(w, http.StatusBadRequest, problem{Error: err.Error()})
		return
	}
	name := cleanLabel(request.Name, maxAssistantNameRunes)
	if name == "" || len(request.Profiles) == 0 {
		writeJSON(w, http.StatusBadRequest, problem{Error: "name and at least one execution profile are required"})
		return
	}
	for _, id := range request.Profiles {
		profile, err := s.store.GetProfile(r.Context(), id)
		if errors.Is(err, store.ErrNotFound) {
			writeJSON(w, http.StatusBadRequest, problem{Error: fmt.Sprintf("execution profile %q is not configured", id)})
			return
		}
		if err != nil {
			writeError(w, err)
			return
		}
		if unsandboxedProfile(profile) {
			writeJSON(w, http.StatusBadRequest, problem{Error: fmt.Sprintf("execution profile %q runs without a sandbox and cannot be given to an assistant", id)})
			return
		}
	}
	secret := make([]byte, 32)
	if _, err := rand.Read(secret); err != nil {
		writeError(w, fmt.Errorf("generate assistant key: %w", err))
		return
	}
	token := base64.RawURLEncoding.EncodeToString(secret)
	item := store.Assistant{ID: uuid.NewString(), Name: name, Profiles: request.Profiles, CreatedAt: s.now().UTC()}
	if err := s.store.CreateAssistant(r.Context(), item, deviceTokenHash(token), s.sessionIssuer()); err != nil {
		writeError(w, err)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusCreated, struct {
		Token     string          `json:"token"`
		Assistant store.Assistant `json:"assistant"`
	}{token, item})
}

func (s *Server) listAssistants(w http.ResponseWriter, r *http.Request) {
	items, err := s.store.Assistants(r.Context())
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, items)
}

func (s *Server) revokeAssistant(w http.ResponseWriter, r *http.Request) {
	if err := s.store.RevokeAssistant(r.Context(), r.PathValue("id"), s.now().UTC()); err != nil {
		writeError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
