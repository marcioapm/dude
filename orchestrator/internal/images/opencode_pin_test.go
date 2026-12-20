package images

import (
	"os"
	"regexp"
	"testing"
)

// The dev runtime image and the dude layer install the same OpenCode, from
// its release tarball: never opencode.ai/install, which takes the newest
// release (OpenCode 2.x, whose subagents dude does not follow yet).
func TestTheRuntimeImageAndTheLayerPinTheSameOpenCode(t *testing.T) {
	args := regexp.MustCompile(`(?m)^ARG (OPENCODE_[A-Z0-9_]+)=(.*)$`)
	pins := func(path string) (map[string]string, string) {
		b, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		m := map[string]string{}
		for _, a := range args.FindAllStringSubmatch(string(b), -1) {
			m[a[1]] = a[2]
		}
		return m, string(b)
	}
	layer, _ := pins("../../../images/layer/Dockerfile")
	runtime, body := pins("../../../images/runtime/Dockerfile")
	for _, k := range []string{"OPENCODE_VERSION", "OPENCODE_SHA256_ARM64", "OPENCODE_SHA256_X64"} {
		if layer[k] == "" || runtime[k] != layer[k] {
			t.Errorf("%s: runtime %q, layer %q", k, runtime[k], layer[k])
		}
	}
	// In an instruction, not a comment: the runtime file's comment names it.
	if regexp.MustCompile(`(?m)^[^#]*opencode\.ai/install`).MatchString(body) {
		t.Error("the runtime image installs OpenCode with opencode.ai/install, which takes the newest release")
	}
}
