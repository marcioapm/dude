package orchestrator_test

// The conductor's edits (design: the conductor, step 6), through the
// orchestrator's real code: its writable checkout kept current by the
// fake lux's fast-forward syncs, its publish tool, the syncer taking the
// pushed commits to the task branch through the fake GitHub, and the pull
// request gate refusing its unreviewed commit.

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/marciomartins/dude/orchestrator/internal/agenttools"
	"github.com/marciomartins/dude/orchestrator/internal/delivery"
	"github.com/marciomartins/dude/orchestrator/internal/fakelux"
	"github.com/marciomartins/dude/orchestrator/internal/lux"
)

// editing is a conducted task after its implementer: the task branch has
// a head, the delivery waits on the conductor after implement, and the
// conductor runs on a checkout it may change.
type editing struct {
	*world
	task, cond, branch string
}

func newEditing(t *testing.T, opts ...func(*world)) *editing {
	t.Helper()
	w := conducting(t, opts...)
	e := &editing{world: w, task: w.task()}
	e.cond = w.talk(e.task)
	e.branch = delivery.BranchFor(e.task, 1)
	w.implemented(e.task)
	return e
}

// newCommitted is editing with the conductor woken after implement, its
// checkout on the task branch's head, and a small fix committed there,
// ready to publish; returns the commit.
func newCommitted(t *testing.T) (*editing, string) {
	t.Helper()
	e := newEditing(t)
	e.wokenWith(e.task, "after implement")
	e.current()
	return e, e.commit(map[string]string{"README.md": "# target\n\nfixed\n"})
}

// work is the conductor's checkout of the task's repository, in the fake lux.
func (e *editing) work() string {
	e.t.Helper()
	dir, err := e.lux.Checkout(e.luxRunOf(e.cond), "target")
	if err != nil {
		e.t.Fatal(err)
	}
	return dir
}

func (e *editing) git(args ...string) string {
	e.t.Helper()
	out, err := exec.Command("git", append([]string{"-C", e.work(), "-c", "user.name=c", "-c", "user.email=c@x"}, args...)...).CombinedOutput()
	if err != nil {
		e.t.Fatalf("git %v: %v %s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

// commit writes files in the conductor's checkout and commits them.
func (e *editing) commit(files map[string]string) string {
	e.t.Helper()
	for path, content := range files {
		full := filepath.Join(e.work(), path)
		_ = os.MkdirAll(filepath.Dir(full), 0o755)
		if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
			e.t.Fatal(err)
		}
	}
	e.git("add", "-A")
	e.git("commit", "-q", "-m", "conductor edit")
	return e.git("rev-parse", "HEAD")
}

// current puts the conductor's checkout on the task branch at its head, as
// the conductor does when told (git switch -C <branch> lux/<branch>).
func (e *editing) current() {
	e.t.Helper()
	e.git("fetch", "-q", "origin")
	e.git("switch", "-q", "-C", e.branch, e.gh.SHA(e.branch))
}

// published waits for the publish to settle, and returns its status and error.
func (e *editing) published(id string) (string, string) {
	e.t.Helper()
	var status, why string
	e.until("the publish "+id+" settled", func() bool {
		_ = e.owner.QueryRow(context.Background(), `SELECT status, COALESCE(error, '') FROM conductor_publishes WHERE id = $1`, id).
			Scan(&status, &why)
		return status == delivery.PublishPublished || status == delivery.PublishRefused
	})
	return status, why
}

func (e *editing) publish() string {
	e.t.Helper()
	out := e.must(e.task, "publish", `{"message":"a small fix"}`)
	id, _ := out["publishId"].(string)
	if id == "" || out["status"] != "publishing" {
		e.t.Fatalf("publish: %v", out)
	}
	return id
}

// The conductor's spec: its repository writable, with a push branch of
// its own, as a phase's per-Run branch.
func TestTheConductorsCheckoutIsWritableWithABranchOfItsOwn(t *testing.T) {
	w := conducting(t)
	task := w.task()
	conductor := w.talk(task)
	var spec lux.Spec
	_ = json.Unmarshal([]byte(w.conductorSpecOf(task)), &spec)
	if spec.Git == nil || len(spec.Git.Repositories) != 1 || spec.Git.Repositories[0].Push != nil {
		t.Fatalf("repositories %+v, want target writable", spec.Git)
	}
	if want := fmt.Sprintf("dude/%s/run-%s", task, conductor); spec.Git.Push == nil || spec.Git.Push.Branch != want {
		t.Errorf("push %+v, want %s", spec.Git.Push, want)
	}
}

// A conductor started once the task branch exists checks it out by name,
// where lux's fast-forward can move it (lux never switches branches).
func TestALaterConductorIsCheckedOutOnTheTaskBranch(t *testing.T) {
	e := newEditing(t)
	mustExec(t, e.owner, `UPDATE runs SET lux_state = 'terminated' WHERE id = $1`, e.cond)
	if status, out := e.chat(e.task, "are you there?"); status != 201 {
		t.Fatalf("chat: %d %v", status, out)
	}
	var spec lux.Spec
	_ = json.Unmarshal([]byte(e.conductorSpecOf(e.task)), &spec)
	if spec.Git == nil || spec.Git.Repositories[0].Ref != e.branch {
		t.Fatalf("the new conductor's checkout: %+v, want %s", spec.Git, e.branch)
	}
}

// A read-only repository stays read-only for the conductor too.
func TestAReadOnlyRepositoryStaysReadOnlyForTheConductor(t *testing.T) {
	w := conducting(t)
	task := w.task()
	if err := w.app.InOrg(context.Background(), w.org, func(tx pgx.Tx) error {
		return delivery.NameOnlyRepository(context.Background(), tx, task)
	}); err != nil {
		t.Fatal(err)
	}
	mustExec(t, w.owner, `UPDATE task_repositories SET access = 'read' WHERE task_id = $1`, task)
	w.talk(task)
	var spec lux.Spec
	_ = json.Unmarshal([]byte(w.conductorSpecOf(task)), &spec)
	if spec.Git == nil || spec.Git.Repositories[0].Push == nil || *spec.Git.Repositories[0].Push {
		t.Errorf("a read repository: %+v", spec.Git)
	}
}

// A wake of the running conductor syncs its writable repository to the
// task branch, fast-forward, before the note. Started before the branch
// existed, its checkout is on another branch, which lux never switches:
// the note says how to take it. Once on the branch, the next wake moves
// it to the branch's head.
func TestAWakeBringsTheConductorsCheckoutCurrentFirst(t *testing.T) {
	e := newEditing(t)
	note := e.heard("after implement")
	lr := e.luxRunOf(e.cond)
	var syncs [][]lux.SyncRef
	for _, r := range e.lux.Runs() {
		if r.ID == lr {
			syncs = r.Syncs
		}
	}
	if len(syncs) == 0 || len(syncs[0]) != 1 || syncs[0][0] != (lux.SyncRef{Repo: "target", Ref: e.branch, Mode: lux.SyncFastForward}) {
		t.Fatalf("syncs %v, want target to %s fast-forward", syncs, e.branch)
	}
	// The sync went to lux before the note did.
	calls := callsOf(e, lr)
	if s, i := slices.Index(calls, "sync"), slices.Index(calls, "input"); s < 0 || i < s {
		t.Errorf("lux was asked %v: the note before the sync", calls)
	}
	if want := "target: your checkout is 1 behind and not on the task branch; `git switch -C " + e.branch; !strings.Contains(note, want) {
		t.Errorf("the note %q lacks %q", note, want)
	}
	// On the branch, one commit behind it: the next wake fast-forwards it.
	e.current()
	e.git("reset", "-q", "--hard", "HEAD~1")
	e.must(e.task, "decide", `{"action":"next"}`)
	e.until("after the review round", func() bool { return e.decisionAt(e.task) == delivery.PointReviewed })
	if note := e.heard("after a review round"); strings.Contains(note, "your checkout") {
		t.Errorf("a fast-forward told: %q", note)
	}
	if got, want := e.git("rev-parse", "HEAD"), e.gh.SHA(e.branch); got != want {
		t.Errorf("checkout at %s, want the task branch's %s", got, want)
	}
}

func callsOf(e *editing, lr string) []string {
	for _, r := range e.lux.Runs() {
		if r.ID == lr {
			return r.Calls
		}
	}
	return nil
}

// heard waits for lux to have given the conductor an input saying want,
// and returns it: what its agent read, the lines dude added to a note
// included.
func (e *editing) heard(want string) string {
	e.t.Helper()
	var got string
	e.until("the conductor told "+want, func() bool {
		for _, r := range e.lux.Runs() {
			if r.ID != e.luxRunOf(e.cond) {
				continue
			}
			for _, in := range r.Inputs {
				if strings.Contains(in, want) {
					got = in
					return true
				}
			}
		}
		return false
	})
	return got
}

// A checkout with work of its own is kept, and the note says how far
// behind it is and how to take the branch in.
func TestAKeptCheckoutIsToldInTheWakeNote(t *testing.T) {
	e := newEditing(t)
	e.wokenWith(e.task, "after implement")
	// Local work on the task branch, then the branch moves on under it (a fix).
	e.current()
	e.commit(map[string]string{"NOTE.md": "mine\n"})
	if err := os.WriteFile(filepath.Join(e.work(), "WIP.md"), []byte("wip\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	e.git("add", "WIP.md")
	e.must(e.task, "decide", `{"action":"next"}`)
	e.until("after the review round", func() bool { return e.decisionAt(e.task) == delivery.PointReviewed })
	e.must(e.task, "start_phase", `{"phase":"fix"}`)
	e.until("after the fix", func() bool { return e.decisionAt(e.task) == delivery.PointFixed })
	note := e.heard("after a fix")
	want := "target: your checkout is 1 behind and has local changes and 1 commits of its own; `git merge lux/" + e.branch + "`"
	if !strings.Contains(note, want) {
		t.Errorf("the note %q lacks %q", note, want)
	}
}

// A checkout off the task branch with nothing of the conductor's own on it
// is news, not a reason for a turn: a sync with no note queued (a person's
// message) records the line and wakes nobody; the next note carries it,
// once.
func TestAnOffBranchCheckoutRidesOnTheNextNote(t *testing.T) {
	// The scripted conductor answers wakes in prose, and this test counts wake notes.
	e := newEditing(t, withoutIdleTurnWake)
	e.wokenWith(e.task, "after implement")
	offBranch := "your checkout is 1 behind and not on the task branch"
	notesSaying := `SELECT count(*) FROM events WHERE task_id = $1 AND event_type = 'conductor.woken'
		AND strpos(payload->>'text', $2) > 0`
	before := e.count(notesSaying, e.task, offBranch)
	if status, out := e.chat(e.task, "how is it going?"); status >= 300 {
		t.Fatalf("chat: %d %v", status, out)
	}
	pending := `SELECT count(*) FROM conductor_wakes WHERE task_id = $1 AND delivered_at IS NULL AND strpos(line, $2) > 0`
	e.until("the off-branch line recorded", func() bool { return e.count(pending, e.task, offBranch) == 1 })
	// Past the wake window, over several sweeps: still no note for it.
	time.Sleep(100 * time.Millisecond)
	for range 5 {
		e.pump()
	}
	if n := e.count(notesSaying, e.task, offBranch); n != before {
		t.Fatalf("%d notes woke the conductor for the off-branch line alone", n-before)
	}
	if n := e.count(pending, e.task, offBranch); n != 1 {
		t.Fatalf("the off-branch line is no longer waiting (%d pending)", n)
	}
	// A real reason: its note carries the line, said once.
	e.must(e.task, "decide", `{"action":"next"}`)
	e.until("after the review round", func() bool { return e.decisionAt(e.task) == delivery.PointReviewed })
	note := e.wokenWith(e.task, "after a review round")
	if n := strings.Count(note, offBranch); n != 1 {
		t.Errorf("the next note says the off-branch line %d times: %q", n, note)
	}
	if n := e.count(pending, e.task, offBranch); n != 0 {
		t.Errorf("%d off-branch lines still waiting after the note", n)
	}
}

func TestANewerCheckoutSyncSupersedesOnlyItsOwnRidingWarning(t *testing.T) {
	// The scripted conductor answers wakes in prose, and this test counts wake notes.
	e := newEditing(t, withoutIdleTurnWake)
	e.wokenWith(e.task, "after implement")
	pending := `SELECT count(*) FROM conductor_wakes WHERE task_id = $1 AND delivered_at IS NULL AND strpos(line, $2) > 0`
	if status, out := e.chat(e.task, "check the checkout"); status >= 300 {
		t.Fatalf("chat: %d %v", status, out)
	}
	offBranch := "target: your checkout is 1 behind and not on the task branch"
	e.until("the first sync's pending warning", func() bool { return e.count(pending, e.task, offBranch) == 1 })
	otherWarning := "other: your checkout is 2 behind and not on the task branch"
	mustExec(t, e.owner, `INSERT INTO conductor_wakes (id, organization_id, task_id, kind, key, line)
		VALUES ('cwk_other_repo', $1, $2, 'checkout', $3, $4)`, e.org, e.task, delivery.RideWakeKey("checkout:earlier:other"), otherWarning)
	var previousSync string
	if err := e.owner.QueryRow(context.Background(), `SELECT checkout_sync_id FROM runs WHERE id = $1`, e.cond).Scan(&previousSync); err != nil {
		t.Fatal(err)
	}
	e.current()
	if status, out := e.chat(e.task, "check again on the task branch"); status >= 300 {
		t.Fatalf("chat: %d %v", status, out)
	}
	e.until("the newer successful sync finished", func() bool {
		return e.count(`SELECT count(*) FROM runs WHERE id = $1 AND checkout_sync_id <> $2 AND cardinality(checkout_sync_repos) = 0`, e.cond, previousSync) == 1
	})
	if n := e.count(pending, e.task, offBranch); n != 0 {
		t.Fatalf("superseded target warning still pending: %d", n)
	}
	if n := e.count(pending, e.task, otherWarning); n != 1 {
		t.Fatalf("other repository warning lost: %d", n)
	}
	e.must(e.task, "decide", `{"action":"next"}`)
	e.until("after review", func() bool { return e.decisionAt(e.task) == delivery.PointReviewed })
	note := e.wokenWith(e.task, "after a review round")
	if strings.Contains(note, offBranch) || strings.Count(note, otherWarning) != 1 {
		t.Fatalf("next real note: %q", note)
	}
}

// A kept checkout with commits of its own still wakes the conductor by
// itself: there is work of its own in the way.
func TestAKeptCheckoutWithItsOwnCommitsStillWakes(t *testing.T) {
	// The scripted conductor answers wakes in prose: its idle-turn note,
	// still held for the chat's sync, would carry the line instead.
	e := newEditing(t, withoutIdleTurnWake)
	e.wokenWith(e.task, "after implement")
	e.current()
	e.git("switch", "-q", "-c", "mine")
	e.commit(map[string]string{"NOTE.md": "mine\n"})
	if status, out := e.chat(e.task, "how is it going?"); status >= 300 {
		t.Fatalf("chat: %d %v", status, out)
	}
	note := e.wokenWith(e.task, "1 commits of its own")
	if strings.Contains(note, "after") {
		t.Errorf("the line rode on a decision's note rather than waking alone: %q", note)
	}
}

// A checkout line added to a wake note is one of the note's reasons: the
// note failing unread (its conductor ended before reading it) tells the
// line again, to the conductor after.
func TestACheckoutLineOnAFailedNoteIsToldAgain(t *testing.T) {
	e := newEditing(t)
	e.wokenWith(e.task, "after implement")
	e.current()
	e.commit(map[string]string{"NOTE.md": "mine\n"})
	if err := os.WriteFile(filepath.Join(e.work(), "WIP.md"), []byte("wip\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	e.git("add", "WIP.md")
	old := e.luxRunOf(e.cond)
	// Nothing reaches the old conductor's agent from here on.
	e.lux.BeforeInput = func(runID, _ string) bool { return runID != old }
	e.must(e.task, "decide", `{"action":"next"}`)
	e.until("the line on the note", func() bool {
		return e.count(`SELECT count(*) FROM directives WHERE run_id = $1 AND sent_at IS NULL
			AND strpos(text, 'has local changes') > 0`, e.cond) == 1
	})
	mustExec(t, e.owner, `UPDATE runs SET lux_state = 'terminated' WHERE id = $1`, e.cond)
	if status, out := e.chat(e.task, "are you there?"); status != 201 {
		t.Fatalf("chat: %d %v", status, out)
	}
	next, _, _ := e.conductor(e.task)
	e.until("the next conductor told the line", func() bool {
		return e.count(`SELECT count(*) FROM events WHERE run_id = $1 AND event_type = 'conductor.woken'
			AND strpos(payload->>'text', 'has local changes') > 0`, next) == 1
	})
}

// A conductor started in a new attempt, before anything of that attempt
// is on its task branch, is checked out on the default branch — not on the
// attempt's branch, which does not exist yet, though the last attempt
// published.
func TestAConductorInANewAttemptStartsFromTheDefaultBranch(t *testing.T) {
	e := newEditing(t)
	e.wokenWith(e.task, "after implement")
	// Attempt 2's implementer never finishes: its branch stays unmade.
	e.lux.Decide = func(spec map[string]any) fakelux.Behaviour {
		labels, _ := spec["labels"].(map[string]any)
		if labels["dude.phase"] == "implement" {
			return fakelux.Behaviour{Hang: true}
		}
		return fakelux.Behaviour{Reply: "ok"}
	}
	mustExec(t, e.owner, `UPDATE tasks SET status = 'aborted' WHERE id = $1`, e.task)
	// Deliver decides attempt 2, so its implementer runs while a conductor talks.
	if status, body := e.call("/internal/tasks/"+e.task+"/recover", map[string]any{"action": "restart", "decider": "policy"}); status != 200 {
		t.Fatalf("restart: %d %v", status, body)
	}
	e.until("attempt 2's implementer", func() bool {
		return e.count(`SELECT count(*) FROM runs WHERE task_id = $1 AND attempt = 2 AND phase = 'implement'`, e.task) == 1
	})
	mustExec(t, e.owner, `UPDATE runs SET lux_state = 'terminated' WHERE id = $1`, e.cond)
	if status, out := e.chat(e.task, "where are we?"); status != 201 {
		t.Fatalf("chat: %d %v", status, out)
	}
	next, _, _ := e.conductor(e.task)
	var spec lux.Spec
	_ = json.Unmarshal([]byte(e.conductorSpecOf(e.task)), &spec)
	if spec.Git == nil || spec.Git.Repositories[0].Ref != "main" {
		t.Fatalf("the new conductor's checkout: %+v, want main", spec.Git)
	}
	e.until("the new conductor answered", func() bool { return len(e.said(next)) >= 1 })
	if n := e.count(`SELECT count(*) FROM runs WHERE id = $1 AND status = 'failed'`, next); n != 0 {
		t.Error("the new conductor failed")
	}
}

// A checkout with commits on top of the task branch is ahead, and told so.
func TestAnAheadCheckoutIsToldInTheWakeNote(t *testing.T) {
	e := newEditing(t)
	e.wokenWith(e.task, "after implement")
	e.current()
	e.commit(map[string]string{"NOTE.md": "mine\n"})
	e.must(e.task, "decide", `{"action":"next"}`)
	e.until("after the review round", func() bool { return e.decisionAt(e.task) == delivery.PointReviewed })
	note := e.heard("after a review round")
	if !strings.Contains(note, "target: your checkout is 1 ahead of the task branch") {
		t.Errorf("the note %q", note)
	}
}

// A resume of a parked conductor syncs too, in the resume itself.
func TestAResumeBringsTheConductorsCheckoutCurrent(t *testing.T) {
	e := newEditing(t)
	e.wokenWith(e.task, "after implement")
	e.syncer.ConductorWarm = 1
	e.until("the conductor parked", func() bool { _, status, _ := e.conductor(e.task); return status == "paused" })
	e.syncer.ConductorWarm = 1 << 40
	if status, _ := e.chat(e.task, "are you there?"); status != 200 {
		t.Fatalf("chat %d", status)
	}
	lr := e.luxRunOf(e.cond)
	e.until("resumed", func() bool {
		for _, r := range e.lux.Runs() {
			if r.ID == lr && len(r.ResumeSyncs) > 0 {
				return true
			}
		}
		return false
	})
	for _, r := range e.lux.Runs() {
		if r.ID == lr {
			got := r.ResumeSyncs[len(r.ResumeSyncs)-1]
			if len(got) != 1 || got[0] != (lux.SyncRef{Repo: "target", Ref: e.branch, Mode: lux.SyncFastForward}) {
				t.Errorf("the resume's sync %v", got)
			}
		}
	}
}

// A lux without sync modes: the conductor is read-only for the rest of
// its life, Chat says so, and publish is refused.
func TestALuxWithoutSyncModesLeavesTheConductorReadOnly(t *testing.T) {
	w := conducting(t)
	w.lux.NoSyncModes = true
	e := &editing{world: w, task: w.task()}
	e.cond = w.talk(e.task)
	w.implemented(e.task)
	w.wokenWith(e.task, "after implement")
	w.until("read-only", func() bool {
		return w.count(`SELECT count(*) FROM runs WHERE id = $1 AND checkout_read_only IS NOT NULL`, e.cond) == 1
	})
	if n := w.count(`SELECT count(*) FROM events WHERE task_id = $1 AND event_type = 'chat.notice'
		AND payload->>'about' = 'checkout_read_only'`, e.task); n != 1 {
		t.Errorf("%d notices in Chat", n)
	}
	w.until("told", func() bool {
		for _, n := range w.woken(e.task) {
			if strings.Contains(n, "cannot be kept current") {
				return true
			}
		}
		return w.count(`SELECT count(*) FROM directives WHERE run_id = $1 AND strpos(text, 'cannot be kept current') > 0`, e.cond) > 0
	})
	w.refused(e.task, "publish", `{}`, "read-only")
	for _, r := range w.lux.Runs() {
		for _, s := range r.Syncs {
			for _, ref := range s {
				if ref.Mode == "" || ref.Mode == lux.SyncMove {
					t.Errorf("fell back to move: %v", s)
				}
			}
		}
	}
}

// A lux that never reports a sync holds a conductor's input at most the
// sync's bound, counted from the oldest input waiting: later messages do
// not push the first back. (The bound is 3 s here, 30 s in production;
// the messages come at 0, 1 and 4 s, as at 0, 10 and 40.)
func TestASyncLuxNeverReportsHoldsTheFirstMessageOnlyItsBound(t *testing.T) {
	e := newEditing(t)
	e.wokenWith(e.task, "after implement")
	const wait = 3 * time.Second
	e.syncer.CheckoutSyncWait = wait
	e.lux.HoldSyncs = true
	lr := e.luxRunOf(e.cond)
	heard := func(want string) bool {
		for _, r := range e.lux.Runs() {
			if r.ID == lr && slices.ContainsFunc(r.Inputs, func(in string) bool { return strings.Contains(in, want) }) {
				return true
			}
		}
		return false
	}
	start := time.Now()
	sent := 0
	at := []time.Duration{0, time.Second, 4 * time.Second}
	var firstHeard time.Duration
	for time.Since(start) < 3*wait && firstHeard == 0 {
		if sent < len(at) && time.Since(start) >= at[sent] {
			if status, _ := e.chat(e.task, fmt.Sprintf("message %d", sent)); status != 200 {
				t.Fatalf("chat %d", status)
			}
			sent++
		}
		e.pump()
		if heard("message 0") {
			firstHeard = time.Since(start)
		}
		time.Sleep(30 * time.Millisecond)
	}
	if firstHeard == 0 || firstHeard > wait+wait/2 {
		t.Fatalf("the first message heard after %v, want within about %v", firstHeard, wait)
	}
}

// While a sync of the conductor's checkout is outstanding, the sweep has
// nothing to do for it: asking for the sync is progress, waiting on it is
// not, so the orchestrator's loop goes back to its interval.
func TestTheSweepDoesNotSpinWhileASyncIsOutstanding(t *testing.T) {
	e := newEditing(t)
	e.wokenWith(e.task, "after implement")
	e.lux.HoldSyncs = true
	if status, _ := e.chat(e.task, "while syncing"); status != 200 {
		t.Fatal(status)
	}
	ctx := context.Background()
	e.until("the sync asked for", func() bool {
		return e.count(`SELECT count(*) FROM runs WHERE id = $1 AND cardinality(checkout_sync_repos) > 0`, e.cond) == 1
	})
	busy := 0
	for range 20 {
		n, err := e.syncer.Sweep(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if n > 0 {
			busy++
		}
	}
	if busy > 1 {
		t.Errorf("%d of 20 sweeps said they did something while the sync was outstanding", busy)
	}
}

// A conductor parked on a lux with sync modes, resumed on one without: the
// resume's refusal leaves it read-only, Chat says so once, publish is
// refused, and the resume carries no move and no sync without a mode.
func TestAResumeOnALuxWithoutSyncModesLeavesTheConductorReadOnly(t *testing.T) {
	e := newEditing(t)
	e.wokenWith(e.task, "after implement")
	e.syncer.ConductorWarm = 1
	e.until("the conductor parked", func() bool { _, status, _ := e.conductor(e.task); return status == "paused" })
	e.syncer.ConductorWarm = 1 << 40
	e.lux.NoSyncModes = true
	if status, _ := e.chat(e.task, "resume without modes"); status != 200 {
		t.Fatalf("chat %d", status)
	}
	e.heard("resume without modes")
	e.refused(e.task, "publish", `{}`, "read-only")
	for _, r := range e.lux.Runs() {
		if r.ID != e.luxRunOf(e.cond) {
			continue
		}
		for _, refs := range r.ResumeSyncs {
			for _, ref := range refs {
				if ref.Mode == "" || ref.Mode == lux.SyncMove {
					t.Errorf("the resume fell back to %q: %v", ref.Mode, refs)
				}
			}
		}
	}
	if n := e.count(`SELECT count(*) FROM events WHERE task_id = $1 AND event_type = 'chat.notice'
		AND payload->>'about' = 'checkout_read_only'`, e.task); n != 1 {
		t.Errorf("%d read-only notices", n)
	}
}

// Publish: the conductor's commit goes to the task branch, by
// fast-forward; git.commit_created is the conductor's; the delivery's
// heads move; it is woken saying so. A merged pull request on the task
// branch does not refuse it.
func TestThePublishedCommitMovesTheTaskBranch(t *testing.T) {
	e := newEditing(t)
	e.wokenWith(e.task, "after implement")
	before := e.pullRequestRow("merged")
	e.current()
	sha := e.commit(map[string]string{"README.md": "# target\n\nfixed\n"})
	id := e.publish()
	if status, why := e.published(id); status != delivery.PublishPublished {
		t.Fatalf("publish %s: %s", status, why)
	}
	if got := e.gh.SHA(e.branch); got != sha {
		t.Fatalf("task branch at %s, want %s", got, sha)
	}
	var actor, by string
	var payload map[string]any
	if err := e.owner.QueryRow(context.Background(), `SELECT actor_id, payload->>'by', payload FROM events
		WHERE task_id = $1 AND event_type = 'git.commit_created' AND payload->>'headSha' = $2`, e.task, sha).
		Scan(&actor, &by, &payload); err != nil {
		t.Fatal(err)
	}
	if actor != e.cond || by != "conductor" || payload["baseSha"] != before {
		t.Errorf("git.commit_created by %s (%s): %v", actor, by, payload)
	}
	if n := e.count(`SELECT count(*) FROM workflow_runs WHERE task_id = $1 AND state->'heads'->>'target' = $2`, e.task, sha); n != 1 {
		t.Error("the delivery's head did not move")
	}
	e.wokenWith(e.task, "is on the task branch")
}

// pullRequestOpenRefusal is the I-3 refusal (pull-request-push-unreviewed)
// a publish meets while the pull request shows dude's unreviewed push.
const pullRequestOpenRefusal = unreviewedWords

// pullRequestRow records a pull request in state (open, draft, closed
// or merged) on the task branch at its head, as the pull request syncer
// would, and returns that head.
func (e *editing) pullRequestRow(state string) string {
	e.t.Helper()
	head := e.gh.SHA(e.branch)
	mustExec(e.t, e.owner, `INSERT INTO pull_requests (id, organization_id, project_id, task_id, repository_id, number, url,
		head_branch, base_branch, head_sha, title, state, checks) VALUES ('pr_edit', $1, $2, $3, $4, 7, 'https://x/7', $5, 'main', $6, 't',
		$7::pull_request_state, 'passing')`,
		e.org, e.project, e.task, e.repoID, e.branch, head, state)
	return head
}

// While a pull request open (or draft) on the task branch shows dude's
// last push, unreviewed, a conductor's publish is refused (I-3): neither
// the branch nor the pull request's head moves. Asked before the pull request was recorded,
// it is refused once it is, before anything moves.
func TestAPublishIsRefusedWhileAPullRequestIsOpen(t *testing.T) {
	unmoved := func(t *testing.T, e *editing, log int, head string) {
		t.Helper()
		if got := e.gh.BranchLog(e.branch); len(got) != log {
			t.Errorf("the task branch moved: %v", got[log:])
		}
		if got := e.gh.SHA(e.branch); got != head {
			t.Errorf("the task branch is at %s, want %s", got, head)
		}
		if n := e.count(`SELECT count(*) FROM pull_requests WHERE id = 'pr_edit' AND head_sha = $1`, head); n != 1 {
			t.Error("the pull request's head moved")
		}
	}
	for _, state := range []string{"open", "draft"} {
		t.Run("asked with the pull request "+state, func(t *testing.T) {
			e := newEditing(t)
			e.wokenWith(e.task, "after implement")
			head := e.pullRequestRow(state)
			log := len(e.gh.BranchLog(e.branch))
			e.current()
			e.commit(map[string]string{"README.md": "# target\n\nfixed\n"})
			e.refused(e.task, "publish", `{"message":"a small fix"}`, pullRequestOpenRefusal)
			if n := e.count(`SELECT count(*) FROM conductor_publishes WHERE task_id = $1`, e.task); n != 0 {
				t.Errorf("%d publishes recorded", n)
			}
			unmoved(t, e, log, head)
		})
	}
	t.Run("asked before the pull request opened", func(t *testing.T) {
		e, g, id := pausedAtCompare(t)
		head := e.gh.SHA(e.branch)
		log := len(e.gh.BranchLog(e.branch))
		e.pullRequestRow("open")
		g.release()
		e.refusedUnmoved(id, head, pullRequestOpenRefusal)
		unmoved(t, e, log, head)
	})
}

// Each refusal says why, and moves nothing.
func TestAPublishIsRefusedSayingWhy(t *testing.T) {
	t.Run("an implementer at work", func(t *testing.T) {
		e := newEditing(t)
		mustExec(t, e.owner, `INSERT INTO runs (id, organization_id, project_id, task_id, attempt, status, phase, role)
			VALUES ('run_writer', $1, $2, $3, 1, 'running', 'fix', 'implementer')`, e.org, e.project, e.task)
		e.refused(e.task, "publish", `{}`, "an implementer is working on this task; wait for it, or steer it")
		if n := e.count(`SELECT count(*) FROM conductor_publishes WHERE task_id = $1`, e.task); n != 0 {
			t.Errorf("%d publishes recorded", n)
		}
	})
	t.Run("Deliver decides", func(t *testing.T) {
		e := newEditing(t)
		// A delivery Deliver's policy decides (a hand-back keeps its
		// conductor, quiet: the row is written as Deliver's directly).
		mustExec(t, e.owner, `UPDATE workflow_runs SET state = state || '{"decider":"policy"}' WHERE task_id = $1`, e.task)
		e.refused(e.task, "publish", `{}`, "Deliver decides this task: steer its agents, or ask the person to hand it to you.")
	})
	t.Run("superseded", func(t *testing.T) {
		// Replaced after its call was authenticated, before the tool ran.
		e := newEditing(t)
		paused, resume := make(chan struct{}), make(chan struct{})
		var once sync.Once
		tools := httptest.NewServer((&agenttools.Server{DB: e.app, Log: e.log, BeforeCall: func(tool string) {
			if tool == "publish" {
				once.Do(func() { close(paused); <-resume })
			}
		}}).Handler())
		t.Cleanup(tools.Close)
		spec := e.conductorSpecOf(e.task)
		done := make(chan string, 1)
		go func() {
			status, body := e.callTool(tools.URL, spec, "publish", `{}`)
			done <- fmt.Sprint(status, " ", body)
		}()
		<-paused
		mustExec(t, e.owner, `UPDATE runs SET lux_state = 'terminated' WHERE id = $1`, e.cond)
		if status, out := e.chat(e.task, "are you there?"); status != 201 {
			t.Fatalf("chat: %d %v", status, out)
		}
		close(resume)
		if r := <-done; !strings.HasPrefix(r, "422 ") || !strings.Contains(r, "no longer this task's conductor") {
			t.Errorf("the replaced conductor's publish: %s", r)
		}
		if n := e.count(`SELECT count(*) FROM conductor_publishes WHERE task_id = $1`, e.task); n != 0 {
			t.Errorf("%d publishes recorded", n)
		}
	})
	settled := func(t *testing.T, e *editing, want string) {
		t.Helper()
		before := e.gh.SHA(e.branch)
		id := e.publish()
		status, why := e.published(id)
		if status != delivery.PublishRefused || !strings.Contains(why, want) {
			t.Errorf("publish %s: %q, want refused saying %q", status, why, want)
		}
		if got := e.gh.SHA(e.branch); got != before {
			t.Errorf("the task branch moved to %s", got)
		}
		e.wokenWith(e.task, "was refused, nothing moved")
	}
	t.Run("behind", func(t *testing.T) {
		e := newEditing(t)
		e.wokenWith(e.task, "after implement")
		// Its checkout where it started, before the implementer: behind.
		e.git("reset", "-q", "--hard", "HEAD")
		e.git("checkout", "-q", "--detach", e.git("rev-list", "--max-parents=0", "HEAD"))
		e.commit(map[string]string{"X.md": "x\n"})
		settled(t, e, "your checkout is behind the task branch; `git merge lux/"+e.branch+"` first")
	})
	t.Run("over the line limit", func(t *testing.T) {
		e := newEditing(t)
		e.wokenWith(e.task, "after implement")
		e.current()
		e.commit(map[string]string{"BIG.md": strings.Repeat("line\n", 61)})
		settled(t, e, "this is 61 lines in 1 files, past the conductor's limit of 60 lines / 3 files: delegate this (start_phase implement)")
	})
	t.Run("over the file limit", func(t *testing.T) {
		e := newEditing(t)
		e.wokenWith(e.task, "after implement")
		e.current()
		e.commit(map[string]string{"A.md": "a\n", "B.md": "b\n", "C.md": "c\n", "D.md": "d\n"})
		settled(t, e, "this is 4 lines in 4 files, past the conductor's limit of 60 lines / 3 files: delegate this")
	})
	t.Run("the project's own limit", func(t *testing.T) {
		e := newEditing(t)
		mustExec(t, e.owner, `UPDATE projects SET delivery_policy = '{"conductorEditLines": 2}' WHERE id = $1`, e.project)
		e.wokenWith(e.task, "after implement")
		e.current()
		e.commit(map[string]string{"A.md": "a\nb\nc\n"})
		settled(t, e, "past the conductor's limit of 2 lines / 3 files")
	})
	t.Run("nothing to publish", func(t *testing.T) {
		e := newEditing(t)
		e.wokenWith(e.task, "after implement")
		e.current()
		settled(t, e, "nothing to publish")
	})
	// The base is what lux reported fetching (sync_base's git.sync), never
	// a ref the checkout holds: only that is evidence of what came from it.
	syncBase := func(e *editing) {
		t.Helper()
		refs := []lux.SyncRef{{Repo: "target", Ref: "main", Mode: lux.SyncFetch}}
		if err := e.syncer.SyncBase(context.Background(), e.org, e.cond, e.luxRunOf(e.cond), "base-"+e.cond, refs); err != nil {
			t.Fatal(err)
		}
		want := e.gh.SHA("main")
		e.until("lux's fetch of main recorded", func() bool {
			return e.count(`SELECT count(*) FROM runs WHERE id = $1 AND synced_bases->'target'->>'main' = $2`, e.cond, want) == 1
		})
	}
	t.Run("a base ref the checkout forged hides nothing", func(t *testing.T) {
		e := newEditing(t)
		e.wokenWith(e.task, "after implement")
		e.current()
		e.commit(map[string]string{"MINE.md": strings.Repeat("mine\n", 61)})
		e.git("update-ref", "refs/remotes/lux/main", "HEAD")
		settled(t, e, "this is 61 lines in 1 files")
	})
	t.Run("a merge of a forged base commit hides nothing", func(t *testing.T) {
		e := newEditing(t)
		e.wokenWith(e.task, "after implement")
		e.current()
		e.gh.AdvanceBase("main", "Base moved")
		syncBase(e)
		mine := e.commit(map[string]string{"MINE.md": strings.Repeat("mine\n", 61)})
		// A "base" that holds the agent's commit, merged in as if it were main.
		e.git("switch", "-q", "--detach", "lux/main")
		e.git("merge", "-q", "--no-edit", mine)
		e.git("update-ref", "refs/remotes/lux/main", "HEAD")
		e.git("switch", "-q", e.branch)
		e.git("reset", "-q", "--hard", mine+"~1")
		e.git("merge", "-q", "--no-edit", "--no-ff", "lux/main")
		settled(t, e, "past the conductor's limit of 60 lines")
	})
	t.Run("a large clean base import is not the conductor's edit", func(t *testing.T) {
		e := newEditing(t)
		e.wokenWith(e.task, "after implement")
		e.current()
		e.gh.Branch("base-import", "main", "Base import")
		e.git("fetch", "-q", "origin")
		e.git("switch", "-q", "--detach", "origin/base-import")
		e.commit(map[string]string{"BASE.md": strings.Repeat("base\n", 200)})
		e.git("push", "-q", "origin", "HEAD:refs/heads/main", "--force")
		e.git("switch", "-q", e.branch)
		syncBase(e)
		e.git("merge", "-q", "--no-edit", "lux/main")
		if status, why := e.published(e.publish()); status != delivery.PublishPublished {
			t.Fatalf("publish %s: %s", status, why)
		}
	})
	t.Run("a clean base import does not hide a large conductor edit", func(t *testing.T) {
		e := newEditing(t)
		e.wokenWith(e.task, "after implement")
		e.current()
		e.commit(map[string]string{"MINE.md": strings.Repeat("mine\n", 61)})
		e.gh.AdvanceBase("main", "Base moved")
		syncBase(e)
		e.git("merge", "-q", "--no-edit", "lux/main")
		settled(t, e, "this is 61 lines in 1 files")
	})
	t.Run("a base that moved on GitHub, never fetched, does not stop a small edit", func(t *testing.T) {
		e := newEditing(t)
		e.wokenWith(e.task, "after implement")
		e.current()
		e.commit(map[string]string{"MINE.md": "mine\n"})
		e.gh.AdvanceBase("main", "Base moved")
		if status, why := e.published(e.publish()); status != delivery.PublishPublished {
			t.Fatalf("publish %s: %s", status, why)
		}
	})
	t.Run("a binary change is past the line limit", func(t *testing.T) {
		e := newEditing(t)
		e.wokenWith(e.task, "after implement")
		e.current()
		e.commit(map[string]string{"logo.bin": "\x00\x01\x02"})
		settled(t, e, "target has a change GitHub shows no lines for (a binary file,")
	})
}

// What main brought into the conductor's checkout is not the conductor's
// edit, though lux never fetched main for it: here main's 61 lines would put
// the publish past the limit of 60 lines / 3 files.
func TestAConductorsPublishLeavesOutTheMainItMerged(t *testing.T) {
	recorded := func(t *testing.T, e *editing, id string) {
		t.Helper()
		if status, why := e.published(id); status != delivery.PublishPublished {
			t.Fatalf("publish %s: %s", status, why)
		}
		if n := e.count(`SELECT count(*) FROM conductor_publishes WHERE id = $1
			AND heads->'target'->'changedPaths' = '["Y.md", "Z.md"]'::jsonb AND (heads->'target'->>'lines')::int = 5`, id); n != 1 {
			var heads string
			_ = e.owner.QueryRow(context.Background(), `SELECT COALESCE(heads::text, '') FROM conductor_publishes WHERE id = $1`, id).Scan(&heads)
			t.Errorf("the publish recorded %s, want Y.md and Z.md, 5 lines", heads)
		}
	}
	onMain := map[string]string{".github/workflows/backup.yml": strings.Repeat("ci\n", 61)}
	t.Run("merged into the task branch by GitHub's Update branch", func(t *testing.T) {
		e := newEditing(t)
		e.wokenWith(e.task, "after implement")
		start := e.gh.SHA(e.branch)
		e.gh.CommitFiles("main", "Someone else's work", onMain)
		if e.gh.MergeInto(e.branch, "main", nil) == "" {
			t.Fatal("no update-branch merge")
		}
		if n := e.count(`SELECT count(*) FROM workflow_runs WHERE task_id = $1 AND state->'heads'->>'target' = $2`, e.task, start); n != 1 {
			t.Fatal("dude's heads moved with the update-branch merge")
		}
		e.current()
		e.commit(map[string]string{"Y.md": "y\ny\ny\n", "Z.md": "z\nz\n"})
		recorded(t, e, e.publish())
	})
	t.Run("merged by the conductor, with no fetch lux reported", func(t *testing.T) {
		e := newEditing(t)
		e.wokenWith(e.task, "after implement")
		e.current()
		// This case starts without any lux fetch reports, including task-branch syncs.
		mustExec(t, e.owner, `UPDATE runs SET synced_bases = '{}', sync_history = '{}' WHERE id = $1`, e.cond)
		e.gh.CommitFiles("main", "Someone else's work", onMain)
		e.git("fetch", "-q", "origin", "main")
		e.git("merge", "-q", "--no-edit", "FETCH_HEAD")
		if n := e.count(`SELECT count(*) FROM runs WHERE id = $1 AND synced_bases->'target' ? 'main'`, e.cond); n != 0 {
			t.Fatal("lux reported a fetch of main")
		}
		e.commit(map[string]string{"Y.md": "y\ny\ny\n", "Z.md": "z\nz\n"})
		recorded(t, e, e.publish())
	})
}

// The gate refuses a head that is the conductor's commit until a review
// ran on it: the conductor's ask and open, and Deliver's opening after a
// hand-back; then allows.
func TestThePullRequestGateWaitsForAReviewOfTheConductorsCommit(t *testing.T) {
	e := newEditing(t)
	e.wokenWith(e.task, "after implement")
	e.must(e.task, "start_phase", `{"phase":"simplify"}`)
	e.finishSimplifierReview(e.task)
	e.until("before the pull request", func() bool { return e.decisionAt(e.task) == delivery.PointBeforePR })
	e.wokenWith(e.task, "before the pull request")
	e.current()
	e.commit(map[string]string{"README.md": "# target\n\nnit\n"})
	if status, why := e.published(e.publish()); status != delivery.PublishPublished {
		t.Fatalf("publish %s: %s", status, why)
	}
	e.refused(e.task, "decide", `{"action":"ask_person"}`, "the last commit is the conductor's; run a review first")
	e.refused(e.task, "decide", `{"action":"open_pull_request"}`, "the last commit is the conductor's; run a review first")
	if n := e.count(`SELECT count(*) FROM questions WHERE task_id = $1 AND pr_gate_heads IS NOT NULL`, e.task); n != 0 {
		t.Errorf("%d gate questions asked", n)
	}
	e.must(e.task, "start_phase", `{"phase":"review","categories":["correctness"]}`)
	e.until("after the review", func() bool { return e.decisionAt(e.task) == delivery.PointReviewed })
	// The scripted reviewer raises its finding: dismissed, then on.
	e.dismissOpenFinding()
	e.must(e.task, "decide", `{"action":"next"}`)
	e.finishSimplifierReview(e.task)
	e.until("before the pull request again", func() bool { return e.decisionAt(e.task) == delivery.PointBeforePR })
	e.must(e.task, "decide", `{"action":"ask_person"}`)
	if status, out := e.chat(e.task, "Open"); status != 200 || out["questionId"] == nil {
		t.Fatalf("answer: %d %v", status, out)
	}
	e.must(e.task, "decide", `{"action":"open_pull_request"}`)
	e.until("the pull request", func() bool { return len(e.gh.Pulls()) == 1 })
}

// A review completed before the conductor's commit does not clear it: the
// gate refuses until a review ran on the commit itself.
func TestAnEarlierReviewDoesNotClearALaterConductorCommit(t *testing.T) {
	e := newEditing(t)
	e.wokenWith(e.task, "after implement")
	e.must(e.task, "start_phase", `{"phase":"review","categories":["correctness"]}`)
	e.until("the old head's review", func() bool { return e.decisionAt(e.task) == delivery.PointReviewed })
	if n := e.count(`SELECT count(*) FROM runs WHERE task_id = $1 AND phase = 'review' AND status = 'completed'`, e.task); n == 0 {
		t.Fatal("no completed review of the old head")
	}
	e.dismissOpenFinding()
	e.must(e.task, "start_phase", `{"phase":"simplify"}`)
	e.finishSimplifierReview(e.task)
	e.until("before the pull request", func() bool { return e.decisionAt(e.task) == delivery.PointBeforePR })
	e.wokenWith(e.task, "before the pull request")
	e.current()
	e.commit(map[string]string{"README.md": "# target\n\nnit\n"})
	if status, why := e.published(e.publish()); status != delivery.PublishPublished {
		t.Fatalf("publish %s: %s", status, why)
	}
	e.refused(e.task, "decide", `{"action":"ask_person"}`, "the last commit is the conductor's; run a review first")
	e.must(e.task, "start_phase", `{"phase":"review","categories":["correctness"]}`)
	e.until("the new head's review", func() bool { return e.decisionAt(e.task) == delivery.PointReviewed })
	e.dismissOpenFinding()
	e.must(e.task, "decide", `{"action":"next"}`)
	e.finishSimplifierReview(e.task)
	e.until("before the pull request again", func() bool { return e.decisionAt(e.task) == delivery.PointBeforePR })
	e.must(e.task, "decide", `{"action":"ask_person"}`)
}

// dismissOpenFinding dismisses the scripted reviewer's open finding, if it
// raised one, so the delivery can go on to the pull request.
func (e *editing) dismissOpenFinding() {
	e.t.Helper()
	var finding string
	_ = e.owner.QueryRow(context.Background(), `SELECT id FROM review_findings WHERE task_id = $1 AND status = 'open' LIMIT 1`, e.task).Scan(&finding)
	if finding != "" {
		e.must(e.task, "dismiss_finding", fmt.Sprintf(`{"id":%q,"reason":"fine as it is"}`, finding))
	}
}

// Under Deliver, a head that is the conductor's untested commit goes to a
// review instead of the pull request, and Chat says so.
func TestDeliverReviewsTheConductorsCommitBeforeThePullRequest(t *testing.T) {
	e := newEditing(t)
	e.wokenWith(e.task, "after implement")
	e.must(e.task, "start_phase", `{"phase":"simplify"}`)
	e.finishSimplifierReview(e.task)
	e.until("before the pull request", func() bool { return e.decisionAt(e.task) == delivery.PointBeforePR })
	e.current()
	e.commit(map[string]string{"README.md": "# target\n\nnit\n"})
	if status, why := e.published(e.publish()); status != delivery.PublishPublished {
		t.Fatalf("publish %s: %s", status, why)
	}
	head := e.gh.SHA(e.branch)
	if status, out := e.call("/internal/tasks/"+e.task+"/decider", map[string]any{"decider": "policy", "openPullRequest": true}); status != 200 {
		t.Fatalf("hand back: %d %v", status, out)
	}
	e.until("a review of the conductor's commit", func() bool {
		return e.count(`SELECT count(*) FROM runs WHERE task_id = $1 AND phase = 'review' AND base_refs->>'target' = $2`, e.task, head) > 0
	})
	if len(e.gh.Pulls()) != 0 {
		t.Fatal("a pull request opened at the unreviewed head")
	}
	if n := e.count(`SELECT count(*) FROM events WHERE task_id = $1 AND event_type = 'chat.notice' AND payload->>'about' = 'untested_head'`, e.task); n != 1 {
		t.Errorf("%d notices", n)
	}
}
