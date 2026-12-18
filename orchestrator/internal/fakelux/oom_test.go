package fakelux

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/marciomartins/dude/orchestrator/internal/lux"
)

// The fake's OOM killer: memory.oom_kill on the Run's events, in its
// placement, the count cumulative per placement and limitBytes as given;
// the Run keeps running. A kill of a Run not running says nothing.
func TestTheFakeReportsTheOOMKillerPerPlacement(t *testing.T) {
	fake := New("", "k", func(map[string]any) Behaviour { return Behaviour{Hang: true} })
	client, run := submitGeneric(t, fake, "k-oom")
	waitState(t, client, run.ID, "running")
	fake.OOMKill(run.ID, false, 8<<30)
	fake.OOMKill(run.ID, false, 0)
	if got := fake.State(run.ID); got != "running" {
		t.Fatalf("the Run is %s after a kill, want running", got)
	}
	page, err := client.Events(context.Background(), run.ID, 0)
	if err != nil {
		t.Fatal(err)
	}
	var kills []lux.Frame
	for _, f := range page {
		if f.EventType == MemoryOOMKill {
			kills = append(kills, f)
		}
	}
	if len(kills) != 2 {
		t.Fatalf("%d memory.oom_kill, want 2", len(kills))
	}
	for i, want := range []map[string]any{{"count": 1.0, "limitBytes": float64(8 << 30)}, {"count": 2.0}} {
		var d map[string]any
		_ = json.Unmarshal(kills[i].EventData, &d)
		if len(d) != len(want) || d["count"] != want["count"] || d["limitBytes"] != want["limitBytes"] || kills[i].Epoch != 1 {
			t.Errorf("kill %d: %v in epoch %d, want %v in 1", i, d, kills[i].Epoch, want)
		}
	}
	if err := client.Stop(context.Background(), run.ID); err != nil {
		t.Fatal(err)
	}
	waitState(t, client, run.ID, "stopped")
	fake.OOMKill(run.ID, true, 0)
	if page, _ := client.Events(context.Background(), run.ID, kills[1].EventID); countType(page, MemoryOOMKill) != 0 {
		t.Errorf("a stopped Run was reported killed")
	}
}

func countType(page []lux.Frame, typ string) int {
	n := 0
	for _, f := range page {
		if f.EventType == typ {
			n++
		}
	}
	return n
}
