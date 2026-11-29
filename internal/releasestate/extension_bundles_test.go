package releasestate

import (
	"strings"
	"testing"
)

// A called release run uploads every artifact under the katl- prefix and the
// resume path selects artifacts by exact name, so the SDK's name must differ
// from every extension bundle's and from another commit's SDK.
func TestExtensionSDKNameIsDistinct(t *testing.T) {
	const commit = "0123456789abcdef0123456789abcdef01234567"
	sdk := ExtensionSDK(commit)
	if !strings.HasPrefix(sdk.Name, "katl-") || !strings.HasSuffix(sdk.Name, commit) {
		t.Errorf("SDK artifact name = %q, want a katl- name bound to the commit", sdk.Name)
	}
	for _, bundle := range ExtensionBundles(commit) {
		if bundle.Name == sdk.Name {
			t.Errorf("SDK artifact name %q collides with bundle %s", sdk.Name, bundle.Flavour)
		}
	}
	if other := ExtensionSDK(strings.Repeat("a", 40)); other.Name == sdk.Name {
		t.Errorf("SDK artifact name %q does not depend on the commit", sdk.Name)
	}
}
