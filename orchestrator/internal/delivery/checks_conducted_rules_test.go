package delivery

import (
	"strings"
	"testing"
)

// decide_checks' rules on one verdict set, without a database: a
// same_as_waived must cite the waiver's cursor and is allowed only where a
// waiver was a candidate.
func TestCheckVerdictsWaiverCursor(t *testing.T) {
	asked := &ChecksAsked{Check: []Check{{Command: "make test", Result: CheckFail}}, Waivers: map[int]*CarriedWaiver{0: {Cursor: 9}}}
	in := func(cursor int64) DecideChecks {
		return DecideChecks{Checks: []ConductedCheck{{Command: "make test", Verdict: VerdictSameAsWaived, WaiverCursor: cursor, Reason: "same"}},
			Missing: ConductedMissing{Verdict: MissingNone, Reason: "none"}}
	}
	if err := checkVerdicts(asked, in(9)); err != nil {
		t.Fatalf("the cited waiver: %v", err)
	}
	for _, cursor := range []int64{0, 8} {
		if err := checkVerdicts(asked, in(cursor)); err == nil || !strings.Contains(err.Error(), "must cite the waiver") {
			t.Fatalf("cursor %d: %v", cursor, err)
		}
	}
	asked.Waivers = nil
	if err := checkVerdicts(asked, in(9)); err == nil || !strings.Contains(err.Error(), "is not a verdict for") {
		t.Fatalf("no candidate: %v", err)
	}
}

// Pending is a verdict only at a second ask (a deferred check): at a
// first ask, a not-run check is deferred or reject, and pending says so.
func TestCheckVerdictsPendingOnlyAtASecondAsk(t *testing.T) {
	in := DecideChecks{Checks: []ConductedCheck{{Command: "gh workflow run bench.yml", Verdict: VerdictPending, Reason: "running", DispatchID: "wfd_1"}},
		Missing: ConductedMissing{Verdict: MissingNone, Reason: "none"}}
	first := &ChecksAsked{Check: []Check{{Command: "gh workflow run bench.yml", Result: CheckNotRun}}}
	if err := checkVerdicts(first, in); err == nil || !strings.Contains(err.Error(), "pending is only for a deferred check at a second checks wake") {
		t.Fatalf("pending at a first ask: %v", err)
	}
	// For a pass or a fail at a first ask, pending is just no verdict:
	// the refusal names the ones there are.
	for result, want := range map[string]string{CheckPass: "backed, unbacked", CheckFail: "preexisting, reject"} {
		other := &ChecksAsked{Check: []Check{{Command: "gh workflow run bench.yml", Result: result}}}
		if err := checkVerdicts(other, in); err == nil || !strings.Contains(err.Error(), "is not a verdict for") || !strings.Contains(err.Error(), want) {
			t.Errorf("pending for a %s: %v", result, err)
		}
	}
	second := &ChecksAsked{Check: []Check{{Command: "gh workflow run bench.yml", Result: CheckDeferred}}, Discharge: &ChecksDischarge{Key: "k"}}
	if err := checkVerdicts(second, in); err != nil {
		t.Fatalf("pending at a second ask: %v", err)
	}
}
