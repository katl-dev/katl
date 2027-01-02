package agent

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	agentapi "github.com/katl-dev/katl/internal/katlc/agentapi"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

type snapshotStream struct {
	grpc.ServerStream
	chunks []*agentapi.EtcdSnapshotChunk
}

func (s *snapshotStream) Context() context.Context { return context.Background() }

func (s *snapshotStream) Send(chunk *agentapi.EtcdSnapshotChunk) error {
	s.chunks = append(s.chunks, &agentapi.EtcdSnapshotChunk{Info: chunk.Info, Data: bytes.Clone(chunk.Data)})
	return nil
}

// snapshotEtcdRunner extends the healthy three-member fake with a local
// database size, a snapshot save that writes contents beneath root, and
// etcdutl status. A member address in healthErrors fails its health check with
// that etcdctl error. It records whether a snapshot was saved.
func snapshotEtcdRunner(root string, contents []byte, databaseSize uint64, healthErrors map[string]string, saved *bool) ToolRunner {
	members := fakeEtcdRunner(false)
	return func(ctx context.Context, argv []string, progress func(int)) ToolResult {
		joined := strings.Join(argv, " ")
		switch {
		case strings.Contains(joined, "127.0.0.1:2379") && strings.HasSuffix(joined, "endpoint status --write-out=json"):
			return ToolResult{Stdout: []byte(fmt.Sprintf(`[{"Endpoint":"https://127.0.0.1:2379","Status":{"header":{"cluster_id":100,"member_id":1},"leader":1,"dbSize":%d}}]`, databaseSize))}
		case strings.Contains(joined, "endpoint health"):
			for address, healthError := range healthErrors {
				if strings.Contains(joined, address+":2379") {
					return ToolResult{ExitStatus: 1, Stdout: []byte(fmt.Sprintf(`[{"health":false,"error":%q}]`, healthError)), Stderr: []byte("Error: unhealthy cluster")}
				}
			}
			return members(ctx, argv, progress)
		case strings.Contains(joined, "snapshot save "):
			*saved = true
			path := argv[len(argv)-1]
			if !strings.HasPrefix(path, "/var/lib/etcd/") {
				return ToolResult{Err: os.ErrPermission, ExitStatus: 1, Stderr: []byte("not visible to the etcd container")}
			}
			if err := os.WriteFile(filepath.Join(root, path), contents, 0o644); err != nil {
				return ToolResult{Err: err, ExitStatus: 1}
			}
			return ToolResult{}
		case strings.Contains(joined, "etcdutl snapshot status"):
			return ToolResult{Stdout: []byte(`{"hash":3735928559,"revision":42,"totalKey":7,"totalSize":4096}`)}
		default:
			return members(ctx, argv, progress)
		}
	}
}

func etcdFiles(t *testing.T, root string) []string {
	t.Helper()
	var files []string
	err := filepath.WalkDir(filepath.Join(root, "var/lib/etcd"), func(path string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return err
		}
		rel, _ := filepath.Rel(root, path)
		files = append(files, rel)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return files
}

func TestSaveEtcdSnapshot(t *testing.T) {
	root := t.TempDir()
	writeTestFile(t, filepath.Join(root, "var/lib/etcd/katl-snapshots/kubeadm-upgrade-1.db"), "upgrade snapshot")
	writeTestFile(t, filepath.Join(root, "var/lib/etcd/katl-snapshot-export/snapshot-stale.db"), "interrupted export")
	// Larger than one chunk, so the stream must carry several data messages.
	contents := make([]byte, 512*4096)
	for i := range contents {
		contents[i] = byte(i % 251)
	}
	sum := sha256.Sum256(contents)
	contents = append(contents, sum[:]...)
	var saved bool
	server := &Server{Root: root, RunEtcd: snapshotEtcdRunner(root, contents, 4096, nil, &saved), AvailableStorage: func(string) (uint64, error) { return 1 << 40, nil }}

	stream := &snapshotStream{}
	if err := server.SaveEtcdSnapshot(&agentapi.SaveEtcdSnapshotRequest{}, stream); err != nil {
		t.Fatal(err)
	}

	if len(stream.chunks) < 2 || stream.chunks[0].GetInfo() == nil || len(stream.chunks[0].GetData()) != 0 {
		t.Fatalf("first message must carry only snapshot info: %d chunks", len(stream.chunks))
	}
	var received []byte
	for _, chunk := range stream.chunks[1:] {
		if chunk.GetInfo() != nil {
			t.Fatal("snapshot info repeated after the first message")
		}
		received = append(received, chunk.GetData()...)
	}
	if !bytes.Equal(received, contents) {
		t.Fatalf("received %d bytes, want the %d saved bytes", len(received), len(contents))
	}
	info := stream.chunks[0].GetInfo()
	digest := sha256.Sum256(contents)
	if info.GetSha256() != hex.EncodeToString(digest[:]) || info.GetSizeBytes() != uint64(len(contents)) || info.GetRevision() != 42 || info.GetTotalKeys() != 7 || info.GetClusterId() != "64" || info.GetMemberId() != "1" {
		t.Fatalf("snapshot info = %+v", info)
	}
	if files := etcdFiles(t, root); !slices.Equal(files, []string{"var/lib/etcd/katl-snapshots/kubeadm-upgrade-1.db"}) {
		t.Fatalf("node-local etcd files after export = %v", files)
	}
}

// etcd reports an alarm on every member, in the words etcdctl prints.
func everyMember(healthError string) map[string]string {
	return map[string]string{"10.0.0.1": healthError, "10.0.0.2": healthError, "10.0.0.3": healthError}
}

func TestSaveEtcdSnapshotUnderNoSpaceAlarm(t *testing.T) {
	root := t.TempDir()
	contents := testEtcdSnapshot()
	var saved bool
	server := &Server{Root: root, RunEtcd: snapshotEtcdRunner(root, contents, 4096, everyMember("Active Alarm(s): NOSPACE NOSPACE "), &saved), AvailableStorage: func(string) (uint64, error) { return 1 << 40, nil }}
	if err := os.MkdirAll(filepath.Join(root, "var/lib/etcd"), 0o700); err != nil {
		t.Fatal(err)
	}

	stream := &snapshotStream{}
	if err := server.SaveEtcdSnapshot(&agentapi.SaveEtcdSnapshotRequest{}, stream); err != nil {
		t.Fatal(err)
	}

	var received []byte
	for _, chunk := range stream.chunks {
		received = append(received, chunk.GetData()...)
	}
	if !bytes.Equal(received, contents) {
		t.Fatalf("received %d bytes, want the %d saved bytes", len(received), len(contents))
	}
}

func TestSaveEtcdSnapshotRefuses(t *testing.T) {
	valid := testEtcdSnapshot()
	corrupt := bytes.Clone(valid)
	corrupt[0] ^= 0xff
	for _, tc := range []struct {
		name         string
		contents     []byte
		databaseSize uint64
		healthErrors map[string]string
		available    uint64
		code         codes.Code
		message      string
		wantSaved    bool
	}{
		{name: "unhealthy local member", contents: valid, databaseSize: 4096, healthErrors: map[string]string{"10.0.0.1": "context deadline exceeded"}, available: 1 << 40, code: codes.FailedPrecondition},
		{name: "CORRUPT alarm", contents: valid, databaseSize: 4096, healthErrors: everyMember("Active Alarm(s): CORRUPT "), available: 1 << 40, code: codes.FailedPrecondition, message: "Active Alarm(s): CORRUPT"},
		{name: "CORRUPT beside NOSPACE", contents: valid, databaseSize: 4096, healthErrors: everyMember("Active Alarm(s): NOSPACE CORRUPT "), available: 1 << 40, code: codes.FailedPrecondition},
		{name: "NOSPACE without quorum", contents: valid, databaseSize: 4096, healthErrors: map[string]string{"10.0.0.1": "Active Alarm(s): NOSPACE ", "10.0.0.2": "context deadline exceeded", "10.0.0.3": "context deadline exceeded"}, available: 1 << 40, code: codes.FailedPrecondition, message: "below quorum 2"},
		{name: "insufficient storage", contents: valid, databaseSize: 4096, available: 4096, code: codes.ResourceExhausted},
		{name: "database above 8 GiB", contents: valid, databaseSize: 8589934593, available: 1 << 40, code: codes.ResourceExhausted, message: "above the 8589934592 byte snapshot limit; run 'katlctl cluster etcd defrag'"},
		{name: "corrupt snapshot", contents: corrupt, databaseSize: 4096, available: 1 << 40, code: codes.DataLoss, wantSaved: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			if err := os.MkdirAll(filepath.Join(root, "var/lib/etcd"), 0o700); err != nil {
				t.Fatal(err)
			}
			var saved bool
			server := &Server{Root: root, RunEtcd: snapshotEtcdRunner(root, tc.contents, tc.databaseSize, tc.healthErrors, &saved), AvailableStorage: func(string) (uint64, error) { return tc.available, nil }}

			stream := &snapshotStream{}
			err := server.SaveEtcdSnapshot(&agentapi.SaveEtcdSnapshotRequest{}, stream)

			if status.Code(err) != tc.code {
				t.Fatalf("SaveEtcdSnapshot() error = %v, want code %s", err, tc.code)
			}
			if tc.message != "" && !strings.Contains(status.Convert(err).Message(), tc.message) {
				t.Fatalf("SaveEtcdSnapshot() error = %v, want %q", err, tc.message)
			}
			if saved != tc.wantSaved {
				t.Fatalf("snapshot saved = %t, want %t", saved, tc.wantSaved)
			}
			if len(stream.chunks) != 0 {
				t.Fatalf("refused snapshot streamed %d messages", len(stream.chunks))
			}
			if files := etcdFiles(t, root); len(files) != 0 {
				t.Fatalf("refused snapshot left node-local files %v", files)
			}
		})
	}
}
