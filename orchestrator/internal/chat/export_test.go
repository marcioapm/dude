package chat

import (
	"context"
	"testing"
	"time"
)

func TestCardLocationMatchesOriginalReply(t *testing.T) {
	for _, tc := range []struct {
		name                            string
		mention                         Mention
		saved, channel, message, thread string
		want                            bool
	}{
		{"channel root", Mention{ThreadID: "root", MessageID: "root"}, "card", "C1", "card", "root", true},
		{"channel reply", Mention{ThreadID: "root", MessageID: "mention"}, "card", "C1", "card", "root", true},
		{"DM root", Mention{Direct: true, ThreadID: "root", MessageID: "root"}, "card", "C1", "card", "card", true},
		{"DM reply", Mention{Direct: true, ThreadID: "root", MessageID: "mention"}, "card", "C1", "card", "root", true},
		{"wrong message", Mention{ThreadID: "root"}, "card", "C1", "other", "root", false},
		{"wrong thread", Mention{ThreadID: "root"}, "card", "C1", "card", "other", false},
		{"wrong channel", Mention{ThreadID: "root"}, "card", "C2", "card", "root", false},
		{"unsaved message", Mention{ThreadID: "root"}, "", "C1", "card", "root", false},
		{"unsaved thread", Mention{}, "card", "C1", "card", "card", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := cardRef{Conversation: "C1", Message: tc.saved}
			in := Interaction{ConversationID: tc.channel, MessageID: tc.message, ThreadID: tc.thread}
			if got := r.matchesCardLocation(tc.mention, in); got != tc.want {
				t.Errorf("match = %t, want %t", got, tc.want)
			}
		})
	}
}

// SetBeforeMake sets the hook run between keeping a routing decision and
// acting on it.
func (s *Service) SetBeforeMake(fn func(ctx context.Context) error) { s.beforeMake = fn }

// SetBeforeLinkRead sets the hook run before a link click reads its request.
func (s *Service) SetBeforeLinkRead(fn func(ctx context.Context) error) { s.beforeLinkRead = fn }

// SetBeforeDiscard sets the hook run before an epic card's Discard closes
// each task, outside any transaction.
func (s *Service) SetBeforeDiscard(fn func(ctx context.Context, taskID string) error) {
	s.beforeDiscard = fn
}

// RequestsKeptDays is how many days a card's buttons work (requestsKept).
var RequestsKeptDays = int(requestsKept.Hours() / 24)

// SetDeliveryTimeout bounds one attempt at a delivery, in place of DeliveryTimeout.
func (s *Service) SetDeliveryTimeout(d time.Duration) { s.deliveryTimeout = d }

// RoutingSessions are the ids of the sessions the routing context offers
// person in a DM, newest first.
func (s *Service) RoutingSessions(ctx context.Context, org, person string) ([]string, error) {
	w, err := s.world(ctx, org, person, Mention{ConversationID: "D1"}, KindDM, nil)
	var ids []string
	for _, r := range w.Sessions {
		ids = append(ids, r.ID)
	}
	return ids, err
}
