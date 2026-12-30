package cli

import (
	"context"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"

	"github.com/croutoncreations/redline/internal/apiclient"
	"github.com/croutoncreations/redline/internal/store"
)

const assistantsUsage = "usage: redline assistants <list|add --name NAME --profile ID [--profile ID]|revoke ID>"

func runAssistants(client apiclient.Client, args []string, stdout, stderr io.Writer) int {
	ctx := context.Background()
	switch {
	case len(args) == 1 && args[0] == "list":
		var items []store.Assistant
		if err := client.Do(ctx, http.MethodGet, "/v1/assistants", nil, &items); err != nil {
			fmt.Fprintln(stderr, err)
			return 1
		}
		writeJSON(stdout, items)
		return 0
	case len(args) == 2 && args[0] == "revoke" && args[1] != "":
		if err := client.Do(ctx, http.MethodDelete, "/v1/assistants/"+url.PathEscape(args[1]), nil, nil); err != nil {
			fmt.Fprintln(stderr, err)
			return 1
		}
		fmt.Fprintln(stdout, "Revoked assistant", args[1])
		return 0
	case len(args) > 1 && args[0] == "add":
		flags := flag.NewFlagSet("assistants add", flag.ContinueOnError)
		flags.SetOutput(stderr)
		name := flags.String("name", "", "name shown on the assistant's drafts")
		var profiles []string
		flags.Func("profile", "execution profile its drafts may use; repeat for more", func(value string) error {
			profiles = append(profiles, value)
			return nil
		})
		if err := flags.Parse(args[1:]); err != nil {
			return 1
		}
		if flags.NArg() != 0 || *name == "" || len(profiles) == 0 {
			break
		}
		var created struct {
			Token     string          `json:"token"`
			Assistant store.Assistant `json:"assistant"`
		}
		body := map[string]any{"name": *name, "profiles": profiles}
		if err := client.Do(ctx, http.MethodPost, "/v1/assistants", body, &created); err != nil {
			fmt.Fprintln(stderr, err)
			return 1
		}
		// The key alone goes to stdout, so it can be piped to where it belongs
		// without being shown. It cannot be read again later.
		fmt.Fprintf(stderr, "Created assistant %s (%s). Its key is shown once.\n", created.Assistant.Name, created.Assistant.ID)
		fmt.Fprintln(stdout, created.Token)
		return 0
	}
	fmt.Fprintln(stderr, assistantsUsage)
	return 1
}
