package config_test

import (
	"slices"
	"strings"
	"testing"

	"github.com/croutoncreations/redline/internal/config"
)

func TestSharedProfilesConfig(t *testing.T) {
	cfg, err := config.Load(writeConfig(t, validConfig))
	if err != nil || cfg.SharedProfiles != nil {
		t.Fatalf("absent setting: %v, %v", cfg.SharedProfiles, err)
	}
	cfg, err = config.Load(writeConfig(t, validConfig+"shared_profiles: [claude-worktree, codex-full]\n"))
	if err != nil || len(cfg.Warnings) != 0 || !slices.Equal(cfg.SharedProfiles, []string{"claude-worktree", "codex-full"}) {
		t.Fatalf("%v, warnings %v, %v", cfg.SharedProfiles, cfg.Warnings, err)
	}
	for list, want := range map[string]string{
		"[one]":      "at least two profiles",
		"[one, one]": "twice",
		`[one, ""]`:  "is not a profile ID",
	} {
		if _, err := config.Load(writeConfig(t, validConfig+"shared_profiles: "+list+"\n")); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: err = %v, want %q", list, err, want)
		}
	}
}
