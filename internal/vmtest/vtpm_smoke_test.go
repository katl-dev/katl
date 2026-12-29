package vmtest

import (
	"context"
	"strings"
	"testing"
	"time"
)

// TestVTPMSurvivesPowerCycle checks that a VM's emulated TPM keeps its keys
// across a power cut and across boots of separate domains that share it, and
// that a new TPM does not have them. A secret sealed to the TPM alone is the
// evidence: only the TPM that sealed it can unseal it.
func TestVTPMSurvivesPowerCycle(t *testing.T) {
	if !DefaultOptions().Enabled {
		t.Skip("run with scripts/vmtest-run")
	}
	const scenario = "installed-runtime-vtpm"
	run, ok := installedRuntimeWorldRunFor(t, scenario, NodeSpec{Name: "cp-1", Role: ControlPlane})
	if !ok {
		t.Fatal("run this test with a vmtest world")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Minute)
	defer cancel()
	tpm := NewTPM(t, run.Config.VM.LibvirtURI)
	run.Config.VM.TPM = tpm
	run.Config.VM.Timeout = 10 * time.Minute

	const (
		secret  = "sealed-to-this-tpm"
		plain   = "/var/lib/katl/test-artifacts/vtpm-secret"
		sealed  = "/var/lib/katl/test-artifacts/vtpm-sealed"
		keyName = "vtpm"
	)
	var blob string
	// boot runs journey on a boot of a newly defined domain, then removes it.
	// Each boot starts from a fresh disk, so only the TPM carries over.
	boot := func(label string, journey func(node RunningInstalledRuntimeNode)) {
		t.Helper()
		result, err := run.Runner.Plan(Scenario{Name: scenario + "-" + label})
		if err != nil {
			t.Fatal(err)
		}
		node, err := StartInstalledRuntimeNode(ctx, result, InstalledRuntimeNodeConfig{
			Name: run.Node.Name, Runtime: run.Config,
		}, VMRunner{})
		if err != nil {
			t.Fatal(err)
		}
		defer func() {
			if t.Failed() {
				_ = node.StopFailure("vTPM check failed")
			} else if err := node.Stop(); err != nil && err != context.Canceled {
				t.Errorf("stop installed node: %v", err)
			}
		}()
		journey(node)
	}
	// unseal returns what the node's TPM decrypts the sealed secret to.
	unseal := func(node RunningInstalledRuntimeNode, phase string) (string, int32) {
		t.Helper()
		client, guest := vtpmGuest(t, ctx, node)
		defer client.Close()
		writeGuestFile(t, ctx, guest, sealed, []byte(blob), 0o600)
		record, err := guest.RunCommand(ctx, GuestCommandRequest{
			Name: phase, Argv: []string{"systemd-creds", "decrypt", "--name=" + keyName, sealed, "-"},
			Timeout: 2 * time.Minute, AllowFailure: true,
		})
		if err != nil {
			t.Fatalf("%s: %v", phase, err)
		}
		return readFile(t, record.Stdout), record.ExitStatus
	}
	requireUnsealed := func(node RunningInstalledRuntimeNode, phase string) {
		t.Helper()
		if output, status := unseal(node, phase); status != 0 || output != secret {
			t.Fatalf("%s exited %d with %q, want the sealed secret", phase, status, output)
		}
	}

	boot("seal", func(node RunningInstalledRuntimeNode) {
		client, guest := vtpmGuest(t, ctx, node)
		writeGuestFile(t, ctx, guest, plain, []byte(secret), 0o600)
		blob = guestCommandOutput(t, ctx, guest, "seal", "systemd-creds", "encrypt", "--with-key=tpm2", "--tpm2-pcrs=", "--name="+keyName, plain, "-")
		client.Close()
		if strings.TrimSpace(blob) == "" {
			t.Fatal("seal produced no credential")
		}
		requireUnsealed(node, "unseal-after-seal")

		cycled, err := node.PowerCycle(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if err := cycled.handle.CheckAgent(); err != nil {
			t.Fatal(err)
		}
		requireUnsealed(cycled, "unseal-after-power-cycle")
	})
	boot("redefined", func(node RunningInstalledRuntimeNode) {
		requireUnsealed(node, "unseal-after-redefine")
	})
	if err := tpm.Clear(ctx); err != nil {
		t.Fatal(err)
	}
	boot("new-tpm", func(node RunningInstalledRuntimeNode) {
		if output, status := unseal(node, "unseal-with-new-tpm"); status == 0 || strings.Contains(output, secret) {
			t.Fatalf("unseal with a new TPM exited %d with %q, want a refusal", status, output)
		}
	})
}

func vtpmGuest(t *testing.T, ctx context.Context, node RunningInstalledRuntimeNode) (*AgentClient, *GuestControl) {
	t.Helper()
	client, err := DialAgent(ctx, node.VSock.GuestCID, node.VSock.Port, node.Result.Artifacts.VSockTranscript)
	if err != nil {
		t.Fatal(err)
	}
	return client, NewGuestControl(node.Result, client)
}
