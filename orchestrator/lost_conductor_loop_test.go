package orchestrator_test

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/marciomartins/dude/orchestrator/internal/delivery"
	"github.com/marciomartins/dude/orchestrator/internal/fakelux"
	"github.com/marciomartins/dude/orchestrator/internal/lux"
)

// dude#537: a talker whose lux Run is lost, with a message lux took and
// its agent never read (so the park un-sends it and the Run is due to
// resume at once), and whose every resume is lost again before it places
// (lux: "host unreachable; output not uploaded yet"). Returns the talker,
// its Run.
func lostEveryResume(t *testing.T, kind string) (*talking, string) {
	tk, run := talkers(t)[kind](t)
	tk.messageUnread(run, "did the build pass?")
	tk.lux.LoseStarts("dude.run="+run, 1_000_000)
	tk.stopOnItsOwn(run, "lost")
	tk.releaseInput()
	return tk, run
}

// messageUnread holds the agent's input on the fake's InputGate (until
// releaseInput, or the test's end), writes text to the talker's Run and
// waits for lux to have it.
func (tk *talking) messageUnread(run, text string) {
	tk.t.Helper()
	tk.lux.InputGate = make(chan struct{})
	tk.t.Cleanup(func() {
		if tk.lux.InputGate != nil {
			tk.releaseInput()
		}
	})
	if status, reached := tk.write(text); status != 200 || reached != run {
		tk.t.Fatalf("the message: %d reached %q, want %s", status, reached, run)
	}
	tk.until("the message sent to lux", func() bool {
		return tk.count(`SELECT count(*) FROM directives WHERE run_id = $1 AND sent_at IS NOT NULL AND delivered_at IS NULL`, run) == 1
	})
}

// pumpFor pumps the world for d.
func (tk *talking) pumpFor(d time.Duration) {
	for end := time.Now().Add(d); time.Now().Before(end); {
		tk.pump()
		time.Sleep(untilPoll)
	}
}

// unparks counts the Run's run.unparked: its resumes.
func (tk *talking) unparks(run string) int {
	return tk.count(`SELECT count(*) FROM events WHERE run_id = $1 AND event_type = 'run.unparked'`, run)
}

// parks is each run.parked's stoppedInARow and resumeAfter, as "n:s".
func (tk *talking) parks(run string) string {
	tk.t.Helper()
	rows, err := tk.owner.Query(context.Background(), `SELECT payload->>'stoppedInARow' || ':' || (payload->>'resumeAfter')
		FROM events WHERE run_id = $1 AND event_type = 'run.parked' ORDER BY cursor`, run)
	if err != nil {
		tk.t.Fatal(err)
	}
	waits, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		tk.t.Fatal(err)
	}
	return strings.Join(waits, " ")
}

// endedAfterItsResumes waits for the talker's Run to be ended once, after
// delivery.StoppedResumes resumes each waiting twice the one before from
// 5 s, and checks that the message it never read was handed over in the
// transaction that ended it (EndConductor, EndBrainstorm; not the sweep's
// handOverUnheard) to its one successor, and answered once.
func (tk *talking) endedAfterItsResumes(run, text string) {
	tk.t.Helper()
	tk.until("the lost Run ended", func() bool {
		return tk.count(`SELECT count(*) FROM runs WHERE id = $1 AND status = 'completed'`, run) == 1
	})
	tk.until("a new Run to answer the message", func() bool {
		next := tk.latest()
		if next == run || next == "" {
			return false
		}
		said := tk.said(next)
		return len(said) > 0 && strings.Contains(said[len(said)-1], text)
	})
	tk.pumpFor(time.Second)
	if n := tk.count(`SELECT count(*) FROM events WHERE run_id = $1 AND event_type = 'run.completed'`, run); n != 1 {
		tk.t.Errorf("%d run.completed, want 1:\n%s", n, tk.describeRuns())
	}
	if n := tk.unparks(run); n != delivery.StoppedResumes {
		tk.t.Errorf("%d resumes before the hand-over, want %d", n, delivery.StoppedResumes)
	}
	var want []string
	for i := 1; i <= delivery.StoppedResumes; i++ {
		want = append(want, fmt.Sprintf("%d:%d", i, 5<<(i-1)))
	}
	if got, want := tk.parks(run), strings.Join(want, " "); got != want {
		tk.t.Errorf("parks (stops in a row:resume after s) %q, want %q", got, want)
	}
	// One successor, created in the transaction that ended the Run: its
	// run.created and the ended Run's run.completed share a transaction id.
	next := tk.latest()
	if n := tk.count(`SELECT count(*) FROM runs n JOIN runs o ON o.id = $1
		WHERE n.id <> o.id AND n.role = o.role AND n.created_at >= o.created_at
		  AND (n.task_id = o.task_id OR n.session_id = o.session_id)`, run); n != 1 {
		tk.t.Errorf("%d successors of the ended Run, want 1:\n%s", n, tk.describeRuns())
	}
	if n := tk.count(`SELECT count(*) FROM events c JOIN events n ON n.run_id = $2 AND n.event_type = 'run.created'
		WHERE c.run_id = $1 AND c.event_type = 'run.completed' AND c.xmin::text = n.xmin::text`, run, next); n != 1 {
		tk.t.Errorf("the successor %s was not created in the transaction that ended %s (the sweep's backstop handed the message on)", next, run)
	}
	if n := tk.count(`SELECT count(*) FROM events WHERE run_id = $1 AND event_type = 'run.directive.failed' AND payload->>'nextRunId' = $2`,
		run, next); n != 1 {
		tk.t.Errorf("%d of the ended Run's messages handed to %s, want 1", n, next)
	}
	// Answered once, by the successor alone.
	if n := tk.count(`SELECT count(*) FROM events e JOIN runs n ON n.id = e.run_id JOIN runs o ON o.id = $1
		WHERE e.event_type = 'agent.message' AND strpos(e.payload->>'text', $2) > 0
		  AND (n.task_id = o.task_id OR n.session_id = o.session_id)`, run, text); n != 1 {
		tk.t.Errorf("the message answered %d times, want once", n)
	}
}

// A lost talker whose every resume is lost again is not resumed in a tight
// loop: its resumes back off, and after delivery.StoppedResumes of them it
// is ended once, its unread message handed to the next.
func TestALostConductorWhoseResumesAreLostIsNotResumedInALoop(t *testing.T) {
	for _, kind := range []string{"conductor", "brainstorm"} {
		t.Run(kind, func(t *testing.T) {
			tk, run := lostEveryResume(t, kind)
			tk.pumpFor(4 * time.Second)
			if n := tk.unparks(run); n > 1 {
				t.Fatalf("%d park/unpark cycles in 4 s: the lost Run is resumed in a loop\n%s", n, tk.describeRuns())
			}
			// Past the budget it is ended, once, as a Run lux cannot resume.
			tk.syncer.RetryAhead = time.Hour
			tk.endedAfterItsResumes(run, "did the build pass?")
		})
	}
}

// A resume that runs and is lost before its agent reads anything counts:
// in round 1 lux's running ended the streak, and a flapping host resumed
// the conductor every 5 s for ever. Only the agent taking a turn ends it.
func TestALostConductorWhoseResumesRunThenAreLostIsEndedAfterItsResumes(t *testing.T) {
	tk, run := talkers(t)["conductor"](t)
	tk.syncer.RetryAhead = time.Hour
	tk.messageUnread(run, "did the build pass?")
	id := tk.luxRunOf(run)
	// Each resume runs, and is lost as dude reads that it does, before the
	// held message reaches its agent.
	var mu sync.Mutex
	lost := map[int64]bool{}
	tk.lux.BeforeEvent(func(runID string, eventID int64, typ string) {
		if runID != id || typ != "state" || tk.lux.EventState(runID, eventID) != "running" {
			return
		}
		mu.Lock()
		first := !lost[eventID]
		lost[eventID] = true
		mu.Unlock()
		if first && tk.lux.State(runID) == "running" {
			tk.lux.Lose(runID)
		}
	})
	t.Cleanup(func() { tk.lux.BeforeEvent(nil) })
	tk.stopOnItsOwn(run, "lost")
	tk.until("the lost conductor ended", func() bool {
		return tk.count(`SELECT count(*) FROM runs WHERE id = $1 AND status = 'completed'`, run) == 1
	})
	tk.lux.BeforeEvent(nil)
	if n := tk.count(`SELECT count(*) FROM run_resumes WHERE run_id = $1 AND running_at IS NOT NULL`, run); n == 0 {
		t.Errorf("no resume reached running: the test did not lose them after they ran")
	}
	tk.releaseInput()
	tk.endedAfterItsResumes(run, "did the build pass?")
}

// failingResumes fails the first n resumes lux is asked for, as lux
// answering 503 does: retryLater backs the Run off and counts each in
// runs.retry_failures.
type failingResumes struct {
	lux.Client
	mu     sync.Mutex
	n      int
	failed int
}

func (f *failingResumes) Resume(ctx context.Context, id string, in lux.ResumeInput) (lux.Run, error) {
	f.mu.Lock()
	if f.n > 0 && !in.ValidateOnly {
		f.n--
		f.failed++
		f.mu.Unlock()
		return lux.Run{}, &lux.Error{Status: 503, Code: "unavailable", Message: "lux is restarting"}
	}
	f.mu.Unlock()
	return f.Client.Resume(ctx, id, in)
}

// Lux calls that failed (retryLater, runs.retry_failures) are not stops:
// a conductor whose resume calls failed three times, then whose every
// resume is lost, still has its three resumes before it is ended.
func TestALostConductorsFailedResumeCallsAreNotItsStops(t *testing.T) {
	tk, run := lostEveryResume(t, "conductor")
	f := &failingResumes{Client: tk.syncer.Lux, n: 3}
	tk.syncer.Lux = f
	tk.syncer.RetryAhead = time.Hour
	tk.until("three failed resume calls counted", func() bool {
		f.mu.Lock()
		defer f.mu.Unlock()
		return f.failed == 3
	})
	tk.endedAfterItsResumes(run, "did the build pass?")
}

// One lost once whose resume then comes back resumes as before, and its
// budget starts again: lost again later, it is resumed again.
func TestALostConductorThatComesBackResumesAndItsBudgetResets(t *testing.T) {
	tk, run := lostEveryResume(t, "conductor")
	tk.lux.LoseStarts("dude.run="+run, 1)
	tk.syncer.RetryAhead = time.Hour
	tk.resumedAnswering(run, "did the build pass?")
	if n := tk.count(`SELECT count(*) FROM runs WHERE id = $1 AND harness_state ? 'stoppedInARow'`, run); n != 0 {
		t.Errorf("stops in a row still counted after a resume whose agent took its turn")
	}
	// Lost again, twice in a row, then back: the budget is whole again.
	tk.lux.LoseStarts("dude.run="+run, delivery.StoppedResumes-1)
	tk.messageUnread(run, "and the tests?")
	tk.stopOnItsOwn(run, "lost")
	tk.releaseInput()
	tk.resumedAnswering(run, "and the tests?")
	if n := tk.count(`SELECT count(*) FROM runs WHERE id = $1 AND status IN ('completed', 'failed')`, run); n != 0 {
		t.Errorf("the Run was ended:\n%s", tk.describeRuns())
	}
}

// ABS-38: a talker whose host was lost before it uploaded its snapshot.
// lux reports the lost Run with a snapshot on no host and never uploaded
// (GET's resume), and would end any resume of it lost again at once ("its
// snapshot is no longer available"): it is not resumed at all, but ended
// at once, its unread message handed to its one successor in the same
// transaction, with no park and no unpark.
func TestALostTalkerWhoseSnapshotIsGoneIsHandedOverWithoutAResume(t *testing.T) {
	for _, kind := range []string{"conductor", "brainstorm"} {
		t.Run(kind, func(t *testing.T) {
			tk, run := talkers(t)[kind](t)
			tk.syncer.RetryAhead = time.Hour
			text := "did the build pass?"
			tk.messageUnread(run, text)
			id := tk.luxRunOf(run)
			tk.lux.LoseBeforeUpload(id)
			tk.releaseInput()
			tk.until("the lost Run ended", func() bool {
				return tk.count(`SELECT count(*) FROM runs WHERE id = $1 AND status = 'completed'`, run) == 1
			})
			tk.until("a new Run to answer the message", func() bool {
				next := tk.latest()
				if next == run || next == "" {
					return false
				}
				said := tk.said(next)
				return len(said) > 0 && strings.Contains(said[len(said)-1], text)
			})
			tk.pumpFor(time.Second)
			for _, r := range tk.lux.Runs() {
				if r.ID == id && r.Resumed != 0 {
					t.Errorf("lux Run %s resumed %d times, want none (calls %v)", id, r.Resumed, r.Calls)
				}
			}
			if n, p := tk.unparks(run), tk.parks(run); n != 0 || p != "" {
				t.Errorf("%d unparks, parks %q: want no park/unpark cycle", n, p)
			}
			if n := tk.count(`SELECT count(*) FROM events WHERE run_id = $1 AND event_type = 'run.completed'
				AND payload->>'reason' LIKE '%state could not be recovered%'`, run); n != 1 {
				t.Errorf("%d run.completed saying its state could not be recovered, want 1:\n%s", n, tk.describeRuns())
			}
			next := tk.latest()
			if n := tk.count(`SELECT count(*) FROM runs n JOIN runs o ON o.id = $1
				WHERE n.id <> o.id AND n.role = o.role AND n.created_at >= o.created_at
				  AND (n.task_id = o.task_id OR n.session_id = o.session_id)`, run); n != 1 {
				t.Errorf("%d successors of the ended Run, want 1:\n%s", n, tk.describeRuns())
			}
			if n := tk.count(`SELECT count(*) FROM events c JOIN events n ON n.run_id = $2 AND n.event_type = 'run.created'
				WHERE c.run_id = $1 AND c.event_type = 'run.completed' AND c.xmin::text = n.xmin::text`, run, next); n != 1 {
				t.Errorf("the successor %s was not created in the transaction that ended %s", next, run)
			}
			if n := tk.count(`SELECT count(*) FROM events WHERE run_id = $1 AND event_type = 'run.directive.failed' AND payload->>'nextRunId' = $2`,
				run, next); n != 1 {
				t.Errorf("%d of the ended Run's messages handed to %s, want 1", n, next)
			}
		})
	}
}

// A lost talker lux still holds the snapshot of (uploaded: a spot reclaim,
// a host lost after its upload) says so in GET's resume, and is resumed,
// the same lux Run answering.
func TestALostTalkerWhoseSnapshotWasUploadedIsResumed(t *testing.T) {
	tk, run := talkers(t)["conductor"](t)
	tk.syncer.RetryAhead = time.Hour
	tk.messageUnread(run, "did the build pass?")
	id := tk.luxRunOf(run)
	tk.stopOnItsOwn(run, "lost")
	lr, err := tk.syncer.Lux.Get(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	// As lux: a lost host's copy is gone (hostsGone), so onHosts is empty
	// and only the upload makes it resumable.
	if lr.Resume == nil || !lr.Resume.Uploaded || len(lr.Resume.OnHosts) != 0 || lr.SnapshotGone() {
		t.Fatalf("lux's resume of a Run lost after its upload: %+v", lr.Resume)
	}
	tk.releaseInput()
	tk.resumedAnswering(run, "did the build pass?")
	if n := tk.unparks(run); n != 1 {
		t.Errorf("%d resumes, want 1", n)
	}
}

// A lost talker whose snapshot lux still has but never uploaded and no
// host holds (its host copy cleared by a restore on its own host while the
// upload was pending, then its placement lost without its host's being
// declared gone: a runner restart, a lease expiry). GET's resume looks like
// a gone one's, never uploaded and on no host, but lux's blocker is not
// "no longer available": it is resumed as any lost talker, not handed over.
func TestALostTalkerWhoseSnapshotUploadIsPendingIsResumed(t *testing.T) {
	for _, kind := range []string{"conductor", "brainstorm"} {
		t.Run(kind, func(t *testing.T) {
			tk, run := talkers(t)[kind](t)
			tk.syncer.RetryAhead = time.Hour
			text := "did the build pass?"
			tk.messageUnread(run, text)
			id := tk.luxRunOf(run)
			tk.lux.LoseUploadPending(id)
			lr, err := tk.syncer.Lux.Get(context.Background(), id)
			if err != nil {
				t.Fatal(err)
			}
			if lr.Resume == nil || lr.Resume.Snapshot == nil || lr.Resume.Uploaded || len(lr.Resume.OnHosts) != 0 ||
				len(lr.Resume.Blockers) != 1 || lr.Resume.Blockers[0] != fakelux.UploadPendingBlocker {
				t.Fatalf("lux's resume of a Run lost with its upload pending: %+v", lr.Resume)
			}
			tk.releaseInput()
			tk.resumedAnswering(run, text)
			if n := tk.unparks(run); n != 1 {
				t.Errorf("%d resumes, want 1", n)
			}
			if n := tk.count(`SELECT count(*) FROM runs WHERE id = $1 AND status = 'completed'`, run); n != 0 {
				t.Errorf("the Run was ended:\n%s", tk.describeRuns())
			}
		})
	}
}
