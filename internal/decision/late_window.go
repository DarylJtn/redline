package decision

import (
	"fmt"
	"strconv"
	"time"
)

// LateWindow lets jobs start only in the last Percent of the 5-hour window,
// by time. Nil turns the rule off.
type LateWindow struct {
	Percent float64
	// Location is the zone Overnight's clock times are in, and the one hold
	// reasons are worded in. Nil means UTC.
	Location  *time.Location
	Overnight *Overnight
}

// Overnight is when a job may start a window that nobody has started. Both
// are times of day, as an offset from midnight. DayStarts at or before
// NightStarts means the next morning.
type Overnight struct {
	NightStarts time.Duration
	DayStarts   time.Duration
}

// Period is how long before the window's end jobs may start.
func (l LateWindow) Period() time.Duration {
	return time.Duration(l.Percent / 100 * float64(ShortWindowDuration))
}

// Hold says the late-window rule is keeping jobs back. Until is nil when no
// start time is known.
type Hold struct {
	Until  *time.Time `json:"until,omitempty"`
	Reason string     `json:"reason"`
}

// Held is the result for work the late-window rule applies to: a WAIT with
// the hold's reason, or the result unchanged when nothing is held.
func (r Result) Held() Result {
	if r.Hold == nil {
		return r
	}
	r.Decision, r.Mode, r.Reason, r.Firesale = Wait, ModeLateWindow, r.Hold.Reason, false
	return r
}

// idleResetTolerance allows for clock skew and collection delay when a source
// reports an untouched window as resetting a full period from now.
const idleResetTolerance = 2 * time.Minute

// shortWindowIdle reports a 5-hour window nobody has started. Some sources
// say so; others report it as full with a reset that keeps moving, always a
// whole period after the reading.
func shortWindowIdle(s UsageSnapshot) bool {
	if s.Short == nil {
		return s.ShortWindowNotStarted
	}
	return s.Short.Remaining == 1 &&
		!s.Short.ResetsAt.Before(s.ObservedAt.Add(ShortWindowDuration-idleResetTolerance))
}

// lateWindowHold returns why jobs must wait for the late part of the window,
// or nil when they may start. It assumes a snapshot Evaluate has accepted.
func lateWindowHold(in Input) *Hold {
	rule := in.LateWindow
	if rule == nil {
		return nil
	}
	if shortWindowIdle(in.Snapshot) {
		return rule.idleHold(in)
	}
	if in.Snapshot.Short == nil {
		return nil // no 5-hour window: weekly rules only
	}
	// Weekly allowance that lapses mid-window is lost there, so the late
	// period is measured back from whichever reset comes first.
	end, before := in.Snapshot.Short.ResetsAt, "of the 5-hour window"
	if !in.Snapshot.WeeklyUnavailable {
		if weekly := effectiveReset(in).At; weekly.Before(end) {
			end, before = weekly, "of a 5-hour window, before the weekly reset"
		}
	}
	opens := end.Add(-rule.Period())
	if !opens.After(in.Now) {
		return nil
	}
	return rule.holdUntil(in.Now, opens, "last "+strconv.FormatFloat(rule.Percent, 'f', -1, 64)+"% "+before)
}

// idleHold is lateWindowHold for a window nobody has started. A job may start
// it overnight, or just before the weekly reset: allowance left by then is
// lost, whether or not anyone starts a window.
func (l LateWindow) idleHold(in Input) *Hold {
	var opens time.Time
	var why string
	if l.Overnight != nil {
		opens, why = l.Overnight.nextStart(in.Now, l.location()), "overnight; the 5-hour window has not started"
	}
	if !in.Snapshot.WeeklyUnavailable {
		lapses := effectiveReset(in).At.Add(-l.Period())
		if opens.IsZero() || lapses.Before(opens) {
			opens, why = lapses, "before the weekly reset; the 5-hour window has not started"
		}
	}
	if opens.IsZero() {
		if l.Overnight == nil {
			return &Hold{Reason: "holding until you start a 5-hour window (no overnight hours are set)"}
		}
		return &Hold{Reason: "holding: no overnight period is long enough for a 5-hour window"}
	}
	if !opens.After(in.Now) {
		return nil
	}
	return l.holdUntil(in.Now, opens, why)
}

// nextStart is now when a window started now would reset by the time the day
// begins, otherwise the next night's start. Clock changes are handled by
// comparing instants: the night is whatever length it really is.
func (o Overnight) nextStart(now time.Time, location *time.Location) time.Time {
	year, month, day := now.In(location).Date()
	at := func(day int, clock time.Duration) time.Time {
		return time.Date(year, month, day, int(clock/time.Hour), int(clock%time.Hour/time.Minute), 0, 0, location)
	}
	// From last night on; a clock change can make one night too short.
	for night := day - 1; night <= day+2; night++ {
		morning := night
		if o.DayStarts <= o.NightStarts {
			morning++
		}
		start := at(night, o.NightStarts)
		last := at(morning, o.DayStarts).Add(-ShortWindowDuration)
		if last.Before(start) || now.After(last) {
			continue
		}
		if now.Before(start) {
			return start
		}
		return now
	}
	return time.Time{}
}

func (l LateWindow) location() *time.Location {
	if l.Location == nil {
		return time.UTC
	}
	return l.Location
}

func (l LateWindow) holdUntil(now, until time.Time, why string) *Hold {
	// Round up to the minute: a hold must not outlast the time it names.
	shown := until.In(l.location())
	if rounded := shown.Truncate(time.Minute); rounded.Before(shown) {
		shown = rounded.Add(time.Minute)
	}
	layout := "15:04 MST"
	if until.Sub(now) >= 24*time.Hour {
		layout = "Mon 15:04 MST"
	}
	utc := until.UTC()
	return &Hold{Until: &utc, Reason: fmt.Sprintf("holding until %s (%s)", shown.Format(layout), why)}
}
