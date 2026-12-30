package cli_test

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/croutoncreations/redline/internal/cli"
)

func TestPasswordCommand(t *testing.T) {
	var calls []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Password string `json:"password"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		calls = append(calls, r.Method+" "+r.URL.Path+" "+body.Password)
		w.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()
	config := filepath.Join(t.TempDir(), "redline.yaml")
	for _, test := range []struct {
		name, input, call string
		args              []string
	}{
		{"set", "correct horse battery\n", "PUT /v1/dashboard-password correct horse battery", []string{"set"}},
		{"set keeps spaces and drops CRLF", " spaced password \r\n", "PUT /v1/dashboard-password  spaced password ", []string{"set"}},
		{"clear", "", "DELETE /v1/dashboard-password ", []string{"clear", "--yes"}},
		{"clear needs yes", "", "", []string{"clear"}},
		{"too short", "short\n", "", []string{"set"}},
		{"empty", "", "", []string{"set"}},
		{"never an argument", "", "", []string{"set", "correct horse battery"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			calls = nil
			var stdout, stderr bytes.Buffer
			args := append([]string{"--config", config, "--api", server.URL, "password"}, test.args...)
			code := cli.RunWithInput(args, strings.NewReader(test.input), &stdout, &stderr, time.Now)
			if (code == 0) != (test.call != "") || strings.Join(calls, ",") != test.call {
				t.Fatalf("code=%d calls=%q stderr=%s", code, calls, stderr.String())
			}
			if strings.Contains(stdout.String()+stderr.String(), "correct horse") {
				t.Fatal("the password must not be printed")
			}
		})
	}
}
