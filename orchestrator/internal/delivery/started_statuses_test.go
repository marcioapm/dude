package delivery

import (
	"context"
	"slices"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/marciomartins/dude/orchestrator/internal/dbtest"
)

// NotStartedOrEnded leaves out of task_status exactly the statuses of a
// task started and not ended: a status added to the enum is placed on one
// side or the other here, not silently counted as started.
func TestNotStartedOrEndedLeavesTheStartedStatuses(t *testing.T) {
	_, owner := dbtest.Open(t)
	rows, err := owner.Query(context.Background(), `SELECT unnest(enum_range(NULL::task_status))::text`)
	if err != nil {
		t.Fatal(err)
	}
	all, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		t.Fatal(err)
	}
	var started []string
	for _, s := range all {
		if !slices.Contains(NotStartedOrEnded(), s) {
			started = append(started, s)
		}
		if NotStarted(s) && Ended(s) {
			t.Errorf("%s is both not started and ended", s)
		}
	}
	slices.Sort(started)
	if want := []string{"awaiting_input", "ready_to_merge", "review", "running"}; !slices.Equal(started, want) {
		t.Errorf("started and not ended: %q, want %q", started, want)
	}
}
