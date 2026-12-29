package decision_test

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/croutoncreations/redline/internal/decision"
)

const hour = time.Hour

func london(t *testing.T) *time.Location {
	t.Helper()
	location, err := time.LoadLocation("Europe/London")
	if err != nil {
		t.Fatal(err)
	}
	return location
}

func at(t *testing.T, value string) time.Time {
	t.Helper()
	parsed, err := time.Parse(time.RFC3339, value)
	if err != nil {
		t.Fatal(err)
	}
	return parsed
}

// lateInput would run at once without the rule: 95% of the week is left with
// two days to go. Overnight is midnight to 09:00 London time.
func lateInput(t *testing.T, when time.Time) decision.Input {
	in := input(decision.UsageSnapshot{Provider: "claude", ObservedAt: when, Source: "test",
		Weekly: decision.UsageWindow{Remaining: .95, ResetsAt: when.Add(48 * hour)}})
	trigger := .30
	in.Now, in.PaceGapTrigger = when, &trigger
	in.LateWindow = &decision.LateWindow{Percent: 30, Location: london(t),
		Overnight: &decision.Overnight{NightStarts: 0, DayStarts: 9 * hour}}
	return in
}

func started(in decision.Input, untilReset time.Duration) decision.Input {
	in.Snapshot.Short = &decision.UsageWindow{Remaining: .9, ResetsAt: in.Now.Add(untilReset)}
	return in
}

func notStarted(in decision.Input) decision.Input {
	in.Snapshot.ShortWindowNotStarted = true
	return in
}

// wantHold checks a job would be held, for a stated reason, or run now when
// reason is empty.
func wantHold(t *testing.T, in decision.Input, reason string) {
	t.Helper()
	got := decision.Evaluate(in)
	if got.Decision != decision.Admit {
		t.Fatalf("the other rules said %s (%s); this test needs RUN", got.Decision, got.Reason)
	}
	held := got.Held()
	if reason == "" {
		if got.Hold != nil || held.Decision != decision.Admit {
			t.Fatalf("held: %+v", got.Hold)
		}
		return
	}
	if held.Decision != decision.Wait || held.Mode != decision.ModeLateWindow || !strings.HasPrefix(held.Reason, reason) {
		t.Fatalf("got %s %s %q, want WAIT %q", held.Decision, held.Mode, held.Reason, reason)
	}
}

func TestLateWindowStartedWindowEdges(t *testing.T) {
	when := at(t, "2026-12-29T01:00:00Z")
	for name, tc := range map[string]struct {
		untilReset time.Duration
		reason     string
	}{
		"just started":         {5*hour - 10*time.Minute, "holding until 04:20 GMT (last 30% of the 5-hour window)"},
		"a second early":       {90*time.Minute + time.Second, "holding until 01:01 GMT"}, // shown rounded up
		"opening edge":         {90 * time.Minute, ""},
		"inside":               {time.Hour, ""},
		"a second before edge": {time.Second, ""},
	} {
		t.Run(name, func(t *testing.T) { wantHold(t, started(lateInput(t, when), tc.untilReset), tc.reason) })
	}
	t.Run("at the reset", func(t *testing.T) {
		if got := decision.Evaluate(started(lateInput(t, when), 0)); got.Decision != decision.Unknown || got.Hold != nil {
			t.Fatalf("a window that has just reset must be UNKNOWN until read again: %+v", got)
		}
	})
	t.Run("overnight does not open a running window early", func(t *testing.T) {
		wantHold(t, started(lateInput(t, when), 4*hour), "holding until 03:30 GMT")
	})
	t.Run("whole window", func(t *testing.T) {
		in := started(lateInput(t, when), 4*hour+30*time.Minute)
		in.LateWindow.Percent = 100
		wantHold(t, in, "")
	})
	t.Run("zone defaults to UTC", func(t *testing.T) {
		in := started(lateInput(t, at(t, "2026-07-01T10:00:00Z")), 4*hour)
		wantHold(t, in, "holding until 13:30 BST")
		in.LateWindow = &decision.LateWindow{Percent: 30}
		wantHold(t, in, "holding until 12:30 UTC")
	})
}

func TestLateWindowUnstartedWindow(t *testing.T) {
	for name, tc := range map[string]struct{ when, reason string }{
		"daytime":             {"2026-12-29T14:00:00Z", "holding until 00:00 GMT (overnight"},
		"second before night": {"2026-12-28T23:59:59Z", "holding until 00:00 GMT"},
		"midnight":            {"2026-12-29T00:00:00Z", ""},
		"last start":          {"2026-12-29T04:00:00Z", ""},
		"second too late":     {"2026-12-29T04:00:01Z", "holding until 00:00 GMT"},
		"day begins":          {"2026-12-29T09:00:00Z", "holding until 00:00 GMT"},
	} {
		t.Run(name, func(t *testing.T) { wantHold(t, notStarted(lateInput(t, at(t, tc.when))), tc.reason) })
	}
	t.Run("without overnight hours", func(t *testing.T) {
		in := notStarted(lateInput(t, at(t, "2026-12-29T01:00:00Z")))
		in.LateWindow.Overnight = nil
		wantHold(t, in, "holding until Wed 23:30 GMT (before the weekly reset; the 5-hour window has not started)")
		// With no weekly reset to go by, only the user can start one.
		in.Snapshot.Weekly, in.Snapshot.WeeklyUnavailable, in.SessionOnly = decision.UsageWindow{}, true, true
		wantHold(t, in, "holding until you start a 5-hour window")
		if got := decision.Evaluate(in); got.Hold.Until != nil {
			t.Fatalf("no start time is known, got %s", got.Hold.Until)
		}
	})
	t.Run("reported as full with a moving reset", func(t *testing.T) {
		// How a source with no "not started" state can report one.
		for when, reason := range map[string]string{"2026-12-29T14:00:00Z": "holding until 00:00 GMT", "2026-12-29T01:00:00Z": ""} {
			in := started(lateInput(t, at(t, when)), 5*hour)
			in.Snapshot.Short.Remaining = 1
			wantHold(t, in, reason)
		}
	})
}

func TestLateWindowNightAcrossMidnight(t *testing.T) {
	for when, reason := range map[string]string{
		"2026-12-28T21:59:59Z": "holding until 22:00 GMT",
		"2026-12-28T22:00:00Z": "",
		"2026-12-28T23:59:59Z": "",
		"2026-12-29T00:00:00Z": "",
		"2026-12-29T02:00:00Z": "",
		"2026-12-29T02:00:01Z": "holding until 22:00 GMT",
	} {
		t.Run(when, func(t *testing.T) {
			in := notStarted(lateInput(t, at(t, when)))
			in.LateWindow.Overnight = &decision.Overnight{NightStarts: 22 * hour, DayStarts: 7 * hour}
			wantHold(t, in, reason)
		})
	}
}

// With a 06:00 start, wall-clock arithmetic would put the last start at 01:00
// every night. On the changeover nights that is an hour out.
func TestLateWindowClockChanges(t *testing.T) {
	for name, tc := range map[string]struct{ when, reason string }{
		"spring last start":      {"2026-03-29T00:00:00Z", ""},                              // 06:00 BST is 05:00Z
		"spring second too late": {"2026-03-29T00:00:01Z", "holding until 00:00 BST"},       // and the next night is BST
		"autumn night begins":    {"2026-10-24T23:00:00Z", ""},                              // 00:00 BST
		"autumn repeated hour":   {"2026-10-25T01:00:00Z", ""},                              // the second 01:00, now GMT
		"autumn second too late": {"2026-10-25T01:00:01Z", "holding until 00:00 GMT (over"}, // 06:00 GMT is 06:00Z
	} {
		t.Run(name, func(t *testing.T) {
			in := notStarted(lateInput(t, at(t, tc.when)))
			in.LateWindow.Overnight.DayStarts = 6 * hour
			wantHold(t, in, tc.reason)
		})
	}
	t.Run("night made too short is skipped", func(t *testing.T) {
		in := notStarted(lateInput(t, at(t, "2026-03-28T23:30:00Z")))
		in.LateWindow.Overnight.DayStarts = 5*hour + 30*time.Minute // 4h30m long on the 29th
		wantHold(t, in, "holding until 00:00 BST")
		if got := decision.Evaluate(in).Hold.Until; !got.Equal(at(t, "2026-03-29T23:00:00Z")) {
			t.Fatalf("until %s", got)
		}
	})
	t.Run("started window counts elapsed time", func(t *testing.T) {
		in := started(lateInput(t, at(t, "2026-10-25T00:30:00Z")), 3*hour)
		wantHold(t, in, "holding until 02:00 GMT")
	})
}

func TestLateWindowUnknownReset(t *testing.T) {
	in := lateInput(t, at(t, "2026-12-29T01:00:00Z"))
	in.Snapshot.ShortWindowUnavailable = true
	if got := decision.Evaluate(in); got.Decision != decision.Unknown || got.Hold != nil || got.Held().Decision != decision.Unknown {
		t.Fatalf("got %+v", got)
	}
}

func TestLateWindowIgnoresAccountsWithoutShortWindow(t *testing.T) {
	wantHold(t, lateInput(t, at(t, "2026-12-29T14:00:00Z")), "")
}

func TestLateWindowSessionOnlyAccounts(t *testing.T) {
	in := started(lateInput(t, at(t, "2026-12-29T10:00:00Z")), 4*hour)
	in.Snapshot.Weekly, in.Snapshot.WeeklyUnavailable, in.SessionOnly = decision.UsageWindow{}, true, true
	wantHold(t, in, "holding until 12:30 GMT")
	in.Snapshot.Short.ResetsAt = in.Now.Add(hour)
	wantHold(t, in, "")
}

func TestLateWindowWeeklyAboutToExpire(t *testing.T) {
	when := at(t, "2026-12-29T14:00:00Z")
	t.Run("weekly resets first", func(t *testing.T) {
		in := started(lateInput(t, when), 4*hour)
		in.Snapshot.Weekly.ResetsAt = when.Add(2 * hour)
		wantHold(t, in, "holding until 14:30 GMT (last 30% of a 5-hour window, before the weekly reset)")
		in.Snapshot.Weekly.ResetsAt = when.Add(90 * time.Minute)
		wantHold(t, in, "")
	})
	t.Run("weekly resets later", func(t *testing.T) {
		in := started(lateInput(t, when), 4*hour)
		in.Snapshot.Weekly.ResetsAt = when.Add(6 * hour)
		wantHold(t, in, "holding until 16:30 GMT (last 30% of the 5-hour window)")
	})
	t.Run("starts a window in the day only just before the weekly reset", func(t *testing.T) {
		for _, overnight := range []*decision.Overnight{nil, {NightStarts: 0, DayStarts: 9 * hour}} {
			for untilReset, reason := range map[time.Duration]string{
				5 * hour:                     "holding until 17:30 GMT (before the weekly reset",
				90*time.Minute + time.Second: "holding until 14:01 GMT (before the weekly reset",
				90 * time.Minute:             "",
				hour:                         "",
			} {
				in := notStarted(lateInput(t, when))
				in.LateWindow.Overnight = overnight
				in.Snapshot.Weekly.ResetsAt = when.Add(untilReset)
				wantHold(t, in, reason)
			}
		}
	})
	t.Run("the night comes first", func(t *testing.T) {
		in := notStarted(lateInput(t, when))
		in.Snapshot.Weekly.ResetsAt = when.Add(20 * hour) // 10:00 tomorrow
		wantHold(t, in, "holding until 00:00 GMT (overnight")
	})
	t.Run("projection finds it", func(t *testing.T) {
		in := notStarted(lateInput(t, when))
		in.Snapshot.Weekly.ResetsAt = when.Add(5 * hour)
		if got := decision.ProjectTriggerAt(in, 5*time.Minute); got == nil || !got.Equal(at(t, "2026-12-29T17:30:00Z")) {
			t.Fatalf("projected %v", got)
		}
	})
}

func TestLateWindowFiresales(t *testing.T) {
	in := started(lateInput(t, at(t, "2026-12-29T14:00:00Z")), 4*hour)
	pressure := .1
	in.FiresaleTrigger = &pressure
	got := decision.Evaluate(in)
	if !got.Firesale || got.Hold == nil || got.Held().Firesale {
		t.Fatalf("a pressure firesale is declared but its jobs still wait: %+v", got)
	}
	in.ForceFiresale = true
	for _, trigger := range []string{"manual", ""} { // empty is an announcement
		in.ForceFiresaleTrigger = trigger
		if got := decision.Evaluate(in); got.Decision != decision.Admit || !got.Firesale || got.Hold != nil {
			t.Fatalf("trigger %q: %+v", trigger, got)
		}
	}
}

// The rule only delays: it must never admit what the other rules refuse.
func TestLateWindowNeverAdmits(t *testing.T) {
	in := started(lateInput(t, at(t, "2026-12-29T14:00:00Z")), hour)
	in.Snapshot.Short.Remaining = .2 // under the 25% reserve
	if got := decision.Evaluate(in).Held(); got.Decision != decision.Wait || got.Reason != decision.ReasonShortReserveProtected {
		t.Fatalf("reserve: %+v", got)
	}
	in = started(lateInput(t, at(t, "2026-12-29T14:00:00Z")), hour)
	in.Snapshot.Weekly = decision.UsageWindow{Remaining: .1, ResetsAt: in.Now.Add(120 * hour)}
	if got := decision.Evaluate(in).Held(); got.Decision != decision.Wait || got.Mode != decision.ModeSlots {
		t.Fatalf("weekly pace: %+v", got)
	}
}

func TestLateWindowProjection(t *testing.T) {
	when := at(t, "2026-12-29T14:02:00Z")
	for name, tc := range map[string]struct {
		in   decision.Input
		want string
	}{
		"started":     {started(lateInput(t, when), 4*hour), "2026-12-29T16:32:00Z"},
		"not started": {notStarted(lateInput(t, when)), "2026-12-30T00:02:00Z"},
	} {
		if got := decision.ProjectTriggerAt(tc.in, 5*time.Minute); got == nil || !got.Equal(at(t, tc.want)) {
			t.Errorf("%s: projected %v, want %s", name, got, tc.want)
		}
	}
	idle := started(lateInput(t, when), 5*hour)
	idle.Snapshot.Short.Remaining = 1
	if got := decision.ProjectTriggerAt(idle, 5*time.Minute); got == nil || !got.Equal(at(t, "2026-12-30T00:02:00Z")) {
		t.Errorf("moving reset: projected %v", got)
	}
	// Too little left now, and nobody starts the next window before tonight.
	spent := started(lateInput(t, when), hour)
	spent.Snapshot.Short.Remaining = .1
	if got := decision.ProjectTriggerAt(spent, 5*time.Minute); got == nil || !got.Equal(at(t, "2026-12-30T00:02:00Z")) {
		t.Errorf("spent window: projected %v", got)
	}
}

func TestLateWindowAbsentChangesNothing(t *testing.T) {
	when := at(t, "2026-12-29T14:00:00Z")
	for name, in := range map[string]decision.Input{
		"started": started(lateInput(t, when), 4*hour+30*time.Minute), "not started": notStarted(lateInput(t, when)),
		"no short window": lateInput(t, when),
	} {
		in.LateWindow = nil
		got := decision.Evaluate(in)
		if got.Decision != decision.Admit || got.Hold != nil {
			t.Errorf("%s: %+v", name, got)
		}
		if encoded, _ := json.Marshal(got); strings.Contains(string(encoded), `"hold":`) {
			t.Errorf("%s: the result gained a field: %s", name, encoded)
		}
		if at := decision.ProjectTriggerAt(in, 5*time.Minute); at == nil || !at.Equal(when) {
			t.Errorf("%s: projected %v", name, at)
		}
	}
}
