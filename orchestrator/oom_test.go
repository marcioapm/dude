package orchestrator_test

// The OOM killer taking an implementer's agent (lux's memory.oom_kill,
// phases/oom.go), through the syncer and the fake lux: the Run is replaced
// on the next larger size once, and a second time is a failure in plain
// words naming both sizes.

import (
	"strings"
	"testing"
	"time"
)

func TestAnImplementerOutOfMemoryIsRetriedOnceOnTheNextLargerSize(t *testing.T) {
	w := newWorld(t)
	w.syncer.HeldWait = time.Minute
	task, runID, luxID := w.implementing()
	mustExec(t, w.owner, `INSERT INTO machine_sizes (id, organization_id, name, cpus, memory_mib, disk_gib) VALUES ('msz_big', $1, 'Bigger', 4, 16384, 40)`, w.org)
	w.lux.OOMKill(luxID, true, 8<<30)
	var next, nextLux string
	w.until("the implementer replaced on Bigger and at work", func() bool {
		next, nextLux = "", ""
		_ = w.owner.QueryRow(t.Context(), `SELECT n.id, COALESCE(n.lux_run_id, '') FROM runs r JOIN runs n ON n.id = r.replaced_by
			WHERE r.id = $1 AND n.agent_busy_at IS NOT NULL AND n.lux_state = 'running'`, runID).Scan(&next, &nextLux)
		return nextLux != ""
	})
	if got := w.machineOf(next); got["name"] != "Bigger" || got["from"] != "task" {
		t.Errorf("the replacement runs on %v, want Bigger raised in the task", got)
	}
	if n := w.count(`SELECT count(*) FROM events WHERE run_id = $1 AND event_type = 'run.oom.resized'
		AND payload->'to'->>'name' = 'Bigger' AND payload->>'newRunId' = $2`, runID, next); n != 1 {
		t.Errorf("%d run.oom.resized for the resize", n)
	}
	if got := w.escalationReason(task); got != "" {
		t.Errorf("escalated %q after the first", got)
	}
	w.lux.OOMKill(nextLux, true, 16<<30)
	w.until("the task to need a person", func() bool { return w.taskStatus(task) == "awaiting_input" })
	status, errText, failed := w.runFailure(next)
	want := "the agent ran out of memory: Bigger (16 GiB) was not enough; it had been moved up from Standard, which ran out of memory too"
	if status != "failed" || !strings.HasPrefix(errText, want) || len(failed) != 1 {
		t.Errorf("run %s: %q, run.failed %q; want failed once with %q…", status, errText, failed, want)
	}
	if got := w.escalationError(task); got != errText {
		t.Errorf("the escalation says %q", got)
	}
	if n := w.count(`SELECT count(*) FROM runs WHERE task_id = $1 AND phase = 'implement'`, task); n != 2 {
		t.Errorf("%d implementers, want the first and one replacement", n)
	}
}
