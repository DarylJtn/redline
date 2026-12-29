package api

import (
	"context"
	"errors"
	"fmt"
	"log"
	"math"
	"slices"
	"strings"

	"github.com/croutoncreations/redline/internal/config"
	"github.com/croutoncreations/redline/internal/decision"
	"github.com/croutoncreations/redline/internal/domain"
	"github.com/croutoncreations/redline/internal/duet"
	"github.com/croutoncreations/redline/internal/store"
)

// Shared jobs may run under any profile in the shared_profiles setting. Each
// account looks at its own jobs and the shared ones with its own profile, so
// every per-account rule still applies.

const defaultSelectionReason = "selected highest-priority eligible task"

// usableProfiles lists the profiles that may run a task, first choice first.
// Taking a profile out of shared_profiles stops it taking shared jobs at once.
func (s *Server) usableProfiles(task domain.Task) []string {
	usable := []string{task.ExecutionProfileID}
	if !slices.Contains(s.config.SharedProfiles, task.ExecutionProfileID) {
		return usable
	}
	for _, id := range task.AllowedProfileIDs {
		if !slices.Contains(usable, id) && slices.Contains(s.config.SharedProfiles, id) {
			usable = append(usable, id)
		}
	}
	return usable
}

// taskProfile is the profile an account runs a task with. It returns false
// when no profile the task may use belongs to the account.
func (s *Server) taskProfile(ctx context.Context, task domain.Task, accountID string) (domain.ExecutionProfile, bool, error) {
	for _, id := range s.usableProfiles(task) {
		profile, err := s.store.GetProfile(ctx, id)
		if err != nil {
			return domain.ExecutionProfile{}, false, err
		}
		if profile.ProviderAccountID == accountID {
			return profile, true, nil
		}
	}
	return domain.ExecutionProfile{}, false, nil
}

// dispatchCandidates is the store's list without jobs that are no longer
// shared with this account because the setting changed.
func (s *Server) dispatchCandidates(ctx context.Context, accountID string) ([]domain.Task, error) {
	tasks, err := s.store.DispatchCandidates(ctx, accountID)
	if err != nil {
		return nil, err
	}
	kept := make([]domain.Task, 0, len(tasks))
	for _, task := range tasks {
		if len(task.AllowedProfileIDs) > 0 {
			_, ok, err := s.taskProfile(ctx, task, accountID)
			if err != nil {
				return nil, err
			}
			if !ok {
				continue
			}
		}
		kept = append(kept, task)
	}
	return kept, nil
}

// chooseSharing sets which profiles may run a new or edited task. A nil choice
// shares it when it can be shared. The string is why an explicit request to
// share was refused.
func (s *Server) chooseSharing(ctx context.Context, task *domain.Task, choice *bool) (string, error) {
	task.AllowedProfileIDs = nil
	if choice != nil && !*choice {
		return "", nil
	}
	if !slices.Contains(s.config.SharedProfiles, task.ExecutionProfileID) {
		if choice == nil {
			return "", nil
		}
		return fmt.Sprintf("execution profile %q is not listed in shared_profiles", task.ExecutionProfileID), nil
	}
	refusal := "shared_profiles has no other profile to share with"
	allowed := []string{task.ExecutionProfileID}
	if task.RuntimeJobID != "" {
		refusal = "a job that starts a remote runtime job cannot be shared"
	} else {
		first, err := s.store.GetProfile(ctx, task.ExecutionProfileID)
		if err != nil {
			return "", err
		}
		for _, id := range s.config.SharedProfiles {
			if id == first.ID {
				continue
			}
			other, err := s.store.GetProfile(ctx, id)
			if errors.Is(err, store.ErrNotFound) {
				refusal = fmt.Sprintf("shared profile %q does not exist", id)
				continue
			}
			if err != nil {
				return "", err
			}
			if err := domain.CheckShareable(first, other); err != nil {
				refusal = err.Error()
				continue
			}
			allowed = append(allowed, id)
		}
	}
	if len(allowed) > 1 {
		task.AllowedProfileIDs = allowed
		return "", nil
	}
	if choice == nil {
		log.Printf("redline job %s is not shared: %s", task.ID, refusal)
		return "", nil
	}
	return refusal, nil
}

// sharedOffer records that one account left a job for another.
type sharedOffer struct {
	account string // who was given first call
	reason  string // the decision text for when that account takes it
}

// standing is how one account compares for a shared job. Values are rounded to
// whole points, so accounts that read the same count as level.
type standing struct {
	account string // the provider account ID
	spare   int    // weekly allowance left minus week left, in points
	short   int    // 5-hour window left, in points
}

func newStanding(accountID string, snapshot decision.UsageSnapshot, base decision.Result) standing {
	short := 1.0 // no 5-hour window, or one nobody has started
	if snapshot.Short != nil {
		short = snapshot.Short.Remaining
	}
	return standing{account: accountID, spare: points(base.PaceGap), short: points(short)}
}

func points(fraction float64) int { return int(math.Round(fraction * 100)) }

// beats is the tie-break: more weekly allowance to spare, then more of the
// 5-hour window left, then the job's first choice.
func (a standing) beats(b standing, firstChoice string) bool {
	switch {
	case a.spare != b.spare:
		return a.spare > b.spare
	case a.short != b.short:
		return a.short > b.short
	case a.account == firstChoice || b.account == firstChoice:
		return a.account == firstChoice
	default:
		return a.account < b.account
	}
}

// explainStanding says why winner beat loser.
func (s *Server) explainStanding(winner, loser standing) string {
	other := s.accountName(loser.account)
	switch {
	case winner.spare != loser.spare:
		return fmt.Sprintf("%d points spare, %s had %d", winner.spare, other, loser.spare)
	case winner.short != loser.short:
		return fmt.Sprintf("level with %s on %d points spare, but %d%% of its 5-hour window left against %d%%",
			other, winner.spare, winner.short, loser.short)
	default:
		return fmt.Sprintf("level with %s on %d points spare, and it is the job's first choice", other, winner.spare)
	}
}

// accountName is what the owner calls the AI behind an account.
func (s *Server) accountName(accountID string) string {
	account := s.config.Providers[accountID]
	if s.accountsOfProvider(account.Provider) == 1 {
		switch strings.ToLower(account.Provider) {
		case "claude":
			return "Claude"
		case "codex":
			return "ChatGPT"
		}
	}
	if account.Label != "" {
		return account.Label
	}
	return accountID
}

// beginSharedCheck starts a new automatic check for an account. Jobs it left
// for another account last time are not left a second time.
func (s *Server) beginSharedCheck(accountID string) {
	s.sharedMu.Lock()
	defer s.sharedMu.Unlock()
	if s.sharedOffers == nil {
		s.sharedOffers = make(map[string]map[string]sharedOffer)
		s.sharedEarlier = make(map[string]map[string]sharedOffer)
	}
	s.sharedEarlier[accountID] = s.sharedOffers[accountID]
	s.sharedOffers[accountID] = make(map[string]sharedOffer)
}

// settleShared decides whether an account takes a shared job it could start
// now, or leaves it for one with a better claim. The reason is empty when no
// other account was in the running.
func (s *Server) settleShared(
	ctx context.Context, accountID string, task domain.Task,
	snapshot decision.UsageSnapshot, base decision.Result, revisions map[string]profileRevision,
) (bool, string) {
	usable := s.usableProfiles(task)
	if len(usable) < 2 {
		return true, ""
	}
	name := s.accountName(accountID)
	s.sharedMu.Lock()
	offered := ""
	for other, offers := range s.sharedOffers {
		if offer, ok := offers[task.ID]; ok && other != accountID && offer.account == accountID {
			offered = offer.reason
		}
	}
	earlier, waited := s.sharedEarlier[accountID][task.ID]
	s.sharedMu.Unlock()
	if offered != "" {
		return true, offered
	}
	if waited {
		return true, fmt.Sprintf("%s took this: %s had first call but had not started it by the next check",
			name, s.accountName(earlier.account))
	}
	mine := newStanding(accountID, snapshot, base)
	firstChoice := ""
	var best *standing
	for index, id := range usable {
		profile, err := s.store.GetProfile(ctx, id)
		if err != nil {
			log.Printf("redline shared job %s: %v", task.ID, err)
			continue
		}
		if index == 0 {
			firstChoice = profile.ProviderAccountID
		}
		if profile.ProviderAccountID == accountID {
			continue
		}
		rival, able, err := s.couldStart(ctx, profile.ProviderAccountID, task, revisions)
		if err != nil {
			log.Printf("redline shared job %s: compare with %s: %v", task.ID, profile.ProviderAccountID, err)
			continue
		}
		if able && (best == nil || rival.beats(*best, firstChoice)) {
			best = &rival
		}
	}
	if best == nil {
		return true, ""
	}
	if mine.beats(*best, firstChoice) {
		return true, name + " took this: " + s.explainStanding(mine, *best)
	}
	why := s.explainStanding(*best, mine)
	winner := s.accountName(best.account)
	s.sharedMu.Lock()
	if s.sharedOffers[accountID] != nil {
		s.sharedOffers[accountID][task.ID] = sharedOffer{account: best.account, reason: winner + " took this: " + why}
	}
	s.sharedMu.Unlock()
	return false, "left for " + winner + ": " + why
}

// couldStart reports whether another account would start this task if it were
// checked now, from its stored usage reading. An account with a stale reading,
// one that is paused, busy or held, and one whose free places go to jobs ahead
// of this one, all count as not able.
func (s *Server) couldStart(
	ctx context.Context, accountID string, task domain.Task, revisions map[string]profileRevision,
) (standing, bool, error) {
	account, ok := s.config.Providers[accountID]
	if !ok || (account.IsDuet() && duet.Expired(s.now())) || config.RunLoginUnknown(account) != "" {
		return standing{}, false, nil
	}
	if paused, err := s.store.ProviderPaused(ctx, accountID); err != nil || paused {
		return standing{}, false, err
	}
	if account.IsAPICredits() {
		if _, reason := s.apiCreditsRunKey(ctx, accountID, account); reason != "" {
			return standing{}, false, nil
		}
	}
	snapshot, _, err := s.store.LatestSnapshot(ctx, accountID, account.Provider)
	if errors.Is(err, store.ErrNotFound) {
		return standing{}, false, nil
	}
	if err != nil {
		return standing{}, false, err
	}
	base, err := s.evaluateStoredProvider(ctx, accountID, snapshot)
	if err != nil || base.Decision == decision.Unknown {
		return standing{}, false, err
	}
	active, err := s.store.ActiveRunCount(ctx, accountID)
	if err != nil {
		return standing{}, false, err
	}
	concurrency, err := s.effectiveProviderConcurrency(ctx, accountID)
	if err != nil {
		return standing{}, false, err
	}
	free := providerDispatchCap(account, concurrency.MaxConcurrentRuns, base) - active
	if free <= 0 || creditsInFlightHold(account, snapshot, active) != "" {
		return standing{}, false, nil
	}
	tasks, err := s.dispatchCandidates(ctx, accountID)
	if err != nil {
		return standing{}, false, err
	}
	for _, candidate := range tasks {
		verdict, err := s.evaluateCandidate(ctx, accountID, candidate, "", snapshot, base, revisions)
		if err != nil {
			return standing{}, false, err
		}
		if !verdict.Eligible {
			if candidate.ID == task.ID {
				return standing{}, false, nil
			}
			continue
		}
		if candidate.ID == task.ID {
			return newStanding(accountID, snapshot, base), true, nil
		}
		if free--; free == 0 {
			return standing{}, false, nil
		}
	}
	return standing{}, false, nil
}
