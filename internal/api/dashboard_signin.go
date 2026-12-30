package api

import (
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"html/template"
	"net/http"

	"github.com/croutoncreations/redline/internal/store"
)

const dashboardSignInStyle = `body{color:#f1f2f4;background:#101215;font:16px/1.6 system-ui;margin:0;padding:8vh 24px}main{max-width:680px;margin:auto}h1{line-height:1.2}pre{white-space:pre-wrap;overflow-wrap:anywhere;background:#20242b;border:1px solid #414650;border-radius:10px;padding:20px}a{color:#ff817b}.brand{letter-spacing:.2em;color:#ff817b}.login{max-width:360px}label{display:block;margin:16px 0}input[type=password]{box-sizing:border-box;width:100%;margin-top:6px;padding:12px;font:inherit;color:inherit;background:#20242b;border:1px solid #6b7280;border-radius:10px}button{font:inherit;font-weight:600;padding:10px 20px;color:#101215;background:#ff817b;border:1px solid #ff817b;border-radius:10px;cursor:pointer}button.quiet{color:#f1f2f4;background:none;border-color:#6b7280;white-space:nowrap}:focus-visible{outline:3px solid #ffc9c6;outline-offset:2px}.error{color:#ffb4af}ul{list-style:none;padding:0}li{display:flex;justify-content:space-between;align-items:center;gap:16px;padding:16px 0;border-bottom:1px solid #414650}li strong{overflow-wrap:anywhere}small{color:#b6bbc4}em{color:#ff817b;font-style:normal}`

var dashboardSignInPolicy = func() string {
	hash := sha256.Sum256([]byte(dashboardSignInStyle))
	return "default-src 'none'; style-src 'sha256-" + base64.StdEncoding.EncodeToString(hash[:]) + "'; base-uri 'none'; form-action 'self'"
}()

var dashboardSignIn = template.Must(template.New("dashboard-signin").Parse(`<!doctype html>
<html lang="en"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1"><title>{{if .Password}}Sign in to Redline{{else}}Open Redline{{end}}</title>
<style>` + dashboardSignInStyle + `</style></head>
<body><main{{if .Password}} class="login"{{end}}><p class="brand">REDLINE</p>
{{if .Password}}<h1>Sign in</h1>
<form method="post" action="/login?next={{.Next}}">
{{if .Message}}<p class="error" role="alert">{{.Message}}</p>{{end}}
<label>Password<input type="password" name="password" autocomplete="current-password" required autofocus></label>
<label><input type="checkbox" name="remember" value="1" checked> Keep me signed in</label>
<button>Sign in</button></form>
<p><small>Forgotten it? Run <code>redline password set</code> on the computer running Redline.</small></p>
{{else}}<h1>Open your local Redline dashboard</h1><p>This dashboard needs a local authenticated session. Your API remains protected.</p>
<p>To sign in with a password from any browser, set one on the computer running Redline, then reload this page:</p><pre>redline --config /path/to/redline.yaml password set</pre>
{{if .Local}}<p>Or run this command in Terminal on that computer:</p><pre>redline --api {{.Origin}} dashboard</pre><p>Using a custom configuration? Include the same <code>--config</code> path you used to start the service:</p><pre>redline --config /path/to/redline.yaml --api {{.Origin}} dashboard</pre><p>The command opens your browser and signs it in using the protected local credential. Do not paste your API token into this page or share it.</p>
{{else}}<p>Or open Redline on its host computer and run <code>redline pair</code> to connect this device.</p><p><a href="/pair">Pair this device</a></p>{{end}}
<p>Installed the macOS app? Choose <strong>Open Dashboard</strong> from Redline’s menu bar.</p><p><a href="https://github.com/croutoncreations/redline/blob/main/docs/cli.md">Dashboard and CLI instructions</a></p>{{end}}</main></body></html>`))

func isDashboardPath(path string) bool {
	return path == "/" || path == "/dashboard" || path == "/m" || path == "/efficiency" || path == "/devices"
}

// setSignInPageHeaders covers the pages that contain forms. Under the usual
// no-referrer policy a browser sends "Origin: null" with a form, which the
// cross-origin check refuses, so these pages use same-origin instead.
func (s *Server) setSignInPageHeaders(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Security-Policy", dashboardSignInPolicy)
	w.Header().Set("Referrer-Policy", "same-origin")
}

func (s *Server) serveDashboardSignIn(w http.ResponseWriter, r *http.Request, status int, next, message string) {
	_, err := s.store.DashboardPasswordHash(r.Context())
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		writeError(w, err)
		return
	}
	s.setSignInPageHeaders(w)
	w.WriteHeader(status)
	_ = dashboardSignIn.Execute(w, struct {
		Password, Local       bool
		Origin, Next, Message string
	}{Password: err == nil, Local: loopbackHost(r.Host), Origin: "http://" + r.Host, Next: next, Message: message})
}
