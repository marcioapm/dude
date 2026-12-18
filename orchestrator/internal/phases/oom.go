package phases

// lux's memory.oom_kill: a broken turn it explains is out of memory, a kill
// the agent survived only a warning. A phase Run out of memory is replaced
// once per size step on the next larger size; then it fails naming sizes.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/marciomartins/dude/orchestrator/internal/delivery"
	"github.com/marciomartins/dude/orchestrator/internal/ledger"
	"github.com/marciomartins/dude/orchestrator/internal/lux"
)

// evLuxOOMKill: {count (per placement, cumulative), limitBytes?}.
const evLuxOOMKill = "memory.oom_kill"

// EvRunOOMResized: {role, from, to (Machines), runId, newRunId}.
const EvRunOOMResized = "run.oom.resized"

type oomKill struct {
	Epoch      int       `json:"epoch"`
	Count      int       `json:"count"`
	LimitBytes int64     `json:"limitBytes,omitempty"`
	At         time.Time `json:"at"`
	// Not yet warned: said once the agent is seen alive (oomSurvived).
	Unsaid bool `json:"unsaid,omitempty"`
}

// oomWords say the agent ran out of memory, naming the size when known.
func oomWords(stop luxStop) string {
	switch {
	case stop.Size != "" && stop.LimitBytes > 0:
		return fmt.Sprintf("the agent ran out of memory: %s (%s) was not enough", stop.Size, binaryBytes(stop.LimitBytes))
	case stop.LimitBytes > 0:
		return "the agent ran out of memory: " + binaryBytes(stop.LimitBytes) + " was not enough"
	}
	return "the agent ran out of memory"
}

func sizeOf(m delivery.Machine) string {
	return fmt.Sprintf("%s (%s)", m.Name, binaryBytes(m.MemoryMiB<<20))
}

// oomKilled ignores an earlier placement's kill or one already read.
func (t *translator) oomKilled(ctx context.Context, tx pgx.Tx, s *Syncer, epoch, count int, limit int64) error {
	cur := t.epoch
	if t.Broken != nil {
		cur = max(cur, t.Broken.Epoch)
	}
	if epoch < cur {
		return nil
	}
	if k := t.OOMKill; k != nil && k.Epoch == epoch && count > 0 && count <= k.Count {
		return nil
	}
	var at time.Time
	var live bool
	if err := tx.QueryRow(ctx, `SELECT now(), status IN ('scheduled', 'starting', 'running') FROM runs WHERE id = $1`,
		t.run.ID).Scan(&at, &live); err != nil {
		return err
	}
	t.OOMKill = &oomKill{Epoch: epoch, Count: count, LimitBytes: limit, At: at}
	if b := t.Broken; b != nil && b.Moved == "" && b.Epoch == epoch {
		return t.stopSeen(ctx, tx, s, luxStop{Reason: "oom", Epoch: epoch, LimitBytes: limit})
	}
	if !live {
		// An ended Run's failure is said already.
		return nil
	}
	if x := t.TalkerExit; x != nil && x.Epoch == epoch && at.Sub(x.At) <= heldWait {
		// The talker's turn that failed a moment ago was the agent killed.
		t.TalkerExit = nil
		stop, err := t.sized(ctx, tx, luxStop{Reason: "oom", Epoch: epoch, LimitBytes: limit})
		if err != nil {
			return err
		}
		return s.event(ctx, tx, t.run, evAgentWarning, ledger.ActorSystem, map[string]any{
			"message": oomWords(stop) + "; that is why its turn failed", "oomKills": count, "epoch": epoch})
	}
	// The turn may yet break for it: warned once the agent is seen alive.
	t.OOMKill.Unsaid = true
	return nil
}

// oomSurvived warns of a kill the agent of placement epoch lived through.
func (t *translator) oomSurvived(ctx context.Context, tx pgx.Tx, s *Syncer, epoch int) error {
	k := t.OOMKill
	if k == nil || !k.Unsaid || k.Epoch != epoch {
		return nil
	}
	k.Unsaid = false
	return s.event(ctx, tx, t.run, evAgentWarning, ledger.ActorSystem, map[string]any{
		"message":  "a process in the agent's container was killed for running out of memory",
		"oomKills": k.Count, "epoch": k.Epoch})
}

// oomFor: a kill of the current placement read within heldWait of at; it
// explains the exit, so it is not warned of.
func (t *translator) oomFor(at time.Time) *luxStop {
	k := t.OOMKill
	if k == nil || k.Epoch != t.epoch || at.Sub(k.At).Abs() > heldWait {
		return nil
	}
	k.Unsaid = false
	return &luxStop{Reason: "oom", Epoch: k.Epoch, LimitBytes: k.LimitBytes}
}

// talkerOOM: the oom words for a talker's exit, "" without a kill read
// yet, the exit then kept for one read within heldWait.
func (t *translator) talkerOOM(ctx context.Context, tx pgx.Tx) (string, error) {
	var at time.Time
	if err := tx.QueryRow(ctx, `SELECT now()`).Scan(&at); err != nil {
		return "", err
	}
	stop := t.oomFor(at)
	if stop == nil {
		t.TalkerExit = &brokenTurn{At: at, Epoch: t.epoch}
		return "", nil
	}
	sized, err := t.sized(ctx, tx, *stop)
	return oomWords(sized), err
}

// sized names an oom stop's size from runs.machine.
func (t *translator) sized(ctx context.Context, tx pgx.Tx, stop luxStop) (luxStop, error) {
	if stop.Reason != "oom" || stop.Size != "" {
		return stop, nil
	}
	var m *delivery.Machine
	if err := tx.QueryRow(ctx, `SELECT machine FROM runs WHERE id = $1`, t.run.ID).Scan(&m); err != nil || m == nil {
		return stop, err
	}
	stop.Size = m.Name
	if stop.LimitBytes == 0 {
		stop.LimitBytes = m.MemoryMiB << 20
	}
	return stop, nil
}

func (r phaseRun) oomResizable() bool {
	return !r.talker() && r.Phase != "" && r.TaskID != ""
}

// holdForLux holds a Run lux stopped for a replay or a resize, if either
// applies; else it returns the stop, an oom one sized, for its failure.
func (t *translator) holdForLux(ctx context.Context, tx pgx.Tx, stop luxStop, failure, agentErr string) (luxStop, bool, error) {
	if held, err := t.holdTimedOut(ctx, tx, stop, failure, agentErr); held || err != nil {
		return stop, held, err
	}
	stop, err := t.sized(ctx, tx, stop)
	if err != nil {
		return stop, false, err
	}
	held, err := t.holdOOM(ctx, tx, stop, failure, agentErr)
	return stop, held, err
}

// holdOOM keeps a live phase Run for resizeForOOM instead of failing it.
func (t *translator) holdOOM(ctx context.Context, tx pgx.Tx, stop luxStop, failure, agentErr string) (bool, error) {
	if stop.Reason != "oom" || !t.run.oomResizable() {
		return false, nil
	}
	var live bool
	if err := tx.QueryRow(ctx, `SELECT status IN ('scheduled', 'starting', 'running') AND lux_stop_reason IS NULL AND turn_done_at IS NULL
		FROM runs WHERE id = $1`, t.run.ID).Scan(&live); err != nil || !live {
		return false, err
	}
	t.Broken = nil
	if t.OOMHeld == nil {
		t.OOMHeld = &timedOut{Failure: failure, AgentError: agentErr}
	}
	return true, nil
}

type oomResize struct {
	role, predecessor string
	current           *delivery.Machine
	target            *delivery.Machine
	// The size this role was moved up from earlier in the task.
	before  string
	held    timedOut
	refused bool
}

// resizeForOOM restarts a held Run in its slot on the next larger size by
// memory lux's pools can take, raised for its role in the task; else fails.
func (s *Syncer) resizeForOOM(ctx context.Context, r phaseRun) error {
	// Unread, the pools or the Run would filter no size: retried later, as
	// request_machine refuses (ErrPoolsUnread). A Run lux lost is no matter.
	var pools []lux.Pool
	var run lux.Run
	if s.Lux != nil {
		var err error
		if pools, err = s.Lux.Pools(ctx); err != nil {
			return s.retryLater(ctx, r, fmt.Errorf("%w: %w", delivery.ErrPoolsUnread, err))
		}
		if r.LuxRunID != "" {
			if run, err = s.Lux.Get(ctx, r.LuxRunID); err != nil && !lux.IsNotFound(err) {
				return s.retryLater(ctx, r, err)
			}
		}
	}
	var plan oomResize
	var busy, resized bool
	err := s.DB.InOrg(ctx, r.Org, func(tx pgx.Tx) error {
		var org string
		if err := tx.QueryRow(ctx, `SELECT r.machine, o.name, COALESCE(r.harness_state->'oomHeld'->>'failure', ''),
				COALESCE(r.harness_state->'oomHeld'->>'agentError', ''),
				CASE WHEN r.continues_how = 'resume' THEN COALESCE(r.continues_run_id, '') ELSE '' END
			FROM runs r JOIN organizations o ON o.id = r.organization_id WHERE r.id = $1`, r.ID).
			Scan(&plan.current, &org, &plan.held.Failure, &plan.held.AgentError, &plan.predecessor); err != nil {
			return err
		}
		plan.role = delivery.PromptRoleFor(r.Phase, r.Role)
		if plan.current == nil {
			return nil
		}
		// One step per size per slot: the resizes of the Runs this one
		// replaced (replaced_by), not a sibling's of the same role.
		if err := tx.QueryRow(ctx, `WITH RECURSIVE slot(id) AS (
				SELECT id FROM runs WHERE replaced_by = $1 AND task_id = $2
				UNION SELECT p.id FROM runs p JOIN slot ON p.replaced_by = slot.id AND p.task_id = $2)
			SELECT COALESCE((SELECT payload->'from'->>'name' FROM events
				WHERE task_id = $2 AND event_type = $3 AND run_id IN (SELECT id FROM slot)
				  AND $4 IN (payload->'from'->>'sizeId', payload->'to'->>'sizeId') ORDER BY cursor DESC LIMIT 1), '')`,
			r.ID, r.TaskID, EvRunOOMResized, plan.current.SizeID).Scan(&plan.before); err != nil {
			return err
		}
		if plan.before != "" {
			return nil
		}
		sizes, err := delivery.LoadSizes(ctx, tx)
		if err != nil {
			return err
		}
		choices := sizes.Choices(*plan.current, org, pools, run)
		i := slices.IndexFunc(choices.Targets, func(m delivery.Machine) bool { return m.MemoryMiB > plan.current.MemoryMiB })
		if i < 0 {
			return nil
		}
		plan.target = &choices.Targets[i]
		resized, busy, err = s.oomRestart(ctx, tx, r, plan)
		plan.refused = !resized && !busy
		return err
	})
	switch {
	case err != nil:
		return err
	case busy:
		return s.retryLater(ctx, r, errRetry)
	case resized:
		s.Log.Info("a Run ran out of memory; replaced it on the next larger size", "run", r.ID,
			"from", plan.current.Name, "to", plan.target.Name)
		return nil
	}
	return s.failOOM(ctx, r, plan)
}

// oomRestart: busy when the delivery is taking a step (retried later).
func (s *Syncer) oomRestart(ctx context.Context, tx pgx.Tx, r phaseRun, plan oomResize) (resized, busy bool, err error) {
	from, to := *plan.current, *plan.target
	note := fmt.Sprintf("the previous Run ran out of memory on %s; you now run on %s (%s).", sizeOf(from), to.Name, to.Spec())
	newID, err := delivery.RestartRunTx(ctx, tx, r.Org, r.TaskID, delivery.Restart{RunID: r.ID, ByDude: true, Replays: plan.predecessor,
		Note: note, Actor: delivery.Writer{ActorType: ledger.ActorSystem, ActorID: "dude"}})
	switch {
	case errors.Is(err, delivery.ErrStepRunning):
		return false, true, nil
	case delivery.IsRefusal(err):
		d, derr := delivery.ReadDelivery(ctx, tx, r.TaskID)
		if derr != nil {
			return false, false, derr
		}
		return false, d != nil && d.Live() && d.Status != "waiting" && slices.Contains(d.State.PendingRunIDs, r.ID), nil
	case err != nil:
		return false, false, err
	}
	// As request_machine's raise: later Runs of the role run on it too.
	// Only ever up: a sibling's raise as large or larger stands.
	// (memory_mib, cpus) compares lexicographically: larger by memory first, on purpose.
	raise := delivery.Raise{SizeID: to.SizeID, AskedBy: r.ID, Role: plan.role, At: time.Now().UTC(),
		Reason: "it ran out of memory on " + sizeOf(from)}
	layer, _ := json.Marshal(raise)
	if _, err := tx.Exec(ctx, `UPDATE tasks t SET agent_machines = jsonb_set(agent_machines, ARRAY[$2], $3::jsonb) WHERE id = $1
			AND NOT EXISTS (SELECT 1 FROM machine_sizes m WHERE m.id = t.agent_machines->$2->>'sizeId' AND (m.memory_mib, m.cpus) >= ($4, $5))`,
		r.TaskID, plan.role, layer, to.MemoryMiB, to.CPUs); err != nil {
		return false, false, err
	}
	err = s.event(ctx, tx, r, EvRunOOMResized, ledger.ActorSystem,
		map[string]any{"role": plan.role, "from": from, "to": to, "runId": r.ID, "newRunId": newID})
	return err == nil, false, err
}

func (s *Syncer) failOOM(ctx context.Context, r phaseRun, plan oomResize) error {
	if err := s.unfollowWait(ctx, r.ID); err != nil {
		return err
	}
	stop := luxStop{Reason: "oom"}
	var sizes []string
	if m := plan.current; m != nil {
		stop.Size, stop.LimitBytes = m.Name, m.MemoryMiB<<20
		sizes = append(sizes, m.Name)
	}
	why := oomWords(stop)
	switch {
	case plan.before != "" && plan.before != stop.Size:
		why += "; it had been moved up from " + plan.before + ", which ran out of memory too"
		sizes = append([]string{plan.before}, sizes...)
	case plan.before != "":
		why += "; it was moved up from this size once already"
	case plan.current != nil && !plan.refused:
		why += "; no larger size can take it"
	}
	if plan.held.Failure != "" {
		why += "; " + plan.held.Failure
	}
	more := stopPayload(stop, plan.held.AgentError)
	if len(sizes) > 0 {
		more["sizes"] = sizes
	}
	return s.DB.InOrg(ctx, r.Org, func(tx pgx.Tx) error {
		return s.failHeldTx(ctx, tx, r, "oomHeld", true, why, more)
	})
}
