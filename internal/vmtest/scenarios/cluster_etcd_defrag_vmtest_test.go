package scenarios

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/katl-dev/katl/internal/katlc/agent"
	agentapi "github.com/katl-dev/katl/internal/katlc/agentapi"
	"github.com/katl-dev/katl/internal/retry"
	"github.com/katl-dev/katl/internal/vmtest"
)

type defragProofSize struct {
	DBSize      uint64 `json:"dbSize"`
	DBSizeInUse uint64 `json:"dbSizeInUse"`
}

func runEtcdDefragProof(ctx context.Context, katlctl katlctlRunner, runDir, configPath, kubeconfig string, nodes []vmtest.RunningInstalledRuntimeNode, pods []controlPlaneStaticPodReport) error {
	dir := filepath.Join(runDir, "etcd-defrag")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	containers := make(map[string]string, len(pods))
	for _, pod := range pods {
		containers[pod.Node] = pod.Container["etcd"]
	}
	runEtcd := func(ctx context.Context, node vmtest.RunningInstalledRuntimeNode, args ...string) (agent.ToolResult, error) {
		container := containers[node.Name]
		if container == "" {
			return agent.ToolResult{}, fmt.Errorf("%s has no observed etcd container", node.Name)
		}
		run := func(ctx context.Context, argv []string, _ func(int)) agent.ToolResult {
			result, err := runNodeCommandWithin(ctx, node, agent.EtcdDefragCommandTimeout, argv, 32<<10)
			if err != nil {
				return agent.ToolResult{Err: err}
			}
			return agent.ToolResult{Stdout: result.Stdout, Stderr: result.Stderr, ExitStatus: int(result.ExitStatus)}
		}
		// etcdctl's default deadline is too short for a loaded host. A later
		// flag in args overrides this one.
		return agent.RunEtcdctl(ctx, run, container, agent.LocalEtcdEndpoint, append([]string{"--command-timeout=1m"}, args...)...)
	}
	readSizes := func(ctx context.Context) (map[string]defragProofSize, error) {
		sizes := make(map[string]defragProofSize, len(nodes))
		for _, node := range nodes {
			result, err := runEtcd(ctx, node, "endpoint", "status", "--write-out=json")
			if err != nil {
				return nil, fmt.Errorf("read %s etcd database size: %w", node.Name, err)
			}
			// Observe each node's local endpoint independently of katlctl's
			// size reporting and the agent's endpoint parser.
			var entries []struct{ Status defragProofSize }
			if err := json.Unmarshal(result.Stdout, &entries); err != nil || len(entries) != 1 || entries[0].Status.DBSize == 0 || entries[0].Status.DBSizeInUse == 0 {
				return nil, fmt.Errorf("invalid %s endpoint status: %s", node.Name, result.Stdout)
			}
			sizes[node.Name] = entries[0].Status
		}
		return sizes, nil
	}

	revision, err := growEtcdDefragFixture(ctx, dir, kubeconfig)
	if err != nil {
		return err
	}
	if _, err := runEtcd(ctx, nodes[0], "compact", revision, "--physical", "--command-timeout="+agent.EtcdDefragCommandTimeout.String()); err != nil {
		return fmt.Errorf("compact fixture at revision %s: %w", revision, err)
	}
	// A physical compaction can become visible at different times on each
	// member. Wait until every backend has substantial space to reclaim.
	settle, cancel := context.WithTimeout(ctx, 45*time.Second)
	backoff := retry.NewBackoff(time.Second, 3*time.Second)
	before, err := retry.Await(settle, &backoff, func(ctx context.Context) (map[string]defragProofSize, bool, error) {
		sizes, err := readSizes(ctx)
		if err != nil {
			return nil, false, err
		}
		for _, size := range sizes {
			if size.DBSize < size.DBSizeInUse+16<<20 {
				return sizes, false, nil
			}
		}
		return sizes, true, nil
	}, nil)
	cancel()
	if err != nil {
		return fmt.Errorf("wait for compacted history on all members (%v): %w", before, err)
	}
	if err := writeTwoNodeDiagnosticJSON(filepath.Join(dir, "sizes-before.json"), before); err != nil {
		return err
	}

	probe := func() error {
		probeCtx, cancel := context.WithTimeout(ctx, 7*time.Second)
		defer cancel()
		// Use the cluster endpoint from the operator kubeconfig and make
		// a resource list, which exercises access to Kubernetes state.
		_, err := kubectlOutput(probeCtx, kubeconfig, "--request-timeout=5s", "get", "--raw", "/api/v1/namespaces/default/configmaps?limit=1")
		return err
	}
	if err := probe(); err != nil {
		return fmt.Errorf("API before defrag: %w", err)
	}
	stop, probed := make(chan struct{}), make(chan error, 1)
	go func() {
		ticker := time.NewTicker(time.Second)
		defer ticker.Stop()
		for {
			if err := probe(); err != nil {
				probed <- fmt.Errorf("API during defrag: %w", err)
				return
			}
			select {
			case <-stop:
				probed <- nil
				return
			case <-ticker.C:
			}
		}
	}()
	stdout, progress, defragErr := runProofKatlctl(ctx, katlctl, dir, "defrag", "cluster", "etcd", "defrag", "--config", configPath)
	close(stop)
	if err := errors.Join(defragErr, <-probed); err != nil {
		return fmt.Errorf("defrag: %w\n%s", err, progress)
	}
	if err := probe(); err != nil {
		return fmt.Errorf("API after defrag: %w", err)
	}

	after, err := readSizes(ctx)
	if err != nil {
		return err
	}
	if err := writeTwoNodeDiagnosticJSON(filepath.Join(dir, "sizes-after.json"), after); err != nil {
		return err
	}
	if !strings.HasPrefix(string(stdout), "etcd defrag complete members=3 reclaimed=") {
		return fmt.Errorf("all-member defrag summary: %q", stdout)
	}
	if err := verifyDefragProofSizes(progress, before, after); err != nil {
		return err
	}

	stdout, progress, err = runProofKatlctl(ctx, katlctl, dir, "repeat", "cluster", "etcd", "defrag", "--config", configPath)
	if err != nil || !strings.HasPrefix(string(stdout), "etcd defrag complete members=3 reclaimed=") {
		return fmt.Errorf("repeat defrag: %v\n%s\n%s", err, stdout, progress)
	}
	stdout, stderr, err := runProofKatlctl(ctx, katlctl, dir, "members", "cluster", "etcd", "members", "--config", configPath, "--output", "json")
	if err != nil {
		return fmt.Errorf("inspect member sizes: %w\n%s", err, stderr)
	}
	var report struct {
		Etcd agentapi.EtcdStatus `json:"etcd"`
	}
	if err := json.Unmarshal(stdout, &report); err != nil {
		return err
	}
	for _, node := range nodes {
		member := etcdStatusMember(&report.Etcd, node.Name)
		if member.GetDbSizeBytes() == 0 || member.GetDbSizeInUseBytes() == 0 {
			return fmt.Errorf("members reports no sizes for %s", node.Name)
		}
	}
	stdout, progress, err = runProofKatlctl(ctx, katlctl, dir, "single", "cluster", "etcd", "defrag", "cp-2", "--config", configPath)
	if err != nil || strings.Count(progress, " status=done ") != 1 ||
		!strings.Contains(progress, "etcd defrag node=cp-2 status=done ") ||
		!strings.HasPrefix(string(stdout), "etcd defrag complete members=1 reclaimed=") {
		return fmt.Errorf("single-member defrag: %v\n%s\n%s", err, stdout, progress)
	}
	return runEtcdNoSpaceProof(ctx, katlctl, dir, configPath, kubeconfig, nodes, containers, runEtcd, readSizes)
}

// etcdProofQuota is small enough to fill with a few hundred configmap updates.
const etcdProofQuota = 32 << 20

// etcdProofBulkObjects ConfigMaps of 900 KiB outgrow a quota set
// etcdProofQuotaHeadroom above the cluster's own data. More would strain the
// memory of the small control planes.
const (
	etcdProofBulkObjects   = 6
	etcdProofQuotaHeadroom = 3 << 20
)

// runEtcdNoSpaceProof fills etcd past a lowered space quota and recovers it
// through katlctl. It restores the static pods for the proofs that follow.
func runEtcdNoSpaceProof(
	ctx context.Context,
	katlctl katlctlRunner,
	dir, configPath, kubeconfig string,
	nodes []vmtest.RunningInstalledRuntimeNode,
	containers map[string]string,
	runEtcd func(context.Context, vmtest.RunningInstalledRuntimeNode, ...string) (agent.ToolResult, error),
	readSizes func(context.Context) (map[string]defragProofSize, error),
) (err error) {
	const manifest = "/etc/kubernetes/manifests/etcd.yaml"
	flag := "--quota-backend-bytes=" + strconv.Itoa(etcdProofQuota)
	// Restart one member at a time so the cluster keeps quorum.
	editQuota := func(old, new string) error {
		for _, node := range nodes {
			previous := containers[node.Name]
			result, err := runNodeCommand(ctx, node, []string{"systemd-run", "--quiet", "--collect", "--wait", "--pipe", "/bin/sh", "-c", "cat " + manifest}, 64<<10)
			if err != nil || result.ExitStatus != 0 || !strings.Contains(string(result.Stdout), old) {
				return fmt.Errorf("read %s etcd manifest: %v %s", node.Name, err, result.GetStderr())
			}
			contents := base64.StdEncoding.EncodeToString([]byte(strings.Replace(string(result.Stdout), old, new, 1)))
			// Rename into place so kubelet never reads a partial manifest.
			script := "echo " + contents + " | base64 -d > /etc/kubernetes/etcd-vmtest.yaml && mv /etc/kubernetes/etcd-vmtest.yaml " + manifest
			result, err = runNodeCommand(ctx, node, []string{"systemd-run", "--quiet", "--collect", "--wait", "--pipe", "/bin/sh", "-c", script}, 4<<10)
			if err != nil || result.ExitStatus != 0 {
				return fmt.Errorf("write %s etcd manifest: %v %s", node.Name, err, result.GetStderr())
			}
			wait, cancel := context.WithTimeout(ctx, 3*time.Minute)
			backoff := retry.NewBackoff(time.Second, 5*time.Second)
			_, err = retry.Await(wait, &backoff, func(ctx context.Context) (struct{}, bool, error) {
				result, err := runNodeCommand(ctx, node, []string{"crictl", "ps", "--name", "etcd", "--state", "Running", "--quiet"}, 4<<10)
				if err != nil {
					return struct{}{}, false, nil
				}
				fields := strings.Fields(string(result.Stdout))
				if len(fields) != 1 || fields[0] == previous {
					return struct{}{}, false, nil
				}
				containers[node.Name] = fields[0]
				// A linearizable read proves quorum and, unlike the health
				// check, succeeds under NOSPACE.
				_, err = runEtcd(ctx, node, "get", "health")
				return struct{}{}, err == nil, nil
			}, nil)
			cancel()
			if err != nil {
				return fmt.Errorf("wait for %s etcd to restart: %w", node.Name, err)
			}
		}
		return nil
	}
	const command = "    - etcd\n"
	lowered := command + "    - " + flag + "\n"
	if err := editQuota(command, lowered); err != nil {
		return err
	}
	// The proof lowers the quota again later, so restore whichever is current.
	defer func() {
		err = errors.Join(err, editQuota(lowered, command))
	}()

	patchPath := filepath.Join(dir, "nospace-patch.json")
	write := func(value string) error {
		if err := os.WriteFile(patchPath, []byte(`{"data":{"payload":"`+value+`"}}`), 0o600); err != nil {
			return err
		}
		_, err := kubectlOutput(ctx, kubeconfig, "--request-timeout=10s", "-n", "default", "patch", "configmap", "etcd-defrag-fixture", "--type=merge", "--patch-file", patchPath)
		return err
	}
	payload := strings.Repeat("y", 256<<10-3)
	// A write can also fail because a loaded host is slow, so the alarm itself
	// decides when etcd is full.
	full := false
	var lastErr error
	for i := 0; !full && i < 2*etcdProofQuota/len(payload); i++ {
		if err := write(fmt.Sprintf("%03d%s", i, payload)); err != nil {
			alarms, alarmErr := runEtcd(ctx, nodes[0], "alarm", "list")
			lastErr = errors.Join(err, alarmErr)
			full = strings.Contains(string(alarms.Stdout), "NOSPACE")
		}
	}
	if !full {
		return fmt.Errorf("etcd raised no NOSPACE alarm past its lowered quota, last error: %v", lastErr)
	}

	// A loaded host can make an etcd call outlast its deadline, which katlctl
	// answers with a rerun.
	rerun := func(label string, args ...string) (stdout []byte, progress string, err error) {
		settle, cancel := context.WithTimeout(ctx, 5*time.Minute)
		defer cancel()
		backoff := retry.NewBackoff(5*time.Second, 30*time.Second)
		_, waitErr := retry.Await(settle, &backoff, func(context.Context) (struct{}, bool, error) {
			stdout, progress, err = runProofKatlctl(ctx, katlctl, dir, label, args...)
			slow := strings.Contains(progress, "timed out") || strings.Contains(progress, "context deadline exceeded")
			return struct{}{}, err == nil || !slow, nil
		}, nil)
		return stdout, progress, errors.Join(err, waitErr)
	}
	_, progress, err := rerun("nospace-single", "cluster", "etcd", "defrag", "cp-2", "--config", configPath)
	if err == nil || !strings.Contains(progress, "cannot be limited to one member") {
		return fmt.Errorf("single-member defrag under NOSPACE: %v\n%s", err, progress)
	}
	stdout, progress, err := rerun("nospace", "cluster", "etcd", "defrag", "--config", configPath)
	if err != nil || !strings.Contains(string(stdout), "cleared-alarm=NOSPACE") || !strings.Contains(progress, "compacted revision=") {
		return fmt.Errorf("NOSPACE recovery: %v\n%s\n%s", err, stdout, progress)
	}
	alarms, err := runEtcd(ctx, nodes[0], "alarm", "list")
	if err != nil || strings.TrimSpace(string(alarms.Stdout)) != "" {
		return fmt.Errorf("alarms after recovery: %v %s", err, alarms.Stdout)
	}
	sizes, err := readSizes(ctx)
	if err != nil {
		return err
	}
	for name, size := range sizes {
		if size.DBSize >= etcdProofQuota/2 {
			return fmt.Errorf("%s database is %d bytes after recovery", name, size.DBSize)
		}
	}
	// kube-apiserver can take a moment to accept writes again.
	awaitWrite := func(value string) error {
		settle, cancel := context.WithTimeout(ctx, time.Minute)
		defer cancel()
		backoff := retry.NewBackoff(time.Second, 5*time.Second)
		_, err := retry.Await(settle, &backoff, func(context.Context) (struct{}, bool, error) {
			err := write(value)
			return struct{}{}, err == nil, err
		}, func(error) bool { return true })
		return err
	}
	if err := awaitWrite("recovered"); err != nil {
		return fmt.Errorf("write after recovery: %w", err)
	}

	// Hold more live data than a lower quota, which compaction cannot discard.
	sizes, err = readSizes(ctx)
	if err != nil {
		return err
	}
	var overfullQuota uint64
	for _, size := range sizes {
		overfullQuota = max(overfullQuota, size.DBSize+etcdProofQuotaHeadroom)
	}
	bulkPath := filepath.Join(dir, "nospace-bulk")
	if err := os.WriteFile(bulkPath, []byte(strings.Repeat("z", 900<<10)), 0o600); err != nil {
		return err
	}
	var bulk []string
	for i := range etcdProofBulkObjects {
		name := fmt.Sprintf("etcd-quota-bulk-%02d", i)
		if _, err := kubectlOutput(ctx, kubeconfig, "-n", "default", "create", "configmap", name, "--from-file=payload="+bulkPath); err != nil {
			return err
		}
		bulk = append(bulk, name)
	}
	previous := lowered
	lowered = command + "    - --quota-backend-bytes=" + strconv.FormatUint(overfullQuota, 10) + "\n"
	if err := editQuota(previous, lowered); err != nil {
		return err
	}
	if err := write("over quota"); err == nil {
		return errors.New("etcd accepted a write past its lowered quota")
	}
	_, progress, err = rerun("nospace-overfull", "cluster", "etcd", "defrag", "--config", configPath)
	if err == nil || !strings.Contains(progress, "does not fit the quota") || !strings.Contains(progress, "with kubectl") {
		return fmt.Errorf("NOSPACE recovery of data past quota: %v\n%s", err, progress)
	}
	if _, err := kubectlOutput(ctx, kubeconfig, append([]string{"-n", "default", "delete", "configmap"}, bulk...)...); err != nil {
		return fmt.Errorf("delete objects under NOSPACE: %w", err)
	}
	stdout, progress, err = rerun("nospace-freed", "cluster", "etcd", "defrag", "--config", configPath)
	if err != nil || !strings.Contains(string(stdout), "cleared-alarm=NOSPACE") {
		return fmt.Errorf("NOSPACE recovery after deleting objects: %v\n%s\n%s", err, stdout, progress)
	}
	if err := awaitWrite("freed"); err != nil {
		return fmt.Errorf("write after deleting objects: %w", err)
	}
	return nil
}

func growEtcdDefragFixture(ctx context.Context, dir, kubeconfig string) (string, error) {
	const name = "etcd-defrag-fixture"
	patchPath := filepath.Join(dir, "configmap-patch.json")
	payload := strings.Repeat("x", (256<<10)-3)
	if _, err := kubectlOutput(ctx, kubeconfig, "-n", "default", "create", "configmap", name); err != nil {
		return "", err
	}
	var revision string
	for i := range 200 {
		// Give each value distinct contents so every update adds MVCC history.
		patch := fmt.Sprintf(`{"data":{"payload":"%03d%s"}}`, i, payload)
		if err := os.WriteFile(patchPath, []byte(patch), 0o600); err != nil {
			return "", err
		}
		out, err := kubectlOutput(ctx, kubeconfig, "-n", "default", "patch", "configmap", name, "--type=merge", "--patch-file", patchPath, "-o", "jsonpath={.metadata.resourceVersion}")
		if err != nil {
			return "", err
		}
		revision = strings.TrimSpace(string(out))
	}
	if value, err := strconv.ParseUint(revision, 10, 64); err != nil || value == 0 {
		return "", fmt.Errorf("invalid fixture resource version %q", revision)
	}
	return revision, nil
}

func verifyDefragProofSizes(progress string, before, after map[string]defragProofSize) error {
	reported := make(map[string][2]uint64, len(before))
	for _, line := range strings.Split(progress, "\n") {
		if !strings.HasPrefix(line, "etcd defrag node=") || !strings.Contains(line, " status=done ") {
			continue
		}
		var name string
		var sizes [2]uint64
		var reclaimed uint64
		if _, err := fmt.Sscanf(line, "etcd defrag node=%s status=done before=%d after=%d reclaimed=%d", &name, &sizes[0], &sizes[1], &reclaimed); err != nil {
			return fmt.Errorf("parse defrag progress %q: %w", line, err)
		}
		if _, exists := reported[name]; exists || sizes[0] <= sizes[1] || sizes[0]-sizes[1] != reclaimed {
			return fmt.Errorf("invalid defrag result %q", line)
		}
		reported[name] = sizes
	}
	if len(reported) != len(before) {
		return fmt.Errorf("defrag reported %d members, expected %d", len(reported), len(before))
	}
	for name, initial := range before {
		final := after[name]
		if final.DBSize == 0 || final.DBSize >= initial.DBSize {
			return fmt.Errorf("%s database did not shrink: before=%d after=%d", name, initial.DBSize, final.DBSize)
		}
		// Lease and controller writes can allocate pages between samples.
		// Allow up to 1 MiB of growth on either side of the command's reads.
		sizes := reported[name]
		if sizes[0] < initial.DBSize || sizes[0]-initial.DBSize > 1<<20 ||
			sizes[1] > final.DBSize || final.DBSize-sizes[1] > 1<<20 {
			return fmt.Errorf("%s reported sizes %v disagree with local endpoint observations %d and %d", name, sizes, initial.DBSize, final.DBSize)
		}
	}
	return nil
}
