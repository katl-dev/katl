package agent

import (
	"context"
	"errors"
	"io"
	"os"
	"path"
	"slices"
	"strings"
	"time"

	agentapi "github.com/katl-dev/katl/internal/katlc/agentapi"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const (
	// The export directory holds at most the snapshot of the one export in
	// progress. It is under /var/lib/etcd because the etcd container writes the
	// file, and it is separate from upgrade snapshots so retention never sees it.
	etcdSnapshotExportDirectory = "/var/lib/etcd/katl-snapshot-export"
	// etcd recommends a backend quota of at most 8 GiB.
	maxEtcdSnapshotSize     = uint64(8 << 30)
	etcdSnapshotSaveTimeout = 10 * time.Minute
	etcdSnapshotChunkSize   = 1 << 20
)

func (s *Server) SaveEtcdSnapshot(_ *agentapi.SaveEtcdSnapshotRequest, stream grpc.ServerStreamingServer[agentapi.EtcdSnapshotChunk]) error {
	if !s.etcdMaintenanceMu.TryLock() {
		return status.Error(codes.Aborted, etcdMaintenanceBusy)
	}
	defer s.etcdMaintenanceMu.Unlock()
	ctx := stream.Context()
	run := s.etcdRunner()

	report, err := collectEtcdStatus(ctx, run, false)
	if err != nil {
		return status.Errorf(codes.FailedPrecondition, "inspect local stacked etcd: %v", err)
	}
	local := findEtcdMember(report, report.GetLocalMemberId())
	if local == nil {
		return status.Error(codes.FailedPrecondition, "local etcd member is not in the member list; take the snapshot on another control plane")
	}
	if !etcdMemberCanSnapshot(local) {
		return status.Errorf(codes.FailedPrecondition, "local etcd member is not healthy: %s; take the snapshot on another control plane", strings.TrimSpace(local.GetHealthError()))
	}
	var serving uint32
	for _, member := range report.GetMembers() {
		if etcdMemberCanSnapshot(member) {
			serving++
		}
	}
	if serving < report.GetQuorum() {
		return status.Errorf(codes.FailedPrecondition, "etcd has %d healthy members, below quorum %d; restore quorum before taking a snapshot", serving, report.GetQuorum())
	}
	containerID, err := runningEtcdContainer(ctx, run)
	if err != nil {
		return status.Error(codes.FailedPrecondition, err.Error())
	}
	endpointStatus, err := readEtcdEndpointStatus(ctx, run, containerID, LocalEtcdEndpoint)
	if err != nil {
		return status.Errorf(codes.FailedPrecondition, "read local etcd database size: %v", err)
	}
	if endpointStatus.DBSize == nil {
		return status.Error(codes.FailedPrecondition, "read local etcd database size: decode local endpoint status")
	}
	databaseSize := uint64(*endpointStatus.DBSize)
	if databaseSize > maxEtcdSnapshotSize {
		return status.Errorf(codes.ResourceExhausted, "etcd database is %d bytes, above the %d byte snapshot limit; run 'katlctl cluster etcd defrag' to reclaim compacted space, then retry", databaseSize, maxEtcdSnapshotSize)
	}

	// The directory is cleared under the maintenance lock, which also removes a file
	// left by an export the agent did not finish.
	directory := rootedRuntimePath(s.Root, etcdSnapshotExportDirectory)
	if err := os.RemoveAll(directory); err != nil {
		return status.Errorf(codes.Internal, "clear etcd snapshot export directory: %v", err)
	}
	if err := os.MkdirAll(directory, 0o700); err != nil {
		return status.Errorf(codes.Internal, "prepare etcd snapshot export directory: %v", err)
	}
	defer os.RemoveAll(directory)
	// The snapshot shares a filesystem with the etcd data directory, which
	// must not run out of space.
	if err := requireHostUpgradeStorage(s.AvailableStorage, directory, databaseSize, "etcd snapshot"); err != nil {
		return status.Error(codes.ResourceExhausted, err.Error())
	}

	name, err := randomID("snapshot")
	if err != nil {
		return status.Errorf(codes.Internal, "name etcd snapshot: %v", err)
	}
	location := path.Join(etcdSnapshotExportDirectory, name+".db")
	file := rootedRuntimePath(s.Root, location)
	saveCtx, cancel := context.WithTimeout(ctx, etcdSnapshotSaveTimeout)
	_, err = RunEtcdctl(saveCtx, run, containerID, LocalEtcdEndpoint, "snapshot", "save", location)
	cancel()
	if err != nil {
		return status.Errorf(codes.Unavailable, "save etcd snapshot: %v", err)
	}
	if err := verifyEtcdSnapshot(file); err != nil {
		return status.Errorf(codes.DataLoss, "verify etcd snapshot: %v", err)
	}
	snapshotStatus, err := readEtcdSnapshotStatus(ctx, run, containerID, location)
	if err != nil {
		return status.Errorf(codes.DataLoss, "%v", err)
	}
	digest, size, err := fileDigest(file)
	if err != nil {
		return status.Errorf(codes.Internal, "digest etcd snapshot: %v", err)
	}
	if uint64(size) > maxEtcdSnapshotSize {
		return status.Errorf(codes.ResourceExhausted, "etcd snapshot is %d bytes, above the %d byte limit", size, maxEtcdSnapshotSize)
	}

	snapshot, err := os.Open(file)
	if err != nil {
		return status.Errorf(codes.Internal, "open etcd snapshot: %v", err)
	}
	defer snapshot.Close()
	if err := stream.Send(&agentapi.EtcdSnapshotChunk{Info: &agentapi.EtcdSnapshotInfo{
		ClusterId: report.GetClusterId(),
		MemberId:  report.GetLocalMemberId(),
		Revision:  snapshotStatus.Revision,
		TotalKeys: snapshotStatus.TotalKeys,
		Hash:      snapshotStatus.Hash,
		Sha256:    digest,
		SizeBytes: uint64(size),
	}}); err != nil {
		return err
	}
	buffer := make([]byte, etcdSnapshotChunkSize)
	for {
		n, err := snapshot.Read(buffer)
		if n > 0 {
			if sendErr := stream.Send(&agentapi.EtcdSnapshotChunk{Data: buffer[:n]}); sendErr != nil {
				return sendErr
			}
		}
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return status.Errorf(codes.Internal, "read etcd snapshot: %v", err)
		}
	}
}

// etcdctl reports a member unhealthy while any alarm is active, and names the
// alarms only after a linearizable read through that member succeeded. NOSPACE
// rejects writes and leaves the data readable, so such a member can still be
// backed up before recovery. Any other alarm refuses.
func etcdMemberCanSnapshot(member *agentapi.EtcdMember) bool {
	if member.GetHealthy() {
		return true
	}
	report, ok := strings.CutPrefix(member.GetHealthError(), "Active Alarm(s): ")
	alarms := strings.Fields(report)
	return ok && len(alarms) > 0 && !slices.ContainsFunc(alarms, func(alarm string) bool { return alarm != "NOSPACE" })
}
