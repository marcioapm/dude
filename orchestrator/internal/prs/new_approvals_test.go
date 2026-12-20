package prs

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"

	"github.com/marciomartins/dude/orchestrator/internal/forge"
)

// An approval is new when its reviewer had not approved that head when last
// read: a first approval, changes requested turned approved, or a newer
// head. A comment, a team, a factory login and the login dude posts as
// never are.
func TestNewApprovals(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"login":"dude-pat"}`)
	}))
	t.Cleanup(srv.Close)
	gh := forge.NewGitHub(forge.Credential{Auth: "pat", Secret: "ghp_new_approvals", APIBaseURL: srv.URL})
	s := &Syncer{FactoryLogins: []string{"dude-bot"}}
	before, _ := json.Marshal([]forge.Review{
		{Login: "kept", State: "APPROVED", Head: "h1"},
		{Login: "legacy", State: "APPROVED"},
		{Login: "turned", State: "CHANGES_REQUESTED", Head: "h1"},
		{Login: "moved", State: "APPROVED", Head: "h1"},
	})
	after := []forge.Review{
		{Login: "kept", State: "APPROVED", Head: "h1"},
		{Login: "legacy", State: "APPROVED", Head: "h2"},
		{Login: "turned", State: "APPROVED", Head: "h1"},
		{Login: "moved", State: "APPROVED", Head: "h2"},
		{Login: "first", State: "APPROVED", Head: "h2"},
		{Login: "talker", State: "COMMENTED", Head: "h2"},
		{Login: "acme/team", State: "APPROVED", Team: true},
		{Login: "dude-bot", State: "APPROVED", Head: "h2"},
		{Login: "Dude-PAT", State: "APPROVED", Head: "h2"},
	}
	got, err := s.newApprovals(context.Background(), gh, before, after)
	if err != nil {
		t.Fatal(err)
	}
	var logins []string
	for _, r := range got {
		logins = append(logins, r.Login)
	}
	if want := []string{"turned", "moved", "first"}; !slices.Equal(logins, want) {
		t.Errorf("new approvals %v, want %v", logins, want)
	}
}
