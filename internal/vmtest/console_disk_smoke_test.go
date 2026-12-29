package vmtest

import (
	"context"
	"slices"
	"testing"
	"time"
)

// TestConsoleInputAndDiskSearch checks the two ways a test observes a node from
// outside the guest agent: a password typed at the serial console reaches the
// program that prompted for it, and a search of the powered-off disk finds what
// the guest wrote to it in plaintext.
func TestConsoleInputAndDiskSearch(t *testing.T) {
	if !DefaultOptions().Enabled {
		t.Skip("run with scripts/vmtest-run")
	}
	const scenario = "installed-runtime-console-disk"
	run, ok := installedRuntimeWorldRunFor(t, scenario, NodeSpec{Name: "cp-1", Role: ControlPlane})
	if !ok {
		t.Fatal("run this test with a vmtest world")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Minute)
	defer cancel()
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
	stopped := false
	defer func() {
		if !stopped {
			_ = node.StopFailure("console and disk check failed")
		}
	}()
	client, err := DialAgent(ctx, node.VSock.GuestCID, node.VSock.Port, node.Result.Artifacts.VSockTranscript)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	guest := NewGuestControl(node.Result, client)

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
