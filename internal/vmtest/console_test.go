package vmtest

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// Input typed through the handle must reach the console session's terminal,
// and a prompt that has no newline yet must still be seen.
func TestVMHandleTypesAtConsole(t *testing.T) {
	tmp := t.TempDir()
	virsh := filepath.Join(tmp, "virsh")
	writeExecutable(t, virsh, `#!/usr/bin/env bash
printf 'Passphrase: '
IFS= read -r line
printf '\nreceived %s\n' "$line"
read -r line
`)
	executor := LibvirtVMExecutor{VirshPath: virsh, DomainName: "katl-run-1", console: &consoleInput{}}
	log, err := os.Create(filepath.Join(tmp, "serial.log"))
	if err != nil {
		t.Fatal(err)
	}
	defer log.Close()
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	handle := &VMHandle{Plan: VMPlan{SerialLog: log.Name()}, ctx: ctx, typer: executor}

	if err := handle.TypeConsole("too early\r"); err == nil {
		t.Fatal("TypeConsole() before a console session succeeded")
	}
	session, stop := context.WithCancel(ctx)
	done, err := executor.startConsoleCapture(session, log)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		stop()
		<-done
	}()

	if err := handle.WaitForConsole(ctx, 0, "Passphrase:"); err != nil {
		t.Fatal(err)
	}
	mark := handle.ConsoleMark()
	if err := handle.TypeConsole("open sesame\r"); err != nil {
		t.Fatal(err)
	}
	if err := handle.WaitForConsole(ctx, mark, "received open sesame"); err != nil {
		t.Fatal(err)
	}
	stale, expire := context.WithTimeout(ctx, 300*time.Millisecond)
	defer expire()
	if err := handle.WaitForConsole(stale, mark, "Passphrase:"); err == nil {
		t.Fatal("WaitForConsole() matched output from before the mark")
	}
}

// A password typed when a status line first quotes the prompt is lost, because
// the guest flushes its input before it prompts.
func TestVMHandleAnswersPasswordPrompt(t *testing.T) {
	tmp := t.TempDir()
	virsh := filepath.Join(tmp, "virsh")
	writeExecutable(t, virsh, `#!/usr/bin/env bash
printf 'Started run-1.service - systemd-ask-password katl-secret.\n'
# Discard what arrives before the prompt, as the agent's flush does.
while IFS= read -r -t 1 early; do :; done
printf 'katl-secret (press TAB for no echo) '
IFS= read -r line
printf '\nreceived %s\n' "$line"
read -r line
`)
	executor := LibvirtVMExecutor{VirshPath: virsh, DomainName: "katl-run-1", console: &consoleInput{}}
	log, err := os.Create(filepath.Join(tmp, "serial.log"))
	if err != nil {
		t.Fatal(err)
	}
	defer log.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	session, stop := context.WithCancel(ctx)
	done, err := executor.startConsoleCapture(session, log)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		stop()
		<-done
	}()
	handle := &VMHandle{Plan: VMPlan{SerialLog: log.Name()}, ctx: ctx, typer: executor}

	if err := handle.AnswerPasswordPrompt(ctx, 0, "katl-secret", "open sesame"); err != nil {
		t.Fatal(err)
	}
	if err := handle.WaitForConsole(ctx, 0, "received open sesame"); err != nil {
		t.Fatal(err)
	}
}
