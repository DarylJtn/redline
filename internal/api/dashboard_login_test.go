package api_test

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/croutoncreations/redline/internal/api"
	"github.com/croutoncreations/redline/internal/store"
)

const loginPassword = "correct horse battery"

type loginFixture struct {
	t      *testing.T
	server *api.Server
	db     *store.DB
	now    time.Time
	host   string // the address the browser used
	remote string
}

func newLoginFixture(t *testing.T) *loginFixture {
	t.Helper()
	db, err := store.Open(filepath.Join(t.TempDir(), "redline.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	f := &loginFixture{t: t, db: db, now: apiNow, host: "192.168.1.10:7436", remote: "192.168.1.20:5000"}
	cfg := testConfig("http://unused")
	cfg.APIToken = "owner-secret"
	cfg.API.LANHTTPHost = "192.168.1.10"
	f.server = api.NewServer(cfg, db, func() time.Time { return f.now })
	return f
}

func (f *loginFixture) do(method, path, body string, edit func(*http.Request)) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, "http://"+f.host+path, strings.NewReader(body))
	r.RemoteAddr = f.remote
	r.Header.Set("Accept", "text/html")
	if edit != nil {
		edit(r)
	}
	w := httptest.NewRecorder()
	f.server.ServeHTTP(w, r)
	return w
}

func (f *loginFixture) owner(method, path, body string) *httptest.ResponseRecorder {
	return f.do(method, path, body, func(r *http.Request) { r.Header.Set("Authorization", "Bearer owner-secret") })
}

func (f *loginFixture) setPassword(password string) {
	f.t.Helper()
	if w := f.owner("PUT", "/v1/dashboard-password", `{"password":"`+password+`"}`); w.Code != 204 {
		f.t.Fatalf("set password=%d %s", w.Code, w.Body)
	}
}

func (f *loginFixture) login(password string, remember bool, next string) *httptest.ResponseRecorder {
	form := url.Values{"password": {password}}
	if remember {
		form.Set("remember", "1")
	}
	return f.do("POST", "/login?next="+url.QueryEscape(next), form.Encode(), func(r *http.Request) {
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		r.Header.Set("Origin", "http://"+f.host)
		r.Header.Set("User-Agent", "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/143.0.0.0 Safari/537.36")
	})
}

func (f *loginFixture) mustLogin(remember bool) *http.Cookie {
	f.t.Helper()
	w := f.login(loginPassword, remember, "/")
	if w.Code != 303 || len(w.Result().Cookies()) != 1 {
		f.t.Fatalf("login=%d %s", w.Code, w.Body)
	}
	return w.Result().Cookies()[0]
}

func (f *loginFixture) as(cookie *http.Cookie, method, path string) *httptest.ResponseRecorder {
	return f.do(method, path, "", func(r *http.Request) { r.AddCookie(cookie) })
}

func TestDashboardLogin(t *testing.T) {
	f := newLoginFixture(t)
	if w := f.do("GET", "/", "", nil); w.Code != 401 || strings.Contains(w.Body.String(), `type="password"`) || !strings.Contains(w.Body.String(), "password set") {
		t.Fatalf("without a password=%d %s", w.Code, w.Body)
	}
	if w := f.login(loginPassword, true, "/"); w.Code != 409 || len(w.Result().Cookies()) != 0 {
		t.Fatalf("login without a password=%d", w.Code)
	}
	f.setPassword(loginPassword)
	page := f.do("GET", "/efficiency", "", nil)
	if page.Code != 401 || !strings.Contains(page.Body.String(), `action="/login?next=%2fefficiency"`) ||
		!strings.Contains(page.Header().Get("Content-Security-Policy"), "form-action 'self'") ||
		page.Header().Get("Referrer-Policy") != "same-origin" {
		t.Fatalf("sign-in page=%d %v %s", page.Code, page.Header(), page.Body)
	}
	if w := f.login("wrong password", true, "/"); w.Code != 401 || len(w.Result().Cookies()) != 0 || !strings.Contains(w.Body.String(), "Wrong password.") {
		t.Fatalf("wrong password=%d", w.Code)
	}
	w := f.login(loginPassword, true, "/efficiency")
	if w.Code != 303 || w.Header().Get("Location") != "/efficiency" {
		t.Fatalf("login=%d %v", w.Code, w.Header())
	}
	cookie := w.Result().Cookies()[0]
	if !cookie.HttpOnly || cookie.SameSite != http.SameSiteStrictMode || cookie.MaxAge <= 0 {
		t.Fatalf("cookie=%v", cookie)
	}
	if w := f.as(cookie, "GET", "/v1/health"); w.Code != 200 {
		t.Fatalf("signed in=%d", w.Code)
	}
	// The password gives a browser session, not the owner key.
	if w := f.as(cookie, "PUT", "/v1/dashboard-password"); w.Code != 403 {
		t.Fatalf("browser changing the password=%d", w.Code)
	}
}

func TestDashboardLoginNeverRedirectsElsewhere(t *testing.T) {
	f := newLoginFixture(t)
	f.setPassword(loginPassword)
	for _, next := range []string{"//evil.example", "https://evil.example", "/\\evil.example", "/v1/tasks", ""} {
		if w := f.login(loginPassword, true, next); w.Code != 303 || w.Header().Get("Location") != "/" {
			t.Errorf("next=%q: %d %q", next, w.Code, w.Header().Get("Location"))
		}
	}
}

func TestBriefLoginStaysASessionCookie(t *testing.T) {
	f := newLoginFixture(t)
	f.setPassword(loginPassword)
	cookie := f.mustLogin(false)
	if cookie.MaxAge != 0 || !cookie.Expires.IsZero() {
		t.Fatalf("brief cookie=%v", cookie)
	}
	renewed := f.as(cookie, "GET", "/v1/health").Result().Cookies()
	if len(renewed) != 1 || renewed[0].MaxAge != 0 || !renewed[0].Expires.IsZero() {
		t.Fatalf("renewed cookie=%v", renewed)
	}
	// Swapping the prefix must not turn it into a lasting sign-in.
	cookie.Value = "login." + strings.TrimPrefix(cookie.Value, "brief.")
	if w := f.as(cookie, "GET", "/v1/health"); w.Code != 401 {
		t.Fatalf("edited cookie=%d", w.Code)
	}
}

func TestDashboardLoginSlowsGuessing(t *testing.T) {
	f := newLoginFixture(t)
	f.setPassword(loginPassword)
	for range 5 {
		if w := f.login("wrong password", true, "/"); w.Code != 401 {
			t.Fatalf("guess=%d", w.Code)
		}
	}
	if w := f.login(loginPassword, true, "/"); w.Code != 429 || w.Header().Get("Retry-After") != "60" {
		t.Fatalf("right password while blocked=%d %v", w.Code, w.Header())
	}
	other := f.remote
	f.remote = "192.168.1.30:5000"
	f.mustLogin(true)
	f.remote = other
	f.now = f.now.Add(61 * time.Second)
	if w := f.login("wrong password", true, "/"); w.Code != 401 {
		t.Fatalf("guess after waiting=%d", w.Code)
	}
	if w := f.login(loginPassword, true, "/"); w.Header().Get("Retry-After") != "120" {
		t.Fatalf("the wait must grow, got %q", w.Header().Get("Retry-After"))
	}
	f.now = f.now.Add(121 * time.Second)
	f.mustLogin(true)
	if w := f.login("wrong password", true, "/"); w.Code != 401 {
		t.Fatalf("a successful sign-in must clear earlier failures, got %d", w.Code)
	}
}

func TestDashboardLoginRefusesUntrustedRequests(t *testing.T) {
	f := newLoginFixture(t)
	f.setPassword(loginPassword)
	body := url.Values{"password": {loginPassword}}.Encode()
	for name, edit := range map[string]func(*http.Request){
		"another site":  func(r *http.Request) { r.Header.Set("Origin", "http://evil.example") },
		"hidden origin": func(r *http.Request) { r.Header.Set("Origin", "null") },
		"unknown host":  func(r *http.Request) { r.Host = "evil.example" },
		"public client": func(r *http.Request) { r.RemoteAddr = "8.8.8.8:5000" },
	} {
		w := f.do("POST", "/login", body, func(r *http.Request) {
			r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
			edit(r)
		})
		if w.Code != 403 || len(w.Result().Cookies()) != 0 {
			t.Errorf("%s=%d", name, w.Code)
		}
	}
}

func TestPasswordChangeSignsOutBrowsersButNotPhones(t *testing.T) {
	f := newLoginFixture(t)
	f.setPassword(loginPassword)
	cookie := f.mustLogin(true)
	created := f.owner("POST", "/v1/devices/session", `{"name":"Pixel","kind":"mobile"}`)
	phone := regexp.MustCompile(`"token":\s*"([^"]+)"`).FindStringSubmatch(created.Body.String())[1]
	for _, bad := range []string{`{"password":"short"}`, `{"password":""}`, `{}`, `[]`} {
		if w := f.owner("PUT", "/v1/dashboard-password", bad); w.Code != 400 {
			t.Fatalf("%s=%d", bad, w.Code)
		}
	}
	if w := f.as(cookie, "GET", "/v1/health"); w.Code != 200 {
		t.Fatalf("a refused change must not sign anyone out, got %d", w.Code)
	}
	f.setPassword("another long password")
	if w := f.as(cookie, "GET", "/v1/health"); w.Code != 401 {
		t.Fatalf("old browser=%d", w.Code)
	}
	if w := f.do("GET", "/v1/health", "", func(r *http.Request) { r.Header.Set("Authorization", "Bearer "+phone) }); w.Code != 200 {
		t.Fatalf("phone=%d", w.Code)
	}
	if w := f.login(loginPassword, true, "/"); w.Code != 401 {
		t.Fatalf("old password=%d", w.Code)
	}
	if w := f.owner("DELETE", "/v1/dashboard-password", ""); w.Code != 204 {
		t.Fatalf("clear=%d", w.Code)
	}
	if w := f.login("another long password", true, "/"); w.Code != 409 {
		t.Fatalf("login after clearing=%d", w.Code)
	}
}

func TestDevicesPage(t *testing.T) {
	f := newLoginFixture(t)
	f.setPassword(loginPassword)
	first, second := f.mustLogin(true), f.mustLogin(true)
	page := f.as(first, "GET", "/devices").Body.String()
	if strings.Count(page, "Chrome on Windows</strong>") != 2 || strings.Count(page, "<em>this device</em>") != 1 || strings.Contains(page, first.Value) {
		t.Fatalf("devices page: %s", page)
	}
	own := regexp.MustCompile(`<em>this device</em>[\s\S]*?action="(/devices/[^"]+/signout)"`).FindStringSubmatch(page)[1]

	// A paired browser sees and controls only itself.
	created := f.owner("POST", "/v1/devices/session", `{"name":"<b>Paired</b>","kind":"browser"}`)
	paired := &http.Cookie{Name: first.Name, Value: regexp.MustCompile(`"token":\s*"([^"]+)"`).FindStringSubmatch(created.Body.String())[1]}
	pairedPage := f.as(paired, "GET", "/devices").Body.String()
	if strings.Contains(pairedPage, "Chrome on Windows") || !strings.Contains(pairedPage, "&lt;b&gt;Paired") {
		t.Fatalf("paired page: %s", pairedPage)
	}
	if w := f.as(paired, "POST", own); w.Code != 403 {
		t.Fatalf("paired device signing out another=%d", w.Code)
	}

	if w := f.as(second, "POST", own); w.Code != 303 || w.Header().Get("Location") != "/devices" {
		t.Fatalf("sign out another=%d %v", w.Code, w.Header())
	}
	if w := f.as(first, "GET", "/v1/health"); w.Code != 401 {
		t.Fatalf("signed-out browser=%d", w.Code)
	}
	page = f.as(second, "GET", "/devices").Body.String()
	own = regexp.MustCompile(`<em>this device</em>[\s\S]*?action="(/devices/[^"]+/signout)"`).FindStringSubmatch(page)[1]
	w := f.as(second, "POST", own)
	if cookies := w.Result().Cookies(); w.Header().Get("Location") != "/login" || len(cookies) != 1 || cookies[0].MaxAge >= 0 {
		t.Fatalf("sign out self=%v", w.Header())
	}
	if w := f.as(second, "GET", "/v1/health"); w.Code != 401 {
		t.Fatalf("after signing out=%d", w.Code)
	}
}
