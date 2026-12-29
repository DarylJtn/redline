package cli_test

import (
	"bytes"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/croutoncreations/redline/internal/cli"
)

func TestTaskCommandsCanKeepAJobToOneAI(t *testing.T) {
	for _, only := range []bool{false, true} {
		for _, args := range [][]string{
			{"task", "add", "--name", "Job", "--prompt", "Test", "--profile", "p"},
			{"later", "--profile", "p", "--prompt", "Test"},
		} {
			if only {
				args = append(args, "--only-this-ai")
			}
			api := &taskAPI{t: t, profiles: "[]"}
			server := httptest.NewServer(api.handler())
			var stdout, stderr bytes.Buffer
			exit := cli.RunWithInput(append([]string{"--api", server.URL}, args...), strings.NewReader(""), &stdout, &stderr, time.Now)
			server.Close()
			if exit != 0 {
				t.Fatalf("%v: exit=%d stderr=%s", args, exit, &stderr)
			}
			if shared, sent := api.created["shared"]; sent != only || (only && shared != false) {
				t.Fatalf("%v: body=%+v", args, api.created)
			}
		}
	}
}
