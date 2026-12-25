package delivery

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/marciomartins/dude/orchestrator/internal/forge"
)

// GitHub stops answering, for a pending request once it is taken back:
// asking ends at its own bound, though its context never does, and says it
// cannot tell.
func TestAskingIsBounded(t *testing.T) {
	was := askTimeout
	askTimeout = 300 * time.Millisecond
	t.Cleanup(func() { askTimeout = was })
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
	c := PRActionCheck{action: ActionRequestReview, slug: "acme/api", repo: "api", number: 7}
	for name, ask := range map[string]func() error{
		"again": func() error {
			err := askAgain(context.Background(), gh, c, []string{"ana"}, &PRActionDone{})
			var r Refusal
			if !errors.As(err, &r) || r.Event == nil || r.Event.Payload["requestUnknown"] == nil {
				return fmt.Errorf("answered %v, want a refusal recording it as unknown", err)
			}
			return nil
		},
		"new": func() error {
			var done PRActionDone
			failed, unread := askNew(context.Background(), gh, c, []string{"bo"}, &done)
			if len(failed) != 1 || !unread || len(done.Asked)+len(done.Refused) != 0 {
				return fmt.Errorf("failed %v, unread %v, %+v", failed, unread, done)
			}
			return nil
		},
	} {
		t.Run(name, func(t *testing.T) {
			ended := make(chan error, 1)
			go func() { ended <- ask() }()
			select {
			case err := <-ended:
				if err != nil {
					t.Error(err)
				}
			case <-time.After(10 * time.Second):
				t.Fatal("still asking after 10 s")
			}
		})
	}
}
