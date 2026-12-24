// Package fakegithub is a stand-in for the GitHub REST endpoints dude uses,
// backed by a real bare git repository, for the orchestrator's tests.
//
// Branch updates obey GitHub's rules — a non-forced update must be a
// fast-forward — because that rule is what keeps dude from overwriting a
// person's commits, and a fake that allowed anything would hide a bug there.
package fakegithub

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/marciomartins/dude/orchestrator/internal/fakegit"
)

type Pull struct {
	Number   int
	Head     string
	Base     string
	Title    string
	Body     string
	State    string
	Draft    bool
	MergedAt *string
	// GitHub's merge_commit_sha: the fake merges nothing, so the head.
	MergeSHA *string
	// Who opened it: OpenAs for the creating token, else the poster.
	Author string
	// Logins, and teams as "org/slug", asked for a review.
	Requested []string
	Comments  []Comment
	// Line comments, in review threads: a reply names the comment it
	// answers (InReplyTo).
	LineComments []Comment
	// Reviews submitted, oldest first: each keeps its id, as GitHub's do.
	Reviews []Review
	// GitHub refuses comments on it, as on a locked conversation.
	Locked bool
	// The repository its head is in, owner/name, when not this one (a fork).
	HeadRepo string
	Labels   []string
}

type Review struct {
	ID          int64
	Login       string
	State, Body string
	SubmittedAt string
	// The head it was submitted on.
	CommitID string
}

type Comment struct {
	ID        int64
	Author    string
	Body      string
	Path      string
	CreatedAt string
	// Set when the comment is edited, as GitHub's updated_at.
	UpdatedAt string
	InReplyTo int64
	// A line comment's line in the file; 0 for none.
	Line int
	// The review a line comment was submitted in (POST /pulls/{n}/reviews);
	// 0 for one left on its own.
	ReviewID int64
}

type Server struct {
	Repo  string // bare repository path
	Slug  string // owner/repo
	mu    sync.Mutex
	pulls map[int]*Pull
	Hooks []map[string]any
	// How many PATCHes of a hook were taken.
	HookPatches int
	// The combined status every commit reports; "" is success.
	checks string
	// More jobs of SetChecks("run:…")'s workflow run, by id, reported as
	// its one check run is: a matrix (name "e2e (n)").
	MatrixJobs []int64
	// Who the token comments as; "" is Login. A personal access token
	// comments as its owner, often a person rather than a bot.
	Poster string
	// Repository permission by login; one not named has write access, as
	// the people in these tests are the team.
	Permissions map[string]string
	// Pull requests GitHub says conflict with their base.
	Conflicting map[int]bool
	// Review threads left unresolved, by pull request.
	Unresolved map[int]int
	// Update-branch and merge requests received, by pull request.
	Updates, Merges []int
	// The expected_head_sha each update-branch request carried, in order
	// ("" when it carried none).
	UpdateHeads []string
	// Check runs asked to run again: through the checks API, and Actions
	// jobs through the Actions API (each failed job of a workflow run
	// re-run); the workflow runs re-run.
	Rerequested, JobsRerun, RunsRerun []int64
	// GitHub has not worked out whether it merges yet (after a push).
	MergeableUnknown map[int]bool
	// The head a pull request's read shows instead of its branch's commit,
	// by pull request: GitHub moves a pull request's head a few seconds
	// after its branch moves.
	LaggingHead map[int]string
	// A status a branch's ref read answers instead, by branch (502: GitHub
	// failing).
	RefStatus map[string]int
	// The collaborator permission endpoint refuses (a token without the
	// scope).
	PermissionRefused bool
	// Update-branch requests fail as GitHub does when it is down.
	UpdateDown bool
	// The next this many update-branch requests answer 500, as GitHub
	// does when it fails one, then they go through.
	UpdateFailures int
	// Those failing update-branch requests update the branch first, as
	// GitHub does when it acts and then fails to answer.
	UpdateFailuresApply bool
	// Update-branch requests get no answer: the connection is dropped.
	UpdateDisconnect bool
	// The check-runs listing refuses, as for a fine-grained token.
	CheckRunsForbidden bool
	// When set, the check-runs listing answers 403 with this message and
	// no rate-limit headers, as GitHub's abuse-detection limit does.
	CheckRunsForbiddenMessage string
	// Authorization headers on POST /pulls, and an optional refusal by token.
	OpenAuth   []string
	OpenRefuse map[string]int
	// The login a bearer token opens pull requests as (a person's OAuth
	// token opens as that person); a token not named opens as poster().
	OpenAs map[string]string
	// LoseOpenResponses creates the pull request, then answers 502.
	LoseOpenResponses int
	// LoseMergeResponses makes the merge POST /merges asks for, then
	// answers 502.
	LoseMergeResponses int
	// CompareAnswer, when set, may change a compare's answer before it is
	// sent: base and head as the request named them.
	CompareAnswer     func(base, head string, answer map[string]any)
	ReceiveStatus     int
	ReceiveBody       string
	ReceiveHeaders    http.Header
	ReceiveToken      string
	ReceiveRequests   []string
	ReceiveDisconnect bool
	// Intercept, when set, sees each API request before the fake answers
	// it, without the fake's lock: it may block (a slow GitHub), or return
	// a status to fail the request with (0 answers it as usual).
	Intercept func(r *http.Request) int
	// FailAfter, when set, is asked likewise, but the fake does what the
	// request asks before it answers with the status: the work is done and
	// its answer lost.
	FailAfter func(r *http.Request) int
	// Every review request received, refused or not, in order.
	ReviewRequests []ReviewRequest
	// Every request taken back (DELETE requested_reviewers), in order.
	ReviewRemovals []ReviewRequest
	// The review_requested events GitHub sent, in order: one per reviewer
	// newly requested, none for one whose request was still pending.
	ReviewRequestedEvents []ReviewRequestedEvent
	// When set, review requests are refused with this status.
	ReviewRequestStatus int
	// A user's GitHub type ("User", "Bot") when its login does not say.
	UserTypes map[string]string
	// Branches GitHub reports as protected (a rule or a ruleset applies).
	Protected map[string]bool
	// What protection on a branch requires, by branch: the checks that
	// must pass, and approving reviews (a ruleset's pull_request rule).
	// Either named protects the branch.
	RequiredChecks    map[string][]string
	RequiredApprovals map[string]int
	// GitHub's mergeable_state a pull request's read shows instead of the
	// one the fake works out (clean or dirty), by pull request: behind,
	// blocked, unstable, has_hooks.
	MergeableStates map[int]string
	// Review threads resolved, by thread id (ThreadID), and draft pull
	// requests marked ready, through GraphQL.
	ResolvedThreads map[string]bool
	// Review threads GitHub reports as outdated, by thread id.
	OutdatedThreads map[string]bool
	MarkedReady     []int
	// When set, the review-thread query (with comment ids) fails with it.
	ThreadsStatus int
	// Issues (reads.go), and every API request received (Requests).
	issues   map[int]*Issue
	requests []string
	// The writes a reviewer sees, in the order GitHub took them (Writes):
	// "reply line-comment-<id>" (a reply in that line comment's thread),
	// "comment <number>" (a conversation comment), "resolve <thread id>".
	writes []string
	// Every head a branch was moved to through the API, in order
	// (BranchLog).
	moves []move
	// Requests left of GitHub's hourly limit, by resource (core, graphql,
	// search): answers carry them as X-RateLimit headers. Unset, none.
	RateRemaining map[string]int
	// merge-tree's and diff's answers, by the commits they were asked of.
	memo memo
	// Check runs by id, as GitHub reports them (joblogs.go); one not named
	// reports a failed test in its output. CheckRunStatus, when set, is
	// what a check run's read answers instead (403: no Checks permission).
	CheckRuns      map[int64]CheckRun
	CheckRunStatus int
	// The id the one check run of SetChecks("run:…") reports:
	// DefaultCheckRunID when unset. A re-run on GitHub is a new check run, with a new id: a job
	// re-run through the Actions API moves it on.
	CheckRunID int64
	// The id the one commit status of SetChecks("failure"), "success" or
	// "pending" reports, listed in the combined status when set; unset,
	// only the combined state is reported, with no statuses listed.
	StatusID int64
	// Actions job logs by id, the download host they redirect to, and a
	// status the logs endpoint answers instead (403: no permission), with
	// LogMessage as its message when set. LogSignature is the download
	// URL's sig query parameter ("short-lived" when unset).
	JobLogs      map[int64]string
	LogHost      string
	LogStatus    int
	LogMessage   string
	LogSignature string
	downloadAuth []string
	// Actions workflow runs by id (joblogs.go: SetWorkflowRun).
	WorkflowRuns map[int64]WorkflowRun
	// RunsOnCommit lists a commit's check runs as the jobs of every
	// WorkflowRun at that head, as GitHub does, in place of SetChecks'
	// "run:…" one. RunsListingStatus, when set, answers /actions/runs with
	// it (403, 404: no Actions); RunsListed counts the listings asked.
	RunsOnCommit      bool
	RunsListingStatus int
	RunsListed        int
	// HideRunChecks leaves those workflow runs' jobs out of the commit's
	// check runs (RunsOnCommit); JobLinksWithoutJob links each job to its
	// run alone (no /job/), so only its check suite names the run.
	HideRunChecks      []int64
	JobLinksWithoutJob bool
	// Workflow dispatches asked for (dispatch.go), in order; DispatchStatus,
	// when set, is what a dispatch answers instead (422: no
	// workflow_dispatch trigger). DispatchRunID, when set, is the id of a
	// run each dispatch creates, queued, as GitHub would (then bumped).
	// DispatchLegacy answers 204 even when asked for the run's details, as
	// an older GitHub or GHES does.
	Dispatches     []Dispatch
	DispatchStatus int
	DispatchRunID  int64
	DispatchLegacy bool
	// Review writes (reviews.go). RefuseDismissal answers every dismissal
	// 403, as protected branch rules do. ReviewTimeoutOnce takes the next
	// review, then cuts the connection before answering. ReviewFail5xx
	// answers that many review submissions 502, taking none of them, with
	// a Retry-After of ReviewRetryAfter seconds when that is set.
	// DismissFail5xx answers that many dismissals 502, dismissing nothing.
	// UpdateFail5xx answers that many review body edits 502 after taking
	// them (an ambiguous answer: the edit stands). NotInDiffOnce refuses
	// the next review with inline comments as GitHub does a line not in its
	// diff (422), whatever the lines: GitHub's diff disagreeing with /files.
	// RefuseUpdate answers every review body edit 403, taking none.
	RefuseDismissal   bool
	DismissFail5xx    int
	UpdateFail5xx     int
	RefuseUpdate      bool
	NotInDiffOnce     bool
	ReviewTimeoutOnce bool
	ReviewFail5xx     int
	ReviewRetryAfter  int
	// CommentTimeoutOnce takes the next conversation comment, then cuts
	// the connection before answering: dude cannot tell it was posted.
	CommentTimeoutOnce bool
	// CommentLostOnce cuts the connection of the next conversation
	// comment before taking it: it never posted, and dude cannot tell.
	CommentLostOnce bool
}

// NodeID is a pull request's GraphQL id.
func (s *Server) NodeID(number int) string {
	return fmt.Sprintf("PR_%s_%d", strings.ReplaceAll(s.Slug, "/", "__"), number)
}

// ThreadID is the GraphQL id of the review thread a root line comment
// opened.
func (s *Server) ThreadID(rootComment int64) string {
	return fmt.Sprintf("RT_%s_%d", strings.ReplaceAll(s.Slug, "/", "__"), rootComment)
}

// OpenAsPerson opens a pull request from head into base as a person does
// on GitHub, head branched from base with one commit; its number.
func (s *Server) OpenAsPerson(author, head, base, title string) int {
	s.Branch(head, base, "Start "+title)
	s.mu.Lock()
	defer s.mu.Unlock()
	p := &Pull{Number: len(s.pulls) + 1, Head: head, Base: base, Title: title, State: "open", Author: author}
	s.pulls[p.Number] = p
	return p.Number
}

// Branch makes branch from base with one commit of a person's on it, as
// pushing a branch to GitHub does; its SHA.
func (s *Server) Branch(branch, from, message string) string {
	if _, err := s.git("update-ref", "refs/heads/"+branch, "refs/heads/"+from, ""); err != nil {
		return ""
	}
	return s.CommitOnTop(branch, message)
}

// ReviewRequest is one POST to a pull request's requested_reviewers.
type ReviewRequest struct {
	Number int
	Logins []string
	// Teams asked, by slug (team_reviewers).
	Teams []string
	// The request's Authorization header.
	Auth string
}

// ReviewRequestedEvent is GitHub telling a reviewer (a login, or a team's
// "org/slug") they are asked: the timeline's event, and the webhook.
type ReviewRequestedEvent struct {
	Number   int
	Reviewer string
	At       time.Time
}

// request asks reviewer on p, as GitHub does: one already asked, whatever
// the case, stays asked and hears nothing. The caller holds s.mu.
func (s *Server) request(p *Pull, reviewer string) {
	if slices.ContainsFunc(p.Requested, func(l string) bool { return strings.EqualFold(l, reviewer) }) {
		return
	}
	p.Requested = append(p.Requested, reviewer)
	s.ReviewRequestedEvents = append(s.ReviewRequestedEvents, ReviewRequestedEvent{Number: p.Number, Reviewer: reviewer,
		At: time.Now().UTC().Truncate(time.Second)})
}

// team is a team of the repository's owner as Requested names it.
func (s *Server) team(slug string) string {
	owner, _, _ := strings.Cut(s.Slug, "/")
	return owner + "/" + slug
}

// reviewRequestedEvents answers the timeline query for them.
func (s *Server) reviewRequestedEvents(number int) map[string]any {
	s.mu.Lock()
	defer s.mu.Unlock()
	nodes := []any{}
	for _, e := range s.ReviewRequestedEvents {
		if e.Number != number {
			continue
		}
		who := map[string]string{"login": e.Reviewer}
		if strings.Contains(e.Reviewer, "/") {
			who = map[string]string{"combinedSlug": e.Reviewer}
		}
		nodes = append(nodes, map[string]any{"createdAt": e.At.Format(time.RFC3339), "requestedReviewer": who})
	}
	return map[string]any{"data": map[string]any{"repository": map[string]any{"pullRequest": map[string]any{
		"timelineItems": map[string]any{"nodes": nodes}}}}}
}

// The magnitudes of the ids GitHub hands out today, so every test runs
// with ids the size production sees (#465: a run id of 43314330828 did not
// fit the int4 Postgres inferred for a parameter). Run ids are past 4.3e10,
// job and check-run ids past 5e10, comment and review ids past both int4
// and uint32.
const (
	FirstRunID     int64 = 43_000_000_000
	FirstJobID     int64 = 50_000_000_000
	FirstCommentID int64 = 3_000_000_000
	// A repository id as GitHub issues them now.
	FirstRepositoryID int64 = 900_000_000
)

// JobID is the job or check-run id a test names n.
func JobID(n int64) int64 { return FirstJobID + n }

// DefaultCheckRunID is the id of SetChecks("run:…")'s one check run when a
// test sets none.
const DefaultCheckRunID = FirstJobID + 77

// DefaultWorkflowRunID is the workflow run of SetChecks("run:…")'s check
// runs, and of any job no WorkflowRun lists.
const DefaultWorkflowRunID = FirstRunID + 77

// Comment and review ids, unique across repositories as GitHub's are.
var nextID = func() *atomic.Int64 { var n atomic.Int64; n.Store(FirstCommentID); return &n }()

func New(repo, slug string) *Server {
	return &Server{Repo: repo, Slug: slug, pulls: map[int]*Pull{},
		Permissions: map[string]string{}, Conflicting: map[int]bool{}, Unresolved: map[int]int{}, MergeableUnknown: map[int]bool{}}
}

// Set changes the fake's state under its lock.
func (s *Server) Set(f func(s *Server)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	f(s)
}

// Reopen reopens a pull request closed without merging, as a person would.
func (s *Server) Reopen(number int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.pulls[number].State = "open"
}

// AdvanceBase commits to a pull request's base, as someone merging other
// work does: the pull request falls behind.
func (s *Server) AdvanceBase(base, message string) string {
	return s.CommitOnTop(base, message)
}

func (s *Server) git(args ...string) (string, error) {
	return s.gitAs("", args...)
}

// gitAs runs git with the given person as a commit's author and committer:
// commit-tree takes them from the environment, not from -c.
func (s *Server) gitAs(name string, args ...string) (string, error) {
	cmd := exec.Command("git", append([]string{"-C", s.Repo}, args...)...)
	if name != "" {
		cmd.Env = append(cmd.Environ(), "GIT_AUTHOR_NAME="+name, "GIT_AUTHOR_EMAIL="+email(name),
			"GIT_COMMITTER_NAME="+name, "GIT_COMMITTER_EMAIL="+email(name))
	}
	out, err := cmd.CombinedOutput()
	return strings.TrimSpace(string(out)), err
}

// SHA of a branch, or "".
func (s *Server) SHA(branch string) string {
	if r := s.repo(); r != nil {
		h, err := r.Resolve("refs/heads/" + branch)
		r.Close()
		switch {
		case err == nil:
			return h.String()
		case errors.Is(err, fakegit.ErrNotFound):
			return ""
		}
	}
	out, err := s.git("rev-parse", "--verify", "-q", "refs/heads/"+branch)
	if err != nil {
		return ""
	}
	return out
}

// CommitOnTop adds an empty commit to a branch, as a person on GitHub
// does with "Update branch" or a committed suggestion; its SHA.
func (s *Server) CommitOnTop(branch, message string) string {
	tree, _ := s.treeOf("refs/heads/" + branch)
	sha, err := s.commitTree("Alice", tree, message, "refs/heads/"+branch)
	if err != nil {
		return ""
	}
	if _, err := s.git("update-ref", "refs/heads/"+branch, sha); err != nil {
		return ""
	}
	return sha
}

// CommitFiles commits files (path → content) on top of a branch, as a
// person pushing their own work does; its SHA.
func (s *Server) CommitFiles(branch, message string, files map[string]string) string {
	cur := s.SHA(branch)
	tree, err := s.treeWith(cur, files)
	if err != nil {
		return ""
	}
	sha, err := s.commitTree("Alice", tree, message, cur)
	if err != nil {
		return ""
	}
	if _, err := s.git("update-ref", "refs/heads/"+branch, sha, cur); err != nil {
		return ""
	}
	return sha
}

// MergeInto merges from into branch on GitHub, as its Update branch button
// does: a merge commit whose first parent is the branch's head and whose
// second is from's. resolved overrides files of the merged tree, as a
// person resolving a conflict in GitHub's editor does. Its SHA, "" when
// git cannot merge them and resolved leaves the conflict.
func (s *Server) MergeInto(branch, from string, resolved map[string]string) string {
	return s.mergeAs("GitHub", branch, s.SHA(from), "Merge branch '"+from+"' into "+branch, resolved)
}

// MergeLocally is MergeInto made by a person on their own machine and
// pushed: the same parents, but not GitHub's commit.
func (s *Server) MergeLocally(branch, from string, resolved map[string]string) string {
	return s.mergeAs("Alice", branch, s.SHA(from), "Merge branch '"+from+"' into "+branch, resolved)
}

// MergeCommit merges the commit sha into branch on GitHub, as POST
// /merges does; its SHA, "" when they conflict.
func (s *Server) MergeCommit(branch, sha string) string {
	return s.mergeAs("GitHub", branch, sha, "Merge "+sha+" into "+branch, nil)
}

// MergeCommitResolved is MergeCommit with files of the merged tree
// overridden by resolved: GitHub's merge commit carrying other content.
func (s *Server) MergeCommitResolved(branch, sha string, resolved map[string]string) string {
	return s.mergeAs("GitHub", branch, sha, "Merge "+sha+" into "+branch, resolved)
}

func (s *Server) mergeAs(name, branch, other, message string, resolved map[string]string) string {
	head := s.SHA(branch)
	out, err := s.mergeTree(head, other)
	tree, _, _ := strings.Cut(out, "\n")
	if err != nil && len(resolved) == 0 {
		return ""
	}
	if tree, err = s.treeWith(tree, resolved); err != nil {
		return ""
	}
	sha, err := s.commitTree(name, tree, message, head, other)
	if err != nil {
		return ""
	}
	if _, err := s.git("update-ref", "refs/heads/"+branch, sha, head); err != nil {
		return ""
	}
	return sha
}

// treeWith is the tree of treeish with files written over it.
func (s *Server) treeWith(treeish string, files map[string]string) (string, error) {
	if r := s.repo(); r != nil {
		h, err := r.TreeWith(treeish, files)
		r.Close()
		if err == nil {
			return h.String(), nil
		}
	}
	index := s.Repo + "/index-" + strconv.FormatInt(nextID.Add(1), 10)
	defer os.Remove(index)
	env := []string{"GIT_INDEX_FILE=" + index}
	if _, err := s.gitEnv(env, "read-tree", treeish); err != nil {
		return "", err
	}
	for path, content := range files {
		blob, err := s.gitIn(content, "hash-object", "-w", "--stdin")
		if err != nil {
			return "", err
		}
		if _, err := s.gitEnv(env, "update-index", "--add", "--cacheinfo", "100644,"+blob+","+path); err != nil {
			return "", err
		}
	}
	return s.gitEnv(env, "write-tree")
}

func (s *Server) gitEnv(env []string, args ...string) (string, error) {
	cmd := exec.Command("git", append([]string{"-C", s.Repo}, args...)...)
	cmd.Env = append(cmd.Environ(), env...)
	out, err := cmd.CombinedOutput()
	return strings.TrimSpace(string(out)), err
}

func (s *Server) gitIn(stdin string, args ...string) (string, error) {
	cmd := exec.Command("git", append([]string{"-C", s.Repo}, args...)...)
	cmd.Stdin = strings.NewReader(stdin)
	out, err := cmd.Output()
	return strings.TrimSpace(string(out)), err
}

// Parents lists a commit's parents, first parent first.
func (s *Server) Parents(sha string) []string {
	if r := s.repo(); r != nil {
		c, err := r.Commit(sha)
		r.Close()
		if err == nil {
			out := []string{}
			for _, p := range c.ParentHashes {
				out = append(out, p.String())
			}
			return out
		}
	}
	out, err := s.git("rev-list", "--parents", "-n", "1", sha)
	if err != nil {
		return nil
	}
	return strings.Fields(out)[1:]
}

// Log lists a branch's commit subjects, newest first.
func (s *Server) Log(branch string) []string {
	out, _ := s.git("log", "--format=%s", "refs/heads/"+branch)
	if out == "" {
		return nil
	}
	return strings.Split(out, "\n")
}

func (s *Server) Pull(number int) *Pull {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.pulls[number]
}

func (s *Server) Pulls() []*Pull {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []*Pull
	for i := 1; i <= len(s.pulls); i++ {
		out = append(out, s.pulls[i])
	}
	return out
}

// Comment leaves a comment as a person would; its id.
func (s *Server) Comment(number int, author, body string) int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	id := nextID.Add(1)
	s.pulls[number].Comments = append(s.pulls[number].Comments,
		Comment{ID: id, Author: author, Body: body, CreatedAt: time.Now().UTC().Format(time.RFC3339)})
	return id
}

// LineComment leaves a comment on a line of a file, in a review thread of
// its own; its id.
func (s *Server) LineComment(number int, author, path, body string) int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	id := nextID.Add(1)
	s.pulls[number].LineComments = append(s.pulls[number].LineComments,
		Comment{ID: id, Author: author, Body: body, Path: path, CreatedAt: time.Now().UTC().Format(time.RFC3339)})
	return id
}

// ReplyInThread replies, as author, in the review thread of line comment
// to; its id. Its in_reply_to_id is the thread's root, as GitHub sets it
// for a reply to a reply too.
func (s *Server) ReplyInThread(number int, author string, to int64, body string) int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	p := s.pulls[number]
	c := Comment{ID: nextID.Add(1), Author: author, Body: body, CreatedAt: time.Now().UTC().Format(time.RFC3339)}
	p.inThread(&c, to)
	p.LineComments = append(p.LineComments, c)
	return c.ID
}

// inThread puts reply c in the review thread of line comment to: its path,
// and the thread's root as its in_reply_to_id, as GitHub sets it for a
// reply to a reply too. false when there is no such line comment.
func (p *Pull) inThread(c *Comment, to int64) bool {
	c.InReplyTo = to
	found := false
	for _, l := range p.LineComments {
		if l.ID == to {
			found, c.Path = true, l.Path
			if l.InReplyTo != 0 {
				c.InReplyTo = l.InReplyTo
			}
		}
	}
	return found
}

// EditComment changes a conversation or line comment's words, as its
// author editing it on GitHub does.
func (s *Server) EditComment(number int, id int64, body string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	p := s.pulls[number]
	for _, list := range [][]Comment{p.Comments, p.LineComments} {
		for i := range list {
			if list[i].ID == id {
				list[i].Body, list[i].UpdatedAt = body, time.Now().UTC().Format(time.RFC3339)
			}
		}
	}
}

// Login is who the token comments as: what a comment dude posts is by.
const Login = "dude-bot"

// Review records a reviewer's verdict: "APPROVED" or "CHANGES_REQUESTED".
func (s *Server) Review(number int, login, verdict string) {
	s.ReviewSaying(number, login, verdict, "")
}

// ReviewSaying submits a review with words in its box, on the pull
// request's head. As GitHub does, a submitted review satisfies the request
// for it: the reviewer leaves requested_reviewers.
func (s *Server) ReviewSaying(number int, login, verdict, body string) {
	sha := s.SHA(s.Pull(number).Head)
	s.mu.Lock()
	defer s.mu.Unlock()
	p := s.pulls[number]
	p.Reviews = append(p.Reviews, Review{ID: nextID.Add(1), Login: login, State: verdict, Body: body,
		SubmittedAt: time.Now().UTC().Format(time.RFC3339), CommitID: sha})
	p.Requested = slices.DeleteFunc(p.Requested, func(l string) bool { return strings.EqualFold(l, login) })
}

// RequestReview asks login for a review, as a person does on GitHub.
func (s *Server) RequestReview(number int, login string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.request(s.pulls[number], login)
}

// SetChecks sets the combined status of every commit: "success", "failure",
// "pending"; "none" for no CI at all; "run:<conclusion>" to report through
// a check run instead.
func (s *Server) SetChecks(state string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.checks = state
}

// Close closes a pull request without merging it, as a person would.
func (s *Server) Close(number int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.pulls[number].State = "closed"
}

// LockConversation locks a pull request's conversation: comments on it
// are refused.
func (s *Server) LockConversation(number int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.pulls[number].Locked = true
}

func (s *Server) Merge(number int) {
	s.mu.Lock()
	head := s.pulls[number].Head
	s.mu.Unlock()
	sha := s.SHA(head)
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now().UTC().Format(time.RFC3339)
	s.pulls[number].State, s.pulls[number].MergedAt, s.pulls[number].MergeSHA = "closed", &now, &sha
}

func (s *Server) Handler() http.Handler {
	prefix := "/repos/" + s.Slug
	mux := http.NewServeMux()
	mux.HandleFunc("GET /"+s.Slug+".git/info/refs", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.RawQuery != "service=git-receive-pack" {
			fail(w, 400, "expected receive-pack discovery")
			return
		}
		user, token, ok := r.BasicAuth()
		s.mu.Lock()
		s.ReceiveRequests = append(s.ReceiveRequests, token)
		status, expected, disconnect := s.ReceiveStatus, s.ReceiveToken, s.ReceiveDisconnect
		body, headers := s.ReceiveBody, s.ReceiveHeaders.Clone()
		s.mu.Unlock()
		if disconnect {
			conn, _, _ := w.(http.Hijacker).Hijack()
			_ = conn.Close()
			return
		}
		if !ok || user != "x-access-token" || token == "" || expected != "" && token != expected {
			status = 401
		}
		if status == 0 {
			status = 200
		}
		w.Header().Set("Content-Type", "application/x-git-receive-pack-advertisement")
		for name, values := range headers {
			w.Header()[name] = values
		}
		w.WriteHeader(status)
		if body == "" {
			body = "001f# service=git-receive-pack\n0000"
		}
		_, _ = w.Write([]byte(body))
	})
	mux.HandleFunc("GET "+prefix, func(w http.ResponseWriter, r *http.Request) {
		write(w, 200, map[string]any{"id": FirstRepositoryID, "default_branch": "main", "full_name": s.Slug})
	})
	mux.HandleFunc("POST "+prefix+"/merges", func(w http.ResponseWriter, r *http.Request) {
		var in struct{ Base, Head string }
		if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
			fail(w, 400, err.Error())
			return
		}
		from := s.SHA(in.Base)
		if from == "" {
			fail(w, 404, "Base not found")
			return
		}
		if s.isAncestor(in.Head, from) {
			w.WriteHeader(204)
			return
		}
		tree, err := s.mergeTree(from, in.Head)
		if err != nil {
			fail(w, 409, "Merge conflict")
			return
		}
		sha, err := s.commitTree("GitHub", strings.TrimSpace(tree), "Merge branch '"+in.Head+"' into "+in.Base, from, in.Head)
		if err == nil {
			_, err = s.git("update-ref", "refs/heads/"+in.Base, sha, from)
		}
		if err != nil {
			fail(w, 409, "Branch moved")
			return
		}
		s.moved(in.Base, sha)
		s.mu.Lock()
		lost := s.LoseMergeResponses > 0
		if lost {
			s.LoseMergeResponses--
		}
		s.mu.Unlock()
		if lost {
			fail(w, 502, "response lost")
			return
		}
		// As GitHub answers: the merge commit, with its parents.
		parents := []any{}
		for _, p := range s.Parents(sha) {
			parents = append(parents, map[string]string{"sha": p})
		}
		write(w, 201, map[string]any{"sha": sha, "parents": parents})
	})
	mux.HandleFunc("POST "+prefix+"/pulls", s.openPull)
	mux.HandleFunc("GET "+prefix+"/pulls", func(w http.ResponseWriter, r *http.Request) {
		owner, _, _ := strings.Cut(s.Slug, "/")
		head := strings.TrimPrefix(r.URL.Query().Get("head"), owner+":")
		s.mu.Lock()
		defer s.mu.Unlock()
		out := []map[string]any{}
		for _, p := range s.pulls {
			if p.State == "open" && p.Head == head && (r.URL.Query().Get("base") == "" || p.Base == r.URL.Query().Get("base")) {
				out = append(out, s.pullJSON(p))
			}
		}
		write(w, 200, out)
	})
	mux.HandleFunc("GET "+prefix+"/pulls/{n}", s.getPull)
	mux.HandleFunc("PATCH "+prefix+"/pulls/{n}", func(w http.ResponseWriter, r *http.Request) {
		p := s.number(w, r)
		if p == nil {
			return
		}
		var in struct{ State string }
		_ = json.NewDecoder(r.Body).Decode(&in)
		s.mu.Lock()
		defer s.mu.Unlock()
		if in.State == "closed" && p.MergedAt == nil {
			p.State = "closed"
		}
		write(w, 200, s.pullJSON(p))
	})
	mux.HandleFunc("GET "+prefix+"/pulls/{n}/reviews", s.reviews)
	mux.HandleFunc("POST "+prefix+"/pulls/{n}/reviews", s.postReview)
	mux.HandleFunc("PUT "+prefix+"/pulls/{n}/reviews/{id}/dismissals", s.dismissReview)
	mux.HandleFunc("PUT "+prefix+"/pulls/{n}/reviews/{id}", s.updateReview)
	mux.HandleFunc("GET "+prefix+"/pulls/{n}/reviews/{id}/comments", s.reviewComments)
	mux.HandleFunc("GET "+prefix+"/pulls/{n}/comments", s.lineComments)
	mux.HandleFunc("POST "+prefix+"/pulls/{n}/comments/{id}/replies", s.postComment)
	mux.HandleFunc("PATCH "+prefix+"/issues/{n}", func(w http.ResponseWriter, r *http.Request) {
		p := s.number(w, r)
		if p == nil {
			return
		}
		var in struct{ Body string }
		if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
			fail(w, 400, err.Error())
			return
		}
		if tooLong(w, in.Body) {
			return
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		p.Body = in.Body
		write(w, 200, s.pullJSON(p))
	})
	mux.HandleFunc("GET "+prefix+"/issues/{n}/comments", func(w http.ResponseWriter, r *http.Request) {
		if !s.issueComments(w, r) {
			s.comments(w, r)
		}
	})
	mux.HandleFunc("GET "+prefix+"/issues/{n}", s.getIssue)
	mux.HandleFunc("GET "+prefix+"/pulls/{n}/files", s.pullFiles)
	mux.HandleFunc("POST "+prefix+"/issues/{n}/comments", s.postComment)
	mux.HandleFunc("PATCH "+prefix+"/issues/comments/{id}", s.patchComment)
	// Who the token is: the account its comments are by.
	mux.HandleFunc("GET /user", func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		defer s.mu.Unlock()
		write(w, 200, map[string]any{"login": s.poster()})
	})
	mux.HandleFunc("GET "+prefix+"/commits/{sha}/status", s.status)
	mux.HandleFunc("GET "+prefix+"/commits/{sha}/check-runs", s.checkRuns)
	mux.HandleFunc("GET "+prefix+"/compare/{spec...}", s.compare)
	mux.HandleFunc("GET "+prefix+"/contents/{path...}", s.contents)
	mux.HandleFunc("PATCH "+prefix+"/git/refs/heads/{branch...}", s.updateRef)
	mux.HandleFunc("GET "+prefix+"/git/ref/heads/{branch...}", func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		status := s.RefStatus[r.PathValue("branch")]
		s.mu.Unlock()
		if status != 0 {
			fail(w, status, http.StatusText(status))
			return
		}
		sha := s.SHA(r.PathValue("branch"))
		if sha == "" {
			fail(w, 404, "Not Found")
			return
		}
		write(w, 200, map[string]any{"ref": "refs/heads/" + r.PathValue("branch"), "object": map[string]string{"sha": sha}})
	})
	mux.HandleFunc("POST "+prefix+"/git/refs", s.createRef)
	mux.HandleFunc("GET "+prefix+"/branches", func(w http.ResponseWriter, r *http.Request) {
		out, _ := s.git("for-each-ref", "--format=%(refname:short)", "refs/heads")
		names := []map[string]any{}
		for _, n := range strings.Fields(out) {
			names = append(names, map[string]any{"name": n})
		}
		write(w, 200, page(r, names))
	})
	mux.HandleFunc("GET "+prefix+"/branches/{branch...}", func(w http.ResponseWriter, r *http.Request) {
		branch := r.PathValue("branch")
		sha := s.SHA(branch)
		if sha == "" {
			fail(w, 404, "Branch not found")
			return
		}
		s.mu.Lock()
		checks, approvals := s.RequiredChecks[branch], s.RequiredApprovals[branch]
		protected := s.Protected[branch] || len(checks) > 0 || approvals > 0
		s.mu.Unlock()
		out := map[string]any{"name": branch, "protected": protected, "commit": map[string]string{"sha": sha}}
		if len(checks) > 0 {
			out["protection"] = map[string]any{"enabled": true,
				"required_status_checks": map[string]any{"enforcement_level": "non_admins", "contexts": checks}}
		}
		write(w, 200, out)
	})
	// The rules that apply to a branch, as rulesets give them: a
	// pull_request rule for required approvals, a required_status_checks
	// rule for required checks.
	mux.HandleFunc("GET "+prefix+"/rules/branches/{branch...}", func(w http.ResponseWriter, r *http.Request) {
		branch := r.PathValue("branch")
		s.mu.Lock()
		checks, approvals := s.RequiredChecks[branch], s.RequiredApprovals[branch]
		s.mu.Unlock()
		rules := []any{}
		if approvals > 0 {
			rules = append(rules, map[string]any{"type": "pull_request",
				"parameters": map[string]any{"required_approving_review_count": approvals}})
		}
		if len(checks) > 0 {
			var required []any
			for _, c := range checks {
				required = append(required, map[string]string{"context": c})
			}
			rules = append(rules, map[string]any{"type": "required_status_checks",
				"parameters": map[string]any{"required_status_checks": required}})
		}
		write(w, 200, rules)
	})
	mux.HandleFunc("DELETE "+prefix+"/git/refs/heads/{branch...}", s.deleteRef)
	mux.HandleFunc("GET "+prefix+"/collaborators/{login}/permission", func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		p, ok := s.Permissions[r.PathValue("login")]
		refused := s.PermissionRefused
		s.mu.Unlock()
		if refused {
			fail(w, 403, "Resource not accessible by personal access token")
			return
		}
		if !ok {
			p = "write"
		}
		if p == "none" {
			fail(w, 404, "Not a collaborator")
			return
		}
		write(w, 200, map[string]string{"permission": p, "role_name": p})
	})
	mux.HandleFunc("GET "+prefix+"/commits/{sha}", func(w http.ResponseWriter, r *http.Request) {
		out, err := s.authorOf(r.PathValue("sha"))
		if err != nil {
			fail(w, 404, "No commit found")
			return
		}
		committer := map[string]string{"name": "Alice"}
		verified := false
		if out == "GitHub" {
			committer = map[string]string{"name": "GitHub"}
			verified = true
		}
		parents := []any{}
		for _, p := range s.Parents(r.PathValue("sha")) {
			parents = append(parents, map[string]string{"sha": p})
		}
		write(w, 200, map[string]any{"author": nil, "committer": map[string]string{"login": map[bool]string{true: "web-flow", false: ""}[verified]}, "commit": map[string]any{
			"author": map[string]string{"name": out}, "committer": committer,
			"verification": map[string]bool{"verified": verified}}, "parents": parents})
	})
	mux.HandleFunc("PUT "+prefix+"/pulls/{n}/update-branch", func(w http.ResponseWriter, r *http.Request) {
		p := s.number(w, r)
		if p == nil {
			return
		}
		var in struct {
			ExpectedHeadSHA string `json:"expected_head_sha"`
		}
		if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
			fail(w, 400, err.Error())
			return
		}
		s.mu.Lock()
		conflicting, down, failing := s.Conflicting[p.Number], s.UpdateDown, s.UpdateFailures > 0
		applies, disconnect := failing && s.UpdateFailuresApply, s.UpdateDisconnect
		if failing {
			s.UpdateFailures--
		}
		s.Updates = append(s.Updates, p.Number)
		s.UpdateHeads = append(s.UpdateHeads, in.ExpectedHeadSHA)
		s.mu.Unlock()
		if disconnect {
			if conn, _, err := w.(http.Hijacker).Hijack(); err == nil {
				_ = conn.Close()
			}
			return
		}
		if down {
			fail(w, 502, "Server Error")
			return
		}
		if failing && !applies {
			fail(w, 500, "Server Error")
			return
		}
		if conflicting {
			fail(w, 422, "merge conflict between base and head")
			return
		}
		head := s.SHA(p.Head)
		if in.ExpectedHeadSHA != "" && in.ExpectedHeadSHA != head {
			fail(w, 422, "Head branch was modified. Review and try again.")
			return
		}
		base := s.SHA(p.Base)
		tree, err := s.mergeTree(head, base)
		if err != nil {
			fail(w, 422, "merge conflict between base and head")
			return
		}
		// The old head guards the ref update even if it moves during the merge.
		sha, err := s.commitTree("GitHub", tree, "Merge branch '"+p.Base+"' into "+p.Head, head, base)
		if err == nil {
			_, err = s.git("update-ref", "refs/heads/"+p.Head, sha, head)
		}
		if err != nil {
			fail(w, 422, sha)
			return
		}
		s.moved(p.Head, sha)
		if applies {
			fail(w, 500, "Server Error")
			return
		}
		write(w, 202, map[string]string{"message": "Updating pull request branch."})
	})
	mux.HandleFunc("PUT "+prefix+"/pulls/{n}/merge", func(w http.ResponseWriter, r *http.Request) {
		p := s.number(w, r)
		if p == nil {
			return
		}
		var in struct {
			SHA string `json:"sha"`
		}
		_ = json.NewDecoder(r.Body).Decode(&in)
		if in.SHA != "" && in.SHA != s.SHA(p.Head) {
			fail(w, 409, "Head branch was modified. Review and try the merge again.")
			return
		}
		s.mu.Lock()
		s.Merges = append(s.Merges, p.Number)
		s.mu.Unlock()
		s.Merge(p.Number)
		write(w, 200, map[string]any{"merged": true, "sha": s.SHA(p.Head)})
	})
	mux.HandleFunc("POST "+prefix+"/pulls/{n}/requested_reviewers", func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			Reviewers []string `json:"reviewers"`
			Teams     []string `json:"team_reviewers"`
		}
		_ = json.NewDecoder(r.Body).Decode(&in)
		if p := s.number(w, r); p != nil {
			s.mu.Lock()
			defer s.mu.Unlock()
			s.ReviewRequests = append(s.ReviewRequests, ReviewRequest{Number: p.Number, Logins: in.Reviewers, Teams: in.Teams,
				Auth: r.Header.Get("Authorization")})
			if s.ReviewRequestStatus != 0 {
				fail(w, s.ReviewRequestStatus, "Validation Failed")
				return
			}
			// As GitHub: one login it will not ask refuses the whole request.
			for _, l := range in.Reviewers {
				switch {
				case strings.EqualFold(l, p.Author):
					fail(w, 422, "Review cannot be requested from pull request author.")
					return
				case s.Permissions[l] == "none" || strings.HasSuffix(l, "[bot]"):
					fail(w, 422, "Reviews may only be requested from collaborators. One or more of the users or teams you specified is not a collaborator of the "+s.Slug+" repository.")
					return
				}
			}
			for _, t := range in.Teams {
				if s.Permissions[s.team(t)] == "none" {
					fail(w, 422, "Reviews may only be requested from collaborators. One or more of the users or teams you specified is not a collaborator of the "+s.Slug+" repository.")
					return
				}
			}
			for _, l := range in.Reviewers {
				s.request(p, l)
			}
			for _, t := range in.Teams {
				s.request(p, s.team(t))
			}
			write(w, 201, s.pullJSON(p))
		}
	})
	mux.HandleFunc("DELETE "+prefix+"/pulls/{n}/requested_reviewers", func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			Reviewers []string `json:"reviewers"`
			Teams     []string `json:"team_reviewers"`
		}
		_ = json.NewDecoder(r.Body).Decode(&in)
		if p := s.number(w, r); p != nil {
			s.mu.Lock()
			defer s.mu.Unlock()
			s.ReviewRemovals = append(s.ReviewRemovals, ReviewRequest{Number: p.Number, Logins: in.Reviewers, Teams: in.Teams,
				Auth: r.Header.Get("Authorization")})
			gone := slices.Clone(in.Reviewers)
			for _, t := range in.Teams {
				gone = append(gone, s.team(t))
			}
			p.Requested = slices.DeleteFunc(p.Requested, func(l string) bool {
				return slices.ContainsFunc(gone, func(g string) bool { return strings.EqualFold(g, l) })
			})
			write(w, 200, s.pullJSON(p))
		}
	})
	mux.HandleFunc("POST "+prefix+"/check-runs/{id}/rerequest", func(w http.ResponseWriter, r *http.Request) {
		id, _ := strconv.ParseInt(r.PathValue("id"), 10, 64)
		s.mu.Lock()
		s.Rerequested = append(s.Rerequested, id)
		s.mu.Unlock()
		write(w, 201, map[string]any{})
	})
	mux.HandleFunc("GET "+prefix+"/actions/jobs/{id}", func(w http.ResponseWriter, r *http.Request) {
		id, _ := strconv.ParseInt(r.PathValue("id"), 10, 64)
		s.mu.Lock()
		defer s.mu.Unlock()
		run, ok := s.workflowRunLocked(s.runOfJob(id))
		if !ok || !slices.ContainsFunc(run.Jobs, func(j WorkflowJob) bool { return j.ID == id }) {
			fail(w, 404, "Not Found")
			return
		}
		write(w, 200, map[string]any{"id": id, "run_id": s.runOfJob(id)})
	})
	// As GitHub: a workflow run re-runs its failed jobs, and refuses again
	// until it is done; one with no failed job cannot be retried.
	mux.HandleFunc("POST "+prefix+"/actions/runs/{id}/rerun-failed-jobs", func(w http.ResponseWriter, r *http.Request) {
		id, _ := strconv.ParseInt(r.PathValue("id"), 10, 64)
		s.mu.Lock()
		defer s.mu.Unlock()
		run, ok := s.workflowRunLocked(id)
		var failed []int64
		for _, j := range run.Jobs {
			if j.Conclusion == "failure" || j.Conclusion == "timed_out" || j.Conclusion == "cancelled" {
				failed = append(failed, j.ID)
			}
		}
		switch {
		case !ok:
			fail(w, 404, "Not Found")
			return
		case run.Status != "completed":
			fail(w, 403, "This workflow is already running")
			return
		case len(failed) == 0:
			fail(w, 403, "This workflow run cannot be retried")
			return
		}
		if _, listed := s.WorkflowRuns[id]; listed {
			run.Attempt, run.Status, run.Conclusion = max(run.Attempt, 1)+1, "queued", ""
			s.WorkflowRuns[id] = run
		} else {
			// SetChecks("run:…")'s re-run is queued again, as a new check run.
			s.checks, s.CheckRunID = "run:pending", run.Jobs[0].ID+1
		}
		s.JobsRerun, s.RunsRerun = append(s.JobsRerun, failed...), append(s.RunsRerun, id)
		write(w, 201, map[string]any{})
	})
	mux.HandleFunc("GET "+prefix+"/actions/jobs/{id}/logs", s.jobLogs)
	mux.HandleFunc("GET "+prefix+"/actions/runs", s.workflowRuns)
	mux.HandleFunc("GET "+prefix+"/actions/workflows/{workflow}/runs", s.workflowRuns)
	mux.HandleFunc("POST "+prefix+"/actions/workflows/{workflow}/dispatches", s.dispatch)
	mux.HandleFunc("GET "+prefix+"/actions/runs/{id}", s.workflowRun)
	mux.HandleFunc("GET "+prefix+"/actions/runs/{id}/jobs", s.workflowRunJobs)
	mux.HandleFunc("GET "+prefix+"/check-runs/{id}", s.checkRun)
	mux.HandleFunc("GET "+prefix+"/check-runs/{id}/annotations", s.checkRunAnnotations)
	mux.HandleFunc("GET "+prefix+"/hooks", func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		defer s.mu.Unlock()
		write(w, 200, s.Hooks)
	})
	mux.HandleFunc("POST "+prefix+"/hooks", func(w http.ResponseWriter, r *http.Request) {
		var h map[string]any
		_ = json.NewDecoder(r.Body).Decode(&h)
		s.mu.Lock()
		defer s.mu.Unlock()
		h["id"] = len(s.Hooks) + 1
		s.Hooks = append(s.Hooks, h)
		write(w, 201, h)
	})
	mux.HandleFunc("PATCH "+prefix+"/hooks/{id}", func(w http.ResponseWriter, r *http.Request) {
		var patch map[string]any
		_ = json.NewDecoder(r.Body).Decode(&patch)
		s.mu.Lock()
		defer s.mu.Unlock()
		for _, h := range s.Hooks {
			if fmt.Sprint(h["id"]) == r.PathValue("id") {
				maps.Copy(h, patch)
				s.HookPatches++
				write(w, 200, h)
				return
			}
		}
		fail(w, 404, "Not Found")
	})
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.logRequest(r)
		s.mu.Lock()
		intercept, failAfter := s.Intercept, s.FailAfter
		s.rateHeaders(w, "core")
		s.mu.Unlock()
		if intercept != nil {
			if status := intercept(r); status != 0 {
				fail(w, status, http.StatusText(status))
				return
			}
		}
		if failAfter != nil {
			if status := failAfter(r); status != 0 {
				mux.ServeHTTP(unheard{}, r)
				fail(w, status, http.StatusText(status))
				return
			}
		}
		mux.ServeHTTP(w, r)
	})
}

// tooLong refuses a pull request body over GitHub's 65,536 characters, as
// GitHub does, with a 422.
func tooLong(w http.ResponseWriter, body string) bool {
	if utf8.RuneCountInString(body) <= 65_536 {
		return false
	}
	fail(w, 422, "Validation Failed: body is too long (maximum is 65536 characters)")
	return true
}

// unheard is an answer nobody gets (FailAfter).
type unheard struct{}

func (unheard) Header() http.Header         { return http.Header{} }
func (unheard) Write(b []byte) (int, error) { return len(b), nil }
func (unheard) WriteHeader(int)             {}

func (s *Server) openPull(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Title, Body, Head, Base string
		Draft                   bool
	}
	_ = json.NewDecoder(r.Body).Decode(&in)
	if tooLong(w, in.Body) {
		return
	}
	s.mu.Lock()
	auth := r.Header.Get("Authorization")
	s.OpenAuth = append(s.OpenAuth, auth)
	refused := s.OpenRefuse[strings.TrimPrefix(auth, "Bearer ")]
	s.mu.Unlock()
	if refused != 0 {
		fail(w, refused, "Resource not accessible by integration")
		return
	}
	if s.SHA(in.Head) == "" {
		fail(w, 422, "head branch does not exist")
		return
	}
	s.mu.Lock()
	for _, p := range s.pulls {
		if p.Head == in.Head && p.State == "open" {
			s.mu.Unlock()
			fail(w, 422, "A pull request already exists for "+in.Head)
			return
		}
	}
	author := s.OpenAs[strings.TrimPrefix(auth, "Bearer ")]
	if author == "" {
		author = s.poster()
	}
	p := &Pull{Number: len(s.pulls) + 1, Head: in.Head, Base: in.Base, Title: in.Title, Body: in.Body, State: "open", Draft: in.Draft,
		Author: author}
	s.pulls[p.Number] = p
	out := s.pullJSON(p)
	lost := s.LoseOpenResponses > 0
	if lost {
		s.LoseOpenResponses--
	}
	s.mu.Unlock()
	if lost {
		fail(w, http.StatusBadGateway, "response lost")
		return
	}
	write(w, 201, out)
}

func (s *Server) pullJSON(p *Pull) map[string]any {
	requested, teams := []any{}, []any{}
	for _, l := range p.Requested {
		if _, slug, ok := strings.Cut(l, "/"); ok {
			teams = append(teams, map[string]string{"slug": slug})
			continue
		}
		requested = append(requested, map[string]string{"login": l})
	}
	var mergeable any = true
	state := "clean"
	if _, err := s.mergeTree(p.Head, p.Base); err != nil {
		mergeable, state = false, "dirty"
	}
	if s.Conflicting[p.Number] {
		mergeable, state = false, "dirty"
	}
	if need := s.RequiredApprovals[p.Base]; need > 0 && state == "clean" && s.approvals(p) < need {
		// As GitHub: protection asking for more approvals blocks it.
		state = "blocked"
	}
	if st := s.MergeableStates[p.Number]; st != "" && state != "dirty" {
		state = st
	}
	if s.MergeableUnknown[p.Number] {
		mergeable, state = nil, "unknown"
	}
	headRepo := s.Slug
	if p.HeadRepo != "" {
		headRepo = p.HeadRepo
	}
	head := s.SHA(p.Head)
	if lag := s.LaggingHead[p.Number]; lag != "" {
		head = lag
	}
	return map[string]any{
		"number": p.Number, "node_id": s.NodeID(p.Number),
		"html_url": fmt.Sprintf("https://github.test/%s/pull/%d", s.Slug, p.Number),
		"draft":    p.Draft, "state": p.State, "merged_at": p.MergedAt, "title": p.Title, "body": p.Body,
		"merge_commit_sha": p.MergeSHA,
		"head":             map[string]any{"sha": head, "ref": p.Head, "repo": map[string]string{"full_name": headRepo}},
		"base":             map[string]any{"ref": p.Base, "repo": map[string]string{"full_name": s.Slug}},
		"mergeable":        mergeable, "mergeable_state": state, "requested_reviewers": requested, "requested_teams": teams,
		"user": s.userJSON(p.Author), "labels": labelsJSON(p.Labels),
	}
}

// approvals counts the logins whose latest verdict on p approves it. The
// caller holds s.mu.
func (s *Server) approvals(p *Pull) int {
	latest := map[string]string{}
	for _, r := range p.Reviews {
		if r.State != "COMMENTED" {
			latest[r.Login] = r.State
		}
	}
	n := 0
	for _, v := range latest {
		if v == "APPROVED" {
			n++
		}
	}
	return n
}

// userJSON is a GitHub user object: of type Bot for an App's account
// ("<slug>[bot]") or a login UserTypes names so, else User.
func (s *Server) userJSON(login string) map[string]any {
	kind := "User"
	if strings.HasSuffix(login, "[bot]") {
		kind = "Bot"
	}
	if t := s.UserTypes[login]; t != "" {
		kind = t
	}
	return map[string]any{"login": login, "type": kind}
}

// reviewers is who the fake says can review: the people dude's reviewer
// picker finds. The first two are GitHub's suggestions. It has no teams.
var reviewers = []map[string]any{
	{"login": "ana", "name": "Ana Ribeiro", "avatarUrl": ""},
	{"login": "tom", "name": "Tom Okafor", "avatarUrl": ""},
	{"login": "hanna", "name": "Hanna Lindqvist", "avatarUrl": ""},
}

// Graphql answers the queries dude sends — a pull request's review
// threads, Unresolved of them unresolved, and who can review it — for
// whichever of servers holds the repository the query names.
func Graphql(servers ...*Server) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			Query     string `json:"query"`
			Variables struct {
				Owner, Name string
				Number      int
				Q           string
				ID          string
			} `json:"variables"`
		}
		_ = json.NewDecoder(r.Body).Decode(&in)
		// The owner's teams: none, as for a repository a user owns.
		if strings.Contains(in.Query, "teams(") {
			write(w, 200, map[string]any{"data": map[string]any{"organization": nil},
				"errors": []any{map[string]string{"type": "NOT_FOUND", "message": "Could not resolve to an Organization"}}})
			return
		}
		// By node id: a review thread, or a pull request to mark ready.
		if in.Variables.ID != "" {
			for _, s := range servers {
				if out, ok := s.byNode(in.Query, in.Variables.ID); ok {
					write(w, 200, out)
					return
				}
			}
			write(w, 200, map[string]any{"data": map[string]any{"node": nil},
				"errors": []any{map[string]string{"type": "NOT_FOUND", "message": "Could not resolve to a node with the global id of '" + in.Variables.ID + "'"}}})
			return
		}
		for _, s := range servers {
			if s.Slug != in.Variables.Owner+"/"+in.Variables.Name {
				continue
			}
			s.logRequest(r)
			s.mu.Lock()
			s.rateHeaders(w, "graphql")
			s.mu.Unlock()
			if strings.Contains(in.Query, "totalCount") {
				write(w, 200, s.threadsRead(in.Variables.Number))
				return
			}
			if strings.Contains(in.Query, "REVIEW_REQUESTED_EVENT") {
				write(w, 200, s.reviewRequestedEvents(in.Variables.Number))
				return
			}
			if strings.Contains(in.Query, "suggestedReviewers") {
				write(w, 200, s.reviewerCandidates(in.Variables.Number, in.Variables.Q))
				return
			}
			if strings.Contains(in.Query, "databaseId") {
				s.mu.Lock()
				fail := s.ThreadsStatus
				s.mu.Unlock()
				if fail != 0 {
					write(w, fail, map[string]any{"message": http.StatusText(fail)})
					return
				}
				write(w, 200, s.threads(in.Variables.Number))
				return
			}
			s.mu.Lock()
			n := s.Unresolved[in.Variables.Number]
			s.mu.Unlock()
			nodes := []any{map[string]bool{"isResolved": true}}
			for range n {
				nodes = append(nodes, map[string]bool{"isResolved": false})
			}
			write(w, 200, map[string]any{"data": map[string]any{"repository": map[string]any{"pullRequest": map[string]any{
				"reviewThreads": map[string]any{"nodes": nodes, "pageInfo": map[string]any{"hasNextPage": false}}}}}})
			return
		}
		write(w, 200, map[string]any{"errors": []any{map[string]string{"message": "Could not resolve to a Repository"}}})
	}
}

// threads is pull request number's review threads with their comments'
// ids: one per root line comment, its replies in it.
func (s *Server) threads(number int) map[string]any {
	s.mu.Lock()
	defer s.mu.Unlock()
	nodes := []any{}
	if p := s.pulls[number]; p != nil {
		for _, c := range p.LineComments {
			if c.InReplyTo != 0 {
				continue
			}
			ids := []any{map[string]any{"databaseId": c.ID}}
			for _, r := range p.LineComments {
				if r.InReplyTo == c.ID {
					ids = append(ids, map[string]any{"databaseId": r.ID})
				}
			}
			id := s.ThreadID(c.ID)
			nodes = append(nodes, map[string]any{"id": id, "isResolved": s.ResolvedThreads[id], "isOutdated": s.OutdatedThreads[id],
				"comments": map[string]any{"nodes": ids}})
		}
	}
	return map[string]any{"data": map[string]any{"repository": map[string]any{"pullRequest": map[string]any{
		"reviewThreads": map[string]any{"nodes": nodes, "pageInfo": map[string]any{"hasNextPage": false}}}}}}
}

// byNode answers a query or mutation by node id when the node is one of
// this repository's: a review thread (read or resolved) or a pull request
// (marked ready). Resolving a thread takes one off Unresolved, as GitHub's
// count would.
func (s *Server) byNode(query, id string) (map[string]any, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, p := range s.pulls {
		if strings.Contains(query, "markPullRequestReadyForReview") && id == s.NodeID(p.Number) {
			p.Draft = false
			s.MarkedReady = append(s.MarkedReady, p.Number)
			return map[string]any{"data": map[string]any{"markPullRequestReadyForReview": map[string]any{
				"pullRequest": map[string]any{"id": id, "isDraft": false}}}}, true
		}
		for _, c := range p.LineComments {
			if c.InReplyTo != 0 || id != s.ThreadID(c.ID) {
				continue
			}
			if strings.Contains(query, "resolveReviewThread") {
				if s.ResolvedThreads == nil {
					s.ResolvedThreads = map[string]bool{}
				}
				if !s.ResolvedThreads[id] && s.Unresolved[p.Number] > 0 {
					s.Unresolved[p.Number]--
				}
				s.ResolvedThreads[id] = true
				s.writes = append(s.writes, "resolve "+id)
				return map[string]any{"data": map[string]any{"resolveReviewThread": map[string]any{
					"thread": map[string]any{"id": id, "isResolved": true}}}}, true
			}
			comments := []any{map[string]any{"databaseId": c.ID}}
			for _, r := range p.LineComments {
				if r.InReplyTo == c.ID {
					comments = append(comments, map[string]any{"databaseId": r.ID})
				}
			}
			return map[string]any{"data": map[string]any{"node": map[string]any{"id": id, "isResolved": s.ResolvedThreads[id],
				"pullRequest": map[string]any{"number": p.Number, "repository": map[string]any{"nameWithOwner": s.Slug}},
				"comments":    map[string]any{"nodes": comments}}}}, true
		}
	}
	return nil, false
}

func (s *Server) number(w http.ResponseWriter, r *http.Request) *Pull {
	n, _ := strconv.Atoi(r.PathValue("n"))
	p := s.Pull(n)
	if p == nil {
		fail(w, 404, "Not Found")
	}
	return p
}

func (s *Server) getPull(w http.ResponseWriter, r *http.Request) {
	if p := s.number(w, r); p != nil {
		s.mu.Lock()
		defer s.mu.Unlock()
		write(w, 200, s.pullJSON(p))
	}
}

func (s *Server) comments(w http.ResponseWriter, r *http.Request) {
	p := s.number(w, r)
	if p == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	write(w, 200, linkedPage(w, r, s.commentsJSON(p, p.Comments, "issuecomment")))
}

func (s *Server) lineComments(w http.ResponseWriter, r *http.Request) {
	p := s.number(w, r)
	if p == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	write(w, 200, s.commentsJSON(p, p.LineComments, "discussion_r"))
}

// reviewComments is GET /pulls/{n}/reviews/{id}/comments: the line
// comments a review made, in the order it made them.
func (s *Server) reviewComments(w http.ResponseWriter, r *http.Request) {
	p := s.number(w, r)
	if p == nil {
		return
	}
	id, _ := strconv.ParseInt(r.PathValue("id"), 10, 64)
	s.mu.Lock()
	defer s.mu.Unlock()
	var of []Comment
	for _, c := range p.LineComments {
		if c.ReviewID == id && c.InReplyTo == 0 {
			of = append(of, c)
		}
	}
	write(w, 200, s.commentsJSON(p, of, "discussion_r"))
}

func (s *Server) commentsJSON(p *Pull, comments []Comment, anchor string) []any {
	out := []any{}
	for _, c := range comments {
		m := map[string]any{"id": c.ID, "body": c.Body, "created_at": c.CreatedAt, "user": map[string]string{"login": c.Author},
			"html_url": fmt.Sprintf("https://github.test/%s/pull/%d#%s-%d", s.Slug, p.Number, anchor, c.ID)}
		m["updated_at"] = c.CreatedAt
		if c.UpdatedAt != "" {
			m["updated_at"] = c.UpdatedAt
		}
		if c.Path != "" {
			m["path"] = c.Path
		}
		if c.InReplyTo != 0 {
			m["in_reply_to_id"] = c.InReplyTo
		}
		if c.ReviewID != 0 {
			m["pull_request_review_id"] = c.ReviewID
		}
		out = append(out, m)
	}
	return out
}

// poster is who the token's comments are by. The caller holds s.mu.
func (s *Server) poster() string {
	if s.Poster != "" {
		return s.Poster
	}
	return Login
}

// postComment is a comment the token posts, as Login: on a pull request's
// conversation, or (with {id}) a reply in that line comment's thread. A
// locked pull request is refused, as GitHub does.
func (s *Server) postComment(w http.ResponseWriter, r *http.Request) {
	p := s.number(w, r)
	if p == nil {
		return
	}
	var in struct {
		Body string `json:"body"`
	}
	_ = json.NewDecoder(r.Body).Decode(&in)
	s.mu.Lock()
	defer s.mu.Unlock()
	if p.Locked {
		fail(w, 403, "Unable to create comment because issue is locked.")
		return
	}
	c := Comment{Author: s.poster(), Body: in.Body, CreatedAt: time.Now().UTC().Format(time.RFC3339)}
	if r.PathValue("id") == "" {
		if s.CommentLostOnce {
			// Never taken, and no answer: the connection is cut first.
			s.CommentLostOnce = false
			if conn, _, err := w.(http.Hijacker).Hijack(); err == nil {
				_ = conn.Close()
			}
			return
		}
		c.ID = nextID.Add(1)
		p.Comments = append(p.Comments, c)
		s.writes = append(s.writes, fmt.Sprintf("comment %d", p.Number))
		if s.CommentTimeoutOnce {
			// Taken, and the answer never arrives: the connection is cut.
			s.CommentTimeoutOnce = false
			if conn, _, err := w.(http.Hijacker).Hijack(); err == nil {
				_ = conn.Close()
			}
			return
		}
		write(w, 201, s.commentsJSON(p, []Comment{c}, "issuecomment")[0])
		return
	}
	to, _ := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if !p.inThread(&c, to) {
		fail(w, 404, "Not Found")
		return
	}
	c.ID = nextID.Add(1)
	p.LineComments = append(p.LineComments, c)
	s.writes = append(s.writes, "reply line-comment-"+r.PathValue("id"))
	write(w, 201, s.commentsJSON(p, []Comment{c}, "discussion_r")[0])
}

// patchComment edits a conversation comment by its id, wherever it is, as
// GitHub's issue comment endpoint does: 404 for one that is not there (or
// was deleted), 403 when only its author may and the token is not.
func (s *Server) patchComment(w http.ResponseWriter, r *http.Request) {
	id, _ := strconv.ParseInt(r.PathValue("id"), 10, 64)
	var in struct {
		Body string `json:"body"`
	}
	_ = json.NewDecoder(r.Body).Decode(&in)
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, p := range s.pulls {
		for i := range p.Comments {
			c := &p.Comments[i]
			if c.ID != id {
				continue
			}
			if c.Author != s.poster() {
				fail(w, 403, "Resource not accessible by personal access token")
				return
			}
			c.Body, c.UpdatedAt = in.Body, time.Now().UTC().Format(time.RFC3339)
			write(w, 200, s.commentsJSON(p, []Comment{*c}, "issuecomment")[0])
			return
		}
	}
	fail(w, 404, "Not Found")
}

// DeleteLineComment removes a review-thread root comment, as GitHub does.
func (s *Server) DeleteLineComment(number int, id int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	p := s.pulls[number]
	threadID := s.ThreadID(id)
	delete(s.ResolvedThreads, threadID)
	delete(s.OutdatedThreads, threadID)
	p.LineComments = slices.DeleteFunc(p.LineComments, func(c Comment) bool { return c.ID == id || c.InReplyTo == id })
}

// DeleteComment removes a conversation comment, as a person deleting it on
// GitHub does.
func (s *Server) DeleteComment(number int, id int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	p := s.pulls[number]
	p.Comments = slices.DeleteFunc(p.Comments, func(c Comment) bool { return c.ID == id })
}

func (s *Server) status(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	state, id := s.checks, s.StatusID
	s.mu.Unlock()
	if strings.HasPrefix(state, "run:") || state == "none" {
		// Actions only, or no CI on this commit: no commit statuses at all.
		write(w, 200, map[string]any{"state": "pending", "total_count": 0})
		return
	}
	if state == "" {
		state = "success"
	}
	out := map[string]any{"state": state, "total_count": 1}
	if id != 0 {
		out["statuses"] = []any{map[string]any{"id": id, "context": "ci", "state": state,
			"target_url": fmt.Sprintf("https://ci.test/%s/%d", s.Slug, id),
			"created_at": "2026-09-28T10:00:00Z", "updated_at": "2026-09-28T10:04:12Z"}}
	}
	write(w, 200, out)
}

// runOfJob is the workflow run job id is in: a WorkflowRun's, else
// DefaultWorkflowRunID.
func (s *Server) runOfJob(id int64) int64 {
	for run, r := range s.WorkflowRuns {
		if slices.ContainsFunc(r.Jobs, func(j WorkflowJob) bool { return j.ID == id }) {
			return run
		}
	}
	return DefaultWorkflowRunID
}

// workflowRunLocked is workflow run id: a WorkflowRun, or
// DefaultWorkflowRunID as SetChecks("run:…")'s check runs (its jobs)
// report it; false for any other, which GitHub would not find.
func (s *Server) workflowRunLocked(id int64) (WorkflowRun, bool) {
	if run, ok := s.WorkflowRuns[id]; ok || id != DefaultWorkflowRunID {
		return run, ok
	}
	conclusion, ok := strings.CutPrefix(s.checks, "run:")
	run := WorkflowRun{Status: "completed", Conclusion: conclusion}
	if conclusion == "pending" {
		run.Status, run.Conclusion = "in_progress", ""
	}
	for _, job := range append([]int64{cmp.Or(s.CheckRunID, DefaultCheckRunID)}, s.MatrixJobs...) {
		run.Jobs = append(run.Jobs, WorkflowJob{ID: job, Conclusion: run.Conclusion})
	}
	return run, ok
}

// checkRuns: GitHub Actions' way of reporting. SetChecks("run:failure")
// reports through check runs instead of statuses.
func (s *Server) checkRuns(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	state, forbidden, message, id, matrix := s.checks, s.CheckRunsForbidden, s.CheckRunsForbiddenMessage, s.CheckRunID, slices.Clone(s.MatrixJobs)
	if s.RunsOnCommit {
		state = ""
	}
	onCommit := s.commitJobsLocked(r.PathValue("sha"))
	if id == 0 {
		id = DefaultCheckRunID
	}
	jobs := append([]int64{id}, matrix...)
	runOf := map[int64]int64{}
	for _, job := range jobs {
		runOf[job] = s.runOfJob(job)
	}
	s.mu.Unlock()
	if message != "" {
		fail(w, 403, message)
		return
	}
	if forbidden {
		fail(w, 403, "Resource not accessible by personal access token")
		return
	}
	runs := []any{}
	if conclusion, ok := strings.CutPrefix(state, "run:"); ok {
		status := "completed"
		if conclusion == "pending" {
			status, conclusion = "in_progress", ""
		}
		for i, job := range jobs {
			name := "e2e"
			if i > 0 {
				name = fmt.Sprintf("e2e (%d)", i)
			}
			// As GitHub: an Actions check run's link is its job, in its
			// workflow run.
			runs = append(runs, map[string]any{"id": job, "name": name, "status": status, "conclusion": conclusion,
				"app":      map[string]string{"slug": "github-actions"},
				"html_url": fmt.Sprintf("https://github.test/%s/actions/runs/%d/job/%d", s.Slug, runOf[job], job), "started_at": "2026-09-28T10:00:00Z",
				"completed_at": "2026-09-28T10:04:12Z"})
		}
	}
	runs = append(runs, onCommit...)
	write(w, 200, map[string]any{"total_count": len(runs), "check_runs": runs})
}

// commitJobsLocked are the check runs of RunsOnCommit's workflow runs at
// sha: each job, in its run's check suite, linked to its job.
func (s *Server) commitJobsLocked(sha string) []any {
	if !s.RunsOnCommit {
		return nil
	}
	ids := slices.Sorted(maps.Keys(s.WorkflowRuns))
	out := []any{}
	for _, id := range ids {
		run := s.WorkflowRuns[id]
		if run.HeadSHA != sha || slices.Contains(s.HideRunChecks, id) {
			continue
		}
		for _, j := range run.Jobs {
			link := fmt.Sprintf("https://github.test/%s/actions/runs/%d/job/%d", s.Slug, id, j.ID)
			if s.JobLinksWithoutJob {
				link = fmt.Sprintf("https://github.test/%s/actions/runs/%d", s.Slug, id)
			}
			status, conclusion := cmp.Or(j.Status, "completed"), any(j.Conclusion)
			if status != "completed" {
				conclusion = nil
			}
			out = append(out, map[string]any{"id": j.ID, "name": j.Name, "status": status, "conclusion": conclusion,
				"app": map[string]string{"slug": "github-actions"}, "check_suite": map[string]int64{"id": checkSuiteOf(id)},
				"html_url":   link,
				"started_at": "2026-09-28T10:00:00Z", "completed_at": "2026-09-28T10:04:12Z"})
		}
	}
	return out
}

// checkSuiteOf is the fake's check suite of workflow run id.
func checkSuiteOf(id int64) int64 { return id + 1_000_000_000 }

func (s *Server) reviews(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := []any{}
	n, _ := strconv.Atoi(r.PathValue("n"))
	if p := s.pulls[n]; p != nil {
		for _, rv := range p.Reviews {
			out = append(out, s.reviewJSON(p, rv)) // as GitHub lists them: node_id and html_url too
		}
	}
	write(w, 200, page(r, out))
}

// page is one page of a list, as GitHub pages it: `per_page` clamped to
// 1..100, 30 when absent or invalid; `page` from 1.
func page[T any](r *http.Request, all []T) []T {
	size, n := pageOf(r)
	start := min((n-1)*size, len(all))
	return all[start:min(start+size, len(all))]
}

func pageOf(r *http.Request) (size, n int) {
	size, err := strconv.Atoi(r.URL.Query().Get("per_page"))
	if err != nil || size < 1 {
		size = 30
	}
	size = min(size, 100)
	n, err = strconv.Atoi(r.URL.Query().Get("page"))
	if err != nil || n < 1 {
		n = 1
	}
	return size, n
}

// linkedPage is page that also sets GitHub's Link header when the list has
// more than one page: prev/first before the page, next/last after it.
func linkedPage[T any](w http.ResponseWriter, r *http.Request, all []T) []T {
	size, n := pageOf(r)
	if last := max(1, (len(all)+size-1)/size); last > 1 {
		at := func(p int, rel string) string {
			q := r.URL.Query()
			q.Set("per_page", strconv.Itoa(size))
			q.Set("page", strconv.Itoa(p))
			return fmt.Sprintf(`<http://%s%s?%s>; rel="%s"`, r.Host, r.URL.Path, q.Encode(), rel)
		}
		var links []string
		if n > 1 {
			links = append(links, at(n-1, "prev"), at(1, "first"))
		}
		if n < last {
			links = append(links, at(n+1, "next"), at(last, "last"))
		}
		if links != nil {
			w.Header().Set("Link", strings.Join(links, ", "))
		}
	}
	return page(r, all)
}

// compareFileCap is the most files GitHub's compare lists
// (forge.CompareFileCap; forge's tests import this package).
const compareFileCap = 300

func (s *Server) compare(w http.ResponseWriter, r *http.Request) {
	base, head, ok := strings.Cut(r.PathValue("spec"), "...")
	if !ok {
		fail(w, 404, "Not Found")
		return
	}
	// As GitHub's: from the merge base (three dots), renames and copies
	// found, at most forge.CompareFileCap files, each with its status and
	// blob sha (the old one for a file removed), and a patch only where
	// lines changed and git can show them: none for a binary file, nor for
	// one whose content did not change.
	repo := s.repo()
	if repo != nil {
		defer repo.Close()
	}
	out, err := s.diff(repo, base, head, "-z", "-M", "-C", "--numstat")
	if err != nil {
		fail(w, 404, out)
		return
	}
	raw, _ := s.diff(repo, base, head, "-z", "-M", "-C", "--raw", "--no-abbrev")
	status, sha := map[string]string{}, map[string]string{}
	for rt := strings.Split(raw, "\x00"); len(rt) > 1; {
		// ":<mode> <mode> <old sha> <new sha> <status>", then its paths.
		f := strings.Fields(rt[0])
		if len(f) != 5 {
			break
		}
		n := 2
		if f[4][0] == 'R' || f[4][0] == 'C' {
			n = 3
		}
		if len(rt) < n {
			break
		}
		path := rt[n-1]
		status[path] = map[byte]string{'A': "added", 'D': "removed", 'M': "modified", 'R': "renamed", 'C': "copied", 'T': "changed"}[f[4][0]]
		sha[path] = f[3]
		if f[4][0] == 'D' {
			sha[path] = f[2]
		}
		rt = rt[n:]
	}
	files := []any{}
	for tokens := strings.Split(out, "\x00"); len(tokens) > 0 && tokens[0] != ""; {
		// "<added>\t<deleted>\t<path>", or an empty path and a rename's two
		// paths next; "-" for a binary file's counts.
		parts := strings.SplitN(tokens[0], "\t", 3)
		if len(parts) != 3 {
			break
		}
		path, prev := parts[2], ""
		tokens = tokens[1:]
		if path == "" && len(tokens) >= 2 {
			prev, path, tokens = tokens[0], tokens[1], tokens[2:]
		}
		added, _ := strconv.Atoi(parts[0])
		deleted, _ := strconv.Atoi(parts[1])
		f := map[string]any{"filename": path, "status": status[path], "sha": sha[path], "additions": added, "deletions": deleted}
		if prev != "" {
			f["previous_filename"] = prev
		}
		if added+deleted > 0 {
			f["patch"] = fmt.Sprintf("@@ -1,%d +1,%d @@", deleted, added)
		}
		if len(files) < compareFileCap {
			files = append(files, f)
		}
	}
	// Commits on base that head lacks: how far behind head is; and the
	// reverse.
	behind := s.count(head, base)
	ahead := s.count(base, head)
	n, _ := strconv.Atoi(behind)
	a, _ := strconv.Atoi(ahead)
	// Head's commits base lacks, oldest first, each with its parents: at
	// most compareCommitCap, as GitHub lists them.
	commits := []any{}
	if out := s.revList(base, head); out != "" {
		for _, line := range strings.Split(out, "\n") {
			f := strings.Fields(line)
			parents := []any{}
			for _, p := range f[1:] {
				parents = append(parents, map[string]string{"sha": p})
			}
			if len(commits) < compareCommitCap {
				commits = append(commits, map[string]any{"sha": f[0], "parents": parents})
			}
		}
	}
	mergeBase, _ := s.git("merge-base", base, head)
	answer := map[string]any{"files": files, "behind_by": n, "ahead_by": a, "commits": commits, "total_commits": a,
		"merge_base_commit": map[string]any{"sha": mergeBase}}
	s.mu.Lock()
	rewrite := s.CompareAnswer
	s.mu.Unlock()
	if rewrite != nil {
		rewrite(base, head, answer)
	}
	write(w, 200, answer)
}

// contents answers a file's raw content at ?ref, as GitHub's contents API
// does for Accept: application/vnd.github.raw; 404 for a path that is not
// a file at ref. Only the raw media type is faked.
func (s *Server) contents(w http.ResponseWriter, r *http.Request) {
	ref, path := r.URL.Query().Get("ref"), r.PathValue("path")
	if r.Header.Get("Accept") != "application/vnd.github.raw" {
		// A directory's listing, as GitHub's JSON answer has it; a file
		// is only faked raw.
		if ref == "" || strings.HasPrefix(ref, "-") {
			fail(w, 404, "Not Found")
			return
		}
		out, err := exec.Command("git", "-C", s.Repo, "ls-tree", ref+":"+path).Output()
		if err != nil {
			fail(w, 404, "Not Found")
			return
		}
		entries := []any{}
		for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
			meta, name, ok := strings.Cut(line, "\t")
			if !ok {
				continue
			}
			kind := "file"
			if strings.Contains(meta, " tree ") {
				kind = "dir"
			}
			entries = append(entries, map[string]string{"name": name, "path": path + "/" + name, "type": kind})
		}
		write(w, 200, entries)
		return
	}
	if ref == "" || strings.HasPrefix(ref, "-") {
		fail(w, 404, "Not Found")
		return
	}
	out, err := exec.Command("git", "-C", s.Repo, "cat-file", "blob", ref+":"+path).Output()
	if err != nil {
		fail(w, 404, "Not Found")
		return
	}
	w.Header().Set("Content-Type", "application/vnd.github.raw")
	w.WriteHeader(200)
	_, _ = w.Write(out)
}

// compareCommitCap is the most commits GitHub's compare lists
// (forge.CompareCommitCap).
const compareCommitCap = 250

func (s *Server) updateRef(w http.ResponseWriter, r *http.Request) {
	branch := r.PathValue("branch")
	var in struct {
		SHA   string `json:"sha"`
		Force bool   `json:"force"`
	}
	_ = json.NewDecoder(r.Body).Decode(&in)
	cur := s.SHA(branch)
	if cur == "" {
		fail(w, 422, "Reference does not exist")
		return
	}
	if !in.Force {
		if !s.isAncestor(cur, in.SHA) {
			fail(w, 422, "Update is not a fast forward")
			return
		}
	}
	// Only from the commit judged: a branch moved since is refused, as
	// GitHub's update is atomic.
	if _, err := s.git("update-ref", "refs/heads/"+branch, in.SHA, cur); err != nil {
		fail(w, 422, "Update is not a fast forward")
		return
	}
	s.moved(branch, in.SHA)
	write(w, 200, map[string]any{"ref": "refs/heads/" + branch})
}

func (s *Server) createRef(w http.ResponseWriter, r *http.Request) {
	var in struct{ Ref, SHA string }
	_ = json.NewDecoder(r.Body).Decode(&in)
	if out, err := s.git("update-ref", in.Ref, in.SHA, ""); err != nil {
		fail(w, 422, "Reference already exists: "+out)
		return
	}
	s.moved(strings.TrimPrefix(in.Ref, "refs/heads/"), in.SHA)
	write(w, 201, map[string]any{"ref": in.Ref})
}

type move struct{ branch, sha string }

// moved records that the API moved branch to sha.
func (s *Server) moved(branch, sha string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.moves = append(s.moves, move{branch, sha})
}

// BranchLog is every head the API moved branch to (a fast-forward, a
// create, a merge into it, an update-branch), oldest first: what anyone
// reading the branch on GitHub could have seen it at. Git pushes through
// the smart HTTP path are not recorded.
func (s *Server) BranchLog(branch string) []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []string
	for _, m := range s.moves {
		if m.branch == branch {
			out = append(out, m.sha)
		}
	}
	return out
}

func (s *Server) DeleteBranch(branch string) error {
	_, err := s.git("update-ref", "-d", "refs/heads/"+branch)
	return err
}

func (s *Server) deleteRef(w http.ResponseWriter, r *http.Request) {
	if _, err := s.git("update-ref", "-d", "refs/heads/"+r.PathValue("branch")); err != nil {
		fail(w, 422, "Reference does not exist")
		return
	}
	w.WriteHeader(204)
}

func write(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func fail(w http.ResponseWriter, status int, message string) {
	write(w, status, map[string]string{"message": message})
}

// reviewerCandidates answers as GitHub does: suggestions only without
// words (the query's @include(if:$suggest)), people matching them with.
func (s *Server) reviewerCandidates(number int, q string) map[string]any {
	suggested := []any{}
	if q == "" {
		for i, u := range reviewers[:2] {
			suggested = append(suggested, map[string]any{"isCommenter": i == 1, "reviewer": u})
		}
	}
	found := []any{}
	for _, u := range reviewers {
		if strings.Contains(strings.ToLower(u["login"].(string)+" "+u["name"].(string)), strings.ToLower(q)) {
			found = append(found, u)
		}
	}
	return map[string]any{"data": map[string]any{
		"repository": map[string]any{
			"pullRequest":     map[string]any{"author": map[string]any{"login": "dude-bot"}, "suggestedReviewers": suggested},
			"assignableUsers": map[string]any{"nodes": found},
		},
	}}
}
