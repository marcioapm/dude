package delivery

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"

	"github.com/marciomartins/dude/orchestrator/internal/db"
	"github.com/marciomartins/dude/orchestrator/internal/forge"
	"github.com/marciomartins/dude/orchestrator/internal/ledger"
)

// GitHub actions dude takes on a task's pull request for one of its agents
// (agents never hold a token): ask for reviews, resolve a review thread,
// mark a draft ready, re-run failed checks, write the conductor's section
// of the description. Each is one of the task's own pull requests; each is
// recorded as pull_request.action by the Run that asked. Like a reply
// (reply.go), an action is checked in a transaction, done on GitHub with
// none open, then recorded.

// PR actions.
const (
	ActionRequestReview = "request_review"
	ActionResolveThread = "resolve_thread"
	ActionMarkReady     = "mark_ready"
	ActionRerunChecks   = "rerun_failed_checks"
	ActionNote          = "pull_request_note"
)

// PRAction is an agent's request.
type PRAction struct {
	Action string
	// The pull request: its number, repo#number, owner/repo#number or URL.
	PR string
	// request_review: whom to ask, GitHub logins; Again takes back and makes
	// again the requests still pending.
	Logins []string
	Again  bool
	// resolve_thread: the thread, by GitHub's node id (PRRT_…) or by the
	// feedback id of a comment in it (line-comment-…).
	Thread string
	// pull_request_note: the conductor's section of the description.
	Text string
	// rerun_failed_checks: evidence was given (InfraAsked), and what
	// VerifyInfraEvidence verified of it before the call's transaction;
	// nil when a rerun within RerunsAllowed was left then.
	InfraAsked bool
	Infra      *VerifiedInfra
}

// PRActionCheck is an action checked and not yet done.
type PRActionCheck struct {
	ref          RunRef
	action       string
	prID         string
	repo, slug   string
	number       int
	nodeID, head string
	logins       []string
	again        bool
	thread       string
	note         string
	checks       []forge.Check
	// rerun_failed_checks: the event claiming the head, and the evidence
	// of its infrastructure rerun when it is that.
	claim string
	infra *VerifiedInfra
	// A fixer's resolution, held (EvAnswerHeld, its event id): nothing is
	// done on GitHub (CheckPRActionTx).
	heldID string
	// The held resolution dude did for a fixer (PostFixerAnswers): its
	// EvAnswerHeld id, named in its record.
	answerID string
}

// prActors are who may take which action: the conductor all, a fixer
// answering pull request feedback only resolve_thread, on a thread of its
// own batch, held until its fix is published.
func prActionAllowed(role, phase, action string) bool {
	switch {
	case role == RoleConductor && phase == "":
		return true
	case phase == PhaseFix:
		return action == ActionResolveThread
	}
	return false
}

// CheckPRActionTx is the check, under the task's Chat lock: the caller may
// take it, the pull request is one of its task's and open, and what it
// names is that pull request's.
func CheckPRActionTx(ctx context.Context, tx pgx.Tx, ref RunRef, gh *forge.GitHub, in PRAction) (PRActionCheck, error) {
	if err := LockChat(ctx, tx, ref.TaskID); err != nil {
		return PRActionCheck{}, err
	}
	caller, err := actingRunTx(ctx, tx, ref)
	if err != nil {
		return PRActionCheck{}, err
	}
	if !prActionAllowed(caller.role, caller.phase, in.Action) {
		return PRActionCheck{}, refusef(rNotYoursDoTaskConductorActs, in.Action)
	}
	c := PRActionCheck{ref: ref, action: in.Action}
	// A review-only task leaves the author's pull request as it is: only a
	// rerun of failed checks, which changes no code. Its own threads
	// (resolve_thread) come with its GitHub review.
	if in.Action != ActionRerunChecks {
		if err := RefuseReviewOnlyPRActionTx(ctx, tx, ref.TaskID, in.Action); err != nil {
			return c, err
		}
	}
	if caller.role == RoleConductor {
		var live bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM runs r WHERE r.id = $1 AND r.task_id = $2 AND `+LiveConductor+`
			AND NOT COALESCE(`+Ending+`, false))`, ref.RunID, ref.TaskID).Scan(&live); err != nil {
			return c, err
		}
		if !live {
			return c, refuseText(rYouAreNoLongerThisTask4)
		}
	} else {
		// A fixer: scoped to its batch's line comments, from dude's own
		// records, before any GitHub read; then held (holdAnswerTx).
		if caller.ended() {
			return c, refusef(rYourRunActsOnNothing, caller.status)
		}
		var batch []string
		for _, id := range caller.batch {
			if forge.LineCommentID(id) != 0 {
				batch = append(batch, id)
			}
		}
		if len(batch) == 0 {
			return c, refuseText(rYouResolveOnlyReviewThreadsIn)
		}
		// A thread is named by its comment's feedback id: a GitHub node id
		// (PRRT_…) cannot be told to be the batch's without asking GitHub.
		if !slices.Contains(batch, strings.TrimSpace(in.Thread)) {
			return c, refusef(rNotThreadInYourFeedbackYou, strings.TrimSpace(in.Thread))
		}
	}
	owner, repo, number, err := parsePR(in.PR)
	if err != nil {
		return c, err
	}
	var url, state string
	var nodeID, head *string
	var checks []byte
	var adopted bool
	prID, err := taskPullRequest(ctx, tx, ref.TaskID, number, owner, repo)
	if err == nil {
		err = tx.QueryRow(ctx, `SELECT pr.id, r.name, r.url, pr.state::text, pr.node_id, pr.head_sha, pr.checks_json, pr.adopted
			FROM pull_requests pr JOIN repositories r ON r.id = pr.repository_id
			WHERE pr.id = $1`, prID).Scan(&c.prID, &repo, &url, &state, &nodeID, &head, &checks, &adopted)
	}
	if db.IsNotFound(err) {
		return c, refusef(rNotPullRequestYourTaskYou, in.PR)
	}
	if err != nil {
		return c, err
	}
	if state != forge.StateOpen && state != forge.StateDraft {
		return c, refusef(rThereNothingDoOn, repo, number, state)
	}
	c.repo, c.number, c.slug = repo, number, forge.SlugFromURL(url)
	if gh == nil || c.slug == "" {
		return c, refusef(rNotOnGithubDudeConnected, repo, number)
	}
	if nodeID != nil {
		c.nodeID = *nodeID
	}
	if head != nil {
		c.head = *head
	}
	_ = json.Unmarshal(checks, &c.checks)
	switch in.Action {
	case ActionRequestReview:
		c.again = in.Again
		for _, l := range in.Logins {
			if l = strings.TrimPrefix(strings.TrimSpace(l), "@"); l != "" && !slices.Contains(c.logins, l) {
				c.logins = append(c.logins, l)
			}
		}
		switch {
		case len(c.logins) == 0:
			return c, refuseText(rNameWhomAskLogins)
		case len(c.logins) > maxReviewLogins:
			return c, refusef(rAskAtMostPeopleAtOnce, maxReviewLogins)
		}
	case ActionResolveThread:
		c.thread = strings.TrimSpace(in.Thread)
		if c.thread == "" {
			return c, refuseText(rNameThreadItsIdPrrtOr)
		}
		if caller.phase == PhaseFix {
			// Its fix is not on the pull request while it runs: held, and
			// resolved by dude once it is (PostFixerAnswers).
			c.heldID, err = holdAnswerTx(ctx, tx, ref, heldAnswer{Kind: answerResolve, Repo: repo, Number: number, PRID: c.prID, Thread: c.thread})
			if err != nil {
				return c, err
			}
		}
	case ActionMarkReady:
		if state != forge.StateDraft {
			return c, refusef(rNotDraft, repo, number)
		}
		if c.nodeID == "" {
			return c, refusef(rDudeHasNoGraphqlIdFor, repo, number)
		}
	case ActionRerunChecks:
		failed := 0
		for _, ch := range c.checks {
			if ch.Failed() && ch.RunID != 0 {
				failed++
			}
		}
		if failed == 0 {
			return c, refusef(rNoFailedCheckOnHeadThat, repo, number)
		}
		// Once per head, whoever asked, plus what people granted: CI that
		// fails again on the same commit is a fix's to answer, but for one
		// infrastructure rerun, its evidence verified before this
		// transaction (VerifyInfraEvidence): no log is read here. A claim
		// GitHub refused outright is released (DoPRAction) and counts no more.
		n, allowed, h, err := headRerunsTx(ctx, tx, ref.TaskID, repo, number, c.head)
		if err != nil {
			return c, err
		}
		v := in.Infra
		if v != nil && (v.repo != repo || v.number != number || v.head != c.head) {
			return c, refusef(rInfraHeadMoved, repo, number)
		}
		payload := map[string]any{"action": ActionRerunChecks, "repo": repo, "number": number, "head": c.head, "claimed": true}
		if n >= allowed {
			switch {
			case v == nil && in.InfraAsked:
				// A rerun within RerunsAllowed was left when the log would
				// have been read, and is spent now.
				return c, refusef(rInfraReadAgain, repo, number)
			case v == nil && h.InfraUsed:
				return c, refusef(rInfraRerunUsed, repo, number)
			case v == nil:
				return c, refusef(rFailedChecksOnWereRunAgain, repo, number)
			}
			if err := infraRerunAllowed(repo, number, h, c.checks, v.checkID, time.Now()); err != nil {
				return c, err
			}
			c.infra = v
			payload["infrastructure"] = map[string]any{"checkId": v.checkID, "line": v.line}
		}
		// The claim commits before GitHub is called; Chat's lock serializes this check.
		claim, err := ledger.Append(ctx, tx, ledger.Event{Type: EvPullRequestAction, OrganizationID: ref.Org, ProjectID: ref.ProjectID,
			TaskID: ref.TaskID, RunID: ref.RunID, ActorType: ledger.ActorAgent, ActorID: ref.RunID,
			Source: ledger.SourceOrchestrator, CorrelationID: ref.TaskID, Payload: payload})
		if err != nil {
			return c, err
		}
		c.claim = claim
	case ActionNote:
		// dude writes its sections only into a description it opened, as
		// the Verification and Review sections (refreshBodies): a pull
		// request it took over is its author's.
		if adopted {
			return c, refusef(rNoteNotDudesPullRequest, repo, number)
		}
		if c.note, err = conductorNote(in.Text); err != nil {
			return c, err
		}
	default:
		return c, refusef(rNoPullRequestAction, in.Action)
	}
	return c, nil
}

func (c PRActionCheck) PullRequestID() string { return c.prID }

// Held says the action is a fixer's resolution, held (EvAnswerHeld): it is
// not done on GitHub.
func (c PRActionCheck) Held() bool { return c.heldID != "" }

// conductorNote is the conductor's text as its section holds it, or a
// Refusal: not empty, at most pullRequestNoteMax bytes, and no HTML
// comment in it, since dude's markers are HTML comments (one could end the
// section or pass for dude's own, and one left open hides the rest of the
// description); a fence it leaves open is closed, so the section's end
// marker stays a marker.
func conductorNote(text string) (string, error) {
	text = strings.TrimSpace(strings.ReplaceAll(text, "\r\n", "\n"))
	switch {
	case text == "":
		return "", refuseText(rNoteTextRequired)
	case len(text) > pullRequestNoteMax:
		return "", refusef(rNoteAtMostBytes, pullRequestNoteMax)
	case strings.Contains(text, "<!--"):
		return "", refuseText(rNoteNoMarkers)
	}
	if fence := UnclosedFence(text); fence != "" {
		text += "\n" + fence
	}
	return text, nil
}

// pullRequestNoteMax bounds the conductor's section of a description.
const pullRequestNoteMax = 4000

// The hidden lines around the conductor's section of a description it
// writes (pull_request_note): what lies between them is the conductor's.
// conductorStart is forge.ReplyMarker's literal on purpose: both say the
// conductor wrote what they mark. A description is no feedback, and its
// section ends in conductorEnd, so forge.Own never reads it as a reply.
const (
	conductorStart = forge.ReplyMarker
	conductorEnd   = "<!-- /dude:conductor -->"
)

// replaceConductorNote puts note between the conductor's markers in body
// (replaceMarked): a person's text and dude's other sections are kept.
func replaceConductorNote(body, note string) string {
	return replaceMarked(body, conductorStart, conductorEnd, conductorStart+"\n"+note+"\n"+conductorEnd)
}

// maxReviewLogins bounds one request_review.
const maxReviewLogins = 10

// PRActionDone is what GitHub did.
type PRActionDone struct {
	// request_review: whom GitHub was asked to notify now, and who may not
	// review; Already: those whose request was pending, not notified.
	// Again: those of Asked whose pending request was taken back first.
	Asked, Refused, Again []string
	Already               []AlreadyAsked
	// GitHub's own words when it refused some of them.
	Why string
	// Rerun: failed checks GitHub was asked to run again; Running: those
	// whose workflow run GitHub said was already running.
	Rerun, Running int
	Thread         string
	// pull_request_note: the description as GitHub has it now.
	Body string
}

// AlreadyAsked is a reviewer whose request was pending when they were to be
// asked, and since when (nil when GitHub did not say).
type AlreadyAsked struct {
	Login   string     `json:"login"`
	AskedAt *time.Time `json:"askedAt,omitempty"`
}

// ReviewAlreadyAsked is request_review's word on them to the agent.
const ReviewAlreadyAsked = "alreadyAsked were not asked now: their request is still pending, no review since, and GitHub does not notify an already-asked reviewer again. Should they show no sign of working on it, again asks them anew"

// requestReview asks for the reviews and says what became of each login:
// GitHub answers a request for a reviewer already asked as it does any
// other, so who is pending is read first.
func requestReview(ctx context.Context, gh *forge.GitHub, c PRActionCheck) (PRActionDone, error) {
	var done PRActionDone
	pending, err := gh.PendingReviewers(ctx, c.slug, c.number)
	if err != nil {
		return done, refusef(rPendingReviewersUnread, c.repo, c.number, err)
	}
	named, already := forge.SplitPending(c.logins, pending)
	if c.again {
		// Checked as the new ones are: the request of one who may no longer
		// review is not taken back.
		named, already = append(named, already...), nil
	}
	// Collaborators only: GitHub refuses a review request of anyone else,
	// and asking first says who. It has no such read for a team: only the
	// request says if one may not, and so one asked again can be lost
	// (askAgain).
	var ask []string
	for _, l := range named {
		may := !forge.OthersTeam(c.slug, l)
		if !strings.Contains(l, "/") {
			perm, err := gh.Permission(ctx, c.slug, l)
			if err != nil {
				return done, ghRefusal(err)
			}
			may = perm != "none" && perm != ""
		}
		if may {
			ask = append(ask, l)
		} else {
			done.Refused = append(done.Refused, l)
		}
	}
	// Who is pending, from here on, is to be asked again.
	ask, again := forge.SplitPending(ask, pending)
	if len(ask)+len(again)+len(already) == 0 {
		return done, refusef(rMayNotReviewNotCollaboratorsOn, strings.Join(done.Refused, ", "), c.slug)
	}
	if err := ctx.Err(); err != nil {
		// The caller is gone, and nothing was started for it.
		return done, err
	}
	if len(ask) > 0 {
		failed, unread := askNew(ctx, gh, c, ask, &done)
		if len(failed) > 0 && len(again) > 0 {
			// GitHub is failing: no time to take a request back.
			already, again = append(already, again...), nil
			if done.Why == "" {
				done.Why = failed[len(failed)-1].err.Error()
			}
		}
		if unread {
			done.stands(already)
			logins, err := loginsOf(failed), failed[len(failed)-1].err
			return done, againRefusal(c, &done, "requestUnknown", logins, err, againText(c, rNewReviewRequestUnknown, logins, err))
		}
		if len(done.Asked)+len(again)+len(already) == 0 {
			return done, refusef(rGithubDidNotDo, done.Why)
		}
	}
	done.stands(already)
	if len(again) > 0 {
		if err := askAgain(ctx, gh, c, again, &done); err != nil {
			return done, err
		}
	}
	if len(done.Already) > 0 {
		// Best effort: when they were asked is a help, not the answer.
		at, _ := gh.ReviewRequestedAt(ctx, c.slug, c.number)
		for i, a := range done.Already {
			if t, ok := at[strings.ToLower(a.Login)]; ok {
				done.Already[i].AskedAt = &t
			}
		}
	}
	return done, nil
}

// stands records logins as already asked, their request left pending.
func (d *PRActionDone) stands(logins []string) {
	for _, l := range logins {
		d.Already = append(d.Already, AlreadyAsked{Login: l})
	}
}

// askTimeout bounds askNew's calls to GitHub together, and askAgain's: the
// caller's going away does not end them.
var askTimeout = time.Minute

// askNew asks for the reviews of logins, none of them pending, into done.
// failed are those whose request GitHub failed, not refusing it (a 422),
// whatever became of it; unread says dude cannot tell what did: they are
// then neither asked nor refused in done.
func askNew(ctx context.Context, gh *forge.GitHub, c PRActionCheck, logins []string, done *PRActionDone) (failed []notAsked, unread bool) {
	// Seen through though the caller goes away: GitHub may notify them all
	// the same.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), askTimeout)
	defer cancel()
	asked, not, _ := requestEach(ctx, gh, c.slug, c.number, logins, func(context.Context) error { return nil })
	var refused []notAsked
	for _, n := range not {
		if invalidRequest(n.err) {
			refused = append(refused, n)
		} else {
			failed = append(failed, n)
		}
	}
	made, left, err := readBack(ctx, gh, c, failed)
	done.Asked = append(asked, made...)
	if err == nil {
		refused = append(refused, left...)
	}
	for _, n := range refused {
		done.Refused = append(done.Refused, n.login)
		done.Why = n.err.Error()
	}
	return failed, err != nil
}

// readBack reads who is pending after the requests of not failed, since a
// failed request may have been made: made are those now pending, left those
// who are not. On an error dude cannot tell, and left is all of them.
func readBack(ctx context.Context, gh *forge.GitHub, c PRActionCheck, not []notAsked) (made []string, left []notAsked, err error) {
	if len(not) == 0 {
		return nil, nil, nil
	}
	pending, err := gh.PendingReviewers(ctx, c.slug, c.number)
	if err != nil {
		return nil, not, err
	}
	gone, made := forge.SplitPending(loginsOf(not), pending)
	for _, n := range not {
		if slices.Contains(gone, n.login) {
			left = append(left, n)
		}
	}
	return made, left, nil
}

func loginsOf(not []notAsked) []string {
	var out []string
	for _, n := range not {
		out = append(out, n.login)
	}
	return out
}

// askAgain takes the pending requests of logins back and makes them anew:
// GitHub notifies a reviewer only of a new one. One GitHub would not take
// back stands (done.Already). One taken back and not made again, or that
// dude cannot tell of, is a Refusal, never a success, and is recorded.
func askAgain(ctx context.Context, gh *forge.GitHub, c PRActionCheck, logins []string, done *PRActionDone) error {
	// Seen through though the caller goes away: between the two calls
	// nobody is asked.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), askTimeout)
	defer cancel()
	if err := gh.RemoveReviewers(ctx, c.slug, c.number, logins); err != nil {
		// A failure may still have taken them back: who is pending says.
		pending, rerr := gh.PendingReviewers(ctx, c.slug, c.number)
		if rerr != nil {
			return againRefusal(c, done, "requestUnknown", logins, err, againText(c, rReviewRequestUnknown, logins, err))
		}
		var stand []string
		if logins, stand = forge.SplitPending(logins, pending); len(stand) > 0 {
			done.stands(stand)
			done.Why = err.Error()
		}
		if len(logins) == 0 {
			return nil
		}
	}
	err := gh.RequestReviewers(ctx, c.slug, c.number, logins)
	if err != nil && !invalidRequest(err) {
		err = gh.RequestReviewers(ctx, c.slug, c.number, logins)
	}
	asked, not, _ := splitRefused(ctx, gh, c.slug, c.number, logins, err, func(context.Context) error { return nil })
	made, not, unread := readBack(ctx, gh, c, not)
	asked, left := append(asked, made...), loginsOf(not)
	done.Again, done.Asked = asked, append(slices.Clone(done.Asked), asked...)
	if len(left) == 0 {
		return nil
	}
	if unread != nil {
		err := not[len(not)-1].err
		return againRefusal(c, done, "requestUnknown", left, err, againText(c, rReviewRequestUnknown, left, err))
	}
	// Refused is not worth another call; a failure is.
	var text []string
	var why error
	for _, refused := range []bool{true, false} {
		var gone []string
		for _, n := range not {
			if forge.Refused(n.err) == refused {
				gone, why = append(gone, n.login), n.err
			}
		}
		if len(gone) > 0 {
			msg := rReviewNoLongerRequested
			if refused {
				msg = rReviewRequestNotTaken
			}
			text = append(text, againText(c, msg, gone, why))
		}
	}
	return againRefusal(c, done, "noLongerRequested", left, why, strings.Join(text, ". "))
}

// againText is msg, a refusal of askNew's or askAgain's, about logins: err is GitHub's
// answer for them.
func againText(c PRActionCheck, msg string, logins []string, err error) string {
	return fmt.Sprintf(msg, strings.Join(logins, ", "), c.repo, c.number, err)
}

// againRefusal is a request taken back and not known to be made again, or a
// new one dude cannot tell of: key names logins in its event, and text, which names them, goes on to what
// became of every other login of the call.
func againRefusal(c PRActionCheck, done *PRActionDone, key string, logins []string, why error, text string) error {
	done.Why = why.Error()
	payload := c.reviewPayload(*done)
	payload[key] = logins
	var already []string
	for _, a := range done.Already {
		already = append(already, a.Login)
	}
	for _, of := range []struct {
		said   string
		logins []string
	}{{"Asked in this call", done.Asked}, {"Refused, not asked", done.Refused}, {"Not asked again, their earlier request still pending", already}} {
		if len(of.logins) > 0 {
			text += ". " + of.said + ": " + strings.Join(of.logins, ", ")
		}
	}
	return Refusal{Msg: text, Event: &RefusalEvent{Type: EvPullRequestAction, Payload: payload}}
}

// reviewPayload is request_review's outcome, for its event and its answer.
func (c PRActionCheck) reviewPayload(done PRActionDone) map[string]any {
	payload := map[string]any{"action": c.action, "repo": c.repo, "number": c.number, "head": c.head,
		"logins": db.NonNil(done.Asked), "refused": db.NonNil(done.Refused)}
	if len(done.Already) > 0 {
		payload["alreadyAsked"] = done.Already
	}
	if len(done.Again) > 0 {
		payload["askedAgain"] = done.Again
	}
	if done.Why != "" {
		payload["error"] = done.Why
	}
	return payload
}

// DoPRAction does it on GitHub, with no transaction open. A refusal of
// GitHub's is the agent's to hear; nothing is recorded, but for a rerun
// GitHub refused outright, whose claim the refusal's event releases.
func DoPRAction(ctx context.Context, gh *forge.GitHub, c PRActionCheck) (PRActionDone, error) {
	var done PRActionDone
	if c.Held() {
		return done, nil
	}
	switch c.action {
	case ActionRequestReview:
		return requestReview(ctx, gh, c)
	case ActionResolveThread:
		var t *forge.ReviewThread
		var err error
		if lc := forge.LineCommentID(c.thread); lc != 0 {
			t, err = gh.ThreadOfComment(ctx, c.slug, c.number, lc)
		} else {
			t, err = gh.ReviewThread(ctx, c.slug, c.thread)
		}
		if err != nil {
			return done, ghRefusal(err)
		}
		if t == nil || !strings.EqualFold(t.Repo, c.slug) || t.Number != c.number {
			return done, refusef(rNotReviewThread, c.thread, c.repo, c.number)
		}
		if !t.Resolved {
			if err := gh.ResolveReviewThread(ctx, c.slug, t.ID); err != nil {
				return done, ghRefusal(err)
			}
		}
		done.Thread = t.ID
	case ActionMarkReady:
		if err := gh.MarkReadyForReview(ctx, c.slug, c.nodeID); err != nil {
			return done, ghRefusal(err)
		}
	case ActionRerunChecks:
		n, running, err := gh.RerunFailed(ctx, c.slug, c.checks)
		var unasked *forge.NothingAsked
		if err != nil && n == 0 && (forge.Refused(err) || errors.As(err, &unasked)) {
			// GitHub answered no and ran nothing (a workflow still running,
			// a job too old), or could not be read before anything was
			// asked: the head's rerun is not spent. The release is recorded
			// by the caller as the refusal's event.
			msg := fmt.Sprintf(rGithubRefusedToRunFailedChecksOn, c.repo, c.number, err)
			if !forge.Refused(err) {
				msg = fmt.Sprintf(rGithubCouldNotBeReadNothingRerun, c.repo, c.number, err)
			}
			return done, Refusal{Msg: msg,
				Event: &RefusalEvent{Type: EvPullRequestAction, Payload: map[string]any{"action": ActionRerunChecks,
					"repo": c.repo, "number": c.number, "head": c.head, "released": c.claim}}}
		}
		if err != nil {
			return done, refusef(rGithubReRunFailedChecksOn, c.repo, c.number, err)
		}
		done.Rerun, done.Running = n, running
	case ActionNote:
		// A note is refused rather than taking the room dude's
		// Verification section needs: past prBodyMax GitHub refuses the
		// description whole, every later refresh with it.
		var room int
		body, err := refreshBody(ctx, gh, c.slug, c.number, func(body string) string {
			merged := replaceConductorNote(body, c.note)
			if room = prBodyMax - prBodyMargin - utf8.RuneCountInString(merged); room < 0 {
				return body
			}
			return merged
		})
		if errors.Is(err, errBodyChanged) {
			return done, refusef(rNoteBodyKeepsChanging, c.repo, c.number)
		}
		if err != nil {
			return done, ghRefusal(err)
		}
		if room < 0 {
			return done, refusef(rNoteNoRoom, c.repo, c.number, max(0, utf8.RuneCountInString(c.note)+room))
		}
		done.Body = body
	}
	return done, nil
}

func ghRefusal(err error) error {
	var e *forge.Error
	if errors.As(err, &e) && (forge.Refused(err) || forge.Transient(err)) {
		return refusef(rGithubDidNotDo, err)
	}
	return err
}

// RecordPRActionTx records what was done, by the Run that asked. A fixer's
// held resolution was recorded when checked: it answers that it is held.
func RecordPRActionTx(ctx context.Context, tx pgx.Tx, c PRActionCheck, done PRActionDone) (map[string]any, error) {
	if c.Held() {
		return map[string]any{"action": c.action, "repo": c.repo, "number": c.number, "thread": c.thread,
			"held": AnswerHeldResolve, "answerId": c.heldID}, nil
	}
	payload := map[string]any{"action": c.action, "repo": c.repo, "number": c.number, "head": c.head}
	if c.answerID != "" {
		payload["answerId"], payload["by"] = c.answerID, RoleFixer
	}
	switch c.action {
	case ActionRequestReview:
		payload = c.reviewPayload(done)
	case ActionResolveThread:
		payload["thread"] = done.Thread
	case ActionRerunChecks:
		payload["rerun"] = done.Rerun
		if done.Running > 0 {
			payload["alreadyRunning"] = done.Running
		}
		if c.infra != nil {
			payload["infrastructure"] = map[string]any{"checkId": c.infra.checkID, "line": c.infra.line}
		}
		// The claim written before GitHub was called is this head's record.
		return payload, nil
	case ActionNote:
		payload["note"] = c.note
		// The description as GitHub has it now, a person's edits included.
		if _, err := tx.Exec(ctx, `UPDATE pull_requests SET body = $2, updated_at = now() WHERE id = $1`, c.prID, done.Body); err != nil {
			return payload, err
		}
	}
	_, err := ledger.Append(ctx, tx, ledger.Event{Type: EvPullRequestAction, OrganizationID: c.ref.Org, ProjectID: c.ref.ProjectID,
		TaskID: c.ref.TaskID, RunID: c.ref.RunID, ActorType: ledger.ActorAgent, ActorID: c.ref.RunID,
		Source: ledger.SourceOrchestrator, CorrelationID: c.ref.TaskID, CausationID: c.answerID, Payload: payload})
	if len(done.Already) > 0 {
		// The agent's alone, not the record's.
		payload["note"] = ReviewAlreadyAsked
	}
	return payload, err
}
