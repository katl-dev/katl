package kubeletstartup

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"

	"github.com/katl-dev/katl/internal/bootid"
	"github.com/katl-dev/katl/internal/generation"
	"github.com/katl-dev/katl/internal/persistedrecord"
)

const recordPath = "/run/katl/kubelet-startup.json"

// ErrReportPending means Kubernetes still holds a Node report from before the
// current kubelet invocation, as it does right after kubelet starts or the node
// boots. The current invocation resolves it by posting its next Node status.
var ErrReportPending = errors.New("waiting for a Node health report from the current kubelet invocation")

// Record binds second-precision Node reports to a kubelet service invocation.
// It is ephemeral: every invocation replaces its predecessor's boundary.
type Record struct {
	InvocationID  string    `json:"invocationID"`
	BootID        string    `json:"bootID"`
	ConfextTarget string    `json:"confextTarget"`
	NotBefore     time.Time `json:"notBefore"`
}

// Prepare runs in ExecStartPre, after the previous invocation has stopped.
// Ordinary realtime ordering across invocations is required; native Node
// timestamps cannot establish process freshness across arbitrary clock steps.
func Prepare(ctx context.Context, root, invocationID string) (Record, error) {
	if err := ctx.Err(); err != nil {
		return Record{}, err
	}
	if err := validateInvocation(invocationID); err != nil {
		return Record{}, err
	}
	boot, err := readBootID(root)
	if err != nil {
		return Record{}, err
	}
	confext, err := confextTarget(root)
	if err != nil {
		return Record{}, err
	}
	start := time.Now()
	boundary := start.Truncate(time.Second).Add(time.Second)
	// Separate the old process's reports from the new process's first report
	// without depending on the operator's nodeStatusReportFrequency.
	timer := time.NewTimer(time.Until(boundary))
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return Record{}, ctx.Err()
	case <-timer.C:
	}
	if err := ctx.Err(); err != nil {
		return Record{}, err
	}
	now := time.Now()
	wallElapsed := time.Duration(now.UnixNano() - start.UnixNano())
	step := wallElapsed - now.Sub(start)
	if now.Before(boundary) || step > 100*time.Millisecond || step < -100*time.Millisecond {
		return Record{}, fmt.Errorf("clock changed while preparing kubelet startup; synchronize the node clock and restart kubelet")
	}
	record := Record{InvocationID: invocationID, BootID: boot, ConfextTarget: confext, NotBefore: boundary.UTC()}
	if err := record.write(root); err != nil {
		return Record{}, err
	}
	return record, nil
}

func (r Record) write(root string) error {
	data, err := json.Marshal(r)
	if err != nil {
		return err
	}
	path := rooted(root, recordPath)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	// A reader must see either the old complete invocation or the new complete
	// invocation. A mismatch with systemd never authorizes startup completion.
	return persistedrecord.WriteFileAtomic(path, data, 0o600)
}

func Read(root string) (Record, error) {
	data, err := os.ReadFile(rooted(root, recordPath))
	if err != nil {
		return Record{}, fmt.Errorf("read kubelet startup evidence: %w", err)
	}
	var record Record
	if err := json.Unmarshal(data, &record); err != nil {
		return Record{}, fmt.Errorf("decode kubelet startup evidence: %w", err)
	}
	if err := record.validate(); err != nil {
		return Record{}, err
	}
	return record, nil
}

// Verify checks a native report against the service invocation being observed.
// Callers must also verify that this invocation remains active after probing.
func (r Record) Verify(root, invocationID, nodeBootID string, heartbeat, now time.Time) error {
	if err := r.validate(); err != nil {
		return err
	}
	boot, err := readBootID(root)
	if err != nil {
		return err
	}
	if r.InvocationID != invocationID || r.BootID != boot {
		return fmt.Errorf("kubelet startup evidence belongs to another invocation or boot")
	}
	if nodeBootID != boot || heartbeat.IsZero() || heartbeat.Before(r.NotBefore) {
		return ErrReportPending
	}
	if now.Before(r.NotBefore) || heartbeat.After(now) {
		return fmt.Errorf("Node health report is future-dated; synchronize the node clock and restart kubelet")
	}
	return nil
}

// ConfextChanged reports whether kubelet started before the mounted node
// configuration changed, requiring its static-pod watcher to be rebound.
func (r Record) ConfextChanged(root string) (bool, error) {
	target, err := confextTarget(root)
	return target != r.ConfextTarget, err
}

// Inputs is what kubelet reads at startup from the node configuration in /etc,
// as one mounted configuration holds it. Its static-pod watcher is not among
// them: it watches writable state that stays bound at /etc/kubernetes when the
// configuration is remounted.
type Inputs struct {
	confextTarget string
	digest        [sha256.Size]byte
}

// ReadInputs reads the kubelet inputs of the mounted node configuration.
func ReadInputs(root string) (Inputs, error) {
	target, err := confextTarget(root)
	if err != nil {
		return Inputs{}, err
	}
	// The unit itself comes from the Kubernetes payload and no node
	// configuration may replace it, but its environment file and drop-ins can
	// arrive through /etc.
	const dropIns = "/etc/systemd/system/kubelet.service.d"
	entries, err := os.ReadDir(rooted(root, dropIns))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return Inputs{}, err
	}
	paths := []string{"/etc/sysconfig/kubelet"}
	for _, entry := range entries {
		paths = append(paths, path.Join(dropIns, entry.Name()))
	}
	hash := sha256.New()
	for _, name := range paths {
		data, err := os.ReadFile(rooted(root, name))
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return Inputs{}, err
		}
		fmt.Fprintf(hash, "%q %d\n%s", name, len(data), data)
	}
	return Inputs{confextTarget: target, digest: [sha256.Size]byte(hash.Sum(nil))}, nil
}

// Retain records that a running kubelet is still current after a change of the
// mounted node configuration that left its inputs as before. A kubelet that
// was already behind before the change, or whose inputs changed, keeps its
// record and so still counts as needing a restart. The caller vouches that the
// change concerns nothing kubelet reads beyond Inputs.
func Retain(root string, before Inputs) error {
	record, err := Read(root)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	after, err := ReadInputs(root)
	if err != nil {
		return err
	}
	if record.ConfextTarget != before.confextTarget || after.digest != before.digest {
		return nil
	}
	record.ConfextTarget = after.confextTarget
	// A kubelet that starts between the read and this write loses its own
	// record; its invocation then differs, which restarts it again.
	return record.write(root)
}

func validateInvocation(id string) error {
	if len(id) != 32 || strings.Trim(id, "0123456789abcdef") != "" {
		return fmt.Errorf("kubelet startup requires a systemd invocation ID")
	}
	return nil
}

func (r Record) validate() error {
	if err := validateInvocation(r.InvocationID); err != nil {
		return err
	}
	if r.BootID == "" || r.ConfextTarget == "" || r.NotBefore.IsZero() || r.NotBefore.Nanosecond() != 0 {
		return fmt.Errorf("incomplete kubelet startup evidence")
	}
	return nil
}

func readBootID(root string) (string, error) {
	return bootid.Read(root)
}

func confextTarget(root string) (string, error) {
	return os.Readlink(rooted(root, filepath.Join(generation.DefaultConfextsActivationDir, generation.GeneratedConfextName)))
}

func rooted(root, path string) string {
	return filepath.Join(root, strings.TrimPrefix(path, "/"))
}
