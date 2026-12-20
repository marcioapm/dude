package agenttools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/marciomartins/dude/orchestrator/internal/delivery"
	"github.com/marciomartins/dude/orchestrator/internal/forge"
	"github.com/marciomartins/dude/orchestrator/internal/ledger"
)

// The conductor's read tools: what the delivery workflow recorded about the
// caller's task, read the way the briefing names it — ids, one line each —
// with the text only when asked for by id.

const (
	// Findings listed per call; a task with more says so (total).
	findingsMax = 200
	// Findings whose text one call returns.
	findingTextMax = 20
	// Feedback items per pull request, newest last, and characters of each.
	feedbackMax     = 50
	feedbackExcerpt = 280
	// Feedback items whose whole text one call returns.
	feedbackTextMax = 20
)

// ---- findings ------------------------------------------------------------------

type findingsIn struct {
	IDs []string `json:"ids,omitempty"`
}

type findingOut struct {
	ID       string `json:"id"`
	Severity string `json:"severity"`
	Category string `json:"category"`
	Repo     string `json:"repo,omitempty"`
	// file:line, or the file alone.
	Where  string `json:"where,omitempty"`
	Status string `json:"status"`
	// How it was settled: fixed by a Run, accepted by a person, dismissed
	// by the conductor (with its reason), or still open after so many fix
	// attempts.
	Settled    string `json:"settled"`
	RaisedBy   string `json:"raisedBy,omitempty"`
	ResolvedBy string `json:"resolvedBy,omitempty"`
	// What the reviewer said of its evidence; absent when it said nothing
	// (a finding from before it was asked). Unverified: at medium or above
	// and missing some of it, its severity unchanged.
	EvidenceKind string `json:"evidenceKind,omitempty"`
	Trivial      *bool  `json:"trivial,omitempty"`
	Introduced   *bool  `json:"introduced,omitempty"`
	Unverified   bool   `json:"unverified,omitempty"`
	// The layer's fact, never the reviewer's: the fix Run whose changed
	// lines it is on; absent when it is not, or that is not known.
	TouchesFixRunID string `json:"touchesFixRunId,omitempty"`
	// With ids only.
	Title          string `json:"title,omitempty"`
	Description    string `json:"description,omitempty"`
	SuggestedFix   string `json:"suggestedFix,omitempty"`
	Acceptance     string `json:"acceptance,omitempty"`
	Scenario       string `json:"scenario,omitempty"`
	Evidence       string `json:"evidence,omitempty"`
	ResolutionNote string `json:"resolutionNote,omitempty"`
}

type findingsOut struct {
	Total    int          `json:"total"`
	Findings []findingOut `json:"findings"`
	// Asked for by id and not a finding of this task.
	Unknown []string `json:"unknown,omitempty"`
}

func findings(ctx context.Context, tx pgx.Tx, c Caller, in findingsIn) (any, error) {
	ids := uniquePaths(in.IDs)
	if len(ids) > findingTextMax {
		return nil, refuse(rAtMostFindingsByIdAt, findingTextMax)
	}
	out := findingsOut{Findings: []findingOut{}}
	if err := tx.QueryRow(ctx, `SELECT count(*) FROM review_findings WHERE task_id = $1`, c.TaskID).Scan(&out.Total); err != nil {
		return nil, err
	}
	full := len(ids) > 0
	// The text only when asked for by id: a list of up to findingsMax reads
	// none of it.
	rows, err := tx.Query(ctx, `SELECT id, severity::text, category || COALESCE(' · ' || topic, ''), COALESCE(repo, ''), COALESCE(file, ''), COALESCE(line, 0),
			status::text, fix_attempts, COALESCE(run_id, ''), COALESCE(resolved_by_run_id, ''), COALESCE(resolution_note, ''),
			CASE WHEN $2 THEN title ELSE '' END, CASE WHEN $2 THEN description ELSE '' END,
			CASE WHEN $2 THEN suggested_fix ELSE '' END, CASE WHEN $2 THEN COALESCE(acceptance, '') ELSE '' END,
			COALESCE(evidence_kind, ''), trivial, introduced, unverified,
			CASE WHEN $2 THEN COALESCE(scenario, '') ELSE '' END, CASE WHEN $2 THEN COALESCE(evidence, '') ELSE '' END,
			COALESCE(touches_fix_run_id, '')
		FROM review_findings WHERE task_id = $1 AND (NOT $2 OR id = ANY ($3))
		ORDER BY status <> 'open', array_position(ARRAY['blocking','high','medium','low','note'], severity::text), unverified, created_at
		LIMIT $4`, c.TaskID, full, ids, findingsMax)
	if err != nil {
		return nil, err
	}
	seen := map[string]bool{}
	for rows.Next() {
		var f findingOut
		var file, note string
		var line, attempts int
		if err := rows.Scan(&f.ID, &f.Severity, &f.Category, &f.Repo, &file, &line, &f.Status, &attempts, &f.RaisedBy, &f.ResolvedBy,
			&note, &f.Title, &f.Description, &f.SuggestedFix, &f.Acceptance,
			&f.EvidenceKind, &f.Trivial, &f.Introduced, &f.Unverified, &f.Scenario, &f.Evidence, &f.TouchesFixRunID); err != nil {
			return nil, err
		}
		if full {
			f.ResolutionNote = note
		}
		f.Where = file
		if file != "" && line > 0 {
			f.Where = fmt.Sprintf("%s:%d", file, line)
		}
		f.Settled = settledAs(f.Status, f.ResolvedBy, attempts, note)
		seen[f.ID] = true
		out.Findings = append(out.Findings, f)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for _, id := range ids {
		if !seen[id] {
			out.Unknown = append(out.Unknown, id)
		}
	}
	return out, nil
}

func settledAs(status, by string, attempts int, note string) string {
	accepted := ""
	if status == "accepted" {
		accepted = delivery.AcceptedBy(note)
	}
	return findingsSettled.Render(struct {
		Status, By, Accepted string
		Attempts             int
	}{status, by, accepted, attempts})
}

// ---- pull_requests ----------------------------------------------------------

type pullRequestsIn struct {
	Feedback []string `json:"feedback,omitempty"`
}

type checkOut struct {
	Name       string `json:"name"`
	Status     string `json:"status"`
	Conclusion string `json:"conclusion,omitempty"`
	// A newer run of its workflow on the head gave its verdict: it
	// counts toward nothing (forge.Check.Superseded).
	Superseded bool `json:"superseded,omitempty"`
}

type feedbackOut struct {
	// The comment's id on GitHub (issue-comment-…, line-comment-…, review-…).
	ID     string `json:"id"`
	Author string `json:"author"`
	// comment, line_comment, review, changes_requested.
	Kind    string `json:"kind"`
	Path    string `json:"path,omitempty"`
	Excerpt string `json:"excerpt"`
	// The excerpt left characters out: name the id for the whole text.
	Cut bool   `json:"cut,omitempty"`
	At  string `json:"at"`
	// A fixer Run was sent it, by id; "" for none.
	ActedOnBy string `json:"actedOnBy,omitempty"`
	// Why it woke nobody: its author may not ("not_permitted").
	Ignored string `json:"ignored,omitempty"`
}

// feedbackTextOut is one feedback item asked for by id, its body as last
// edited.
type feedbackTextOut struct {
	ID     string `json:"id"`
	Repo   string `json:"repo"`
	Number int    `json:"number"`
	Author string `json:"author"`
	Kind   string `json:"kind"`
	Path   string `json:"path,omitempty"`
	At     string `json:"at"`
	Body   string `json:"body"`
}

type pullRequestOut struct {
	Repo       string `json:"repo"`
	Number     int    `json:"number"`
	URL        string `json:"url"`
	State      string `json:"state"`
	HeadBranch string `json:"headBranch"`
	Head       string `json:"head"`
	BaseBranch string `json:"baseBranch"`
	// passing, failing, pending or unknown, then each check.
	Checks       string     `json:"checks"`
	CheckDetails []checkOut `json:"checkDetails"`
	// approved, changes_requested or pending, then each reviewer's word.
	Review            string            `json:"review"`
	Reviews           []json.RawMessage `json:"reviews"`
	UnresolvedThreads int               `json:"unresolvedThreads"`
	FeedbackTotal     int               `json:"feedbackTotal"`
	Feedback          []feedbackOut     `json:"feedback"`
	// When dude last read it from GitHub; null for never. A webhook or the
	// reconciler's poll reads it again; refresh_pull_requests does now.
	LastPolledAt *time.Time `json:"lastPolledAt"`
	// Its ready gate (delivery.ReadyGate), read now: whether merging is
	// the only act left, and each item that says why or why not. Only on
	// an open pull request, and only from the pull_requests tool.
	ReadyGate *readyGateOut `json:"readyGate,omitempty"`
	id        string
}

// readyGateOut is one pull request's ready gate as the conductor reads it.
// unread says the gate was not read as it stands: the hourly GitHub read
// budget is spent (ready is then left out — no judgement either way — and
// unread says when to try again), or GitHub did not answer (its GitHub
// items unreadable, never ready). JudgedAt and JudgedHead say when and at
// which head it was computed: the last gate dude computed is served while
// that head is still the one recorded.
type readyGateOut struct {
	Ready      *bool               `json:"ready,omitempty"`
	Items      []delivery.GateItem `json:"items"`
	Unread     string              `json:"unread,omitempty"`
	JudgedAt   *time.Time          `json:"judgedAt,omitempty"`
	JudgedHead string              `json:"judgedHead,omitempty"`
}

// gatedPullRequests is pull_requests checked in its transaction: the
// listing, the gates stored at each pull request's recorded head, and
// what dude knows of each open one that has none, to judge fresh.
type gatedPullRequests struct {
	listing map[string]any
	stored  map[string]delivery.StoredGate
	gate    delivery.ReadyGateCheck
	// Why the gates of gate.PRs are not read ("" to read them): the
	// task's hourly GitHub read budget is spent.
	unread    string
	unreadPRs []delivery.GateFacts
}

// githubReads is the gates read fresh: one GitHub read each of the
// task's hourly budget (checkGitHubBudget).
func (g gatedPullRequests) githubReads() int { return len(g.gate.PRs) }

// pull_requests lists the task's pull requests in a transaction and gives
// each open one its ready gate: the last one computed (weighReadiness's,
// or an earlier call's), while the head it was judged at is the one
// recorded. Only one with none at its head is read from GitHub, with no
// transaction open, as an agent's read (held to the reserve kept for
// delivery), each counted against the task's GitHub read budget.
func checkPullRequests(ctx context.Context, tx pgx.Tx, c Caller, in pullRequestsIn) (gatedPullRequests, error) {
	listed, err := pullRequests(ctx, tx, c, in)
	if err != nil {
		return gatedPullRequests{}, err
	}
	gate, err := delivery.CheckReadyGateTx(ctx, tx, c.TaskID, nil)
	if err != nil {
		return gatedPullRequests{}, err
	}
	stored, err := delivery.StoredGatesTx(ctx, tx, c.TaskID)
	if err != nil {
		return gatedPullRequests{}, err
	}
	// Served: an open pull request's gate stored at its recorded head,
	// with dude's own items (findings, questions) as they stand now.
	served := map[string]delivery.StoredGate{}
	var fresh []delivery.GateFacts
	for _, p := range gate.PRs {
		if s, ok := stored[p.ID]; ok && p.Head != "" && s.Head == p.Head {
			served[p.ID] = s.WithOwnItems(p)
			continue
		}
		fresh = append(fresh, p)
	}
	gate.PRs = fresh
	g := gatedPullRequests{listing: listed.(map[string]any), stored: served, gate: gate}
	if len(fresh) == 0 {
		return g, nil
	}
	if gh, _ := githubOf(c); gh == nil {
		// Nothing is read of GitHub: unreadable, and nothing spent.
		return g, nil
	}
	if err := checkGitHubBudget(ctx, tx, c, len(fresh)); err != nil {
		var r refusal
		if !errors.As(err, &r) {
			return gatedPullRequests{}, err
		}
		// The budget is spent: the pull requests are still listed, their
		// gates unread, and nothing is read of GitHub or spent.
		g.unread = fmt.Sprintf("read budget spent (%d/hour): not read", githubReadsPerHour)
		if at, err := githubReadsFreeAt(ctx, tx, c, len(fresh)); err != nil {
			return gatedPullRequests{}, err
		} else if !at.IsZero() {
			// Rounded up: a time cut to the second is before the budget has room.
			g.unread += "; try again after " + at.Truncate(time.Second).Add(time.Second).UTC().Format(time.RFC3339)
		}
		g.gate.PRs = nil
		g.unreadPRs = fresh
		return g, nil
	}
	for range fresh {
		if _, err := ledger.Append(ctx, tx, c.event(AttemptEventType, map[string]any{"tool": "pull_requests", "attempted": true, "readyGate": true})); err != nil {
			return gatedPullRequests{}, err
		}
	}
	return g, nil
}

// githubReadsFreeAt is when c's hourly GitHub read budget has room for
// need more reads again: when enough of the last hour's reads leave the
// hour. Zero when it cannot (need is more than the whole budget).
func githubReadsFreeAt(ctx context.Context, tx pgx.Tx, c Caller, need int) (time.Time, error) {
	reads, err := githubReadsThisHour(ctx, tx, c)
	if err != nil {
		return time.Time{}, err
	}
	expire := reads + need - githubReadsPerHour // reads that must leave the hour
	if expire < 1 || expire > reads {
		return time.Time{}, nil
	}
	count, scope := githubReadsByTask, c.TaskID
	if c.SessionID != "" {
		count, scope = githubReadsBySession, c.SessionID
	}
	if c.AutomationID != "" {
		count, scope = githubReadsByAutomation, c.AutomationID
	}
	q := strings.Replace(count, "SELECT count(*)", "SELECT occurred_at", 1) + ` ORDER BY occurred_at OFFSET $2 LIMIT 1`
	var at time.Time
	if err := tx.QueryRow(ctx, q, scope, expire-1).Scan(&at); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return time.Time{}, nil
		}
		return time.Time{}, err
	}
	return at.Add(time.Hour), nil
}

func readGates(ctx context.Context, c Caller, g gatedPullRequests) ([]delivery.PRGate, error) {
	if len(g.gate.PRs) == 0 {
		return nil, nil
	}
	// No client (githubOf's error) reads every GitHub item unreadable, as
	// the gate says.
	gh, _ := githubOf(c)
	return delivery.DoReadyGate(forge.AgentReadContext(ctx), gh, g.gate), nil
}

func listGates(ctx context.Context, tx pgx.Tx, _ Caller, g gatedPullRequests, gates []delivery.PRGate) (map[string]any, error) {
	now := time.Now().UTC()
	if err := delivery.StoreGatesTx(ctx, tx, gates, now); err != nil {
		return nil, err
	}
	prs, _ := g.listing["pullRequests"].([]pullRequestOut)
	for i := range prs {
		for _, p := range g.unreadPRs {
			if p.ID == prs[i].id {
				prs[i].ReadyGate = &readyGateOut{Unread: g.unread}
			}
		}
		if s, ok := g.stored[prs[i].id]; ok {
			at, ready := s.At, s.Ready
			prs[i].ReadyGate = &readyGateOut{Ready: &ready, Items: s.Items, JudgedAt: &at, JudgedHead: s.Head}
			continue
		}
		for _, gate := range gates {
			if gate.ID != prs[i].id {
				continue
			}
			ready := gate.Ready
			out := &readyGateOut{Ready: &ready, Items: gate.Items}
			if gate.Err != nil {
				out.Unread = "GitHub did not answer: " + gate.Err.Error()
			} else {
				out.JudgedAt, out.JudgedHead = &now, gate.Head
			}
			prs[i].ReadyGate = out
		}
	}
	return g.listing, nil
}

func pullRequests(ctx context.Context, tx pgx.Tx, c Caller, in pullRequestsIn) (any, error) {
	ids := uniquePaths(in.Feedback)
	if len(ids) > feedbackTextMax {
		return nil, refuse(rAtMostFeedbackItemsByIdAt, feedbackTextMax)
	}
	// People's words on GitHub, quoted as external text under one id per call.
	w := newWrapper()
	rows, err := tx.Query(ctx, `SELECT pr.id, repo.name, pr.number, pr.url, pr.state::text, pr.head_branch, COALESCE(pr.head_sha, ''),
			pr.base_branch, pr.checks::text, COALESCE(pr.checks_json, '[]'), pr.review::text, COALESCE(pr.reviews_json, '[]'),
			COALESCE(pr.unresolved_threads, 0), pr.last_polled_at
		FROM pull_requests pr JOIN repositories repo ON repo.id = pr.repository_id
		WHERE pr.task_id = $1 ORDER BY pr.created_at`, c.TaskID)
	if err != nil {
		return nil, err
	}
	type row struct {
		pullRequestOut
		checks, reviews json.RawMessage
	}
	var prs []row
	for rows.Next() {
		var p row
		if err := rows.Scan(&p.id, &p.Repo, &p.Number, &p.URL, &p.State, &p.HeadBranch, &p.Head, &p.BaseBranch, &p.Checks, &p.checks,
			&p.Review, &p.reviews, &p.UnresolvedThreads, &p.LastPolledAt); err != nil {
			return nil, err
		}
		prs = append(prs, p)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	out := []pullRequestOut{}
	for _, p := range prs {
		pr := p.pullRequestOut
		pr.CheckDetails, pr.Reviews, pr.Feedback = []checkOut{}, []json.RawMessage{}, []feedbackOut{}
		_ = json.Unmarshal(p.checks, &pr.CheckDetails)
		_ = json.Unmarshal(p.reviews, &pr.Reviews)
		if err := tx.QueryRow(ctx, `SELECT count(*) FROM events WHERE task_id = $1 AND event_type = 'pull_request.commented'
			AND (payload->>'number')::int = $2 AND payload->>'repo' = $3`, c.TaskID, pr.Number, pr.Repo).Scan(&pr.FeedbackTotal); err != nil {
			return nil, err
		}
		// The latest feedbackMax, oldest first. Acted on: a Run of this task
		// was sent the same author's words about the same repository and
		// path. runs.pr_feedback keeps what woke each fixer, not the
		// comment's id, so this is the closest match there is; a fix sent
		// before repo was recorded (a one-repository task) matches by path.
		frows, err := tx.Query(ctx, `SELECT COALESCE(e.payload->>'feedbackId', ''), COALESCE(e.payload->>'author', ''), COALESCE(e.payload->>'kind', ''),
				COALESCE(e.payload->>'path', ''), COALESCE(e.payload->>'body', ''), e.occurred_at::text,
				COALESCE((SELECT r.id FROM runs r, jsonb_array_elements(COALESCE(r.pr_feedback, '[]')) f
					WHERE r.task_id = e.task_id AND f->>'source' = 'review' AND f->>'author' = e.payload->>'author'
					  AND f->>'body' = e.payload->>'body'
					  AND COALESCE(f->>'repo', $3) = $3
					  AND COALESCE(f->>'path', '') = COALESCE(e.payload->>'path', '')
					ORDER BY r.created_at LIMIT 1), ''),
				COALESCE(e.payload->>'ignored', '')
			FROM (SELECT * FROM events WHERE task_id = $1 AND event_type = 'pull_request.commented'
				AND (payload->>'number')::int = $2 AND payload->>'repo' = $3 ORDER BY cursor DESC LIMIT $4) e
			ORDER BY e.cursor`, c.TaskID, pr.Number, pr.Repo, feedbackMax)
		if err != nil {
			return nil, err
		}
		for frows.Next() {
			var f feedbackOut
			var body string
			if err := frows.Scan(&f.ID, &f.Author, &f.Kind, &f.Path, &body, &f.At, &f.ActedOnBy, &f.Ignored); err != nil {
				frows.Close()
				return nil, err
			}
			var short string
			short, f.Cut = excerpt(body, feedbackExcerpt)
			f.Excerpt = w.text(short, textCap)
			pr.Feedback = append(pr.Feedback, f)
		}
		if err := frows.Err(); err != nil {
			return nil, err
		}
		out = append(out, pr)
	}
	result := map[string]any{"pullRequests": out}
	// The workflows run_workflow dispatched, as the supervisor last stored
	// them: no GitHub read.
	// The newest delivery.DispatchesListed, and how many in all.
	dispatches, total, err := delivery.TaskDispatchesTx(ctx, tx, c.TaskID)
	if err != nil {
		return nil, err
	}
	if len(dispatches) > 0 {
		result["dispatches"] = dispatches
		result["dispatchCount"] = total
	}
	if len(ids) == 0 {
		return result, nil
	}
	texts, unknown, err := feedbackTexts(ctx, tx, c.TaskID, ids, w)
	if err != nil {
		return nil, err
	}
	result["feedback"] = texts
	if len(unknown) > 0 {
		result["unknownFeedback"] = unknown
	}
	return result, nil
}

// feedbackTexts are the task's feedback items ids names, in that order,
// each with its body as last recorded (a later comment_edited carries the
// new one), and the ids that name none of the task's.
func feedbackTexts(ctx context.Context, tx pgx.Tx, task string, ids []string, w wrapper) ([]feedbackTextOut, []string, error) {
	rows, err := tx.Query(ctx, `SELECT DISTINCT ON (l.payload->>'feedbackId') l.payload->>'feedbackId', COALESCE(l.payload->>'body', ''),
			COALESCE(o.payload->>'repo', ''), COALESCE((o.payload->>'number')::int, 0), COALESCE(o.payload->>'author', ''),
			COALESCE(o.payload->>'kind', ''), COALESCE(o.payload->>'path', ''), o.occurred_at::text
		FROM events l JOIN events o ON o.task_id = l.task_id AND o.event_type = $3 AND o.payload->>'feedbackId' = l.payload->>'feedbackId'
		WHERE l.task_id = $1 AND l.event_type IN ($3, $4) AND l.payload->>'feedbackId' = ANY($2)
		ORDER BY l.payload->>'feedbackId', l.cursor DESC`,
		task, ids, delivery.EvPullRequestCommented, delivery.EvPullRequestCommentEdited)
	if err != nil {
		return nil, nil, err
	}
	found := map[string]feedbackTextOut{}
	for rows.Next() {
		var f feedbackTextOut
		if err := rows.Scan(&f.ID, &f.Body, &f.Repo, &f.Number, &f.Author, &f.Kind, &f.Path, &f.At); err != nil {
			rows.Close()
			return nil, nil, err
		}
		f.Body = w.text(f.Body, textCap)
		found[f.ID] = f
	}
	if err := rows.Err(); err != nil {
		return nil, nil, err
	}
	texts, unknown := []feedbackTextOut{}, []string(nil)
	for _, id := range ids {
		if f, ok := found[id]; ok {
			texts = append(texts, f)
		} else {
			unknown = append(unknown, id)
		}
	}
	return texts, unknown, nil
}

// excerpt is s on one line, cut to n characters, and whether it was cut.
func excerpt(s string, n int) (string, bool) {
	s = strings.Join(strings.Fields(s), " ")
	if r := []rune(s); len(r) > n {
		return string(r[:n-1]) + "…", true
	}
	return s, false
}

// ---- the conductor's decisions ----------------------------------------------

// conducted maps a refusal of the delivery's to the tools' own.
func conducted[T any](out T, err error) (T, error) {
	var r delivery.Refusal
	if errors.As(err, &r) {
		refused := refusal{msg: r.Msg, blocked: r.Blocked, lifecycle: r.Lifecycle, invalidOpenAuthority: r.InvalidOpenAuthority}
		if r.Event != nil {
			refused.event = &refusedEvent{r.Event.Type, r.Event.Payload}
		}
		return out, refused
	}
	return out, err
}

type startPhaseIn struct {
	Phase      string             `json:"phase"`
	Categories []string           `json:"categories,omitempty"`
	Findings   []string           `json:"findings,omitempty"`
	Note       string             `json:"note,omitempty"`
	Round      *delivery.RoundAsk `json:"round,omitempty"`
	Then       *delivery.Then     `json:"then,omitempty"`
}

func startPhase(ctx context.Context, tx pgx.Tx, c Caller, in startPhaseIn) (map[string]any, error) {
	next, err := delivery.ConductStartPhase(ctx, tx, c.run(), delivery.StartPhase{Phase: strings.TrimSpace(in.Phase),
		Categories: in.Categories, FindingIDs: in.Findings, Note: in.Note, Then: in.Then, Round: in.Round})
	return conducted(map[string]any{"started": in.Phase, "next": next}, err)
}

type decideIn struct {
	Action    string           `json:"action"`
	Note      string           `json:"note,omitempty"`
	Choices   []decideChoiceIn `json:"choices,omitempty"`
	Recommend string           `json:"recommend,omitempty"`
}

type decideChoiceIn struct {
	Label       string `json:"label"`
	Description string `json:"description,omitempty"`
	Action      string `json:"action,omitempty"`
	Recommended bool   `json:"recommended,omitempty"`
}

func decide(ctx context.Context, tx pgx.Tx, c Caller, in decideIn) (map[string]any, error) {
	ask := delivery.DecideAsk{Recommend: in.Recommend}
	for _, ch := range in.Choices {
		ask.Choices = append(ask.Choices, delivery.DecideChoice{Label: ch.Label, Description: ch.Description,
			Action: ch.Action, Recommended: ch.Recommended})
	}
	return conducted(delivery.ConductDecideAsk(ctx, tx, c.run(), strings.TrimSpace(in.Action), in.Note, ask))
}

type dismissIn struct {
	ID     string `json:"id"`
	Reason string `json:"reason"`
}

func dismissFinding(ctx context.Context, tx pgx.Tx, c Caller, in dismissIn) (map[string]any, error) {
	err := delivery.ConductDismiss(ctx, tx, c.run(), strings.TrimSpace(in.ID), in.Reason)
	return conducted(map[string]any{"dismissed": in.ID}, err)
}

type answerReviewQuestionIn struct {
	ID       string `json:"id"`
	Answer   string `json:"answer,omitempty"`
	Withdraw bool   `json:"withdraw,omitempty"`
	Reason   string `json:"reason,omitempty"`
}

func answerReviewQuestion(ctx context.Context, tx pgx.Tx, c Caller, in answerReviewQuestionIn) (map[string]any, error) {
	out, err := delivery.ConductAnswerReviewQuestion(ctx, tx, c.run(), strings.TrimSpace(in.ID), in.Answer, in.Withdraw, in.Reason)
	if err == nil && c.env.kick != nil {
		c.env.kick()
	}
	return conducted(map[string]any{"id": out.ID, "status": out.Status}, err)
}

type forwardReviewQuestionIn struct {
	ID string `json:"id"`
}

func forwardReviewQuestion(ctx context.Context, tx pgx.Tx, c Caller, in forwardReviewQuestionIn) (map[string]any, error) {
	out, err := delivery.ForwardReviewQuestion(ctx, tx, c.run(), strings.TrimSpace(in.ID))
	if err == nil && c.env.kick != nil {
		c.env.kick()
	}
	return conducted(map[string]any{"id": out.ID, "status": out.Status, "addressee": "person"}, err)
}

type decideRepositoryRequestIn struct {
	ID     string `json:"id"`
	Action string `json:"action"`
	Note   string `json:"note,omitempty"`
}

func decideRepositoryRequest(ctx context.Context, tx pgx.Tx, c Caller, in decideRepositoryRequestIn) (map[string]any, error) {
	out, err := delivery.ConductDecideRepositoryRequest(ctx, tx, c.run(), strings.TrimSpace(in.ID), strings.TrimSpace(in.Action), strings.TrimSpace(in.Note))
	if err == nil && c.env.kick != nil {
		c.env.kick()
	}
	return conducted(map[string]any{"id": out.ID, "status": out.Status}, err)
}

type decideEscalationIn struct {
	Action string `json:"action"`
	Note   string `json:"note,omitempty"`
}

func decideEscalation(ctx context.Context, tx pgx.Tx, c Caller, in decideEscalationIn) (map[string]any, error) {
	out, err := delivery.ConductDecideEscalation(ctx, tx, c.run(), strings.TrimSpace(in.Action), in.Note)
	if err == nil && c.env.kick != nil {
		c.env.kick()
	}
	return conducted(out, err)
}

type steerIn struct {
	Run         string   `json:"run"`
	Text        string   `json:"text,omitempty"`
	Interrupt   bool     `json:"interrupt,omitempty"`
	FeedbackIDs []string `json:"feedbackIds,omitempty"`
}

func steer(ctx context.Context, tx pgx.Tx, c Caller, in steerIn) (map[string]any, error) {
	st, lands, err := delivery.ConductSteerFeedback(ctx, tx, c.run(), strings.TrimSpace(in.Run), in.Text, in.Interrupt, uniquePaths(in.FeedbackIDs))
	if err != nil {
		return conducted[map[string]any](nil, err)
	}
	if c.env.kick != nil {
		c.env.kick()
	}
	out := map[string]any{"directiveId": st.ID, "run": in.Run, "next": steerNext}
	if lands != "" {
		out["lands"] = lands
	}
	return out, nil
}

type restartRunIn struct {
	Run  string `json:"run"`
	Note string `json:"note"`
	Tier string `json:"tier,omitempty"`
}

// restartRun is restart_run: a fresh Run in the stuck one's slot. Under the
// Chat lock, as steer's check is, then the task's lock order.
func restartRun(ctx context.Context, tx pgx.Tx, c Caller, in restartRunIn) (map[string]any, error) {
	if err := delivery.LockChat(ctx, tx, c.TaskID); err != nil {
		return nil, err
	}
	var live bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM runs r WHERE r.id = $1 AND r.task_id = $2 AND `+delivery.LiveConductor+`
		AND NOT COALESCE(`+delivery.Ending+`, false))`, c.RunID, c.TaskID).Scan(&live); err != nil {
		return nil, err
	}
	if !live {
		return nil, refuseText(rYouAreNoLongerThisTask)
	}
	id, err := delivery.RestartRunTx(ctx, tx, c.Org, c.TaskID, delivery.Restart{RunID: strings.TrimSpace(in.Run), Note: in.Note,
		Tier: strings.TrimSpace(in.Tier), Actor: delivery.Writer{ActorType: ledger.ActorAgent, ActorID: c.RunID}, Conductor: c.RunID})
	if err != nil {
		return conducted[map[string]any](nil, err)
	}
	if c.env.kick != nil {
		c.env.kick()
	}
	return map[string]any{"restarted": in.Run, "run": id, "next": restartNext}, nil
}

type stopRunIn struct {
	Run    string `json:"run"`
	Reason string `json:"reason"`
}

// stopRun is stop_run: the conductor stops a child agent it started.
func stopRun(ctx context.Context, tx pgx.Tx, c Caller, in stopRunIn) (map[string]any, error) {
	status, err := delivery.ConductStopRunTx(ctx, tx, c.run(), strings.TrimSpace(in.Run), in.Reason)
	if err != nil {
		return conducted[map[string]any](nil, err)
	}
	if c.env.kick != nil {
		c.env.kick()
	}
	return map[string]any{"stopped": in.Run, "status": status, "next": stopNext}, nil
}

type recoverRunIn struct {
	Run    string `json:"run"`
	Branch string `json:"branch,omitempty"`
	Note   string `json:"note,omitempty"`
}

// recoverRun is recover_run: the conductor asks for an ended Run's
// committed work to be pushed to a branch of its own; the recovery worker
// does it and wakes the conductor.
func recoverRun(ctx context.Context, tx pgx.Tx, c Caller, in recoverRunIn) (map[string]any, error) {
	rec, err := delivery.ConductRecoverTx(ctx, tx, c.run(), delivery.RecoverAsk{Run: in.Run, Branch: in.Branch, Note: in.Note})
	if err != nil {
		return conducted[map[string]any](nil, err)
	}
	if c.env.kick != nil {
		c.env.kick()
	}
	if rec.Ended {
		return map[string]any{"recoveryId": rec.ID, "run": rec.Run, "branch": rec.Branch, "status": rec.Status, "ended": true,
			"error": rec.Error, "next": recoverEndedNext(rec.Status, rec.Error, delivery.RecoveredBranchPrefix(c.TaskID))}, nil
	}
	return map[string]any{"recoveryId": rec.ID, "run": rec.Run, "branch": rec.Branch, "status": rec.Status, "next": recoverNext}, nil
}

// recoverEndedNext is recover_run's answer for a recovery asked again
// after it ended: how it ended, and, when it pushed nothing, where another
// try must go. Its own wake tells the conductor once, if it has not yet.
func recoverEndedNext(status, why, prefix string) string {
	return recoverEndedResult.Render(struct {
		Status, Error, Prefix string
		Expired               bool
	}{status, why, prefix, why == delivery.RecoverySecretsExpired})
}

type replyIn struct {
	PR        string `json:"pr"`
	Text      string `json:"text"`
	InReplyTo string `json:"in_reply_to,omitempty"`
}

// forgeFor resolves the caller's organization's GitHub client before the
// call's transaction opens: the resolver reads in a transaction of its own.
func forgeFor(ctx context.Context, c Caller, _ json.RawMessage) any {
	if c.env.forges == nil {
		return nil
	}
	gh, err := c.env.forges.For(ctx, c.Org)
	if err != nil {
		return err
	}
	return gh
}

// githubOf is the client forgeFor resolved.
func githubOf(c Caller) (*forge.GitHub, error) {
	switch p := c.env.prepared.(type) {
	case error:
		return nil, p
	case *forge.GitHub:
		return p, nil
	case rerunPrepared:
		return p.gh, nil
	}
	return nil, nil
}

// reply_on_pull_request is checked under the task's Chat lock, posted with
// no transaction open, then recorded (delivery.ReplyPost).
func replyOnPullRequest(ctx context.Context, tx pgx.Tx, c Caller, in replyIn) (delivery.ReplyPost, error) {
	gh, err := githubOf(c)
	if err != nil {
		return delivery.ReplyPost{}, err
	}
	return conducted(delivery.CheckReplyTx(ctx, tx, c.run(), gh, delivery.Reply{PR: in.PR, Text: in.Text, InReplyTo: in.InReplyTo}))
}

func postReply(ctx context.Context, c Caller, p delivery.ReplyPost) (forge.Posted, error) {
	gh, err := githubOf(c)
	if err != nil {
		return forge.Posted{}, err
	}
	return conducted(delivery.PostReply(ctx, gh, p))
}

func recordReply(ctx context.Context, tx pgx.Tx, _ Caller, p delivery.ReplyPost, posted forge.Posted) (delivery.Replied, error) {
	return delivery.RecordReplyTx(ctx, tx, p, posted)
}

type askAuthorIn struct {
	PR        string `json:"pr"`
	Question  string `json:"question"`
	FindingID string `json:"finding_id,omitempty"`
}

// ask_author is a review-only conductor's question to the pull request's
// author: checked and recorded open under the Chat lock, posted with no
// transaction open, then recorded (delivery.AskPost).
func askAuthor(ctx context.Context, tx pgx.Tx, c Caller, in askAuthorIn) (delivery.AskPost, error) {
	gh, err := githubOf(c)
	if err != nil {
		return delivery.AskPost{}, err
	}
	return conducted(delivery.CheckAskAuthorTx(ctx, tx, c.run(), gh, delivery.AskAuthor{PR: in.PR, Question: in.Question, FindingID: in.FindingID}))
}

func postAsk(ctx context.Context, c Caller, p delivery.AskPost) (delivery.AskPosted, error) {
	gh, err := githubOf(c)
	if err != nil {
		return delivery.AskPosted{}, err
	}
	got := delivery.PostAsk(ctx, gh, p)
	if got.Refused != "" {
		// GitHub did not take it: the question, committed open in the
		// check, is withdrawn in a transaction of its own (the call's
		// Refusal records nothing more).
		if err := c.env.db.InOrg(ctx, c.Org, func(tx pgx.Tx) error {
			return delivery.WithdrawRefusedAskTx(ctx, tx, p, got.Refused)
		}); err != nil {
			return got, err
		}
		return conducted(got, delivery.RefuseAsk(got.Refused))
	}
	return got, nil
}

func recordAsk(ctx context.Context, tx pgx.Tx, _ Caller, p delivery.AskPost, got delivery.AskPosted) (delivery.AskedOut, error) {
	return delivery.RecordAskTx(ctx, tx, p, got)
}

type publishIn struct {
	Message string `json:"message,omitempty"`
}

func publish(ctx context.Context, tx pgx.Tx, c Caller, in publishIn) (map[string]any, error) {
	id, err := delivery.ConductPublish(ctx, tx, c.run(), in.Message)
	if err != nil {
		return conducted[map[string]any](nil, err)
	}
	if c.env.kick != nil {
		c.env.kick()
	}
	return map[string]any{"publishId": id, "status": "publishing", "next": publishNext}, nil
}

type updateTaskIn struct {
	Goal               *string      `json:"goal,omitempty"`
	AcceptanceCriteria *[]string    `json:"acceptanceCriteria,omitempty"`
	AddRelations       []relationIn `json:"addRelations,omitempty"`
	RemoveRelations    []relationIn `json:"removeRelations,omitempty"`
	QuestionID         string       `json:"questionId,omitempty"`
}

type relationIn struct {
	Kind string `json:"kind"`
	Task string `json:"task"`
	Why  string `json:"why,omitempty"`
}

// edgesOf resolves update_task's relations to edges of the caller's task.
func edgesOf(ctx context.Context, tx pgx.Tx, c Caller, in []relationIn) ([]delivery.Edge, error) {
	var out []delivery.Edge
	for _, r := range in {
		kind := strings.TrimSpace(r.Kind)
		if kind != delivery.SideBlockedBy && kind != delivery.SideBlocks && kind != delivery.SideRelated {
			return nil, refuse(rRelationKindBlockedByBlocksOr, r.Kind)
		}
		other, ok, err := delivery.TaskByOrgKey(ctx, tx, r.Task)
		if err != nil {
			return nil, err
		}
		if !ok {
			return nil, refuse(rNoTaskInThisOrganisation, r.Task)
		}
		if err := fenced(ctx, tx, c, other.ProjectID, ""); err != nil {
			return nil, err
		}
		here, err := hereOf(ctx, tx, c)
		if err != nil {
			return nil, err
		}
		out = append(out, delivery.Edge{Here: here, Other: other, Side: kind, Why: r.Why})
	}
	return out, nil
}

func hereOf(ctx context.Context, tx pgx.Tx, c Caller) (delivery.RelatedTask, error) {
	key, err := delivery.TaskKeyOf(ctx, tx, c.TaskID)
	return delivery.RelatedTask{ID: c.TaskID, Key: key, ProjectID: c.ProjectID}, err
}

func updateTask(ctx context.Context, tx pgx.Tx, c Caller, in updateTaskIn) (map[string]any, error) {
	relations := len(in.AddRelations)+len(in.RemoveRelations) > 0
	var present []string
	if relations {
		add, err := edgesOf(ctx, tx, c, in.AddRelations)
		if err != nil {
			return nil, err
		}
		remove, err := edgesOf(ctx, tx, c, in.RemoveRelations)
		if err != nil {
			return nil, err
		}
		if present, err = delivery.ConductRelationsTx(ctx, tx, c.run(), add, remove); err != nil {
			return conducted[map[string]any](nil, err)
		}
		if in.Goal == nil && in.AcceptanceCriteria == nil {
			return withPresent(map[string]any{"updated": true, "next": relationsWrittenNext}, present), nil
		}
	}
	spec := delivery.TaskSpec{Goal: in.Goal, QuestionID: in.QuestionID}
	if in.AcceptanceCriteria != nil {
		spec.Criteria, spec.HasCriteria = *in.AcceptanceCriteria, true
	}
	switch {
	case in.Goal != nil && utf16Len(strings.TrimFunc(*in.Goal, isJSSpace)) < GoalMin:
		return nil, refuse(rGoalAtLeastCharacters, GoalMin)
	case in.Goal != nil && utf16Len(*in.Goal) > GoalMax || len(spec.Criteria) > 50:
		return nil, refuse(rTooLongGoalAtMostCharacters, GoalMax)
	case criteriaLength(spec.Criteria) > CriteriaMax:
		return nil, refuse(rAcceptanceCriteriaTooLongAtMost, CriteriaMax)
	}
	err := delivery.ConductUpdateTask(ctx, tx, c.run(), spec)
	next := taskUpdatedNext
	if strings.TrimSpace(in.QuestionID) != "" {
		next = answerWrittenNext
	}
	return conducted(withPresent(map[string]any{"updated": true, "next": next}, present), err)
}

// withPresent adds to update_task's answer the relations it was asked to
// add that were there already, and says so.
func withPresent(out map[string]any, present []string) map[string]any {
	if len(present) > 0 {
		out["alreadyRelated"] = present
		out["note"] = relationsPresent.Render(present)
	}
	return out
}
