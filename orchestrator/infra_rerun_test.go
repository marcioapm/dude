package orchestrator_test

// A head's infrastructure rerun (ABS-42): once its ordinary rerun is spent,
// the conductor reruns its failed checks once more with no person, quoting
// the failed job's log line that shows the cause is outside the change. dude
// checks the line is in that job's log (read before the call's transaction),
// that InfraRerunWait passed since the head's last rerun, and that the head
// has not used it yet.

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/marciomartins/dude/orchestrator/internal/agenttools"
	"github.com/marciomartins/dude/orchestrator/internal/delivery"
	"github.com/marciomartins/dude/orchestrator/internal/fakegithub"
	"github.com/marciomartins/dude/orchestrator/internal/forge"
)

// mavenLine is the line of the incident's log (abs#6039, job 142656678631).
const mavenLine = "Could not GET 'https://repo.maven.apache.org/maven2/org/junit/junit-bom/5.10.0/junit-bom-5.10.0.pom'. Received status code 403 from server: Forbidden"

// mavenLog is a Gradle job's log failing on Maven Central before any test.
var mavenLog = strings.Repeat("Downloading dependencies\n", 300) + "> " + mavenLine + "\n" +
	strings.Repeat("BUILD FAILED in 41s\n", 3)

// infraAt is a conductor whose pull request's head had its ordinary rerun,
// which failed again the same way: the failed job is a GitHub Actions job
// (its id, failed) with mavenLog, and the head's rerun claim is ago old.
func infraAt(t *testing.T, w *world, task string, ago time.Duration) (failed int64) {
	t.Helper()
	downloads := httptest.NewServer(w.gh.LogDownloads())
	t.Cleanup(downloads.Close)
	w.must(task, "rerun_failed_checks", `{"pr":"1"}`)
	w.gh.SetChecks("run:failure")
	w.gh.Set(func(s *fakegithub.Server) {
		failed = s.CheckRunID
		s.CheckRuns = map[int64]fakegithub.CheckRun{failed: {App: forge.ActionsApp}}
	})
	w.gh.SetJobLog(failed, mavenLog, downloads.URL)
	w.sync()
	w.agoClaims(task, ago)
	return failed
}

// agoClaims dates the task's rerun claims ago in the past.
func (w *world) agoClaims(task string, ago time.Duration) {
	w.t.Helper()
	mustExec(w.t, w.owner, `UPDATE events SET occurred_at = now() - make_interval(secs => $2) WHERE task_id = $1
		AND event_type = 'pull_request.action' AND payload->>'claimed' = 'true'`, task, ago.Seconds())
}

func infraArgs(check int64, line string) string {
	return fmt.Sprintf(`{"pr":"1","infrastructure":{"checkId":%d,"line":%q}}`, check, line)
}

// infraClaims are the infrastructure field of the task's rerun claims, in order.
func (w *world) infraClaims(task string) []string {
	return w.ids(`SELECT COALESCE(payload->'infrastructure'->>'checkId', '') || '|' || COALESCE(payload->'infrastructure'->>'line', '')
		FROM events WHERE task_id = $1 AND event_type = 'pull_request.action' AND payload->>'claimed' = 'true' ORDER BY cursor`, task)
}

// asked are the GitHub requests made since from: rerun requests, and log reads.
func (w *world) asked(from int) (reruns, logs int) {
	for _, r := range w.gh.Requests()[from:] {
		switch {
		case strings.Contains(r, "rerun"):
			reruns++
		case strings.HasSuffix(r, "/logs"):
			logs++
		}
	}
	return reruns, logs
}

func infraHead(t *testing.T, w *world, task string) map[string]any {
	t.Helper()
	return obj(field(obj(field(w.limitsOf(task), "failedCheckReruns", "perHead", 0)), "infrastructureRerun"))
}

// The incident: the ordinary rerun failed the same way. 45 minutes on, the
// Maven line quoted from the failed job's log reruns it with no person; the
// claim and the recorded action carry the evidence. A third failure is a
// person's: a grant adds one more on top.
func TestAnInfrastructureRerunNeedsNoPerson(t *testing.T) {
	w, task, ana, _ := limitRequestAt(t)
	w.gh.SetChecks("run:failure")
	w.sync()
	failed := infraAt(t, w, task, 45*time.Minute)
	if h := infraHead(t, w, task); h["used"] != false || h["from"] != nil {
		t.Fatalf("limits before: %v", h)
	}
	w.refused(task, "rerun_failed_checks", `{"pr":"1"}`, "one infrastructure rerun left")
	// An unused infrastructure rerun is no rerun left for request_limit:
	// the conductor may have no evidence. It asks; the owner says No.
	q, _ := w.must(task, "request_limit", `{"limit":"rerun","pr":"1","reason":"Maven Central refuses."}`)["questionId"].(string)
	if status, body := w.pick(ana, q, 1); status != 200 {
		t.Fatalf("the owner's No: %d %v", status, body)
	}

	before := len(w.gh.Requests())
	out := w.must(task, "rerun_failed_checks", infraArgs(failed, "  "+mavenLine+" "))
	if reruns, logs := w.asked(before); reruns != 1 || logs != 1 {
		t.Errorf("GitHub asked for %d reruns and %d logs, want one each", reruns, logs)
	}
	want := fmt.Sprintf("%d|%s", failed, mavenLine)
	if got := w.infraClaims(task); !slices.Equal(got, []string{"|", want}) {
		t.Errorf("claims %q, want the second carrying %q", got, want)
	}
	if obj(out["infrastructure"])["line"] != mavenLine {
		t.Errorf("answered %v", out)
	}
	if n := w.count(`SELECT count(*) FROM events WHERE task_id = $1 AND event_type = 'agent.tool.dude'
		AND payload->>'tool' = 'rerun_failed_checks' AND payload->'result'->'infrastructure'->>'line' = $2`, task, mavenLine); n != 1 {
		t.Errorf("%d recorded results carry the line, want 1", n)
	}
	if h := infraHead(t, w, task); h["used"] != true {
		t.Errorf("limits after: %v", h)
	}
	head := obj(field(w.limitsOf(task), "failedCheckReruns", "perHead", 0))
	if num(head["reruns"]) != 1 || num(head["allowed"]) != 1 || head["used"] != true {
		t.Errorf("ordinary limits after infrastructure: %v", head)
	}

	// A third failure: no second infrastructure rerun on the head, even 45 minutes on.
	w.gh.SetChecks("run:failure")
	w.gh.Set(func(s *fakegithub.Server) {
		failed = s.CheckRunID
		s.CheckRuns[failed] = fakegithub.CheckRun{App: forge.ActionsApp}
	})
	w.sync()
	w.agoClaims(task, time.Hour)
	before = len(w.gh.Requests())
	w.refused(task, "rerun_failed_checks", infraArgs(failed, mavenLine), "its infrastructure rerun included")
	w.refused(task, "rerun_failed_checks", `{"pr":"1"}`, "its infrastructure rerun included")
	if reruns, logs := w.asked(before); reruns+logs != 0 {
		t.Errorf("GitHub asked for %d reruns and %d logs after the head's were used", reruns, logs)
	}
	// The person's grant adds one, as before.
	q, _ = w.must(task, "request_limit", `{"limit":"rerun","pr":"1","reason":"Maven Central refuses still."}`)["questionId"].(string)
	if status, body := w.pick(ana, q, 0); status != 200 {
		t.Fatalf("the owner's approval: %d %v", status, body)
	}
	head = obj(field(w.limitsOf(task), "failedCheckReruns", "perHead", 0))
	if num(head["reruns"]) != 1 || num(head["allowed"]) != 2 || head["used"] != false || obj(head["infrastructureRerun"])["used"] != true {
		t.Errorf("ordinary limits after owner grant: %v", head)
	}
	before = len(w.gh.Requests())
	w.must(task, "rerun_failed_checks", `{"pr":"1"}`)
	if reruns, logs := w.asked(before); reruns != 1 || logs != 0 {
		t.Errorf("owner grant sent %d reruns, %d log requests", reruns, logs)
	}
	if got := w.infraClaims(task); !slices.Equal(got, []string{"|", want, "|"}) {
		t.Errorf("claims after the grant %q", got)
	}
}

// The newest of two ordinary claims starts the 45-minute wait, including
// when the second ordinary rerun was granted by the owner.
func TestAnInfrastructureRerunWaitsFortyFiveMinutes(t *testing.T) {
	w, task, ana, _ := limitRequestAt(t)
	w.gh.SetChecks("run:failure")
	w.sync()
	infraAt(t, w, task, time.Hour)
	q, _ := w.must(task, "request_limit", `{"limit":"rerun","pr":"1","reason":"One more ordinary rerun."}`)["questionId"].(string)
	if status, body := w.pick(ana, q, 0); status != 200 {
		t.Fatalf("owner grant: %d %v", status, body)
	}
	w.must(task, "rerun_failed_checks", `{"pr":"1"}`)
	failed := infraAtFailedAgain(t, w, task)
	mustExec(t, w.owner, `UPDATE events SET occurred_at = now() - interval '5 minutes'
		WHERE id = (SELECT id FROM events WHERE task_id = $1 AND payload->>'claimed' = 'true' ORDER BY cursor DESC LIMIT 1)`, task)
	if got := w.infraClaims(task); !slices.Equal(got, []string{"|", "|"}) {
		t.Fatalf("ordinary claims: %q", got)
	}
	var last time.Time
	if err := w.owner.QueryRow(context.Background(), `SELECT max(occurred_at) FROM events WHERE task_id = $1
		AND payload->>'claimed' = 'true'`, task).Scan(&last); err != nil {
		t.Fatal(err)
	}
	from := last.UTC().Add(delivery.InfraRerunWait)
	if h := infraHead(t, w, task); h["used"] != false || h["from"] != from.Format(time.RFC3339) {
		t.Errorf("limits: %v, want from %s", h, from.Format(time.RFC3339))
	}
	// Said to the minute, the minute after when it falls within one.
	said := from.Truncate(time.Minute)
	if said.Before(from) {
		said = said.Add(time.Minute)
	}
	before := len(w.gh.Requests())
	w.refused(task, "rerun_failed_checks", infraArgs(failed, mavenLine), "from "+said.Format("15:04")+" UTC, 45 minutes after")
	if reruns, logs := w.asked(before); reruns+logs != 0 {
		t.Errorf("GitHub asked for %d reruns and %d logs", reruns, logs)
	}
	if got := w.infraClaims(task); len(got) != 2 {
		t.Errorf("claims %q", got)
	}
}

func TestInfrastructureEvidenceAbsentFromACappedLogIsRefused(t *testing.T) {
	w, task := rerunWorld(t)
	failed := infraAt(t, w, task, time.Hour)
	downloads := httptest.NewServer(w.gh.LogDownloads())
	t.Cleanup(downloads.Close)
	w.gh.SetJobLog(failed, strings.Repeat("dependency download still pending\n", (16<<20)/34+100), downloads.URL)
	before := len(w.gh.Requests())
	w.refused(task, "rerun_failed_checks", infraArgs(failed, mavenLine), "as far as it reads")
	if reruns, logs := w.asked(before); reruns != 0 || logs != 1 {
		t.Errorf("capped log sent %d reruns, %d log requests", reruns, logs)
	}
	if got := w.infraClaims(task); !slices.Equal(got, []string{"|"}) {
		t.Errorf("capped log claims: %q", got)
	}
	if h := infraHead(t, w, task); h["used"] != false {
		t.Errorf("capped log spent infrastructure: %v", h)
	}
}

func TestInfrastructureEvidenceLengthCountsTrimmedUnicodeCharacters(t *testing.T) {
	for _, n := range []int{11, 12, 200, 201} {
		t.Run(fmt.Sprint(n), func(t *testing.T) {
			w, task := rerunWorld(t)
			failed := infraAt(t, w, task, time.Hour)
			line := strings.Repeat("界", n)
			downloads := httptest.NewServer(w.gh.LogDownloads())
			t.Cleanup(downloads.Close)
			w.gh.SetJobLog(failed, line+"\n", downloads.URL)
			before := len(w.gh.Requests())
			if n == 11 || n == 201 {
				w.refused(task, "rerun_failed_checks", infraArgs(failed, " \t"+line+"\n "), "12 to 200 characters")
				if reruns, logs := w.asked(before); reruns != 0 || logs != 0 {
					t.Errorf("invalid length sent %d reruns, %d log requests", reruns, logs)
				}
				if got := w.infraClaims(task); !slices.Equal(got, []string{"|"}) {
					t.Errorf("invalid length claims: %q", got)
				}
				return
			}
			w.must(task, "rerun_failed_checks", infraArgs(failed, " \t"+line+"\n "))
			if reruns, logs := w.asked(before); reruns != 1 || logs != 1 {
				t.Errorf("boundary sent %d reruns, %d log requests", reruns, logs)
			}
			if got := w.infraClaims(task); !slices.Equal(got, []string{"|", fmt.Sprintf("%d|%s", failed, line)}) {
				t.Errorf("trimmed boundary claims: %q", got)
			}
		})
	}
}

// The evidence must be the failed job's own log line, as the log has it.
func TestInfrastructureEvidenceIsCheckedInTheFailedJobsLog(t *testing.T) {
	w, task := rerunWorld(t)
	failed := infraAt(t, w, task, time.Hour)
	// A passing job of the head, whose log has the line.
	passing := fakegithub.JobID(90)
	downloads := httptest.NewServer(w.gh.LogDownloads())
	t.Cleanup(downloads.Close)
	w.gh.Set(func(s *fakegithub.Server) { s.CheckRuns[passing] = fakegithub.CheckRun{App: forge.ActionsApp} })
	w.gh.SetJobLog(passing, "> "+mavenLine+"\nBUILD SUCCESSFUL\n", downloads.URL)
	w.gh.SetJobLog(failed, mavenLog, downloads.URL)
	mustExec(t, w.owner, `UPDATE pull_requests SET checks_json = checks_json || $2::jsonb WHERE task_id = $1`, task,
		fmt.Sprintf(`[{"name":"lint","runId":%d,"app":"github-actions","status":"completed","conclusion":"success"}]`, passing))
	before := len(w.gh.Requests())

	w.refused(task, "rerun_failed_checks", infraArgs(failed, "Received status code 404 from server"), "is not in check")
	w.refused(task, "rerun_failed_checks", infraArgs(failed, "received status code 403 from server"), "case-sensitive")
	w.refused(task, "rerun_failed_checks", infraArgs(failed, "BUILD .* in 41s"), "is not in check")
	w.refused(task, "rerun_failed_checks", infraArgs(passing, mavenLine), "is not a failed check of target#1's head")
	w.refused(task, "rerun_failed_checks", infraArgs(fakegithub.JobID(91), mavenLine), "is not a failed check")
	w.refused(task, "rerun_failed_checks", infraArgs(failed, "403 Forbid"), "12 to 200 characters")
	w.refused(task, "rerun_failed_checks", infraArgs(failed, strings.Repeat("x", 201)), "12 to 200 characters")
	// The line only the passing job's log has, named on the failed job.
	w.refused(task, "rerun_failed_checks", infraArgs(failed, "BUILD SUCCESSFUL"), "is not in check")
	// A log GitHub will not give.
	w.gh.SetJobLog(failed, "", downloads.URL)
	w.refused(task, "rerun_failed_checks", infraArgs(failed, mavenLine), "dude could not read the log of check")
	if reruns, _ := w.asked(before); reruns != 0 {
		t.Errorf("GitHub was asked for %d reruns", reruns)
	}
	if got := w.infraClaims(task); len(got) != 1 {
		t.Errorf("claims %q", got)
	}
	// Each refusal says the head's ordinary path still goes to a person.
	w.refused(task, "rerun_failed_checks", `{"pr":"1"}`, "request_limit")
}

// Evidence given while the head's ordinary rerun is left: the ordinary one
// is used, no log is read, and the infrastructure rerun stays for later. A
// new head starts again: its own ordinary rerun, and its own infrastructure one.
func TestEvidenceWithAnOrdinaryRerunLeftUsesTheOrdinaryOne(t *testing.T) {
	w, task := rerunWorld(t)
	before := len(w.gh.Requests())
	out := w.must(task, "rerun_failed_checks", infraArgs(fakegithub.DefaultCheckRunID, mavenLine))
	if reruns, logs := w.asked(before); reruns != 1 || logs != 0 {
		t.Errorf("GitHub asked for %d reruns and %d logs, want one rerun", reruns, logs)
	}
	if out["infrastructure"] != nil {
		t.Errorf("answered %v", out)
	}
	if got := w.infraClaims(task); !slices.Equal(got, []string{"|"}) {
		t.Errorf("claims %q", got)
	}
	failed := infraAtFailedAgain(t, w, task)
	w.agoClaims(task, time.Hour)
	w.must(task, "rerun_failed_checks", infraArgs(failed, mavenLine))
	if got := w.infraClaims(task); len(got) != 2 || got[1] != fmt.Sprintf("%d|%s", failed, mavenLine) {
		t.Errorf("claims %q", got)
	}

	// A new head: nothing of the last one's counts.
	w.gh.CommitOnTop(w.gh.Pull(1).Head, "Update branch")
	w.gh.SetChecks("run:failure")
	w.sync()
	head := obj(field(w.limitsOf(task), "failedCheckReruns", "perHead", 0))
	if head["reruns"] != float64(0) || obj(head["infrastructureRerun"])["used"] != false || obj(head["infrastructureRerun"])["from"] != nil {
		t.Fatalf("the new head's reruns: %v", head)
	}
	w.must(task, "rerun_failed_checks", `{"pr":"1"}`)
	failed = infraAtFailedAgain(t, w, task)
	w.refused(task, "rerun_failed_checks", infraArgs(failed, mavenLine), "45 minutes after")
}

// infraAtFailedAgain is CI failing again at the head, its job with mavenLog.
func infraAtFailedAgain(t *testing.T, w *world, task string) (failed int64) {
	t.Helper()
	downloads := httptest.NewServer(w.gh.LogDownloads())
	t.Cleanup(downloads.Close)
	w.gh.SetChecks("run:failure")
	w.gh.Set(func(s *fakegithub.Server) {
		failed = s.CheckRunID
		if s.CheckRuns == nil {
			s.CheckRuns = map[int64]fakegithub.CheckRun{}
		}
		s.CheckRuns[failed] = fakegithub.CheckRun{App: forge.ActionsApp}
	})
	w.gh.SetJobLog(failed, mavenLog, downloads.URL)
	w.sync()
	return failed
}

// GitHub refusing the infrastructure rerun outright releases its claim, as
// for an ordinary one: asked again, it runs, and is the head's.
func TestARefusedInfrastructureRerunIsNotSpent(t *testing.T) {
	w, task := rerunWorld(t)
	failed := infraAt(t, w, task, time.Hour)
	var status atomic.Int32
	status.Store(http.StatusConflict)
	asked := atomic.Int32{}
	w.gh.Set(func(s *fakegithub.Server) {
		s.Intercept = func(r *http.Request) int {
			if r.Method == "POST" && strings.HasSuffix(r.URL.Path, "/rerun-failed-jobs") {
				asked.Add(1)
				return int(status.Load())
			}
			return 0
		}
	})
	w.refused(task, "rerun_failed_checks", infraArgs(failed, mavenLine), "ask again once CI on this head has finished")
	if h := infraHead(t, w, task); h["used"] != false || h["from"] != nil {
		t.Errorf("limits after GitHub refused: %v", h)
	}
	status.Store(0)
	w.must(task, "rerun_failed_checks", infraArgs(failed, mavenLine))
	if n := asked.Load(); n != 2 {
		t.Errorf("GitHub was asked %d times, want 2", n)
	}
	if h := infraHead(t, w, task); h["used"] != true {
		t.Errorf("limits after: %v", h)
	}
}

func TestRefusedInfrastructureLogReadsSpendTheRunsRemainingReruns(t *testing.T) {
	w, task := rerunWorld(t)
	failed := infraAt(t, w, task, time.Hour)
	before := len(w.gh.Requests())
	// infraAt already spent one call on the ordinary rerun. Age tool events,
	// as the GitHub-read fixtures do, to avoid the independent minute bound.
	for spent := 2; spent <= 10; spent++ {
		mustExec(t, w.owner, `UPDATE events SET occurred_at = now() - interval '2 minutes' WHERE task_id = $1
			AND event_type IN ('agent.tool.dude', 'agent.tool.attempted')`, task)
		w.refused(task, "rerun_failed_checks", infraArgs(failed, "absent infrastructure evidence"), "is not in check")
		if n := w.count(`SELECT count(*) FROM events WHERE task_id = $1 AND event_type = 'agent.tool.attempted'
			AND payload->>'tool' = 'rerun_failed_checks'`, task); n != spent {
			t.Errorf("after %d spent calls, %d persisted attempts", spent, n)
		}
		run := obj(field(w.limitsOf(task), "failedCheckReruns", "thisRun"))
		if num(run["used"]) != spent || num(run["remaining"]) != 10-spent || num(run["limit"]) != 10 {
			t.Errorf("after %d spent calls, limits %v", spent, run)
		}
	}
	for range 2 {
		w.refused(task, "rerun_failed_checks", infraArgs(failed, "absent infrastructure evidence"), "limited to 10 calls")
	}
	if reruns, logs := w.asked(before); reruns != 0 || logs != 9 {
		t.Errorf("exhaustion sent %d reruns, %d log requests; want 0, 9", reruns, logs)
	}
	if got := w.infraClaims(task); !slices.Equal(got, []string{"|"}) {
		t.Errorf("refused evidence claims: %q", got)
	}
	if h := infraHead(t, w, task); h["used"] != false {
		t.Errorf("refused evidence spent infrastructure: %v", h)
	}
}

// State can change after evidence verification but before the Chat lock.
func TestInfrastructureRerunRechecksStateUnderTheLock(t *testing.T) {
	for _, race := range []string{"infrastructure used", "quoted check passed", "new ordinary claim", "ordinary allowance spent"} {
		t.Run(race, func(t *testing.T) {
			w, task := rerunWorld(t)
			failed := fakegithub.DefaultCheckRunID
			logs, claims := 0, 1
			want := "read the log"
			if race != "ordinary allowance spent" {
				failed = infraAt(t, w, task, time.Hour)
				logs, claims = 1, 2
			}
			spec := w.conductorSpecOf(task)
			tools := httptest.NewServer((&agenttools.Server{DB: w.app, Log: w.log, Forges: forge.Resolver{DB: w.app}, SyncPullRequest: w.prs.Sync,
				BeforeCall: func(tool string) {
					if tool != "rerun_failed_checks" {
						return
					}
					if race == "quoted check passed" {
						want, claims = "is not a failed check", 1
						mustExec(t, w.owner, `UPDATE pull_requests SET checks_json = $2::jsonb WHERE task_id = $1`, task,
							fmt.Sprintf(`[{"name":"quoted","runId":%d,"status":"completed","conclusion":"success"},{"name":"other","runId":%d,"status":"completed","conclusion":"failure"}]`, failed, failed+1))
						return
					}
					infra := "null"
					if race == "infrastructure used" {
						want = "its infrastructure rerun included"
						infra = fmt.Sprintf(`{"checkId":%d,"line":%q}`, failed, mavenLine)
					} else if race == "new ordinary claim" {
						want = "45 minutes after"
					}
					mustExec(t, w.owner, `INSERT INTO events (id, organization_id, project_id, task_id, run_id, event_type, actor_type, actor_id, source, payload)
						SELECT 'evt_concurrent_claim', organization_id, project_id, task_id, run_id, 'pull_request.action', actor_type, actor_id, source,
						jsonb_build_object('action', 'rerun_failed_checks', 'repo', 'target', 'number', 1, 'head',
						(SELECT head_sha FROM pull_requests WHERE task_id = $1 LIMIT 1), 'claimed', true) ||
						CASE WHEN $2::jsonb = 'null'::jsonb THEN '{}'::jsonb ELSE jsonb_build_object('infrastructure', $2::jsonb) END
						FROM events WHERE task_id = $1 ORDER BY cursor DESC LIMIT 1`, task, infra)
				}}).Handler())
			t.Cleanup(tools.Close)
			before := len(w.gh.Requests())
			status, body := w.callTool(tools.URL, spec, "rerun_failed_checks", infraArgs(failed, mavenLine))
			if status != 422 || !strings.Contains(body, want) {
				t.Errorf("race refusal: %d %s, want %q", status, body, want)
			}
			if reruns, gotLogs := w.asked(before); reruns != 0 || gotLogs != logs {
				t.Errorf("race sent %d reruns, %d log requests; want 0, %d", reruns, gotLogs, logs)
			}
			if got := w.infraClaims(task); len(got) != claims {
				t.Errorf("race left claims %q, want %d concurrent/prior claims only", got, claims)
			}
			head := obj(field(w.limitsOf(task), "failedCheckReruns", "perHead", 0))
			ordinary := claims
			if race == "infrastructure used" {
				ordinary--
			}
			if num(head["reruns"]) != ordinary || num(head["allowed"]) != 1 || obj(head["infrastructureRerun"])["used"] != (race == "infrastructure used") {
				t.Errorf("race limits: %v", head)
			}
		})
	}
}

// No GitHub request is made while the call's transaction (and the Chat
// lock it takes) is open: the log is read before it (BeforeCall runs after
// that read and before the transaction; AfterTransaction once it ends). A
// head that moved between the read and the transaction is refused.
func TestTheLogIsReadBeforeTheTransaction(t *testing.T) {
	w, task := rerunWorld(t)
	failed := infraAt(t, w, task, time.Hour)
	spec := w.conductorSpecOf(task)
	// Stop fixture output followers before inspecting all database sessions;
	// their unrelated ledger writes are not part of this tool call.
	w.syncer.Stop()
	for deadline := time.Now().Add(5 * time.Second); ; {
		if w.count(`SELECT count(*) FROM pg_stat_activity WHERE datname = current_database()
			AND pid <> pg_backend_pid() AND xact_start IS NOT NULL`) == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("fixture transactions did not drain")
		}
		time.Sleep(untilPoll)
	}
	var inspected atomic.Int32
	downloads := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		// The owner connection is this fixture database's inspection session.
		// Ignore it, but include idle-in-transaction and preparation sessions.
		if n := w.count(`SELECT count(*) FROM pg_stat_activity WHERE datname = current_database()
			AND pid <> pg_backend_pid() AND xact_start IS NOT NULL`); n != 0 {
			t.Errorf("log download with %d other transactions open in this fixture database: %v", n, w.ids(`SELECT state || ': ' || query FROM pg_stat_activity WHERE datname = current_database() AND pid <> pg_backend_pid() AND xact_start IS NOT NULL`))
		}
		inspected.Add(1)
		w.gh.LogDownloads().ServeHTTP(rw, r)
	}))
	t.Cleanup(downloads.Close)
	w.gh.SetJobLog(failed, mavenLog, downloads.URL)
	var inTx, moved atomic.Bool
	var during atomic.Int32
	var at atomic.Int64
	tools := httptest.NewServer((&agenttools.Server{DB: w.app, Log: w.log, Forges: forge.Resolver{DB: w.app}, SyncPullRequest: w.prs.Sync,
		BeforeCall: func(tool string) {
			if tool != "rerun_failed_checks" {
				return
			}
			if moved.Load() {
				mustExec(t, w.owner, `UPDATE pull_requests SET head_sha = repeat('f', 40) WHERE task_id = $1`, task)
			}
			at.Store(int64(len(w.gh.Requests())))
			inTx.Store(true)
		},
		AfterTransaction: func(_ context.Context, tool string) {
			if tool == "rerun_failed_checks" && inTx.Swap(false) {
				during.Add(int32(len(w.gh.Requests()) - int(at.Load())))
			}
		}}).Handler())
	t.Cleanup(tools.Close)
	call := func(args string) (int, string) { return w.callTool(tools.URL, spec, "rerun_failed_checks", args) }

	moved.Store(true)
	if status, body := call(infraArgs(failed, mavenLine)); status != 422 || !strings.Contains(body, "moved since dude read the log") {
		t.Errorf("a head moved after the read: %d %s", status, body)
	}
	moved.Store(false)
	mustExec(t, w.owner, `DELETE FROM events WHERE task_id = $1 AND payload->>'head' = repeat('f', 40)`, task)
	mustExec(t, w.owner, `UPDATE pull_requests SET head_sha = $2 WHERE task_id = $1`, task, w.gh.SHA(w.gh.Pull(1).Head))
	before := len(w.gh.Requests())
	if status, body := call(infraArgs(failed, mavenLine)); status != 200 {
		t.Fatalf("the infrastructure rerun: %d %s", status, body)
	}
	if reruns, logs := w.asked(before); reruns != 1 || logs != 1 {
		t.Errorf("GitHub asked for %d reruns and %d logs", reruns, logs)
	}
	if n := during.Load(); n != 0 {
		t.Errorf("%d GitHub requests while the call's transaction was open", n)
	}
	if n := inspected.Load(); n != 2 {
		t.Errorf("inspected %d log downloads, want both preparation reads", n)
	}
}
