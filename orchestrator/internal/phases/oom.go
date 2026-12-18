package phases

// The kernel's OOM killer inside a Run's container (lux's memory.oom_kill):
// a broken turn it explains fails, or is retried, as out of memory, and a
// kill the agent survived (a test child) is only a warning. A phase Run
// that ran out of memory is not failed at once: the sweep replaces it in
// its slot on the next larger size by memory, raised for its role in the
// task as request_machine raises it, once per role per task. A second
// out-of-memory, or no larger size, fails it naming the sizes.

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

// evLuxOOMKill is lux's event for the OOM killer taking a process in the
// Run's placement of its epoch, while the Run goes on: {count (cumulative
// in the placement), limitBytes?}.
const evLuxOOMKill = "memory.oom_kill"

// EvRunOOMResized is a phase Run that ran out of memory replaced by one on
// the next larger size. Payload {role, from, to (Machines), runId, newRunId}.
const EvRunOOMResized = "run.oom.resized"

// oomKill is lux's last memory.oom_kill for the Run, and when dude read it.
type oomKill struct {
	Epoch      int       `json:"epoch"`
	Count      int       `json:"count"`
	LimitBytes int64     `json:"limitBytes,omitempty"`
	At         time.Time `json:"at"`
}

// oomWords says a Run ran out of memory, for a person: true whether the
// container itself was killed or only the agent's process in it.
func oomWords(stop luxStop) string {
	switch {
	case stop.Size != "" && stop.LimitBytes > 0:
		return fmt.Sprintf("the agent ran out of memory: %s (%s) was not enough", stop.Size, binaryBytes(stop.LimitBytes))
	case stop.LimitBytes > 0:
		return "the agent ran out of memory: " + binaryBytes(stop.LimitBytes) + " was not enough"
	}
	return "the agent ran out of memory"
}

// sizeOf is a size in words: "Standard (8 GiB)".
func sizeOf(m delivery.Machine) string {
	return fmt.Sprintf("%s (%s)", m.Name, binaryBytes(m.MemoryMiB<<20))
}

// oomKilled handles lux's memory.oom_kill. A kill of an earlier placement,
// or one already read, is ignored. A turn held for lux's reason in the
// same placement is decided as out of memory; otherwise the agent lived
// through it, and the Run's record is warned.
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
	if err := tx.QueryRow(ctx, `SELECT now()`).Scan(&at); err != nil {
		return err
	}
	t.OOMKill = &oomKill{Epoch: epoch, Count: count, LimitBytes: limit, At: at}
	if b := t.Broken; b != nil && b.Moved == "" && b.Epoch == epoch {
		return t.stopSeen(ctx, tx, s, luxStop{Reason: "oom", Epoch: epoch, LimitBytes: limit})
	}
	return s.event(ctx, tx, t.run, evAgentWarning, ledger.ActorSystem, map[string]any{
		"message":  "a process in the agent's container was killed for running out of memory",
		"oomKills": count, "epoch": epoch})
}

// oomFor is a memory.oom_kill of the current placement read within
// heldWait of at: what explains the agent's process exiting then.
func (t *translator) oomFor(at time.Time) *luxStop {
	k := t.OOMKill
	if k == nil || k.Epoch != t.epoch || at.Sub(k.At).Abs() > heldWait {
		return nil
	}
	return &luxStop{Reason: "oom", Epoch: k.Epoch, LimitBytes: k.LimitBytes}
}

// talkerOOM is oom's words for a talker's turn failing now, when lux said
// the OOM killer took a process in its placement just before; "" if not.
func (t *translator) talkerOOM(ctx context.Context, tx pgx.Tx) (string, error) {
	var at time.Time
	if err := tx.QueryRow(ctx, `SELECT now()`).Scan(&at); err != nil {
		return "", err
	}
	stop := t.oomFor(at)
	if stop == nil {
		return "", nil
	}
	sized, err := t.sized(ctx, tx, *stop)
	return oomWords(sized), err
}

// sized fills an oom stop's size from the Run's machine: its name, and
// its memory unless lux said the limit.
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

// oomResizable: a task's phase Run, resized when it runs out of memory; a
// conductor or session agent is not.
func (r phaseRun) oomResizable() bool {
	return !r.talker() && r.Phase != "" && r.TaskID != ""
}

// holdOOM holds a live phase Run that ran out of memory for the sweep to
// resize (resizeForOOM), instead of failing it. A talker, or a Run that
// is not live, is not held. Says whether it held it.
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

// oomResize is what resizeForOOM read and decided, in its transaction.
type oomResize struct {
	role, predecessor string
	current           *delivery.Machine
	target            *delivery.Machine
	// The size this role was moved up from by an earlier resize in the
	// task; "" for none.
	before string
	held   timedOut
	// The delivery no longer waits on the Run: nothing to replace.
	refused bool
}

// resizeForOOM replaces a Run holdOOM held, in its slot, with one on the
// next larger size by memory that lux's pools can take (fitsPool), raised
// for its role in the task: at most once per role per task. One that
// cannot be (resized before, no larger size, the delivery no longer waits
// on it) fails, saying the sizes.
func (s *Syncer) resizeForOOM(ctx context.Context, r phaseRun) error {
	// lux's pools and its record of the Run filter the sizes; unread, they
	// filter nothing, as list_machine_sizes has it.
	pools, _ := delivery.LoadPools(ctx, s.Lux)
	var run lux.Run
	if s.Lux != nil && r.LuxRunID != "" {
		run, _ = s.Lux.Get(ctx, r.LuxRunID)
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
		// One step per size: a size this role was resized to, or from,
		// in the task is not resized again.
		if err := tx.QueryRow(ctx, `SELECT COALESCE((SELECT payload->'from'->>'name' FROM events
				WHERE task_id = $1 AND event_type = $2 AND payload->>'role' = $3
				  AND $4 IN (payload->'from'->>'sizeId', payload->'to'->>'sizeId') ORDER BY cursor DESC LIMIT 1), '')`,
			r.TaskID, EvRunOOMResized, plan.role, plan.current.SizeID).Scan(&plan.before); err != nil {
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

// oomRestart restarts r in its slot (RestartRunTx), writes the role's
// raise to target and records it. resized false: the delivery does not
// wait on r; busy: it is taking a step, and r is looked at again later.
func (s *Syncer) oomRestart(ctx context.Context, tx pgx.Tx, r phaseRun, plan oomResize) (resized, busy bool, err error) {
	from, to := *plan.current, *plan.target
	note := fmt.Sprintf("the previous Run ran out of memory on %s; you now run on %s (%s).", sizeOf(from), to.Name, to.Spec())
	newID, err := delivery.RestartRunTx(ctx, tx, r.Org, r.TaskID, delivery.Restart{RunID: r.ID, ByDude: true, Replays: plan.predecessor,
		Note: note, Actor: delivery.Writer{ActorType: ledger.ActorSystem, ActorID: "dude"}})
	switch {
	case errors.Is(err, delivery.ErrStepRunning):
		return false, true, nil
	case delivery.IsRefusal(err):
		// A step running now refuses a restart too; it is waited for.
		d, derr := delivery.ReadDelivery(ctx, tx, r.TaskID)
		if derr != nil {
			return false, false, derr
		}
		return false, d != nil && d.Live() && d.Status != "waiting" && slices.Contains(d.State.PendingRunIDs, r.ID), nil
	case err != nil:
		return false, false, err
	}
	// The raise is the task's for the role, as request_machine writes it:
	// later Runs of the role in the task run on it too.
	raise := delivery.Raise{SizeID: to.SizeID, AskedBy: r.ID, Role: plan.role, At: time.Now().UTC(),
		Reason: "it ran out of memory on " + sizeOf(from)}
	layer, _ := json.Marshal(raise)
	if _, err := tx.Exec(ctx, `UPDATE tasks SET agent_machines = jsonb_set(agent_machines, ARRAY[$2], $3::jsonb) WHERE id = $1`,
		r.TaskID, plan.role, layer); err != nil {
		return false, false, err
	}
	err = s.event(ctx, tx, r, EvRunOOMResized, ledger.ActorSystem,
		map[string]any{"role": plan.role, "from": from, "to": to, "runId": r.ID, "newRunId": newID})
	return err == nil, false, err
}

// failOOM fails a held Run that is not resized, in oom's words, naming
// the size it was moved up from, or that none is larger.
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
	return s.DB.InOrg(ctx, r.Org, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `UPDATE runs SET status = 'failed', error = $2, ended_at = now(), turn_done_at = NULL, keep = true,
				harness_state = harness_state - 'oomHeld'
			WHERE id = $1 AND status IN ('scheduled', 'starting', 'running')`, r.ID, why)
		if err != nil || tag.RowsAffected() == 0 {
			return err
		}
		more := stopPayload(stop, plan.held.AgentError)
		if len(sizes) > 0 {
			more["sizes"] = sizes
		}
		return s.failedTxWith(ctx, tx, r, why, more)
	})
}
