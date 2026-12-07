package orchestrator_test

import (
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
)

// dude#537: a conductor whose lux Run is lost, with a message lux took and
// its agent never read (so the park un-sends it and the Run is due to
// resume at once), and whose every resume is lost again before it places
// (lux: "host unreachable; output not uploaded yet"). Returns the talker,
// its Run, and the label that loses its starts.
func lostEveryResume(t *testing.T) (*talking, string, string) {
	tk, run := talkers(t)["conductor"](t)
	tk.lux.InputGate = make(chan struct{})
	if status, reached := tk.write("did the build pass?"); status != 200 || reached != run {
		t.Fatalf("the message: %d reached %q, want %s", status, reached, run)
	}
	tk.until("the message sent to lux", func() bool {
		return tk.count(`SELECT count(*) FROM directives WHERE run_id = $1 AND sent_at IS NOT NULL AND delivered_at IS NULL`, run) == 1
	})
	label := "dude.run=" + run
	tk.lux.LoseStarts(label, 1_000_000)
	tk.stopOnItsOwn(run, "lost")
	tk.releaseInput()
	return tk, run, label
}

// pumpFor pumps the world for d.
func (tk *talking) pumpFor(d time.Duration) {
	for end := time.Now().Add(d); time.Now().Before(end); {
		tk.pump()
		time.Sleep(untilPoll)
	}
}

func (tk *talking) parkCycles(run string) (parked, unparked int) {
	return tk.count(`SELECT count(*) FROM events WHERE run_id = $1 AND event_type = 'run.parked'`, run),
		tk.count(`SELECT count(*) FROM events WHERE run_id = $1 AND event_type = 'run.unparked'`, run)
}

// A lost conductor whose every resume is lost again is not resumed in a
// tight loop: its resumes back off, waiting longer each time, and after
// delivery.StoppedResumes of them it is ended once as any conductor lux cannot
// resume is (endConductor), its unread message handed to the next.
func TestALostConductorWhoseResumesAreLostIsNotResumedInALoop(t *testing.T) {
	tk, run, _ := lostEveryResume(t)
	tk.pumpFor(4 * time.Second)
	parked, unparked := tk.parkCycles(run)
	t.Logf("in 4 s: %d run.parked, %d run.unparked", parked, unparked)
	if unparked > 1 {
		t.Fatalf("%d park/unpark cycles in 4 s: the lost conductor is resumed in a loop\n%s", unparked, tk.describeRuns())
	}
	// Past the budget it is ended, once, as a conductor lux cannot resume.
	tk.syncer.RetryAhead = time.Hour
	tk.until("the lost conductor ended", func() bool {
		return tk.count(`SELECT count(*) FROM runs WHERE id = $1 AND status = 'completed'`, run) == 1
	})
	tk.pumpFor(time.Second)
	if n := tk.count(`SELECT count(*) FROM events WHERE run_id = $1 AND event_type = 'run.completed'`, run); n != 1 {
		t.Errorf("%d run.completed, want 1:\n%s", n, tk.describeRuns())
	}
	if _, unparked := tk.parkCycles(run); unparked != 3 {
		t.Errorf("%d resumes before the hand-over, want 3", unparked)
	}
	// The waits grow: each park after a stop puts its resume off longer.
	var waits []string
	rows, err := tk.owner.Query(t.Context(), `SELECT payload->>'stoppedInARow' || ':' || (payload->>'resumeAfter')
		FROM events WHERE run_id = $1 AND event_type = 'run.parked' ORDER BY cursor`, run)
	if err != nil {
		t.Fatal(err)
	}
	waits, err = pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(waits, " ") != "1:5 2:10 3:20" {
		t.Errorf("parks (stops in a row:resume after s) %v, want 1:5 2:10 3:20", waits)
	}
	// The message it never read reaches its successor, which answers it.
	tk.until("a new conductor to answer the message", func() bool {
		next := tk.latest()
		if next == run {
			return false
		}
		said := tk.said(next)
		return len(said) > 0 && strings.Contains(said[len(said)-1], "did the build pass?")
	})
}

// One lost once whose resume then comes back resumes as before, and its
// budget starts again: lost again later, it is resumed again.
func TestALostConductorThatComesBackResumesAndItsBudgetResets(t *testing.T) {
	tk, run, label := lostEveryResume(t)
	tk.lux.LoseStarts(label, 1)
	tk.syncer.RetryAhead = time.Hour
	tk.resumedAnswering(run, "did the build pass?")
	if n := tk.count(`SELECT retry_failures FROM runs WHERE id = $1`, run); n != 0 {
		t.Errorf("retry_failures %d after a resume that ran, want 0", n)
	}
	// Lost again, twice in a row, then back: the budget is whole again.
	tk.lux.LoseStarts(label, 2)
	tk.lux.InputGate = make(chan struct{})
	if status, reached := tk.write("and the tests?"); status != 200 || reached != run {
		t.Fatalf("the second message: %d reached %q", status, reached)
	}
	tk.until("the second message sent to lux", func() bool {
		return tk.count(`SELECT count(*) FROM directives WHERE run_id = $1 AND sent_at IS NOT NULL AND delivered_at IS NULL`, run) == 1
	})
	tk.stopOnItsOwn(run, "lost")
	tk.releaseInput()
	tk.resumedAnswering(run, "and the tests?")
	if n := tk.count(`SELECT count(*) FROM runs WHERE id = $1 AND status IN ('completed', 'failed')`, run); n != 0 {
		t.Errorf("the Run was ended:\n%s", tk.describeRuns())
	}
}
