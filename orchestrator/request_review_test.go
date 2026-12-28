package orchestrator_test

// request_review against a GitHub that takes a request for a reviewer
// already asked and tells them nothing.

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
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

// outcomeKeys are where a login of a call can land, with what a refusal
// that has an event says before and after those there.
var outcomeKeys = []struct{ key, before, after string }{
	{"logins", "Asked in this call: ", ""},
	{key: "askedAgain"},
	{"refused", "Refused, not asked: ", ""},
	{"alreadyAsked", "still pending: ", ""},
	{"noLongerRequested", "", " is no longer requested to review"},
	{"requestUnknown", "cannot tell whether ", " is asked to review"},
}

// named is who is at key of a request_review's answer or event.
func named(payload map[string]any, key string) (logins []string) {
	list, _ := payload[key].([]any)
	for _, l := range list {
		if m, ok := l.(map[string]any); ok {
			l = m["login"]
		}
		logins = append(logins, fmt.Sprint(l))
	}
	return logins
}

// outcome is a request_review's answer or event in short: "key login login;
// key login; error", without the keys that name nobody.
func outcome(payload map[string]any) string {
	var parts []string
	for _, k := range outcomeKeys {
		if who := named(payload, k.key); len(who) > 0 {
			parts = append(parts, k.key+" "+strings.Join(who, " "))
		}
	}
	if payload["error"] != nil {
		parts = append(parts, "error")
	}
	return strings.Join(parts, "; ")
}

// reviewEvents is the outcome of each request_review recorded, in order.
func (w *world) reviewEvents(task string) (out []string) {
	w.t.Helper()
	var all []map[string]any
	if err := json.Unmarshal([]byte(w.str(`SELECT COALESCE(jsonb_agg(payload ORDER BY cursor), '[]')::text FROM events WHERE task_id = $1
		AND event_type = 'pull_request.action' AND payload->>'action' = 'request_review'`, task)), &all); err != nil {
		w.t.Fatal(err)
	}
	for _, p := range all {
		out = append(out, outcome(p))
	}
	return out
}

// githubCalls counts the calls that take requests back and that make them.
type githubCalls struct{ deletes, posts int }

// answering has f answer GitHub's calls about review requests, DELETE and
// POST, and its reads of the pull request, GET: n counts the calls so far,
// this one included, and 0 answers as usual. With made, GitHub does what
// it is asked before it answers so. It returns the count.
func (w *world) answering(made bool, f func(method string, n githubCalls) int) func() githubCalls {
	var mu sync.Mutex
	var n githubCalls
	answer := func(r *http.Request) int {
		mu.Lock()
		switch {
		case r.Method == "GET" && strings.HasSuffix(r.URL.Path, "/pulls/1"):
		case !strings.HasSuffix(r.URL.Path, "/requested_reviewers"):
			mu.Unlock()
			return 0
		case r.Method == "DELETE":
			n.deletes++
		default:
			n.posts++
		}
		now := n
		mu.Unlock()
		return f(r.Method, now)
	}
	w.gh.Set(func(s *fakegithub.Server) {
		if made {
			s.FailAfter = answer
		} else {
			s.Intercept = answer
		}
	})
	return func() githubCalls {
		mu.Lock()
		defer mu.Unlock()
		return n
	}
}

// fails is every call of method failing.
func fails(method string) func(string, githubCalls) bool {
	return func(m string, _ githubCalls) bool { return m == method }
}

// reviewCase is one request_review, and all that came of it. Lists of
// logins are separated by spaces.
type reviewCase struct {
	name    string
	pending string // asked before the call
	barred  string // may not review: GitHub's answer for them is no
	ask     string
	again   bool
	github  func(method string, n githubCalls) bool // whether it fails a call (answering)
	status  int                                     // with what; 502 when 0
	made    bool                                    // though it did what the call asked
	// taken is taken back by the first DELETE, whatever its answer.
	taken string

	says      []string // the refusal, in part; none for a success
	event     string   // outcome; "" when none is recorded
	requested string   // pending on GitHub after
	told      string   // whom GitHub notified for the call
	calls     githubCalls
}

func TestRequestReviewOutcomes(t *testing.T) {
	cases := []reviewCase{
		{name: "each of a mixed list is what happened to them", pending: "ana", barred: "stranger acme/ghosts",
			ask:   "ana bo stranger acme/platform acme/ghosts other/platform",
			event: "logins bo acme/platform; refused stranger other/platform acme/ghosts; alreadyAsked ana; error",
			// The list, refused for acme/ghosts, then each alone.
			requested: "ana bo acme/platform", told: "bo acme/platform", calls: githubCalls{posts: 4}},
		{name: "nobody is asked when who is pending cannot be read", ask: "ana", github: fails("GET"),
			says: []string{"nobody was asked"}},
		{name: "again takes back in one call and asks in one", pending: "Ana acme/platform", ask: "ana acme/platform", again: true,
			event:     "logins Ana acme/platform; askedAgain Ana acme/platform",
			requested: "Ana acme/platform", told: "Ana acme/platform", calls: githubCalls{1, 1}},
		{name: "a new reviewer", ask: "bo", event: "logins bo", requested: "bo", told: "bo", calls: githubCalls{posts: 1}},
		{name: "again asks a new reviewer as ever", ask: "bo", again: true,
			event: "logins bo", requested: "bo", told: "bo", calls: githubCalls{posts: 1}},
		{name: "again leaves the request of one who may no longer review", pending: "ana", barred: "ana", ask: "ana", again: true,
			says: []string{"not collaborators"}, requested: "ana"},

		// The request cannot be taken back, or only in part.
		{name: "not taken back: it stands", pending: "ana", ask: "ana", again: true, github: fails("DELETE"),
			event: "alreadyAsked ana; error", requested: "ana", calls: githubCalls{deletes: 1}},
		{name: "not taken back, then unreadable", pending: "ana", ask: "ana", again: true,
			github: func(_ string, n githubCalls) bool { return n.deletes > 0 },
			says:   []string{"without again"}, event: "requestUnknown ana; error", requested: "ana", calls: githubCalls{deletes: 1}},
		{name: "half taken back: that one is asked again", pending: "ana bo", ask: "ana bo", again: true, taken: "ana", github: fails("DELETE"),
			event: "logins ana; askedAgain ana; alreadyAsked bo; error", requested: "bo ana", told: "ana", calls: githubCalls{1, 1}},
		{name: "half taken back, and not made again", pending: "ana bo", ask: "ana bo", again: true, taken: "ana",
			github: func(method string, _ githubCalls) bool { return method != "GET" },
			says:   []string{"Call request_review for them again"}, event: "alreadyAsked bo; noLongerRequested ana; error", requested: "bo", calls: githubCalls{1, 2}},

		// Taken back, and the new request fails.
		{name: "the new request is tried twice", pending: "ana", ask: "ana", again: true,
			github: func(method string, n githubCalls) bool { return method == "POST" && n.posts == 1 },
			event:  "logins ana; askedAgain ana", requested: "ana", told: "ana", calls: githubCalls{1, 2}},
		{name: "made again, though GitHub answered 502 twice", pending: "ana", ask: "ana", again: true, github: fails("POST"), made: true,
			event: "logins ana; askedAgain ana", requested: "ana", told: "ana", calls: githubCalls{1, 2}},
		{name: "a failure repeats the whole list once, and does not split it", pending: "ana bo cy", ask: "ana bo cy", again: true, github: fails("POST"),
			says: []string{"ana, bo, cy is no longer requested"}, event: "noLongerRequested ana bo cy; error", calls: githubCalls{1, 2}},
		{name: "not made again, then unreadable", pending: "ana", ask: "ana", again: true,
			github: func(_ string, n githubCalls) bool { return n.posts > 0 },
			says:   []string{"without again"}, event: "requestUnknown ana; error", calls: githubCalls{1, 2}},
		{name: "not made again, beside a new one who was asked", pending: "ana", ask: "ana bo", again: true,
			github: func(method string, n githubCalls) bool { return method == "POST" && n.posts > 1 },
			says:   []string{"ana is no longer requested"}, event: "logins bo; noLongerRequested ana; error", requested: "bo", told: "bo", calls: githubCalls{1, 3}},

		// GitHub refuses the new request: asked once, and not to be repeated.
		{name: "refused again", pending: "acme/ghosts", barred: "acme/ghosts", ask: "acme/ghosts", again: true,
			says:  []string{"acme/ghosts is no longer requested", "will not take a new one", "Do not call request_review for them again"},
			event: "noLongerRequested acme/ghosts; error", calls: githubCalls{1, 1}},
		{name: "refused again for one of two", pending: "acme/ghosts ana", barred: "acme/ghosts", ask: "acme/ghosts ana", again: true,
			says:  []string{"acme/ghosts is no longer requested"},
			event: "logins ana; askedAgain ana; noLongerRequested acme/ghosts; error", requested: "ana", told: "ana", calls: githubCalls{1, 3}},

		// A new reviewer's request fails.
		{name: "new, made though GitHub answered 502", ask: "bo", github: fails("POST"), made: true,
			event: "logins bo", requested: "bo", told: "bo", calls: githubCalls{posts: 1}},
		{name: "new, not made", ask: "bo", github: fails("POST"),
			says: []string{"502"}, calls: githubCalls{posts: 1}},
		{name: "new, then unreadable", ask: "bo", github: func(_ string, n githubCalls) bool { return n.posts > 0 },
			says: []string{"without again"}, event: "requestUnknown bo; error", calls: githubCalls{posts: 1}},
		{name: "one of a split fails, then unreadable", pending: "ana", barred: "acme/ghosts", ask: "ana bo cy acme/ghosts", again: true,
			// The list, bo, then cy.
			github: func(method string, n githubCalls) bool {
				return method == "POST" && n.posts == 3 || method == "GET" && n.posts > 0
			},
			event: "logins bo; refused acme/ghosts; alreadyAsked ana; requestUnknown cy; error", requested: "ana bo", told: "bo", calls: githubCalls{posts: 4}},
	}
	// Beside a pending one, whose request is then left alone, again or not.
	for _, again := range []bool{false, true} {
		dropped := "" // why the pending one was not asked again
		if again {
			dropped = "; error"
		}
		name := fmt.Sprintf("new beside a pending one, again=%v, ", again)
		cases = append(cases,
			reviewCase{name: name + "made though GitHub answered 502", pending: "ana", ask: "ana bo", again: again, github: fails("POST"), made: true,
				event: "logins bo; alreadyAsked ana" + dropped, requested: "ana bo", told: "bo", calls: githubCalls{posts: 1}},
			reviewCase{name: name + "not made", pending: "ana", ask: "ana bo", again: again, github: fails("POST"),
				event: "refused bo; alreadyAsked ana; error", requested: "ana", calls: githubCalls{posts: 1}},
			reviewCase{name: name + "then unreadable", pending: "ana", ask: "ana bo", again: again,
				github: func(_ string, n githubCalls) bool { return n.posts > 0 },
				event:  "alreadyAsked ana; requestUnknown bo; error", requested: "ana", calls: githubCalls{posts: 1}})
	}
	// Any failure but a 422 is GitHub's, not the reviewer's.
	for _, status := range []int{429, 403} {
		cases = append(cases, reviewCase{name: fmt.Sprintf("nothing is taken back while GitHub answers %d", status), pending: "ana", ask: "ana bo", again: true,
			github: fails("POST"), status: status,
			event: "refused bo; alreadyAsked ana; error", requested: "ana", calls: githubCalls{posts: 1}})
	}
	// Every place at once: ana is lost, bo asked, cy still pending.
	for lost, unread := range map[string]bool{"noLongerRequested": false, "requestUnknown": true} {
		cases = append(cases, reviewCase{name: "every login is named, ana as " + lost, pending: "ana cy", barred: "stranger", ask: "ana bo cy stranger", again: true, taken: "ana",
			github: func(method string, n githubCalls) bool {
				return method == "DELETE" || n.posts > 1 && (method == "POST" || unread)
			},
			event: "logins bo; refused stranger; alreadyAsked cy; " + lost + " ana; error", requested: "cy bo", told: "bo", calls: githubCalls{1, 3}})
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) { c.run(t) })
	}
}

func (c reviewCase) run(t *testing.T) {
	pending := strings.Fields(c.pending)
	w, task := requesting(t, pending...)
	w.gh.Set(func(s *fakegithub.Server) {
		for _, l := range strings.Fields(c.barred) {
			s.Permissions[l] = "none"
		}
	})
	p := w.gh.Pull(1)
	calls := w.answering(c.made, func(method string, n githubCalls) int {
		if method == "DELETE" && c.taken != "" {
			w.gh.Set(func(*fakegithub.Server) {
				p.Requested = slices.DeleteFunc(p.Requested, func(l string) bool { return l == c.taken })
			})
		}
		if c.github == nil || !c.github(method, n) {
			return 0
		}
		return cmp.Or(c.status, 502)
	})
	args, _ := json.Marshal(map[string]any{"pr": "1", "logins": strings.Fields(c.ask), "again": c.again})
	status, out := w.as(task, "request_review", string(args))
	events := w.reviewEvents(task)

	msg, _ := out["error"].(string)
	lost := strings.Contains(c.event, "noLongerRequested") || strings.Contains(c.event, "requestUnknown")
	switch {
	case c.event == "" || lost:
		if status != 422 {
			t.Fatalf("%d %v, want refused", status, out)
		}
		for _, s := range c.says {
			if !strings.Contains(msg, s) {
				t.Errorf("refused with %q, want it to say %q", msg, s)
			}
		}
	case status != 200 || outcome(out) != c.event:
		t.Errorf("answered %d %v, want %s", status, out, c.event)
	}
	if c.event == "" {
		if len(events) != 0 {
			t.Errorf("recorded %q, want nothing", events)
		}
	} else if !slices.Equal(events, []string{c.event}) {
		t.Errorf("recorded %q, want %q", events, c.event)
	}
	if lost {
		c.namesAll(t, msg)
	}
	if got := strings.Join(p.Requested, " "); got != c.requested {
		t.Errorf("requested on GitHub: %s, want %s", got, c.requested)
	}
	if got := strings.Join(w.notified()[len(pending):], " "); got != c.told {
		t.Errorf("GitHub told %q, want %q", got, c.told)
	}
	w.gh.Set(func(s *fakegithub.Server) {
		for _, r := range s.ReviewRemovals {
			if strings.Contains(strings.Join(r.Logins, " "), "/") {
				t.Errorf("a team was taken back as a login: %v", r.Logins)
			}
		}
	})
	if got := calls(); got != c.calls {
		t.Errorf("GitHub was called %+v, want %+v", got, c.calls)
	}
}

// namesAll fails unless a refusal names whom its event does, each as what
// became of them, and says nothing of what became of nobody.
func (c reviewCase) namesAll(t *testing.T, msg string) {
	t.Helper()
	at := map[string]string{}
	for _, part := range strings.Split(c.event, "; ") {
		key, who, _ := strings.Cut(part, " ")
		at[key] = strings.ReplaceAll(who, " ", ", ")
	}
	for _, k := range outcomeKeys {
		said := cmp.Or(k.before, k.after)
		if said == "" {
			continue
		}
		who, any := at[k.key]
		if strings.Contains(msg, said) != any || any && !strings.Contains(msg, k.before+who+k.after) {
			t.Errorf("refused with %q, want it to name %q as %s", msg, who, k.key)
		}
	}
}

// Asked already, whatever the case it is named in: said so, with when, and
// GitHub is asked nothing.
func TestRequestReviewSaysWhoWasAlreadyAsked(t *testing.T) {
	w, task := requesting(t, "Ana", "acme/platform")
	out := w.must(task, "request_review", `{"pr":"1","logins":["aNA","ana","Acme/Platform"]}`)
	const want = "alreadyAsked Ana acme/platform"
	if got := outcome(out); got != want {
		t.Errorf("answered %v, want %s", out, want)
	}
	for _, a := range out["alreadyAsked"].([]any) {
		if at, _ := a.(map[string]any)["askedAt"].(string); at == "" {
			t.Errorf("answered %v, want when each was asked", out)
		}
	}
	if note, _ := out["note"].(string); !strings.Contains(note, "does not notify") {
		t.Errorf("the note says %q", note)
	}
	if reqs := w.reviewRequests(); len(reqs) != 0 {
		t.Errorf("GitHub was asked %v", reqs)
	}
	if got := w.reviewEvents(task); !slices.Equal(got, []string{want}) {
		t.Errorf("recorded %q", got)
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

// The caller goes away while GitHub is asked: the request is seen through,
// or its loss found, and either is recorded.
func TestRequestReviewOutlivesItsCaller(t *testing.T) {
	for _, c := range []struct {
		name, args string
		pending    []string
		fails      bool
		event      string
		requested  []string
	}{
		{name: "new", args: `{"pr":"1","logins":["bo"]}`, event: "logins bo", requested: []string{"bo"}},
		{name: "new beside a pending one", args: `{"pr":"1","logins":["ana","bo"]}`, pending: []string{"ana"},
			event: "logins bo; alreadyAsked ana", requested: []string{"ana", "bo"}},
		{name: "again", args: `{"pr":"1","logins":["ana"],"again":true}`, pending: []string{"ana"},
			event: "logins ana; askedAgain ana", requested: []string{"ana"}},
		{name: "again, not made", args: `{"pr":"1","logins":["ana"],"again":true}`, pending: []string{"ana"}, fails: true,
			event: "noLongerRequested ana; error"},
	} {
		t.Run(c.name, func(t *testing.T) {
			w, task := requesting(t, c.pending...)
			w.cutOff(task, c.args, func(leave func()) {
				w.answering(false, func(method string, n githubCalls) int {
					if method == "POST" && n.posts == 1 {
						leave()
					}
					if method == "POST" && c.fails {
						return 502
					}
					return 0
				})
			})
			if got := w.reviewEvents(task); !slices.Equal(got, []string{c.event}) {
				t.Errorf("recorded %q, want %q", got, c.event)
			}
			if got := w.gh.Pull(1).Requested; !slices.Equal(got, c.requested) {
				t.Errorf("requested on GitHub: %v, want %v", got, c.requested)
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
