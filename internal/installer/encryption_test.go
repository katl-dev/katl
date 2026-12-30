package installer

import (
	"context"
	"errors"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/katl-dev/katl/internal/installer/discovery"
	"github.com/katl-dev/katl/internal/installer/katlosimage"
	installstatus "github.com/katl-dev/katl/internal/installer/status"
	"github.com/katl-dev/katl/internal/recoverykey"
)

type noTPMCommands struct{ NoopCommandRunner }

func (r *noTPMCommands) Run(ctx context.Context, name string, args ...string) error {
	if name == "systemd-creds" {
		return errors.New("TPM2 support is not available")
	}
	return r.NoopCommandRunner.Run(ctx, name, args...)
}

func TestRunnerRefusesEncryptionBeforeMutation(t *testing.T) {
	key, err := recoverykey.Parse("cbdefghi-jklnrtuv-cbdefghi-jklnrtuv-cbdefghi-jklnrtuv-cbdefghi-jklnrtuv")
	if err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		name string
		keys map[string]recoverykey.Key
		want string
	}{
		{name: "no usable TPM", keys: map[string]recoverykey.Key{recoverykey.StateVolume: key}, want: "node lab-node-01 requests encrypted storage, but it has no usable TPM2 device"},
		{name: "no recovery key", want: "run katlctl install apply"},
	} {
		t.Run(test.name, func(t *testing.T) {
			path := writeManifest(t)
			data, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			data = []byte(strings.Replace(string(data), `"targetDisk": {`, `"state": {"encryption": {"type": "luks2", "unlock": {"tpm2": {}}}}, "targetDisk": {`, 1))
			if err := os.WriteFile(path, data, 0o600); err != nil {
				t.Fatal(err)
			}
			commands := &noTPMCommands{}
			store := &MemoryStateStore{}
			install := &Context{
				ManifestPath:   path,
				TargetRoot:     t.TempDir(),
				Commands:       commands,
				Store:          store,
				KatlosResolver: &recordingKatlosResolver{payload: encryptionCapablePayload(t)},
				Discovery:      &sequenceDiscoverySource{facts: []discovery.HardwareFacts{planningFacts(), planningFacts(), planningFacts()}},
				RecoveryKeys:   test.keys,
				encryptionDir:  t.TempDir(),
			}
			plan := Plan{loadManifestStep{}, collectHardwareFactsStep{}, verifyKatlosImageStep{}, planInstallStep{}, prepareDiskStep{}}

			err = NewRunner(plan, install).Run(context.Background())

			if !errors.Is(err, ErrInstallRefused) || !strings.Contains(err.Error(), test.want) || !strings.Contains(err.Error(), "Nothing was changed on this node.") {
				t.Fatalf("Run() error = %v, want a refusal saying %q", err, test.want)
			}
			if i := slices.IndexFunc(commands.Calls, func(call CommandCall) bool { return call.Name == "wipefs" || call.Name == "systemd-repart" }); i >= 0 {
				t.Fatalf("disk command %v ran", commands.Calls[i])
			}
			status := store.Statuses[len(store.Statuses)-1]
			if status.State != installstatus.StateInstallRefused || status.DestructiveMutation {
				t.Fatalf("status = %#v, want a refusal that can be retried", status)
			}
		})
	}
}

// encryptionCapablePayload is planningPayload with a runtime that can open
// encrypted storage.
func encryptionCapablePayload(t *testing.T) katlosimage.Payload {
	t.Helper()
	payload, runtime := planningPayload(), runtimeCapabilityFixture(t, map[string]string{"usr/lib/katl/target-facts.json": `{"schemaVersion":2,"capabilities":{"node":["storage-encryption-v1"]}}`})
	payload.Root, payload.Runtime.Path = runtime.Root, runtime.Runtime.Path
	return payload
}
