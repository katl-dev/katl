package katlosimage

import (
	"bytes"
	"testing"

	"github.com/katl-dev/katl/internal/targetfacts"
)

func TestDecodeReleaseTargetFactsRefusesOtherDocuments(t *testing.T) {
	document, err := NewReleaseTargetFacts("2026.7.0", map[string]RuntimeTargetFacts{"standard": {
		RuntimeSHA256: "a",
		Facts: targetfacts.Facts{
			SchemaVersion: 2, Architecture: "x86_64",
			Kernel: targetfacts.Kernel{Release: "6.1", Flavour: "standard"},
		},
	}})
	if err != nil {
		t.Fatal(err)
	}
	data, err := document.Encode()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := DecodeReleaseTargetFacts(data, "2026.7.0"); err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct{ name, old, new string }{
		{"another release", `"version": "2026.7.0"`, `"version": "2026.6.0"`},
		{"facts changed under their digest", `"release": "6.1"`, `"release": "6.2"`},
		{"unknown field", `"kind"`, `"added": true, "kind"`},
		{"unknown flavour", `"standard": {`, `"beta": {`},
		{"second document", "\n}\n", "\n}\n{}\n"},
	} {
		changed := bytes.Replace(data, []byte(tc.old), []byte(tc.new), 1)
		if bytes.Equal(changed, data) {
			t.Fatalf("%s: %q not found", tc.name, tc.old)
		}
		if _, err := DecodeReleaseTargetFacts(changed, "2026.7.0"); err == nil {
			t.Errorf("%s: decoded", tc.name)
		}
	}
}
