package cli_test

import (
	"bytes"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/croutoncreations/redline/internal/cli"
)

func TestAssistantsAddPrintsOnlyTheKeyOnStdout(t *testing.T) {
	configPath, token := writePairingConfig(t, nil)
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "POST" || r.URL.Path != "/v1/assistants" || r.Header.Get("Authorization") != "Bearer "+token {
			t.Errorf("request = %s %s", r.Method, r.URL)
		}
		w.WriteHeader(201)
		fmt.Fprint(w, `{"token":"the-key","assistant":{"id":"a1","name":"Hermes"}}`)
	}))
	defer s.Close()
	var stdout, stderr bytes.Buffer
	run := func(args ...string) int {
		stdout.Reset()
		stderr.Reset()
		return cli.Run(append([]string{"--config", configPath, "--api", s.URL, "assistants"}, args...), &stdout, &stderr, time.Now)
	}
	if exit := run("add", "--name", "Hermes", "--profile", "a", "--profile", "b"); exit != 0 || stdout.String() != "the-key\n" {
		t.Fatalf("exit=%d stdout=%q stderr=%s", exit, &stdout, &stderr)
	}
	for _, args := range [][]string{{}, {"add"}, {"add", "--name", "x"}, {"add", "--profile", "x"}, {"revoke"}} {
		if exit := run(args...); exit != 1 || stdout.Len() != 0 {
			t.Errorf("%v: exit=%d stdout=%q", args, exit, &stdout)
		}
	}
}
