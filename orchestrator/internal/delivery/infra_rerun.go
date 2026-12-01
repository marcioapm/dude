package delivery

import (
	"context"
	"encoding/json"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"

	"github.com/marciomartins/dude/orchestrator/internal/db"
	"github.com/marciomartins/dude/orchestrator/internal/forge"
)

// A head's infrastructure rerun: once its reruns within RerunsAllowed are
// spent, the conductor may run its failed checks again one more time, with
// no person, by quoting the line of a failed job's log that shows the cause
// is outside the change. dude does not judge the line; it checks that the
// line is in that job's log (VerifyInfraEvidence, with no transaction open)
// and, under the Chat lock, that the head is the one read, the job still
// failed there, its infrastructure rerun unused, and InfraRerunWait passed
// since its newest rerun (CheckPRActionTx).

// InfraEvidence is the conductor's evidence: a failed check of the head,
// and a line it quotes from that job's log.
type InfraEvidence struct {
	CheckID int64  `json:"checkId"`
	Line    string `json:"line"`
}

// The quoted line's length, trimmed, in characters.
const (
	infraLineMin = 12
	infraLineMax = 200
)

// VerifiedInfra is evidence dude found in the job's log at a head. Only
// VerifyInfraEvidence makes one: CheckPRActionTx takes it, and reads no log.
type VerifiedInfra struct {
	repo    string
	number  int
	head    string
	checkID int64
	line    string
}

// infraHead is what VerifyInfraEvidence reads of the pull request first.
type infraHead struct {
	repo, slug, head string
	number           int
	checks           []forge.Check
	n, allowed       int
	rerun            HeadRerun
}

// VerifyInfraEvidence verifies ev for pr's head before the call's
// transaction: the head's state is read in a transaction of its own, then
// the job's whole log is searched on GitHub with none open. nil, nil: no
// infrastructure rerun is wanted (a rerun within RerunsAllowed is left) or
// the pull request is not one CheckPRActionTx will act on, which refuses it.
// read says GitHub was asked for the log.
func VerifyInfraEvidence(ctx context.Context, d *db.DB, gh *forge.GitHub, ref RunRef, pr string, ev InfraEvidence) (v *VerifiedInfra, read bool, err error) {
	var at infraHead
	found := false
	if err := d.InOrg(ctx, ref.Org, func(tx pgx.Tx) (err error) {
		at, found, err = readInfraHeadTx(ctx, tx, ref.TaskID, pr)
		return err
	}); err != nil || !found || gh == nil || at.slug == "" || at.n < at.allowed {
		return nil, false, err
	}
	line := strings.TrimSpace(ev.Line)
	if n := utf8.RuneCountInString(line); n < infraLineMin || n > infraLineMax {
		return nil, false, refusef(rInfraLineLength, infraLineMin, infraLineMax, n)
	}
	if err := infraRerunAllowed(at.repo, at.number, at.rerun, at.checks, ev.CheckID, time.Now()); err != nil {
		return nil, false, err
	}
	log, err := gh.SearchCheckLog(ctx, at.slug, ev.CheckID, forge.LogSearch{Pattern: regexp.MustCompile(regexp.QuoteMeta(line))}, 1<<10)
	switch {
	case err != nil:
		return nil, true, refusef(rInfraLogUnread, ev.CheckID, forge.UnreadReason(err))
	case log.Search == nil:
		return nil, true, refusef(rInfraLogUnread, ev.CheckID, cmpOr(log.Unread, "it is not a GitHub Actions job's log"))
	case log.Search.Total == 0 && log.Search.Capped:
		return nil, true, refusef(rInfraLogCapped, log.Search.Lines, ev.CheckID)
	case log.Search.Total == 0:
		return nil, true, refusef(rInfraLineNotInLog, ev.CheckID, log.Search.Lines)
	}
	return &VerifiedInfra{repo: at.repo, number: at.number, head: at.head, checkID: ev.CheckID, line: line}, true, nil
}

func cmpOr(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

// readInfraHeadTx reads pr as CheckPRActionTx will act on it, without its
// lock: false when it is not an open pull request of the task.
func readInfraHeadTx(ctx context.Context, tx pgx.Tx, taskID, pr string) (infraHead, bool, error) {
	var at infraHead
	owner, repo, number, err := parsePR(pr)
	if err != nil {
		return at, false, nil
	}
	id, err := taskPullRequest(ctx, tx, taskID, number, owner, repo)
	if db.IsNotFound(err) {
		return at, false, nil
	}
	if err != nil {
		return at, false, err
	}
	var url, state string
	var checks []byte
	if err := tx.QueryRow(ctx, `SELECT r.name, r.url, pr.state::text, COALESCE(pr.head_sha, ''), pr.checks_json
		FROM pull_requests pr JOIN repositories r ON r.id = pr.repository_id WHERE pr.id = $1`, id).
		Scan(&at.repo, &url, &state, &at.head, &checks); err != nil {
		return at, false, err
	}
	if state != forge.StateOpen && state != forge.StateDraft {
		return at, false, nil
	}
	at.number, at.slug = number, forge.SlugFromURL(url)
	_ = json.Unmarshal(checks, &at.checks)
	at.n, at.allowed, at.rerun, err = headRerunsTx(ctx, tx, taskID, at.repo, at.number, at.head)
	return at, true, err
}

// infraRerunAllowed is the check of a head's infrastructure rerun both
// before the log is read and under the Chat lock: unused, InfraRerunWait
// after the head's newest rerun, and checkID one of its failed checks.
func infraRerunAllowed(repo string, number int, h HeadRerun, checks []forge.Check, checkID int64, now time.Time) error {
	if h.InfraUsed {
		return refusef(rInfraRerunUsed, repo, number)
	}
	if from := h.InfraFrom(); now.Before(from) {
		return refusef(rInfraRerunTooSoon, repo, number, infraFromWords(from), int(InfraRerunWait.Minutes()))
	}
	if !slices.ContainsFunc(checks, func(c forge.Check) bool { return c.RunID == checkID && c.Failed() }) {
		return refusef(rInfraCheckNotFailed, checkID, repo, number)
	}
	return nil
}
