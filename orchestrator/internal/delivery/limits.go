package delivery

import (
	"context"
	"encoding/json"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/marciomartins/dude/orchestrator/internal/db"
	"github.com/marciomartins/dude/orchestrator/internal/forge"
)

// The bounds the delivery holds a task to, as its checks read them: the
// conductor's limits tool reads them through the same functions, so the
// two cannot disagree.

// The limits a person may raise for one task (request_limit): the keys of
// LimitGrant.Limit and of a limit request.
const (
	LimitRoundFixes       = "perReviewRound"
	LimitPullRequestFixes = "perPullRequest"
	LimitRerun            = "rerun"
)

// LimitKeys are the limits request_limit may ask to raise.
var LimitKeys = []string{LimitRoundFixes, LimitPullRequestFixes, LimitRerun}

// LimitGrant is a person's answer raising one of the task's limits for its
// delivery (State.LimitGrants): Extra on top of the setting, by whom.
type LimitGrant struct {
	Limit string `json:"limit"`
	Extra int    `json:"extra"`
	// A rerun's: the pull request head it is for.
	Repo   string    `json:"repo,omitempty"`
	Number int       `json:"number,omitempty"`
	Head   string    `json:"head,omitempty"`
	By     string    `json:"by"`
	ByName string    `json:"byName"`
	Asked  string    `json:"questionId"`
	At     time.Time `json:"at"`
}

// Raises says g raises limit (and, for a rerun, at repo's pull request
// number at head).
func (g LimitGrant) Raises(limit, repo string, number int, head string) bool {
	return g.Limit == limit && (limit != LimitRerun || g.Repo == repo && g.Number == number && g.Head == head)
}

// granted is what grants add to limit (and, for a rerun, at head).
func granted(grants []LimitGrant, limit, repo string, number int, head string) int {
	n := 0
	for _, g := range grants {
		if g.Raises(limit, repo, number, head) {
			n += g.Extra
		}
	}
	return n
}

// RoundFixLimit is the fix rounds a review round may have: the delivery
// policy's MaxPRFixIterations, plus what people granted this delivery.
func (st *State) RoundFixLimit() int {
	return st.Policy.MaxPRFixIterations + granted(st.LimitGrants, LimitRoundFixes, "", 0, "")
}

// PullRequestFixLimit is the fix rounds each pull request may have: the
// organisation's total (fixRoundsPerPr; 0 is no bound, and stays so), plus
// what people granted this delivery.
func (st *State) PullRequestFixLimit(total int) int {
	if total <= 0 {
		return 0
	}
	return total + granted(st.LimitGrants, LimitPullRequestFixes, "", 0, "")
}

// RoundFixesSpent says this review round's pull request fixes are at
// RoundFixLimit: no further fix starts in it.
func (st *State) RoundFixesSpent() bool {
	return st.PRIteration >= st.RoundFixLimit()
}

// PullRequestFixesSpent says the pull request in repo has had its fix
// rounds: PullRequestFixLimit of the organisation's total.
func (st *State) PullRequestFixesSpent(repo string, total int) bool {
	limit := st.PullRequestFixLimit(total)
	return limit > 0 && st.PRFixes[repo] >= limit
}

// GitHubSettingsTx are the organisation's GitHub settings as dude applies
// them (forge.ReadSettings); without a GitHub connection, the defaults.
func GitHubSettingsTx(ctx context.Context, tx pgx.Tx) (forge.Settings, error) {
	s, _, err := GitHubSettingsSetTx(ctx, tx)
	return s, err
}

// GitHubSettingsSetTx is GitHubSettingsTx and the keys the organisation
// stored: every other key is the default.
func GitHubSettingsSetTx(ctx context.Context, tx pgx.Tx) (forge.Settings, map[string]bool, error) {
	var raw []byte
	err := tx.QueryRow(ctx, `SELECT settings FROM forge_credentials WHERE forge = 'github' LIMIT 1`).Scan(&raw)
	if db.IsNotFound(err) {
		return forge.DefaultSettings(), map[string]bool{}, nil
	}
	if err != nil {
		return forge.Settings{}, nil, err
	}
	var stored map[string]json.RawMessage
	_ = json.Unmarshal(raw, &stored)
	set := map[string]bool{}
	for k := range stored {
		set[k] = true
	}
	return forge.ReadSettings(raw), set, nil
}

// rerunClaims are the task's ($1) rerun claims (event $2, action $3), as e:
// a claim GitHub refused outright (released) does not count. infra says
// the claim is a head's infrastructure rerun (rerunsAtHeadTx), at, when.
const rerunClaims = `SELECT e.payload->>'repo' AS repo, (e.payload->>'number')::int AS number, e.payload->>'head' AS head,
	e.payload->'infrastructure' IS NOT NULL AS infra, e.occurred_at AS at
	FROM events e WHERE e.task_id = $1 AND e.event_type = $2 AND e.payload->>'action' = $3 AND e.payload->>'released' IS NULL
	AND NOT EXISTS (SELECT 1 FROM events r WHERE r.task_id = e.task_id AND r.event_type = e.event_type AND r.payload->>'released' = e.id)`

// RerunsAtHeadTx counts the times the failed checks of repo's pull request
// number at head were run again for the task, by any of its Runs, within
// RerunsAllowed: its infrastructure rerun is not one of them.
func RerunsAtHeadTx(ctx context.Context, tx pgx.Tx, taskID, repo string, number int, head string) (int, error) {
	n, _, err := rerunsAtHeadTx(ctx, tx, taskID, repo, number, head)
	return n, err
}

// rerunsAtHeadTx is RerunsAtHeadTx, and the head's claims of either kind:
// whether its infrastructure rerun is used, and when the newest was.
func rerunsAtHeadTx(ctx context.Context, tx pgx.Tx, taskID, repo string, number int, head string) (int, HeadRerun, error) {
	var n int
	var h HeadRerun
	err := tx.QueryRow(ctx, `SELECT count(*) FILTER (WHERE NOT c.infra), COALESCE(bool_or(c.infra), false), max(c.at)
		FROM (`+rerunClaims+`) c WHERE c.repo = $4 AND c.number = $5 AND c.head = $6`,
		taskID, EvPullRequestAction, ActionRerunChecks, repo, number, head).Scan(&n, &h.InfraUsed, &h.Last)
	return n, h, err
}

// InfraRerunWait is how long after a head's newest rerun its
// infrastructure rerun may be asked: an outage is given time to end.
const InfraRerunWait = 45 * time.Minute

// HeadRerun is a head's infrastructure rerun as its claims read it: used,
// and the newest claim of either kind (nil for none).
type HeadRerun struct {
	InfraUsed bool
	Last      *time.Time
}

// InfraFrom is when the head's infrastructure rerun may be asked: its
// newest claim and InfraRerunWait; zero for any time.
func (h HeadRerun) InfraFrom() time.Time {
	if h.Last == nil {
		return time.Time{}
	}
	return h.Last.UTC().Add(InfraRerunWait)
}

// infraFromWords is InfraFrom as a refusal says it: HH:MM, the minute
// after when it falls within one, so the time said has passed it.
func infraFromWords(from time.Time) string {
	if t := from.Truncate(time.Minute); t.Before(from) {
		from = t.Add(time.Minute)
	}
	return from.Format("15:04")
}

// RerunsAllowed is how often a head's failed checks may be run again: once,
// plus what people granted for that head on the task's delivery.
func RerunsAllowed(grants []LimitGrant, repo string, number int, head string) int {
	return 1 + granted(grants, LimitRerun, repo, number, head)
}

// RerunClaimedTx says the failed checks of repo's pull request number at
// head were already run again as often as they may be (RerunsAllowed).
func RerunClaimedTx(ctx context.Context, tx pgx.Tx, taskID, repo string, number int, head string) (bool, error) {
	n, allowed, _, err := headRerunsTx(ctx, tx, taskID, repo, number, head)
	return n >= allowed, err
}

// headRerunsTx are a head's reruns within RerunsAllowed, how many those
// are, and its infrastructure rerun.
func headRerunsTx(ctx context.Context, tx pgx.Tx, taskID, repo string, number int, head string) (n, allowed int, h HeadRerun, err error) {
	if n, h, err = rerunsAtHeadTx(ctx, tx, taskID, repo, number, head); err != nil {
		return 0, 0, h, err
	}
	d, err := ReadDelivery(ctx, tx, taskID)
	if err != nil {
		return 0, 0, h, err
	}
	var grants []LimitGrant
	if d != nil {
		grants = d.State.LimitGrants
	}
	return n, RerunsAllowed(grants, repo, number, head), h, nil
}

// What a task's delivery is, for its limits.
const (
	DeliveryNone  = ""
	DeliveryLive  = "live"
	DeliveryEnded = "ended"
)

// TaskLimits are a task's delivery bounds and what of them is spent.
type TaskLimits struct {
	// DeliveryLive: Policy is the one the delivery froze when it started,
	// PRIteration and PRFixes what it has spent. With none, or one that
	// ended, Policy is what a delivery would start with now, and nothing
	// is spent.
	Delivery string
	Policy   Policy
	// What a delivery starting now would get, when it differs from Policy.
	PolicyNow *Policy
	// The layer the policy's MaxPRFixIterations is set in now (SetIn…).
	FixRoundsSetIn string
	// The policy a delivery starting now would get, whatever Delivery is,
	// and the layer each of its keys is set in now (PolicySources).
	Now      Policy
	NowSetIn map[string]string
	// A live delivery's changed paths, as its reviewers are picked from
	// (ReviewersFor); nil while none are known.
	ChangedPaths []string
	// Fix rounds spent in this review round, and on each pull request.
	PRIteration int
	PRFixes     map[string]int
	GitHub      forge.Settings
	// What people granted the delivery beyond the settings: a live one's
	// all, an ended one's reruns.
	Grants []LimitGrant
	// The task's open pull requests.
	PullRequests []LimitsPR
	// One conductor publish's bounds, from the policy as it is now.
	PublishLines, PublishFiles int
}

// LimitsPR is one of the task's open pull requests, as its rerun claim reads it.
type LimitsPR struct {
	Repo   string
	Number int
	Head   string
	// Its failed checks were run again at Head this often, of Allowed.
	Reruns, RerunsAllowed int
	// They may not be run again at Head within RerunsAllowed.
	RerunClaimed bool
	// Its infrastructure rerun, beyond RerunsAllowed (rerunsAtHeadTx).
	Infra HeadRerun
}

func (l TaskLimits) state() *State {
	return &State{PRIteration: l.PRIteration, PRFixes: l.PRFixes, Policy: l.Policy, LimitGrants: l.Grants}
}

// RoundFixLimit is State.RoundFixLimit for the limits read.
func (l TaskLimits) RoundFixLimit() int { return l.state().RoundFixLimit() }

// PullRequestFixLimit is State.PullRequestFixLimit for the limits read.
func (l TaskLimits) PullRequestFixLimit() int {
	return l.state().PullRequestFixLimit(l.GitHub.FixRoundsPerPR)
}

// RoundFixesSpent is State.RoundFixesSpent for the limits read.
func (l TaskLimits) RoundFixesSpent() bool { return l.state().RoundFixesSpent() }

// PullRequestFixesSpent is State.PullRequestFixesSpent for the limits read.
func (l TaskLimits) PullRequestFixesSpent(repo string) bool {
	return l.state().PullRequestFixesSpent(repo, l.GitHub.FixRoundsPerPR)
}

// TaskLimitsTx reads the task's limits in tx, without locking anything.
func TaskLimitsTx(ctx context.Context, tx pgx.Tx, taskID string) (TaskLimits, error) {
	var l TaskLimits
	d, err := ReadDelivery(ctx, tx, taskID)
	if err != nil {
		return l, err
	}
	_, now, err := PolicyFor(ctx, tx, taskID)
	if err != nil {
		return l, err
	}
	switch {
	case d != nil && d.Live():
		l.Delivery, l.Policy, l.PRIteration, l.PRFixes = DeliveryLive, d.State.Policy, d.State.PRIteration, d.State.PRFixes
		l.Grants, l.ChangedPaths = d.State.LimitGrants, d.State.ChangedPaths
		if now.MaxPRFixIterations != l.Policy.MaxPRFixIterations {
			l.PolicyNow = &now
		}
	case d != nil:
		l.Delivery, l.Policy = DeliveryEnded, now
		// Its fix rounds are a new delivery's, but RerunClaimedTx still
		// honours its rerun grants on a head.
		l.Grants = slices.DeleteFunc(slices.Clone(d.State.LimitGrants), func(g LimitGrant) bool { return g.Limit != LimitRerun })
	default:
		l.Policy = now
	}
	if l.PRFixes == nil {
		l.PRFixes = map[string]int{}
	}
	if l.GitHub, err = GitHubSettingsTx(ctx, tx); err != nil {
		return l, err
	}
	if l.PublishLines, l.PublishFiles, err = PublishLimitsTx(ctx, tx, taskID); err != nil {
		return l, err
	}
	if l.NowSetIn, err = policySetIn(ctx, tx, taskID); err != nil {
		return l, err
	}
	l.Now, l.FixRoundsSetIn = now, l.NowSetIn["maxPrFixIterations"]
	// Each open pull request with its rerun claims at its head, in one query.
	rows, err := tx.Query(ctx, `WITH claims AS (SELECT repo, number, head, count(*) FILTER (WHERE NOT infra) AS n,
			bool_or(infra) AS infra, max(at) AS at FROM (`+rerunClaims+`) c GROUP BY repo, number, head)
		SELECT r.name, pr.number, COALESCE(pr.head_sha, ''), COALESCE(c.n, 0), COALESCE(c.infra, false), c.at
		FROM pull_requests pr JOIN repositories r ON r.id = pr.repository_id
		LEFT JOIN claims c ON c.repo = r.name AND c.number = pr.number AND c.head = COALESCE(pr.head_sha, '')
		WHERE pr.task_id = $1 AND pr.state IN ('open', 'draft') ORDER BY pr.created_at, pr.id`,
		taskID, EvPullRequestAction, ActionRerunChecks)
	if err != nil {
		return l, err
	}
	prs, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (LimitsPR, error) {
		var p LimitsPR
		if err := r.Scan(&p.Repo, &p.Number, &p.Head, &p.Reruns, &p.Infra.InfraUsed, &p.Infra.Last); err != nil {
			return p, err
		}
		p.RerunsAllowed = RerunsAllowed(l.Grants, p.Repo, p.Number, p.Head)
		p.RerunClaimed = p.Reruns >= p.RerunsAllowed
		return p, nil
	})
	if err != nil {
		return l, err
	}
	l.PullRequests = prs
	return l, nil
}

// Where a policy key's value comes from: the layer of ResolvePolicy that
// names it last.
const (
	SetInProject      = "project"
	SetInOrganization = "organization"
	SetInDefault      = "default"
)

// policySetIn is the layer the task's policy takes each key from now.
func policySetIn(ctx context.Context, tx pgx.Tx, taskID string) (map[string]string, error) {
	var org, project []byte
	if err := tx.QueryRow(ctx, `SELECT o.delivery_policy, p.delivery_policy
		FROM tasks t JOIN projects p ON p.id = t.project_id JOIN organizations o ON o.id = p.organization_id
		WHERE t.id = $1`, taskID).Scan(&org, &project); err != nil {
		return nil, err
	}
	_, from, err := PolicySources(org, project)
	return from, err
}
