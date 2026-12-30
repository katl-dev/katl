package targetfacts

import (
	"slices"
	"strings"
	"testing"
)

// Releases with other schema versions read these fields to decide what a node
// may boot.
func TestDecodeDeclarationReadsAnyRelease(t *testing.T) {
	declaration, err := DecodeDeclaration([]byte(`{"schemaVersion":9,"kernel":"changed","added":true,"capabilities":{"abi":["x-1"],"node":["later-v1"]}}`))
	if err != nil {
		t.Fatal(err)
	}
	if declaration.SchemaVersion != 9 || !slices.Equal(declaration.Capabilities[NodeCapabilities], []string{"later-v1"}) {
		t.Fatalf("DecodeDeclaration() = %+v", declaration)
	}

	for _, data := range []string{"{", `{"capabilities":{}}`, `{"schemaVersion":2,"capabilities":["node"]}`} {
		if _, err := DecodeDeclaration([]byte(data)); err == nil {
			t.Errorf("DecodeDeclaration(%s) succeeded", data)
		}
	}
}

// The build refuses metadata that declares other capabilities than its runtime.
func TestCompareChecksCapabilities(t *testing.T) {
	err := Compare(Facts{Capabilities: DeclaredCapabilities()}, Facts{})
	if err == nil || !strings.Contains(err.Error(), "capabilities") {
		t.Fatalf("Compare() = %v, want a capabilities disagreement", err)
	}
}
