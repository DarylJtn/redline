package mcpserver_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"testing"
)

func TestTaskToolsForwardSharing(t *testing.T) {
	var body map[string]any
	mux := http.NewServeMux()
	respond := func(w http.ResponseWriter, r *http.Request) {
		body = nil
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Error(err)
		}
		fmt.Fprint(w, `{"id":"job","name":"Job","type":"one_off","execution_profile_id":"p","allowed_profile_ids":["p","q"]}`)
	}
	mux.HandleFunc("POST /v1/tasks", respond)
	mux.HandleFunc("PATCH /v1/tasks/job", respond)
	session := connect(t, mux)
	for _, name := range []string{"redline_task_create", "redline_task_update"} {
		args := map[string]any{"id": "job", "name": "Job", "priority": 50, "execution_profile_id": "p", "type": "one_off", "dispatch_tier": "behind"}
		result := callTool(t, session, name, args)
		if _, sent := body["shared"]; result.IsError || sent {
			t.Fatalf("%s: %s body=%+v", name, contentText(result), body)
		}
		args["shared"] = false
		result = callTool(t, session, name, args)
		if result.IsError || body["shared"] != false {
			t.Fatalf("%s: %s body=%+v", name, contentText(result), body)
		}
		var output struct {
			Data struct {
				AllowedProfileIDs []string `json:"allowed_profile_ids"`
			} `json:"data"`
		}
		decodeStructured(t, result, &output)
		if len(output.Data.AllowedProfileIDs) != 2 {
			t.Fatalf("output=%+v", output)
		}
	}
}
