package forge

import (
	"context"
	"testing"

	"github.com/marciomartins/dude/orchestrator/internal/fakegithub"
)

// supersedeWorld is an open pull request on the fake, and its head.
func supersedeWorld(t *testing.T) (*fakegithub.Server, *GitHub, string) {
	t.Helper()
	target, _, gh := readsWorld(t)
	target.Branch("feature/nightly", "main", "Start")
	target.WriteFile("feature/nightly", "n.go", "package n\n", "Nightly")
	if _, err := gh.OpenPullRequest(context.Background(), OpenPullRequest{Slug: "acme/target", Title: "Nightly",
		Head: "feature/nightly", Base: "main"}); err != nil {
		t.Fatal(err)
	}
	st, err := gh.PullRequest(context.Background(), "acme/target", 1)
	if err != nil {
		t.Fatal(err)
	}
	target.Set(func(s *fakegithub.Server) { s.RunsOnCommit = true })
	return target, gh, st.HeadSHA
}

// wfRun is a workflow run at head of workflow, numbered n, its jobs ending
// conclusion ("" while still running).
func wfRun(head string, workflow, n int64, created string, conclusion string, jobs ...int64) fakegithub.WorkflowRun {
	r := fakegithub.WorkflowRun{HeadSHA: head, WorkflowID: workflow, Number: n, CreatedAt: created,
		Status: "completed", Conclusion: conclusion, Event: "workflow_dispatch"}
	if conclusion == "" {
		r.Status = "in_progress"
	}
	for _, j := range jobs {
		r.Jobs = append(r.Jobs, fakegithub.WorkflowJob{ID: j, Name: "coverage", Status: r.Status, Conclusion: conclusion})
	}
	return r
}

// A check run whose workflow run a newer completed run of the same
// workflow on the head replaced stops counting: the newer run's result is
// the workflow's. A newer run still going replaces nothing yet; another
// workflow counts on its own; a runs listing GitHub refuses is today's
// reading. A superseded failure is no failing check, so nothing wakes.
func TestASupersededCheckRunStopsCounting(t *testing.T) {
	for _, tc := range []struct {
		name          string
		runs          func(head string) map[int64]fakegithub.WorkflowRun
		listing       int
		checks        string
		superseded    []int64
		failingSignal bool
	}{
		{name: "cancelled, then passed", checks: ChecksPassing, superseded: []int64{11},
			runs: func(h string) map[int64]fakegithub.WorkflowRun {
				return map[int64]fakegithub.WorkflowRun{
					100: wfRun(h, 7, 1, "2026-12-18T22:00:00Z", "cancelled", 11),
					200: wfRun(h, 7, 2, "2026-12-19T01:00:00Z", "success", 21)}
			}},
		{name: "failed, then passed", checks: ChecksPassing, superseded: []int64{11},
			runs: func(h string) map[int64]fakegithub.WorkflowRun {
				return map[int64]fakegithub.WorkflowRun{
					100: wfRun(h, 7, 1, "2026-12-18T22:00:00Z", "failure", 11),
					200: wfRun(h, 7, 2, "2026-12-19T01:00:00Z", "success", 21)}
			}},
		{name: "passed, then failed", checks: ChecksFailing, superseded: []int64{11}, failingSignal: true,
			runs: func(h string) map[int64]fakegithub.WorkflowRun {
				return map[int64]fakegithub.WorkflowRun{
					100: wfRun(h, 7, 1, "2026-12-18T22:00:00Z", "success", 11),
					200: wfRun(h, 7, 2, "2026-12-19T01:00:00Z", "failure", 21)}
			}},
		{name: "failed, newer still running", checks: ChecksFailing, failingSignal: true,
			runs: func(h string) map[int64]fakegithub.WorkflowRun {
				return map[int64]fakegithub.WorkflowRun{
					100: wfRun(h, 7, 1, "2026-12-18T22:00:00Z", "failure", 11),
					200: wfRun(h, 7, 2, "2026-12-19T01:00:00Z", "", 21)}
			}},
		{name: "two workflows", checks: ChecksFailing, failingSignal: true,
			runs: func(h string) map[int64]fakegithub.WorkflowRun {
				return map[int64]fakegithub.WorkflowRun{
					100: wfRun(h, 7, 1, "2026-12-18T22:00:00Z", "failure", 11),
					200: wfRun(h, 8, 2, "2026-12-19T01:00:00Z", "success", 21)}
			}},
		{name: "runs listing refused", listing: 404, checks: ChecksPending,
			runs: func(h string) map[int64]fakegithub.WorkflowRun {
				return map[int64]fakegithub.WorkflowRun{
					100: wfRun(h, 7, 1, "2026-12-18T22:00:00Z", "cancelled", 11),
					200: wfRun(h, 7, 2, "2026-12-19T01:00:00Z", "success", 21)}
			}},
		{name: "runs listing forbidden", listing: 403, checks: ChecksFailing, failingSignal: true,
			runs: func(h string) map[int64]fakegithub.WorkflowRun {
				return map[int64]fakegithub.WorkflowRun{
					100: wfRun(h, 7, 1, "2026-12-18T22:00:00Z", "failure", 11),
					200: wfRun(h, 7, 2, "2026-12-19T01:00:00Z", "success", 21)}
			}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			target, gh, head := supersedeWorld(t)
			target.Set(func(s *fakegithub.Server) {
				s.WorkflowRuns, s.RunsListingStatus = tc.runs(head), tc.listing
			})
			st, err := gh.PullRequest(context.Background(), "acme/target", 1)
			if err != nil {
				t.Fatal(err)
			}
			if st.Checks != tc.checks {
				t.Errorf("checks = %s, want %s (%+v)", st.Checks, tc.checks, st.CheckList)
			}
			var superseded []int64
			for _, c := range st.CheckList {
				if c.Superseded {
					superseded = append(superseded, c.RunID)
					if c.Failed() || c.SupersededBy == 0 {
						t.Errorf("superseded check %+v failed or names no run", c)
					}
				}
			}
			if len(superseded) != len(tc.superseded) || len(superseded) > 0 && superseded[0] != tc.superseded[0] {
				t.Errorf("superseded %v, want %v", superseded, tc.superseded)
			}
			was := Status{PullRequestRef: PullRequestRef{State: StateOpen, HeadSHA: st.HeadSHA}, Checks: ChecksPending}
			sig := Classify(was, st, nil, nil)
			failing := sig != nil && sig.Kind == "actionable"
			if failing != tc.failingSignal {
				t.Errorf("failing-check signal %v, want %v (%+v)", failing, tc.failingSignal, sig)
			}
			if failing {
				for _, f := range sig.Feedback {
					for _, c := range f.Checks {
						if c.RunID == 11 && len(tc.superseded) > 0 {
							t.Errorf("superseded check 11 signalled as failing")
						}
					}
				}
			}
		})
	}
}

// One workflow run on the head, with any number of jobs, costs no runs
// listing: nothing there can supersede anything.
func TestOneWorkflowRunCostsNoRunsListing(t *testing.T) {
	target, gh, head := supersedeWorld(t)
	target.Set(func(s *fakegithub.Server) {
		s.WorkflowRuns = map[int64]fakegithub.WorkflowRun{100: wfRun(head, 7, 1, "2026-12-18T22:00:00Z", "success", 11, 12, 13)}
	})
	st, err := gh.PullRequest(context.Background(), "acme/target", 1)
	if err != nil {
		t.Fatal(err)
	}
	var listed int
	target.Set(func(s *fakegithub.Server) { listed = s.RunsListed })
	if st.Checks != ChecksPassing || listed != 0 {
		t.Fatalf("checks %s, runs listed %d times", st.Checks, listed)
	}
}

// A re-run is the same workflow run, attempt 2: its check runs replace
// the first attempt's on GitHub's side, and it supersedes nothing.
func TestAReRunSupersedesNothing(t *testing.T) {
	target, gh, head := supersedeWorld(t)
	rerun := wfRun(head, 7, 1, "2026-12-18T22:00:00Z", "success", 31)
	rerun.Attempt = 2
	target.Set(func(s *fakegithub.Server) {
		s.WorkflowRuns = map[int64]fakegithub.WorkflowRun{100: rerun, 200: wfRun(head, 8, 1, "2026-12-18T22:00:00Z", "success", 41)}
	})
	st, err := gh.PullRequest(context.Background(), "acme/target", 1)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range st.CheckList {
		if c.Superseded {
			t.Errorf("superseded %+v", c)
		}
	}
	if st.Checks != ChecksPassing {
		t.Fatalf("checks %s", st.Checks)
	}
}
