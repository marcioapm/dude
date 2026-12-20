package forge

import (
	"context"
	"slices"
	"strconv"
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
// listing even when one of its checks is not passing (a cancelled job, so
// the all-green shortcut does not apply): nothing there can supersede
// anything.
func TestOneWorkflowRunCostsNoRunsListing(t *testing.T) {
	target, gh, head := supersedeWorld(t)
	target.Set(func(s *fakegithub.Server) {
		s.WorkflowRuns = map[int64]fakegithub.WorkflowRun{
			100: namedRun(head, 7, 1, "2026-12-18T22:00:00Z", job(11, "a", "success"), job(12, "b", "cancelled"))}
	})
	st, err := gh.PullRequest(context.Background(), "acme/target", 1)
	if err != nil {
		t.Fatal(err)
	}
	var listed int
	target.Set(func(s *fakegithub.Server) { listed = s.RunsListed })
	if listed != 0 {
		t.Fatalf("runs listed %d times, want 0 (checks %s)", listed, st.Checks)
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

// namedRun is a completed workflow run at head of workflow, numbered n,
// with one job per name: its id, and its conclusion.
func namedRun(head string, workflow, n int64, created string, jobs ...fakegithub.WorkflowJob) fakegithub.WorkflowRun {
	r := fakegithub.WorkflowRun{HeadSHA: head, WorkflowID: workflow, Number: n, CreatedAt: created,
		Status: "completed", Conclusion: "success", Event: "workflow_dispatch"}
	for _, j := range jobs {
		j.Status = "completed"
		r.Jobs = append(r.Jobs, j)
	}
	return r
}

func job(id int64, name, conclusion string) fakegithub.WorkflowJob {
	return fakegithub.WorkflowJob{ID: id, Name: name, Conclusion: conclusion}
}

// A failing check stops counting only once a newer completed run of its
// workflow gave its own verdict for it (a completed check of the same name
// with a verdict: a newer cancelled one is none); one with no verdict
// (cancelled, stale, action_required) stops counting once any newer run
// finished.
// A newer run whose checks are not in the list supersedes nothing, and a
// run is found by its check suite when its job link names no job.
func TestSupersededOnlyByANewerVerdict(t *testing.T) {
	const early, late = "2026-12-18T22:00:00Z", "2026-12-19T01:00:00Z"
	for _, tc := range []struct {
		name       string
		runs       func(head string) map[int64]fakegithub.WorkflowRun
		set        func(s *fakegithub.Server)
		checks     string
		superseded []int64
	}{
		{name: "a failure the newer run skipped", checks: ChecksFailing, superseded: []int64{11},
			runs: func(h string) map[int64]fakegithub.WorkflowRun {
				return map[int64]fakegithub.WorkflowRun{
					100: namedRun(h, 7, 10, early, job(11, "build", "success"), job(12, "e2e", "failure")),
					200: namedRun(h, 7, 11, late, job(21, "build", "success"))}
			}},
		{name: "a failure the newer run passed", checks: ChecksPassing, superseded: []int64{11},
			runs: func(h string) map[int64]fakegithub.WorkflowRun {
				return map[int64]fakegithub.WorkflowRun{
					100: namedRun(h, 7, 10, early, job(11, "e2e", "failure")),
					200: namedRun(h, 7, 11, late, job(21, "e2e", "success"))}
			}},
		{name: "cancelled, then passed (ABS-42)", checks: ChecksPassing, superseded: []int64{11, 12},
			runs: func(h string) map[int64]fakegithub.WorkflowRun {
				return map[int64]fakegithub.WorkflowRun{
					100: namedRun(h, 7, 10, early, job(11, "coverage", "cancelled"), job(12, "ui", "cancelled")),
					200: namedRun(h, 7, 11, late, job(21, "coverage", "success"), job(22, "ui", "success")),
					300: namedRun(h, 8, 1, early, job(31, "lint", "success"))}
			}},
		{name: "a failure, then a cancelled check of its name", checks: ChecksFailing, superseded: nil,
			runs: func(h string) map[int64]fakegithub.WorkflowRun {
				return map[int64]fakegithub.WorkflowRun{
					100: namedRun(h, 7, 10, early, job(11, "e2e", "failure")),
					200: namedRun(h, 7, 11, late, job(21, "e2e", "cancelled"))}
			}},
		{name: "a failure, a cancelled check of its name, a newer run of others", checks: ChecksFailing, superseded: []int64{21},
			runs: func(h string) map[int64]fakegithub.WorkflowRun {
				return map[int64]fakegithub.WorkflowRun{
					100: namedRun(h, 7, 10, early, job(11, "e2e", "failure")),
					200: namedRun(h, 7, 11, "2026-12-18T23:00:00Z", job(21, "e2e", "cancelled")),
					300: namedRun(h, 7, 12, late, job(31, "build", "success"))}
			}},
		{name: "stale, a newer run of other jobs", checks: ChecksPassing, superseded: []int64{11},
			runs: func(h string) map[int64]fakegithub.WorkflowRun {
				return map[int64]fakegithub.WorkflowRun{
					100: namedRun(h, 7, 10, early, job(11, "x", "stale")),
					200: namedRun(h, 7, 11, late, job(21, "y", "success"))}
			}},
		{name: "action_required, a newer run of other jobs", checks: ChecksPassing, superseded: []int64{11},
			runs: func(h string) map[int64]fakegithub.WorkflowRun {
				return map[int64]fakegithub.WorkflowRun{
					100: namedRun(h, 7, 10, early, job(11, "x", "action_required")),
					200: namedRun(h, 7, 11, late, job(21, "y", "success"))}
			}},
		{name: "cancelled, a newer run of other jobs", checks: ChecksPassing, superseded: []int64{11},
			runs: func(h string) map[int64]fakegithub.WorkflowRun {
				return map[int64]fakegithub.WorkflowRun{
					100: namedRun(h, 7, 10, early, job(11, "x", "cancelled")),
					200: namedRun(h, 7, 11, late, job(21, "y", "success"))}
			}},
		{name: "the newer run's checks not listed", checks: ChecksFailing,
			set: func(s *fakegithub.Server) { s.HideRunChecks = []int64{200} },
			runs: func(h string) map[int64]fakegithub.WorkflowRun {
				return map[int64]fakegithub.WorkflowRun{
					100: namedRun(h, 7, 10, early, job(11, "e2e", "failure"), job(12, "coverage", "cancelled")),
					200: namedRun(h, 7, 11, late, job(21, "e2e", "success"), job(22, "coverage", "success")),
					300: namedRun(h, 8, 1, early, job(31, "lint", "success"))}
			}},
		{name: "by check suite, no job link", checks: ChecksPassing, superseded: []int64{11},
			set: func(s *fakegithub.Server) { s.JobLinksWithoutJob = true },
			runs: func(h string) map[int64]fakegithub.WorkflowRun {
				return map[int64]fakegithub.WorkflowRun{
					100: namedRun(h, 7, 10, early, job(11, "coverage", "cancelled")),
					200: namedRun(h, 7, 11, late, job(21, "coverage", "success"))}
			}},
		{name: "run_number before created_at", checks: ChecksPassing, superseded: []int64{11},
			runs: func(h string) map[int64]fakegithub.WorkflowRun {
				return map[int64]fakegithub.WorkflowRun{
					100: namedRun(h, 7, 1, late, job(11, "coverage", "cancelled")),
					200: namedRun(h, 7, 2, early, job(21, "coverage", "success"))}
			}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			target, gh, head := supersedeWorld(t)
			target.Set(func(s *fakegithub.Server) {
				s.WorkflowRuns = tc.runs(head)
				if tc.set != nil {
					tc.set(s)
				}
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
				}
			}
			if !slices.Equal(superseded, tc.superseded) {
				t.Errorf("superseded %v, want %v", superseded, tc.superseded)
			}
		})
	}
}

// A head whose checks all pass costs no runs listing however many
// workflow runs it carries: superseding would change nothing.
func TestAnAllGreenHeadCostsNoRunsListing(t *testing.T) {
	target, gh, head := supersedeWorld(t)
	target.Set(func(s *fakegithub.Server) {
		s.WorkflowRuns = map[int64]fakegithub.WorkflowRun{
			100: wfRun(head, 7, 1, "2026-12-18T22:00:00Z", "success", 11, 12),
			200: wfRun(head, 7, 2, "2026-12-19T01:00:00Z", "success", 21),
			300: wfRun(head, 8, 1, "2026-12-19T01:00:00Z", "success", 31)}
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

// A runs listing that may pass (a 5xx, a rate limit) fails the sync, to
// be tried again, rather than reading as no superseding.
func TestATransientRunsListingFailsTheSync(t *testing.T) {
	for _, status := range []int{502, 429} {
		t.Run(strconv.Itoa(status), func(t *testing.T) {
			target, gh, head := supersedeWorld(t)
			target.Set(func(s *fakegithub.Server) {
				s.RunsListingStatus = status
				s.WorkflowRuns = map[int64]fakegithub.WorkflowRun{
					100: wfRun(head, 7, 1, "2026-12-18T22:00:00Z", "cancelled", 11),
					200: wfRun(head, 7, 2, "2026-12-19T01:00:00Z", "success", 21)}
			})
			_, err := gh.PullRequest(context.Background(), "acme/target", 1)
			if err == nil || !Transient(err) {
				t.Fatalf("err = %v, want a transient error", err)
			}
		})
	}
}
