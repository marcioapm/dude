package delivery

import (
	"context"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/marciomartins/dude/orchestrator/internal/dbtest"
)

// An approval's reason is keyed by pull request, head and reviewer: the
// same approval read again (a dismissal and a fresh approval at that
// head, a sync that lost its stored reviews) records nothing more; another
// head or another reviewer is news.
func TestAnApprovalIsRecordedOncePerHeadAndReviewer(t *testing.T) {
	ctx := context.Background()
	app, owner := dbtest.Open(t)
	org := dbtest.Org(t, owner)
	for _, q := range []string{
		`INSERT INTO projects(id,organization_id,name,slug,key_prefix) VALUES('prj_a',$1,'A','a','A')`,
		`INSERT INTO tasks(id,organization_id,project_id,number,title,goal,status) VALUES('wi_a',$1,'prj_a',1,'A','A','review')`,
	} {
		if _, err := owner.Exec(ctx, q, org); err != nil {
			t.Fatal(err)
		}
	}
	for _, c := range []struct {
		login, head string
		recorded    bool
	}{
		{"alice", headA, true},
		{"alice", headA, false},
		{"Alice", headA, false},
		{"alice", headB, true},
		{"bo", headA, true},
	} {
		var recorded bool
		if err := app.InOrg(ctx, org, func(tx pgx.Tx) (err error) {
			recorded, err = ApprovalTx(ctx, tx, org, "wi_a", Approval{Repo: "api", Number: 12, Login: c.login, Head: c.head,
				Checks: "passing", Mergeable: "clean"})
			return err
		}); err != nil {
			t.Fatal(err)
		}
		if recorded != c.recorded {
			t.Errorf("%s at %s: recorded %v, want %v", c.login, c.head[:7], recorded, c.recorded)
		}
	}
}
