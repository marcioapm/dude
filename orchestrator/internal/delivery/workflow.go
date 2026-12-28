package delivery

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/marciomartins/dude/orchestrator/internal/db"
	"github.com/marciomartins/dude/orchestrator/internal/forge"
	"github.com/marciomartins/dude/orchestrator/internal/ledger"
	"github.com/marciomartins/dude/orchestrator/internal/workflow"
)

// WorkflowType is the delivery workflow's type name, shared with the rows it
// has already written.
const WorkflowType = "task.delivery"

// Signals the workflow parks on.
const (
	// A phase Run reached a terminal state. Payload: {runId, status}.
	SignalPhaseFinished = "phase.finished"
	// A pull request change the classifier judged worth acting on.
	SignalPRFeedback = "pr.feedback"
	// A person answered an escalation.
	SignalHumanDecision = "human.decision"
	// The frozen pull request owner connected GitHub again.
	SignalGitHubAuthorized = "github.authorized"
)

// State is everything the workflow remembers between steps.
type State struct {
	TaskID           string            `json:"taskId"`
	ProjectID        string            `json:"projectId"`
	Policy           Policy            `json:"policy"`
	Integration      *Integration      `json:"integration,omitempty"`
	IntegrationPairs map[string]string `json:"integrationPairs,omitempty"`
	PendingConflicts []forge.Signal    `json:"pendingConflicts,omitempty"`

	// The Run whose output the next phase builds on.
	HeadRunID string `json:"headRunId,omitempty"`
	// The task's branch, the same name in every repository it changes.
	Branch string `json:"branch,omitempty"`
	// What the task branch merges into, by repository name, where that is
	// not the repository's default branch: an adopted source's base. Every
	// diff, review and pull request of that repository measures against it.
	Bases map[string]string `json:"bases,omitempty"`
	// The existing pull request or branch the task took over; nil for new
	// work. Its head branch is Branch.
	Source *Source `json:"source,omitempty"`
	// Where the work stands in each repository it changed, by name: what
	// the next phase checks out. A repository not here starts from its
	// default branch.
	Heads map[string]string `json:"heads,omitempty"`
	// What changed, across repositories, as <repo>/<path> — what picks the
	// reviewers.
	ChangedPaths []string `json:"changedPaths,omitempty"`

	// Phase Runs being waited for.
	PendingRunIDs []string `json:"pendingRunIds,omitempty"`
	// The conductor's fix-then-review in flight (start_phase then): the
	// review queued behind the fix (or simplifier) it started, which the
	// fix's await step starts without a decision, or offers at one. Nil
	// outside one.
	Pipeline *Pipeline `json:"pipeline,omitempty"`
	// A person's note on the decision the delivery goes on from (an
	// escalation's, a pick-up's), marked as their words (PersonSaidTx):
	// the next phase Runs started carry it (runs.person_note), then it is
	// spent after the full phase step succeeds.
	PersonSaid string `json:"personSaid,omitempty"`
	// The review round's Runs, every one, while it is waited for: each
	// must have finished for the round to be complete. Empty in a round
	// started before it was kept: ReviewRound finds them.
	ReviewRunIDs []string `json:"reviewRunIds,omitempty"`
	// Lens/head pairs that used their one automatic review-only retry.
	ReviewOnlyRetried map[string]bool `json:"reviewOnlyRetried,omitempty"`
	// The categories the next review round is limited to: a retry of a
	// round whose reviewers in them failed.
	RetryCategories []string `json:"retryCategories,omitempty"`
	// Review → fix cycles spent.
	Iteration       int       `json:"iteration,omitempty"`
	ConvergenceFrom time.Time `json:"convergenceFrom,omitzero"`
	// The review rounds of the loop completed: 0 before its first. A loop
	// starts anew at an implementation's first review, a simplifier's,
	// and a pull request fix's narrow loop's (or an integration's). What
	// the round's prompts say and narrow by (runs.review_round); never a
	// bound, and never part of a Run's key (Iteration is).
	Round int `json:"round,omitempty"`
	// The heads the loop's last completed review round reviewed, by
	// repository: where the loop's next round starts
	// (RangeFixRound). Nil before the loop's first round.
	RoundHeads map[string]string `json:"roundHeads,omitempty"`
	// A review-only task's verdict, between its runs (review_verdict.go).
	Verdict *VerdictState `json:"verdict,omitempty"`
	// A review-only task's next round (review_rounds.go): when it starts,
	// the debounce's end, and the head the author pushed that it is for.
	RoundDueAt   *time.Time `json:"roundDueAt,omitempty"`
	RoundDueHead string     `json:"roundDueHead,omitempty"`
	// The bound that stopped its re-review rounds ("rounds", "cost").
	RoundsStopped string `json:"roundsStopped,omitempty"`
	// The heads the review round in flight checks out, set as its Runs
	// are created: RoundHeads once it completes. Heads may move under it (a
	// publish while the reviewers work), and what they did not see must
	// fall in the next round's range.
	ReviewingHeads map[string]string `json:"reviewingHeads,omitempty"`
	// PR feedback → fix cycles spent in this review round: a person's new
	// review (not a comment, not CI failing again) starts another.
	PRIteration int `json:"prIteration,omitempty"`
	// Fixes each pull request has had, by repository (a task has one pull
	// request per repository): bounded by the organization's fix rounds per
	// pull request. A round counts once its fix lands with commits, against
	// every open pull request whose repository it changed, and no other.
	PRFixes map[string]int `json:"prFixesByRepo,omitempty"`
	// The last round charged to PRFixes, and the repositories charged.
	PRFixCharged *PRFixCharge `json:"prFixCharged,omitempty"`
	// Names each PR fix's Run. Only grows, so a round starting over never
	// finds an earlier fix.
	PRFixKey int `json:"prFixKey,omitempty"`
	// The pull request feedback being fixed.
	PRFeedback []forge.ActionableFeedback `json:"prFeedback,omitempty"`
	// The pull requests opened, one per repository changed.
	PullRequestIDs []string `json:"pullRequestIds,omitempty"`
	// The conductor started a phase while the delivery waited on its pull
	// requests: once that work is done (a review loop clear, a fix, a
	// test), the delivery waits on them again, with no simplify and no
	// pull request decision in between. A failed test's fix is tested
	// again first (RetestDue).
	ActingOnPR bool `json:"actingOnPr,omitempty"`
	// Why the workflow stopped for a person, while it waits on one.
	Escalation *Escalation `json:"escalation,omitempty"`
	// How often a person sent it back to try again: each retry's Runs are
	// new ones, not the ones that stopped.
	Retries int `json:"retries,omitempty"`
	// Fix attempts per finding a person granted beyond the policy's, by
	// sending a stuck review back to try again.
	ExtraFixAttempts int `json:"extraFixAttempts,omitempty"`
	// Limits people raised for this delivery on the conductor's
	// request_limit, and its requests still waiting on an answer. Written
	// only from outside the steps (Owned).
	LimitGrants   []LimitGrant   `json:"limitGrants,omitempty"`
	LimitRequests []LimitRequest `json:"limitRequests,omitempty"`
	// The test Run whose verdict the gate weighs (testVerdict).
	TestRunID string `json:"testRunId,omitempty"`
	// The attempt's previous test round when this round's heads descend
	// from its checkouts: what a resumed tester may carry criteria from
	// (carryForward). Set at each test step.
	CarryFrom string `json:"carryFrom,omitempty"`
	// Fixes a failed test sent this attempt back for: bounded by
	// MaxTestFixRounds.
	TestFixRounds int `json:"testFixRounds,omitempty"`
	// The tester's findings the next fix is sent, besides the reviewers'
	// open ones: set by a failed test, cleared once the fix is in.
	TestFindingIDs []string `json:"testFindingIds,omitempty"`
	// Where each repository the simplifier changed stood before it: the
	// review loop after it covers only from there (RangeSimplify). Set by
	// awaitSimplify when it published, cleared at the test.
	SimplifyBase map[string]string `json:"simplifyBase,omitempty"`
	// The heads the simplifier last left, whether it committed or found
	// nothing to simplify: once the work moves past them (a fix, of a pull
	// request or of the simplifier's own diff) it runs again after the
	// review, as the ready gate asks (afterReview).
	SimplifiedHeads map[string]string `json:"simplifiedHeads,omitempty"`
	// Legacy, read by the conversion alone (convertCandidateTx, legacyTrace):
	// an open pull request's fix being checked on its candidate branch, as
	// a delivery stored before the candidate path was deleted may hold.
	// Nothing sets it.
	Candidate *Candidate `json:"candidate,omitempty"`
	// A pull request's fix pushed to it directly,
	// while the narrow review loop over that push runs: where its range
	// starts per repository the round changed. Nil outside that loop.
	FixRange map[string]string `json:"fixRange,omitempty"`
	// The heads, by repository, at which a person accepted a direct
	// delivery's review round as it stood (a failed reviewer's, or one not
	// converging): an open pull request showing one counts as reviewed
	// (unreviewedPRHeadTx).
	AcceptedHeads map[string]string `json:"acceptedHeads,omitempty"`
	// When the ready gate is read again by itself, for what no sync sees
	// move: the end of a CI grace that alone holds a pull request
	// (weighReadiness), or at once (reweighNow) when the delivery comes
	// back to its pull requests from a decision or a phase that may have
	// settled a gate item. awaitPullRequest's timer (waitForPR) wakes then.
	ReweighAt *time.Time `json:"reweighAt,omitempty"`
	// The simplifier after a pull request fix failed once and runs again
	// (awaitSimplify); failing again escalates.
	SimplifyRetried bool `json:"simplifyRetried,omitempty"`
	// A direct pull request fix (or integration) held while the narrow
	// review of dude's unreviewed push it would start from runs
	// (reviewFirst): once that loop is clear, prFix starts it.
	PRFixAfter *PRFixAfter `json:"prFixAfter,omitempty"`
	// The after-promotion refresh of the task's open pull requests, while
	// it is retried (refreshPromoted).
	PromotedRefresh *PromotedRefresh `json:"promotedRefresh,omitempty"`
	// A failed test sent a fix round: the next clear review goes to a
	// test, even at the pull request wait or with the policy's tester off.
	// Cleared once that test's Run is created.
	RetestDue bool `json:"retestDue,omitempty"`
	// The policy's choice for the review round being created, which a
	// replay of the step at the same round and heads reuses.
	ReviewChoice *ReviewChoice `json:"reviewChoice,omitempty"`

	// A person started it past its open blockers (Start anyway): the
	// implement step's and the conductor's start guards let it through.
	Overridden bool `json:"overridden,omitempty"`

	// Which attempt at the task this delivery is: each start over is a new
	// one, on a branch of its own. Zero from before attempts were kept here
	// (the attempt is then the task's highest).
	Attempt int `json:"attempt,omitempty"`
	// A step is held by open reviewer questions (holdForQuestions): the
	// task waits on a person until the last is settled.
	QuestionsHeld bool `json:"questionsHeld,omitempty"`
	// The closed pull requests a person chose to wait past (decide, "wait"
	// on pull_request_closed): only a close beyond them is asked about again.
	WaitedPastClosed []string `json:"waitedPastClosed,omitempty"`
	// The escalation a person stopped the delivery at, kept so the task can
	// be picked back up from where it stopped.
	Stopped *Escalation `json:"stopped,omitempty"`
	// A person picking a stopped task back up (Recover), while the workflow
	// carries it out.
	Recover *Recover `json:"recover,omitempty"`
	// A person stopped the whole task (Stop), until it is picked back up.
	Halt *Halt `json:"halt,omitempty"`

	// Who takes the decisions: DeciderPolicy ("" from before the conductor
	// decided anything) or DeciderConductor. Written from outside the steps
	// (Chat, the hand-back), so a step's transition keeps the row's.
	Decider string `json:"decider,omitempty"`
	// Decisions were handed back to the policy on this delivery: a later
	// message in Chat does not take them over again.
	HandedBack bool `json:"handedBack,omitempty"`
	// A conductor has decided this delivery at some point (Talk it
	// through, a takeover in Chat, the decisions given to it, a start over
	// it decides). HandedBack cannot say this: an Open or Draft at
	// Deliver's own Ask me first hold sets it on a delivery no conductor
	// ever had. Set by every writer of DeciderConductor, and by every
	// start; a restart carries it over, and nothing decides on it.
	HadConductor bool `json:"hadConductor,omitempty"`
	// How the conductor speaks, when it decides (VoiceQuiet, VoiceChatty;
	// "" is chatty). Written from outside the steps (the hand-back, a
	// person's message in Chat), so a step's transition keeps the row's.
	Voice string `json:"voice,omitempty"`
	// The decision the workflow is parked on for the conductor.
	Decision *Pending `json:"decision,omitempty"`
	// Decisions taken so far: what makes each one's Runs and wake its own.
	Decisions int `json:"decisions,omitempty"`
	// The conductor's direction for the step it sent the workflow to.
	Directed *Directed `json:"directed,omitempty"`
	// Open the pull requests as drafts: the person answered Draft.
	Draft bool `json:"draft,omitempty"`
	// The person's Open or Draft, taken by the conductor (or confirmed at a
	// hand-back): under the conductor, the pull requests open only with it.
	GateOpened bool `json:"gateOpened,omitempty"`
	// The conductor entered the pull request gate on this delivery: the
	// opening needs an authorization at the current heads (gateHeld), or
	// an Open or Draft at them, whoever decides by then.
	GateRequired bool `json:"gateRequired,omitempty"`
	// The gate is required because the task's choice before its pull
	// request was Ask me first when Deliver reached it (PullRequestChoiceTx):
	// a change of the choice while held releases it (choiceReleased).
	ChoiceGate bool `json:"choiceGate,omitempty"`
	// Where Deliver last held the delivery before its pull request, for the
	// person reading it: the round and the heads it was shown at.
	Hold *Hold `json:"hold,omitempty"`
	// Authorization heads and draft mode, owned by the row. GateOpened and
	// Draft are latched and outlive a head change; gateHeld checks these heads.
	GateAt *GateAt `json:"gateAt,omitempty"`
	// A person's answer to the conductor that opens the pull request,
	// carried to the decision before it (OpenAuthorityValid). Owned by the
	// row: the answer writes it, the simplifier's commits extend it.
	OpenAuthority *OpenAuthority `json:"openAuthority,omitempty"`
	// The step read an answer authorizing the gate: its transition records
	// it (recheck). Never persisted.
	authorizeGate bool
	// A measured disjoint merge, proposed for the transition to recheck.
	carryGate bool
	// The step carried out accept on conductor_unavailable: its transition
	// takes the decision by Deliver's defaults, said as accepted, unless
	// the row says the conductor decides by then (acceptAtCommitTx). Never
	// persisted.
	acceptDefaults bool
	// The task's Open as draft, read by this run of the opening step for
	// its first pull request alone. Never persisted.
	draftChoice bool
	// Escalations told to the conductor: each one's wake its own.
	Escalations int `json:"escalations,omitempty"`
	// A decision point the policy took in the step committing (next): set
	// only between the step and its transition, which re-checks it.
	Routed *Routed `json:"routed,omitempty"`
}

// Recover is a person picking a stopped task back up: resume the Runs that
// stopped, at the step that waited on them, or try that step again.
type Recover struct {
	// "resume" or "retry". (Starting over is a new delivery, not this one.)
	Action string `json:"action"`
	// Resume: the step that waits on the Runs taken back up.
	At string `json:"at,omitempty"`
	// Retry: the step to run again. Why it stopped (State.Stopped, nil for
	// an abort) says what budget it gets back.
	Step string `json:"step,omitempty"`
}

// Halt is a person's Stop of the task: the conductor it stopped, if one was
// live, kept so a resume goes on with it; and the step the delivery waited
// at with no phase Run at work (a decision, the pull requests), which a
// pick-up waits at again.
type Halt struct {
	Conductor string `json:"conductor,omitempty"`
	At        string `json:"at,omitempty"`
}

const ReasonNotConverging = "not_converging"

type Escalation struct {
	Reason string `json:"reason"`
	Detail any    `json:"detail,omitempty"`
	// The step to go back to on "retry": the one that stopped.
	Step string `json:"step,omitempty"`
	// The step that was waiting on the Run that failed, for "resume": it
	// waits on it again once it is taken back up. "" when no Run failed.
	At string `json:"at,omitempty"`
	// Signals awaited by the interrupted step, before the escalation.
	AtSignals []string `json:"atSignals,omitempty"`
	// A person's decision, once made: set as it is taken, so a second is
	// refused before the workflow has acted on the first.
	Decided *HumanDecision `json:"decided,omitempty"`
	// Its number among the escalations told to the conductor
	// (State.Escalations, its wake's key), once told: 0 while no conductor
	// was. A delivery handed to the conductor again is not told twice.
	Told int `json:"told,omitempty"`
	// Set by ConvertCandidateTx, with At, on an escalation parked with a
	// candidate open: what it asked about was the candidate's, dropped, so
	// any resuming answer (retry, accept, amend, waive) redoes the fix
	// directly at At, in the fresh key namespace the sweep gave the
	// delivery (Retries).
	Redo bool `json:"redo,omitempty"`
	// Who decides it first: HolderPerson, or HolderConductor
	// (conductor-first). "" reads as HolderPerson (HeldBy).
	Holder string `json:"holder,omitempty"`
	// Offered actions for the existing owner override response, from Actions.
	Offered []string `json:"actions,omitempty"`
	// When it was raised: a conductor's deadline counts from it. nil when
	// not recorded.
	RaisedAt *time.Time `json:"raisedAt,omitempty"`
}

// Actions says what a person may do about it: go back and try again,
// where there is a step to go back to and trying again can help; go on
// past findings a review got stuck on; take what was merged as the task;
// wait on pull requests still open; or stop.
func (e *Escalation) Actions() []string {
	var out []string
	switch e.Reason {
	case "pull_request_closed":
		out = append(out, "done")
		if open, _ := e.detail("open"); open > 0 {
			out = append(out, "wait")
		}
	case ReasonNotConverging:
		out = append(out, "retry", "accept", "amend")
	case "stuck", "exhausted":
		out = append(out, "retry", "accept")
	case ReasonTestFailedCriteria:
		// Another fix round, or ship with the failure: a person's call,
		// with their reason.
		out = append(out, "retry", "accept")
	case ReasonChecksUnverified:
		if !e.discharge() {
			out = append(out, "retry")
		}
		out = append(out, ActionWaive)
	case ReasonTestBlocked:
		// Test again (after someone told dude how to run it), or ship what
		// could not be checked, with a reason.
		out = append(out, "retry", ActionWaive)
	case "pull_request_conflict":
		var d struct {
			Integration bool `json:"integration"`
		}
		e.decode(&d)
		if d.Integration {
			out = append(out, "retry")
		}
		out = append(out, "wait")
	case ReasonIntegrationFailed:
		// The integration Run again, or back to waiting on the pull
		// request (or opening it) as a conflict would.
		out = append(out, "retry", "wait")
	case "ci_stuck":
		// A person resolves the conflict, or sees to CI, on GitHub; dude
		// waits on the pull request again.
		out = append(out, "wait")
	case ReasonPullRequestMoved, ReasonStoppedMidPromotion:
		// The same feedback fixed again from what the branch holds now, or
		// back to waiting on the pull request without the fix.
		out = append(out, "retry", "wait")
	case ReasonConductorUnavailable:
		// Wait for the conductor again, or let Deliver's defaults finish
		// this delivery, by Deliver's bounds.
		out = append(out, "retry", "accept")
	default:
		// A Run that failed is kept a while (phases.keep): the same agent
		// can carry on where it stopped. Whether it still is, the API checks.
		if e.At != "" && e.RunID() != "" {
			out = append(out, "resume")
		}
		if e.Step != "" {
			out = append(out, "retry")
		}
		// A review round short of a reviewer may go on without it, as a
		// person's choice.
		if e.Reason == "review_failed" {
			out = append(out, "accept")
		}
	}
	return append(out, "stop")
}

// RunID is the Run the escalation is about, "" when it names none.
func (e *Escalation) RunID() string {
	var d struct {
		RunID string `json:"runId"`
	}
	e.decode(&d)
	return d.RunID
}

// RunIDs are the Runs a resume takes back up: every reviewer of a round
// that failed, or the one Run the escalation is about.
func (e *Escalation) RunIDs() []string {
	var d struct {
		RunIDs []string `json:"runIds"`
	}
	if e.decode(&d); len(d.RunIDs) > 0 {
		return d.RunIDs
	}
	if id := e.RunID(); id != "" {
		return []string{id}
	}
	return nil
}

// categories are the review categories whose reviewers failed, for a
// review_failed escalation.
func (e *Escalation) categories() []string {
	var d struct {
		Categories []string `json:"categories"`
	}
	e.decode(&d)
	return d.Categories
}

// findingIDs are the findings a gate escalation is about.
func (e *Escalation) findingIDs() []string {
	var d struct {
		FindingIDs []string `json:"findingIds"`
	}
	e.decode(&d)
	return d.FindingIDs
}

// feedbackIDs are the people's feedback items a stuck or exhausted review
// loop is held by.
func (e *Escalation) feedbackIDs() []string {
	var d struct {
		FeedbackIDs []string `json:"feedbackIds"`
	}
	e.decode(&d)
	return d.FeedbackIDs
}

// detail reads a number the escalation's detail carries, as JSON left it.
func (e *Escalation) detail(key string) (float64, bool) {
	var m map[string]any
	if !e.decode(&m) {
		return 0, false
	}
	n, ok := m[key].(float64)
	return n, ok
}

// decode reads the detail into out, as it reads once stored.
func (e *Escalation) decode(out any) bool {
	b, _ := json.Marshal(e.Detail)
	return json.Unmarshal(b, out) == nil
}

// spent: the pull requests (by repository) a pr_loop_exhausted escalation
// found past their budget.
func (e *Escalation) spent() []string {
	var d struct {
		Spent []string `json:"spent"`
	}
	e.decode(&d)
	return d.Spent
}

// HumanDecision is a person's answer to an escalation (SignalHumanDecision),
// kept on it once taken (Escalation.Decided).
type HumanDecision struct {
	At time.Time `json:"at,omitzero"`
	// "resume" the Run that failed; "retry" the step that stopped; "accept"
	// the findings a review got stuck on, or a test's failed criteria, and
	// go on; "waive" the criteria a test could not check; "done" — what is
	// merged is the task; "wait" on the pull requests still open; "stop".
	Action string `json:"action"`
	// What they said, for the agents from here on.
	Note string `json:"note,omitempty"`
	// Note as the next agent reads it, marked as the person's words
	// (PersonSaidTx); "" for none, and for dude's own decisions.
	Said string `json:"said,omitempty"`
	// Taken on the owner's answer to the conductor's question about the
	// escalation: the question, and the person who answered.
	QuestionID string `json:"questionId,omitempty"`
	AnsweredBy string `json:"answeredBy,omitempty"`
	// Taken by the conductor (decide_escalation) on that answer: its Run.
	Conductor string `json:"conductor,omitempty"`
	// The person who decided, when one did: an acceptance resolves the
	// feedback items it names as theirs.
	Person string `json:"person,omitempty"`
	// "attempt": a checks waiver later Runs of the attempt may carry; ""
	// is the Run's alone.
	Scope string `json:"scope,omitempty"`
}

// BranchFor is the task's branch — the one its pull requests are opened
// from, the same name in each repository. Phase Runs never push to it directly; each pushes its own branch and
// dude fast-forwards this one.
func BranchFor(taskID string, attempt int) string {
	return fmt.Sprintf("dude/%s/attempt-%d", taskID, attempt)
}

// PRFixCharge is a round (its PRFixKey) charged to the pull requests in
// Repos: once, when its fix landed with commits; a retry of that round
// gives it back.
type PRFixCharge struct {
	Round   int      `json:"round"`
	Repos   []string `json:"repos"`
	Pending bool     `json:"pending,omitempty"`
}

// PRFixAfter is a direct pull request fix held for the review of dude's
// push it would start from (reviewFirst): that push's head (keying the
// review's Runs apart), and what the fix step had been told, given back
// to it once the review loop is done.
type PRFixAfter struct {
	Head string `json:"head"`
	// The conductor's direction for the fix, and the integration it is,
	// kept from the review loop, which would take them as its own.
	Directed    *Directed    `json:"directed,omitempty"`
	Integration *Integration `json:"integration,omitempty"`
	Iteration   int          `json:"iteration,omitempty"`
	// The loop's round, and the heads it last reviewed (State.Round).
	Round      int               `json:"round,omitempty"`
	RoundHeads map[string]string `json:"roundHeads,omitempty"`
}

// PromotedRefresh is the after-promotion refresh still to do: the
// repositories whose pull request (or adopted verdict comment) is not
// refreshed yet, and the attempts made.
type PromotedRefresh struct {
	Tries int      `json:"tries,omitempty"`
	Repos []string `json:"repos"`
	// Legacy, read by ConvertCandidates alone: "beforePR" past a loop
	// candidate's promotion (deleted). Nothing writes it.
	Next string `json:"next,omitempty"`
}

// promotedRefreshRetries bounds the attempts after the first at refreshing
// a promotion's pull requests; past them the failure is recorded and the
// delivery goes on.
const promotedRefreshRetries = 2

// Workflow builds the delivery workflow's definition.
//
//	implement → review ⟲ fix → simplify → [test] → PR → PR feedback ⟲ fix → done
//
// Two properties it exists to guarantee: every loop ends on a bound declared
// in policy or on the conductor's judgement (a conducted review loop has no
// counters), never on a
// fixer or reviewer deciding it is finished; and waking an agent is a
// decision, not a reflex — an approval or a green check wakes nobody.
func Workflow(s *Store, forges Forges) *workflow.Definition {
	w := &steps{s: s, forges: forges}
	def := &workflow.Definition{
		Type:        WorkflowType,
		InitialStep: "implement",
		Owned:       []string{"decider", "handedBack", "hadConductor", "voice", "gateAt", "openAuthority", "limitGrants", "limitRequests", "roundDelta", "reviewChoice"},
		// The gate's authorization: set by the conductor's decision, or by
		// a hand-back while a step runs.
		Latched: []string{"draft", "gateOpened", "overridden"},
		Recheck: w.awaitEnded,
		Steps: map[string]workflow.Step{
			"implement":         w.implement,
			"adopt":             w.adopt,
			"implementRun":      w.implementRun,
			"reviewExit":        w.reviewExit,
			"conductorDecision": w.conductorDecision,
			"awaitImplement":    w.awaitImplement,
			"review":            w.review,
			"awaitReview":       w.awaitReview,
			"fix":               w.fix,
			"awaitFix":          w.awaitFix,
			"simplify":          w.simplify,
			"awaitSimplify":     w.awaitSimplify,
			"test":              w.test,
			"awaitTest":         w.awaitTest,
			"testVerdict":       w.testVerdict,
			"openPullRequest":   w.openPullRequest,
			"awaitPullRequest":  w.awaitPullRequest,
			"awaitRead":         w.awaitRead,
			"prFix":             w.prFix,
			"awaitPRFix":        w.awaitPRFix,
			"refreshPromoted":   w.refreshPromoted,
			// Legacy: the deleted candidate promotion's step, where a
			// delivery stored before the deletion may still sit. Its entry
			// (legacy) stops it as the boot's sweep does, never moving a
			// branch: its body never runs.
			"promoteCandidate": promoteCandidate,
			"prFixDone":        w.prFixDone,
			"verdict":          w.verdict,
			"decide":           w.decide,
			"recover":          w.recover,
		},
	}
	// A pull request's end reaches every step but the pull request wait,
	// which reads it itself. It is honoured before a legacy
	// row's conversion (endable outside legacy): a conversion that moves
	// the row consumes the signals that woke it, pr.ended among them.
	for name, step := range def.Steps {
		step = w.legacy(step)
		if name != "awaitPullRequest" {
			step = w.endable(step)
		}
		def.Steps[name] = step
	}
	return def
}

type steps struct {
	s      *Store
	forges Forges
}

// legacy wraps every delivery step: the one entry where a row the workflow
// claimed is about to run a step. A row still holding a trace of the
// deleted candidate path (legacyTrace: one the boot's sweep left to the
// pod that leased it, or never reached) is first converted by the sweep's
// own conversion (convertLegacyTx), so no step ever runs a candidate.
// Converted where it stood, the step runs on the converted state with the
// signals that woke it; moved elsewhere, the row goes on from there.
func (w *steps) legacy(step workflow.Step) workflow.Step {
	return func(ctx context.Context, sc workflow.StepContext) (workflow.Result, error) {
		st, err := load(sc)
		if err != nil {
			return workflow.Result{}, err
		}
		if !legacyTrace(sc.Step, st) {
			return step(ctx, sc)
		}
		var at string
		var awaiting []string
		var wake *time.Time
		if err := w.s.DB.InOrg(ctx, sc.OrganizationID, func(tx pgx.Tx) (err error) {
			at, st, awaiting, wake, err = convertLegacyTx(ctx, tx, sc.OrganizationID, st.TaskID, sc.WorkflowRunID)
			return err
		}); err != nil {
			return workflow.Result{}, err
		}
		if at == sc.Step && !legacyTrace(at, st) {
			if sc.State, err = json.Marshal(st); err != nil {
				return workflow.Result{}, err
			}
			return step(ctx, sc)
		}
		res := workflow.Result{Next: at, State: st, AwaitSignals: awaiting}
		if wake != nil {
			res.SleepUntil = *wake
		}
		return res, nil
	}
}

func load(sc workflow.StepContext) (*State, error) {
	var st State
	if err := json.Unmarshal(sc.State, &st); err != nil {
		return nil, fmt.Errorf("decode delivery state: %w", err)
	}
	return &st, nil
}

// settle folds finished-phase signals into the set still being waited for.
// Signals are consumed once, so a step parked on several Runs must record
// each arrival in state rather than read them again later.
func settle(st *State, sc workflow.StepContext) []string {
	finished := map[string]bool{}
	for _, sig := range sc.Signals {
		if sig.Name != SignalPhaseFinished {
			continue
		}
		var p struct {
			RunID string `json:"runId"`
		}
		if json.Unmarshal(sig.Payload, &p) == nil {
			finished[p.RunID] = true
		}
	}
	var pending []string
	for _, id := range st.PendingRunIDs {
		if !finished[id] {
			pending = append(pending, id)
		}
	}
	return pending
}

func park(next string, st *State, pending []string) workflow.Result {
	st.PendingRunIDs = pending
	return workflow.Result{Next: next, State: st, AwaitSignals: []string{SignalPhaseFinished}}
}

// key makes phase-Run creation idempotent per workflow step and iteration —
// and per retry, so a step a person sent back makes new Runs rather than
// finding the ones that stopped, and per pull request fix round, whose
// review loop counts its iterations from zero again.
func key(sc workflow.StepContext, st *State, parts ...any) string {
	if st.FixRange != nil {
		parts = append(parts, ":prfix:", st.PRFixKey)
	}
	if st.PRFixAfter != nil {
		parts = append(parts, ":before:", st.PRFixAfter.Head)
	}
	if st.Retries > 0 {
		parts = append(parts, ":retry:", st.Retries)
	}
	return fmt.Sprint(append([]any{sc.WorkflowRunID}, parts...)...)
}

// phase creates a phase Run starting from where the work stands: each
// repository at its head, or its default branch if nothing changed it yet.
func (w *steps) phase(ctx context.Context, sc workflow.StepContext, st *State, phase, k string, extra func(*PhaseRun)) (string, error) {
	in := PhaseRun{TaskID: st.TaskID, Phase: phase, WorkflowID: sc.WorkflowRunID, BaseRefs: st.Heads, ParentRunID: st.HeadRunID, Key: k, Attempt: st.Attempt,
		PersonNote: st.PersonSaid}
	if extra != nil {
		extra(&in)
	}
	return w.s.CreatePhaseRun(ctx, sc.OrganizationID, in)
}

func (w *steps) implement(ctx context.Context, sc workflow.StepContext) (workflow.Result, error) {
	st, err := load(sc)
	if err != nil {
		return workflow.Result{}, err
	}
	// Existing work has nothing to implement: it is taken over, then reviewed.
	if st.Source != nil && st.Retries == 0 {
		return workflow.Result{Next: "adopt", State: st}, nil
	}
	// The conductor plans with the person before anything is built: the
	// first implementer is its call. A person's "try again" is not.
	if st.conducted() && st.Retries == 0 {
		// A quiet conductor takes no turn here (recheck): no planning.
		if st.chatty() {
			if err := w.s.SetTaskStatus(ctx, sc.OrganizationID, st, "running", "planning with the conductor"); err != nil {
				return workflow.Result{}, err
			}
		}
		return w.next(ctx, sc, st, PointStart, "implementRun", "")
	}
	return w.implementRun(ctx, sc)
}

// implementRun starts the implementer: at once under the policy, at the
// conductor's word under the conductor.
func (w *steps) implementRun(ctx context.Context, sc workflow.StepContext) (workflow.Result, error) {
	st, err := load(sc)
	if err != nil {
		return workflow.Result{}, err
	}
	// The backstop for an edge added between the start and this step: a
	// first implementer never starts on a blocked task, and no implementer
	// on a closed or archived one. Parked, not failed.
	parked, err := w.s.parkIfBlocked(ctx, sc.OrganizationID, st, !st.Overridden && st.Retries == 0)
	if err != nil {
		return workflow.Result{}, err
	}
	if parked {
		return workflow.Result{Next: "implementRun", State: st, AwaitSignals: []string{SignalRelationsUnblock},
			SleepUntil: time.Now().Add(blockedRecheck)}, nil
	}
	if err := w.s.SetTaskStatus(ctx, sc.OrganizationID, st, "running", "implementing"); err != nil {
		return workflow.Result{}, err
	}
	if err := w.writerHeads(ctx, sc, st, PhaseImplement); err != nil {
		return workflow.Result{}, err
	}
	k := writerKey(sc, st, PhaseImplement)
	d := directed(st, PhaseImplement)
	// Feedback submitted before any work: the implementer is given it.
	feedback, err := w.s.OpenFeedbackIDs(ctx, sc.OrganizationID, st)
	if err != nil {
		return workflow.Result{}, err
	}
	runID, err := w.phase(ctx, sc, st, PhaseImplement, k, func(p *PhaseRun) { p.FeedbackItemIDs = feedback; d.apply(p) })
	if errors.Is(err, ErrDeliveryEnded) {
		return workflow.Result{Next: "implementRun", State: st, AwaitSignals: []string{SignalRelationsUnblock},
			SleepUntil: time.Now().Add(blockedRecheck)}, nil
	}
	if err != nil {
		return workflow.Result{}, err
	}
	st.Iteration = 0
	st.newLoop()
	st.PersonSaid = ""
	return park("awaitImplement", st, []string{runID}), nil
}

func (w *steps) awaitImplement(ctx context.Context, sc workflow.StepContext) (workflow.Result, error) {
	st, err := load(sc)
	if err != nil {
		return workflow.Result{}, err
	}
	if pending := settle(st, sc); len(pending) > 0 {
		return park("awaitImplement", st, pending), nil
	}
	runID := st.PendingRunIDs[0]
	out, err := w.s.PhaseOutcome(ctx, sc.OrganizationID, runID)
	if err != nil {
		return workflow.Result{}, err
	}
	if !out.Succeeded {
		return w.escalate(ctx, sc, st, "implement_failed", map[string]any{"runId": runID, "error": out.Error})
	}
	// An implementer that changed nothing has not done the work, and there
	// is nothing for a reviewer to look at — unless the work changes no
	// code, when what it published is the work.
	writable, err := w.s.HasWritableRepository(ctx, sc.OrganizationID, st.TaskID)
	if err != nil {
		return workflow.Result{}, err
	}
	if len(out.ChangedPaths) == 0 && st.Source.Continues() {
		// Work to continue that already met its goal: reviewed as it is,
		// on its unchanged head, by the reviewers its own changes pick.
		if err := w.s.DB.InOrg(ctx, sc.OrganizationID, func(tx pgx.Tx) error {
			// Once per Run: a replayed step finds it written.
			var said bool
			if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM events WHERE run_id = $1 AND event_type = $2)`,
				runID, EvNothingToAdd).Scan(&said); err != nil || said {
				return err
			}
			_, err := ledger.Append(ctx, tx, ledger.Event{
				Type: EvNothingToAdd, OrganizationID: sc.OrganizationID, ProjectID: st.ProjectID, TaskID: st.TaskID, RunID: runID,
				ActorType: ledger.ActorSystem, ActorID: "workflow", Source: ledger.SourceOrchestrator, CorrelationID: st.TaskID,
				Payload: map[string]any{"heads": st.Heads},
			})
			return err
		}); err != nil {
			return workflow.Result{}, err
		}
		st.HeadRunID, st.PendingRunIDs = runID, nil
		return w.next(ctx, sc, st, PointImplemented, "review", out.line(runID, "implement")+nothingToAdd)
	}
	if len(out.ChangedPaths) == 0 && (writable || !out.Published) {
		return w.escalate(ctx, sc, st, "no_changes", map[string]any{"runId": runID})
	}
	if st.Source.Continues() {
		// The review is of the whole work, the person's and the implementer's.
		out.ChangedPaths = withPaths(out.ChangedPaths, st.ChangedPaths)
	}
	st.HeadRunID, st.Heads, st.ChangedPaths, st.PendingRunIDs = runID, out.advance(st.Heads), out.ChangedPaths, nil
	return w.next(ctx, sc, st, PointImplemented, "review", out.line(runID, "implement"))
}

// withPaths appends to paths each of more it lacks, once, keeping both orders.
func withPaths(paths, more []string) []string {
	seen := make(map[string]struct{}, len(paths)+len(more))
	for _, p := range paths {
		seen[p] = struct{}{}
	}
	for _, p := range more {
		if _, ok := seen[p]; !ok {
			seen[p] = struct{}{}
			paths = append(paths, p)
		}
	}
	return paths
}

// review fans reviewers out over the current head. Parallel Runs rather than
// one long prompt: wall-clock once instead of N times, and a security
// reviewer that finds nothing has not polluted the correctness reviewer.
func (w *steps) review(ctx context.Context, sc workflow.StepContext) (workflow.Result, error) {
	st, err := load(sc)
	if err != nil {
		return workflow.Result{}, err
	}
	if err := w.s.SetTaskStatus(ctx, sc.OrganizationID, st, "review", "agent review"); err != nil {
		return workflow.Result{}, err
	}
	// A re-review judges what the fixer was sent: every open finding a fix
	// has attempted (review only: every open one and kept suggestion), by
	// the reviewer of its category, or by one of this round's when it has
	// none (judgedBy).
	attempted, err := w.s.AttemptedFindings(ctx, sc.OrganizationID, st)
	if err != nil {
		return workflow.Result{}, err
	}
	d := directed(st, PhaseReview)
	if err := w.refreshPRWaitHeads(ctx, sc, st); err != nil {
		return workflow.Result{}, err
	}
	reviewRange := st.roundRange()
	if d != nil && d.Round != nil && d.Round.Scope == ScopeWhole && reviewRange != nil && reviewRange.Of == RangeFixRound {
		// The conductor asked for the whole branch in a later round.
		reviewRange = nil
	}
	// A retry of the round's failed reviewers keeps the heads its other
	// reviewers saw: a move since is the next round's to review.
	retrying := st.RetryCategories
	if len(retrying) == 0 || st.ReviewingHeads == nil {
		st.ReviewingHeads = maps.Clone(st.Heads)
	}
	// Each Run's creation key; the round's own is the key of no category.
	runKey := func(c string) string {
		switch {
		case d != nil:
			return conductorKey(sc, st, d, ":review:", st.Iteration, ":", c)
		case st.Integration != nil:
			return key(sc, st, ":integration:", st.Integration.RunID, ":review:", st.Iteration, ":", c)
		}
		return key(sc, st, ":review:", st.Iteration, ":", c)
	}
	// A retry of a round some reviewers failed: only theirs run again.
	var categories []string
	var reasons map[string][]string
	switch {
	case len(retrying) > 0:
		categories, reasons, st.RetryCategories = retrying, eachFor(retrying, ReasonRetry), nil
	case d != nil && len(d.Categories) > 0:
		categories, reasons = d.Categories, eachFor(d.Categories, ReasonDirected)
		if st.Source.ReviewOnly() {
			// T3: the verdict needs every lens it requires (verdictReviewed):
			// the conductor adds lenses, it removes none.
			if categories, reasons, err = w.withRequiredLenses(ctx, sc, st, categories, reasons); err != nil {
				return workflow.Result{}, err
			}
		}
	case reviewRange != nil && reviewRange.Of == RangeSimplify && len(st.Policy.RequiredReviewers) > 0:
		// A check that the simplifier changed no behaviour: the policy's
		// required reviewers, whatever paths it touched.
		categories, reasons = st.Policy.RequiredReviewers, eachFor(st.Policy.RequiredReviewers, ReasonRequired)
	case st.ReviewChoice != nil && st.ReviewChoice.Round == runKey("") && maps.Equal(st.ReviewChoice.Heads, st.Heads):
		// A replay: a Run of this round that completed since would make
		// the round's change start at its own checkouts. Heads that moved
		// since (refreshPRWaitHeads) are a change the choice never saw.
		categories, reasons = st.ReviewChoice.Categories, st.ReviewChoice.Reasons
	default:
		if categories, reasons, err = w.roundReviewers(ctx, sc, st, slices.Collect(maps.Keys(attempted))); err != nil {
			return workflow.Result{}, err
		}
		if len(categories) == 0 {
			if categories, reasons, err = w.gateReviewers(ctx, sc, st); err != nil {
				return workflow.Result{}, err
			}
		}
		st.ReviewChoice = &ReviewChoice{Round: runKey(""), Heads: maps.Clone(st.Heads), Categories: db.NonNil(categories), Reasons: reasons}
		if err := w.keepReviewChoice(ctx, sc, *st.ReviewChoice); err != nil {
			return workflow.Result{}, err
		}
	}
	if len(retrying) > 0 {
		// The round's other reviewers judged theirs already.
		maps.DeleteFunc(attempted, func(c string, _ []string) bool { return !slices.Contains(retrying, c) })
	}
	toJudge := judgedBy(st.Policy, categories, attempted)
	goesOn := w.goesOn(ctx, sc, st, PhaseReview)
	var runIDs []string
	for _, c := range categories {
		k := runKey(c)
		cont, err := goesOn(c)
		if err != nil {
			return workflow.Result{}, err
		}
		id, err := w.phase(ctx, sc, st, PhaseReview, k,
			func(p *PhaseRun) {
				p.Category, p.BlockingSeverities, p.FindingIDs = c, fixBarSeverities, toJudge[c]
				// A round's own range is kept for a fresh reviewer: a large
				// change since is still all the round has to review.
				p.ReviewRange, p.KeepRange = reviewRange, st.fixLoop() || reviewRange != nil && reviewRange.Of == RangeFixRound
				p.Round = st.Round + 1
				p.Continue = cont
				d.apply(p)
				if st.Integration != nil {
					p.PRFeedback = []forge.ActionableFeedback{{Source: "integration", Repo: st.Integration.Repo, Body: integrationReviewBrief(st.Integration.MergeSHA)}}
				}
			})
		if err != nil {
			return workflow.Result{}, err
		}
		runIDs = append(runIDs, id)
	}
	if err := w.s.Emit(ctx, sc.OrganizationID, st, EvRunCreated,
		map[string]any{"phase": "review", "reviewers": db.NonNil(categories), "reasons": reasons, "iteration": st.Iteration}); err != nil {
		return workflow.Result{}, err
	}
	st.ReviewRunIDs = runIDs
	if len(runIDs) == 0 {
		// No reviewer is warranted and no gate waits (gateReviewers): the
		// round is complete and clear of new findings.
		st.PendingRunIDs = nil
		return workflow.Result{Next: "awaitReview", State: st}, nil
	}
	// Every intended reviewer now has the note; none is consumed on a
	// partial fan-out or when no reviewer was started.
	st.PersonSaid = ""
	return park("awaitReview", st, runIDs), nil
}

// roundReviewers is the policy's choice of this round's reviewers
// (RoundReviewers): a later round of the attempt is measured from the
// previous review round's checkouts to the heads. An integration's review
// is of a merge, not of what changed since a round: it is a first round.
func (w *steps) roundReviewers(ctx context.Context, sc workflow.StepContext, st *State, attempted []string) ([]string, map[string][]string, error) {
	r := ReviewRound{Whole: st.ChangedPaths, Attempted: attempted}
	if st.Integration == nil {
		from, err := w.s.lastReviewRound(ctx, sc.OrganizationID, st)
		if err != nil {
			return nil, nil, err
		}
		if from != nil {
			if r.Change, err = w.roundChange(ctx, sc, st, PhaseReview, from); err != nil {
				return nil, nil, err
			}
		}
	}
	categories, reasons := RoundReviewers(st.Policy, r)
	return categories, reasons, nil
}

// gateReviewers stands in for a round the policy gave no reviewer when a
// gate waits on a completed review at these heads: a pull request fix's
// narrow loop (unreviewedPRHeadTx) or a conductor head before the pull request
// (UntestedConductorHeadTx). An empty round completes no Run there, so the
// gate would send the delivery back to review for ever. RequiredReviewers
// run, else the first round's reviewers; nil when no gate waits.
func (w *steps) gateReviewers(ctx context.Context, sc workflow.StepContext, st *State) ([]string, map[string][]string, error) {
	gated := len(st.FixRange) > 0
	if !gated {
		if err := w.s.DB.InOrg(ctx, sc.OrganizationID, func(tx pgx.Tx) (err error) {
			gated, err = UntestedConductorHeadTx(ctx, tx, st.TaskID, st.Heads)
			return err
		}); err != nil {
			return nil, nil, err
		}
	}
	switch {
	case !gated:
		return nil, nil, nil
	case len(st.Policy.RequiredReviewers) > 0:
		return st.Policy.RequiredReviewers, eachFor(st.Policy.RequiredReviewers, ReasonRequired), nil
	}
	first := ReviewersFor(st.Policy, st.ChangedPaths)
	return first, eachFor(first, ReasonFirstRound), nil
}

// reviewRange is the range the next review round covers: what the
// simplifier changed; else a pull request's fix pushed directly; nil for
// the whole branch.
func (st *State) reviewRange() *ReviewRange {
	switch {
	case len(st.SimplifyBase) > 0:
		return &ReviewRange{Of: RangeSimplify, Base: st.SimplifyBase}
	case len(st.FixRange) > 0:
		return &ReviewRange{Of: RangePullRequestFix, Base: st.FixRange}
	}
	return nil
}

// roundRange is the range the next review round's reviewers cover: the
// loop's range (reviewRange), else, in a later round (Round ≥ 1 done),
// only what changed since the round before reviewed (RangeFixRound): from
// the heads it reviewed to the heads now. Each round's base is the
// previous round's head, so the rounds together cover every commit.
// Whenever that cannot be named for every
// repository that moved — one the last round had no head for — or nothing
// moved, the whole branch: a narrower range would leave commits unreviewed.
// An integration's review is of its merge, whole.
func (st *State) roundRange() *ReviewRange {
	if r := st.reviewRange(); r != nil {
		return r
	}
	if st.Round < 1 || st.Integration != nil {
		return nil
	}
	base := map[string]string{}
	for repo, head := range st.Heads {
		from, ok := st.RoundHeads[repo]
		switch {
		case !ok || from == "":
			return nil
		case from != head:
			base[repo] = from
		}
	}
	if len(base) == 0 {
		return nil
	}
	return &ReviewRange{Of: RangeFixRound, Base: base}
}

// fixLoop says the delivery's review loop is a pull request fix's own:
// over a fix pushed to the pull request directly (FixRange). It goes on by
// the policy's rules whoever decides, weighs its own reviews' findings
// alone, and keeps its range.
func (st *State) fixLoop() bool { return len(st.FixRange) > 0 }

// conductsRounds says the conductor decides the review loop's rounds: the
// delivery is conducted (conducted, not HadConductor: a delivery a conductor
// had and handed back to Deliver is decided by the policy again, and keeps
// the policy's exits, or its loop would never end), and its round parks for
// the conductor.
func (st *State) conductsRounds() bool { return st.conducted() }

// newLoop starts the review loop anew: its next review is round 1, of the
// whole change the loop is over.
func (st *State) newLoop() { st.Round, st.RoundHeads, st.ReviewingHeads = 0, nil, nil }

// afterReview is the step a review loop that has nothing left to fix goes
// to: the simplifier, then the test. The simplifier runs on the final
// reviewed code: a loop over its own diff whose fix moved the work, or a
// fix pushed to the pull request, goes through it again (simplifyDue) —
// its commits reviewed as before — and only then to the test, or back to
// the pull request.
func (st *State) afterReview() string {
	if st.PRFixAfter != nil {
		// dude's push the fix would start from is reviewed: the fix now.
		return "prFix"
	}
	if st.simplifyDue() {
		return "simplify"
	}
	if len(st.FixRange) > 0 {
		// A fix pushed to the pull request, reviewed (and simplified): no
		// tester after it; the pull request's CI is its test.
		return "prFixDone"
	}
	if st.Policy.Simplify && len(st.SimplifyBase) == 0 && !st.acceptedAtHeads() {
		return "simplify"
	}
	return "test"
}

// simplifyDue says the policy runs the simplifier and the work moved past
// where it last left it (SimplifiedHeads): a fix after it, of its diff or
// of the pull request, or a pull request it never ran on. A head a person
// accepted (AcceptedHeads) counts as simplified, as it counts as reviewed
// (ReadyReviewed): dude does not change code after a person accepted it.
func (st *State) simplifyDue() bool {
	if !st.Policy.Simplify {
		return false
	}
	for repo, head := range st.Heads {
		if head != "" && st.SimplifiedHeads[repo] != head && st.AcceptedHeads[repo] != head {
			return true
		}
	}
	return false
}

// acceptedAtHeads says a person accepted every repository's current head.
func (st *State) acceptedAtHeads() bool {
	n := 0
	for repo, head := range st.Heads {
		if head == "" {
			continue
		}
		if st.AcceptedHeads[repo] != head {
			return false
		}
		n++
	}
	return n > 0
}

// judgedBy assigns each category's attempted findings to a reviewer of the
// round: its own, else the policy's first required reviewer the round has,
// else the round's first. A finding no reviewer is shown can never be
// resolved, and would count toward stuck for nothing.
func judgedBy(p Policy, round []string, attempted map[string][]string) map[string][]string {
	if len(round) == 0 {
		return attempted
	}
	fallback := round[0]
	for _, r := range p.RequiredReviewers {
		if slices.Contains(round, r) {
			fallback = r
			break
		}
	}
	out := map[string][]string{}
	for _, c := range slices.Sorted(maps.Keys(attempted)) {
		to := c
		if !slices.Contains(round, c) {
			to = fallback
		}
		out[to] = append(out[to], attempted[c]...)
	}
	return out
}

func (w *steps) awaitReview(ctx context.Context, sc workflow.StepContext) (workflow.Result, error) {
	st, err := load(sc)
	if err != nil {
		return workflow.Result{}, err
	}
	// Every reviewer must report before the findings are a complete set;
	// acting on part of it would send the fixer back for the rest at once.
	if pending := settle(st, sc); len(pending) > 0 {
		return park("awaitReview", st, pending), nil
	}
	// A reviewer that failed or was aborted read nothing: the round is not
	// complete, and its silence is not a clear review.
	round := st.ReviewRunIDs
	if len(round) == 0 {
		if round, err = w.s.ReviewRound(ctx, sc.OrganizationID, st); err != nil {
			return workflow.Result{}, err
		}
		st.ReviewRunIDs = round
	}
	failed, err := w.s.EndedUnfinished(ctx, sc.OrganizationID, round)
	if err != nil {
		return workflow.Result{}, err
	}
	if len(failed) > 0 && st.Source.ReviewOnly() {
		states, err := w.s.PullRequestStates(ctx, sc.OrganizationID, st.PullRequestIDs)
		if err != nil {
			return workflow.Result{}, err
		}
		gh, err := w.forges.For(ctx, sc.OrganizationID)
		if err != nil {
			return workflow.Result{}, err
		}
		current := true
		for _, p := range states {
			head := p.HeadSHA
			if gh != nil {
				if head, err = gh.Head(ctx, p.Slug, p.Number); err != nil {
					return workflow.Result{}, err
				}
			}
			current = current && head == st.ReviewingHeads[p.Repo]
		}
		if current && maps.Equal(st.Heads, st.ReviewingHeads) {
			head := headsID(st.ReviewingHeads)
			var categories []string
			for _, f := range failed {
				var stopped bool
				if err := w.s.DB.InOrg(ctx, sc.OrganizationID, func(tx pgx.Tx) error {
					return tx.QueryRow(ctx, `SELECT control = 'abort' OR control_reason IS NOT NULL AND status = 'aborted' FROM runs WHERE id = $1`, f.ID).Scan(&stopped)
				}); err != nil {
					return workflow.Result{}, err
				}
				if !stopped && !st.ReviewOnlyRetried[f.Category+":"+head] && retryableLensFailure(f.Error) {
					categories = append(categories, f.Category)
				}
			}
			if len(categories) > 0 {
				if st.ReviewOnlyRetried == nil {
					st.ReviewOnlyRetried = map[string]bool{}
				}
				for _, c := range categories {
					st.ReviewOnlyRetried[c+":"+head] = true
				}
				st.RetryCategories = categories
				st.Retries++
				return workflow.Result{Next: "review", State: st}, nil
			}
		}
	}
	if len(failed) > 0 && !st.Source.ReviewOnly() {
		// (A review-only round goes on to its verdict, which comments
		// that the review could not complete: lensOutcomesTx.)
		f := failed[0]
		detail := map[string]any{"runId": f.ID, "category": f.Category, "error": f.Error,
			"runIds": failedIDs(failed), "categories": failedCategories(failed)}
		return w.escalate(ctx, sc, st, "review_failed", detail)
	}
	st.ReviewRunIDs = nil
	// The round's reviewers' questions are the conductor's to answer or
	// take to a person, whatever the loop does next.
	if st.conducted() {
		if err := w.s.DB.InOrg(ctx, sc.OrganizationID, func(tx pgx.Tx) error {
			return recordReviewQuestionWakesTx(ctx, tx, sc.OrganizationID, st.TaskID, round)
		}); err != nil {
			return workflow.Result{}, err
		}
	}
	findings, conv, err := w.loopFindings(ctx, sc.OrganizationID, st)
	if err != nil {
		return workflow.Result{}, err
	}
	st.Iteration++
	st.Round++
	st.RoundHeads = st.ReviewingHeads
	if st.RoundHeads == nil {
		// A round created before its heads were kept: they were the heads.
		st.RoundHeads = maps.Clone(st.Heads)
	}
	st.ReviewingHeads = nil
	st.PendingRunIDs = nil
	exit := w.loopExit(st, findings, conv)
	// A conducted delivery's fix loop is the conductor's too: a direct pull
	// request fix's narrow loop parks after each round.
	if (exit == nil || exit.Reason == "clear") && (!st.fixLoop() || st.conductsRounds()) {
		// A round the conductor decides has no bound to escalate past; under
		// Deliver one past a bound escalates as the policy does. Short of
		// that, the round's findings are the conductor's to triage, if it
		// decides as the transition commits (recheck).
		res, err := w.afterLoop(ctx, sc, st, exit)
		if err != nil {
			return res, err
		}
		st.Routed = &Routed{Point: PointReviewed, Policy: "reviewExit", Next: res.Next, Line: findingsLine(st, findings)}
		if st.conducted() {
			// A conducted round's own wake: its findings at the fix bar.
			line, err := w.roundLine(ctx, sc, st, round, findings)
			if err != nil {
				return workflow.Result{}, err
			}
			st.Routed.Line, st.Routed.Kind = line, WakeRound
		}
		return res, nil
	}
	return w.afterLoop(ctx, sc, st, exit)
}

// loopExit is the review loop's exit for the findings, with the fix
// attempts a person granted beyond the policy's. A round the conductor
// decides (conductsRounds) exits clear, with no open finding at the fix bar,
// or not at all: no counter (rounds, attempts, convergence) escalates it;
// when to stop is the conductor's judgement, on the round wake's facts.
func (w *steps) loopExit(st *State, findings []FindingState, conv Convergence) *LoopExit {
	if st.conductsRounds() {
		if slices.ContainsFunc(atFixBar(findings), IsBlocking) {
			return nil
		}
		return &LoopExit{Reason: "clear"}
	}
	return w.policyExit(st, findings, conv)
}

// policyExit is the review loop's exit by Deliver's policy's bounds, with
// the fix attempts a person granted beyond the policy's.
func (w *steps) policyExit(st *State, findings []FindingState, conv Convergence) *LoopExit {
	policy := st.Policy
	policy.MaxAttemptsPerFinding += st.ExtraFixAttempts
	if len(st.FixRange) > 0 {
		// Each cycle after a direct fix is a push its CI and reviewers see.
		policy.MaxReviewIterations = st.Policy.prFixReviewBound()
	}
	return Exit(policy, atFixBar(findings), st.Iteration, conv)
}

// loopFindings is what the review loop weighs: the reviewers' findings its
// loop owns (loopsOwn), with the loop's convergence (none for a round the
// conductor decides, loopExit), and the people's feedback still to be
// handled.
func (w *steps) loopFindings(ctx context.Context, org string, st *State) ([]FindingState, Convergence, error) {
	var conv Convergence
	read := &conv
	if st.conductsRounds() || st.Source.ReviewOnly() {
		// A review-only task's findings staying open across rounds are the
		// author's choice, not a loop failing to converge (design §6.7).
		read = nil
	}
	findings, err := w.s.findings(ctx, org, st, fromReview, read)
	if err == nil {
		findings, err = w.s.loopsOwn(ctx, org, st, findings)
	}
	if err != nil {
		return nil, conv, err
	}
	findings, err = w.withFeedback(ctx, org, st, findings)
	return findings, conv, err
}

// withFeedback adds the people's open feedback to the findings. Pull
// request fix and integration loops weigh reviewers' findings alone; open feedback
// returns to the PR fix loop.
func (w *steps) withFeedback(ctx context.Context, org string, st *State, findings []FindingState) ([]FindingState, error) {
	if st.fixLoop() || st.Integration != nil {
		return findings, nil
	}
	feedback, err := w.s.FeedbackStates(ctx, org, st)
	return append(findings, feedback...), err
}

// afterLoop goes where the review loop's exit says.
func (w *steps) afterLoop(ctx context.Context, sc workflow.StepContext, st *State, exit *LoopExit) (workflow.Result, error) {
	if st.Source.ReviewOnly() {
		// No fixer, simplifier or pull request here, and no loop to bound:
		// open findings or none, the round ends in dude's GitHub review.
		return workflow.Result{Next: "verdict", State: st}, nil
	}
	switch {
	case exit == nil:
		return workflow.Result{Next: "fix", State: st}, nil
	case exit.Reason == "clear":
		if st.PRFixAfter != nil {
			return workflow.Result{Next: st.afterReview(), State: st}, nil
		}
		if st.Integration != nil {
			if !st.Integration.BeforePR {
				// The merge is on the pull request already: its CI is the
				// test, and whether it still conflicts the next sync says.
				return workflow.Result{Next: "openPullRequest", State: st}, nil
			}
			return workflow.Result{Next: "test", State: st}, nil
		}
		if st.ActingOnPR {
			// A failed test's fix must be tested before returning to the PR.
			if st.RetestDue {
				return workflow.Result{Next: "test", State: st}, nil
			}
			// A simplification started at the wait whose diff a fix
			// changed: through the simplifier again, on that fix.
			again := len(st.SimplifyBase) > 0 && st.simplifyDue()
			// A simplification started at the wait is reviewed: its range
			// is not a later round's.
			st.SimplifyBase = nil
			if again {
				return workflow.Result{Next: "simplify", State: st}, nil
			}
			return workflow.Result{Next: "openPullRequest", State: st}, nil
		}
		return workflow.Result{Next: st.afterReview(), State: st}, nil
	}
	return w.escalate(ctx, sc, st, exit.Reason, exit)
}

// reviewExit is "what the policy would do" after a review round the
// conductor triaged: the exit for the findings as they are now — some may
// have been dismissed since. A quiet conductor's next is Deliver's policy,
// bounds and convergence alike: awaitReview read no convergence for its
// conducted round (loopFindings), so it is read here, over the window the
// policy's awaitReview reads — every fix round since ConvergenceFrom,
// whoever directed it. Otherwise (loopExit) convergence is not weighed
// again: a chatty conductor's rounds have no bound, and Deliver's policy's
// awaitReview weighed this round's history, which triage or a
// not_converging accept (moving ConvergenceFrom past it) can only lower.
func (w *steps) reviewExit(ctx context.Context, sc workflow.StepContext) (workflow.Result, error) {
	st, err := load(sc)
	if err != nil {
		return workflow.Result{}, err
	}
	var findings []FindingState
	var conv Convergence
	if st.quiet() {
		findings, conv, err = w.s.ConvergingFindings(ctx, sc.OrganizationID, st)
	} else {
		findings, err = w.s.Findings(ctx, sc.OrganizationID, st)
	}
	if err == nil {
		findings, err = w.s.loopsOwn(ctx, sc.OrganizationID, st, findings)
	}
	if err == nil {
		findings, err = w.withFeedback(ctx, sc.OrganizationID, st, findings)
	}
	if err != nil {
		return workflow.Result{}, err
	}
	if st.quiet() {
		// A quiet conductor's next (or Deliver's defaults on its behalf) is
		// Deliver's policy: its bounds escalate the loop, as Deliver's do,
		// or the defaults would fix an unanswerable finding forever.
		return w.afterLoop(ctx, sc, st, w.policyExit(st, findings, conv))
	}
	return w.afterLoop(ctx, sc, st, w.loopExit(st, findings, Convergence{}))
}

// findingsLine is a review round's findings in a note: how many are open,
// by severity, and the round. Counts only, never a finding's text.
func findingsLine(st *State, findings []FindingState) string {
	bySeverity := map[string]int{}
	open, people := 0, 0
	for _, f := range findings {
		if f.Human {
			people++
			continue
		}
		if f.Status == "open" {
			open++
			bySeverity[f.Severity]++
		}
	}
	var parts []string
	for _, s := range []string{"blocking", "high", "medium", "low", "note"} {
		if n := bySeverity[s]; n > 0 {
			parts = append(parts, fmt.Sprintf("%d %s", n, s))
		}
	}
	return render(reviewRoundTmpl, struct {
		Iteration, Max, Open, People int
		Severities                   []string
	}{st.Iteration, st.Policy.MaxReviewIterations, open, people, parts})
}

// fix: one fix Run for every unresolved finding. Findings overlap, a fixer
// that sees them all can resolve several with one change, and N fixers racing
// on one branch would conflict.
func (w *steps) fix(ctx context.Context, sc workflow.StepContext) (workflow.Result, error) {
	st, err := load(sc)
	if err != nil {
		return workflow.Result{}, err
	}
	if err := w.s.SetTaskStatus(ctx, sc.OrganizationID, st, "running", "fixing review findings"); err != nil {
		return workflow.Result{}, err
	}
	findings, err := w.s.Findings(ctx, sc.OrganizationID, st)
	if err == nil {
		findings, err = w.s.loopsOwn(ctx, sc.OrganizationID, st, findings)
	}
	if err != nil {
		return workflow.Result{}, err
	}
	var open []string
	for _, f := range findings {
		if f.Status == "open" {
			open = append(open, f.ID)
		}
	}
	if err := w.writerHeads(ctx, sc, st, PhaseFix); err != nil {
		return workflow.Result{}, err
	}
	k := writerKey(sc, st, PhaseFix)
	if len(st.TestFindingIDs) > 0 {
		// A failed test's findings, those still open, in a Run of their own.
		all, err := w.s.FixFindings(ctx, sc.OrganizationID, st)
		if err != nil {
			return workflow.Result{}, err
		}
		for _, f := range all {
			if f.Status == "open" && slices.Contains(st.TestFindingIDs, f.ID) && !slices.Contains(open, f.ID) {
				open = append(open, f.ID)
			}
		}
	}
	d := directed(st, PhaseFix)
	st.Pipeline = d.pipeline()
	if d != nil {
		if len(d.FindingIDs) > 0 {
			// Only those of the conductor's that are still open.
			open = slices.DeleteFunc(slices.Clone(d.FindingIDs), func(id string) bool { return !slices.Contains(open, id) })
		}
	}
	// The people's feedback still to be handled goes with every fix, the
	// conductor's included, whatever findings it named: its words are
	// dude's to give, and no decision leaves an item out. Not an
	// integration's: they go to the fix after its promotion (prFix).
	var feedback []string
	if st.Integration == nil {
		if feedback, err = w.s.OpenFeedbackIDs(ctx, sc.OrganizationID, st); err != nil {
			return workflow.Result{}, err
		}
	}
	// Counted once per fix step, however often the step is replayed: with
	// the Run's creation, which a replay finds by its key.
	cont, err := w.goesOn(ctx, sc, st, PhaseFix)("")
	if err != nil {
		return workflow.Result{}, err
	}
	runID, err := w.phase(ctx, sc, st, PhaseFix, k, func(p *PhaseRun) {
		p.FindingIDs, p.FeedbackItemIDs, p.CountAttempts = open, feedback, true
		p.Continue = cont
		// The round whose findings it fixes, which its prompt names.
		p.Round = st.Round
		d.apply(p)
	})
	if err != nil {
		return workflow.Result{}, err
	}
	if st.Pipeline != nil {
		st.Pipeline.Fix = runID
	}
	st.PersonSaid = ""
	return park("awaitFix", st, []string{runID}), nil
}

func (w *steps) awaitFix(ctx context.Context, sc workflow.StepContext) (workflow.Result, error) {
	st, err := load(sc)
	if err != nil {
		return workflow.Result{}, err
	}
	if pending := settle(st, sc); len(pending) > 0 {
		return park("awaitFix", st, pending), nil
	}
	runID := st.PendingRunIDs[0]
	out, err := w.s.PhaseOutcome(ctx, sc.OrganizationID, runID)
	if err != nil {
		return workflow.Result{}, err
	}
	if !out.Succeeded {
		// A pipeline's queued review goes with it (escalate).
		return w.escalate(ctx, sc, st, "fix_failed", map[string]any{"runId": runID, "error": out.Error})
	}
	// A repository the fix changed first joins the range under review, from
	// where it stood before the fix: the range's next review names it.
	if r := st.reviewRange(); r != nil {
		widenRange(r.Base, out, st.Heads)
	}
	st.HeadRunID, st.PendingRunIDs, st.Heads, st.ChangedPaths = runID, nil, out.advance(st.Heads), out.ChangedPaths
	// The tester's findings were sent; the next test judges them.
	st.TestFindingIDs = nil
	if res, ok, err := w.pipelineGoesOn(ctx, sc, st, PhaseFix, runID, out, "review"); ok || err != nil {
		return res, err
	}
	if st.fixLoop() {
		return workflow.Result{Next: "review", State: st}, nil
	}
	return w.next(ctx, sc, st, PointFixed, "review", out.line(runID, "fix"))
}

// widenRange adds to base each repository out changed that it lacks, from
// where that repository stood before the Run.
func widenRange(base map[string]string, out Outcome, heads map[string]string) {
	for repo := range out.Heads {
		if _, ok := base[repo]; !ok {
			if b := cmp.Or(heads[repo], out.Bases[repo]); b != "" {
				base[repo] = b
			}
		}
	}
}

// simplify runs once blocking findings are clear (plan §11.4). It may
// commit — removing complexity is a change — but must not change behaviour.
func (w *steps) simplify(ctx context.Context, sc workflow.StepContext) (workflow.Result, error) {
	st, err := load(sc)
	if err != nil {
		return workflow.Result{}, err
	}
	if err := w.s.SetTaskStatus(ctx, sc.OrganizationID, st, "running", "simplifying"); err != nil {
		return workflow.Result{}, err
	}
	if err := w.writerHeads(ctx, sc, st, PhaseSimplify); err != nil {
		return workflow.Result{}, err
	}
	k := writerKey(sc, st, PhaseSimplify)
	d := directed(st, PhaseSimplify)
	st.Pipeline = d.pipeline()
	runID, err := w.phase(ctx, sc, st, PhaseSimplify, k, d.apply)
	if err != nil {
		return workflow.Result{}, err
	}
	if st.Pipeline != nil {
		st.Pipeline.Fix = runID
	}
	st.PersonSaid = ""
	return park("awaitSimplify", st, []string{runID}), nil
}

func (w *steps) awaitSimplify(ctx context.Context, sc workflow.StepContext) (workflow.Result, error) {
	st, err := load(sc)
	if err != nil {
		return workflow.Result{}, err
	}
	if pending := settle(st, sc); len(pending) > 0 {
		return park("awaitSimplify", st, pending), nil
	}
	runID := st.PendingRunIDs[0]
	out, err := w.s.PhaseOutcome(ctx, sc.OrganizationID, runID)
	if err != nil {
		return workflow.Result{}, err
	}
	st.PendingRunIDs = nil
	if out.Succeeded {
		// Where it left the work: it runs again only once that moves
		// (simplifyDue).
		st.SimplifiedHeads = out.advance(st.Heads)
	}
	if !out.Succeeded && st.fixLoop() {
		// After a fix pushed to the pull request, the ready gate asks for
		// the simplifier past the fix (simplified_after_last_change): one
		// that failed is tried once more, then a person (or the conductor
		// first) decides, as a failed fixer on this path is
		// (pr_fix_failed). It stays retried through the escalation: a
		// resumed Run that fails again is the person's again, not a retry
		// whose key finds that same failed Run (retry clears it, its key
		// new).
		if !st.SimplifyRetried {
			st.SimplifyRetried = true
			return workflow.Result{Next: "simplify", State: st}, nil
		}
		return w.escalate(ctx, sc, st, "pr_fix_failed", map[string]any{"runId": runID, "error": out.Error, "phase": PhaseSimplify})
	}
	st.SimplifyRetried = false
	if !out.Succeeded && st.Pipeline == nil {
		// A simplifier that failed is a decision, as any phase's failure
		// is: resume it, try again or stop. Going on to the test would
		// ship code no simplifier passed over, and say nothing. One a
		// conductor's pipeline queued a review behind is its decision
		// already (pipelineGoesOn, the failure said).
		return w.escalate(ctx, sc, st, "simplify_failed", map[string]any{"runId": runID, "error": out.Error})
	}
	// An empty simplification is not a failure of the task: the code was
	// simple enough already. Carry on with what we had — unless the
	// conductor queued a review behind it: then it is told at once.
	if !out.Succeeded || len(out.Heads) == 0 {
		// Started while the pull requests waited: back to them, its CI the
		// test, as after a fix of the pull request. After a fix pushed to
		// the pull request: that fix's round is done.
		next := "test"
		switch {
		case st.fixLoop():
			next = "prFixDone"
		case st.ActingOnPR && !st.RetestDue:
			next = "openPullRequest"
		}
		if res, ok, err := w.pipelineGoesOn(ctx, sc, st, PhaseSimplify, runID, out, next); ok || err != nil {
			return res, err
		}
		return workflow.Result{Next: next, State: st}, nil
	}
	// What it changed was never reviewed: a review round over its diff
	// alone, from where each repository it changed stood before it, then
	// the loop as usual (afterReview takes it to the test).
	st.SimplifyBase = map[string]string{}
	for repo := range out.Heads {
		if base := cmp.Or(out.Bases[repo], st.Heads[repo]); base != "" {
			st.SimplifyBase[repo] = base
		}
	}
	// A person's answer that opens the pull request outlives the
	// simplifier's commits (AuthorityCommitSources): recorded as its own.
	if st.OpenAuthority != nil {
		from, to := st.Heads, out.advance(st.Heads)
		if err := w.s.DB.InOrg(ctx, sc.OrganizationID, func(tx pgx.Tx) error {
			return recordAuthorityMoveTx(ctx, tx, sc.WorkflowRunID, PhaseSimplify, runID, from, to)
		}); err != nil {
			return workflow.Result{}, err
		}
	}
	st.HeadRunID, st.Heads, st.ChangedPaths = runID, out.advance(st.Heads), out.ChangedPaths
	if len(st.SimplifyBase) == 0 {
		// No starting commit known (a Run from before it was kept): the
		// range cannot be named, and a whole-branch round would end in
		// another simplification.
		if st.fixLoop() {
			return workflow.Result{Next: "prFixDone", State: st}, nil
		}
		return workflow.Result{Next: "test", State: st}, nil
	}
	// The simplifier's diff is a loop of its own: its first review is round 1.
	st.newLoop()
	if res, ok, err := w.pipelineGoesOn(ctx, sc, st, PhaseSimplify, runID, out, "review"); ok || err != nil {
		return res, err
	}
	// Mechanics, whoever decides: code nobody reviewed never reaches the
	// test or the pull request. The round's findings are the conductor's
	// to triage, as any round's are (awaitReview).
	return workflow.Result{Next: "review", State: st}, nil
}

func (w *steps) test(ctx context.Context, sc workflow.StepContext) (workflow.Result, error) {
	st, err := load(sc)
	if err != nil {
		return workflow.Result{}, err
	}
	// The simplifier's diff was reviewed; a fix a failed test sends back
	// is reviewed whole (a pull request's fix: over the fix's range), then
	// simplified again, as before it.
	st.SimplifyBase = nil
	d := directed(st, PhaseTest)
	if !st.Policy.Test && !st.RetestDue && (d == nil || d.Phase != PhaseTest) {
		return w.beforePR(ctx, sc, st, "")
	}
	k := testRoundKey(sc, st, ":test")
	if d != nil {
		k = conductorKey(sc, st, d, ":test")
	}
	if err := w.refreshPRWaitHeads(ctx, sc, st); err != nil {
		return workflow.Result{}, err
	}
	// The tester's own findings a fix was sent are its to judge again,
	// never a reviewer's.
	judge, err := w.s.TesterFindingsToJudge(ctx, sc.OrganizationID, st)
	if err != nil {
		return workflow.Result{}, err
	}
	if skip, err := w.carryForward(ctx, sc, st, judge, d != nil); err != nil {
		return workflow.Result{}, err
	} else if skip {
		// The previous round's verdicts are this round's: the gate weighs them.
		return workflow.Result{Next: "testVerdict", State: st}, nil
	}
	cont, err := w.goesOn(ctx, sc, st, PhaseTest)("")
	if err != nil {
		return workflow.Result{}, err
	}
	runID, err := w.phase(ctx, sc, st, PhaseTest, k, func(p *PhaseRun) {
		p.BlockingSeverities, p.FindingIDs = fixBarSeverities, judge
		p.Continue, p.CarryFrom = cont, st.CarryFrom
		d.apply(p)
	})
	if err != nil {
		return workflow.Result{}, err
	}
	st.RetestDue = false
	st.PersonSaid = ""
	return park("awaitTest", st, []string{runID}), nil
}

// testRoundKey is key, distinct per fix round a failed test started: the
// simplify and test after it are new Runs, not the ones before it. It is
// also distinct per visit: a decision carried out (Decisions) or a review
// round completed (Iteration) since the last visit makes new Runs, while a
// replay of the same visit finds its own.
func testRoundKey(sc workflow.StepContext, st *State, part string) string {
	visit := fmt.Sprint(part, ":visit:", st.Decisions, ".", st.Iteration)
	if st.Integration != nil {
		return key(sc, st, ":integration:", st.Integration.RunID, visit, ":test-round:", st.TestFixRounds)
	}
	if st.TestFixRounds > 0 {
		return key(sc, st, visit, ":after-test:", st.TestFixRounds)
	}
	return key(sc, st, visit)
}

func (w *steps) awaitTest(ctx context.Context, sc workflow.StepContext) (workflow.Result, error) {
	st, err := load(sc)
	if err != nil {
		return workflow.Result{}, err
	}
	if pending := settle(st, sc); len(pending) > 0 {
		return park("awaitTest", st, pending), nil
	}
	runID := st.PendingRunIDs[0]
	out, err := w.s.PhaseOutcome(ctx, sc.OrganizationID, runID)
	if err != nil {
		return workflow.Result{}, err
	}
	if !out.Succeeded {
		// A tester that did not finish proved nothing: a person decides.
		return w.escalate(ctx, sc, st, "test_failed", map[string]any{"runId": runID, "error": out.Error})
	}
	// Finished is not passed: the gate weighs what it found.
	st.PendingRunIDs, st.TestRunID = nil, runID
	return workflow.Result{Next: "testVerdict", State: st}, nil
}

// beforePR goes to the pull request step, through the decision before it
// (Open or Draft) — except for a pull request taken over, or open pull
// requests with nothing new to open: nothing to decide.
func (w *steps) beforePR(ctx context.Context, sc workflow.StepContext, st *State, line string) (workflow.Result, error) {
	if st.Integration != nil {
		// Past the merge's test (passed, or none due): dude's own clean
		// merge keeps the person's Open when it touched no task file.
		if err := w.carryGateOverCleanMerge(ctx, sc, st); err != nil {
			return workflow.Result{}, err
		}
		return workflow.Result{Next: "openPullRequest", State: st}, nil
	}
	if st.adoptedPR() || st.ActingOnPR {
		return workflow.Result{Next: "openPullRequest", State: st}, nil
	}
	covered, err := w.prsCoverTheWork(ctx, sc, st)
	if err != nil {
		return workflow.Result{}, err
	}
	if covered {
		// Nothing to open: back to the wait, with reviewers of an older head asked again (openPullRequest).
		st.ActingOnPR = true
		return workflow.Result{Next: "openPullRequest", State: st}, nil
	}
	// A person's branch is never published as a pull request without their Open or Draft.
	if st.adoptedBranch() {
		st.GateRequired, st.ChoiceGate = true, false
	}
	return w.next(ctx, sc, st, PointBeforePR, "openPullRequest", line)
}

func (w *steps) openPullRequest(ctx context.Context, sc workflow.StepContext) (workflow.Result, error) {
	st, err := load(sc)
	if err != nil {
		return workflow.Result{}, err
	}
	if res, ended, err := w.closedBeforeOpening(ctx, sc, st); ended || err != nil {
		return res, err
	}
	if st.Integration != nil && st.Integration.Published {
		gh, err := w.forges.For(ctx, sc.OrganizationID)
		if err != nil {
			return workflow.Result{}, err
		}
		states, err := w.s.PullRequestStates(ctx, sc.OrganizationID, st.PullRequestIDs)
		if err != nil {
			return workflow.Result{}, err
		}
		settled := true
		for _, p := range states {
			if p.Repo != st.Integration.Repo || p.Number != st.Integration.Number || p.State == forge.StateClosed || p.State == forge.StateMerged {
				continue
			}
			ref, mergeable, err := gh.Mergeability(ctx, p.Slug, p.Number)
			if err != nil {
				return workflow.Result{}, err
			}
			if ref.State == forge.StateClosed || ref.State == forge.StateMerged {
				continue
			}
			if mergeable == forge.MergeConflicting {
				return w.integrationFailure(ctx, sc, st, causeStillConflicting, reasonStillConflicting)
			}
			if mergeable == forge.MergeUnknown {
				// Not polled: the pull request syncer's next reading says
				// whether it still conflicts, at the pair recorded below.
				// The reading on record is the
				// old head's: forgotten, so the pull request syncer's next
				// conflicting read is news and signals this workflow, and
				// the integrated head is recorded as attempted against this
				// base, so that signal escalates rather than integrating again.
				if err := w.s.DB.InOrg(ctx, sc.OrganizationID, func(tx pgx.Tx) error {
					_, err := tx.Exec(ctx, `UPDATE pull_requests SET mergeable_state = 'unknown', updated_at = now()
						WHERE id = $1 AND state IN ('open', 'draft')`, p.ID)
					return err
				}); err != nil {
					return workflow.Result{}, err
				}
				after := *st.Integration
				after.Head = st.Heads[after.Repo]
				if st.IntegrationPairs == nil {
					st.IntegrationPairs = map[string]string{}
				}
				st.IntegrationPairs[after.pair()] = st.Integration.RunID
				settled = false
			}
		}
		if err := w.s.RerequestReviews(ctx, sc.OrganizationID, st, gh, st.Heads); err != nil {
			return workflow.Result{}, err
		}
		// A merge GitHub made cleanly resolved nothing: its own merge-base
		// line says what happened.
		if settled && st.Integration.agentRun() {
			if err := w.integrationEvent(ctx, sc, st, "integration-completed", map[string]any{"head": st.Heads[st.Integration.Repo]}); err != nil {
				return workflow.Result{}, err
			}
		}
		st.Integration = nil
		// The pull request comments that came with the conflict, and the
		// people's open items, were not the integration fixer's: they go to
		// a fix of their own, now the integration is reviewed.
		if len(st.PullRequestIDs) > 0 {
			open, err := w.s.OpenFeedbackIDs(ctx, sc.OrganizationID, st)
			if err != nil {
				return workflow.Result{}, err
			}
			if len(st.PRFeedback) > 0 || len(open) > 0 {
				st.ActingOnPR = false
				line := feedbackOpenLine(feedbackAfterIntegration, len(open))
				if len(st.PRFeedback) > 0 {
					line = feedbackLine(st.PRFeedback)
				}
				return w.next(ctx, sc, st, PointPRFeedback, "prFix", line)
			}
		}
	}
	acting := st.ActingOnPR
	st.ActingOnPR = false
	// A pull request taken over is already open: none is opened, nobody is
	// asked to authorize one, and its reviewers are asked to look again at
	// what the review loop pushed on it.
	if st.adoptedPR() {
		return w.keepAdoptedPullRequest(ctx, sc, st)
	}
	// Work the conductor started while the pull requests waited may have
	// moved them: whoever reviewed an older head is asked to look again.
	if acting {
		gh, err := w.forges.For(ctx, sc.OrganizationID)
		if err != nil {
			return workflow.Result{}, err
		}
		if err := w.s.RerequestReviews(ctx, sc.OrganizationID, st, gh, st.Heads); err != nil {
			return workflow.Result{}, err
		}
	}
	// Never untested at the pull request: a head that is the conductor's
	// commit is reviewed first, whoever decides.
	if len(st.PullRequestIDs) == 0 {
		if res, diverted, err := w.reviewUntested(ctx, sc, st); diverted || err != nil {
			return res, err
		}
		// Nor past a person's feedback in dude still to be handled, read
		// now, as the step that opens it runs: it goes to a fixer first.
		open, err := w.s.OpenFeedbackIDs(ctx, sc.OrganizationID, st)
		if err != nil {
			return workflow.Result{}, err
		}
		if len(open) > 0 {
			return w.next(ctx, sc, st, PointReviewed, "fix",
				feedbackOpenLine(feedbackBeforePR, len(open)))
		}
		// Nor past a reviewer's question nobody answered, whoever decides.
		if res, held, err := w.holdForQuestions(ctx, sc, st, "openPullRequest"); held || err != nil {
			return res, err
		}
	}
	// The gate holds at the opening itself: a delivery taken over after the
	// policy chose to open waits for the person's answer like any other, and
	// one handed back after the conductor entered the gate opens only with
	// the person's Open or Draft at the heads it opens.
	if len(st.PullRequestIDs) == 0 && (!st.GateRequired || st.ChoiceGate) {
		// The task's choice before its first pull requests, read now: Open
		// as draft opens them as drafts, a retry of this step that already
		// opened some included. Ask me first holds as a gate the conductor
		// entered does, but never once the attempt has a pull request row.
		choice, opened, err := w.s.PullRequestChoiceAtOpening(ctx, sc.OrganizationID, st.TaskID)
		if unresolved := (ChoiceUnresolved{}); errors.As(err, &unresolved) {
			return w.escalate(ctx, sc, st, ReasonChoiceUnresolved, map[string]any{"error": unresolved.Err.Error()})
		}
		if err != nil {
			return workflow.Result{}, err
		}
		if !opened {
			st.GateRequired, st.ChoiceGate = choice == PullRequestAsk, choice == PullRequestAsk
		}
		// Not the latched Draft: a later opening (another repository's) is not this one.
		st.draftChoice = choice == PullRequestDraft
	}
	if len(st.PullRequestIDs) == 0 && (st.chatty() || st.GateRequired) && !st.gateHeld() {
		if st.chatty() {
			return w.next(ctx, sc, st, PointBeforePR, "openPullRequest", "")
		}
		ok, err := w.gateAuthorized(ctx, sc, st)
		if err != nil {
			return workflow.Result{}, err
		}
		if !ok {
			return w.parkAtGate(ctx, sc, st, true)
		}
		if st.authorizeGate {
			// Opened by the next run of this step, on the authorization
			// its transition records.
			return workflow.Result{Next: "openPullRequest", State: st}, nil
		}
	}
	if st.GateRequired && st.GateAt != nil {
		// The owner's Draft at the hold of the task's Ask me first drafts
		// this opening's pull requests only, as the choice's Open as draft
		// does; the conductor's gate and an adopted branch's latch it.
		if st.ChoiceGate {
			st.draftChoice = st.draftChoice || st.GateAt.Draft && len(st.PullRequestIDs) == 0
		} else {
			st.Draft = st.GateAt.Draft
		}
	}
	if res, diverted, err := w.syncBeforePR(ctx, sc, st); diverted || err != nil {
		return res, err
	}
	prIDs, err := w.s.OpenPullRequests(ctx, sc.OrganizationID, st, w.forges)
	if errors.As(err, new(forge.OwnerAuthorizationError)) {
		return w.awaitOwnerAuthorization(ctx, sc, st, err)
	}
	if err != nil {
		return workflow.Result{}, err
	}
	if len(st.PullRequestIDs) == 0 {
		st.PRIteration = 0
	}
	st.PullRequestIDs = prIDs
	if len(prIDs) > 0 {
		// The hold is over: nothing reads it once a pull request is on record.
		st.Hold = nil
	}
	if len(prIDs) == 0 {
		// Nothing changed in any repository: the work is what the agents
		// published. A person reads it and says when it is done, or gives
		// it feedback, which takes the delivery up again (awaitRead).
		// As waitForPR: words for the Runs a decision started (a Before-PR
		// integration waited past) are not for the fixer a person's later
		// feedback starts. Only here: a checks waiver resumed at awaitRead
		// keeps its note for that fixer, however often the step wakes empty.
		st.PersonSaid = ""
		return awaitRead(st), w.s.SetTaskStatus(ctx, sc.OrganizationID, st, "review", "ready to read")
	}
	// Waiting on people now: the agents are done until someone asks.
	reason := "pull request open"
	if len(prIDs) > 1 {
		reason = fmt.Sprintf("%d pull requests open", len(prIDs))
	}
	if err := w.s.SetTaskStatus(ctx, sc.OrganizationID, st, "review", reason); err != nil {
		return workflow.Result{}, err
	}
	if len(st.PendingConflicts) > 0 {
		return workflow.Result{Next: "awaitPullRequest", State: st}, nil
	}
	if acting {
		// Back from work started while the pull requests waited (a review,
		// the simplifier): whether that was all the gate asked for is
		// weighed now, not at the next sync, which may never come.
		st.reweighNow()
	}
	return waitForPR(st), nil
}

// awaitOwnerAuthorization parks a publication until its frozen owner
// connects GitHub; the branch stays pushed and no retry budget is spent.
// The owner is told once per delivery, owner, state (connect, or
// reconnect) and authorization: a sweep of the step while they still have
// not connected tells nobody again, a Connect that GitHub then refuses asks
// them to reconnect, and each further Connect that GitHub refuses asks them
// again. Their authorization is the latest github.authorized for them that
// this run has seen: consumed by an earlier step, or delivered to this one.
// Each Connect, and a take-over by them, records one. A Connect that lands
// while the step is in flight is not yet seen, so its refusal is never
// credited to it; it can cause at most one extra ask, never a missed one.
func (w *steps) awaitOwnerAuthorization(ctx context.Context, sc workflow.StepContext, st *State, cause error) (workflow.Result, error) {
	var reconnect bool
	if e := (forge.OwnerAuthorizationError{}); errors.As(cause, &e) {
		reconnect = e.Reconnect
	}
	if err := w.s.DB.InOrg(ctx, sc.OrganizationID, func(tx pgx.Tx) error {
		seen := make([]string, len(sc.Signals))
		for i, sig := range sc.Signals {
			seen[i] = sig.ID
		}
		var owner, authorized string
		// The name is a literal, not a parameter, so that the partial index
		// workflow_signals_github_authorized_idx serves generic plans too.
		if err := tx.QueryRow(ctx, `SELECT o.owner, COALESCE((SELECT s.id FROM workflow_signals s
				WHERE s.workflow_run_id = $3 AND s.name = 'github.authorized' AND s.payload->>'personId' = o.owner
					AND (s.consumed_at IS NOT NULL OR s.id = ANY($4))
				ORDER BY s.received_at DESC, s.id DESC LIMIT 1), '')
			FROM (SELECT COALESCE((SELECT owner_person_id FROM pr_publications
				WHERE task_id = $1 AND branch = $2), '') AS owner) o`,
			st.TaskID, st.Branch, sc.WorkflowRunID, seen).Scan(&owner, &authorized); err != nil {
			return err
		}
		wait := &CredentialWait{Reason: ReasonOwnerGitHub, PersonID: owner, Branch: st.Branch, Reconnect: reconnect,
			Key: credentialKey(sc.WorkflowRunID, owner, reconnect, authorized)}
		_, err := ToPersonTx(ctx, tx, ToPerson{Ref: RunRef{Org: sc.OrganizationID}, State: st, Reason: cause.Error(), Why: WhyCredential,
			Credential: wait})
		return err
	}); err != nil {
		return workflow.Result{}, err
	}
	return workflow.Result{Next: "openPullRequest", State: st, AwaitSignals: []string{SignalGitHubAuthorized}}, nil
}

// credentialKey is a credential wait's once-only key: the delivery's
// workflow run (each attempt has its own), the person, whether they are
// asked to connect or to reconnect, and the authorization it follows: the
// id of the latest github.authorized for the person that the run has
// seen, or "none" before any.
func credentialKey(workflowRunID, person string, reconnect bool, authorized string) string {
	state := "connect"
	if reconnect {
		state = "reconnect"
	}
	if authorized == "" {
		authorized = "none"
	}
	return workflowRunID + ":" + person + ":" + state + ":" + authorized
}

// awaitPullRequest wakes a fixer only when there is something to fix: the
// classifier has already decided a change is actionable before it becomes a
// signal, so an approval or a green check never gets here.
func (w *steps) awaitPullRequest(ctx context.Context, sc workflow.StepContext) (workflow.Result, error) {
	st, err := load(sc)
	if err != nil {
		return workflow.Result{}, err
	}
	if st.Source.ReviewOnly() {
		return w.awaitReviewOnly(ctx, sc, st)
	}
	// Every signal of the batch is read before anything is decided: they are
	// consumed together, so one PR merging must not drop feedback on another
	// that arrived with it.
	var actionable []forge.ActionableFeedback
	ended, readiness := prEnded(sc), false
	var stop *forge.Signal // a conflict, or CI stuck: a person's to see to
	// A conflict another stop takes the place of waits its turn.
	stopAt := func(next *forge.Signal) {
		if stop != nil && stop.Kind == "conflict" {
			st.PendingConflicts = append(st.PendingConflicts, *stop)
		}
		stop = next
	}
	for _, sig := range sc.Signals {
		if sig.Name != SignalPRFeedback {
			continue
		}
		var s forge.Signal
		if json.Unmarshal(sig.Payload, &s) != nil {
			continue
		}
		if s.Kind == "actionable" && s.Head != "" {
			// Checks failing on a head the pull request no longer shows
			// (a fix pushed since) are not this head's: the sync of the
			// new head says how its checks went.
			if s.Feedback, err = w.currentHeadFeedback(ctx, sc, st, s); err != nil {
				return workflow.Result{}, err
			}
		}
		switch s.Kind {
		case "terminal":
			ended = true
		case "readiness":
			readiness = true
		case "conflict", "ci_stuck":
			stopAt(&s)
		default:
			actionable = append(actionable, s.Feedback...)
			if s.Conflict {
				stopAt(&forge.Signal{Kind: "conflict", Repo: s.Repo, Number: s.Number})
			}
		}
	}
	if st.ReweighAt != nil && (len(sc.Signals) == 0 || !time.Now().Before(*st.ReweighAt)) {
		// ReweighAt is due: the timer woke the step (no signal), or a
		// signal did after it.
		readiness = true
	}
	if stop == nil && len(st.PendingConflicts) > 0 {
		s := st.PendingConflicts[0]
		st.PendingConflicts = st.PendingConflicts[1:]
		stop = &s
	}
	if ended {
		states, err := w.endStates(ctx, sc, st)
		if err != nil {
			return workflow.Result{}, err
		}
		res, finished, err := w.pullRequestEnded(ctx, sc, st, states)
		// A person's feedback in dude read with the end is not in actionable.
		if err != nil || finished || len(actionable) == 0 && stop == nil && !humanFeedback(sc) {
			return res, err
		}
	}
	// A person's review is a new round: the fixes before it do not count
	// against it. A comment is not: a conversation of one-line requests,
	// each fixed, is the loop the per-round bound is for.
	if slices.ContainsFunc(actionable, forge.ActionableFeedback.IsReview) {
		st.PRIteration = 0
	}
	if stop != nil {
		// Signals wait while the workflow is busy elsewhere (a fix, a
		// person deciding): one that is no longer true — the conflict
		// resolved, CI passed — is not a reason to stop now.
		if still, err := w.stillStuck(ctx, sc, st, stop); err != nil {
			return workflow.Result{}, err
		} else if !still {
			stop = nil
		}
	}
	if stop != nil {
		// Kept for after: a person who resolves the conflict and waits
		// again has the feedback that arrived with it fixed then.
		st.PRFeedback = append(st.PRFeedback, actionable...)
		if stop.Kind == "conflict" {
			start, err := w.prepareIntegration(ctx, sc, st, stop)
			if err != nil {
				return workflow.Result{}, err
			}
			if start {
				// A message, not a mechanism: the conductor, when it
				// decides, chooses how the conflict is resolved.
				i := st.Integration
				return w.next(ctx, sc, st, PointPRFeedback, "prFix", render(prConflictTmpl, struct {
					Repo, Base, BaseHead, Head string
					Number                     int
				}{i.Repo, i.Base, short(i.BaseHead), short(i.Head), i.Number}))
			}
			if st.Integration != nil {
				cause, problem := st.attemptCause(st.Integration)
				return w.integrationFailure(ctx, sc, st, cause, problem)
			}
			gh, err := w.forges.For(ctx, sc.OrganizationID)
			if err != nil {
				return workflow.Result{}, err
			}
			// Nothing to integrate after all: a person's request, or the
			// automatic setting, goes back to waiting rather than escalating.
			if stop.Requested || gh != nil && gh.Settings.WhenBehind == "update" {
				if len(st.PRFeedback) > 0 {
					return workflow.Result{Next: "prFix", State: st}, nil
				}
				return waitForPR(st), nil
			}
		}
		reason := "pull_request_conflict"
		if stop.Kind == "ci_stuck" {
			reason = "ci_stuck"
		}
		return w.escalate(ctx, sc, st, reason, map[string]any{"repo": stop.Repo, "number": stop.Number})
	}
	waitAgain := waitForPR(st)
	if len(actionable) == 0 {
		// A person's feedback in dude: a fix, as pull request feedback is,
		// unless what it signalled is handled already.
		if humanFeedback(sc) {
			open, err := w.s.OpenFeedbackIDs(ctx, sc.OrganizationID, st)
			if err != nil {
				return workflow.Result{}, err
			}
			if len(open) > 0 {
				st.PRFeedback = nil
				return w.next(ctx, sc, st, PointPRFeedback, "prFix", feedbackOpenLine(feedbackOpen, len(open)))
			}
		}
		if readiness {
			states, err := w.s.PullRequestStates(ctx, sc.OrganizationID, st.PullRequestIDs)
			if err != nil {
				return workflow.Result{}, err
			}
			escalation, err := w.weighReadiness(ctx, sc, st, states)
			if err != nil {
				return st.reweighed(waitAgain), err
			}
			if escalation != nil {
				return w.deferredEscalate(ctx, sc, st, escalation)
			}
			return st.reweighed(waitAgain), nil
		}
		return waitAgain, nil
	}
	st.PRFeedback = actionable
	return w.next(ctx, sc, st, PointPRFeedback, "prFix", feedbackLine(actionable))
}

// currentHeadFeedback is s's feedback without its checks when s was read
// at a head its pull request no longer has, as last synced.
func (w *steps) currentHeadFeedback(ctx context.Context, sc workflow.StepContext, st *State, s forge.Signal) ([]forge.ActionableFeedback, error) {
	if !slices.ContainsFunc(s.Feedback, isChecks) {
		return s.Feedback, nil
	}
	states, err := w.s.PullRequestStates(ctx, sc.OrganizationID, st.PullRequestIDs)
	if err != nil {
		return nil, err
	}
	for _, p := range states {
		if p.Repo == s.Repo && p.Number == s.Number && p.HeadSHA != "" && p.HeadSHA != s.Head {
			return slices.DeleteFunc(slices.Clone(s.Feedback), isChecks), nil
		}
	}
	return s.Feedback, nil
}

// isChecks says f is failing checks, not a person's words.
func isChecks(f forge.ActionableFeedback) bool { return f.Source == "checks" || len(f.Checks) > 0 }

// feedbackLine counts pull request feedback by kind, without its words.
func feedbackLine(feedback []forge.ActionableFeedback) string {
	kinds := map[string]int{}
	for _, f := range feedback {
		kind := f.Source
		if len(f.Checks) > 0 {
			kind = failingCheck
		}
		kinds[kind]++
	}
	var parts []string
	for _, k := range slices.Sorted(maps.Keys(kinds)) {
		parts = append(parts, fmt.Sprintf("%d %s", kinds[k], k))
	}
	return render(prFeedbackFactTmpl, struct {
		Count int
		Kinds []string
	}{len(feedback), parts})
}

// stillStuck says whether what a conflict or ci_stuck signal reported is
// still so, as the pull request was last read.
func (w *steps) stillStuck(ctx context.Context, sc workflow.StepContext, st *State, stop *forge.Signal) (bool, error) {
	states, err := w.s.PullRequestStates(ctx, sc.OrganizationID, st.PullRequestIDs)
	if err != nil {
		return false, err
	}
	for _, p := range states {
		if p.Repo != stop.Repo || p.Number != stop.Number || p.State == forge.StateMerged || p.State == forge.StateClosed {
			continue
		}
		if stop.Kind == "ci_stuck" {
			return p.Checks == forge.ChecksPending, nil
		}
		return p.Mergeable == forge.MergeConflicting, nil
	}
	return false, nil
}

// prFix sends the pull requests' feedback to a fixer — kept in state, so
// a fix a person sends back to try again gets the same feedback.
func (w *steps) prFix(ctx context.Context, sc workflow.StepContext) (workflow.Result, error) {
	st, err := load(sc)
	if err != nil {
		return workflow.Result{}, err
	}
	// A plain transition leads here, so pr.ended is not among its signals:
	// closed, the fix would wait below for a writer held until this ends.
	if res, ended, err := w.closedBeforeOpening(ctx, sc, st); ended || err != nil {
		return res, err
	}
	if res, diverted, err := w.reviewFirst(ctx, sc, st); diverted || err != nil {
		return res, err
	}
	gh, err := w.forges.For(ctx, sc.OrganizationID)
	if err != nil {
		return workflow.Result{}, err
	}
	if st.Integration != nil {
		k := key(sc, st, ":prfix:", max(st.PRFixKey, st.PRIteration)+1)
		existing, err := w.s.runByKey(ctx, sc.OrganizationID, st.TaskID, k)
		if err != nil {
			return workflow.Result{}, err
		}
		if existing == "" {
			if err := w.s.DB.InOrg(ctx, sc.OrganizationID, func(tx pgx.Tx) error {
				if _, err := lockAndRefuseWhileMovingTx(ctx, tx, st.TaskID); err != nil {
					return err
				}
				var writer bool
				if err := tx.QueryRow(ctx, `SELECT `+liveWriter, st.TaskID).Scan(&writer); err != nil {
					return err
				}
				if writer {
					return writerWait{workflow.Wait{After: time.Second, Why: "integration waits for the current writer"}}
				}
				return nil
			}); err != nil {
				return workflow.Result{}, err
			}
		}
	}
	total := forge.DefaultSettings().FixRoundsPerPR
	if gh != nil {
		total = gh.Settings.FixRoundsPerPR
	}
	if st.Integration != nil {
		// Bringing the base in is dude's upkeep, not a fix the pull
		// request's people asked for: it spends none of their budget, and
		// is bounded by one Run per head/base pair instead.
		st.PRFixKey = max(st.PRFixKey, st.PRIteration) + 1
	} else if res, exhausted, err := w.chargePRFix(ctx, sc, st, total); err != nil || exhausted {
		return res, err
	}
	if err := w.s.SetTaskStatus(ctx, sc.OrganizationID, st, "running", "addressing pull request feedback"); err != nil {
		return workflow.Result{}, err
	}
	// A new round's first review is of the fix, never of an earlier
	// simplifier.
	st.SimplifyBase, st.FixRange = nil, nil
	k := key(sc, st, ":prfix:", st.PRFixKey)
	existing, err := w.s.runByKey(ctx, sc.OrganizationID, st.TaskID, k)
	if err != nil {
		return workflow.Result{}, err
	}
	if existing == "" && gh != nil {
		// What GitHub has, not what dude last pushed: a person may have
		// pushed since, and a fix from dude's head would fail to
		// fast-forward over theirs — or undo it.
		if err := w.fromPullRequestHeads(ctx, sc, st, gh, true); err != nil {
			return workflow.Result{}, err
		}
	} else if existing != "" {
		// A replay: the fix started from the heads it was created with.
		if st.Heads, _, err = w.s.runBaseRefs(ctx, sc.OrganizationID, existing); err != nil {
			return workflow.Result{}, err
		}
	}
	if st.Integration != nil && existing == "" {
		st.Integration.Head = st.Heads[st.Integration.Repo]
		st.Integration.Published = false
	}
	d := directed(st, PhaseFix)
	// An integration's fix is checked by its own loop.
	if st.Pipeline = d.pipeline(); st.Integration != nil {
		st.Pipeline = nil
	}
	// An integration fixer is given its brief alone: the pull request
	// comments stay in st.PRFeedback and the people's items stay open, for
	// the fix openPullRequest starts once the integration is reviewed.
	prFeedback := st.PRFeedback
	var feedback []string
	if st.Integration != nil {
		prFeedback = []forge.ActionableFeedback{{Repo: st.Integration.Repo, Source: "integration", Body: st.Integration.brief()}}
	} else if feedback, err = w.s.OpenFeedbackIDs(ctx, sc.OrganizationID, st); err != nil {
		return workflow.Result{}, err
	}
	cont, err := w.goesOn(ctx, sc, st, PhaseFix)("")
	if err != nil {
		return workflow.Result{}, err
	}
	runID, err := w.phase(ctx, sc, st, PhaseFix, k, func(p *PhaseRun) {
		p.PRFeedback, p.FeedbackItemIDs, p.CountAttempts = prFeedback, feedback, st.Integration == nil
		p.Continue = cont
		d.apply(p)
	})
	if err != nil {
		return workflow.Result{}, err
	}
	if st.Pipeline != nil {
		st.Pipeline.Fix = runID
	}
	if st.Integration != nil {
		st.Integration.RunID = runID
		if st.IntegrationPairs == nil {
			st.IntegrationPairs = map[string]string{}
		}
		st.IntegrationPairs[st.Integration.pair()] = runID
		if err := w.integrationEvent(ctx, sc, st, "integration-started", nil); err != nil {
			return workflow.Result{}, err
		}
	}
	st.PersonSaid = ""
	return park("awaitPRFix", st, []string{runID}), nil
}

// writerKey is the creation key of the Run a review-loop writer step
// (implementRun, fix, simplify) creates for phase.
func writerKey(sc workflow.StepContext, st *State, phase string) string {
	// Read, not spent: the step spends its direction once (directed).
	d := st.Directed
	if d != nil && d.Phase != "" && d.Phase != phase {
		d = nil
	}
	switch phase {
	case PhaseImplement:
		if d != nil {
			return conductorKey(sc, st, d, ":implement")
		}
		return key(sc, st, ":implement")
	case PhaseSimplify:
		again := ""
		if st.SimplifyRetried {
			// The retry of a failed simplifier is a Run of its own.
			again = ":again"
		}
		if d != nil {
			return conductorKey(sc, st, d, ":simplify"+again)
		}
		return testRoundKey(sc, st, ":simplify"+again)
	case PhaseFix:
		switch {
		case d != nil:
			return conductorKey(sc, st, d, ":fix:", st.Iteration)
		case len(st.TestFindingIDs) > 0:
			return key(sc, st, ":fix:", st.Iteration, ":test:", st.TestFixRounds)
		case st.Integration != nil:
			return key(sc, st, ":integration:", st.Integration.RunID, ":fix:", st.Iteration)
		}
		return key(sc, st, ":fix:", st.Iteration)
	}
	if d != nil {
		return conductorKey(sc, st, d)
	}
	return key(sc, st)
}

// writerHeads recovers this step's persisted writer before live PR routing:
// the writer publishes to the task branch, an open pull request's too. A
// replay starts from its Run's heads; a new one at the pull request wait
// from GitHub's (a person may have pushed).
func (w *steps) writerHeads(ctx context.Context, sc workflow.StepContext, st *State, phase string) error {
	existing, err := w.s.runByKey(ctx, sc.OrganizationID, st.TaskID, writerKey(sc, st, phase))
	if err != nil || existing != "" {
		if err == nil {
			st.Heads, _, err = w.s.runBaseRefs(ctx, sc.OrganizationID, existing)
		}
		return err
	}
	if st.ActingOnPR {
		return w.refreshPRWaitHeads(ctx, sc, st)
	}
	// A loop writer while a pull request is open publishes to it: from
	// GitHub's head (a person may have pushed since the round's review), or
	// its push is no fast-forward.
	var open bool
	if err := w.s.DB.InOrg(ctx, sc.OrganizationID, func(tx pgx.Tx) (err error) {
		open, err = PullRequestOpenOnTx(ctx, tx, st.TaskID, st.taskBranch(st.TaskID))
		return err
	}); err != nil || !open || w.forges == nil {
		return err
	}
	gh, err := w.forges.For(ctx, sc.OrganizationID)
	if err != nil || gh == nil {
		return err
	}
	return w.fromPullRequestHeads(ctx, sc, st, gh, false)
}

// chargePRFix counts a fix against this round's budget, and refuses it
// when the round's is spent or a pull request it addresses has had its
// organization's fix rounds already; the escalation, and true, then. The
// pull requests' budget is spent only by a fix that lands with commits
// (chargeLandedPRFix).
func (w *steps) chargePRFix(ctx context.Context, sc workflow.StepContext, st *State, total int) (workflow.Result, bool, error) {
	roundSpent := st.RoundFixesSpent()
	st.PRIteration++
	// A workflow from before rounds counted its fixes in PRIteration only.
	st.PRFixKey = max(st.PRFixKey, st.PRIteration-1) + 1
	st.PRFixCharged = &PRFixCharge{Round: st.PRFixKey, Pending: true}
	repos := feedbackRepos(st.PRFeedback)
	if len(repos) == 0 {
		// A fix the conductor started while the pull requests waited, or
		// one for people's feedback in dude: refused if any still open is
		// at its budget.
		var err error
		if repos, err = w.openPRRepos(ctx, sc, st); err != nil {
			return workflow.Result{}, false, err
		}
	}
	var spent []string // pull requests at the organization's budget
	for _, repo := range repos {
		if st.PullRequestFixesSpent(repo, total) {
			spent = append(spent, repo)
		}
	}
	if roundSpent || len(spent) > 0 {
		res, err := w.escalate(ctx, sc, st, "pr_loop_exhausted", map[string]any{"iterations": st.PRIteration,
			"perRound": st.RoundFixLimit(), "total": st.PullRequestFixLimit(total), "spent": db.NonNil(spent)})
		return res, true, err
	}
	return workflow.Result{}, false, nil
}

// currentPRFixCharge recognises rounds that spent their budget at start.
func (st *State) currentPRFixCharge() *PRFixCharge {
	switch {
	case st.PRFixCharged == nil:
		// A nil marker is the old format: that round spent its budget when it started.
		st.PRFixCharged = &PRFixCharge{Round: st.PRFixKey, Repos: feedbackRepos(st.PRFeedback)}
	case st.PRFixCharged.Round != st.PRFixKey:
		// A marker from an earlier round is not evidence that this round spent
		// anything. It is the intermediate format's next round: charge it when
		// commits land, without losing the earlier charge on retry.
		st.PRFixCharged = &PRFixCharge{Round: st.PRFixKey, Pending: true}
	}
	return st.PRFixCharged
}

// chargeLandedPRFix spends the round's fix once against each open PR it changed.
func (w *steps) chargeLandedPRFix(ctx context.Context, sc workflow.StepContext, st *State, changed map[string]string) error {
	if !st.currentPRFixCharge().Pending {
		return nil
	}
	open, err := w.openPRRepos(ctx, sc, st)
	if err != nil {
		return err
	}
	charge := &PRFixCharge{Round: st.PRFixKey, Repos: []string{}}
	for _, repo := range open {
		if _, ok := changed[repo]; !ok {
			continue
		}
		if st.PRFixes == nil {
			st.PRFixes = map[string]int{}
		}
		st.PRFixes[repo]++
		charge.Repos = append(charge.Repos, repo)
	}
	st.PRFixCharged = charge
	return nil
}

// openPRRepos names the repositories of the task's pull requests still open.
func (w *steps) openPRRepos(ctx context.Context, sc workflow.StepContext, st *State) ([]string, error) {
	states, err := w.s.PullRequestStates(ctx, sc.OrganizationID, st.PullRequestIDs)
	if err != nil {
		return nil, err
	}
	var repos []string
	for _, p := range states {
		if p.State != forge.StateMerged && p.State != forge.StateClosed && !slices.Contains(repos, p.Repo) {
			repos = append(repos, p.Repo)
		}
	}
	return repos, nil
}

// prsCoverTheWork says whether one of the task's pull requests is open and
// OpenPullRequests would open no new one (reposToOpen).
func (w *steps) prsCoverTheWork(ctx context.Context, sc workflow.StepContext, st *State) (bool, error) {
	if len(st.PullRequestIDs) == 0 {
		return false, nil
	}
	open, err := w.openPRRepos(ctx, sc, st)
	if err != nil || len(open) == 0 {
		return false, err
	}
	var todo []Repository
	err = w.s.DB.InOrg(ctx, sc.OrganizationID, func(tx pgx.Tx) error {
		var err error
		if todo, _, _, err = reposToOpen(ctx, tx, st); err != nil {
			return err
		}
		todo, _, err = waitedPastRepos(ctx, tx, st, todo)
		return err
	})
	return err == nil && len(todo) == 0, err
}

// feedbackRepos names the pull requests (by repository) feedback is on.
func feedbackRepos(feedback []forge.ActionableFeedback) []string {
	var out []string
	for _, f := range feedback {
		if !slices.Contains(out, f.Repo) {
			out = append(out, f.Repo)
		}
	}
	return out
}

// refreshPRWaitHeads starts a review or test the conductor asked for while
// the pull requests waited from GitHub's heads: a person may have pushed.
func (w *steps) refreshPRWaitHeads(ctx context.Context, sc workflow.StepContext, st *State) error {
	if !st.ActingOnPR {
		return nil
	}
	gh, err := w.forges.For(ctx, sc.OrganizationID)
	if err != nil || gh == nil {
		return err
	}
	return w.fromPullRequestHeads(ctx, sc, st, gh, false)
}

// fromPullRequestHeads starts the fix from each open pull request's head
// as GitHub has it, and gives failing checks failure-focused log excerpts.
//
// tails: this step creates a fix Run, so a check read in an earlier step
// has its longer excerpt read again (Full is never stored in feedback JSON).
// Without it a check with an excerpt is left as it is.
func (w *steps) fromPullRequestHeads(ctx context.Context, sc workflow.StepContext, st *State, gh *forge.GitHub, tails bool) error {
	states, err := w.s.PullRequestStates(ctx, sc.OrganizationID, st.PullRequestIDs)
	if err != nil {
		return err
	}
	slugs := map[string]string{}
	for _, p := range states {
		if p.Slug == "" || p.State == forge.StateMerged || p.State == forge.StateClosed {
			continue
		}
		slugs[p.Repo] = p.Slug
		head, err := gh.Head(ctx, p.Slug, p.Number)
		if err != nil {
			return err
		}
		if head != "" && head != st.Heads[p.Repo] {
			if st.Heads == nil {
				st.Heads = map[string]string{}
			}
			st.Heads[p.Repo] = head
			// A head dude did not publish (a person's push, GitHub's
			// Update branch merging the base in) is unknown to the loop:
			// a range from the heads a round reviewed, or a retried
			// reviewer's round is reviewing, would carry the base's
			// commits as the round's change. The whole branch instead.
			// A reviewing round's heads mark it unknown (""), not
			// absent: emptied, they would be stored as none, and the
			// round would take the moved heads as the ones it reviewed.
			delete(st.RoundHeads, p.Repo)
			if st.ReviewingHeads != nil {
				st.ReviewingHeads[p.Repo] = ""
			}
		}
	}
	files := 0
	for i, f := range st.PRFeedback {
		for j, c := range f.Checks {
			if slugs[f.Repo] == "" || !readsCheck(c, tails, files) {
				continue
			}
			// A failed read never fails the step: the check goes to the
			// fixer with what was read and why the rest was not.
			read, err := gh.CheckOutput(ctx, slugs[f.Repo], c.RunID, CheckLogFileMax)
			if err != nil {
				// Never err's text: a failed download hop's *url.Error holds
				// GitHub's signed blob URL, a bearer credential.
				status := 0
				if fe := (*forge.Error)(nil); errors.As(err, &fe) {
					status = fe.Status
				}
				slog.Warn("reading a failing check's log failed; the fixer is told why", "check", c.RunID, "repo", slugs[f.Repo],
					"task", st.TaskID, "reason", read.Unread, "status", status, "transient", forge.Transient(err))
			}
			check := &st.PRFeedback[i].Checks[j]
			if check.Log == "" {
				check.Log, check.Unread = read.Cut(checkLogLimit), read.Unread
			} else if read.Tail == "" {
				// The excerpt survives from an earlier step; say why the
				// longer excerpt could not be had now.
				check.Unread = read.Unread
			}
			// The fix Run's init writes the longer excerpt into its workspace
			// (phases' checkLogsInit), for the first CheckLogFiles checks.
			if read.Tail != "" && files < CheckLogFiles {
				// Keep omission boundaries when recutting the selected job log.
				check.Full = LogEnd(forge.CleanLog(read.Tail), CheckLogFileMax)
				files++
			}
		}
	}
	return nil
}

// readsCheck says whether a failing check is read from GitHub now. Full is
// never stored (json:"-"), so a check read in an earlier step has its
// excerpt but not its longer log selection: a step creating a fix Run (tails) reads it
// again, for the first CheckLogFiles checks only. A step that creates no
// fix Run leaves a check with an excerpt alone. A check with an excerpt
// whose log was unreadable is not asked for again; one with neither is.
func readsCheck(c forge.FailingCheck, tails bool, files int) bool {
	if c.RunID == 0 || c.Full != "" {
		return false
	}
	if c.Log == "" {
		return true
	}
	return tails && c.Unread == "" && files < CheckLogFiles
}

// checkLogLimit: how much of a failing check's output a fixer's prompt
// quotes. CheckLogFiles checks' longer failure-focused excerpts, at most
// CheckLogFileMax bytes each including omission markers, go into workspace files.
const (
	checkLogLimit   = 4000
	CheckLogFiles   = 4
	CheckLogFileMax = 64 << 10
)

// CheckLogsOf is runs.check_logs for feedback: each check's Full by its
// check run id (decimal), as WithCheckLogs puts them back.
func CheckLogsOf(feedback []forge.ActionableFeedback) map[string]string {
	out := map[string]string{}
	for _, f := range feedback {
		for _, c := range f.Checks {
			if c.Full != "" && c.RunID != 0 {
				out[strconv.FormatInt(c.RunID, 10)] = c.Full
			}
		}
	}
	return out
}

// WithCheckLogs is a copy of feedback whose checks have their Full from
// logs (CheckLogsOf); feedback is not changed.
func WithCheckLogs(feedback []forge.ActionableFeedback, logs map[string]string) []forge.ActionableFeedback {
	out := slices.Clone(feedback)
	for i := range out {
		out[i].Checks = slices.Clone(out[i].Checks)
		for j := range out[i].Checks {
			if full, ok := logs[strconv.FormatInt(out[i].Checks[j].RunID, 10)]; ok {
				out[i].Checks[j].Full = full
			}
		}
	}
	return out
}

// LogEnd keeps a failure-focused excerpt of s in at most limit bytes, including
// omission markers. It shares Forge's selection policy without adding redaction.
func LogEnd(s string, limit int) string {
	return forge.FailureExcerpt(s, limit)
}

func (w *steps) awaitPRFix(ctx context.Context, sc workflow.StepContext) (workflow.Result, error) {
	st, err := load(sc)
	if err != nil {
		return workflow.Result{}, err
	}
	if pending := settle(st, sc); len(pending) > 0 {
		return park("awaitPRFix", st, pending), nil
	}
	// Closed, maybe for a moment: its answers are neither withheld nor its
	// fix dropped before that is known.
	if res, ended, err := w.closedBeforeOpening(ctx, sc, st); ended || err != nil {
		return res, err
	}
	// The fixer has ended: what it answered on the pull request is posted
	// now if its fix is there, and withheld if not. Before anything
	// else of this step, so that a pull request that ended, or a fixer that
	// failed after publishing, still has its answers settled.
	if err := w.fixerAnswers(ctx, sc, st); err != nil {
		return workflow.Result{}, err
	}
	// No pull request left open for the fix to reach, signalled or not: it
	// is dropped, and nothing is opened for it (endedBeforeOpening).
	if res, ended, err := w.endedBeforeOpening(ctx, sc, st); ended || err != nil {
		return res, err
	}
	runID := st.PendingRunIDs[0]
	out, err := w.s.PhaseOutcome(ctx, sc.OrganizationID, runID)
	if err != nil {
		return workflow.Result{}, err
	}
	if !out.Succeeded {
		if st.Integration != nil {
			return w.integrationFailure(ctx, sc, st, causeRunFailed, out.Error)
		}
		return w.escalate(ctx, sc, st, "pr_fix_failed", map[string]any{"runId": runID, "error": out.Error})
	}
	if st.Integration != nil {
		st.PendingRunIDs, st.Heads, st.ChangedPaths = nil, out.advance(st.Heads), withPaths(st.ChangedPaths, out.ChangedPaths)
		// Nothing published to the conflicting repository is no merge: its
		// review would judge the head that conflicts.
		if _, merged := out.Heads[st.Integration.Repo]; !merged {
			return w.integrationFailure(ctx, sc, st, causeNoMerge, reasonNoMerge)
		}
		st.HeadRunID = runID
		st.Integration.Published = true
		st.Integration.MergeSHA = st.Heads[st.Integration.Repo]
		st.Iteration = 0
		st.newLoop()
		st.ActingOnPR = true
		return workflow.Result{Next: "review", State: st}, nil
	}
	from := maps.Clone(st.Heads)
	st.HeadRunID, st.PendingRunIDs, st.Heads = runID, nil, out.advance(st.Heads)
	st.ActingOnPR = false
	if len(out.Heads) > 0 {
		// The round's fix has commits: it spends the pull requests' budget,
		// whatever its review then finds.
		if err := w.chargeLandedPRFix(ctx, sc, st, out.Heads); err != nil {
			return workflow.Result{}, err
		}
	}
	if len(out.Heads) > 0 {
		// On the pull request now: reviewed over its own push, in a loop
		// of its own whose fixes push there too (fixLoop), bounded by
		// maxPrFixReviewIterations. What the pull requests said about the
		// test is stale until that loop is done (prFixDone).
		if bases := out.fixBases(from); len(bases) > 0 {
			st.FixRange = bases
			st.ChangedPaths, st.Iteration, st.TestFixRounds, st.TestFindingIDs = out.ChangedPaths, 0, 0, nil
			st.newLoop()
			w.s.RefreshVerification(ctx, sc.OrganizationID, st, w.forges)
			// The conductor's queued review replaces the round's reviewers.
			if res, ok, err := w.pipelineGoesOn(ctx, sc, st, PhaseFix, runID, out, "review"); ok || err != nil {
				return res, err
			}
			return workflow.Result{Next: "review", State: st}, nil
		}
	}
	if p := st.Pipeline; p != nil {
		// Nothing reached the pull request: the queued review has nothing of its own to review. The conductor is
		// told at once, if the fix committed nothing, and the delivery goes
		// on as it would have.
		st.Pipeline = nil
		if len(out.Heads) == 0 {
			if err := w.s.DB.InOrg(ctx, sc.OrganizationID, func(tx pgx.Tx) error {
				_, err := RecordWakeTx(ctx, tx, sc.OrganizationID, st.TaskID, WakeRound, "pipeline:"+runID,
					out.line(runID, "fix")+" "+pipelineStopped(p, pipelineNothing, out, false))
				return err
			}); err != nil {
				return workflow.Result{}, err
			}
		}
	}
	// Nothing changed: nothing to check, nothing to move. The fixer's
	// answers were posted at this step's start: not again.
	return w.movedOnPR(ctx, sc, st, out.Heads, false, true)
}

// ReasonPullRequestMoved: a pull request's branch moved while a fix for
// it was checked on the deleted candidate branch. Legacy: no step raises
// it, but an escalation stored with it still offers its actions
// (Escalation.Actions) and decide still carries them out.
const ReasonPullRequestMoved = "pull_request_moved"

// forgeWait is err as a workflow.Wait when GitHub may answer later
// (rate-limited, down, unreachable): the step runs again after GitHub's
// Retry-After, at least forgeWaitMin, its attempt not counted.
func forgeWait(err error) error {
	if !forge.Transient(err) {
		return err
	}
	return workflow.Wait{After: max(forge.RetryAfter(err), forgeWaitMin), Why: err.Error()}
}

const forgeWaitMin = 5 * time.Second

// movedOnPR is what follows a fix reaching the pull requests (heads, by
// repository, those it moved): reviewers asked again, a pull request
// opened for a repository newly changed, the bodies' review and
// verification brought up to the commit they show, and back to waiting.
// promoted says the heads reached the pull requests checked (a direct
// fix's narrow loop done), so their bodies are refreshed in a step of its
// own. answered says the step posted the fixers' held answers already
// (awaitPRFix, first thing): they are not looked for twice in one step.
func (w *steps) movedOnPR(ctx context.Context, sc workflow.StepContext, st *State, heads map[string]string, promoted, answered bool) (workflow.Result, error) {
	// A fixer's answers not posted yet (a retry, or a fix whose loop just
	// ended): settled as awaitPRFix does.
	if !answered {
		if err := w.fixerAnswers(ctx, sc, st); err != nil {
			return workflow.Result{}, err
		}
	}
	if st.Integration == nil {
		// An integration's comments are the fix's after it (openPullRequest).
		st.PRFeedback = nil
	}
	if len(heads) > 0 && !promoted {
		// The adopted pull request's verdict comment, stale past a fix
		// pushed unchecked. A checked one's is refreshPromoted's.
		w.s.CommentVerdict(ctx, sc.OrganizationID, st, w.forges)
	}
	// Who reviewed an open pull request's older head is asked to look at
	// the fix. Before opening any new pull request, so that nothing that
	// opening parks on leaves the open ones unasked; a replay of this step
	// asks nobody twice (RerequestReviews).
	var gh *forge.GitHub
	if len(heads) > 0 {
		var err error
		if gh, err = w.forges.For(ctx, sc.OrganizationID); err != nil {
			return workflow.Result{}, err
		}
		if err := w.s.RerequestReviews(ctx, sc.OrganizationID, st, gh, heads); err != nil {
			return workflow.Result{}, err
		}
	}
	// The fix may have changed a repository no pull request is open for
	// yet: that one gets its own, alongside the others.
	prIDs, err := w.s.OpenPullRequests(ctx, sc.OrganizationID, st, w.forges)
	if errors.As(err, new(forge.OwnerAuthorizationError)) {
		return w.awaitOwnerAuthorization(ctx, sc, st, err)
	}
	if err != nil {
		return workflow.Result{}, err
	}
	st.PullRequestIDs = prIDs
	// The fast-forward updated the PRs; they are back with the reviewers.
	if err := w.s.SetTaskStatus(ctx, sc.OrganizationID, st, "review", "pull request updated"); err != nil {
		return workflow.Result{}, err
	}
	if promoted {
		// What they say about review and test is about the commit they
		// show now: in a step of its own, so that retrying it never moves
		// a branch or records the move again.
		repos, err := w.promotedRefreshRepos(ctx, sc, st, heads)
		if err != nil {
			return workflow.Result{}, err
		}
		st.PromotedRefresh = &PromotedRefresh{Repos: repos}
		return workflow.Result{Next: "refreshPromoted", State: st}, nil
	}
	return w.prFixLanded(ctx, sc, st)
}

// prFixDone ends a direct pull request fix's round once its narrow loop
// is clear (or a person accepted it): what movedOnPR does once a fix is
// on the pull requests — reviewers asked again, a pull request opened
// for a repository newly changed, back to waiting — with the bodies'
// review and verification brought up to the heads they show.
func (w *steps) prFixDone(ctx context.Context, sc workflow.StepContext) (workflow.Result, error) {
	st, err := load(sc)
	if err != nil {
		return workflow.Result{}, err
	}
	if res, ended, err := w.closedBeforeOpening(ctx, sc, st); ended || err != nil {
		return res, err
	}
	heads := map[string]string{}
	for repo := range st.FixRange {
		if h := st.Heads[repo]; h != "" {
			heads[repo] = h
		}
	}
	// The simplifier's diff of this round, if any, is reviewed: its range
	// is not a later round's.
	st.FixRange, st.SimplifyBase = nil, nil
	// The bodies' review and verification are brought up to these heads
	// as a promotion's are (refreshPromoted, retried), then prFixLanded.
	return w.movedOnPR(ctx, sc, st, heads, len(heads) > 0, false)
}

// prFixLanded goes on from a pull request fix that reached the pull
// requests, or changed nothing: what happened to them while the fix ran
// was signalled to a step not listening for it (one may have been merged
// or closed, or be approved with green checks already), weighed now
// rather than waited for.
func (w *steps) prFixLanded(ctx context.Context, sc workflow.StepContext, st *State) (workflow.Result, error) {
	if st.Integration != nil {
		// A promoted integration: whether the pull request merges now is
		// read only once it shows the merge (openPullRequest).
		return workflow.Result{Next: "openPullRequest", State: st}, nil
	}
	states, err := w.endStates(ctx, sc, st)
	if err != nil {
		return workflow.Result{}, err
	}
	res, finished, err := w.pullRequestEnded(ctx, sc, st, states)
	if err != nil || finished {
		return res, err
	}
	// People's feedback the fix left unanswered is open again, and no
	// signal will come for it: another fix, within MaxPRFixIterations.
	if fix, started, err := w.fixOpenFeedback(ctx, sc, st, feedbackAfterFix); err != nil || started {
		return fix, err
	}
	return res, nil
}

// fixOpenFeedback starts a pull request fix when people's feedback items
// are open (started), with when's feedbackOpenLine as its reason.
func (w *steps) fixOpenFeedback(ctx context.Context, sc workflow.StepContext, st *State, when string) (res workflow.Result, started bool, err error) {
	open, err := w.s.OpenFeedbackIDs(ctx, sc.OrganizationID, st)
	if err != nil || len(open) == 0 {
		return workflow.Result{}, false, err
	}
	res, err = w.next(ctx, sc, st, PointPRFeedback, "prFix", feedbackOpenLine(when, len(open)))
	return res, true, err
}

// nothingToAdd follows the implementer's outcome when the work it continues
// is reviewed as it is.
var nothingToAdd = render(mustTemplate("wakes/facts/nothing-to-add"), nil)

// When people's feedback items are open, for feedbackOpenLine.
const (
	feedbackOpen             = "open"
	feedbackAfterFix         = "after-fix"
	feedbackAfterIntegration = "after-integration"
	feedbackBeforePR         = "before-pr"
	feedbackReadyToRead      = "ready-to-read"
)

// feedbackOpenLine is the conductor's fact on n of people's feedback items
// open, when.
func feedbackOpenLine(when string, n int) string {
	return render(feedbackOpenTmpl, struct {
		When string
		N    int
	}{when, n})
}

// promotedRefreshRepos are the repositories a full promotion refreshes:
// every open pull request's, since Review and Verification are task-level
// and the promoted verdict covers every head; an adopted one's verdict
// comment, only the moved ones. Listed explicitly, never nil for "all".
func (w *steps) promotedRefreshRepos(ctx context.Context, sc workflow.StepContext, st *State, heads map[string]string) ([]string, error) {
	if st.adoptedPR() {
		return slices.Sorted(maps.Keys(heads)), nil
	}
	states, err := w.s.PullRequestStates(ctx, sc.OrganizationID, st.PullRequestIDs)
	if err != nil {
		return nil, err
	}
	repos := []string{}
	for _, p := range states {
		if (p.State == forge.StateOpen || p.State == forge.StateDraft) && !slices.Contains(repos, p.Repo) {
			repos = append(repos, p.Repo)
		}
	}
	slices.Sort(repos)
	return repos, nil
}

// refreshPromoted refreshes, after a promotion, the pull requests (or the
// adopted one's verdict comment) of the repositories st.PromotedRefresh
// still names. Those that failed are tried again after GitHub's
// Retry-After, at least forgeWaitMin, up to promotedRefreshRetries times;
// the last failure is recorded and the delivery goes on as movedOnPR
// does. The settled refresh is committed before pullRequestEnded runs, so
// that step failing never replays an attempt already counted.
func (w *steps) refreshPromoted(ctx context.Context, sc workflow.StepContext) (workflow.Result, error) {
	st, err := load(sc)
	if err != nil {
		return workflow.Result{}, err
	}
	if pr := st.PromotedRefresh; pr != nil {
		if len(pr.Repos) > 0 {
			pr.Tries++
			last := pr.Tries > promotedRefreshRetries
			failed, after := w.s.refreshPromoted(ctx, sc.OrganizationID, st, w.forges, pr.Repos, last)
			if len(failed) > 0 && !last {
				pr.Repos = failed
				return workflow.Result{Next: "refreshPromoted", State: st, SleepUntil: time.Now().Add(max(after, forgeWaitMin))}, nil
			}
			pr.Repos = nil
			return workflow.Result{Next: "refreshPromoted", State: st}, nil
		}
		st.PromotedRefresh = nil
	}
	return w.prFixLanded(ctx, sc, st)
}

// promoteCandidate is the deleted step's body: steps.legacy converts
// every row at it (stopMidPromotionTx) before any body runs.
func promoteCandidate(context.Context, workflow.StepContext) (workflow.Result, error) {
	return workflow.Result{}, errors.New("promoteCandidate: the deleted step ran without its entry's conversion")
}

// pullRequestEnded: one of the task's pull requests was merged or
// closed. The task is done when every one is merged. One closed without
// merging is someone deciding not to take that part: with nothing else open
// that ends the task (aborted); with siblings still open it is a
// decision for a person, not something to guess.
//
// finished says the task has left the pull request loop (done,
// aborted, or waiting on a person); otherwise the others are still open.
// states are endStates': a close still in its grace never gets here.
func (w *steps) pullRequestEnded(ctx context.Context, sc workflow.StepContext, st *State, states []PullRequestState) (workflow.Result, bool, error) {
	if st.chatty() {
		// The conductor hears each one end once, however often this runs.
		// A quiet one has nothing to close out, and is not resumed for it.
		if err := w.s.DB.InOrg(ctx, sc.OrganizationID, func(tx pgx.Tx) error {
			for _, p := range states {
				if err := CloseOutTx(ctx, tx, sc.OrganizationID, st.TaskID, p.Repo, p.Number, p.State); err != nil {
					return err
				}
			}
			return nil
		}); err != nil {
			return workflow.Result{}, true, err
		}
	}
	// None open: no later step posts the fixers' held answers, so they
	// are withheld now, each for its own pull request's end.
	if err := w.settleHeldOnEnd(ctx, sc.OrganizationID, st.TaskID, states); err != nil {
		return workflow.Result{}, true, err
	}
	c := countStates(states)
	if st.Source.ReviewOnly() && c.open == 0 && len(states) > 0 {
		// The review did its job either way: merged or closed, done.
		why := "pull request closed"
		if c.merged > 0 {
			why = "pull request merged"
		}
		return workflow.Result{}, true, w.s.SetTaskStatus(ctx, sc.OrganizationID, st, "done", why)
	}
	// A close the person already chose to wait past is not asked about
	// again, however often this runs: only one beyond those is.
	grown := st.closedBeyondWait(states)
	waitAgain := waitForPR(st)
	switch {
	case len(states) == 0:
		return workflow.Result{}, true, fmt.Errorf("no pull requests recorded for %s", st.TaskID)
	case !grown && c.open > 0:
		// The rest are still open: what is merged is taken, so whether the
		// task is ready depends on those.
		escalation, err := w.weighReadiness(ctx, sc, st, states)
		if err != nil {
			return st.reweighed(waitAgain), false, err
		}
		if escalation != nil {
			res, err := w.deferredEscalate(ctx, sc, st, escalation)
			return res, true, err
		}
		return st.reweighed(waitAgain), false, nil
	case !grown && c.merged > 0:
		return workflow.Result{}, true, w.s.SetTaskStatus(ctx, sc.OrganizationID, st, "done", "pull requests merged")
	case c.open == 0 && c.merged == 0:
		// Closed without merging is someone deciding not to take the
		// change: an abort of the task, not a failure of it.
		return workflow.Result{}, true, w.s.SetTaskStatus(ctx, sc.OrganizationID, st, "aborted", "pull request closed without merging")
	}
	// Part taken, part refused, or part still open: a person decides.
	res, err := w.escalate(ctx, sc, st, "pull_request_closed", map[string]any{"merged": c.merged, "closed": c.closed, "open": c.open})
	return res, true, err
}

// readyGateRetry is how soon a ready gate GitHub did not answer is read
// again.
const readyGateRetry = 30 * time.Second

// mergeableRetry is how soon a ready gate is read again while GitHub works
// out whether the pull request merges: seconds, as a rule.
const mergeableRetry = 10 * time.Second

// graceMargin is how long after the CI grace ends the gate is read again:
// past it, not on its edge.
const graceMargin = 5 * time.Second

// weighReadiness moves the task to ready to merge when the ready gate
// (ReadyGate) passes for every pull request still open, and back to
// review when one no longer does. The gate asks no approval beyond what
// GitHub's branch protection asks. The factory never merges: ready to
// merge is what a person is told, and merging is theirs.
//
// From the same read it keeps the conductor's deferred checks
// (deferredDue): escalation is the detail of a checks_unverified
// escalation for a person to raise (deferredEscalation), nil for none.
func (w *steps) weighReadiness(ctx context.Context, sc workflow.StepContext, st *State, states []PullRequestState) (escalation map[string]any, err error) {
	var open []string
	for _, s := range states {
		if s.State == forge.StateMerged || s.State == forge.StateClosed {
			continue
		}
		open = append(open, s.ID)
	}
	var gates []PRGate
	var deferred *deferredState
	if len(open) > 0 {
		var gh *forge.GitHub
		if w.forges != nil {
			var err error
			if gh, err = w.forges.For(ctx, sc.OrganizationID); err != nil {
				return nil, err
			}
		}
		if gates, deferred, err = w.s.readyGate(ctx, sc.OrganizationID, gh, st.TaskID, open); err != nil {
			return nil, err
		}
	}
	ready := len(gates) > 0
	unknown := false
	var grace time.Duration // the longest grace left of a gate held by it alone
	for _, g := range gates {
		if g.Err != nil {
			// GitHub did not answer: not a judgement either way. The
			// status stays as it was, and the gate is read again soon —
			// after GitHub's Retry-After when it gave one — the step's
			// attempts not spent on GitHub's outage.
			return nil, workflow.Wait{After: max(forge.RetryAfter(g.Err), readyGateRetry),
				Why: "the ready gate could not read GitHub: " + g.Err.Error()}
		}
		ready = ready && g.Ready
		// Held by nothing a sync sees move, no sync would weigh readiness
		// again: the workflow reads the gate again itself.
		switch {
		case !onlyUnknownOrGrace(g):
		case g.MergeableUnknown:
			// Unknown mergeability is no reading at all: the syncer keeps
			// its last reading in its place, so the clean that follows
			// is no move. Read again soon; that reading, mergeability
			// known, arms the grace's own timer.
			unknown = true
		default:
			// Checks pending only for the CI grace: its end is no move
			// the syncer sees (a filtered workflow that never reports,
			// Actions reporting green after an external status before
			// any sync saw it run).
			grace = max(grace, g.GraceLeft)
		}
	}
	// Kept for the conductor's pull_requests, which serves it while the
	// head it was judged at is the one recorded.
	heads, due := deferredDue(gates)
	if err := w.s.DB.InOrg(ctx, sc.OrganizationID, func(tx pgx.Tx) error {
		if deferred != nil && due {
			asked, err := askDeferredTx(ctx, tx, sc.OrganizationID, st.TaskID, heads, deferred)
			if err != nil {
				return err
			}
			if asked {
				// The item says the conductor is asked now.
				setItem(gates, deferredItem(deferred, headsID(heads)))
			}
		}
		return StoreGatesTx(ctx, tx, gates, time.Now())
	}); err != nil {
		return nil, err
	}
	if deferred != nil && st.Escalation == nil {
		escalation = deferredEscalation(deferred, headsID(heads), due)
	}
	if unknown {
		return escalation, workflow.Wait{After: mergeableRetry, Why: "GitHub has not worked out whether the pull request merges yet"}
	}
	// Read again once the grace is over (waitForPR's timer), not held to
	// it as a Wait would: a signal meanwhile is acted on at once. So too
	// at a second checks ask's deadline, unanswered: no sync sees it pass.
	st.ReweighAt = nil
	if grace > 0 {
		at := time.Now().Add(grace + graceMargin)
		st.ReweighAt = &at
	}
	if deferred != nil {
		if at := deferred.deadline(headsID(heads)); !at.IsZero() {
			at = at.Add(graceMargin)
			if st.ReweighAt == nil || at.Before(*st.ReweighAt) {
				st.ReweighAt = &at
			}
		}
	}
	// The move, its event and the conductor's Chat notice in one
	// transaction: one lost to a retry would never be written again (the
	// status has moved).
	return escalation, w.s.moveReadiness(ctx, sc.OrganizationID, st, gates, ready, len(open))
}

// deferredDue says the later phase a deferred check was put off to has
// come: every open pull request is at the head dude recorded and its CI
// has reported there (the head and checks items hold), so the conductor
// is asked to keep it, or, with none, a person settles it. heads are the
// pull requests' heads by repository.
func deferredDue(gates []PRGate) (heads map[string]string, due bool) {
	heads = map[string]string{}
	due = len(gates) > 0
	for _, g := range gates {
		heads[g.Repo] = g.Head
		for _, it := range g.Items {
			if (it.Key == ReadyHead || it.Key == ReadyChecks) && !it.OK {
				due = false
			}
		}
		due = due && g.Err == nil
	}
	return heads, due
}

// setItem replaces the item with its key in every gate.
func setItem(gates []PRGate, it GateItem) {
	for i := range gates {
		for j := range gates[i].Items {
			if gates[i].Items[j].Key == it.Key {
				gates[i].Items[j] = it
			}
		}
	}
}

// deferredEscalate escalates, for a person, the deferred checks only a
// person can settle now (deferredEscalation: the conductor rejected one,
// left its ask unanswered past the deadline, or no conductor decides the
// delivery): checks_unverified, as a report held after the rounds, its
// retry not offered (there is no writer's turn to send back). The gate's
// deferred item holds the pull request in review until a person settles
// it. res is the wait on that decision.
func (w *steps) deferredEscalate(ctx context.Context, sc workflow.StepContext, st *State, detail map[string]any) (workflow.Result, error) {
	res, err := w.escalate(ctx, sc, st, ReasonChecksUnverified, detail)
	if e := st.Escalation; err == nil && e != nil {
		// Decided, it goes back to waiting on the pull requests.
		e.At, e.AtSignals = "awaitPullRequest", []string{SignalPRFeedback, SignalHumanDecision, SignalHumanFeedback}
	}
	return res, err
}

// onlyUnknownOrGrace says whether g fails on nothing but what no sync
// sees move: mergeability GitHub has not worked out, and checks pending
// only for the CI grace.
func onlyUnknownOrGrace(g PRGate) bool {
	f := g.Failing()
	for _, it := range f {
		switch {
		case it.Key == ReadyMergeable && g.MergeableUnknown:
		case it.Key == ReadyChecks && g.GraceLeft > 0:
		default:
			return false
		}
	}
	return len(f) > 0
}

// escalate stops and asks for a person, and waits for their decision
// (decide). Nothing goes on by itself: no agent works, and no timer
// resumes it.
func (w *steps) escalate(ctx context.Context, sc workflow.StepContext, st *State, reason string, detail any) (workflow.Result, error) {
	st.Escalation = (&Escalation{Reason: reason, Detail: detail, Step: RetryStep[sc.Step]}).heldBy(HolderPerson)
	// A queued review goes with what stopped: the person decides first.
	st.Pipeline = nil
	switch reason {
	case "pull_request_conflict", ReasonIntegrationFailed:
		if st.Integration != nil {
			st.Escalation.Step = "prFix"
		}
	case "review_failed":
		// Its retry is the failed reviewers again, not a fix.
		st.Escalation.Step = "review"
	case ReasonTestFailedCriteria, ReasonNotConverging:
		// One more fix round; a blocked test's retry is the tester again.
		st.Escalation.Step = "fix"
	case ReasonChoiceUnresolved:
		// The opening, which reads the choice again.
		st.Escalation.Step = "openPullRequest"
	case ReasonConductorUnavailable:
		// Its retry waits on the conductor's decision again (decide).
		st.Escalation.Step = "conductorDecision"
	}
	if st.Escalation.Step == "" && slices.Contains(st.Escalation.Actions(), "retry") {
		// A retry with nowhere to go back to would end the workflow while
		// its task still runs: a missing RetryStep entry, said loudly.
		return workflow.Result{}, fmt.Errorf("escalation %s at step %s offers retry with no step to go back to (RetryStep)", reason, sc.Step)
	}
	// A failed integration is retried, never resumed: what it merges is
	// decided afresh from the heads (ReasonIntegrationFailed).
	if ids := st.Escalation.RunIDs(); len(ids) > 0 && strings.HasSuffix(reason, "_failed") && reason != ReasonIntegrationFailed {
		// A Run failed, and lux keeps it: the step waiting on it can wait on
		// it again, resumed. Every one, for a round of several.
		kept := true
		for _, id := range ids {
			k, err := w.s.Kept(ctx, sc.OrganizationID, id)
			if err != nil {
				return workflow.Result{}, err
			}
			kept = kept && k
		}
		if kept {
			st.Escalation.At = sc.Step
		}
	}
	st.PendingRunIDs = nil
	if st.conducted() {
		st.Decision, st.Directed = nil, nil
	}
	if err := w.s.DB.InOrg(ctx, sc.OrganizationID, func(tx pgx.Tx) error {
		return raiseEscalationTx(ctx, tx, sc.OrganizationID, sc.WorkflowRunID, st)
	}); err != nil {
		return workflow.Result{}, err
	}
	return w.escalationWait(st), nil
}

// RetryStep is where "try again" goes back to, from the step that stopped.
var RetryStep = map[string]string{
	"awaitImplement": "implement",
	"adopt":          "adopt",
	// A review loop that gave up tries again with another round of fixes:
	// from its own round, or from where Deliver's policy weighs the round
	// a decision left to it (reviewExit), the same loop's exit.
	"awaitReview": "fix",
	"reviewExit":  "fix",
	"awaitFix":    "fix",
	"awaitTest":   "test",
	"testVerdict": "test",
	"prFix":       "prFix",
	"awaitPRFix":  "prFix",
	// A simplifier that failed twice after a pull request fix, or once
	// (simplify_failed) elsewhere.
	"awaitSimplify": "simplify",
}

func decisionActor(d *HumanDecision) string {
	if d.Conductor != "" && d.QuestionID == "" {
		return "the conductor"
	}
	return "a person"
}

func (w *steps) escalationWait(st *State) workflow.Result {
	res := workflow.Result{Next: "decide", State: st, AwaitSignals: []string{SignalHumanDecision}}
	if e := st.Escalation; e != nil && e.HeldBy() == HolderConductor && e.RaisedAt != nil {
		res.SleepUntil = e.RaisedAt.Add(w.s.decisionWait())
	}
	return res
}

// escalationWaitTx applies the same live-retry predicate as quietDecision.
// Availability wins over a stale retry marker; a legitimate retry is checked
// again in 30 seconds without moving the escalation's original deadline.
func (w *steps) escalationWaitTx(ctx context.Context, tx pgx.Tx, st *State) (workflow.Result, error) {
	res := w.escalationWait(st)
	e := st.Escalation
	if e == nil || e.Decided != nil || e.HeldBy() != HolderConductor {
		return res, nil
	}
	unavailable, err := conductorUnavailableTx(ctx, tx, st.TaskID, e.RaisedAt)
	if err != nil {
		return res, err
	}
	if unavailable {
		res.SleepUntil = time.Now().UTC()
		return res, nil
	}
	// The conductor's linked re-check (wait_for with escalation) holds it
	// from the person while its Runs run, and for RecheckAnswerWait after
	// they end. Looked at again within holdRecheck while one runs.
	if until, held, err := recheckHoldTx(ctx, tx, st.TaskID, e); err != nil {
		return res, err
	} else if held && until.After(res.SleepUntil) {
		res.SleepUntil = until
		if next := time.Now().UTC().Add(holdRecheck); next.Before(until) {
			res.SleepUntil = next
		}
		if time.Now().Before(until) {
			return res, nil
		}
	}
	if e.RaisedAt != nil && time.Now().Before(res.SleepUntil) {
		return res, nil
	}
	var retrying bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM tasks t WHERE t.id=$1 AND `+ConductorRetrying+`)`, st.TaskID).Scan(&retrying); err != nil {
		return res, err
	}
	if retrying {
		res.SleepUntil = time.Now().UTC().Add(retryingRecheck)
	}
	return res, nil
}

// dischargeKept settles an open, undecided discharge escalation whose
// cause is gone: every deferred check is kept at the pull requests' heads
// now (dischargeKeptTx), as a backed answer after the ask's deadline
// keeps it. Recorded as the escalation withdrawn by dude (task.decided,
// resolved, saying why), the conductor's questions about it closed; back
// to the pull requests, the gate weighed again at once. Level-triggered:
// read on every wake of decide, whoever holds the escalation.
func (w *steps) dischargeKept(ctx context.Context, sc workflow.StepContext, st *State) (workflow.Result, bool, error) {
	if e := st.Escalation; e == nil || e.Decided != nil || !e.discharge() {
		return workflow.Result{}, false, nil
	}
	var e *Escalation
	if err := w.s.DB.InOrg(ctx, sc.OrganizationID, func(tx pgx.Tx) error {
		// Under the delivery's lock, as every decision: a person's waiver
		// committed meanwhile is not withdrawn after it.
		_, current, err := LockEscalationTx(ctx, tx, st.TaskID)
		if err != nil {
			return err
		}
		if current != nil && current.WorkflowID == sc.WorkflowRunID && current.State.Escalation != nil {
			*st = current.State
		}
		open := st.Escalation
		if open == nil || open.Decided != nil || !open.discharge() {
			return nil
		}
		kept, why, err := dischargeKeptTx(ctx, tx, st.TaskID, st.PullRequestIDs)
		if err != nil || !kept {
			return err
		}
		if err := withdrawEscalationTx(ctx, tx, sc, st, open, ActionResolved, "dude", why); err != nil {
			return err
		}
		e = open
		_, err = SetTaskStatusTx(ctx, tx, sc.OrganizationID, st.ProjectID, st.TaskID, "", "review", "the conductor kept the deferred checks")
		return err
	}); err != nil || e == nil {
		return workflow.Result{}, false, err
	}
	st.Escalation = nil
	st.reweighNow()
	return st.reweighed(resumeEscalationAt(st, e)), true, nil
}

// decide carries out a decision on an escalation, or hands an unanswered
// conductor-held item to the person once its deadline or availability fails.
func (w *steps) decide(ctx context.Context, sc workflow.StepContext) (workflow.Result, error) {
	st, err := load(sc)
	if err != nil {
		return workflow.Result{}, err
	}
	// The decision is on the escalation, taken with the request; the signal
	// only wakes this step to carry it out.
	if res, settled, err := w.dischargeKept(ctx, sc, st); err != nil || settled {
		return res, err
	}
	if st.Escalation == nil || st.Escalation.Decided == nil {
		var waiting workflow.Result
		if e := st.Escalation; e != nil && e.HeldBy() == HolderConductor {
			if err := w.s.DB.InOrg(ctx, sc.OrganizationID, func(tx pgx.Tx) error {
				// Delivery then task, as on every decision path. Re-read under
				// the delivery lock so an owner override cannot be overwritten.
				_, current, err := LockEscalationTx(ctx, tx, st.TaskID)
				if err != nil {
					return err
				}
				if current != nil && current.State.Escalation != nil {
					*st = current.State
				}
				e = st.Escalation
				if e == nil || e.Decided != nil || e.HeldBy() != HolderConductor {
					return nil
				}
				waiting, err = w.escalationWaitTx(ctx, tx, st)
				if err != nil {
					return err
				}
				if time.Now().Before(waiting.SleepUntil) {
					return nil
				}
				e.Holder = HolderPerson
				if _, err := ToPersonTx(ctx, tx, ToPerson{Ref: RunRef{Org: sc.OrganizationID}, State: st, Escalation: e, Reason: e.Reason, Why: WhyHandover}); err != nil {
					return err
				}
				raw, err := json.Marshal(st)
				if err != nil {
					return err
				}
				_, err = tx.Exec(ctx, `UPDATE workflow_runs SET state=$2::jsonb WHERE id=$1`, sc.WorkflowRunID, raw)
				return err
			}); err != nil {
				return workflow.Result{}, err
			}
		}
		if st.Escalation == nil || st.Escalation.Decided == nil {
			if st.Escalation != nil && st.Escalation.HeldBy() == HolderConductor && !waiting.SleepUntil.IsZero() {
				return waiting, nil
			}
			return w.escalationWait(st), nil
		}
	}
	e, d := st.Escalation, st.Escalation.Decided
	if !slices.Contains(e.Actions(), d.Action) {
		// Checked when it was taken; a decision that cannot be carried out
		// must not leave the task looking busy.
		return workflow.Result{}, fmt.Errorf("escalation %s cannot %s", e.Reason, d.Action)
	}
	if d.Action == "retry" && e.Step == "" && e.Reason != ReasonChecksUnverified {
		// A retry with no step to go back to: no Next would complete the
		// workflow with its task still running. Refused before anything
		// moves, and loudly. checks_unverified resumes where it stopped
		// (At), not at a Step.
		return workflow.Result{}, fmt.Errorf("escalation %s: retry has no step to go back to (RetryStep)", e.Reason)
	}
	st.Escalation = nil
	if e.Redo && d.Action != "stop" && d.Action != "done" && d.Action != "wait" {
		// The candidate it stopped on is gone (ConvertCandidateTx), and with
		// it what the findings, test, checks or review it asked about were
		// of: whatever resuming answer (retry, accept, amend, waive), the
		// fix is redone from the pull requests' heads at the step the sweep
		// set (At: prFix, or the loop's writer), the person's note
		// (PersonSaid) given to its fixer. Its Runs are keyed apart from
		// every earlier one's: the sweep bumped Retries. An amend's
		// criteria still stand for the findings it names: the new fixer
		// works to them. The sweep sets Redo only with At, and never on a
		// conductor_unavailable escalation.
		st.PersonSaid = d.Said
		if err := w.s.SetTaskStatus(ctx, sc.OrganizationID, st, "running", decisionActor(d)+" decided: "+d.Action); err != nil {
			return workflow.Result{}, err
		}
		if e.Reason == ReasonNotConverging && d.Action == "amend" {
			if err := w.s.AmendFindingIDs(ctx, sc.OrganizationID, st, e.findingIDs(), d.Note); err != nil {
				return workflow.Result{}, err
			}
		}
		st.Pipeline, st.PendingRunIDs = nil, nil
		return workflow.Result{Next: e.At, State: st}, nil
	}
	if e.Reason == ReasonChecksUnverified {
		if d.Action == "stop" {
			e.Decided = nil
			st.Stopped = e
			return workflow.Result{State: st}, w.s.SetTaskStatus(ctx, sc.OrganizationID, st, "aborted", decisionActor(d)+" stopped it")
		}
		// A waiver lets the held turn finish without another agent turn.
		// Its note belongs to the next Run the delivery starts.
		if d.Action == ActionWaive {
			st.PersonSaid = d.Said
		}
		// The waits on a person reading their pull requests or the work are
		// in review; every other step sets its own status, or is at work.
		status, why := "running", decisionActor(d)+" decided: "+d.Action
		if e.At == "awaitPullRequest" || e.At == "awaitRead" {
			status = "review"
		} else if e.At == "conductorDecision" && st.deliverOpens() && st.Decision != nil && st.Decision.Point == PointBeforePR {
			// Back to the person's own gate, which waits on them.
			return resumeEscalationAt(st, e), w.s.DB.InOrg(ctx, sc.OrganizationID, func(tx pgx.Tx) error {
				_, err := ToPersonTx(ctx, tx, ToPerson{Ref: RunRef{Org: sc.OrganizationID}, State: st, Reason: why, Why: WhyPersonGate})
				return err
			})
		}
		if e.discharge() {
			// Back to the pull requests, the gate weighed again at once:
			// the waiver settles the deferred item.
			st.reweighNow()
			return st.reweighed(resumeEscalationAt(st, e)), w.s.SetTaskStatus(ctx, sc.OrganizationID, st, status, why)
		}
		return resumeEscalationAt(st, e), w.s.SetTaskStatus(ctx, sc.OrganizationID, st, status, why)
	}
	// A wait decision may dispatch work immediately, before the ordinary
	// retry path below. Genuine waiting still spends the note in waitForPR.
	st.PersonSaid = d.Said
	switch d.Action {
	case "stop":
		// The stop's words are for the record (its decision event), not
		// for a Run a later pick-up starts: a resume never overwrites them.
		st.PersonSaid = ""
		// Kept, so the task can be picked back up where it stopped.
		e.Decided = nil
		st.Stopped = e
		return workflow.Result{State: st}, w.s.SetTaskStatus(ctx, sc.OrganizationID, st, "aborted", decisionActor(d)+" stopped it")
	case "done":
		st.PersonSaid = ""
		return workflow.Result{State: st}, w.s.SetTaskStatus(ctx, sc.OrganizationID, st, "done", "a person took what was merged")
	case "wait":
		if e.Reason == "pull_request_closed" {
			// What the person waited past is not asked about again: not by
			// the close's own pr.feedback still waiting for awaitPullRequest,
			// nor by a later round's pullRequestEnded. Only the closes they
			// were asked about: one since then is asked about with the rest.
			states, err := w.s.PullRequestStates(ctx, sc.OrganizationID, st.PullRequestIDs)
			if err != nil {
				return workflow.Result{}, err
			}
			if countStates(states).closed == e.counts().closed {
				st.waitPastClosed(states)
			}
		}
		if (e.Reason == ReasonPullRequestMoved || e.Reason == ReasonStoppedMidPromotion) && st.Integration == nil {
			// Legacy: the fix stayed on its candidate branch, not the pull
			// request's.
			// An integration's comments were never its fixer's: kept.
			st.PRFeedback = nil
		}
		// Items the refused candidate reopened, or that waited out an
		// integration, have no signal coming: a fix, as prFixLanded does.
		handOpen := e.Reason == ReasonPullRequestMoved || e.Reason == ReasonStoppedMidPromotion
		if st.Integration != nil {
			beforePR := st.Integration.BeforePR
			st.Integration = nil
			st.ActingOnPR = false
			if beforePR {
				return workflow.Result{Next: "openPullRequest", State: st}, nil
			}
			if len(st.PRFeedback) > 0 {
				return workflow.Result{Next: "prFix", State: st}, nil
			}
			handOpen = true
		}
		if len(st.PRFeedback) > 0 && (e.integrationEscalation() || e.Reason == "ci_stuck") {
			// Feedback arrived with the conflict: fixed now it is resolved.
			return workflow.Result{Next: "prFix", State: st}, nil
		}
		if handOpen && len(st.PullRequestIDs) > 0 {
			if res, started, err := w.fixOpenFeedback(ctx, sc, st, feedbackOpen); err != nil || started {
				return res, err
			}
		}
		if err := w.s.SetTaskStatus(ctx, sc.OrganizationID, st, "review", "a person is waiting on the rest"); err != nil {
			return workflow.Result{}, err
		}
		// The escalation was a gate item: back at the pull requests, the
		// gate is read again at once, not at the next sync, which may
		// never come.
		if len(st.PullRequestIDs) > 0 {
			st.reweighNow()
		}
		return waitForPR(st), nil
	}
	if err := w.s.SetTaskStatus(ctx, sc.OrganizationID, st, "running", decisionActor(d)+" decided: "+d.Action); err != nil {
		return workflow.Result{}, err
	}
	if e.Reason == ReasonConductorUnavailable && st.Decision != nil {
		// The decision the conductor left: waited on afresh (retry), the
		// conductor woken for it again; or (accept) the delivery handed to
		// Deliver with it (DecideEscalationTx), whose policy takes it at
		// once, said as the person's.
		st.PersonSaid = ""
		st.waitsQuietly()
		if d.Action == "accept" && !st.conducted() {
			// Taken in the transition with its notice, under the row lock:
			// a Chat takeover that lands before it commits keeps the
			// decision the conductor's (acceptAtCommitTx).
			st.acceptDefaults = true
			return workflow.Result{Next: st.Decision.Policy, State: st}, nil
		}
		if err := w.s.DB.InOrg(ctx, sc.OrganizationID, func(tx pgx.Tx) error {
			if d.Action == "accept" {
				// A person took it over in Chat since: the conductor's
				// again, the decision is its own.
				return nil
			}
			_, err := RecordWakeTx(ctx, tx, sc.OrganizationID, st.TaskID, "decision",
				fmt.Sprintf("%s:retry:%d", decisionWakeKey(sc.WorkflowRunID, st.Decisions), st.Escalations),
				decisionWaitingNote(st.Decision.Point, "A person asked dude to wait for your decision again."))
			return err
		}); err != nil {
			return workflow.Result{}, err
		}
		return workflow.Result{Next: "conductorDecision", State: st}, nil
	}
	if e.Reason == ReasonNotConverging {
		st.ConvergenceFrom = d.At
		switch d.Action {
		case "accept":
			if err := w.s.AcceptFindingIDs(ctx, sc.OrganizationID, st, e.findingIDs(), d.Note); err != nil {
				return workflow.Result{}, err
			}
			// Matters for a head a conductor's publish left while this waited.
			if err := w.acceptHeads(ctx, sc, st); err != nil {
				return workflow.Result{}, err
			}
			return workflow.Result{Next: "reviewExit", State: st}, nil
		case "amend":
			if err := w.s.AmendFindingIDs(ctx, sc.OrganizationID, st, e.findingIDs(), d.Note); err != nil {
				return workflow.Result{}, err
			}
		}
		return retry(st, "fix", e), nil
	}
	switch d.Action {
	case "accept", ActionWaive:
		if e.Reason == ReasonTestFailedCriteria || e.Reason == ReasonTestBlocked {
			// The person's waiver or acceptance is on the verdict (taken
			// with the decision): the gate weighs it again.
			return workflow.Result{Next: "testVerdict", State: st}, nil
		}
		if e.Reason == "review_failed" {
			// The round goes on without the reviewers that failed: its
			// findings are what the others reported.
			st.ReviewRunIDs = nil
			if err := w.acceptHeads(ctx, sc, st); err != nil {
				return workflow.Result{}, err
			}
			return workflow.Result{Next: "awaitReview", State: st}, nil
		}
		// The findings it was stuck on ship as they are: a person's call.
		if err := w.s.AcceptFindings(ctx, sc.OrganizationID, st); err != nil {
			return workflow.Result{}, err
		}
		// The people's feedback it was stuck on is resolved by that person.
		if ids := e.feedbackIDs(); len(ids) > 0 {
			person := d.Person
			if person == "" {
				person = d.AnsweredBy
			}
			if err := w.s.DB.InOrg(ctx, sc.OrganizationID, func(tx pgx.Tx) error {
				return AcceptFeedbackTx(ctx, tx, sc.OrganizationID, st.TaskID, person, ids)
			}); err != nil {
				return workflow.Result{}, err
			}
		}
		return workflow.Result{Next: st.afterReview(), State: st}, nil
	}
	if d.Action == "resume" {
		// The Run that failed was taken back up with the decision (the API
		// does it, where it can say if it no longer can): the step that
		// waited on it waits on it again. It was sent the note itself.
		st.PersonSaid = ""
		st.PendingRunIDs = e.RunIDs()
		return resumeEscalationAt(st, e), nil
	}
	return retry(st, e.Step, e), nil
}

// acceptHeads records the heads a person accepted
// the review round at, for each repository with a pull request:
// what pullRequestOpenTx then takes as reviewed (AcceptedHeads).
func (w *steps) acceptHeads(ctx context.Context, sc workflow.StepContext, st *State) error {
	if len(st.PullRequestIDs) == 0 {
		return nil
	}
	states, err := w.s.PullRequestStates(ctx, sc.OrganizationID, st.PullRequestIDs)
	if err != nil {
		return err
	}
	st.acceptHeadsOf(states)
	return nil
}

// acceptHeadsOf records the heads of the repositories with a pull request
// (open, merged or closed) as accepted. A merged or closed one's head is
// one dude changes no more: it counts as accepted too, or simplifyDue
// would hold there for good.
func (st *State) acceptHeadsOf(states []PullRequestState) {
	for _, p := range states {
		if h := st.Heads[p.Repo]; h != "" {
			if st.AcceptedHeads == nil {
				st.AcceptedHeads = map[string]string{}
			}
			st.AcceptedHeads[p.Repo] = h
		}
	}
}

// resumeEscalationAt restores the interrupted wait. Old rows have no saved
// signals: phase waits must keep folding phase.finished through settle;
// other steps run immediately and reconstruct their own wait, including
// the gate's human.feedback and the pull request wait's full signal set.
func resumeEscalationAt(st *State, e *Escalation) workflow.Result {
	if e.At == "conductorDecision" && st.waitsQuietly() {
		// A quiet conductor's decision: its wait starts again, its
		// deadline with it (quietDecision), which signals alone would lose.
		return workflow.Result{Next: e.At, State: st}
	}
	if len(e.AtSignals) > 0 {
		return workflow.Result{Next: e.At, State: st, AwaitSignals: slices.Clone(e.AtSignals)}
	}
	if AbortedRetryStep[e.At] != "" {
		return workflow.Result{Next: e.At, State: st, AwaitSignals: []string{SignalPhaseFinished}}
	}
	return workflow.Result{Next: e.At, State: st}
}

// retry runs a step that stopped again, afresh — new Runs, a new budget
// for the loop it gave up on. e is the escalation it stopped at; nil for
// a step a person aborted.
func retry(st *State, step string, e *Escalation) workflow.Result {
	st.Retries++
	// A step run again afresh is not the conductor's queued unit, nor a
	// failed simplifier's one retry: its Runs are new (Retries).
	st.Pipeline = nil
	st.SimplifyRetried = false
	switch step {
	case "review":
		if e != nil && e.Reason == "review_failed" {
			st.RetryCategories = e.categories()
		}
	case "simplify":
		// A refused loop that opened with its simplifier: the loop's budget anew.
		st.Iteration = 0
	case "fix":
		// A new budget for the loop: its rounds, and each finding's fixes.
		st.Iteration = 0
		if e != nil && (e.Reason == "stuck" || e.Reason == ReasonNotConverging) {
			st.ExtraFixAttempts += st.Policy.MaxAttemptsPerFinding
		}
		if e != nil && e.Reason == ReasonTestFailedCriteria {
			// One more round past the bound, with the test's findings.
			st.TestFixRounds++
			st.TestFindingIDs = e.findingIDs()
			st.RetestDue = true
		}
	case "prFix":
		if st.Integration != nil {
			// One more integration Run: it spent no fix budget to give back.
			break
		}
		// The same fix again, not the next: what the stopped one counted
		// is given back — the round, and the pull requests' budget only if
		// its fix landed (a pull_request_moved; a failed fix spent none).
		// A budget spent is a new one.
		st.PRIteration--
		if c := st.currentPRFixCharge(); !c.Pending {
			for _, repo := range c.Repos {
				if st.PRFixes[repo] > 0 {
					st.PRFixes[repo]--
				}
			}
			st.PRFixCharged = nil
		}
		if e != nil && e.Reason == "pr_loop_exhausted" {
			st.PRIteration = 0
			for _, repo := range e.spent() {
				st.PRFixes[repo] = 0
			}
		}
	}
	st.PendingRunIDs = nil
	return workflow.Result{Next: step, State: st}
}

// AbortedRetryStep is where trying again goes back to when a person
// aborted the work at a step: the step that made the Runs it was waiting on.
var AbortedRetryStep = map[string]string{
	"awaitImplement": "implement",
	"awaitReview":    "review",
	"awaitFix":       "fix",
	"awaitSimplify":  "simplify",
	"awaitTest":      "test",
	"awaitPRFix":     "prFix",
}

// recover carries out a person picking a stopped task back up (State.
// Recover, set with the request, which also took the Runs back up for a
// resume): the step that waited on the Runs waits on them again, or the
// step that made them runs again.
func (w *steps) recover(ctx context.Context, sc workflow.StepContext) (workflow.Result, error) {
	st, err := load(sc)
	if err != nil {
		return workflow.Result{}, err
	}
	rc := st.Recover
	if rc == nil {
		return workflow.Result{}, fmt.Errorf("nothing to recover")
	}
	e, halted := st.Stopped, st.Halt
	st.Recover, st.Stopped, st.Halt = nil, nil, nil
	// A quiet decision picked back up waits its whole time again.
	st.waitsQuietly()
	if rc.Action == "resume" {
		if len(st.PendingRunIDs) > 0 {
			return park(rc.At, st, st.PendingRunIDs), nil
		}
		// Stopped where no phase Run was at work (a decision, the pull
		// request wait): the step it was at runs again, and waits again.
		return workflow.Result{Next: rc.At, State: st}, nil
	}
	if e == nil && halted != nil && halted.At != "" && rc.Step == halted.At {
		// Nothing of the step's own to run again: it waits again, for its
		// decision or its pull requests, with no budget given back.
		st.PendingRunIDs = nil
		return workflow.Result{Next: rc.Step, State: st}, nil
	}
	return retry(st, rc.Step, e), nil
}

// waitForPR waits on the task's pull requests: what the forge says of
// them, a person's decision, or a person's feedback in dude.
func waitForPR(st *State) workflow.Result {
	// Words for the Runs a decision started are not for a later round,
	// nor a fix held for a review (reviewFirst) for a later fix.
	st.PersonSaid, st.PRFixAfter = "", nil
	if len(st.PendingConflicts) > 0 {
		return workflow.Result{Next: "awaitPullRequest", State: st}
	}
	return st.reweighed(workflow.Result{Next: "awaitPullRequest", State: st,
		AwaitSignals: []string{SignalPRFeedback, SignalHumanDecision, SignalHumanFeedback}})
}

// reweighNow has awaitPullRequest weigh readiness as soon as it waits
// (ReweighAt): there, a gate GitHub has no answer for yet waits as
// weighReadiness asks.
func (st *State) reweighNow() {
	now := time.Now()
	st.ReweighAt = &now
}

// reweighed is res, waitForPR's, waking at ReweighAt, if it is set.
func (st *State) reweighed(res workflow.Result) workflow.Result {
	res.SleepUntil = time.Time{}
	if st.ReweighAt != nil && len(res.AwaitSignals) > 0 {
		res.SleepUntil = *st.ReweighAt
	}
	return res
}

// awaitRead waits on a person reading work that opened no pull request:
// their feedback takes it up again; marking it done ends it.
func awaitRead(st *State) workflow.Result {
	return workflow.Result{Next: "awaitRead", State: st, AwaitSignals: []string{SignalHumanFeedback}}
}

// awaitRead (the step): feedback on work ready to read goes to a fixer,
// with a fresh loop budget as a person's retry has; a signal whose items
// are handled already waits again.
func (w *steps) awaitRead(ctx context.Context, sc workflow.StepContext) (workflow.Result, error) {
	st, err := load(sc)
	if err != nil {
		return workflow.Result{}, err
	}
	open, err := w.s.OpenFeedbackIDs(ctx, sc.OrganizationID, st)
	if err != nil || len(open) == 0 {
		return awaitRead(st), err
	}
	if err := w.s.SetTaskStatus(ctx, sc.OrganizationID, st, "running", "a person gave feedback on it"); err != nil {
		return workflow.Result{}, err
	}
	st.Retries++
	st.Iteration, st.PendingRunIDs = 0, nil
	return w.next(ctx, sc, st, PointReviewed, "fix", feedbackOpenLine(feedbackReadyToRead, len(open)))
}

// humanFeedback says whether the signals carry a person's feedback.
func humanFeedback(sc workflow.StepContext) bool {
	return slices.ContainsFunc(sc.Signals, func(s workflow.Signal) bool { return s.Name == SignalHumanFeedback })
}

// escalatedLine tells the conductor the delivery stopped for a person at e:
// its reason, actions and the specifics its detail records — the findings
// a review loop is held by, the test's criteria, a checks report's
// unverified checks — so the conductor need not guess what stopped it.
func escalatedLine(e *Escalation) string {
	var d struct {
		Criteria []struct {
			Criterion    int
			Text, Status string
		} `json:"criteria"`
		Message    string             `json:"message"`
		Unverified []UnverifiedCheck  `json:"unverified"`
		Asks       []DischargeOpenAsk `json:"asks"`
		Repo       string             `json:"repo"`
		Number     int                `json:"number"`
		Base       string             `json:"base"`
		Error      string             `json:"error"`
	}
	e.decode(&d)
	var criteria []string
	for _, c := range d.Criteria {
		criteria = append(criteria, fmt.Sprintf("%d (%s): %s", c.Criterion, c.Status, clip(oneLine(c.Text), escalatedItemMax)))
	}
	var unverified []string
	if e.Reason == ReasonChecksUnverified {
		for _, c := range d.Unverified {
			unverified = append(unverified, clip(oneLine(c.Command)+": "+oneLine(c.Reason), escalatedItemMax))
		}
		if len(d.Unverified) == 0 {
			// An escalation recorded before the detail kept its checks.
			unverified = unverifiedChecks(d.Message)
		}
	}
	shown := func(items []string) ([]string, int) {
		if len(items) > escalatedItemsMax {
			return items[:escalatedItemsMax], len(items) - escalatedItemsMax
		}
		return items, 0
	}
	criteria, criteriaLeft := shown(criteria)
	unverified, unverifiedLeft := shown(unverified)
	reason := e.Reason
	var asks []string
	if e.discharge() {
		for _, a := range d.Asks {
			asks = append(asks, fmt.Sprintf("runId %s, turn %d, ask %s", a.RunID, a.Turn, a.Key))
		}
	}
	var integration *integrationFailedFacts
	if reason == ReasonIntegrationFailed {
		integration = &integrationFailedFacts{Repo: d.Repo, Number: d.Number, Base: d.Base, RunID: e.RunID(),
			Error: clip(oneLine(d.Error), escalatedItemMax)}
	}
	return render(escalatedTmpl, struct {
		Reason                        string
		Actions, FindingIDs           []string
		Verdict, Stuck, NotConverging bool
		Criteria, Unverified          []string
		CriteriaLeft, UnverifiedLeft  int
		Asks                          []string
		Integration                   *integrationFailedFacts
		// The conductor holds it: it may hold it longer for a re-check.
		Held bool
	}{strings.ReplaceAll(reason, "_", " "), e.Actions(), e.findingIDs(),
		reason == ReasonTestFailedCriteria || reason == ReasonTestBlocked,
		reason == "stuck", reason == ReasonNotConverging, criteria, unverified, criteriaLeft, unverifiedLeft, asks, integration,
		e.HeldBy() == HolderConductor})
}

// integrationFailedFacts are what an integration_failed wake names: the
// pull request (0 before it opened), its base, the failed Run and its error.
type integrationFailedFacts struct {
	Repo, Base, RunID, Error string
	Number                   int
}

// The escalated wake lists at most escalatedItemsMax criteria or checks,
// each clipped to escalatedItemMax, saying how many it left out.
const (
	escalatedItemsMax = 10
	escalatedItemMax  = 300
)

// unverifiedChecks are the checks a held checks send-back names, one
// "- command: reason" line each, as notices/checks renders them.
func unverifiedChecks(message string) []string {
	var out []string
	for _, line := range strings.Split(message, "\n") {
		if item, ok := strings.CutPrefix(line, "- "); ok {
			out = append(out, clip(item, escalatedItemMax))
		}
	}
	return out
}

// integrationReviewBrief is what a reviewer of an integration merge (sha)
// is given as feedback.
func integrationReviewBrief(sha string) string { return render(integrationReviewTmpl, sha) }
