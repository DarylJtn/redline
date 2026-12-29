package cli_test

import (
	"bytes"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/croutoncreations/redline/internal/cli"
)

func TestAsapFlagIsSentOnlyWhenSet(t *testing.T) {
	for _, command := range [][]string{
		{"task", "add", "--name", "Job", "--prompt", "Do it", "--profile", "p"},
		{"later", "--profile", "p", "--prompt", "Do it"},
	} {
		for _, asap := range []bool{false, true} {
			api := &taskAPI{t: t, profiles: "[]"}
			server := httptest.NewServer(api.handler())
			args := append([]string{"--api", server.URL}, command...)
			if asap {
				args = append(args, "--asap")
			}
			var stdout, stderr bytes.Buffer
			code := cli.Run(args, &stdout, &stderr, time.Now)
			server.Close()
			value, sent := api.created["asap"]
			if code != 0 || sent != asap || (asap && value != true) {
				t.Errorf("%v: exit %d, asap sent=%v value=%v, stderr %q", args, code, sent, value, stderr.String())
			}
		}
	}
}
