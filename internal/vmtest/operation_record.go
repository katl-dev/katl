package vmtest

import (
	"context"
	"fmt"
	"path"
	"strconv"
	"strings"
	"time"

	"github.com/katl-dev/katl/internal/installer/operation"
	"github.com/katl-dev/katl/internal/persistedrecord"
)

// AwaitOperationSnapshot returns a guest operation's record.json once it has
// caught up with the operation's journal. The agent answers from the journal
// and rewrites the snapshot after it, so a snapshot read as soon as the API
// reports a state can still hold the previous one. list returns the event
// files under a journal directory.
func AwaitOperationSnapshot(
	ctx context.Context,
	recordPath string,
	list func(ctx context.Context, journalDir string) ([]string, error),
	read func(ctx context.Context, path string) ([]byte, error),
) ([]byte, error) {
	journalDir := path.Join(path.Dir(recordPath), "journal")
	return AwaitState(ctx, time.Minute, 250*time.Millisecond, func(ctx context.Context) ([]byte, bool, error) {
		// Listing first means the snapshot only has to reach what was
		// published before it was read.
		events, err := list(ctx, journalDir)
		if err != nil {
			return nil, false, err
		}
		newest := 0
		for _, event := range events {
			sequence, err := strconv.Atoi(strings.TrimSuffix(path.Base(event), ".json"))
			if err != nil {
				return nil, false, fmt.Errorf("operation journal event %s: %w", event, err)
			}
			newest = max(newest, sequence)
		}
		data, err := read(ctx, recordPath)
		if err != nil {
			return nil, false, err
		}
		envelope, err := persistedrecord.DecodeEnvelope(data)
		if err != nil {
			return nil, false, fmt.Errorf("decode %s: %w", recordPath, err)
		}
		snapshot, err := persistedrecord.DecodePayload[operation.Snapshot](envelope)
		if err != nil {
			return nil, false, fmt.Errorf("decode %s: %w", recordPath, err)
		}
		if newest == 0 || snapshot.LatestSeq < newest {
			return data, false, fmt.Errorf("snapshot %s is at journal event %d, journal at %d", recordPath, snapshot.LatestSeq, newest)
		}
		return data, true, nil
	})
}
