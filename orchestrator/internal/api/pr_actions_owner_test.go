package api

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/marciomartins/dude/orchestrator/internal/dbtest"
	"github.com/marciomartins/dude/orchestrator/internal/fakegithub"
	"github.com/marciomartins/dude/orchestrator/internal/forge"
)

type oneForge struct{ gh *forge.GitHub }

func (f oneForge) For(context.Context, string) (*forge.GitHub, error) { return f.gh, nil }

// prActionWorld is an organisation with one open pull request on the fake
// GitHub, its task owned by per_owner; per_admin is an admin, per_member
// neither.
type prActionWorld struct {
	t     *testing.T
	owner *pgx.Conn
	org   string
	gh    *fakegithub.Server
	h     http.Handler
	// What the server logged.
	log syncBuffer
}

// syncBuffer is a buffer the server's log may write while a test reads it.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func newPRActionWorld(t *testing.T) *prActionWorld {
	t.Helper()
	app, owner := dbtest.Open(t)
	org := dbtest.Org(t, owner)
	w := &prActionWorld{t: t, owner: owner, org: org}
	w.exec(`INSERT INTO projects (id, organization_id, name, slug, key_prefix) VALUES ('prj_pr', $1, 'P', 'p', 'P')`, org)
	w.exec(`INSERT INTO people (id, organization_id, name, role) VALUES ('per_owner', $1, 'Olga', 'member'),
		('per_admin', $1, 'Ada', 'admin'), ('per_member', $1, 'Mo', 'member')`, org)
	w.exec(`INSERT INTO tasks (id, organization_id, project_id, number, title) VALUES ('task_pr', $1, 'prj_pr', 1, 'Task')`, org)
	w.exec(`DELETE FROM task_people WHERE task_id = 'task_pr'`)
	w.exec(`INSERT INTO task_people (task_id, person_id, organization_id, position) VALUES ('task_pr', 'per_owner', $1, 0)`, org)
	w.exec(`INSERT INTO repositories (id, organization_id, project_id, name, url, default_branch)
		VALUES ('repo_pr', $1, 'prj_pr', 'repo', 'https://github.com/acme/repo.git', 'main')`, org)

	repo := t.TempDir()
	git := func(args ...string) string {
		out, err := exec.Command("git", append([]string{"-C", repo}, args...)...).CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	git("init", "--bare", "--initial-branch=main")
	git("update-ref", "refs/heads/main", git("-c", "user.name=A", "-c", "user.email=a@example.com", "commit-tree", git("mktree"), "-m", "Initial"))
	w.gh = fakegithub.New(repo, "acme/repo")
	// Each action would go through on GitHub: approved and green now, with a
	// failed check run recorded to re-run.
	number := w.gh.OpenAsPerson("alice", "topic", "main", "Topic")
	w.gh.Review(number, "bo", "APPROVED")
	w.exec(`INSERT INTO pull_requests (id, organization_id, project_id, task_id, repository_id, number, url,
			head_branch, base_branch, head_sha, title, checks_json)
		VALUES ('pr_one', $1, 'prj_pr', 'task_pr', 'repo_pr', $2, 'https://github.com/acme/repo/pull/1', 'topic', 'main', $3, 'Topic',
			'[{"name":"ci","status":"completed","conclusion":"failure","runId":5}]')`,
		org, number, w.gh.SHA("topic"))
	srv := httptest.NewServer(w.gh.Handler())
	t.Cleanup(srv.Close)
	s := &Server{DB: app, Token: "svc", Log: slog.New(slog.NewTextHandler(&w.log, nil)),
		Forges: oneForge{forge.NewGitHub(forge.Credential{APIBaseURL: srv.URL})}}
	w.h = s.Handler()
	return w
}

func (w *prActionWorld) exec(q string, args ...any) {
	w.t.Helper()
	if _, err := w.owner.Exec(context.Background(), q, args...); err != nil {
		w.t.Fatal(err)
	}
}

// act posts action on the pull request as person; the status and the
// error's code and message, if any.
func (w *prActionWorld) act(person, action, body string) (int, string, string) {
	w.t.Helper()
	r := httptest.NewRequest("POST", "/internal/pull-requests/pr_one/"+action, strings.NewReader(body))
	r.Header.Set("Authorization", "Bearer svc")
	r.Header.Set("X-Dude-Organization", w.org)
	r.Header.Set("X-Dude-Credential-Kind", "person")
	r.Header.Set("X-Dude-Actor", person)
	r.Header.Set("X-Dude-Person", person)
	rec := httptest.NewRecorder()
	w.h.ServeHTTP(rec, r)
	var out struct {
		Error struct{ Code, Message string }
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	return rec.Code, out.Error.Code, out.Error.Message
}

func (w *prActionWorld) actions() int {
	w.t.Helper()
	var n int
	if err := w.owner.QueryRow(context.Background(), `SELECT count(*) FROM events
		WHERE task_id = 'task_pr' AND event_type = 'pull_request.action'`).Scan(&n); err != nil {
		w.t.Fatal(err)
	}
	return n
}

// prActionBodies is a body each action would otherwise go on to GitHub with.
var prActionBodies = []struct{ action, body, verb string }{
	{"merge", `{}`, "merge"},
	{"update-branch", `{}`, "update the branch of"},
	{"rerun-failed", `{}`, "re-run the failed checks of"},
	{"reviewers", `{"logins":["cy"]}`, "ask for reviewers on"},
}

// A member who neither owns the task nor administers the organisation is
// refused each action GitHub would do as dude's token, and GitHub is not
// asked anything. A world each, so no action's outcome hides another's.
func TestPullRequestActionsRefuseAMemberWhoIsNotOwnerOrAdmin(t *testing.T) {
	for _, c := range prActionBodies {
		t.Run(c.action, func(t *testing.T) {
			w := newPRActionWorld(t)
			code, errCode, msg := w.act("per_member", c.action, c.body)
			want := "only the task's owner or an organisation admin can " + c.verb + " this"
			if code != http.StatusForbidden || errCode != "not_owner" || msg != want {
				t.Errorf("%d %s %q, want 403 not_owner %q", code, errCode, msg, want)
			}
			if reqs := w.gh.Requests(); len(reqs) != 0 {
				t.Errorf("GitHub was asked %v", reqs)
			}
			w.gh.Set(func(s *fakegithub.Server) {
				if len(s.Merges) != 0 || len(s.Updates) != 0 || len(s.JobsRerun) != 0 || len(s.Rerequested) != 0 || len(s.ReviewRequests) != 0 {
					t.Errorf("GitHub acted: merges %v updates %v reruns %v %v reviews %v",
						s.Merges, s.Updates, s.JobsRerun, s.Rerequested, s.ReviewRequests)
				}
			})
			if n := w.actions(); n != 0 {
				t.Errorf("%d actions recorded for a refused request", n)
			}
		})
	}
}

// An action outside the guarded set is not found, so it cannot skip the
// owner check on its way to GitHub or the event log.
func TestPullRequestActionsUnknownActionIsNotFound(t *testing.T) {
	w := newPRActionWorld(t)
	code, errCode, msg := w.act("per_member", "frobnicate", `{}`)
	want := `no pull request action "frobnicate"`
	if code != http.StatusNotFound || errCode != "not_found" || msg != want {
		t.Errorf("%d %s %q, want 404 not_found %q", code, errCode, msg, want)
	}
	if reqs := w.gh.Requests(); len(reqs) != 0 {
		t.Errorf("GitHub was asked %v", reqs)
	}
	if n := w.actions(); n != 0 {
		t.Errorf("%d actions recorded for an unknown action", n)
	}
}

// githubActed is how many times GitHub did what action asks.
func (w *prActionWorld) githubActed(action string) int {
	w.t.Helper()
	var n int
	w.gh.Set(func(s *fakegithub.Server) {
		switch action {
		case "merge":
			n = len(s.Merges)
		case "update-branch":
			n = len(s.Updates)
		case "rerun-failed":
			n = len(s.JobsRerun) + len(s.Rerequested)
		case "reviewers":
			n = len(s.ReviewRequests)
		default:
			w.t.Fatalf("no count for %s", action)
		}
	})
	return n
}

// An admin who does not own the task may take each action, and GitHub does it.
func TestPullRequestActionsAllowAnAdminEach(t *testing.T) {
	for _, c := range prActionBodies {
		t.Run(c.action, func(t *testing.T) {
			w := newPRActionWorld(t)
			if code, errCode, msg := w.act("per_admin", c.action, c.body); code != http.StatusOK {
				t.Fatalf("%d %s %s", code, errCode, msg)
			}
			if n := w.githubActed(c.action); n == 0 {
				t.Errorf("GitHub did not %s", c.verb)
			}
		})
	}
}

// Who may act is answered before whether the pull request still can be:
// a non-owner learns only that it is not theirs.
func TestPullRequestActionsOnAMergedPullRequestRefuseANonOwnerFirst(t *testing.T) {
	w := newPRActionWorld(t)
	w.exec(`UPDATE pull_requests SET state = 'merged' WHERE id = 'pr_one'`)
	if code, errCode, _ := w.act("per_member", "reviewers", `{"logins":["cy"]}`); code != http.StatusForbidden || errCode != "not_owner" {
		t.Errorf("a member: %d %s, want 403 not_owner", code, errCode)
	}
	if code, errCode, msg := w.act("per_owner", "reviewers", `{"logins":["cy"]}`); code != http.StatusConflict || msg != "the pull request is merged" {
		t.Errorf("the owner: %d %s %q, want 409 %q", code, errCode, msg, "the pull request is merged")
	}
	if reqs := w.gh.Requests(); len(reqs) != 0 {
		t.Errorf("GitHub was asked %v", reqs)
	}
}

// The task's owner and an admin who is not may each act, and each is recorded.
func TestPullRequestActionsAllowTheOwnerAndAnAdmin(t *testing.T) {
	w := newPRActionWorld(t)
	for i, person := range []string{"per_owner", "per_admin"} {
		if code, errCode, msg := w.act(person, "reviewers", fmt.Sprintf(`{"logins":["cy%d"]}`, i)); code != http.StatusOK {
			t.Fatalf("%s: %d %s %s", person, code, errCode, msg)
		}
		if asked := w.githubActed("reviewers"); asked != i+1 {
			t.Fatalf("after %s, GitHub asked for reviews %d times", person, asked)
		}
	}
	if n := w.actions(); n != 2 {
		t.Errorf("%d actions recorded, want 2", n)
	}
}

// A task with no active owner is the admins' alone.
func TestPullRequestActionsOnAnUnownedTaskAreTheAdmins(t *testing.T) {
	w := newPRActionWorld(t)
	w.exec(`UPDATE people SET removed_at = now() WHERE id = 'per_owner'`)
	if code, errCode, _ := w.act("per_member", "reviewers", `{"logins":["cy"]}`); code != http.StatusForbidden || errCode != "not_owner" {
		t.Fatalf("a member on an unowned task: %d %s", code, errCode)
	}
	if reqs := w.gh.Requests(); len(reqs) != 0 {
		t.Fatalf("GitHub was asked %v", reqs)
	}
	if n := w.actions(); n != 0 {
		t.Fatalf("%d actions recorded for a refused request", n)
	}
	if code, errCode, msg := w.act("per_admin", "reviewers", `{"logins":["cy"]}`); code != http.StatusOK {
		t.Fatalf("an admin on an unowned task: %d %s %s", code, errCode, msg)
	}
	if asked := w.githubActed("reviewers"); asked != 1 {
		t.Errorf("GitHub asked for reviews %d times, want 1", asked)
	}
}

// prHead is the pull request's head as dude last read it: the head an
// Update branch pins.
func (w *prActionWorld) prHead() string {
	w.t.Helper()
	var head string
	if err := w.owner.QueryRow(context.Background(), `SELECT head_sha FROM pull_requests WHERE id = 'pr_one'`).Scan(&head); err != nil {
		w.t.Fatal(err)
	}
	return head
}

// updateBranchWorld is a prActionWorld with the fake GitHub set by fake and
// Update branch's wait before asking again made short.
func updateBranchWorld(t *testing.T, fake func(*fakegithub.Server)) *prActionWorld {
	was := updateBranchRetryWait
	updateBranchRetryWait = 10 * time.Millisecond
	t.Cleanup(func() { updateBranchRetryWait = was })
	w := newPRActionWorld(t)
	w.gh.Set(fake)
	return w
}

// wantUpdateBranch asks Update branch as the owner and wants it answered
// code, errCode and msg.
func (w *prActionWorld) wantUpdateBranch(code int, errCode, msg string) {
	w.t.Helper()
	if gotCode, gotErrCode, gotMsg := w.act("per_owner", "update-branch", `{}`); gotCode != code || gotErrCode != errCode || gotMsg != msg {
		w.t.Errorf("%d %s %q, want %d %s %q", gotCode, gotErrCode, gotMsg, code, errCode, msg)
	}
}

// GitHub failing an Update branch once (500) is asked again, once, and the
// person sees it done (2026-12-17, absmartly/abs#6039).
func TestUpdateBranchAsksAgainOnceWhenGitHubFails(t *testing.T) {
	w := updateBranchWorld(t, func(s *fakegithub.Server) { s.UpdateFailures = 1 })
	head := w.prHead()
	if code, errCode, msg := w.act("per_owner", "update-branch", `{}`); code != http.StatusOK {
		t.Fatalf("%d %s %q, want 200", code, errCode, msg)
	}
	if n := w.githubActed("update-branch"); n != 2 {
		t.Errorf("GitHub asked %d times, want 2 (one retry)", n)
	}
	// Both asks pin the head dude read: a retry without it could merge
	// into a branch someone moved meanwhile.
	w.gh.Set(func(s *fakegithub.Server) {
		if len(s.UpdateHeads) != 2 || head == "" || s.UpdateHeads[0] != head || s.UpdateHeads[1] != head {
			t.Errorf("expected heads %q, want both %q", s.UpdateHeads, head)
		}
	})
	if n := w.actions(); n != 1 {
		t.Errorf("%d actions recorded, want 1", n)
	}
}

// GitHub failing it twice is GitHub's failure, said so: 502
// github_unavailable, not an internal error, and nothing more is asked.
func TestUpdateBranchGitHubFailingTwiceIsGitHubUnavailable(t *testing.T) {
	w := updateBranchWorld(t, func(s *fakegithub.Server) { s.UpdateFailures = 5 })
	w.wantUpdateBranch(http.StatusBadGateway, "github_unavailable",
		"Updating the branch: GitHub failed (500); try again in a minute")
	if n := w.githubActed("update-branch"); n != 2 {
		t.Errorf("GitHub asked %d times, want 2 (one retry, no more)", n)
	}
	if n := w.actions(); n != 0 {
		t.Errorf("%d actions recorded for an update GitHub failed", n)
	}
	if log := w.log.String(); strings.Contains(log, "internal request failed") {
		t.Errorf("logged as internal: %s", log)
	}
}

// GitHub may update the branch and still fail (500); the retry then finds
// the head moved and GitHub refuses it (422). That is not GitHub refusing
// the update: 502 github_unavailable, telling the person to look.
func TestUpdateBranchRetryFindingTheBranchMovedIsNotARefusal(t *testing.T) {
	w := updateBranchWorld(t, func(s *fakegithub.Server) { s.UpdateFailures, s.UpdateFailuresApply = 1, true })
	head := w.prHead()
	w.wantUpdateBranch(http.StatusBadGateway, "github_unavailable",
		"Updating the branch: GitHub failed (500) and the branch has changed since; reload to see whether it updated")
	if n := w.githubActed("update-branch"); n != 2 {
		t.Errorf("GitHub asked %d times, want 2 (one retry, no more)", n)
	}
	if now := w.gh.SHA("topic"); now == head {
		t.Errorf("the failing ask did not update the branch (head still %s)", head)
	}
	if n := w.actions(); n != 0 {
		t.Errorf("%d actions recorded for an update dude could not confirm", n)
	}
}

// GitHub not answering at all (the connection dropped) is said as GitHub
// not answering, 502 github_unavailable, and not asked again: dude cannot
// know whether GitHub acted.
func TestUpdateBranchGitHubNotAnsweringIsGitHubUnavailable(t *testing.T) {
	w := updateBranchWorld(t, func(s *fakegithub.Server) { s.UpdateDisconnect = true })
	w.wantUpdateBranch(http.StatusBadGateway, "github_unavailable",
		"Updating the branch: GitHub did not answer; try again in a minute")
	if n := w.githubActed("update-branch"); n != 1 {
		t.Errorf("GitHub asked %d times, want 1 (no retry)", n)
	}
	if n := w.actions(); n != 0 {
		t.Errorf("%d actions recorded for an update GitHub did not answer", n)
	}
}

// A refusal is GitHub's answer, not its failure: still 409 github_refused
// in GitHub's words, and not asked again.
func TestUpdateBranchRefusedIsNotRetried(t *testing.T) {
	w := updateBranchWorld(t, func(s *fakegithub.Server) { s.Conflicting = map[int]bool{1: true} })
	w.wantUpdateBranch(http.StatusConflict, "github_refused",
		"GitHub would not update the branch: merge conflict between base and head")
	if n := w.githubActed("update-branch"); n != 1 {
		t.Errorf("GitHub asked %d times, want 1", n)
	}
}

// A person asking someone whose request is still pending, whatever the
// case: GitHub would do nothing, so the answer and the record name them as
// already asked, and only the new one is asked.
func TestAPersonsReviewRequestSaysWhoWasAlreadyAsked(t *testing.T) {
	w := newPRActionWorld(t)
	w.gh.RequestReview(1, "cy")
	if code, errCode, msg := w.act("per_owner", "reviewers", `{"logins":["CY","ana"]}`); code != http.StatusOK {
		t.Fatalf("%d %s %s", code, errCode, msg)
	}
	var logins, already string
	if err := w.owner.QueryRow(context.Background(), `SELECT payload->>'logins', COALESCE(payload->>'alreadyAsked', '') FROM events
		WHERE task_id = 'task_pr' AND event_type = 'pull_request.action'`).Scan(&logins, &already); err != nil {
		t.Fatal(err)
	}
	if logins != `["ana"]` || already != `[{"login": "cy"}]` {
		t.Errorf("recorded asked %s, already asked %s", logins, already)
	}
	if code, _, _ := w.act("per_owner", "reviewers", `{"logins":["cy"]}`); code != http.StatusOK {
		t.Errorf("only cy: %d", code)
	}
	if n := w.githubActed("reviewers"); n != 1 {
		t.Errorf("GitHub was asked %d times, want once, for ana", n)
	}
}

// Who is pending cannot be read: nobody is asked, and nothing is recorded.
func TestAPersonsReviewRequestFailsWhenPendingCannotBeRead(t *testing.T) {
	w := newPRActionWorld(t)
	w.gh.Set(func(s *fakegithub.Server) {
		s.Intercept = func(r *http.Request) int {
			if r.Method == "GET" && strings.HasSuffix(r.URL.Path, "/pulls/1") {
				return http.StatusBadGateway
			}
			return 0
		}
	})
	if code, errCode, _ := w.act("per_owner", "reviewers", `{"logins":["ana"]}`); code != http.StatusBadGateway || errCode != "github_unavailable" {
		t.Errorf("%d %s, want 502 github_unavailable", code, errCode)
	}
	if n := w.githubActed("reviewers") + w.actions(); n != 0 {
		t.Errorf("%d requests and records", n)
	}
}

// Another owner's team cannot review here, and GitHub is not even asked:
// it is named as refused, never as asked; alone, the request is refused.
func TestAPersonsReviewRequestRefusesAnotherOwnersTeam(t *testing.T) {
	w := newPRActionWorld(t)
	if code, errCode, msg := w.act("per_owner", "reviewers", `{"logins":["other/platform","ana"]}`); code != http.StatusOK {
		t.Fatalf("%d %s %s", code, errCode, msg)
	}
	var logins, refused string
	if err := w.owner.QueryRow(context.Background(), `SELECT payload->>'logins', COALESCE(payload->>'refused', '') FROM events
		WHERE task_id = 'task_pr' AND event_type = 'pull_request.action'`).Scan(&logins, &refused); err != nil {
		t.Fatal(err)
	}
	if logins != `["ana"]` || refused != `["other/platform"]` {
		t.Errorf("recorded asked %s, refused %s", logins, refused)
	}
	if code, errCode, msg := w.act("per_owner", "reviewers", `{"logins":["other/platform"]}`); code != http.StatusConflict ||
		errCode != "github_refused" || !strings.Contains(msg, "other/platform may not review acme/repo") {
		t.Errorf("alone: %d %s %q", code, errCode, msg)
	}
	if n, acts := w.githubActed("reviewers"), w.actions(); n != 1 || acts != 1 {
		t.Errorf("GitHub was asked %d times, %d recorded, want once, for ana", n, acts)
	}
}
