package delivery

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/marciomartins/dude/orchestrator/internal/forge"
	"github.com/marciomartins/dude/orchestrator/internal/workflow"
)

// A review-only task's verdict: dude's GitHub review of the pull request
// at H, the head its lenses reviewed. The gate (ProfileReviewVerdict)
// reads dude's records and GitHub's answers at H; decideVerdict alone
// chooses the event; the claim → submit → read back below posts it at
// most once. Then the delivery waits on the pull request, no agent
// running, until CI or the conductor moves the verdict again.

// The verdict's ledger events, on the task. Payloads carry pullRequestId,
// head and, where one is made, claimId.
const (
	// The review dude is about to submit: {claimId, pullRequestId, head, event}.
	EvReviewClaimed = "pull_request.review_claimed"
	// GitHub holds it: {claimId, reviewId, url, event, head, recovered?}.
	EvReviewSubmitted = "pull_request.review_submitted"
	// Not posted, nothing zombie: {head, why, claimId?}.
	EvReviewAbandoned = "pull_request.review_abandoned"
	// GitHub refused APPROVE/REQUEST_CHANGES as the account's own pull
	// request: posted as a COMMENT instead {claimId, from, why}.
	EvReviewDowngraded = "pull_request.review_downgraded"
	// GitHub refused the review, not retried: {claimId, status, message}.
	EvReviewFailed = "pull_request.review_failed"
	// No verdict yet, no agent running: {head, why, deferrals}.
	EvVerdictDeferred = "pull_request.verdict_deferred"
	// The review submitted at head, its claim and event the same, had its
	// body edited in place: CI's state there changed since it was posted
	// {claimId, reviewId, pullRequestId, head, why}.
	EvReviewEdited = "pull_request.review_edited"
)

// VerdictState is the review-only verdict's state between its runs.
type VerdictState struct {
	// Due is the head a verdict is still owed at: the wait runs the
	// verdict again on CI's signals while the pull request shows it.
	Due string `json:"due,omitempty"`
	// When the verdict first deferred at Due, and how often (the cap).
	DeferredSince *time.Time `json:"deferredSince,omitempty"`
	Deferrals     int        `json:"deferrals,omitempty"`
	// The head the conductor was woken at for failing checks: past that,
	// failing checks it did not turn into a finding are not the change's.
	CIAsked string `json:"ciAsked,omitempty"`
	// ci_stuck reached the wait for Due.
	Stuck bool `json:"stuck,omitempty"`
	// The checks' state ("passing", "failing", "pending", "unreadable") the
	// verdict last read at Due: failing then pending is a rerun, and the
	// cap and ci_stuck measure it, not the time before it.
	Checks string `json:"checks,omitempty"`
	// A review-only test that failed or was blocked at TestHead, as the
	// verdict names it ("" once one passed there), and its criteria and
	// findings with what the tester observed, for the review's body.
	Test      string   `json:"test,omitempty"`
	TestNotes []string `json:"testNotes,omitempty"`
	TestHead  string   `json:"testHead,omitempty"`
	// The last event posted at Due, and the status comment.
	Posted    string `json:"posted,omitempty"`
	CommentID int64  `json:"commentId,omitempty"`
	Status    string `json:"status,omitempty"` // the status comment's last body hash
	// The event posted was the draft's COMMENT: the verdict is owed again
	// at Due once the pull request is open, and not before.
	Draft bool `json:"draft,omitempty"`
	// An approval of dude's GitHub refused to dismiss: the status comment
	// names it under every line from then on (decision 3).
	DismissRefused string `json:"dismissRefused,omitempty"`
	// The claim GitHub's answer was lost for: how often it was submitted
	// with no answer, and looked for since the last of those (P-M2).
	Lost        string `json:"lost,omitempty"`
	LostSubmits int    `json:"lostSubmits,omitempty"`
	LostLookups int    `json:"lostLookups,omitempty"`
	// What the review posted at Due told the reader of CI there: the
	// checks' note its body listed ("failing: …", "pending: …", or why
	// they could not be read), "" when it listed none. A checks signal at
	// that head while it is set runs the verdict again, and a changed note
	// is edited into the review in place (refreshReview).
	ChecksNoted string `json:"checksNoted,omitempty"`
}

// settled records the claim's review as GitHub's, showing the CI note
// note: nothing lost any more.
func (v *VerdictState) settled(note string) {
	v.Lost, v.LostSubmits, v.LostLookups = "", 0, 0
	v.ChecksNoted = note
}

// The verdict's actions.
const (
	verdictPost    = "post"
	verdictDefer   = "defer"
	verdictAbandon = "abandon"
	verdictRetry   = "retry"
	// Failing checks at H, not yet looked at: the conductor investigates
	// (decision 2) before anything is posted.
	verdictAskCI = "ask_ci"
)

// verdictInput is what decideVerdict weighs: the gate at H and what the
// gate does not see.
type verdictInput struct {
	Gate PRGate
	// Lenses whose latest review Run at H failed or was aborted (the gate
	// reads completed Runs only).
	Unfinished   []string
	FailureNotes []string
	// The conductor was asked about the failing checks at H already.
	CIAsked bool
	// ci_stuck: checks pending at H past the organization's patience.
	Stuck bool
	// The deferral cap is reached.
	Capped bool
	// A review-only test that failed or was blocked at the head ("" none),
	// and the notes naming what it failed (VerdictState.TestNotes).
	Test      string
	TestNotes []string
	// The conductor's open questions to the pull request's author
	// (ask_author): never APPROVE while one is open.
	Asks []AuthorAsk
	// Its settled (answered or withdrawn) author questions, by id: part of
	// an approval's claim.
	Settled []string
}

// The verdict's reasons: part of the claim, so a later verdict at the
// same head and event for another reason is a review of its own.
const (
	reasonLensFailed  = "lens-failed"
	reasonNotReviewed = "not-reviewed"
	reasonFindings    = "findings"
	reasonTestFailed  = "test-failed"
	reasonQuestion    = "question"
	reasonUnrelatedCI = "unrelated-red-ci"
	// CI pending at H past the cap or the organization's patience
	// (ci_stuck): one claim, whichever headline it was posted with, so
	// the cap's COMMENT is not posted again when ci_stuck follows (L-A).
	reasonCIUnconfirmed = "ci-unconfirmed"
	reasonUnreadable    = "ci-unreadable"
	reasonDraft         = "draft"
	reasonApprove       = "approve"
	// An open question to the author, the findings settled: a COMMENT
	// naming it. Its reason carries the questions' ids, so the same
	// questions at the same head are commented on once.
	reasonAuthorQuestion = "author-question"
)

// transientReason says a COMMENT for reason holds back an approval only
// until CI passes at the head: the verdict stays due there.
func transientReason(reason string) bool {
	return reason == reasonUnrelatedCI || reason == reasonCIUnconfirmed
}

// verdictDecision is decideVerdict's answer.
type verdictDecision struct {
	Action   string
	Event    string // for verdictPost
	Reason   string // for verdictPost: one of the reason keys above
	Headline string
	// Every failing item the body lists, beyond the headline's.
	Notes []string
	// Why, for a defer, an abandon or a retry.
	Why string
	// Checks failing at H that the conductor judged not the change's:
	// never APPROVE until they pass at H.
	Unrelated bool
}

// checksState reads the checks item's detail: "failing", "pending", or
// "unreadable" (anything else not OK). checksAt writes those prefixes.
func checksState(it GateItem) string {
	switch {
	case it.OK:
		return "passing"
	case strings.HasPrefix(it.Detail, "failing: "):
		return "failing"
	case strings.HasPrefix(it.Detail, "pending: "):
		return "pending"
	}
	return "unreadable"
}

// decideVerdict is the verdict rule (design §4.4, row 5 replaced by the
// owner's decision on red CI): the only place the event is chosen. Pure.
func decideVerdict(in verdictInput) verdictDecision {
	g := in.Gate
	if g.Err != nil {
		return verdictDecision{Action: verdictRetry, Why: "GitHub did not answer: " + g.Err.Error()}
	}
	items := map[string]GateItem{}
	for _, it := range g.Items {
		items[it.Key] = it
	}
	h := short(g.Head)
	// 0. GitHub's head is not H (or the pull request is gone): no verdict.
	if it := items[ReadyHead]; !it.OK {
		return verdictDecision{Action: verdictAbandon, Why: "head_moved: " + it.Detail}
	}
	if it := items[ReadyOpen]; !it.OK && it.Detail != VerdictDraft {
		return verdictDecision{Action: verdictAbandon, Why: "not_open: " + it.Detail}
	}
	var notes []string
	for _, k := range []string{ReadyFindings, ReadyQuestions, ReadyChecks} {
		if it := items[k]; !it.OK {
			notes = append(notes, it.Detail)
		}
	}
	// Informational under this profile (always OK): a conflict or a branch
	// behind is the author's to update, said in the body.
	if it := items[ReadyMergeable]; strings.Contains(it.Detail, "conflicts with") || strings.HasPrefix(it.Detail, "behind ") {
		notes = append(notes, "For the author: "+it.Detail)
	}
	// The open author questions' lines, and their ids as a claim's suffix
	// (":id…", "" for none).
	var asked []string
	askIDs := ""
	for _, a := range in.Asks {
		asked = append(asked, a.line())
		askIDs += ":" + a.ID
	}
	if len(asked) > 0 {
		notes = append(notes, "Before approving: "+strings.Join(asked, "; "))
	}
	post := func(event, reason, headline string) verdictDecision {
		if reason == reasonLensFailed || reason == reasonNotReviewed {
			// The historical gate's findings count is not evidence at H.
			notes = slices.DeleteFunc(slices.Clone(notes), func(n string) bool { return n == items[ReadyFindings].Detail })
		}
		return verdictDecision{Action: verdictPost, Event: event, Reason: reason, Headline: headline, Notes: notes}
	}
	// 2. Not every lens finished at H: nothing to vouch for.
	if len(in.Unfinished) > 0 {
		notes = append(notes, in.FailureNotes...)
		return post(forge.EventComment, reasonLensFailed, fmt.Sprintf("Could not complete the review at %s: %s did not finish", h, strings.Join(in.Unfinished, ", ")))
	}
	if it := items[ReadyReviewed]; !it.OK {
		return post(forge.EventComment, reasonNotReviewed, fmt.Sprintf("Could not complete the review at %s: %s", h, it.Detail))
	}
	// 3. An open finding the pull request introduced, at the fix bar. Its
	// open author questions are part of its claim: asked since, the review
	// is posted again, listing them.
	if it := items[ReadyFindings]; !it.OK {
		return post(forge.EventRequestChanges, reasonFindings+askIDs, fmt.Sprintf("Changes requested at %s: %s", h, it.Detail))
	}
	// 3'. The test failed or was blocked at H with no finding of its open
	// at the fix bar (one would be row 3): named, never approved.
	if in.Test != "" {
		d := post(forge.EventComment, reasonTestFailed, fmt.Sprintf("Reviewed at %s, not approved: %s", h, in.Test))
		d.Notes = append(slices.Clone(in.TestNotes), notes...)
		return d
	}
	// 4. A question still open. One to the author is not a defect: a
	// COMMENT naming it, never REQUEST_CHANGES, and never APPROVE.
	if len(asked) > 0 {
		return post(forge.EventComment, reasonAuthorQuestion+askIDs, fmt.Sprintf("Reviewed at %s. Before approving: %s", h, strings.Join(asked, "; ")))
	}
	if it := items[ReadyQuestions]; !it.OK {
		return post(forge.EventComment, reasonQuestion, fmt.Sprintf("Waiting on an answer at %s: %s", h, it.Detail))
	}
	checks := items[ReadyChecks]
	switch checksState(checks) {
	case "failing":
		// 5'. The conductor investigates first; related, it starts a lens
		// that files the failure (row 3 then); unrelated, never APPROVE
		// until CI is green at H.
		if !in.CIAsked {
			return verdictDecision{Action: verdictAskCI, Why: checks.Detail}
		}
		d := post(forge.EventComment, reasonUnrelatedCI, fmt.Sprintf("Reviewed at %s, no issue found; not approved while CI fails at %s (%s), which looks unrelated to the change: approval follows once it passes at %s",
			h, h, strings.TrimPrefix(checks.Detail, "failing: "), h))
		d.Unrelated = true
		return d
	case "pending":
		// 6. Deferred, no agent running; bounded (Capped) and ended by CI
		// that never finishes (Stuck).
		switch {
		case in.Stuck:
			return post(forge.EventComment, reasonCIUnconfirmed, fmt.Sprintf("Reviewed at %s, no issue found; CI has been pending at %s past the organization's patience: not approved", h, h))
		case in.Capped:
			return post(forge.EventComment, reasonCIUnconfirmed, fmt.Sprintf("Reviewed at %s, no issue found; could not confirm CI at %s: not approved", h, h))
		}
		return verdictDecision{Action: verdictDefer, Why: checks.Detail}
	case "unreadable":
		// 7.
		return post(forge.EventComment, reasonUnreadable, fmt.Sprintf("Reviewed at %s, no issue found; could not read CI at %s: %s", h, h, checks.Detail))
	}
	// 8. A draft is reviewed, never approved.
	if it := items[ReadyOpen]; !it.OK {
		return post(forge.EventComment, reasonDraft, fmt.Sprintf("Reviewed at %s, no issue found. Draft: no approval until it is marked ready for review", h))
	}
	// 9. Approved after author questions were settled at this head: their
	// ids are part of the claim, so an approval dismissed for a question
	// (dismissApprovalsAt) is posted anew.
	approve := reasonApprove
	for _, id := range in.Settled {
		approve += ":" + id
	}
	return post(forge.EventApprove, approve, fmt.Sprintf("Approved at %s: %s; %s", h, items[ReadyReviewed].Detail, checks.Detail))
}

// verdictFinding is an open finding of the attempt, as the review shows it.
type verdictFinding struct {
	ID, Severity, Title, Description, Fix, Acceptance, File string
	Line                                                    int
	Trivial                                                 bool
	Introduced                                              *bool
	Checked                                                 bool
	Judgement                                               string
	// The resolution note of a finding the conductor kept as a suggestion
	// (keptSuggestion), "" for an open one: it holds nothing, and the
	// review shows it with the gate it fails and why.
	Kept string
	// The inline comment an earlier review of dude's made for it, if one
	// did: not repeated, listed as still open (design §6.4).
	earlier *inlinePost
}

// verdictSeverities are what holds a review-only verdict's APPROVE back,
// as the reviewer filed it. Not the fix bar (atFixBar): there a trivial
// low is dude's own to fix; here a low of any kind is the author's to
// weigh, posted as a nit, never a reason to request changes.
var verdictSeverities = []string{"blocking", "high", "medium"}

// blocks says the finding holds APPROVE back: medium or above as filed,
// not said to be on the base already, and not kept as a suggestion.
// (Every other verdictFinding is open.)
func (f verdictFinding) blocks() bool {
	return f.Kept == "" && (f.Introduced == nil || *f.Introduced) && slices.Contains(verdictSeverities, f.Severity)
}

// suggestion is the gate a finding kept as a suggestion fails and why
// (keptSuggestion); ok is false for any other finding.
func (f verdictFinding) suggestion() (gate, why string, ok bool) {
	return keptSuggestion(f.Kept)
}

// uncheckedBlocks says the finding would hold APPROVE back (blocks) but no
// lens judged it at the head: the review is incomplete, never approved.
func (f verdictFinding) uncheckedBlocks() bool {
	return !f.Checked && f.Judgement != "fixed" && f.blocks()
}

// verdictFindingsItem is the verdict's findings item: the checked findings
// that block, their introduced read after ownLines. Unchecked ones are
// uncheckedBlocks', not evidence at the head.
func verdictFindingsItem(findings []verdictFinding) GateItem {
	var blocking []string
	for _, f := range findings {
		if f.Checked && f.Judgement != "fixed" && f.blocks() {
			blocking = append(blocking, fmt.Sprintf("%s (%s) %s", f.ID, f.Severity, f.Title))
		}
	}
	return findingsItem(blocking, verdictBar)
}

// ownLines takes a finding filed `introduced: no` at a line inside a hunk
// the pull request adds or changes (diff, its files' patches) as
// introduced: the pull request wrote that line, so its problem is the
// pull request's. One with no file or line, or in a file the pull request
// does not change, or one GitHub sent no patch for, keeps what it was
// filed with. Only a review-only verdict reads introduced so (reviewOnly);
// a writing delivery's findings are left as filed.
func ownLines(findings []verdictFinding, diff map[string]forge.DiffLines, reviewOnly bool) {
	if !reviewOnly {
		return
	}
	for i, f := range findings {
		if f.Introduced == nil || *f.Introduced || f.File == "" || f.Line <= 0 {
			continue
		}
		if diff[f.File].IsAdded(f.Line) {
			yes := true
			findings[i].Introduced = &yes
		}
	}
}

// onBaseCandidates says some finding is filed on the base at a line: the
// pull request's diff is read for ownLines only then.
func onBaseCandidates(findings []verdictFinding) bool {
	return slices.ContainsFunc(findings, func(f verdictFinding) bool {
		return f.Introduced != nil && !*f.Introduced && f.File != "" && f.Line > 0
	})
}

// inlineText is the words of dude's inline comment for the finding.
func (f verdictFinding) inlineText() string {
	text := "**" + f.Title + "** (" + f.Severity + ")"
	extra := []string{f.Description, f.Fix, f.Acceptance}
	if gate, why, ok := f.suggestion(); ok {
		text = "Suggestion, not blocking: " + text
		extra = append(extra, keptText(gate, why))
	} else if !f.blocks() {
		text = "nit: " + text
	}
	for _, s := range extra {
		if s != "" {
			text += "\n\n" + s
		}
	}
	return text
}

// maxInline bounds the review's inline comments; the rest go in its body.
const maxInline = 20

// verdictReviewOf is the review's body and inline comments for d (design
// §4.5), with the finding each inline comment is for: the headline at H,
// the lenses, every failing item, the findings on the base ("Already on
// <base>"), a link. postReview adds the marker. Pure.
func verdictReviewOf(d verdictDecision, head, base string, lenses []string, findings []verdictFinding, link string) (string, []forge.ReviewComment, []string) {
	var b strings.Builder
	fmt.Fprintf(&b, "**%s**\n\nReviewed commit: `%s`", d.Headline, head)
	if len(lenses) > 0 {
		fmt.Fprintf(&b, " by %s", strings.Join(lenses, ", "))
	}
	b.WriteString(".\n")
	for _, n := range d.Notes {
		if d.Reason == reasonLensFailed || d.Reason == reasonNotReviewed {
			// The historical gate's findings count is not evidence at H.
			if strings.Contains(n, "open finding(s)") {
				continue
			}
		}
		if !strings.Contains(d.Headline, n) {
			b.WriteString("\n- " + n)
		}
	}
	var comments []forge.ReviewComment
	var ids []string
	var onBase, stillOpen, suggestions, unchecked, fixed []string
	for _, f := range findings {
		if gate, why, ok := f.suggestion(); ok && f.Judgement != "fixed" {
			// Kept as a suggestion by the conductor: listed with the gate
			// it fails and why, and holding nothing. First raised here, it
			// is commented on inline, marked as a suggestion, too.
			line := fmt.Sprintf("- %s (%s)%s: kept as a suggestion (%s): %s", f.Title, f.Severity, where(f), gate, why)
			if e := f.earlier; e != nil && e.URL != "" {
				line += ": " + e.URL
			}
			suggestions = append(suggestions, line)
			if f.earlier == nil && f.File != "" && len(comments) < maxInline {
				comments = append(comments, forge.ReviewComment{Path: f.File, Line: f.Line, Body: f.inlineText()})
				ids = append(ids, f.ID)
			}
			continue
		}
		if !f.Checked {
			unchecked = append(unchecked, "- "+f.Title+where(f))
			continue
		}
		if f.Judgement == "fixed" {
			fixed = append(fixed, "- "+f.Title+where(f))
			continue
		}
		if f.Introduced != nil && !*f.Introduced {
			onBase = append(onBase, fmt.Sprintf("- %s (%s)%s", f.Title, f.Severity, where(f)))
			continue
		}
		if e := f.earlier; e != nil {
			line := fmt.Sprintf("- %s (%s)%s", f.Title, f.Severity, where(f))
			if e.URL != "" {
				line += ": " + e.URL
			}
			// Still open lists what holds the verdict; a nit commented on
			// earlier is a suggestion, and holds nothing.
			if !f.blocks() {
				suggestions = append(suggestions, line)
				continue
			}
			stillOpen = append(stillOpen, e.Head, line)
			continue
		}
		text := f.inlineText()
		if f.File == "" || len(comments) >= maxInline && !f.blocks() {
			b.WriteString("\n- " + strings.ReplaceAll(text, "\n", " ") + where(f))
			continue
		}
		comments = append(comments, forge.ReviewComment{Path: f.File, Line: f.Line, Body: text})
		ids = append(ids, f.ID)
	}
	// Pairs of (head, line), grouped by the head the comment was made at.
	for i, last := 0, ""; i < len(stillOpen); i += 2 {
		if stillOpen[i] != last {
			last = stillOpen[i]
			fmt.Fprintf(&b, "\n\n**Still open from %s**", short(last))
		}
		b.WriteString("\n" + stillOpen[i+1])
	}
	if len(unchecked) > 0 {
		fmt.Fprintf(&b, "\n\n**Not re-checked at %s**\n%s", short(head), strings.Join(unchecked, "\n"))
	}
	if len(fixed) > 0 {
		fmt.Fprintf(&b, "\n\n**Fixed at %s**\n%s", short(head), strings.Join(fixed, "\n"))
	}
	if len(suggestions) > 0 {
		fmt.Fprintf(&b, "\n\n**Suggestions (not blocking)**\n%s", strings.Join(suggestions, "\n"))
	}
	if len(onBase) > 0 {
		fmt.Fprintf(&b, "\n\n**Already on %s (not blocking)**\n%s", base, strings.Join(onBase, "\n"))
	}
	if link != "" {
		b.WriteString("\n\n" + link)
	}
	return b.String(), comments, ids
}

func where(f verdictFinding) string {
	if f.File == "" {
		return ""
	}
	if f.Line > 0 {
		return fmt.Sprintf(" `%s:%d`", f.File, f.Line)
	}
	return " `" + f.File + "`"
}

// claimID is the review's claim: deterministic in the task, attempt, head,
// round and event, so a replayed step finds its own claim, and the same
// verdict at the same head is never posted twice.
// The reason is part of it: a COMMENT at H for one reason (unrelated red
// CI) is not the COMMENT for another (the cap).
func claimID(st *State, head, event, reason string) string {
	sum := sha256.Sum256(fmt.Appendf(nil, "%s\x00%d\x00%s\x00%d\x00%s\x00%s", st.TaskID, st.Attempt, head, st.Round, event, reason))
	return hex.EncodeToString(sum[:8])
}

// verdictDeferCap bounds how long a verdict defers at one head: the
// organization's patience with pending CI (Settings.CIStuck), the same
// the pull request wait gives CI before calling it stuck. Past it, a
// COMMENT "could not confirm CI". It also bounds a pin the sync never
// catches up with, whose CI grace never runs out (doGate).
func (s *Store) verdictDeferCap(gh *forge.GitHub) time.Duration {
	if s.VerdictDeferCap > 0 {
		return s.VerdictDeferCap
	}
	if gh != nil && gh.Settings.CIStuck() > 0 {
		return gh.Settings.CIStuck()
	}
	return time.Hour
}

// After an ambiguous answer the review is looked for (FindOwnReview) at
// increasing delays, reviewLookups times its base, and resubmitted only
// after the last miss. Each further ambiguous answer at the claim doubles
// them, up to reviewRetryCeiling times the base; every wait is at least
// GitHub's Retry-After. The base is reviewRecoverDelay (5s, 30s, 2m; 15m).
const reviewRecoverDelay = 5 * time.Second

var reviewLookups = []time.Duration{1, 6, 24}

const reviewRetryCeiling = 180

// reviewRetryDelay is the wait before the next lookup of a claim whose
// answer was lost submits times, after lookups misses since.
func reviewRetryDelay(base time.Duration, submits, lookups int) time.Duration {
	d := base * reviewLookups[min(lookups, len(reviewLookups)-1)] << min(max(submits-1, 0), 16)
	return min(d, base*reviewRetryCeiling)
}

// reviewRetry is postReview's wait before it runs again: the verdict
// state (the lost claim's counts) is kept across it, unlike a Wait's.
type reviewRetry struct {
	After time.Duration
	Why   string
}

func (r reviewRetry) Error() string { return r.Why }

func (s *Store) reviewRecoverDelay() time.Duration {
	return cmp.Or(s.ReviewRecoverDelay, reviewRecoverDelay)
}

// verdict ends a review-only task's review round, and runs again from its
// wait on CI's signals while one is due.
func (w *steps) verdict(ctx context.Context, sc workflow.StepContext) (workflow.Result, error) {
	st, err := load(sc)
	if err != nil {
		return workflow.Result{}, err
	}
	if len(st.PullRequestIDs) == 0 {
		return workflow.Result{}, fmt.Errorf("a review-only task with no pull request")
	}
	prID := st.PullRequestIDs[0]
	states, err := w.s.PullRequestStates(ctx, sc.OrganizationID, []string{prID})
	if err != nil || len(states) == 0 {
		return workflow.Result{}, cmp.Or(err, fmt.Errorf("pull request %s not recorded", prID))
	}
	pr := states[0]
	// A conductor's "next" at the checks decision brings no direction here.
	st.Directed = nil
	head := cmp.Or(st.RoundHeads[pr.Repo], st.Heads[pr.Repo])
	v := st.Verdict
	if v == nil || v.Due != head {
		old := cmp.Or(v, &VerdictState{})
		v = &VerdictState{Due: head, CommentID: old.CommentID, Status: old.Status, Test: old.Test, TestNotes: old.TestNotes, TestHead: old.TestHead,
			DismissRefused: old.DismissRefused}
		st.Verdict = v
	}
	gh, err := w.forges.For(ctx, sc.OrganizationID)
	if err != nil {
		return workflow.Result{}, err
	}
	var c ReadyGateCheck
	var in verdictInput
	var lenses []string
	var findings []verdictFinding
	var link string
	if err := w.s.DB.InOrg(ctx, sc.OrganizationID, func(tx pgx.Tx) error {
		if c, err = CheckProfileGateTx(ctx, tx, st.TaskID, []string{prID}, ProfileReviewVerdict, map[string]string{prID: head}); err != nil {
			return err
		}
		if in.Unfinished, lenses, err = lensOutcomesTx(ctx, tx, st, pr.Repo, head); err != nil {
			return err
		}
		if findings, err = incompleteFindingsTx(ctx, tx, st, pr.Repo, head); err != nil {
			return err
		}
		if len(in.Unfinished) > 0 {
			details, err := tx.Query(ctx, `SELECT DISTINCT ON (category) COALESCE(category, ''), COALESCE(error, status::text)
				FROM runs k WHERE `+reviewedFrom+` AND k.replaced_by IS NULL AND k.base_refs->>$3 = $4 AND k.category = ANY($5)
				ORDER BY category, created_at DESC, id DESC`, st.TaskID, st.Attempt, pr.Repo, head, in.Unfinished)
			if err != nil {
				return err
			}
			var category, reason string
			if _, err = pgx.ForEachRow(details, []any{&category, &reason}, func() error {
				in.FailureNotes = append(in.FailureNotes, category+": "+reason)
				return nil
			}); err != nil {
				return err
			}
			if findings, err = incompleteFindingsTx(ctx, tx, st, pr.Repo, head); err != nil {
				return err
			}
		}
		if in.Asks, err = openAuthorAsksTx(ctx, tx, st.TaskID, st.Attempt); err != nil {
			return err
		}
		if in.Settled, err = settledAuthorAsksTx(ctx, tx, st.TaskID, st.Attempt); err != nil {
			return err
		}
		link, err = taskLink(ctx, tx, st.TaskID)
		return err
	}); err != nil {
		return workflow.Result{}, err
	}
	// Never stored (StoreGatesTx): a stored gate has no profile, and would
	// be served as the merge gate.
	gates := DoReadyGate(ctx, gh, c)
	if len(gates) == 0 {
		return workflow.Result{}, fmt.Errorf("no gate read for %s", prID)
	}
	// A finding filed on the base at a line the pull request wrote is the
	// pull request's (ownLines): its diff, read once for this verdict at
	// the head the gate just read, decides it, and the findings item is
	// the review's own reading of them.
	var diff map[string]forge.DiffLines
	if gates[0].Err == nil && st.Source.ReviewOnly() && onBaseCandidates(findings) && gh != nil {
		diff, err = gh.PullDiffLines(ctx, pr.Slug, pr.Number)
		if err != nil && !forge.Refused(err) {
			return workflow.Result{}, workflow.Wait{After: max(forge.RetryAfter(err), readyGateRetry), Why: "reading the pull request's diff for the verdict: " + err.Error()}
		}
		if err == nil {
			// /pulls/files has no ref. Verify that the unpinned response still
			// belongs to the head used by the gate before classifying findings.
			now, headErr := gh.Head(ctx, pr.Slug, pr.Number)
			if headErr != nil {
				return workflow.Result{}, workflow.Wait{After: max(forge.RetryAfter(headErr), readyGateRetry), Why: "rechecking the pull request's head after reading its diff: " + headErr.Error()}
			}
			if now != head {
				return workflow.Result{}, workflow.Wait{After: readyGateRetry, Why: "the pull request moved while reading its diff"}
			}
		}
		// Refused (no such pull request, a diff too large): no line is
		// known to be the pull request's; each finding stays as filed.
		ownLines(findings, diff, st.Source.ReviewOnly())
	}
	// Scope must be effective before judging unchecked findings. Never turn
	// a missing required lens's failing item into a passing one.
	if st.Source.ReviewOnly() && slices.ContainsFunc(findings, verdictFinding.uncheckedBlocks) {
		for i := range gates[0].Items {
			if gates[0].Items[i].Key == ReadyReviewed && gates[0].Items[i].OK {
				gates[0].Items[i].OK = false
				gates[0].Items[i].Detail = "not every blocking finding was authoritatively judged at " + short(head)
			}
		}
	}
	if gates[0].Err == nil {
		for i, it := range gates[0].Items {
			if it.Key == ReadyFindings {
				gates[0].Items[i] = verdictFindingsItem(findings)
			}
		}
	}
	now := time.Now()
	in.Gate, in.CIAsked = gates[0], v.CIAsked == head
	if v.TestHead == head {
		in.Test, in.TestNotes = v.Test, v.TestNotes
	}
	// The checks' detail the body would list when they are not passing.
	checksDetail := ""
	if in.Gate.Err == nil {
		checks := ""
		for _, it := range in.Gate.Items {
			if it.Key == ReadyChecks {
				checks = checksState(it)
				if !it.OK {
					checksDetail = it.Detail
				}
			}
		}
		// Failing, then pending: CI was rerun at H. The cap and ci_stuck
		// measure the rerun, not the time before the failure.
		if v.Checks == "failing" && checks == "pending" {
			v.DeferredSince, v.Deferrals, v.Stuck = nil, 0, false
		}
		v.Checks = checks
	}
	in.Stuck = v.Stuck
	in.Capped = v.DeferredSince != nil && now.Sub(*v.DeferredSince) >= w.s.verdictDeferCap(gh)
	d := decideVerdict(in)
	base := cmp.Or(st.Source.BaseBranch, "the base")
	switch d.Action {
	case verdictRetry:
		return workflow.Result{}, workflow.Wait{After: max(forge.RetryAfter(in.Gate.Err), readyGateRetry), Why: "the verdict could not read GitHub: " + d.Why}
	case verdictAbandon:
		v.Due = ""
		if err := w.s.Emit(ctx, sc.OrganizationID, st, EvReviewAbandoned, map[string]any{"pullRequestId": prID, "head": head, "why": d.Why}); err != nil {
			return workflow.Result{}, err
		}
		w.statusComment(ctx, sc, st, pr, fmt.Sprintf("No review posted for %s: %s", short(head), d.Why))
		// The push that moved the head was signalled while the round ran:
		// that signal, unconsumed until the wait, wakes it at once.
		return waitForPR(st), w.s.SetTaskStatus(ctx, sc.OrganizationID, st, "review", "the pull request moved past the reviewed head")
	case verdictAskCI:
		// As a writing delivery's conductor hears failing checks at its
		// pull request wait (PointPRFeedback); its "next" comes back here.
		v.CIAsked = head
		return w.next(ctx, sc, st, PointPRFeedback, "verdict", render(verdictChecksTmpl, struct{ Repo, Head, Checks string }{
			pr.Repo, short(head), strings.TrimPrefix(d.Why, "failing: ")}))
	case verdictDefer:
		if v.DeferredSince == nil {
			v.DeferredSince = &now
		}
		v.Deferrals++
		if err := w.s.Emit(ctx, sc.OrganizationID, st, EvVerdictDeferred, map[string]any{"pullRequestId": prID, "head": head,
			"why": d.Why, "deferrals": v.Deferrals}); err != nil {
			return workflow.Result{}, err
		}
		w.statusComment(ctx, sc, st, pr, fmt.Sprintf("Reviewed %s; waiting for CI at %s (%s)", short(head), short(head), d.Why))
		// Woken by the sync's checks signal; by the timer at the grace's
		// end, and at the cap, whichever comes first.
		at := v.DeferredSince.Add(w.s.verdictDeferCap(gh))
		if g := in.Gate.GraceLeft; g > 0 && now.Add(g+graceMargin).Before(at) {
			at = now.Add(g + graceMargin)
		}
		st.ReweighAt = &at
		return waitForPR(st), w.s.SetTaskStatus(ctx, sc.OrganizationID, st, "review", "waiting for CI at the reviewed head")
	}
	// A finding dude already commented on inline, still open, is listed in
	// the body, not commented on again (design §6.4). The comments of the
	// review this verdict's claim posted (its own event's, or the COMMENT a
	// downgrade made of it) are not earlier: refreshed, it is the body its
	// submit made.
	var earlier map[string]inlinePost
	if err := w.s.DB.InOrg(ctx, sc.OrganizationID, func(tx pgx.Tx) (err error) {
		earlier, err = earlierPostsTx(ctx, tx, st.TaskID, prID,
			claimID(st, head, d.Event, d.Reason), claimID(st, head, forge.EventComment, d.Reason))
		return err
	}); err != nil {
		return workflow.Result{}, err
	}
	for i := range findings {
		if p, ok := earlier[findings[i].ID]; ok {
			findings[i].earlier = &p
		}
	}
	body, comments, ids := verdictReviewOf(d, head, base, lenses, findings, link)
	// The CI note the review tells its reader, if any. An approval held
	// back by CI (a transient reason) is owed again at H, and reruns as it
	// always did: no note recorded for it.
	note := ""
	if checksDetail != "" && !transientReason(d.Reason) && slices.Contains(d.Notes, checksDetail) {
		note = checksDetail
	}
	posted, err := w.postReview(ctx, sc, st, gh, pr, head, d.Event, d.Reason, body, comments, ids, note)
	if r := (reviewRetry{}); errors.As(err, &r) {
		_ = w.s.SetTaskStatus(ctx, sc.OrganizationID, st, "review", r.Why)
		return workflow.Result{Next: "verdict", State: st, SleepUntil: time.Now().Add(r.After)}, nil
	}
	if err != nil {
		return workflow.Result{}, err
	}
	st.ReweighAt = nil
	if posted != "" {
		v.Posted = posted
		// After the verdict, best effort: dude's threads in step, and an
		// approval of dude's at another commit still standing dismissed.
		w.syncThreads(ctx, sc, st, gh, pr, head)
		// An approval of dude's at H itself stands no longer once a
		// question to the author holds it back.
		if err := w.dismissApprovalsAt(ctx, sc, st, gh, pr, head, "superseded", len(in.Asks) > 0 && posted != forge.EventApprove); err != nil {
			return workflow.Result{}, err
		}
	}
	v.Draft = posted != "" && d.Reason == reasonDraft
	if v.Draft {
		// The time a draft waited is not CI unconfirmed at an open pull
		// request: once ready, the cap and ci_stuck count afresh (R3-1).
		v.DeferredSince, v.Deferrals, v.Stuck = nil, 0, false
	}
	if !transientReason(d.Reason) && !v.Draft || posted == "" {
		// Only an approval held back by CI at H (unrelated red CI, CI not
		// confirmed at the cap or stuck) or by the draft is still owed at
		// H (decision 2): CI's signals, or the pull request marked ready,
		// run the verdict again, and green at H, open, approves.
		v.Due = ""
	}
	line := fmt.Sprintf("%s (%s)", d.Headline, cmp.Or(reviewWord[v.Posted], "not posted"))
	if posted != "" && v.ChecksNoted != "" && !strings.Contains(d.Headline, v.ChecksNoted) {
		line += "; " + v.ChecksNoted
	}
	w.statusComment(ctx, sc, st, pr, line)
	res, err := w.withAskTimer(ctx, sc, st, waitForPR(st))
	if err != nil {
		return workflow.Result{}, err
	}
	return res, w.s.SetTaskStatus(ctx, sc.OrganizationID, st, "review", "dude's review at "+short(head)+": "+cmp.Or(reviewWord[v.Posted], "not posted"))
}

var reviewWord = map[string]string{forge.EventApprove: "approved", forge.EventRequestChanges: "changes requested", forge.EventComment: "commented"}

// postReview claims, submits and reads back the review (design §2.5): the
// event posted ("" when it was abandoned or refused). An ambiguous answer
// keeps the claim, and the step runs again after reviewRecoverDelay to
// look for the review before anything is resubmitted.
func (w *steps) postReview(ctx context.Context, sc workflow.StepContext, st *State, gh *forge.GitHub, pr PullRequestState,
	head, event, reason, body string, comments []forge.ReviewComment, ids []string, note string) (string, error) {
	if gh == nil {
		return "", fmt.Errorf("no forge credential to post the review with")
	}
	org := sc.OrganizationID
	for range 2 { // the second pass is a downgrade of the account's own pull request
		claim := claimID(st, head, event, reason)
		marked := body + "\n\n" + forge.ReviewMarker(st.TaskID, claim)
		base := map[string]any{"claimId": claim, "pullRequestId": pr.ID, "head": head, "event": event}
		claimed, submitted, downgraded, err := w.claimState(ctx, org, st.TaskID, claim)
		if err != nil {
			return "", err
		}
		if submitted {
			// The same review at H: its body edited in place once the CI
			// note it shows is not CI's state there any more.
			if st.Verdict.ChecksNoted != note {
				if err := w.refreshReview(ctx, sc, st, gh, pr, head, claim, marked, comments, note); err != nil {
					return "", err
				}
			}
			return event, nil
		}
		if downgraded {
			body, event = ownPullRequestBody(event, body), forge.EventComment
			continue
		}
		v := st.Verdict
		if v.Lost != claim {
			v.Lost, v.LostSubmits, v.LostLookups = claim, 0, 0
		}
		delay := w.s.reviewRecoverDelay()
		if claimed {
			// An earlier run's answer was lost, or it stopped short: find
			// the review before posting anything, at increasing delays.
			found, ok, err := gh.FindOwnReview(ctx, pr.Slug, pr.Number, st.TaskID, claim, head)
			if err != nil {
				return "", reviewRetry{After: max(forge.RetryAfter(err), reviewRetryDelay(delay, v.LostSubmits, v.LostLookups)),
					Why: "looking for dude's review: " + err.Error()}
			}
			if ok {
				v.settled(note)
				return event, w.submitted(ctx, sc, st, pr, base, found, true, w.reviewPosts(ctx, gh, pr, found.ID, comments, ids))
			}
			if v.LostSubmits > 0 && v.LostLookups+1 < len(reviewLookups) {
				v.LostLookups++
				return "", reviewRetry{After: reviewRetryDelay(delay, v.LostSubmits, v.LostLookups),
					Why: fmt.Sprintf("dude's review not found yet (lookup %d of %d): looking again before resubmitting", v.LostLookups, len(reviewLookups))}
			}
		} else if err := w.s.Emit(ctx, org, st, EvReviewClaimed, base); err != nil {
			return "", err
		}
		// /pulls/files has no ref: the head must be H as the diff is read.
		now, err := gh.Head(ctx, pr.Slug, pr.Number)
		if err != nil {
			return "", workflow.Wait{After: readyGateRetry, Why: "reading the head before the review: " + err.Error()}
		}
		if now != head {
			return "", w.s.Emit(ctx, org, st, EvReviewAbandoned, map[string]any{"claimId": claim, "pullRequestId": pr.ID,
				"head": head, "why": "head_moved", "githubHead": now})
		}
		diff, err := gh.PullDiffLines(ctx, pr.Slug, pr.Number)
		if err != nil {
			return "", workflow.Wait{After: readyGateRetry, Why: "reading the diff before the review: " + err.Error()}
		}
		now, err = gh.Head(ctx, pr.Slug, pr.Number)
		if err != nil {
			return "", workflow.Wait{After: readyGateRetry, Why: "rechecking the head after reading the diff: " + err.Error()}
		}
		if now != head {
			return "", w.s.Emit(ctx, org, st, EvReviewAbandoned, map[string]any{"claimId": claim, "pullRequestId": pr.ID,
				"head": head, "why": "head_moved", "githubHead": now})
		}
		inline, folded := forge.PlaceComments(comments, diff)
		in := forge.SubmitReview{Slug: pr.Slug, Number: pr.Number, CommitID: head, Event: event,
			Body: forge.FoldComments(marked, folded), Comments: inline}
		got, err := gh.SubmitReview(ctx, in)
		if forge.LineNotInDiff(err) {
			// Once, everything folded into the body.
			in.Body, in.Comments = forge.FoldComments(marked, append(inline, folded...)), nil
			got, err = gh.SubmitReview(ctx, in)
		}
		switch {
		case err == nil:
			v.settled(note)
			return event, w.submitted(ctx, sc, st, pr, base, got, false, w.reviewPosts(ctx, gh, pr, got.ID, comments, ids))
		case forge.OwnPullRequest(err) && event != forge.EventComment:
			if err := w.s.Emit(ctx, org, st, EvReviewDowngraded, map[string]any{"claimId": claim, "pullRequestId": pr.ID,
				"head": head, "from": event, "why": forge.RefusalOwnPullRequest}); err != nil {
				return "", err
			}
			body, event = ownPullRequestBody(event, body), forge.EventComment
			continue
		case forge.Refused(err) && !forge.LineNotInDiff(err):
			var e *forge.Error
			status, msg := 0, err.Error()
			if errors.As(err, &e) {
				status = e.Status
			}
			return "", w.s.Emit(ctx, org, st, EvReviewFailed, map[string]any{"claimId": claim, "pullRequestId": pr.ID,
				"head": head, "status": status, "message": msg})
		}
		// Ambiguous: GitHub may hold it. The claim stays; never resubmitted
		// blindly: looked for first, at increasing delays.
		v.LostSubmits++
		v.LostLookups = 0
		return "", reviewRetry{After: max(forge.RetryAfter(err), reviewRetryDelay(delay, v.LostSubmits, 0)),
			Why: "GitHub's answer to dude's review was lost: " + err.Error()}
	}
	return "", nil
}

// refreshReview edits the body of the review submitted under claim at
// head to marked (its marker kept), the comments its submit folded folded
// into it again as the submit did: the CI note it showed is not CI's
// state at head any more (note, "" for none). The review is found by its
// marker; a body GitHub already holds is not sent again, and an ambiguous
// answer is retried at the claim's increasing delays, never by posting
// another review. Refused, it is logged and left as it was.
func (w *steps) refreshReview(ctx context.Context, sc workflow.StepContext, st *State, gh *forge.GitHub, pr PullRequestState,
	head, claim, marked string, comments []forge.ReviewComment, note string) error {
	v := st.Verdict
	if v.Lost != claim {
		v.Lost, v.LostSubmits, v.LostLookups = claim, 0, 0
	}
	retry := func(err error, what string) error {
		v.LostSubmits++
		return reviewRetry{After: max(forge.RetryAfter(err), reviewRetryDelay(w.s.reviewRecoverDelay(), v.LostSubmits, 0)),
			Why: what + ": " + err.Error()}
	}
	found, ok, err := gh.FindOwnReview(ctx, pr.Slug, pr.Number, st.TaskID, claim, head)
	if err != nil {
		return retry(err, "looking for dude's review to refresh")
	}
	if !ok {
		// Not on GitHub as dude's (deleted, or another account's now):
		// nothing to edit, and nothing posted in its place. Tried once for
		// this change of CI: the note is taken as the one now standing.
		slog.Warn("dude's review to refresh not found", "pr", pr.ID, "claim", claim)
		v.settled(note)
		return nil
	}
	// /pulls/files has no ref: the head must be H as the diff is read.
	now, err := gh.Head(ctx, pr.Slug, pr.Number)
	if err != nil {
		return retry(err, "reading the head before refreshing dude's review")
	}
	if now != head {
		v.settled(v.ChecksNoted)
		return nil
	}
	// The comments the submit folded into the body, in its order: those
	// whose line is not in the diff, or all of them, the placeable first,
	// when GitHub refused them inline (none posted, as review_submitted
	// recorded them read back). A record that cannot tell (unread) is
	// taken as the diff's word, so no comment is both inline and listed.
	var posted, read bool
	if err := w.s.DB.InOrg(ctx, sc.OrganizationID, func(tx pgx.Tx) (err error) {
		posted, read, err = claimPostedTx(ctx, tx, st.TaskID, claim)
		return err
	}); err != nil {
		return err
	}
	var folded []forge.ReviewComment
	if len(comments) > 0 {
		diff, err := gh.PullDiffLines(ctx, pr.Slug, pr.Number)
		if err != nil {
			return retry(err, "reading the diff before refreshing dude's review")
		}
		now, err = gh.Head(ctx, pr.Slug, pr.Number)
		if err != nil {
			return retry(err, "rechecking the head after refreshing dude's diff")
		}
		if now != head {
			v.settled(v.ChecksNoted)
			return nil
		}
		var inline []forge.ReviewComment
		if inline, folded = forge.PlaceComments(comments, diff); read && !posted {
			folded = append(inline, folded...)
		}
	}
	body := forge.FoldComments(marked, folded)
	// UpdateReview sends only a body and cannot pin the commit. Recheck after
	// all old-head data has been prepared, including the no-comment path, so a
	// moved head never receives a stale refresh write or edit event.
	now, err = gh.Head(ctx, pr.Slug, pr.Number)
	if err != nil {
		return retry(err, "rechecking the head before updating dude's review")
	}
	if now != head {
		v.settled(v.ChecksNoted)
		return nil
	}
	// A body GitHub already holds is not sent again; one an ambiguous
	// answer left there is recorded edited all the same.
	edited := v.LostSubmits > 0
	if strings.TrimSpace(found.Body) != strings.TrimSpace(body) {
		switch err := gh.UpdateReview(ctx, pr.Slug, pr.Number, found.ID, body); {
		case err == nil:
			edited = true
		case forge.Refused(err):
			// Left as it was, and not tried again until CI moves.
			slog.Warn("GitHub refused to edit dude's review", "pr", pr.ID, "review", found.ID, "error", err)
			edited = false
		default:
			return retry(err, "GitHub's answer to refreshing dude's review was lost")
		}
	}
	if edited {
		if err := w.s.Emit(ctx, sc.OrganizationID, st, EvReviewEdited, map[string]any{"claimId": claim, "reviewId": found.ID,
			"pullRequestId": pr.ID, "head": head, "why": "checks: " + cmp.Or(note, "passing")}); err != nil {
			return err
		}
	}
	v.settled(note)
	return nil
}

// reviewPosts is review_submitted's record of the review's inline
// comments read back from GitHub (the submit's answer has none):
// postedComments (the findings unmatched, all of them when unreadable,
// have their threads not kept in step). "unread" says the record cannot
// be trusted to tell which were posted inline: the read failed, or a
// comment GitHub holds matched none of them.
func (w *steps) reviewPosts(ctx context.Context, gh *forge.GitHub, pr PullRequestState, reviewID int64, comments []forge.ReviewComment, ids []string) map[string]any {
	if len(comments) == 0 {
		return nil
	}
	got, err := gh.ReviewComments(ctx, pr.Slug, pr.Number, reviewID)
	if err != nil {
		slog.Warn("reading dude's review comments back failed", "pr", pr.ID, "review", reviewID, "error", err)
	}
	out := postedComments(got, comments, ids)
	if posts, _ := out["comments"].([]inlinePost); err != nil || len(posts) < len(got) {
		out["unread"] = true
	}
	return out
}

// submitted records the review GitHub holds, then reads the pull request
// back so its reviews show dude's.
func (w *steps) submitted(ctx context.Context, sc workflow.StepContext, st *State, pr PullRequestState, base map[string]any,
	got forge.SubmittedReview, recovered bool, posts map[string]any) error {
	payload := map[string]any{"reviewId": got.ID, "url": got.URL}
	maps.Copy(payload, posts)
	for k, v := range base {
		payload[k] = v
	}
	if recovered {
		payload["recovered"] = true
	}
	if err := w.s.Emit(ctx, sc.OrganizationID, st, EvReviewSubmitted, payload); err != nil {
		return err
	}
	if w.s.SyncPullRequest != nil {
		if err := w.s.SyncPullRequest(ctx, sc.OrganizationID, pr.ID); err != nil {
			slog.Warn("reading the pull request back after dude's review failed", "pr", pr.ID, "error", err)
		}
	}
	return nil
}

// ownPullRequestBody is the verdict's body posted as a COMMENT because
// GitHub refused event on the account's own pull request.
func ownPullRequestBody(event, body string) string {
	return "dude cannot " + strings.ToLower(strings.ReplaceAll(event, "_", " ")) +
		" a pull request its own account opened: its verdict, as a comment.\n\n" + body
}

// claimState says whether claim was made, whether its review was
// submitted (or the claim closed: refused), and whether GitHub refused it
// as the account's own pull request (posted as a COMMENT's claim instead).
func (w *steps) claimState(ctx context.Context, org, taskID, claim string) (claimed, done, downgraded bool, err error) {
	err = w.s.DB.InOrg(ctx, org, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM events WHERE task_id = $1 AND event_type = $2 AND payload->>'claimId' = $6),
			EXISTS (SELECT 1 FROM events WHERE task_id = $1 AND event_type IN ($3, $4) AND payload->>'claimId' = $6),
			EXISTS (SELECT 1 FROM events WHERE task_id = $1 AND event_type = $5 AND payload->>'claimId' = $6)`,
			taskID, EvReviewClaimed, EvReviewSubmitted, EvReviewFailed, EvReviewDowngraded, claim).Scan(&claimed, &done, &downgraded)
	})
	return claimed, done, downgraded, err
}

// statusComment keeps the one status comment on the pull request (design
// §4.5): created once, then edited, only when its words change. Failures
// are logged; the review is the record.
func (w *steps) statusComment(ctx context.Context, sc workflow.StepContext, st *State, pr PullRequestState, line string) {
	v := st.Verdict
	body := "dude's review of this pull request — " + line + "\n\n"
	if v.DismissRefused != "" {
		body += v.DismissRefused + "\n\n"
	}
	body += forge.VerdictMarker(st.TaskID)
	sum := sha256.Sum256([]byte(body))
	hash := hex.EncodeToString(sum[:8])
	if v.Status == hash {
		return
	}
	id := v.CommentID
	posted, edited, err := w.s.postVerdict(ctx, sc.OrganizationID, w.forges, pr.Slug, pr.Number, st.TaskID, &id, body)
	payload := map[string]any{"pullRequestId": pr.ID, "repo": pr.Repo, "number": pr.Number, "head": v.Due, "edited": edited}
	if err != nil {
		slog.Warn("dude's review status comment failed", "pr", pr.ID, "error", err)
		payload["error"] = err.Error()
	} else {
		v.CommentID, v.Status = posted.CommentID, hash
		payload["commentId"], payload["url"] = posted.CommentID, posted.URL
	}
	_ = w.s.Emit(ctx, sc.OrganizationID, st, EvPullRequestVerdictCommented, payload)
}

// lensOutcomesTx is, at head in repo, the lenses whose latest review Run
// of the attempt failed or was aborted (unfinished), and those whose latest
// completed (lenses).
func lensOutcomesTx(ctx context.Context, tx pgx.Tx, st *State, repo, head string) (unfinished, lenses []string, err error) {
	rows, err := tx.Query(ctx, `SELECT DISTINCT ON (k.category) k.category, k.status::text FROM runs k WHERE `+reviewedFrom+`
		AND k.replaced_by IS NULL AND k.category IS NOT NULL AND k.base_refs->>$3 = $4 ORDER BY k.category, k.created_at DESC, k.id DESC`,
		st.TaskID, st.Attempt, repo, head)
	if err != nil {
		return nil, nil, err
	}
	var category, status string
	_, err = pgx.ForEachRow(rows, []any{&category, &status}, func() error {
		switch status {
		case "failed", "aborted":
			unfinished = append(unfinished, category)
		case "completed":
			lenses = append(lenses, category)
		}
		return nil
	})
	return unfinished, lenses, err
}

// incompleteFindingsTx is the attempt's findings, each with whether it was
// checked at H. A finding raised at H is checked by its own raising Run
// (r): a completed, unreplaced review Run of its category at H, judging it
// still. An earlier one needs an explicit judgement at H (j): the newest
// such Run of its category must list it in finding_ids (what it was given
// to judge; the findings it raised are not there) with fixed or still.
// Simply having run the category at H is not proof it checked an old one.
// Besides the open ones (and those fixed at H), it has the findings the
// conductor kept as a suggestion (keptSuggestion), with their note in
// Kept: they hold nothing, and the review lists them; a conductor's
// wrong or duplicate dismissal is withdrawn and left out.
func incompleteFindingsTx(ctx context.Context, tx pgx.Tx, st *State, repo, head string) ([]verdictFinding, error) {
	rows, err := tx.Query(ctx, `SELECT f.id, f.severity::text, f.title, f.description, f.suggested_fix, COALESCE(f.acceptance, ''),
		COALESCE(f.file, ''), COALESCE(f.line, 0), COALESCE(f.trivial, false), f.introduced,
		COALESCE(j.judgement, '') <> '' OR r.id IS NOT NULL,
		COALESCE(NULLIF(j.judgement, ''), CASE WHEN r.id IS NOT NULL THEN 'still' END, ''),
		CASE WHEN f.status = 'accepted' THEN COALESCE(f.resolution_note, '') ELSE '' END
		FROM review_findings f LEFT JOIN runs r ON r.id = f.run_id AND r.task_id = $1 AND r.attempt = $2
			AND r.phase = 'review' AND r.status = 'completed' AND r.replaced_by IS NULL AND r.base_refs->>$3 = $4
			AND r.category IS NOT DISTINCT FROM f.category
		LEFT JOIN LATERAL (
			SELECT k.id, CASE WHEN f.id = ANY(k.finding_ids) AND k.verdicts->>f.id IN ('fixed', 'still')
				THEN k.verdicts->>f.id ELSE '' END AS judgement
			FROM runs k WHERE k.task_id = $1 AND k.attempt = $2 AND k.phase = 'review'
			AND k.status = 'completed' AND k.replaced_by IS NULL AND k.base_refs->>$3 = $4
			AND k.category IS NOT DISTINCT FROM f.category
			ORDER BY k.created_at DESC, k.id DESC LIMIT 1
		) j ON true WHERE f.task_id = $1 AND (f.status = 'open' OR f.status = 'resolved' AND j.judgement = 'fixed'
			OR f.status = 'accepted' AND starts_with(COALESCE(f.resolution_note, ''), $5))
		AND `+strings.ReplaceAll(thisAttempt, "review_findings.run_id", "f.run_id")+` AND COALESCE(f.repo, $3) = $3
		ORDER BY f.created_at, f.id`, st.TaskID, st.Attempt, repo, head, DismissedByConductor)
	if err != nil {
		return nil, err
	}
	findings, err := pgx.CollectRows(rows, pgx.RowToStructByPos[verdictFinding])
	// Of the conductor's dismissals, only those kept as a suggestion are
	// the review's to show: a wrong or duplicate one is withdrawn.
	return slices.DeleteFunc(findings, func(f verdictFinding) bool {
		_, _, kept := f.suggestion()
		return f.Kept != "" && !kept
	}), err
}

// awaitReviewOnly is a review-only task's pull request wait: no fixer.
// The pull request's end ends the task; CI's signals run a verdict still
// due at the head GitHub shows; everything else is context for the next
// round (PR 5), and wakes nobody here.
func (w *steps) awaitReviewOnly(ctx context.Context, sc workflow.StepContext, st *State) (workflow.Result, error) {
	ended, rerun, recheck, checks := prEnded(sc), false, false, false
	for _, sig := range sc.Signals {
		if sig.Name != SignalPRFeedback {
			continue
		}
		var s forge.Signal
		if json.Unmarshal(sig.Payload, &s) != nil {
			continue
		}
		switch {
		case s.Kind == "terminal":
			ended = true
		case s.Kind == SignalKindRecheck:
			recheck = true
		case s.Kind == "ci_stuck":
			if st.Verdict != nil {
				st.Verdict.Stuck = true
			}
			rerun = true
		case s.Kind == "readiness", slices.ContainsFunc(s.Feedback, isChecks):
			rerun, checks = true, true
		}
	}
	if st.ReweighAt != nil && (len(sc.Signals) == 0 || !time.Now().Before(*st.ReweighAt)) {
		rerun = true
	}
	// Before anything is written: a close's grace runs the step again.
	var states []PullRequestState
	if ended {
		var err error
		if states, err = w.endStates(ctx, sc, st); err != nil {
			return workflow.Result{}, err
		}
	}
	// Questions to the author past their timeout, on dude's clock (design
	// §7.6): a finding's withdrawn, the verdict weighed again; the next
	// one's due time wakes this wait, no agent running.
	expired, askDue, err := w.expireAuthorAsks(ctx, sc, st)
	if err != nil {
		return workflow.Result{}, err
	}
	recheck = recheck || expired
	if ended {
		if res, finished, err := w.pullRequestEnded(ctx, sc, st, states); err != nil || finished {
			return res, err
		}
	}
	// The author's push (design §6.1): every head dude did not review is
	// theirs here. Its stale approval goes at once; the next round after
	// the debounce. (A re-request of dude's review at the same head reaches
	// no wait yet: the sync does not surface review_requested; PR 7.)
	if len(st.PullRequestIDs) > 0 {
		states, err := w.s.PullRequestStates(ctx, sc.OrganizationID, st.PullRequestIDs[:1])
		if err != nil {
			return workflow.Result{}, err
		}
		var pr PullRequestState
		if len(states) > 0 {
			pr = states[0]
		}
		// A draft is a live pull request too: its push dismisses the stale
		// approval at once, and its round runs (the verdict comments on a
		// draft rather than approving).
		live := (pr.State == forge.StateOpen || pr.State == forge.StateDraft) && pr.HeadSHA != ""
		if st.RoundDueAt != nil && (!live || pr.HeadSHA != st.RoundDueHead) {
			// The head the round was owed at is gone (a revert, the pull
			// request closed): no round there, and no wake on its past due
			// time. A newer head arms its own below.
			st.RoundDueAt, st.RoundDueHead = nil, ""
		}
		if live {
			if pr.HeadSHA != st.reviewedHead(pr.Repo) {
				gh, err := w.forges.For(ctx, sc.OrganizationID)
				if err != nil {
					return workflow.Result{}, err
				}
				var settings forge.Settings
				if gh != nil {
					settings = gh.Settings
				}
				if err := w.newHead(ctx, sc, st, gh, pr, settings); err != nil {
					return workflow.Result{}, err
				}
				if st.RoundDueAt != nil && st.RoundDueHead == pr.HeadSHA && !time.Now().Before(*st.RoundDueAt) {
					return w.startRound(ctx, sc, st, pr)
				}
			} else if recheck && st.Verdict != nil && st.RoundDueAt == nil {
				// The conductor withdrew a finding: the verdict again at the
				// head reviewed, no new round (its claim names the event).
				st.Verdict.Due, rerun = pr.HeadSHA, true
			} else if v := st.Verdict; v != nil && v.Draft && v.Due == pr.HeadSHA {
				// The draft's COMMENT stands at the head: the verdict again
				// once it is marked ready, never on a wake while a draft.
				rerun = pr.State == forge.StateOpen
			} else if v := st.Verdict; checks && v != nil && v.Due == "" && v.ChecksNoted != "" && st.RoundDueAt == nil {
				// The review posted at the head told its reader CI was not
				// passing there, and CI moved: the verdict again at that
				// head, no new round. The same claim edits the review's
				// body in place (refreshReview).
				v.Due = pr.HeadSHA
			}
		}
	}
	if rerun && st.Verdict != nil && st.Verdict.Due != "" {
		return workflow.Result{Next: "verdict", State: st}, nil
	}
	// A verdict still owed keeps its timer (the grace's end, the cap):
	// a signal that did not run it never leaves it waiting on signals alone.
	if st.Verdict == nil || st.Verdict.Due == "" {
		st.ReweighAt = nil
	}
	res := waitForPR(st)
	if st.RoundDueAt != nil && (res.SleepUntil.IsZero() || st.RoundDueAt.Before(res.SleepUntil)) {
		// The debounce's end wakes the wait, signal or none.
		res.SleepUntil = *st.RoundDueAt
	}
	if !askDue.IsZero() && (res.SleepUntil.IsZero() || askDue.Before(res.SleepUntil)) {
		res.SleepUntil = askDue
	}
	return res, nil
}
