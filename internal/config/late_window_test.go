package config_test

import (
	"strings"
	"testing"
	"time"

	"github.com/croutoncreations/redline/internal/config"
)

func loadLateWindow(t *testing.T, block string) (config.Config, error) {
	t.Helper()
	return config.Load(writeConfig(t, strings.Replace(validConfig, "    rolling_reserve: 0.25", "    rolling_reserve: 0.25\n"+block, 1)))
}

func TestLateWindowConfig(t *testing.T) {
	cfg, err := loadLateWindow(t, "")
	if err != nil {
		t.Fatal(err)
	}
	if rule, err := cfg.Policies["standard"].DecisionLateWindow(); rule != nil || err != nil {
		t.Fatalf("absent setting: %+v %v", rule, err)
	}
	// Unquoted times must work too: 22:00 is a base-60 number in YAML 1.1.
	cfg, err = loadLateWindow(t, `    late_window:
      percent: 30
      timezone: Europe/London
      overnight: { night_starts: 22:00, day_starts: "07:30" }`)
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.Warnings) != 0 {
		t.Fatalf("warnings: %v", cfg.Warnings)
	}
	rule, err := cfg.Policies["standard"].DecisionLateWindow()
	if err != nil || rule.Period() != 90*time.Minute || rule.Location.String() != "Europe/London" ||
		rule.Overnight.NightStarts != 22*time.Hour || rule.Overnight.DayStarts != 7*time.Hour+30*time.Minute {
		t.Fatalf("%+v %v", rule, err)
	}
}

func TestLateWindowConfigErrors(t *testing.T) {
	overnight := func(night, day string) string {
		return "{ percent: 30, timezone: Europe/London, overnight: { night_starts: \"" + night + "\", day_starts: \"" + day + "\" } }"
	}
	for block, want := range map[string]string{
		"{}":                                "percent must be above 0",
		"{ percent: -5 }":                   "percent must be above 0",
		"{ percent: 101 }":                  "at most 100",
		"{ percent: .nan }":                 "percent must be above 0",
		"{ percent: 1 }":                    "shorter than the scheduler poll_interval",
		"{ percent: 30, timezone: London }": "IANA time zone",
		"{ percent: 30, timezone: Local }":  "IANA time zone",
		"{ percent: 30, overnight: {night_starts: \"00:00\", day_starts: \"09:00\"} }": "needs a timezone",
		overnight("midnight", "09:00"): "night_starts \"midnight\" must be a 24-hour time",
		overnight("00:00", ""):         "day_starts \"\" must be a 24-hour time",
		overnight("00:00", "05:00"):    "it must be at least 5h5m",
		overnight("22:00", "02:00"):    "is 4h0m0s; it must be at least",
	} {
		if _, err := loadLateWindow(t, "    late_window: "+block); err == nil || !strings.Contains(err.Error(), want) ||
			!strings.Contains(err.Error(), "policy \"standard\": late_window") {
			t.Errorf("%s: got %v, want %q", block, err, want)
		}
	}
}
