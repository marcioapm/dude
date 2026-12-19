package delivery

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5"

	"github.com/marciomartins/dude/orchestrator/internal/forge"
	"github.com/marciomartins/dude/orchestrator/internal/ledger"
)

// What a conducted task's pull requests do that the conductor hears of:
// readiness is dude's notice in Chat; a reviewer's approval and the move
// into ready to merge wake it once each, to decide what comes next; a
// merge or a close wakes it once, to close out.

// EvChatNotice is dude's own line in a task's Chat, in its voice, about
// something that wakes nobody. Payload: {text, about}.
const EvChatNotice = "chat.notice"

// prName is a pull request as a line names it: repo#number.
func prName(g PRGate) string { return fmt.Sprintf("%s#%d", g.Repo, g.Number) }

// readinessLine says which pull requests are ready to merge, or which
// one no longer is and which of its gate's items fail.
func readinessLine(gates []PRGate, ready bool) string {
	var open []string
	for _, g := range gates {
		name := prName(g)
		if !ready && !g.Ready {
			return fmt.Sprintf("%s is no longer ready to merge: %s.", name, failingLine(g))
		}
		open = append(open, name)
	}
	if !ready {
		return "The pull requests are no longer ready to merge."
	}
	verb := "is"
	if len(open) > 1 {
		verb = "are"
	}
	return fmt.Sprintf("%s %s ready to merge: reviewed through its head, checks green, nothing open. Merging is yours.", strings.Join(open, ", "), verb)
}

// failingLine names a gate's failing items, each with what it found.
func failingLine(g PRGate) string {
	var parts []string
	for _, it := range g.Failing() {
		parts = append(parts, it.Key+" ("+it.Detail+")")
	}
	return strings.Join(parts, "; ")
}

// moveReadiness moves the task into ready to merge, or out of it, and
// under the conductor says so in Chat, in the same transaction: a notice
// once per move, waking nobody, naming the gate's failing items when it
// moves out.
func (s *Store) moveReadiness(ctx context.Context, org string, st *State, gates []PRGate, ready bool, open int) error {
	if st.Source.ReviewOnly() {
		// dude delivered nothing here: never ready to merge.
		return nil
	}
	return s.DB.InOrg(ctx, org, func(tx pgx.Tx) error {
		var moved bool
		var err error
		if ready {
			if moved, err = SetTaskStatusTx(ctx, tx, org, st.ProjectID, st.TaskID, "review", "ready_to_merge",
				"the ready gate passes: merging is the only act left"); err == nil && moved {
				err = emitTx(ctx, tx, org, st, EvReadyToMerge, map[string]any{"pullRequests": open})
			}
		} else {
			moved, err = SetTaskStatusTx(ctx, tx, org, st.ProjectID, st.TaskID, "ready_to_merge", "review", "no longer ready to merge")
		}
		if err != nil || !moved || !st.conducted() {
			return err
		}
		// Ready: the conductor decides what comes next, once per gate's
		// heads. A quiet one is not resumed for it; nothing is merged.
		if ready && !st.quiet() {
			if err := readyToMergeWakeTx(ctx, tx, org, st.TaskID, gates); err != nil {
				return err
			}
		}
		about := "ready_to_merge"
		if !ready {
			about = "no_longer_ready"
		}
		payload := map[string]any{"text": readinessLine(gates, ready), "about": about}
		var failing []map[string]any
		for _, g := range gates {
			for _, it := range g.Failing() {
				failing = append(failing, map[string]any{"pr": prName(g), "key": it.Key, "detail": it.Detail})
			}
		}
		if len(failing) > 0 {
			payload["failing"] = failing
		}
		_, err = ledger.Append(ctx, tx, ledger.Event{Type: EvChatNotice, OrganizationID: org, ProjectID: st.ProjectID,
			TaskID: st.TaskID, ActorType: ledger.ActorSystem, ActorID: "dude", Source: ledger.SourceOrchestrator,
			CorrelationID: st.TaskID, Payload: payload})
		return err
	})
}

// readyToMergeLine tells the conductor the gates passed, at which heads.
func readyToMergeLine(gates []PRGate) string {
	var names, heads []string
	for _, g := range gates {
		names = append(names, prName(g))
		heads = append(heads, prName(g)+"@"+short(g.Head))
	}
	return render(readyToMergeTmpl, struct {
		PullRequests, Heads string
		Many                bool
	}{strings.Join(names, ", "), strings.Join(heads, ", "), len(gates) > 1})
}

// readyToMergeWakeTx records the reason to wake the conductor for the task
// moving into ready to merge, keyed by every gate's pull request and head:
// the same heads ready again (out and back in) are not news.
func readyToMergeWakeTx(ctx context.Context, tx pgx.Tx, org, taskID string, gates []PRGate) error {
	var at []string
	for _, g := range gates {
		at = append(at, prName(g)+"@"+g.Head)
	}
	sum := sha256.Sum256([]byte(strings.Join(at, ",")))
	_, err := RecordWakeTx(ctx, tx, org, taskID, "decision", ReadyToMergeKeyPrefix+hex.EncodeToString(sum[:16]), readyToMergeLine(gates))
	return err
}

// ReadyToMergeKeyPrefix starts the key of the ready-to-merge reason.
const ReadyToMergeKeyPrefix = "ready_to_merge:"

// Approval is a reviewer's approval of a pull request, at a head, with
// what the pull request shows as it is read.
type Approval struct {
	Repo, Login, Head string
	Number            int
	Checks, Mergeable string
	Lacks             []string // what the ready gate still lacks, in words
}

// approvalLine tells the conductor who approved, where, and what else the
// pull request shows.
func approvalLine(a Approval) string {
	return render(prApprovedTmpl, struct {
		Login, Repo, Head, Checks, Mergeable, Lacks string
		Number                                      int
	}{a.Login, a.Repo, short(a.Head), a.Checks, a.Mergeable, strings.Join(a.Lacks, "; "), a.Number})
}

// ApprovalTx records the reason to wake a conducted task's conductor for a
// reviewer's approval, keyed by the pull request, head, reviewer and
// verdict: every sync, webhook or sweep that reads it records it once. The
// caller decides a conductor, not a quiet one, decides the delivery, as
// for CloseOutTx; a person's Stop holds it as every reason is held. A
// review-only task records nothing: dude delivered nothing there, and it
// is never ready to merge (moveReadiness).
func ApprovalTx(ctx context.Context, tx pgx.Tx, org, taskID string, a Approval) (bool, error) {
	if _, reviewOnly, err := reviewOnlyTx(ctx, tx, taskID); err != nil || reviewOnly {
		return false, err
	}
	key := fmt.Sprintf("%s%s#%d@%s:%s:APPROVED", ApprovalKeyPrefix, a.Repo, a.Number, a.Head, strings.ToLower(a.Login))
	sum := sha256.Sum256([]byte(key))
	return RecordWakeTx(ctx, tx, org, taskID, "decision", ApprovalKeyPrefix+hex.EncodeToString(sum[:16]), approvalLine(a))
}

// ApprovalKeyPrefix starts the key of ApprovalTx's reasons: the rest is a
// digest, of fixed length, as the key is in a unique index.
const ApprovalKeyPrefix = "pr_approved:"

// closeOutLine tells the conductor repo#number ended (state merged or
// closed) and what to do about it.
func closeOutLine(repo string, number int, state string) string {
	return render(prEndedTmpl, struct {
		Repo   string
		Number int
		Merged bool
	}{repo, number, state == forge.StateMerged})
}

// CloseOutTx records the reason to wake a conducted task's conductor for
// one pull request that ended (merged or closed; any other state records
// nothing): keyed by the pull request and how it ended, so every sync that
// sees it records it once. The pull request syncer records it as it reads
// the end, the workflow as it weighs it: one reason per (task, key) either
// way.
func CloseOutTx(ctx context.Context, tx pgx.Tx, org, taskID, repo string, number int, state string) error {
	var kind string
	switch state {
	case forge.StateMerged:
		kind = "pr_merged"
	case forge.StateClosed:
		kind = "pr_closed"
	default:
		return nil
	}
	line := closeOutLine(repo, number, state)
	_, err := RecordWakeTx(ctx, tx, org, taskID, kind, fmt.Sprintf("%s:%s:%d", kind, repo, number), line)
	return err
}

// prFeedbackUnheardLine tells the conductor repo#number has actionable
// feedback (counted by kind, as a decision's pr-feedback fact counts it)
// that no step of the delivery will act on: it is not running.
func prFeedbackUnheardLine(repo string, number int, feedback []forge.ActionableFeedback) string {
	return render(prFeedbackUnheardTmpl, struct {
		Repo   string
		Number int
		Line   string
	}{repo, number, feedbackLine(feedback)})
}

// PRFeedbackUnheardTx records the reason to wake a conducted task's
// conductor for actionable feedback on one of its pull requests that its
// delivery, not running (dead-lettered, or completed while the task is
// still in review), cannot act on: the signal is kept on the delivery all
// the same, and nothing else would tell anyone. key is the feedback's
// signal key (prs.signalKey): one reason per (task, key), however many
// syncs or webhook deliveries see it. The caller decides that a
// conductor, not a quiet one, decides the delivery, as for CloseOutTx; a
// person's Stop holds it until the pick-up, as every reason is held
// (WakeConductorTx).
func PRFeedbackUnheardTx(ctx context.Context, tx pgx.Tx, org, taskID, key, repo string, number int, feedback []forge.ActionableFeedback) (bool, error) {
	sum := sha256.Sum256([]byte(key))
	return RecordWakeTx(ctx, tx, org, taskID, "decision", PRFeedbackUnheardKeyPrefix+hex.EncodeToString(sum[:16]),
		prFeedbackUnheardLine(repo, number, feedback))
}

// PRFeedbackUnheardKeyPrefix starts the key of PRFeedbackUnheardTx's
// reasons: the rest is a digest of the signal key, of fixed length, as the
// key is in a unique index.
const PRFeedbackUnheardKeyPrefix = "pr_feedback_unheard:"
