package delivery

import (
	"context"
	"maps"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/marciomartins/dude/orchestrator/internal/db"
	"github.com/marciomartins/dude/orchestrator/internal/forge"
)

// ChildBaseEvidence contains only forward comparisons made by PrereadChildBases.
// Its keys are immutable inputs to the comparison, not historical observations.
type ChildBaseEvidence map[childBaseCandidate]struct{}

type childBaseCandidate struct {
	Workflow, Branch, Repo, RepoID, Slug, PR, Base, Head string
	Attempt, Number                                      int
}

func childBaseCandidates(ctx context.Context, tx pgx.Tx, ref RunRef, d *Delivery, attempt int) ([]childBaseCandidate, error) {
	if len(d.State.PullRequestIDs) == 0 || len(d.State.Heads) == 0 {
		return nil, nil
	}
	branch := d.Branch(ref.TaskID)
	rows, err := tx.Query(ctx, `SELECT repo.name, repo.id, repo.url, pr.id, pr.number, COALESCE(pr.head_sha, ''),
		count(*) OVER (PARTITION BY repo.name)
		FROM pull_requests pr JOIN repositories repo ON repo.id = pr.repository_id
		JOIN task_repositories tr ON tr.repository_id = repo.id AND tr.task_id = pr.task_id
		WHERE pr.id = ANY($1) AND pr.task_id = $2 AND pr.project_id = $3 AND repo.project_id = $3
		AND pr.head_branch = $4 AND pr.state IN ('open', 'draft')`, d.State.PullRequestIDs, ref.TaskID, ref.ProjectID, branch)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var candidates []childBaseCandidate
	for rows.Next() {
		c := childBaseCandidate{Workflow: d.WorkflowID, Attempt: attempt, Branch: branch}
		var url string
		var count int
		if err := rows.Scan(&c.Repo, &c.RepoID, &url, &c.PR, &c.Number, &c.Head, &count); err != nil {
			return nil, err
		}
		c.Base, c.Slug = d.State.Heads[c.Repo], forge.SlugFromURL(url)
		if count == 1 && c.Slug != "" && fullSHA.MatchString(c.Base) && fullSHA.MatchString(c.Head) && c.Base != c.Head {
			candidates = append(candidates, c)
		}
	}
	return candidates, rows.Err()
}

// PrereadChildBases takes a short, read-only snapshot, then compares fixed SHAs
// outside it. Admission rechecks everything that can change before creation.
// The key probes only avoid unnecessary I/O; they are not replay admission.
func PrereadChildBases(ctx context.Context, database *db.DB, forges Forges, ref RunRef, key string, cohort bool) ChildBaseEvidence {
	if database == nil || forges == nil || ref.TaskID == "" {
		return nil
	}
	// Use one budget for the snapshot, credential resolution and all comparisons.
	// The caller still has its original context for admission with partial evidence.
	ctx, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()
	var candidates []childBaseCandidate
	err := pgx.BeginTxFunc(ctx, database.Pool, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly}, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `SELECT set_config('app.organization_id', $1, true)`, ref.Org); err != nil {
			return err
		}
		var parentAttempt int
		if err := tx.QueryRow(ctx, `SELECT r.attempt FROM runs r WHERE r.id=$1 AND r.task_id=$2
			AND r.project_id=$3 AND r.organization_id=$4 AND `+liveTaskChildParent,
			ref.RunID, ref.TaskID, ref.ProjectID, ref.Org).Scan(&parentAttempt); err != nil {
			return err
		}
		if cohort {
			var exists bool
			if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM child_cohorts WHERE parent_run_id=$1 AND creation_key=$2)`, ref.RunID, key).Scan(&exists); err != nil || exists {
				return err
			}
		} else {
			id, err := runByKey(ctx, tx, ref.TaskID, childCreationKey(ChildParent{Kind: ChildParentTaskConductor, Run: ref}, key))
			if err != nil || id != "" {
				return err
			}
		}
		d, err := ReadDelivery(ctx, tx, ref.TaskID)
		if err != nil || d == nil || !d.Live() || Ended(d.TaskStatus) {
			return err
		}
		attempt, err := EffectiveChildAttemptTx(ctx, tx, ref.TaskID, d)
		if err != nil || attempt != parentAttempt {
			return err
		}
		candidates, err = childBaseCandidates(ctx, tx, ref, d, attempt)
		return err
	})
	if err != nil || len(candidates) == 0 || ctx.Err() != nil {
		return nil
	}
	gh, err := forges.For(ctx, ref.Org)
	if err != nil || gh == nil {
		return nil
	}
	evidence := ChildBaseEvidence{}
	for _, c := range candidates {
		if ctx.Err() != nil {
			break
		}
		cmp, err := gh.CompareLineage(ctx, c.Slug, c.Base, c.Head)
		if err == nil && cmp.AheadBy > 0 && cmp.BehindBy == 0 && cmp.MergeBase.SHA == c.Base {
			evidence[c] = struct{}{}
		}
	}
	return evidence
}

func admittedChildBases(ctx context.Context, tx pgx.Tx, ref RunRef, d *Delivery, attempt int, evidence ChildBaseEvidence) (map[string]string, error) {
	bases := maps.Clone(nonNilMap(d.State.Heads))
	if len(evidence) == 0 {
		return bases, nil
	}
	candidates, err := childBaseCandidates(ctx, tx, ref, d, attempt)
	if err != nil {
		return nil, err
	}
	for _, c := range candidates {
		if _, ok := evidence[c]; ok {
			bases[c.Repo] = c.Head
		}
	}
	return bases, nil
}
