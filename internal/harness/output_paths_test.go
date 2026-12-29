package harness_test

import (
	"context"
	"io"
	"os"
	"testing"

	"github.com/croutoncreations/redline/internal/domain"
	"github.com/croutoncreations/redline/internal/harness"
	redprocess "github.com/croutoncreations/redline/internal/process"
)

type runnerFunc func(redprocess.Command) (int, error)

func (f runnerFunc) Run(_ context.Context, command redprocess.Command) (int, error) {
	return f(command)
}

// The API reads OutputPaths while a run is active, so every command harness
// must already be writing there when its process starts.
func TestCommandHarnessesWriteToOutputPathsWhileRunning(t *testing.T) {
	for _, harnessType := range []string{"codex-cli", "claude-code", "cursor-agent", "pi", "command"} {
		t.Run(harnessType, func(t *testing.T) {
			directory := t.TempDir()
			stdout, stderr := harness.OutputPaths(directory, "run-1")
			ran := false
			runner := runnerFunc(func(command redprocess.Command) (int, error) {
				ran = true
				_, _ = io.WriteString(command.Stdout, "partial out")
				_, _ = io.WriteString(command.Stderr, "partial err")
				for path, want := range map[string]string{stdout: "partial out", stderr: "partial err"} {
					if data, err := os.ReadFile(path); err != nil || string(data) != want {
						t.Errorf("%s during run = %q, %v; want %q", path, data, err, want)
					}
				}
				return 0, nil
			})
			result, err := harness.Adapter{Runner: runner}.Run(t.Context(), harness.Request{
				RunID: "run-1", OutputDirectory: directory,
				Task:      domain.Task{ID: "task", Prompt: "add tests"},
				Profile:   domain.ExecutionProfile{HarnessType: harnessType, HarnessCommand: "true"},
				Workspace: domain.Workspace{Directory: t.TempDir()},
			})
			if err != nil || !ran {
				t.Fatalf("ran=%v err=%v", ran, err)
			}
			if result.OutputFile != stdout || result.ErrorFile != stderr {
				t.Fatalf("result paths = %q, %q; want %q, %q", result.OutputFile, result.ErrorFile, stdout, stderr)
			}
		})
	}
}
