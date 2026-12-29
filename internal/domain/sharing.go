package domain

import (
	"fmt"
	"path/filepath"
	"slices"
)

// AllowsProfile reports whether a job may run under a profile.
func (t Task) AllowsProfile(id string) bool {
	return id == t.ExecutionProfileID || slices.Contains(t.AllowedProfileIDs, id)
}

// CheckShareable explains why two profiles cannot take the same jobs, or
// returns nil. Account, harness and model may differ; where the work happens
// and the commands around it may not.
func CheckShareable(a, b ExecutionProfile) error {
	for _, p := range []ExecutionProfile{a, b} {
		if p.AgentContextID != "" || p.HarnessType == "hermes" {
			return fmt.Errorf("profile %q is remote, and remote profiles cannot share jobs", p.ID)
		}
	}
	for _, setting := range []struct {
		name string
		same bool
	}{
		{"repository", cleanPath(a.Repository) == cleanPath(b.Repository)},
		{"base branch", a.BaseBranch == b.BaseBranch},
		{"workspace provider", a.WorkspaceProvider == b.WorkspaceProvider},
		{"workspace args", slices.Equal(a.WorkspaceArgs, b.WorkspaceArgs)},
		{"require-clean setting", a.RequireClean == b.RequireClean},
		{"cleanup policy", a.CleanupPolicy == b.CleanupPolicy},
		{"prepare command", a.PrepareCommand == b.PrepareCommand},
		{"finalize command", a.FinalizeCommand == b.FinalizeCommand},
	} {
		if !setting.same {
			return fmt.Errorf("profiles %q and %q cannot share jobs: the %s must be the same", a.ID, b.ID, setting.name)
		}
	}
	return nil
}

// cleanPath keeps "no repository" different from the current directory.
func cleanPath(path string) string {
	if path == "" {
		return ""
	}
	return filepath.Clean(path)
}
