package delivery

import (
	"context"
	"maps"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/marciomartins/dude/orchestrator/internal/dbtest"
)

// runBasesTx takes an open pull request's head on the delivery's branch
// over st.Heads only where pull_request.pushed events lead to it from
// st.Heads: GitHub's update of the branch, then a person's push on top.
// Not a head st.Heads is already past, nor a closed pull request's, nor
// one on another branch of the task.
func TestRunBasesTakeThePullRequestsHeadOthersPushedOnTop(t *testing.T) {
	ctx := context.Background()
	app, owner := dbtest.Open(t)
	org := dbtest.Org(t, owner)
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := owner.Exec(ctx, sql, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec(`INSERT INTO projects (id, organization_id, name, slug, key_prefix) VALUES ('prj_b', $1, 'P', 'p', 'P')`, org)
	exec(`INSERT INTO tasks (id, organization_id, project_id, number, title, goal, status) VALUES ('wi_b', $1, 'prj_b', 1, 'B', 'B', 'review')`, org)
	exec(`INSERT INTO repositories (id, organization_id, project_id, name, url) VALUES
		('repo_t', $1, 'prj_b', 'target', 'https://github.com/acme/target'),
		('repo_w', $1, 'prj_b', 'web', 'https://github.com/acme/web'),
		('repo_a', $1, 'prj_b', 'api', 'https://github.com/acme/api')`, org)
	exec(`INSERT INTO pull_requests (id, organization_id, project_id, task_id, repository_id, number, url, head_branch, base_branch, head_sha, title, state)
		VALUES ('pr_t', $1, 'prj_b', 'wi_b', 'repo_t', 1, 'u1', 'dude/wi_b/attempt-1', 'main', 'person', 'B', 'open'),
		('pr_w', $1, 'prj_b', 'wi_b', 'repo_w', 2, 'u2', 'dude/wi_b/attempt-1', 'main', 'w-old', 'B', 'draft'),
		('pr_a', $1, 'prj_b', 'wi_b', 'repo_a', 3, 'u3', 'dude/wi_b/attempt-1', 'main', 'a-merged', 'B', 'closed')`, org)
	pushed := func(id, repo, from, to string) {
		exec(`INSERT INTO events (id, organization_id, project_id, task_id, event_type, actor_type, actor_id, source, payload)
			VALUES ($1, $2, 'prj_b', 'wi_b', 'pull_request.pushed', 'system', 'forge', 'github',
			jsonb_build_object('repo', $3::text, 'from', $4::text, 'to', $5::text))`, id, org, repo, from, to)
	}
	pushed("evt_1", "target", "stale", "merged")
	pushed("evt_2", "target", "merged", "person")
	// web: the delivery read GitHub's newer head before the sync did.
	pushed("evt_3", "web", "w-older", "w-old")
	pushed("evt_4", "api", "a-stale", "a-merged")
	bases := func(st State) map[string]string {
		t.Helper()
		var got map[string]string
		if err := app.InOrg(ctx, org, func(tx pgx.Tx) (err error) {
			got, err = runBasesTx(ctx, tx, "wi_b", &st)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		return got
	}
	st := State{Attempt: 1, Heads: map[string]string{"target": "stale", "web": "w-new", "api": "a-stale"}}
	want := map[string]string{"target": "person", "web": "w-new", "api": "a-stale"}
	if got := bases(st); !maps.Equal(got, want) {
		t.Fatalf("bases %v, want %v", got, want)
	}
	if st.Heads["target"] != "stale" {
		t.Fatalf("st.Heads changed: %v", st.Heads)
	}
	other := State{Attempt: 2, Heads: map[string]string{"target": "stale"}}
	if got := bases(other); !maps.Equal(got, other.Heads) {
		t.Fatalf("another attempt's branch: bases %v, want %v", got, other.Heads)
	}
	if got := bases(State{Attempt: 1}); len(got) != 0 {
		t.Fatalf("no heads: bases %v, want none", got)
	}
}
