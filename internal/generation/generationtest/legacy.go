// Package generationtest builds generation state that no current writer
// produces.
package generationtest

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

// PredateAttachments turns the published generation in dir into one whose writer
// predates extension records: it has no attachment and its spec states no
// writer.
func PredateAttachments(t testing.TB, dir string) {
	t.Helper()
	specPath := filepath.Join(dir, "spec.json")
	data, err := os.ReadFile(specPath)
	if err != nil {
		t.Fatal(err)
	}
	var envelope map[string]json.RawMessage
	if err := json.Unmarshal(data, &envelope); err != nil {
		t.Fatal(err)
	}
	delete(envelope, "writtenBy")
	if data, err = json.Marshal(envelope); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(specPath, data, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(dir, "extensions.json")); err != nil {
		t.Fatal(err)
	}
}
