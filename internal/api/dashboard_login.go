package api

import (
	"errors"
	"html/template"
	"math"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/croutoncreations/redline/internal/dashboardpassword"
	"github.com/croutoncreations/redline/internal/store"
)

// A session made with the password carries one of these prefixes, so nothing
// extra is stored. The dot cannot appear in other tokens, and the stored hash
// covers the prefix, so a client cannot add or swap one.
const (
	lastingLoginPrefix = "login."
	briefLoginPrefix   = "brief." // forgotten when the browser closes
)

func isPasswordSession(token string) bool {
	return strings.HasPrefix(token, lastingLoginPrefix) || strings.HasPrefix(token, briefLoginPrefix)
}

const (
	freeLoginFailures = 5
	maxLoginWait      = 15 * time.Minute
	loginMemory       = time.Hour
	maxLoginClients   = 1024
)

// loginLimiter slows down password guessing from each address. It is guarded
// by Server.passwordMu, so parallel guesses cannot slip through together.
type loginLimiter struct{ clients map[string]loginFailures }

type loginFailures struct {
	count       int
	last, until time.Time
}

func (l *loginLimiter) wait(client string, now time.Time) time.Duration {
	return max(0, l.clients[client].until.Sub(now))
}

func (l *loginLimiter) fail(client string, now time.Time) {
	if l.clients == nil {
		l.clients = map[string]loginFailures{}
	}
	for key, entry := range l.clients {
		if now.Sub(entry.last) > loginMemory {
			delete(l.clients, key)
		}
	}
	entry := l.clients[client]
	entry.count++
	entry.last = now
	if extra := entry.count - freeLoginFailures; extra >= 0 {
		entry.until = now.Add(min(maxLoginWait, time.Minute<<min(extra, 10)))
	}
	l.clients[client] = entry
}

func (l *loginLimiter) clear(client string) { delete(l.clients, client) }

// key is the address without its port. With far more addresses than a home has,
// newcomers share one limit so the map cannot keep growing.
func (l *loginLimiter) key(address string) string {
	host, _, err := net.SplitHostPort(address)
	if err != nil {
		host = address
	}
	if _, known := l.clients[host]; !known && len(l.clients) >= maxLoginClients {
		return "other"
	}
	return host
}

// login serves the sign-in page and checks the password. It runs before the
// authentication gate; the host and cross-origin checks have already passed.
func (s *Server) login(w http.ResponseWriter, r *http.Request, current principal) {
	next := r.URL.Query().Get("next")
	if !isDashboardPath(next) {
		next = "/"
	}
	switch r.Method {
	case http.MethodGet, http.MethodHead:
		if current.valid() {
			http.Redirect(w, r, next, http.StatusSeeOther)
			return
		}
		s.serveDashboardSignIn(w, r, http.StatusOK, next, "")
		return
	case http.MethodPost:
	default:
		w.Header().Set("Allow", "GET, HEAD, POST")
		writeJSON(w, http.StatusMethodNotAllowed, problem{Error: "method not allowed"})
		return
	}
	if !loopbackHost(r.Host) && requestScheme(r) != "https" && !s.allowsLANHTTP(r) {
		writeJSON(w, http.StatusBadRequest, problem{Error: "signing in to Redline from another device requires HTTPS"})
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 4<<10)
	if err := r.ParseForm(); err != nil {
		s.serveDashboardSignIn(w, r, http.StatusBadRequest, next, "That could not be read. Please try again.")
		return
	}
	token, wait, err := s.passwordSession(r, r.PostForm.Get("password"), r.PostForm.Get("remember") != "")
	switch {
	case errors.Is(err, store.ErrNotFound):
		// No password is set, so the page explains how to set one.
		s.serveDashboardSignIn(w, r, http.StatusConflict, next, "")
	case err != nil:
		writeError(w, err)
	case wait > 0:
		w.Header().Set("Retry-After", strconv.Itoa(int(math.Ceil(wait.Seconds()))))
		minutes := int(math.Ceil(wait.Minutes()))
		message := "Too many wrong passwords. Try again in " + strconv.Itoa(minutes) + " minutes."
		if minutes == 1 {
			message = "Too many wrong passwords. Try again in a minute."
		}
		s.serveDashboardSignIn(w, r, http.StatusTooManyRequests, next, message)
	case token == "":
		s.serveDashboardSignIn(w, r, http.StatusUnauthorized, next, "Wrong password.")
	default:
		// The new session replaces the one this browser already had.
		if current.viaCookie && current.deviceID != "" {
			if err := s.store.RevokeDeviceSession(r.Context(), current.deviceID, s.now().UTC()); err != nil {
				writeError(w, err)
				return
			}
		}
		s.setDashboardSessionCookie(w, r, token)
		http.Redirect(w, r, next, http.StatusSeeOther)
	}
}

// passwordSession returns an empty token for a wrong password and a positive
// wait when the address must slow down. The lock also covers creating the
// session, so a password change cannot miss a sign-in that is under way, and
// keeps the memory used by hashing to one check at a time.
func (s *Server) passwordSession(r *http.Request, password string, remember bool) (string, time.Duration, error) {
	s.passwordMu.Lock()
	defer s.passwordMu.Unlock()
	hash, err := s.store.DashboardPasswordHash(r.Context())
	if err != nil {
		return "", 0, err
	}
	client := s.loginAttempts.key(r.RemoteAddr)
	if wait := s.loginAttempts.wait(client, s.now()); wait > 0 {
		return "", wait, nil
	}
	ok, err := dashboardpassword.Matches(hash, password)
	if err != nil {
		return "", 0, err
	}
	if !ok {
		s.loginAttempts.fail(client, s.now())
		return "", 0, nil
	}
	s.loginAttempts.clear(client)
	prefix := briefLoginPrefix
	if remember {
		prefix = lastingLoginPrefix
	}
	token, _, err := s.newPrefixedDeviceSession(r, prefix, browserName(r.UserAgent()), "browser")
	return token, 0, err
}

func (s *Server) setDashboardPassword(w http.ResponseWriter, r *http.Request) {
	var request struct {
		Password string `json:"password"`
	}
	if err := decodeBoundedJSON(r, &request, 4<<10); err != nil {
		// The decoder's message could quote part of the password.
		writeJSON(w, http.StatusBadRequest, problem{Error: "request body must be an object with a password"})
		return
	}
	if err := dashboardpassword.Validate(request.Password); err != nil {
		writeJSON(w, http.StatusBadRequest, problem{Error: err.Error()})
		return
	}
	s.replaceDashboardPassword(w, r, request.Password)
}

func (s *Server) clearDashboardPassword(w http.ResponseWriter, r *http.Request) {
	s.replaceDashboardPassword(w, r, "")
}

func (s *Server) replaceDashboardPassword(w http.ResponseWriter, r *http.Request, password string) {
	s.passwordMu.Lock()
	defer s.passwordMu.Unlock()
	hash := ""
	if password != "" {
		var err error
		if hash, err = dashboardpassword.Hash(password); err != nil {
			writeError(w, err)
			return
		}
	}
	if err := s.store.ReplaceDashboardPassword(r.Context(), hash, s.now().UTC()); err != nil {
		writeError(w, err)
		return
	}
	s.loginAttempts = loginLimiter{}
	w.WriteHeader(http.StatusNoContent)
}

// managesDevices is true for the owner and for browsers signed in with the
// password. A paired device can see and end only its own session.
func managesDevices(p principal) bool {
	return p.owner || (p.deviceID != "" && isPasswordSession(p.token))
}

func (s *Server) devicesPage(w http.ResponseWriter, r *http.Request) {
	current := requestPrincipal(r)
	sessions, err := s.store.ActiveDeviceSessions(r.Context(), s.sessionIssuer())
	if err != nil {
		writeError(w, err)
		return
	}
	type device struct {
		ID, Name, Kind, SignedIn, LastUsed string
		Current                            bool
	}
	view := struct {
		Devices []device
		Manages bool
	}{Manages: managesDevices(current)}
	const layout = "2 Jan 2006, 15:04 UTC"
	for _, session := range sessions {
		if !view.Manages && session.ID != current.deviceID {
			continue
		}
		view.Devices = append(view.Devices, device{
			ID: session.ID, Name: session.Name, Kind: session.Kind, Current: session.ID == current.deviceID,
			SignedIn: session.CreatedAt.UTC().Format(layout), LastUsed: session.LastUsedAt.UTC().Format(layout),
		})
	}
	s.setSignInPageHeaders(w)
	_ = devicesTemplate.Execute(w, view)
}

func (s *Server) signOutDevice(w http.ResponseWriter, r *http.Request) {
	current, id := requestPrincipal(r), r.PathValue("id")
	if id != current.deviceID && !managesDevices(current) {
		writeJSON(w, http.StatusForbidden, problem{Error: "this device can only sign itself out"})
		return
	}
	if err := s.store.RevokeDeviceSession(r.Context(), id, s.now().UTC()); err != nil {
		writeError(w, err)
		return
	}
	target := "/devices"
	if id == current.deviceID {
		// Replace the renewed cookie that ServeHTTP has already queued.
		w.Header().Del("Set-Cookie")
		http.SetCookie(w, &http.Cookie{
			Name: apiSessionCookie, Path: "/", MaxAge: -1, HttpOnly: true,
			Secure: !loopbackHost(r.Host) && !s.allowsLANHTTP(r), SameSite: http.SameSiteStrictMode,
		})
		target = "/login"
	}
	http.Redirect(w, r, target, http.StatusSeeOther)
}

// browserName turns a User-Agent into a short label such as "Chrome on Windows".
func browserName(agent string) string {
	pick := func(fallback string, options ...[2]string) string {
		for _, option := range options {
			if strings.Contains(agent, option[0]) {
				return option[1]
			}
		}
		return fallback
	}
	// Order matters: Edge and Opera also say Chrome, and Chrome also says Safari.
	browser := pick("Browser", [2]string{"Edg", "Edge"}, [2]string{"OPR/", "Opera"}, [2]string{"Firefox/", "Firefox"},
		[2]string{"FxiOS/", "Firefox"}, [2]string{"CriOS/", "Chrome"}, [2]string{"Chrome/", "Chrome"}, [2]string{"Safari/", "Safari"})
	system := pick("", [2]string{"iPhone", "iPhone"}, [2]string{"iPad", "iPad"}, [2]string{"Android", "Android"},
		[2]string{"Windows", "Windows"}, [2]string{"Mac OS X", "Mac"}, [2]string{"CrOS", "ChromeOS"}, [2]string{"Linux", "Linux"})
	if system == "" {
		return browser
	}
	return browser + " on " + system
}

var devicesTemplate = template.Must(template.New("devices").Parse(`<!doctype html>
<html lang="en"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1"><title>Devices · Redline</title>
<style>` + dashboardSignInStyle + `</style></head>
<body><main><p class="brand">REDLINE</p><h1>Signed-in devices</h1>
{{if .Manages}}<p>Sign out anything you don't recognise, then change the password.</p>{{else}}<p>This device was paired, so it can only sign itself out. Sign in with the password to manage the others.</p>{{end}}
<ul>{{range .Devices}}<li><div><strong>{{.Name}}</strong>{{if .Current}} <em>this device</em>{{end}}<br><small>{{if eq .Kind "mobile"}}Phone app{{else}}Browser{{end}} · signed in {{.SignedIn}} · last used {{.LastUsed}}</small></div>
<form method="post" action="/devices/{{.ID}}/signout"><button class="quiet" aria-label="Sign out {{.Name}}{{if .Current}}, this device{{end}}">Sign out</button></form></li>
{{else}}<li>No devices are signed in.</li>{{end}}</ul>
<p><a href="/">Back to the dashboard</a></p></main></body></html>`))
