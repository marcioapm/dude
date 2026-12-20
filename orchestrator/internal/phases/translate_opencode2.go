package phases

// oc2State is what the translator keeps of OpenCode 2 between batches, in
// harness_state.
type oc2State struct {
	// The Run's own open calls' tool names, by call id, from their
	// announcements: OpenCode 2 names a tool (ACP's name) only there.
	OC2Names map[string]string `json:"oc2Names,omitempty"`
}
