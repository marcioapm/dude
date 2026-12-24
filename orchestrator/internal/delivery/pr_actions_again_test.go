package delivery

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/marciomartins/dude/orchestrator/internal/forge"
)

// GitHub stops answering once the pending request is taken back: asking
// again ends at its own bound, though its context never does, and says it
// cannot tell.
func TestAskAgainIsBounded(t *testing.T) {
	was := askAgainTimeout
	askAgainTimeout = 300 * time.Millisecond
	t.Cleanup(func() { askAgainTimeout = was })
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "DELETE" {
			<-release
		}
		_, _ = w.Write([]byte("{}"))
	}))
	t.Cleanup(srv.Close)
	t.Cleanup(func() { close(release) })
	gh := forge.NewGitHub(forge.Credential{Auth: "pat", Secret: "x", APIBaseURL: srv.URL})
	ended := make(chan error, 1)
	go func() {
		ended <- askAgain(context.Background(), gh, PRActionCheck{action: ActionRequestReview, slug: "acme/api", repo: "api", number: 7},
			[]string{"ana"}, &PRActionDone{})
	}()
	select {
	case err := <-ended:
		var r Refusal
		if !errors.As(err, &r) || r.Event == nil || r.Event.Payload["requestUnknown"] == nil {
			t.Errorf("answered %v, want a refusal recording it as unknown", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("still asking after 10 s")
	}
}
