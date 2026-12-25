package orchestrator_test

// request_review against a GitHub that takes a request for a reviewer
// already asked and tells them nothing.

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/marciomartins/dude/orchestrator/internal/agenttools"
	"github.com/marciomartins/dude/orchestrator/internal/fakegithub"
	"github.com/marciomartins/dude/orchestrator/internal/forge"
	"github.com/marciomartins/dude/orchestrator/internal/lux"
)

// requesting is a conducted task under review, with pending asked for a
// review of its pull request already.
func requesting(t *testing.T, pending ...string) (*world, string) {
	t.Helper()
	w := conducting(t)
	task := w.reviewing()
	if status, out := w.chat(task, "Look after the pull request for me."); status >= 300 {
		t.Fatalf("chat: %d %v", status, out)
	}
	for _, l := range pending {
		w.gh.RequestReview(1, l)
	}
	return w, task
}

// notified is whom GitHub sent a review_requested event, in order.
func (w *world) notified() []string {
	var out []string
	w.gh.Set(func(s *fakegithub.Server) {
		for _, e := range s.ReviewRequestedEvents {
			out = append(out, e.Reviewer)
		}
	})
	return out
}

// lastReviewAction is the task's newest recorded request_review.
func (w *world) lastReviewAction(task, path string) string {
	w.t.Helper()
	return w.str(`SELECT COALESCE((payload #> string_to_array($2, ','))::text, '') FROM events WHERE task_id = $1
		AND event_type = 'pull_request.action' AND payload->>'action' = 'request_review' ORDER BY cursor DESC LIMIT 1`, task, path)
}

func alreadyAsked(out map[string]any) (logins []string, timed int) {
	list, _ := out["alreadyAsked"].([]any)
	for _, a := range list {
		m, _ := a.(map[string]any)
		logins = append(logins, fmt.Sprint(m["login"]))
		if at, _ := m["askedAt"].(string); at != "" {
			timed++
		}
	}
	return logins, timed
}

func TestRequestReviewAsksANewReviewer(t *testing.T) {
	w, task := requesting(t)
	out := w.must(task, "request_review", `{"pr":"1","logins":["ana"]}`)
	if got, _ := alreadyAsked(out); !slices.Equal(strs(out["logins"]), []string{"ana"}) || len(got) != 0 {
		t.Errorf("answered %v", out)
	}
	if got := w.notified(); !slices.Equal(got, []string{"ana"}) {
		t.Errorf("GitHub told %v", got)
	}
}

// Asked already, whatever the case it is named in: said so, with when, and
// GitHub is asked nothing.
func TestRequestReviewSaysWhoWasAlreadyAsked(t *testing.T) {
	w, task := requesting(t, "Ana", "acme/platform")
	out := w.must(task, "request_review", `{"pr":"1","logins":["aNA","ana","Acme/Platform"]}`)
	if got, timed := alreadyAsked(out); len(strs(out["logins"])) != 0 || !slices.Equal(got, []string{"Ana", "acme/platform"}) || timed != 2 {
		t.Errorf("answered %v, want Ana and acme/platform already asked, with when", out)
	}
	if note, _ := out["note"].(string); !strings.Contains(note, "does not notify") {
		t.Errorf("the note says %q", note)
	}
	if reqs := w.reviewRequests(); len(reqs) != 0 {
		t.Errorf("GitHub was asked %v", reqs)
	}
	if got := w.lastReviewAction(task, "alreadyAsked,0,login"); got != `"Ana"` {
		t.Errorf("recorded already asked %s", got)
	}
}

// One call naming everyone: each is reported as what happened to them.
func TestRequestReviewSortsAMixedList(t *testing.T) {
	w, task := requesting(t, "ana")
	w.gh.Set(func(s *fakegithub.Server) {
		s.Permissions["stranger"], s.Permissions["acme/ghosts"] = "none", "none"
	})
	out := w.must(task, "request_review", `{"pr":"1","logins":["ana","bo","stranger","acme/platform","acme/ghosts","other/platform"]}`)
	already, _ := alreadyAsked(out)
	if !slices.Equal(strs(out["logins"]), []string{"bo", "acme/platform"}) || !slices.Equal(already, []string{"ana"}) ||
		!slices.Equal(strs(out["refused"]), []string{"stranger", "other/platform", "acme/ghosts"}) {
		t.Errorf("answered %v", out)
	}
	if got := w.notified(); !slices.Equal(got, []string{"ana", "bo", "acme/platform"}) {
		t.Errorf("GitHub told %v", got)
	}
}

// Who is asked already cannot be read: refused, and nobody is asked.
func TestRequestReviewAsksNobodyWhenPendingCannotBeRead(t *testing.T) {
	w, task := requesting(t)
	var down atomic.Bool
	down.Store(true)
	w.gh.Set(func(s *fakegithub.Server) {
		s.Intercept = func(r *http.Request) int {
			if down.Load() && r.Method == "GET" && strings.HasSuffix(r.URL.Path, "/pulls/1") {
				return 502
			}
			return 0
		}
	})
	w.refused(task, "request_review", `{"pr":"1","logins":["ana"]}`, "nobody was asked")
	if reqs := w.reviewRequests(); len(reqs) != 0 {
		t.Errorf("GitHub was asked %v", reqs)
	}
	down.Store(false)
}

// removals is every review request the fake GitHub was asked to take back.
func (w *world) removals() []fakegithub.ReviewRequest {
	var out []fakegithub.ReviewRequest
	w.gh.Set(func(s *fakegithub.Server) { out = slices.Clone(s.ReviewRemovals) })
	return out
}

// Asked again: the pending requests are taken back in one call and made
// again in one, which GitHub tells the reviewers of. A new reviewer named
// with them is asked as ever.
func TestRequestReviewAsksAgain(t *testing.T) {
	w, task := requesting(t, "Ana", "acme/platform")
	out := w.must(task, "request_review", `{"pr":"1","logins":["ana","acme/platform"],"again":true}`)
	already, _ := alreadyAsked(out)
	if want := []string{"Ana", "acme/platform"}; !slices.Equal(strs(out["logins"]), want) || !slices.Equal(strs(out["askedAgain"]), want) || len(already) != 0 {
		t.Errorf("answered %v", out)
	}
	if del, post := w.removals(), w.reviewRequests(); len(del) != 1 || len(post) != 1 ||
		!slices.Equal(del[0].Logins, []string{"Ana"}) || !slices.Equal(del[0].Teams, []string{"platform"}) {
		t.Errorf("GitHub was asked to remove %v, then request %v", del, post)
	}
	if got := w.notified(); !slices.Equal(got, []string{"Ana", "acme/platform", "Ana", "acme/platform"}) {
		t.Errorf("GitHub told %v", got)
	}
	out = w.must(task, "request_review", `{"pr":"1","logins":["bo"],"again":true}`)
	if !slices.Equal(strs(out["logins"]), []string{"bo"}) || out["askedAgain"] != nil || len(w.removals()) != 1 {
		t.Errorf("a new reviewer, with again: %v", out)
	}
}

// One who may no longer review could not be asked again once withdrawn:
// their request is left alone.
func TestRequestReviewAgainLeavesARequestItCouldNotMakeAgain(t *testing.T) {
	w, task := requesting(t, "ana")
	w.gh.Set(func(s *fakegithub.Server) { s.Permissions["ana"] = "none" })
	w.refused(task, "request_review", `{"pr":"1","logins":["ana"],"again":true}`, "not collaborators")
	if n := len(w.removals()); n != 0 {
		t.Errorf("%d requests taken back", n)
	}
}

// failingReviews makes GitHub answer 502 to the first last calls of method on
// requested_reviewers, doing nothing; how many it got.
func (w *world) failingReviews(method string, last int64) *atomic.Int64 {
	var n atomic.Int64
	w.gh.Set(func(s *fakegithub.Server) {
		s.Intercept = func(r *http.Request) int {
			if r.Method == method && strings.HasSuffix(r.URL.Path, "/requested_reviewers") && n.Add(1) <= last {
				return 502
			}
			return 0
		}
	})
	return &n
}

// The request is taken back and GitHub fails the new one: tried once more.
func TestRequestReviewAgainRetriesTheAddOnce(t *testing.T) {
	w, task := requesting(t, "ana")
	posts := w.failingReviews("POST", 1)
	out := w.must(task, "request_review", `{"pr":"1","logins":["ana"],"again":true}`)
	if len(w.removals()) != 1 || out["error"] != nil {
		t.Errorf("%d removals, answered %v", len(w.removals()), out)
	}
	if !slices.Equal(strs(out["askedAgain"]), []string{"ana"}) || posts.Load() != 2 {
		t.Errorf("answered %v after %d requests", out, posts.Load())
	}
	if got := w.notified(); !slices.Equal(got, []string{"ana", "ana"}) {
		t.Errorf("GitHub told %v", got)
	}
}

// Failed twice: refused, saying she is no longer requested, and recorded
// so, with whom the call did ask.
func TestRequestReviewAgainSaysWhoIsNoLongerRequested(t *testing.T) {
	w, task := requesting(t, "ana")
	var posts atomic.Int64
	w.gh.Set(func(s *fakegithub.Server) {
		s.Intercept = func(r *http.Request) int {
			// bo's request goes through; both of ana's fail.
			if r.Method == "POST" && strings.HasSuffix(r.URL.Path, "/requested_reviewers") && posts.Add(1) > 1 {
				return 502
			}
			return 0
		}
	})
	w.refused(task, "request_review", `{"pr":"1","logins":["ana","bo"],"again":true}`, "ana is no longer requested")
	if n := posts.Load(); n != 3 {
		t.Errorf("%d requests, want bo's and ana's two", n)
	}
	if got := w.gh.Pull(1).Requested; !slices.Equal(got, []string{"bo"}) {
		t.Fatalf("requested on GitHub: %v", got)
	}
	if gone, asked := w.lastReviewAction(task, "noLongerRequested"), w.lastReviewAction(task, "logins"); gone != `["ana"]` || asked != `["bo"]` {
		t.Errorf("recorded no longer requested %s, asked %s", gone, asked)
	}
}

// GitHub fails to take the request back: it stands, so she is already
// asked, and no new request is made.
func TestRequestReviewAgainWhenTheRequestCannotBeTakenBack(t *testing.T) {
	w, task := requesting(t, "ana")
	w.failingReviews("DELETE", 1)
	out := w.must(task, "request_review", `{"pr":"1","logins":["ana"],"again":true}`)
	if already, _ := alreadyAsked(out); !slices.Equal(already, []string{"ana"}) || len(strs(out["logins"])) != 0 || out["error"] == nil {
		t.Errorf("answered %v", out)
	}
	if reqs := w.reviewRequests(); len(reqs) != 0 {
		t.Errorf("GitHub was asked %v", reqs)
	}
}

// GitHub fails the withdrawal, then cannot be read: dude cannot tell
// whether she is still requested, and says so.
func TestRequestReviewAgainSaysWhenItCannotTell(t *testing.T) {
	w, task := requesting(t, "ana")
	var gone atomic.Bool
	w.gh.Set(func(s *fakegithub.Server) {
		s.Intercept = func(r *http.Request) int {
			if r.Method == "DELETE" {
				gone.Store(true)
			}
			if gone.Load() {
				return 502
			}
			return 0
		}
	})
	w.refused(task, "request_review", `{"pr":"1","logins":["ana"],"again":true}`, "cannot tell whether ana is still requested")
	if got := w.lastReviewAction(task, "requestUnknown"); got != `["ana"]` {
		t.Errorf("recorded unknown %s", got)
	}
}

// answering has f answer GitHub's requested_reviewers calls: method, and
// which of that method's calls it is, from 1. 0 answers as usual.
func (w *world) answering(f func(method string, n int64) int) {
	var deletes, posts atomic.Int64
	w.gh.Set(func(s *fakegithub.Server) {
		s.Intercept = func(r *http.Request) int {
			if !strings.HasSuffix(r.URL.Path, "/requested_reviewers") {
				return 0
			}
			if r.Method == "DELETE" {
				return f(r.Method, deletes.Add(1))
			}
			return f(r.Method, posts.Add(1))
		}
	})
}

// takenBack removes login's pending request on GitHub.
func (w *world) takenBack(login string) {
	p := w.gh.Pull(1)
	w.gh.Set(func(*fakegithub.Server) {
		p.Requested = slices.DeleteFunc(p.Requested, func(l string) bool { return l == login })
	})
}

// reviewRefusal is what the conductor's refused call was told.
func (w *world) reviewRefusal(task, args string) string {
	w.t.Helper()
	status, out := w.as(task, "request_review", args)
	if status != 422 {
		w.t.Fatalf("%s: %d %v, want refused", args, status, out)
	}
	msg, _ := out["error"].(string)
	return msg
}

func says(t *testing.T, msg string, want ...string) {
	t.Helper()
	for _, s := range want {
		if !strings.Contains(msg, s) {
			t.Errorf("refused with %q, want it to say %q", msg, s)
		}
	}
}

// GitHub fails the new reviewer's request (anything but a 422): the
// pending one is not taken back in the same call.
func TestRequestReviewAgainTakesNothingBackWhileGitHubFails(t *testing.T) {
	for _, status := range []int{502, 429, 403} {
		t.Run(fmt.Sprint(status), func(t *testing.T) {
			w, task := requesting(t, "ana")
			w.answering(func(method string, _ int64) int {
				if method == "POST" {
					return status
				}
				return 0
			})
			out := w.must(task, "request_review", `{"pr":"1","logins":["ana","bo"],"again":true}`)
			if already, _ := alreadyAsked(out); !slices.Equal(already, []string{"ana"}) || !slices.Equal(strs(out["refused"]), []string{"bo"}) || out["error"] == nil {
				t.Errorf("answered %v", out)
			}
			if got := w.gh.Pull(1).Requested; len(w.removals()) != 0 || !slices.Equal(got, []string{"ana"}) {
				t.Errorf("%d removals, requested on GitHub: %v", len(w.removals()), got)
			}
		})
	}
}

// Every login of a call that lost one is accounted for, in what the agent
// is told and in the event: asked, refused, and still pending.
func TestRequestReviewAgainRefusalNamesEveryLogin(t *testing.T) {
	for _, unread := range []bool{false, true} {
		t.Run(fmt.Sprintf("unread=%v", unread), func(t *testing.T) {
			w, task := requesting(t, "ana", "cy")
			w.gh.Set(func(s *fakegithub.Server) { s.Permissions["stranger"] = "none" })
			var down atomic.Bool
			w.answering(func(method string, n int64) int {
				switch {
				case method == "DELETE":
					w.takenBack("ana")
					return 502
				case n > 1: // bo's request goes through; ana's fail.
					down.Store(unread)
					return 502
				}
				return 0
			})
			w.unreadable(&down)
			msg := w.reviewRefusal(task, `{"pr":"1","logins":["ana","bo","cy","stranger"],"again":true}`)
			key, lost := "noLongerRequested", "ana is no longer requested"
			if unread {
				key, lost = "requestUnknown", "cannot tell whether ana is still requested"
			}
			says(t, msg, lost, "Refused, not asked: stranger", "still pending: cy")
			for path, want := range map[string]string{key: `["ana"]`, "logins": `["bo"]`, "refused": `["stranger"]`, "alreadyAsked,0,login": `"cy"`} {
				if got := w.lastReviewAction(task, path); got != want {
					t.Errorf("recorded %s %s, want %s", path, got, want)
				}
			}
		})
	}
}

// unreadable has GitHub fail to answer for the pull request while down.
func (w *world) unreadable(down *atomic.Bool) {
	w.gh.Set(func(s *fakegithub.Server) {
		before := s.Intercept
		s.Intercept = func(r *http.Request) int {
			if down.Load() && r.Method == "GET" && strings.HasSuffix(r.URL.Path, "/pulls/1") {
				return 502
			}
			return before(r)
		}
	})
}

// The new requests fail and GitHub cannot be read after: one of them may
// have been made, so nobody is said to be no longer requested.
func TestRequestReviewAgainCannotTellAfterTheAddFails(t *testing.T) {
	w, task := requesting(t, "ana")
	var down atomic.Bool
	w.answering(func(method string, _ int64) int {
		if method == "POST" {
			down.Store(true)
			return 502
		}
		return 0
	})
	w.unreadable(&down)
	msg := w.reviewRefusal(task, `{"pr":"1","logins":["ana"],"again":true}`)
	says(t, msg, "cannot tell whether ana is still requested")
	if strings.Contains(msg, "no longer requested") {
		t.Errorf("refused with %q", msg)
	}
	if unknown, gone := w.lastReviewAction(task, "requestUnknown"), w.lastReviewAction(task, "noLongerRequested"); unknown != `["ana"]` || gone != "" {
		t.Errorf("recorded unknown %s, no longer requested %s", unknown, gone)
	}
}

// GitHub refuses the new request (a team that may no longer review): asked
// once, and the agent is not told to call again.
func TestRequestReviewAgainRefusedIsNotWorthRepeating(t *testing.T) {
	w, task := requesting(t, "acme/ghosts")
	w.gh.Set(func(s *fakegithub.Server) { s.Permissions["acme/ghosts"] = "none" })
	msg := w.reviewRefusal(task, `{"pr":"1","logins":["acme/ghosts"],"again":true}`)
	says(t, msg, "acme/ghosts is no longer requested", "will not take a new one", "Do not call request_review for them again")
	if n := len(w.reviewRequests()); n != 1 {
		t.Errorf("%d requests, want 1", n)
	}
}

// GitHub fails the new request, not refusing it: the whole list is
// repeated, once, and not split.
func TestRequestReviewAgainRepeatsTheWholeListOnce(t *testing.T) {
	w, task := requesting(t, "ana", "bo", "cy")
	posts := w.failingReviews("POST", 99)
	w.refused(task, "request_review", `{"pr":"1","logins":["ana","bo","cy"],"again":true}`, "ana, bo, cy is no longer requested")
	if n := posts.Load(); n != 2 {
		t.Errorf("%d requests, want 2", n)
	}
}

// One of two GitHub refuses at the new request: the other is asked, and
// the refusal says so.
func TestRequestReviewAgainOneRefusedCostsOnlyThatOne(t *testing.T) {
	w, task := requesting(t, "acme/ghosts", "ana")
	w.gh.Set(func(s *fakegithub.Server) { s.Permissions["acme/ghosts"] = "none" })
	msg := w.reviewRefusal(task, `{"pr":"1","logins":["acme/ghosts","ana"],"again":true}`)
	says(t, msg, "acme/ghosts is no longer requested")
	if got := w.gh.Pull(1).Requested; !slices.Equal(got, []string{"ana"}) {
		t.Errorf("requested on GitHub: %v", got)
	}
	if again, gone := w.lastReviewAction(task, "askedAgain"), w.lastReviewAction(task, "noLongerRequested"); again != `["ana"]` || gone != `["acme/ghosts"]` {
		t.Errorf("recorded asked again %s, no longer requested %s", again, gone)
	}
}

// Whom the call did ask is named in a refusal over another.
func TestRequestReviewAgainRefusalNamesWhoWasAsked(t *testing.T) {
	w, task := requesting(t, "ana")
	w.answering(func(method string, n int64) int {
		if method == "POST" && n > 1 {
			return 502
		}
		return 0
	})
	says(t, w.reviewRefusal(task, `{"pr":"1","logins":["ana","bo"],"again":true}`), "ana is no longer requested", "Asked in this call: bo")
}

// GitHub makes the request and still answers 502, twice: the reviewer is
// pending, so they were asked.
func TestRequestReviewAgainMadeThoughGitHubAnswered502(t *testing.T) {
	w, task := requesting(t, "ana")
	var posts atomic.Int64
	w.gh.Set(func(s *fakegithub.Server) {
		s.FailAfter = func(r *http.Request) int {
			if r.Method == "POST" && strings.HasSuffix(r.URL.Path, "/requested_reviewers") {
				posts.Add(1)
				return 502
			}
			return 0
		}
	})
	out := w.must(task, "request_review", `{"pr":"1","logins":["ana"],"again":true}`)
	if !slices.Equal(strs(out["askedAgain"]), []string{"ana"}) || out["error"] != nil || posts.Load() != 2 {
		t.Errorf("answered %v after %d requests", out, posts.Load())
	}
	if got := w.notified(); !slices.Equal(got, []string{"ana", "ana"}) {
		t.Errorf("GitHub told %v", got)
	}
}

// GitHub fails the withdrawal having taken back one of two: that one is
// asked again, the other's request stands; and likewise when the new
// request fails.
func TestRequestReviewAgainWhenHalfWasTakenBack(t *testing.T) {
	for _, adds := range []bool{true, false} {
		t.Run(fmt.Sprintf("adds=%v", adds), func(t *testing.T) {
			w, task := requesting(t, "ana", "bo")
			w.answering(func(method string, _ int64) int {
				if method == "DELETE" {
					w.takenBack("ana")
					return 502
				}
				if !adds {
					return 502
				}
				return 0
			})
			const args = `{"pr":"1","logins":["ana","bo"],"again":true}`
			want := []string{"bo"}
			if adds {
				out := w.must(task, "request_review", args)
				if already, _ := alreadyAsked(out); !slices.Equal(strs(out["askedAgain"]), []string{"ana"}) || !slices.Equal(already, []string{"bo"}) {
					t.Errorf("answered %v", out)
				}
				want = []string{"bo", "ana"}
			} else {
				says(t, w.reviewRefusal(task, args), "ana is no longer requested", "still pending: bo")
			}
			if got := w.gh.Pull(1).Requested; !slices.Equal(got, want) {
				t.Errorf("requested on GitHub: %v, want %v", got, want)
			}
			if got := w.lastReviewAction(task, "alreadyAsked,0,login"); got != `"bo"` {
				t.Errorf("recorded already asked %s", got)
			}
		})
	}
}

// cutOff calls request_review for a caller that goes away during it: at
// leave, which arrange has GitHub call, and which returns once the call's
// context is over. It returns when the call has ended all the same.
func (w *world) cutOff(task, args string, arrange func(leave func())) {
	w.t.Helper()
	served := make(chan context.Context, 1)
	tools := httptest.NewServer((&agenttools.Server{DB: w.app, Log: w.log, Forges: forge.Resolver{DB: w.app},
		AfterTransaction: func(ctx context.Context, _ string) { served <- ctx }}).Handler())
	defer tools.Close()
	var spec lux.Spec
	_ = json.Unmarshal([]byte(w.conductorSpecOf(task)), &spec)
	ctx, hangUp := context.WithCancel(context.Background())
	defer hangUp()
	arrange(func() {
		hangUp()
		<-(<-served).Done()
	})
	req, _ := http.NewRequestWithContext(ctx, "POST", tools.URL+"/tools/request_review", strings.NewReader(args))
	req.Header.Set("Authorization", toolsAuth(spec))
	if res, err := http.DefaultClient.Do(req); err == nil {
		res.Body.Close()
		w.t.Fatalf("answered %d, want the call cut off", res.StatusCode)
	}
}

// The caller goes away once its request is taken back: it is made again
// all the same, or its loss found, and either is recorded.
func TestRequestReviewAgainOutlivesItsCaller(t *testing.T) {
	for _, adds := range []bool{true, false} {
		t.Run(fmt.Sprintf("adds=%v", adds), func(t *testing.T) {
			w, task := requesting(t, "ana")
			w.cutOff(task, `{"pr":"1","logins":["ana"],"again":true}`, func(leave func()) {
				w.answering(func(method string, n int64) int {
					if method == "POST" && n == 1 {
						leave()
					}
					if method == "POST" && !adds {
						return 502
					}
					return 0
				})
			})
			key, requested := "askedAgain", []string{"ana"}
			if !adds {
				key, requested = "noLongerRequested", nil
			}
			w.await("the outcome was never recorded", func() bool {
				return w.count(`SELECT count(*) FROM events WHERE task_id = $1 AND event_type = 'pull_request.action' AND payload->$2 = '["ana"]'`, task, key) == 1
			})
			if got := w.gh.Pull(1).Requested; !slices.Equal(got, requested) {
				t.Errorf("requested on GitHub: %v, want %v", got, requested)
			}
		})
	}
}

// newReviewer are the calls naming bo, whom nobody asked yet: alone, and
// beside ana, whose request is pending, with and without again.
var newReviewer = []struct {
	name    string
	pending []string
	args    string
}{
	{"alone", nil, `{"pr":"1","logins":["bo"]}`},
	{"beside a pending one", []string{"ana"}, `{"pr":"1","logins":["ana","bo"]}`},
	{"beside a pending one, again", []string{"ana"}, `{"pr":"1","logins":["ana","bo"],"again":true}`},
}

// recordedReview fails unless the task's one request_review event has bo at
// key alone of logins, refused and requestUnknown, and pending, alone, as
// already asked; and none of them was taken back.
func (w *world) recordedReview(task, key string, pending []string) {
	w.t.Helper()
	if n := w.count(`SELECT count(*) FROM events WHERE task_id = $1 AND event_type = 'pull_request.action' AND payload->>'action' = 'request_review'`, task); n != 1 {
		w.t.Errorf("%d events, want 1", n)
	}
	for _, k := range []string{"logins", "refused", "requestUnknown"} {
		want := "[]"
		if k == key {
			want = `["bo"]`
		} else if k == "requestUnknown" {
			want = ""
		}
		if got := w.lastReviewAction(task, k); got != want {
			w.t.Errorf("recorded %s %q, want %q", k, got, want)
		}
	}
	var already []struct{ Login string }
	_ = json.Unmarshal([]byte(w.lastReviewAction(task, "alreadyAsked")), &already)
	var got []string
	for _, a := range already {
		got = append(got, a.Login)
	}
	if !slices.Equal(got, pending) {
		w.t.Errorf("recorded already asked %v, want %v", got, pending)
	}
	if n := len(w.removals()); n != 0 {
		w.t.Errorf("%d requests taken back", n)
	}
}

// GitHub makes the new reviewer's request and still answers 502: they were
// asked, and nobody was refused.
func TestRequestReviewMadeThoughGitHubAnswered502(t *testing.T) {
	for _, c := range newReviewer {
		t.Run(c.name, func(t *testing.T) {
			w, task := requesting(t, c.pending...)
			w.gh.Set(func(s *fakegithub.Server) {
				s.FailAfter = func(r *http.Request) int {
					if r.Method == "POST" && strings.HasSuffix(r.URL.Path, "/requested_reviewers") {
						return 502
					}
					return 0
				}
			})
			out := w.must(task, "request_review", c.args)
			if already, _ := alreadyAsked(out); !slices.Equal(strs(out["logins"]), []string{"bo"}) || len(strs(out["refused"])) != 0 || !slices.Equal(already, c.pending) {
				t.Errorf("answered %v", out)
			}
			w.recordedReview(task, "logins", c.pending)
			if n := len(w.reviewRequests()); n != 1 {
				t.Errorf("%d requests, want 1", n)
			}
		})
	}
}

// GitHub answers 502 and made no request: refused, as GitHub's failure.
func TestRequestReviewNotMadeWhenGitHubAnswered502(t *testing.T) {
	for _, c := range newReviewer {
		t.Run(c.name, func(t *testing.T) {
			w, task := requesting(t, c.pending...)
			posts := w.failingReviews("POST", 99)
			if len(c.pending) == 0 {
				says(t, w.reviewRefusal(task, c.args), "502")
			} else {
				out := w.must(task, "request_review", c.args)
				if !slices.Equal(strs(out["refused"]), []string{"bo"}) || len(strs(out["logins"])) != 0 || out["error"] == nil {
					t.Errorf("answered %v", out)
				}
				w.recordedReview(task, "refused", c.pending)
			}
			if n := posts.Load(); n != 1 {
				t.Errorf("%d requests, want 1", n)
			}
		})
	}
}

// The new reviewer's request fails and GitHub cannot be read after: dude
// cannot tell whether they were asked, and says so of them only.
func TestRequestReviewSaysWhenItCannotTell(t *testing.T) {
	for _, c := range newReviewer {
		t.Run(c.name, func(t *testing.T) {
			w, task := requesting(t, c.pending...)
			var down atomic.Bool
			w.answering(func(string, int64) int {
				down.Store(true)
				return 502
			})
			w.unreadable(&down)
			msg := w.reviewRefusal(task, c.args)
			says(t, msg, "cannot tell whether bo was asked to review")
			if len(c.pending) > 0 {
				says(t, msg, "still pending: ana")
			}
			if strings.Contains(msg, "Refused, not asked") || strings.Contains(msg, "Asked in this call") {
				t.Errorf("refused with %q", msg)
			}
			w.recordedReview(task, "requestUnknown", c.pending)
		})
	}
}

// The caller goes away while the new reviewer is being asked: the request
// is seen through, and recorded as made.
func TestRequestReviewOutlivesItsCaller(t *testing.T) {
	for _, c := range newReviewer[:2] {
		t.Run(c.name, func(t *testing.T) {
			w, task := requesting(t, c.pending...)
			w.cutOff(task, c.args, func(leave func()) {
				w.answering(func(string, int64) int {
					leave()
					return 0
				})
			})
			w.recordedReview(task, "logins", c.pending)
			if got := w.gh.Pull(1).Requested; !slices.Equal(got, append(slices.Clone(c.pending), "bo")) {
				t.Errorf("requested on GitHub: %v", got)
			}
		})
	}
}

// The caller goes away before anybody is asked: nobody is.
func TestRequestReviewStartsNothingForACallerGone(t *testing.T) {
	w, task := requesting(t)
	w.cutOff(task, `{"pr":"1","logins":["bo"]}`, func(leave func()) {
		w.gh.Set(func(s *fakegithub.Server) {
			s.Intercept = func(r *http.Request) int {
				if strings.HasSuffix(r.URL.Path, "/collaborators/bo/permission") {
					leave()
				}
				return 0
			}
		})
	})
	if n := len(w.reviewRequests()); n != 0 {
		t.Errorf("GitHub was asked %d times", n)
	}
}

// GitHub refuses the list for one of it, then, each asked alone, fails
// another and cannot be read: each is named once, as what became of it.
func TestRequestReviewCannotTellOfOneInASplit(t *testing.T) {
	w, task := requesting(t, "ana")
	w.gh.Set(func(s *fakegithub.Server) { s.Permissions["acme/ghosts"] = "none" })
	var down atomic.Bool
	w.answering(func(_ string, n int64) int {
		if n == 3 { // The list, bo, then cy.
			down.Store(true)
			return 502
		}
		return 0
	})
	w.unreadable(&down)
	msg := w.reviewRefusal(task, `{"pr":"1","logins":["ana","bo","cy","acme/ghosts"],"again":true}`)
	says(t, msg, "cannot tell whether cy was asked", "Asked in this call: bo.", "Refused, not asked: acme/ghosts.", "still pending: ana")
	for path, want := range map[string]string{"requestUnknown": `["cy"]`, "logins": `["bo"]`, "refused": `["acme/ghosts"]`, "alreadyAsked,0,login": `"ana"`} {
		if got := w.lastReviewAction(task, path); got != want {
			t.Errorf("recorded %s %s, want %s", path, got, want)
		}
	}
	if n := len(w.removals()); n != 0 {
		t.Errorf("%d requests taken back", n)
	}
}
