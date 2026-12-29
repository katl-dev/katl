package vmtest

import (
	"context"
	"slices"
	"testing"
	"time"
)

// TestOfflineDiskSearch checks that a search of the powered-off disk finds what
// the guest wrote to it in plaintext.
func TestOfflineDiskSearch(t *testing.T) {
	ctx, result, node := startConsoleDiskNode(t, "installed-runtime-disk-search")
	stopped := false
	defer func() {
		if !stopped {
			_ = node.StopFailure("offline disk search failed")
		}
	}()
	client, guest := dialConsoleDiskNode(t, ctx, node)
	defer client.Close()

	const canary = "katl-plaintext-disk-canary"
	const source = "/var/lib/katl/test-artifacts/disk-canary"
	writeGuestFile(t, ctx, guest, source, []byte(canary), 0o600)
	guestCommand(t, ctx, guest, "write-canary", "dd", "if="+source, "of=/dev/disk/by-id/virtio-katl-canary", "conv=fsync")
	client.Close()
	stopped = true
	if err := node.Stop(); err != nil && err != context.Canceled {
		t.Fatalf("stop installed node: %v", err)
	}
	disk := result.Disks[0]
	found, err := SearchDisk(ctx, disk.HostPath, disk.Format, []byte(canary), []byte("katl-never-written"))
	if err != nil {
		t.Fatal(err)
	}
	if want := []bool{true, false}; !slices.Equal(found, want) {
		t.Fatalf("SearchDisk() = %v, want %v", found, want)
	}
}

// TestConsoleInput checks that a password typed at the serial console reaches
// the program that prompted for it.
//
// It is not registered in cmd/katl-vmtest-plan: input typed at a password
// prompt can be lost (#1775).
func TestConsoleInput(t *testing.T) {
	ctx, _, node := startConsoleDiskNode(t, "installed-runtime-console-input")
	defer func() {
		if t.Failed() {
			_ = node.StopFailure("console input check failed")
			return
		}
		if err := node.Stop(); err != nil && err != context.Canceled {
			t.Errorf("stop installed node: %v", err)
		}
	}()
	client, guest := dialConsoleDiskNode(t, ctx, node)
	defer client.Close()

	// A login or debug shell on the serial line would compete for the input. The
	// pattern matches no unit on an image without the debug shell.
	guestCommand(t, ctx, guest, "stop-getty", "systemctl", "stop", "serial-getty@ttyS0.service", "katl-vmtest-debug-shell.*")
	const prompt, answer = "katl-console-test", "typed-at-the-console"
	mark := node.handle.ConsoleMark()
	type reply struct {
		record GuestCommandArtifact
		err    error
	}
	replied := make(chan reply, 1)
	go func() {
		record, err := guest.RunCommand(ctx, GuestCommandRequest{
			Name: "ask-password", Timeout: 2 * time.Minute,
			Argv: []string{"systemd-run", "--wait", "--pipe", "--collect", "--quiet", "systemd-ask-password", "--timeout=90", prompt},
		})
		replied <- reply{record, err}
	}()
	promptCtx, expire := context.WithTimeout(ctx, time.Minute)
	defer expire()
	if err := node.handle.WaitForConsole(promptCtx, mark, prompt); err != nil {
		t.Fatal(err)
	}
	if err := node.handle.TypeConsole(answer + "\r"); err != nil {
		t.Fatal(err)
	}
	got := <-replied
	if got.err != nil {
		t.Fatal(got.err)
	}
	if output := readFile(t, got.record.Stdout); output != answer+"\n" {
		t.Fatalf("systemd-ask-password returned %q, want what was typed", output)
	}
}

// startConsoleDiskNode boots an installed node that has a blank extra disk
// named canary, the first of the returned result's disks.
func startConsoleDiskNode(t *testing.T, scenario string) (context.Context, Result, RunningInstalledRuntimeNode) {
	t.Helper()
	if !DefaultOptions().Enabled {
		t.Skip("run with scripts/vmtest-run")
	}
	run, ok := installedRuntimeWorldRunFor(t, scenario, NodeSpec{Name: "cp-1", Role: ControlPlane})
	if !ok {
		t.Fatal("run this test with a vmtest world")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Minute)
	t.Cleanup(cancel)
	run.Config.VM.Timeout = 10 * time.Minute
	result, err := run.Runner.Plan(Scenario{Name: scenario, Disks: []DiskFixture{ExtraDisk("canary", string(DiskQCOW2), "64M")}})
	if err != nil {
		t.Fatal(err)
	}
	if err := CreateDisks(ctx, diskExec(nil), result.Disks); err != nil {
		t.Fatal(err)
	}
	node, err := StartInstalledRuntimeNode(ctx, result, InstalledRuntimeNodeConfig{
		Name: run.Node.Name, Runtime: run.Config,
	}, VMRunner{})
	if err != nil {
		t.Fatal(err)
	}
	return ctx, result, node
}

func dialConsoleDiskNode(t *testing.T, ctx context.Context, node RunningInstalledRuntimeNode) (*AgentClient, *GuestControl) {
	t.Helper()
	client, err := DialAgent(ctx, node.VSock.GuestCID, node.VSock.Port, node.Result.Artifacts.VSockTranscript)
	if err != nil {
		t.Fatal(err)
	}
	return client, NewGuestControl(node.Result, client)
}
