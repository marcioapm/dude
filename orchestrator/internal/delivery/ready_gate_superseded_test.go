package delivery

import (
	"strings"
	"testing"

	"github.com/marciomartins/dude/orchestrator/internal/forge"
)

// The ready gate reads the check list itself: a check a newer finished run
// of its workflow superseded holds nothing back, cancelled or failed.
func TestTheReadyGateSkipsASupersededCheck(t *testing.T) {
	for _, conclusion := range []string{"cancelled", "failure"} {
		f := forge.ReadinessFacts{Checks: forge.ChecksPassing, CheckList: []forge.Check{
			{Name: "coverage", Status: "completed", Conclusion: conclusion, App: forge.ActionsApp, RunID: 11, Superseded: true, SupersededBy: 200},
			{Name: "coverage", Status: "completed", Conclusion: "success", App: forge.ActionsApp, RunID: 21},
		}}
		if ok, why := checksAt(f, GateFacts{}, false); !ok || !strings.Contains(why, "1 check(s) passed") {
			t.Errorf("%s: gate %v, %q", conclusion, ok, why)
		}
	}
}
