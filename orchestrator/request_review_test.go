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
