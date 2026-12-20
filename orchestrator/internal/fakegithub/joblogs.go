package fakegithub

import (
	"cmp"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
)

// CheckRun is how GitHub reports one check run, when a test sets one.
type CheckRun struct {
	App                  string
	Title, Summary, Text string
	Annotations          []Annotation
}

type Annotation struct {
	Path, Level, Message string
	Line                 int
}

// ActionsJob is a GitHub Actions job that failed by its exit code, as the
// check run of its id reports it.
func ActionsJob() CheckRun {
	return CheckRun{App: "github-actions", Annotations: []Annotation{{Path: ".github", Line: 442, Level: "failure",
		Message: "Process completed with exit code 1."}}}
}

// NoisyActionsJob is an Actions job that failed by its exit code as GitHub
// reports most jobs now: a deprecation warning and a runner-label notice
// beside the exit code's failure (JERV-1, 2026-10-23).
func NoisyActionsJob() CheckRun {
	return CheckRun{App: "github-actions", Annotations: []Annotation{
		{Path: ".github", Line: 2, Level: "warning", Message: "Node.js 20 is deprecated. The following actions are running on Node.js 20 and may not work as expected: actions/checkout@v4."},
		{Path: ".github", Line: 243, Level: "failure", Message: "Process completed with exit code 1."},
		{Path: ".github", Line: 1, Level: "notice", Message: "The ubuntu-latest label will migrate to Ubuntu 26.04 in the coming weeks."},
	}}
}

// WorkflowRun is a GitHub Actions run as a test sets one: its jobs are
// check runs (by id, as CheckRuns and JobLogs name them).
type WorkflowRun struct {
	Name, Branch, Event, HeadSHA, Status, Conclusion string
	Jobs                                             []WorkflowJob
	// When it was created (RFC 3339), which orders a branch's runs.
	CreatedAt string
	// The attempt: 0 reads as 1; a re-run is the same id, attempt n+1.
	Attempt int
	// Its workflow's file name (nightly.yml) and id, which
	// /actions/workflows/{workflow}/runs lists it by.
	Workflow   string
	WorkflowID int64
	// Its run number, counting up per workflow; 0 lists none.
	Number int64
}

// WorkflowJob is one job of a WorkflowRun; FailedSteps' steps failed, the
// others succeeded.
type WorkflowJob struct {
	ID                       int64
	Name, Status, Conclusion string
	Steps, FailedSteps       []string
}

// SetWorkflowRun gives run id to the repository.
func (s *Server) SetWorkflowRun(id int64, run WorkflowRun) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.WorkflowRuns == nil {
		s.WorkflowRuns = map[int64]WorkflowRun{}
	}
	s.WorkflowRuns[id] = run
}

func (s *Server) workflowRun(w http.ResponseWriter, r *http.Request) {
	id, _ := strconv.ParseInt(r.PathValue("id"), 10, 64)
	s.mu.Lock()
	run, ok := s.WorkflowRuns[id]
	s.mu.Unlock()
	if !ok {
		fail(w, 404, "Not Found")
		return
	}
	write(w, 200, s.runJSON(id, run))
}

func (s *Server) runJSON(id int64, run WorkflowRun) map[string]any {
	var conclusion any
	if run.Conclusion != "" {
		conclusion = run.Conclusion
	}
	return map[string]any{"id": id, "name": run.Name, "head_branch": run.Branch, "head_sha": run.HeadSHA,
		"event": run.Event, "status": run.Status, "conclusion": conclusion, "created_at": run.CreatedAt,
		"run_attempt": max(run.Attempt, 1), "html_url": fmt.Sprintf("https://github.com/%s/actions/runs/%d", s.Slug, id),
		"workflow_id": run.WorkflowID, "run_number": run.Number, "check_suite_id": checkSuiteOf(id)}
}

// workflowRuns lists the repository's runs as GitHub does: newest first
// (by CreatedAt, then id), of one branch when branch is given, of one
// event when event is, of one workflow (file name or id) under
// /actions/workflows/{workflow}/runs, a page of per_page.
func (s *Server) workflowRuns(w http.ResponseWriter, r *http.Request) {
	branch, event, workflow := r.URL.Query().Get("branch"), r.URL.Query().Get("event"), r.PathValue("workflow")
	sha := r.URL.Query().Get("head_sha")
	type listed struct {
		id  int64
		run WorkflowRun
	}
	var all []listed
	s.mu.Lock()
	s.RunsListed++
	if status := s.RunsListingStatus; status != 0 {
		s.mu.Unlock()
		fail(w, status, http.StatusText(status))
		return
	}
	for id, run := range s.WorkflowRuns {
		if (branch == "" || run.Branch == branch) && (event == "" || run.Event == event) && (sha == "" || run.HeadSHA == sha) &&
			(workflow == "" || run.Workflow == workflow || strconv.FormatInt(run.WorkflowID, 10) == workflow) {
			all = append(all, listed{id, run})
		}
	}
	s.mu.Unlock()
	slices.SortFunc(all, func(a, b listed) int {
		return cmp.Or(strings.Compare(b.run.CreatedAt, a.run.CreatedAt), cmp.Compare(b.id, a.id))
	})
	runs := []any{}
	for _, l := range page(r, all) {
		runs = append(runs, s.runJSON(l.id, l.run))
	}
	write(w, 200, map[string]any{"total_count": len(all), "workflow_runs": runs})
}

// workflowRunJobs answers a run's jobs; GitHub's filter=latest is the only
// attempt the fake keeps.
func (s *Server) workflowRunJobs(w http.ResponseWriter, r *http.Request) {
	id, _ := strconv.ParseInt(r.PathValue("id"), 10, 64)
	s.mu.Lock()
	run, ok := s.WorkflowRuns[id]
	s.mu.Unlock()
	if !ok {
		fail(w, 404, "Not Found")
		return
	}
	jobs := []any{}
	for _, j := range run.Jobs {
		steps := []any{}
		for i, name := range slices.Concat(j.Steps, j.FailedSteps) {
			conclusion := "success"
			if slices.Contains(j.FailedSteps, name) {
				conclusion = "failure"
			}
			steps = append(steps, map[string]any{"name": name, "number": i + 1, "status": "completed", "conclusion": conclusion})
		}
		jobs = append(jobs, map[string]any{"id": j.ID, "run_id": id, "name": j.Name, "status": j.Status, "conclusion": j.Conclusion,
			"html_url": fmt.Sprintf("https://github.com/%s/actions/runs/%d/job/%d", s.Slug, id, j.ID), "steps": steps})
	}
	write(w, 200, map[string]any{"total_count": len(jobs), "jobs": jobs})
}

// SetJobLog gives job id a log, served from downloads (LogDownloads' URL);
// "" takes the log away, as GitHub does once it expires (410).
func (s *Server) SetJobLog(id int64, log, downloads string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.JobLogs == nil {
		s.JobLogs = map[int64]string{}
	}
	s.JobLogs[id], s.LogHost = log, downloads
}

// DownloadAuthorization is the Authorization header of each log download,
// "" for none, in order.
func (s *Server) DownloadAuthorization() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.downloadAuth)
}

func (s *Server) checkRun(w http.ResponseWriter, r *http.Request) {
	id, _ := strconv.ParseInt(r.PathValue("id"), 10, 64)
	s.mu.Lock()
	run, ok := s.CheckRuns[id]
	status := s.CheckRunStatus
	s.mu.Unlock()
	if status != 0 {
		fail(w, status, http.StatusText(status))
		return
	}
	if !ok {
		write(w, 200, map[string]any{"output": map[string]string{"title": "1 test failed",
			"summary": "TestGreeting: expected hello, got hi", "text": ""}})
		return
	}
	out := map[string]any{"id": id, "app": map[string]string{"slug": run.App}, "output": nil}
	if run.Title != "" || run.Summary != "" || run.Text != "" {
		out["output"] = map[string]string{"title": run.Title, "summary": run.Summary, "text": run.Text}
	}
	write(w, 200, out)
}

func (s *Server) checkRunAnnotations(w http.ResponseWriter, r *http.Request) {
	id, _ := strconv.ParseInt(r.PathValue("id"), 10, 64)
	s.mu.Lock()
	run, ok := s.CheckRuns[id]
	s.mu.Unlock()
	if !ok {
		write(w, 200, []any{map[string]any{"path": "greet.go", "start_line": 12, "annotation_level": "failure",
			"message": "expected hello"}})
		return
	}
	out := []any{}
	for _, a := range run.Annotations {
		out = append(out, map[string]any{"path": a.Path, "start_line": a.Line, "annotation_level": a.Level, "message": a.Message})
	}
	write(w, 200, out)
}

// jobLogs answers as GitHub does: 302 to the download host, 410 for a job
// whose log is gone, 404 for no such job, or LogStatus when set.
func (s *Server) jobLogs(w http.ResponseWriter, r *http.Request) {
	id, _ := strconv.ParseInt(r.PathValue("id"), 10, 64)
	s.mu.Lock()
	log, ok := s.JobLogs[id]
	host, status, message, sig := s.LogHost, s.LogStatus, s.LogMessage, cmp.Or(s.LogSignature, "short-lived")
	s.mu.Unlock()
	switch {
	case status != 0:
		fail(w, status, cmp.Or(message, http.StatusText(status)))
	case !ok:
		fail(w, 404, "Not Found")
	case log == "":
		fail(w, 410, "Logs have expired")
	default:
		w.Header().Set("Location", fmt.Sprintf("%s/%s/jobs/%d/log?sig=%s", host, s.Slug, id, url.QueryEscape(sig)))
		w.WriteHeader(http.StatusFound)
	}
}

// LogDownloads is the host job logs download from, as GitHub's blob
// storage: it records the Authorization each download carried.
func (s *Server) LogDownloads() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		s.downloadAuth = append(s.downloadAuth, r.Header.Get("Authorization"))
		var log string
		rest, ok := strings.CutPrefix(r.URL.Path, "/"+s.Slug+"/jobs/")
		if id, err := strconv.ParseInt(strings.TrimSuffix(rest, "/log"), 10, 64); ok && err == nil {
			log = s.JobLogs[id]
		}
		s.mu.Unlock()
		if log == "" || r.URL.Query().Get("sig") == "" {
			http.Error(w, "AuthenticationFailed", http.StatusForbidden)
			return
		}
		w.Header().Set("Content-Type", "text/plain")
		_, _ = w.Write([]byte(log))
	})
}
