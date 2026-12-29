package vmtest

import (
	"bytes"
	"context"
	"encoding/json"
	"testing"

	"github.com/katl-dev/katl/internal/installer/operation"
	"github.com/katl-dev/katl/internal/persistedrecord"
)

func TestAwaitOperationSnapshotWaitsForJournal(t *testing.T) {
	snapshot := func(sequence int) []byte {
		payload, err := json.Marshal(operation.Snapshot{LatestSeq: sequence})
		if err != nil {
			t.Fatal(err)
		}
		data, err := persistedrecord.MarshalEnvelope(persistedrecord.Envelope{RecordType: operation.RecordTypeOperation, RecordVersion: 1, Payload: payload})
		if err != nil {
			t.Fatal(err)
		}
		return data
	}
	reads := 0
	got, err := AwaitOperationSnapshot(context.Background(), "/operations/op/record.json",
		func(_ context.Context, journalDir string) ([]string, error) {
			return []string{journalDir + "/00000000000000000001.json", journalDir + "/00000000000000000002.json"}, nil
		},
		func(context.Context, string) ([]byte, error) {
			reads++
			return snapshot(min(reads, 2)), nil
		})
	if err != nil {
		t.Fatal(err)
	}
	if want := snapshot(2); !bytes.Equal(got, want) {
		t.Fatalf("snapshot = %s, want %s", got, want)
	}
}
