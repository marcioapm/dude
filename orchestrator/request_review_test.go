package orchestrator_test

// request_review against a GitHub that takes a request for a reviewer
// already asked and tells them nothing.

import (
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/marciomartins/dude/orchestrator/internal/fakegithub"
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
	w.refused(task, "request_review", `{"pr":"1","logins":["ana"],"again":true}`, "may no longer be requested")
	if got := w.lastReviewAction(task, "requestUnknown"); got != `["ana"]` {
		t.Errorf("recorded unknown %s", got)
	}
}
