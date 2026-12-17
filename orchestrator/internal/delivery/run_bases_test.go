package delivery

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/marciomartins/dude/orchestrator/internal/dbtest"
	"github.com/marciomartins/dude/orchestrator/internal/forge"
)

func TestChildBaseCandidatesOnlyUseUniqueTrackedPRsOnTheDeliveryBranch(t *testing.T) {
	ctx := context.Background()
	app, owner := dbtest.Open(t)
	org := dbtest.Org(t, owner)
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := owner.Exec(ctx, sql, args...); err != nil {
			t.Fatal(err)
		}
	}
	const base = "1111111111111111111111111111111111111111"
	const head = "2222222222222222222222222222222222222222"
	exec(`INSERT INTO projects (id, organization_id, name, slug, key_prefix) VALUES ('prj_b', $1, 'P', 'p', 'P')`, org)
	exec(`INSERT INTO tasks (id, organization_id, project_id, number, title, goal, status) VALUES ('wi_b', $1, 'prj_b', 1, 'B', 'B', 'review')`, org)
	exec(`INSERT INTO repositories (id, organization_id, project_id, name, url) VALUES ('repo_t', $1, 'prj_b', 'target', 'https://github.com/acme/target')`, org)
	exec(`INSERT INTO task_repositories (organization_id, task_id, repository_id, access) VALUES ($1, 'wi_b', 'repo_t', 'write')`, org)
	exec(`INSERT INTO pull_requests (id, organization_id, project_id, task_id, repository_id, number, url, head_branch, base_branch, head_sha, title, state)
		VALUES ('pr_live', $1, 'prj_b', 'wi_b', 'repo_t', 1, 'u1', 'adopted', 'main', $2, 'B', 'draft'),
		('pr_sibling', $1, 'prj_b', 'wi_b', 'repo_t', 2, 'u2', 'adopted', 'main', $3, 'B', 'open'),
		('pr_other', $1, 'prj_b', 'wi_b', 'repo_t', 3, 'u3', 'other', 'main', $2, 'B', 'open'),
		('pr_closed', $1, 'prj_b', 'wi_b', 'repo_t', 4, 'u4', 'adopted', 'main', $2, 'B', 'closed')`, org, head, base)
	ref := RunRef{Org: org, ProjectID: "prj_b", TaskID: "wi_b"}
	for _, tc := range []struct {
		name string
		ids  []string
		want bool
	}{
		{"tracked draft", []string{"pr_live", "pr_other", "pr_closed"}, true},
		{"ambiguous even if sibling equals the workflow", []string{"pr_live", "pr_sibling"}, false},
		{"no branch-only guess", []string{"pr_other", "pr_closed"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := &Delivery{WorkflowID: "wf_test", State: State{Branch: "adopted", Heads: map[string]string{"target": base}, PullRequestIDs: tc.ids}}
			var candidates []childBaseCandidate
			if err := app.InOrg(ctx, org, func(tx pgx.Tx) (err error) {
				candidates, err = childBaseCandidates(ctx, tx, ref, d, 2)
				return err
			}); err != nil {
				t.Fatal(err)
			}
			want := childBaseCandidate{Workflow: "wf_test", Attempt: 2, Branch: "adopted", Repo: "target", RepoID: "repo_t", Slug: "acme/target", PR: "pr_live", Number: 1, Base: base, Head: head}
			if tc.want && (len(candidates) != 1 || candidates[0] != want) || !tc.want && len(candidates) != 0 {
				t.Fatalf("candidates: %+v", candidates)
			}
		})
	}
}

func TestChildBasePrereadRetainsPositiveEvidenceOnExpiry(t *testing.T) {
	w := newChildWorld(t)
	base, head := strings.Repeat("1", 40), strings.Repeat("2", 40)
	w.exec(`UPDATE workflow_runs SET state=state || jsonb_build_object('branch','work',
		'heads',jsonb_build_object('repo',$1::text,'second',$1::text,'third',$1::text),
		'pullRequestIds',jsonb_build_array('pr_life','pr_second','pr_third')) WHERE id='wf_life'`, base)
	w.exec(`UPDATE pull_requests SET head_sha=$1 WHERE id='pr_life'`, head)
	for _, name := range []string{"second", "third"} {
		w.exec(`INSERT INTO repositories (id, organization_id, project_id, name, url)
			VALUES ('repo_' || $2, $1, 'prj_life', $2, 'https://github.com/test/' || $2)`, w.org, name)
		w.exec(`INSERT INTO pull_requests (id, organization_id, project_id, task_id, repository_id, number, url,
			head_branch, base_branch, head_sha, title, state)
			VALUES ('pr_' || $2, $1, 'prj_life', 'wi_life', 'repo_' || $2, 1, 'url/' || $2,
			'work', 'main', $3, 'PR', 'open')`, w.org, name, head)
	}
	w.exec(`INSERT INTO task_repositories (organization_id, task_id, repository_id, access)
		SELECT organization_id, 'wi_life', id, 'write' FROM repositories WHERE project_id='prj_life'`)

	var calls atomic.Int32
	compared := make(chan string, 1)
	fake := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		switch calls.Add(1) {
		case 1:
			compared <- r.URL.Path
			fmt.Fprintf(rw, `{"ahead_by":1,"behind_by":0,"merge_base_commit":{"sha":%q}}`, base)
		case 2:
			<-r.Context().Done()
		default:
			t.Error("new compare started after the budget expired")
		}
	}))
	defer fake.Close()
	f := prereadTestForge{forge.NewGitHub(forge.Credential{APIBaseURL: fake.URL})}
	evidence := PrereadChildBases(t.Context(), w.s.DB, f, w.in.Parent.Run, "fresh", false)
	if len(evidence) != 1 || calls.Load() != 2 {
		t.Fatalf("got %d positive comparisons from %d forge calls, want 1 from 2", len(evidence), calls.Load())
	}
	first := <-compared
	for c := range evidence {
		if want := "/repos/" + c.Slug + "/compare/" + base + "..." + head; first != want {
			t.Fatalf("retained candidate was not the positive compare: want %s, got %s", want, first)
		}
	}
}

type prereadTestForge struct{ gh *forge.GitHub }

func (f prereadTestForge) For(context.Context, string) (*forge.GitHub, error) { return f.gh, nil }
