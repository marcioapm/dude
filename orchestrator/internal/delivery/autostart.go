package delivery

import (
	"context"
	"fmt"

	"github.com/jackc/pgx/v5"

	"github.com/marciomartins/dude/orchestrator/internal/ledger"
)

// AutoStartRefusal is a start when unblocked refused: the task started
// already, it has nothing to wait on, or what it waits on will never merge.
type AutoStartRefusal struct{ Code, Msg string }

func (r AutoStartRefusal) Error() string { return r.Msg }

// SetAutoStartTx sets a not-started, blocked task to start by itself once
// its blockers merge, as how (HowDeliver or HowTalk), for person: what the
// web's PUT /v1/tasks/{id}/auto-start writes (apps/control-plane
// relations.ts setAutoStart), with its events and its Chat line. This is a
// policy-neutral internal write. Slack permits the owner or an org admin;
// the web/CLI setter permits the owner or an unowned task, without admin bypass.
func SetAutoStartTx(ctx context.Context, tx pgx.Tx, org, taskID, how string, w Writer) error {
	var projectID, key, status string
	if err := tx.QueryRow(ctx, `SELECT t.project_id, p.key_prefix || '-' || t.number, t.status::text FROM tasks t
		JOIN projects p ON p.id = t.project_id WHERE t.id = $1 FOR NO KEY UPDATE OF t`, taskID).Scan(&projectID, &key, &status); err != nil {
		return err
	}
	var live bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM workflow_runs WHERE task_id = $1 AND status IN ('running', 'waiting'))`,
		taskID).Scan(&live); err != nil {
		return err
	}
	if !NotStarted(status) || live {
		return AutoStartRefusal{Code: "started", Msg: key + " has started: there is nothing to start when it's unblocked"}
	}
	blockers, err := OpenBlockers(ctx, tx, taskID)
	if err != nil {
		return err
	}
	if len(blockers) == 0 {
		return AutoStartRefusal{Code: "not_blocked", Msg: "it can start now: Deliver or Talk it through"}
	}
	var keys, never []string
	for _, b := range blockers {
		keys = append(keys, b.Key)
		if b.Status == "done" {
			never = append(never, b.Key)
		}
	}
	if len(never) > 0 {
		verb := "was"
		if len(never) > 1 {
			verb = "were"
		}
		return AutoStartRefusal{Code: "never_merges", Msg: fmt.Sprintf("%s %s marked done with nothing merged and will never merge, so this would never start it.",
			KeyList(never), verb)}
	}
	if _, err := tx.Exec(ctx, `INSERT INTO task_auto_starts (task_id, organization_id, how, set_by_person) VALUES ($1, $2, $3, $4)
		ON CONFLICT (task_id) DO UPDATE SET how = EXCLUDED.how, set_by_person = EXCLUDED.set_by_person, set_at = now(),
			generation = EXCLUDED.generation, due_at = NULL, fire_attempts = 0`, taskID, org, how, w.Person); err != nil {
		return err
	}
	event := func(typ string, payload map[string]any) error {
		_, err := ledger.Append(ctx, tx, ledger.Event{Type: typ, OrganizationID: org, ProjectID: projectID, TaskID: taskID,
			ActorType: w.ActorType, ActorID: w.ActorID, Source: ledger.SourceOrchestrator, CorrelationID: taskID, Payload: payload})
		return err
	}
	if err := event(EvAutoStartSet, map[string]any{"how": how}); err != nil {
		return err
	}
	label, verb := "Deliver", "merges"
	if how == HowTalk {
		label = "Talk it through"
	}
	if len(keys) > 1 {
		verb = "merge"
	}
	who := firstName(w.Name)
	if err := event(EvChatNotice, map[string]any{"about": "auto_start_set",
		"text": fmt.Sprintf("%s set this to start when it's unblocked, with %s. Nothing starts before %s %s.", who, label, KeyList(keys), verb)}); err != nil {
		return err
	}
	_, err = tx.Exec(ctx, `SELECT pg_notify('dude_events', $1)`,
		fmt.Sprintf(`{"organizationId":%q,"relationsChanged":{"taskIds":[%q]}}`, org, taskID))
	return err
}
