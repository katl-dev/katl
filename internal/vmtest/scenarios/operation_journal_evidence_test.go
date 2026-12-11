package scenarios

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/katl-dev/katl/internal/installer/operation"
)

// A reader that takes the event ID from the file name, as journals named
// <seq>.<eventID>.json allowed, sees no IDs here, or the decoy ones.
func TestOperationJournalEventIDsComeFromContent(t *testing.T) {
	dir := t.TempDir()
	files := []struct {
		name  string
		event operation.JournalEvent
	}{
		{"00000000000000000002.json", operation.JournalEvent{Sequence: 2, EventID: "second"}},
		{"00000000000000000001.accepted.json", operation.JournalEvent{Sequence: 1, EventID: "first"}},
	}
	for _, f := range files {
		data, err := json.Marshal(f.event)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, f.name), data, 0o600); err != nil {
			t.Fatal(err)
		}
	}

	got, err := operationJournalEventIDs(dir)
	if err != nil {
		t.Fatal(err)
	}

	if want := []string{"first", "second"}; !slices.Equal(got, want) {
		t.Fatalf("event IDs = %v, want %v", got, want)
	}
}
