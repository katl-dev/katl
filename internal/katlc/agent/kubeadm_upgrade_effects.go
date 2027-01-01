package agent

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"

	"github.com/katl-dev/katl/internal/installer/operation"
)

// A Kubernetes upgrade holds runtime state that only its executor would give
// back: the kubelet activation gate, a stopped kubelet, the paused managed API
// endpoint, and a kubelet API handoff to a peer with its copied credentials. The
// gate is installed before the others and removed after them, so its drop-in
// shows that the node still holds them.
const (
	upgradeGateUnit          = "kubelet.service.d/20-katl-upgrade-gate.conf"
	upgradeHandoffDropIn     = "/run/systemd/system/kubelet.service.d/25-katl-upgrade-api-handoff.conf"
	upgradeGateReleaseFailed = "release-failed"
	upgradeReleaseTimeout    = 2 * time.Minute
	kubeadmPeerConfigName    = "kubeadm-peer.conf"
	kubeletPeerConfigName    = "kubelet-peer.conf"
)

// releaseUpgradeRuntime returns kubelet and the managed endpoint to service for
// an upgrade that will not finish. It leaves the Kubernetes payload as it is, and
// the endpoint advertiser takes the address only once the local API server is
// ready. Repeating it is safe, and a failed release keeps the gate drop-in so
// that the next agent start repeats it. A drop-in that cannot be read for its
// token is removed first instead.
func (e *Executor) releaseUpgradeRuntime(ctx context.Context) error {
	gate := rootedRuntimePath(e.Root, "/run/systemd/system/"+upgradeGateUnit)
	token, held, readErr := readUpgradeGate(gate)
	if !held {
		return readErr
	}
	if readErr != nil {
		log.Printf("remove unreadable kubelet upgrade gate: %v", readErr)
	}
	ctx, cancel := context.WithTimeout(ctx, upgradeReleaseTimeout)
	defer cancel()
	commands := toolCommands{run: e.toolRunner()}

	// The token satisfies the gate, so kubelet can start while the drop-in
	// still marks the release as unfinished.
	tokenPath := rootedRuntimePath(e.Root, token)
	var gateErr error
	if token == "" {
		gateErr = os.Remove(gate)
	} else {
		if err := os.MkdirAll(filepath.Dir(tokenPath), 0o700); err != nil {
			return err
		}
		if err := os.WriteFile(tokenPath, nil, 0o600); err != nil {
			return err
		}
	}
	if err := os.Remove(rootedRuntimePath(e.Root, upgradeHandoffDropIn)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err := commands.Run(ctx, "systemctl", "daemon-reload"); err != nil {
		return err
	}
	// Restart rather than start: a running kubelet may still hold the handoff.
	kubeletErr := commands.Run(ctx, "systemctl", "restart", "kubelet.service")
	endpointErr := resumeManagedEndpoint(ctx, e.Root, e.toolRunner())
	if err := errors.Join(gateErr, kubeletErr, endpointErr); err != nil || token == "" {
		return err
	}

	if err := errors.Join(os.Remove(gate), os.Remove(tokenPath)); err != nil {
		return err
	}
	return commands.Run(ctx, "systemctl", "daemon-reload")
}

// toolCommands turns a failed tool result into an error that names the command.
type toolCommands struct{ run ToolRunner }

func (c toolCommands) Run(ctx context.Context, name string, args ...string) error {
	result := c.run(ctx, append([]string{name}, args...), nil)
	if result.Err != nil || result.ExitStatus != 0 {
		return fmt.Errorf("%s: %s", name, toolFailure(result))
	}
	return nil
}

// readUpgradeGate returns the release token that an installed gate drop-in
// waits for. A drop-in that exists is held even when no token can be read from
// it.
func readUpgradeGate(dropIn string) (token string, held bool, err error) {
	data, err := os.ReadFile(dropIn)
	if errors.Is(err, os.ErrNotExist) {
		return "", false, nil
	}
	if err != nil {
		return "", true, err
	}
	for line := range strings.Lines(string(data)) {
		if token, ok := strings.CutPrefix(strings.TrimSpace(line), "ConditionPathExists="); ok && path.IsAbs(token) {
			return token, true, nil
		}
	}
	return "", true, fmt.Errorf("kubelet upgrade gate %s names no release token", dropIn)
}

// rebootToRelease starts the next action of an upgrade whose release failed. A
// reboot clears the gate, the handoff and the pause.
func rebootToRelease(node string) string {
	command := "katlctl node reboot"
	if node != "" {
		command += " " + node
	}
	return "kubelet or the managed API endpoint could not be restored: run '" + command + "', then "
}

// releaseStoppedUpgrade releases what an upgrade held when the agent stopped.
// It runs at agent start, when no executor is left to finish one. A failure is
// recorded so that the operation's next action asks for a reboot.
func (e *Executor) releaseStoppedUpgrade(ctx context.Context) {
	gate := rootedRuntimePath(e.Root, "/run/systemd/system/"+upgradeGateUnit)
	token, held, _ := readUpgradeGate(gate)
	releaseErr := e.releaseUpgradeRuntime(ctx)
	if releaseErr == nil {
		return
	}
	log.Printf("release interrupted Kubernetes upgrade: %v", releaseErr)
	if !held || token == "" {
		return
	}
	id := path.Base(path.Dir(token))
	record, err := e.Store.Read(id)
	if err != nil || record.Terminal || record.KubeadmUpgradeEvidence == nil {
		return
	}
	if _, err := e.update(id, "upgrade-release-failed", "upgrade-release-failed", func(current operation.OperationRecord) (operation.OperationRecord, error) {
		current.KubeadmUpgradeEvidence.KubeletGateState = upgradeGateReleaseFailed
		current.UpdatedAt = e.clock()
		return current, nil
	}); err != nil {
		log.Printf("record failed release of operation %s: %v", id, err)
	}
}

// removePeerKubeconfigs deletes the copied credentials that a stopped upgrade
// left. It runs at agent start, so every operation holding one has ended or has
// no executor.
func removePeerKubeconfigs(root string) error {
	var removeErr error
	for _, name := range []string{kubeadmPeerConfigName, kubeletPeerConfigName} {
		matches, err := filepath.Glob(rootedRuntimePath(root, path.Join("/var/lib/katl/operations", "*", name)))
		if err != nil {
			return err
		}
		for _, match := range matches {
			if err := os.Remove(match); err != nil && !errors.Is(err, os.ErrNotExist) {
				removeErr = errors.Join(removeErr, err)
			}
		}
	}
	return removeErr
}
