package agenttools

import (
	"context"
	"encoding/json"
	"strings"

	"github.com/jackc/pgx/v5"

	"github.com/marciomartins/dude/orchestrator/internal/delivery"
	"github.com/marciomartins/dude/orchestrator/internal/forge"
	"github.com/marciomartins/dude/orchestrator/internal/ledger"
)

// The GitHub actions dude takes on a task's own pull requests for its
// agents (delivery.PRAction): checked in the call's transaction, done with
// none open, recorded after. Who may call each is its capability's
// (capabilities.PRAct, Conduct); delivery decides which action each may take.

// Calls a Run may make to each in its lifetime, counting those GitHub refused.
const (
	reviewRequestsPerRun = 20
	threadsPerRun        = 50
	readiesPerRun        = 5
	rerunsPerRun         = 10
	notesPerRun          = 20
)

type requestReviewIn struct {
	PR     string   `json:"pr"`
	Logins []string `json:"logins"`
	Again  bool     `json:"again,omitempty"`
}

type resolveThreadIn struct {
	PR     string `json:"pr"`
	Thread string `json:"thread"`
}

type prOnlyIn struct {
	PR string `json:"pr"`
}

type pullRequestNoteIn struct {
	PR   string `json:"pr"`
	Text string `json:"text"`
}

func checkPRAction(ctx context.Context, tx pgx.Tx, c Caller, in delivery.PRAction) (delivery.PRActionCheck, error) {
	gh, err := githubOf(c)
	if err != nil {
		return delivery.PRActionCheck{}, err
	}
	return conducted(delivery.CheckPRActionTx(ctx, tx, c.run(), gh, in))
}

func requestReview(ctx context.Context, tx pgx.Tx, c Caller, in requestReviewIn) (delivery.PRActionCheck, error) {
	return checkPRAction(ctx, tx, c, delivery.PRAction{Action: delivery.ActionRequestReview, PR: in.PR, Logins: in.Logins, Again: in.Again})
}

func resolveThread(ctx context.Context, tx pgx.Tx, c Caller, in resolveThreadIn) (delivery.PRActionCheck, error) {
	return checkPRAction(ctx, tx, c, delivery.PRAction{Action: delivery.ActionResolveThread, PR: in.PR,
		Thread: strings.TrimSpace(in.Thread)})
}

func markReady(ctx context.Context, tx pgx.Tx, c Caller, in prOnlyIn) (delivery.PRActionCheck, error) {
	return checkPRAction(ctx, tx, c, delivery.PRAction{Action: delivery.ActionMarkReady, PR: in.PR})
}

func rerunFailedChecks(ctx context.Context, tx pgx.Tx, c Caller, in rerunIn) (delivery.PRActionCheck, error) {
	p, _ := c.env.prepared.(rerunPrepared)
	return checkPRAction(ctx, tx, c, delivery.PRAction{Action: delivery.ActionRerunChecks, PR: in.PR,
		InfraAsked: in.Infrastructure != nil, Infra: p.infra})
}

type rerunIn struct {
	PR             string                  `json:"pr"`
	Infrastructure *delivery.InfraEvidence `json:"infrastructure,omitempty"`
}

// rerunPrepared is rerun_failed_checks' step before its transaction: the
// GitHub client, and the evidence of an infrastructure rerun as dude
// verified it in the job's log with no transaction open. The call's
// transaction takes the verified value and reads no log.
type rerunPrepared struct {
	gh    *forge.GitHub
	infra *delivery.VerifiedInfra
}

func prepareRerun(ctx context.Context, c Caller, args json.RawMessage) any {
	prepared := forgeFor(ctx, c, args)
	gh, ok := prepared.(*forge.GitHub)
	var in rerunIn
	if !ok || json.Unmarshal(args, &in) != nil || in.Infrastructure == nil || c.env.db == nil {
		return prepared
	}
	// A Run's log reads for evidence are bounded by its reruns: a refused
	// one, once GitHub was asked for the log, spends one (rerunsPerRun).
	var spent int
	if err := c.env.db.InOrg(ctx, c.Org, func(tx pgx.Tx) (err error) {
		_, spent, err = callsMade(ctx, tx, c, "rerun_failed_checks")
		return err
	}); err != nil {
		return err
	}
	if spent >= rerunsPerRun {
		return refuseLimited(rLimitedCallsInRunThisRun, "rerun_failed_checks", rerunsPerRun)
	}
	infra, read, err := delivery.VerifyInfraEvidence(ctx, c.env.db, gh, c.run(), in.PR, *in.Infrastructure)
	if _, err = conducted(0, err); err != nil {
		if read {
			if rerr := c.env.db.InOrg(ctx, c.Org, func(tx pgx.Tx) error {
				_, err := ledger.Append(ctx, tx, c.event(AttemptEventType, map[string]any{"tool": "rerun_failed_checks", "arguments": args}))
				return err
			}); rerr != nil {
				return rerr
			}
		}
		return err
	}
	return rerunPrepared{gh: gh, infra: infra}
}

func pullRequestNote(ctx context.Context, tx pgx.Tx, c Caller, in pullRequestNoteIn) (delivery.PRActionCheck, error) {
	return checkPRAction(ctx, tx, c, delivery.PRAction{Action: delivery.ActionNote, PR: in.PR, Text: in.Text})
}

func doPRAction(ctx context.Context, c Caller, p delivery.PRActionCheck) (delivery.PRActionDone, error) {
	gh, err := githubOf(c)
	if err != nil {
		return delivery.PRActionDone{}, err
	}
	return conducted(delivery.DoPRAction(ctx, gh, p))
}

func recordPRAction(ctx context.Context, tx pgx.Tx, _ Caller, p delivery.PRActionCheck, done delivery.PRActionDone) (map[string]any, error) {
	return delivery.RecordPRActionTx(ctx, tx, p, done)
}

var prActionTools = []tool{
	around(define("request_review", requestReview).before(forgeFor).limit(reviewRequestsPerRun).countingAttempts(), doPRAction, recordPRAction),
	around(define("resolve_thread", resolveThread).before(forgeFor).limit(threadsPerRun).countingAttempts(), doPRAction, recordPRAction),
	around(define("mark_ready", markReady).before(forgeFor).limit(readiesPerRun).countingAttempts(), doPRAction, recordPRAction),
	around(define("rerun_failed_checks", rerunFailedChecks).before(prepareRerun).limit(rerunsPerRun).countingAttempts(), doPRAction, recordPRAction),
	around(define("pull_request_note", pullRequestNote).before(forgeFor).limit(notesPerRun).countingAttempts(), doPRAction, recordPRAction),
}
