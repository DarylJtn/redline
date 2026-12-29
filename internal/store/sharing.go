package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"slices"

	"github.com/croutoncreations/redline/internal/domain"
)

// ErrTaskClaimed means a job stopped being available between being chosen and
// being started, normally because another account started it first.
var ErrTaskClaimed = fmt.Errorf("%w: the job is no longer waiting", ErrConflict)

// taskAllowsProfile matches tasks t that may run under a profile. It takes the
// profile ID twice.
const taskAllowsProfile = `(t.execution_profile_id = ? OR EXISTS (
    SELECT 1 FROM json_each(t.allowed_profiles_json) WHERE value = ?))`

// allowedProfilesJSON checks a task's shared profiles and encodes them, first
// choice first. A task only one profile may run stores an empty list.
func allowedProfilesJSON(ctx context.Context, tx *sql.Tx, task domain.Task) (string, error) {
	allowed := []string{task.ExecutionProfileID}
	for _, id := range task.AllowedProfileIDs {
		if !slices.Contains(allowed, id) {
			allowed = append(allowed, id)
		}
	}
	if len(allowed) == 1 {
		return "[]", nil
	}
	if task.RuntimeJobID != "" {
		return "", fmt.Errorf("%w: a job that starts a remote runtime job cannot be shared", ErrConflict)
	}
	profiles, err := listProfiles(ctx, tx)
	if err != nil {
		return "", err
	}
	byID := make(map[string]domain.ExecutionProfile, len(profiles))
	for _, profile := range profiles {
		byID[profile.ID] = profile
	}
	for _, id := range allowed {
		profile, ok := byID[id]
		if !ok {
			return "", fmt.Errorf("%w: shared execution profile %q does not exist", ErrConflict, id)
		}
		if err := domain.CheckShareable(byID[task.ExecutionProfileID], profile); err != nil {
			return "", fmt.Errorf("%w: %w", ErrConflict, err)
		}
	}
	encoded, err := json.Marshal(allowed)
	if err != nil {
		return "", fmt.Errorf("encode allowed profiles: %w", err)
	}
	return string(encoded), nil
}

// checkProfileStillShareable refuses an edit that would stop a profile matching
// the others allowed to run the same job. Finished jobs never run again, so
// they do not count.
func checkProfileStillShareable(ctx context.Context, tx *sql.Tx, edited domain.ExecutionProfile) error {
	rows, err := tx.QueryContext(ctx, taskSelect+` WHERE t.state != 'completed' AND t.allowed_profiles_json != '[]'
AND `+taskAllowsProfile+` ORDER BY t.queue_sequence`, edited.ID, edited.ID)
	if err != nil {
		return fmt.Errorf("find jobs sharing a profile: %w", err)
	}
	defer rows.Close()
	var tasks []domain.Task
	for rows.Next() {
		task, err := scanTask(rows)
		if err != nil {
			return err
		}
		tasks = append(tasks, task)
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("find jobs sharing a profile: %w", err)
	}
	if len(tasks) == 0 {
		return nil
	}
	profiles, err := listProfiles(ctx, tx)
	if err != nil {
		return err
	}
	for _, task := range tasks {
		for _, other := range profiles {
			if other.ID == edited.ID || !task.AllowsProfile(other.ID) {
				continue
			}
			if err := domain.CheckShareable(edited, other); err != nil {
				return fmt.Errorf("%w: job %q can use either profile; keep it to one AI first: %w", ErrConflict, task.ID, err)
			}
		}
	}
	return nil
}
