package lux

import "testing"

// Only lux's unavailable blocker on a snapshot never uploaded is gone; a
// pending upload's blocker, an uploaded snapshot, or no word from lux is
// not.
func TestASnapshotIsGoneOnlyWhenLuxSaysItIsNoLongerAvailable(t *testing.T) {
	snap := "snap_1"
	unavailable := "its snapshot is no longer available: resume --from-snapshot an older one if lux snapshots lists one available"
	for _, c := range []struct {
		name   string
		resume *Resumability
		gone   bool
	}{
		{"no resume", nil, false},
		{"no snapshot", &Resumability{Blockers: []string{unavailable}}, false},
		{"uploaded", &Resumability{Snapshot: &snap, Uploaded: true, Blockers: []string{unavailable}}, false},
		{"upload pending", &Resumability{Snapshot: &snap, Blockers: []string{"its snapshot was never uploaded and no host holds it"}}, false},
		{"unavailable", &Resumability{Snapshot: &snap, Blockers: []string{"over the pool's quota", unavailable, "its secrets are no longer held"}}, true},
	} {
		if got := (Run{Resume: c.resume}).SnapshotGone(); got != c.gone {
			t.Errorf("%s: SnapshotGone() = %v, want %v", c.name, got, c.gone)
		}
	}
}
