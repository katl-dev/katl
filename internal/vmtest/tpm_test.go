package vmtest

import (
	"context"
	"errors"
	"flag"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

var update = flag.Bool("update", false, "rewrite golden files in testdata")

func TestDomainXMLWithTPM(t *testing.T) {
	tpm := &TPM{}
	got, err := libvirtDomainXML(libvirtDomain{
		Name: "katl-run-1", Accel: "kvm", RAMMiB: 2048, CPUs: 2, Network: "default",
		OVMFCode: "/firmware/OVMF_CODE.fd", OVMFVars: "/run-1/OVMF_VARS.fd",
		SerialLog: "/run-1/serial.log", TPMUUID: tpm.domainUUID("katl-run-1"),
	})
	if err != nil {
		t.Fatal(err)
	}
	golden := filepath.Join("testdata", "domain-tpm.xml")
	if *update {
		if err := os.WriteFile(golden, []byte(got), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	want, err := os.ReadFile(golden)
	if err != nil {
		t.Fatal(err)
	}
	if got != string(want) {
		t.Fatalf("domain XML =\n%s\nwant\n%s", got, want)
	}
}

// tpmProbe answers as a host whose libvirt has the given TPM capabilities.
func tpmProbe(capabilities string) probe {
	return probe{
		lookPath: func(string) (string, error) { return "/usr/bin/virsh", nil },
		stat:     os.Stat,
		access:   func(string) error { return nil },
		output: func(string, ...string) ([]byte, error) {
			return []byte("<domainCapabilities><devices>" + capabilities + "</devices></domainCapabilities>"), nil
		},
	}
}

const emulatedTPM = `<tpm supported="yes"><enum name="backendModel"><value>passthrough</value><value>emulator</value></enum></tpm>`

func TestVMPlanTPMIdentity(t *testing.T) {
	probe := tpmProbe(emulatedTPM)
	uuid := func(runID string, tpm *TPM) string {
		t.Helper()
		result, config := vmFixture(t)
		result.RunID, config.TPM = runID, tpm
		plan, err := planVM(result, config, probe)
		if err != nil {
			t.Fatal(err)
		}
		_, rest, _ := strings.Cut(plan.DomainXML, "<uuid>")
		id, _, ok := strings.Cut(rest, "</uuid>")
		if !ok || !strings.Contains(plan.DomainXML, `<tpm model="tpm-crb">`) {
			t.Fatalf("domain XML has no TPM:\n%s", plan.DomainXML)
		}
		return id
	}

	domain := &TPM{}
	if first, again := uuid("run-1", domain), uuid("run-1", &TPM{}); first != again {
		t.Errorf("redefining a domain changed its TPM from %s to %s", first, again)
	}
	if first, other := uuid("run-1", domain), uuid("run-2", domain); first == other {
		t.Errorf("two domains share TPM %s", first)
	}
	// The cleanup of NewTPM runs virsh, so fake it for the whole test.
	recordVirsh(t)
	shared := NewTPM(t, "")
	if first, other := uuid("run-1", shared), uuid("run-2", shared); first != other {
		t.Errorf("domains of one TPM have TPMs %s and %s", first, other)
	}
}

func TestTPMClearRemovesStateThroughAnOwnedDomain(t *testing.T) {
	log := recordVirsh(t)
	t.Setenv("KATL_VMTEST_RUN_LEASE", "/leases/run-1")
	tpm := NewTPM(t, "qemu:///fake")

	if err := tpm.Clear(context.Background()); err != nil {
		t.Fatal(err)
	}

	calls := strings.Split(strings.TrimSpace(readFile(t, log)), "\n")
	if len(calls) != 2 || !strings.HasPrefix(calls[0], "-c qemu:///fake define ") || !strings.HasPrefix(calls[1], "-c qemu:///fake undefine katl-tpm-") || !strings.HasSuffix(calls[1], " --tpm") {
		t.Fatalf("virsh calls = %q, want a define and an undefine --tpm", calls)
	}
	definition := readFile(t, strings.Fields(calls[0])[3])
	for _, want := range []string{"<uuid>" + tpm.domainUUID("any") + "</uuid>", "<tpm model=", `lease="/leases/run-1"`} {
		if !strings.Contains(definition, want) {
			t.Errorf("definition has no %q:\n%s", want, definition)
		}
	}
}

// recordVirsh puts a virsh that records its arguments on PATH and returns the
// record.
func recordVirsh(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	log := filepath.Join(dir, "virsh.log")
	writeExecutable(t, filepath.Join(dir, "virsh"), "#!/usr/bin/env bash\nprintf '%s\\n' \"$*\" >> "+log+"\n")
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	return log
}

func TestVMPlanRefusesTPMWithoutEmulation(t *testing.T) {
	result, config := vmFixture(t)
	config.TPM = &TPM{}

	_, err := planVM(result, config, tpmProbe(`<tpm supported="no"/>`))

	var missing PrereqError
	if !errors.As(err, &missing) || len(missing.Missing) != 1 || missing.Missing[0].Name != "swtpm" {
		t.Fatalf("planVM() error = %v, want a missing swtpm prerequisite", err)
	}
}

func TestExecutorKeepsOnlySharedTPMState(t *testing.T) {
	recordVirsh(t)
	for name, test := range map[string]struct {
		tpm  *TPM
		keep bool
	}{
		"none":   {nil, false},
		"domain": {&TPM{}, false},
		"shared": {NewTPM(t, ""), true},
	} {
		built, _ := VMRunner{}.defaultVMExecutor(Result{}, VMPlan{}, VMConfig{TPM: test.tpm})
		executor := built.(LibvirtVMExecutor)
		if executor.PreserveTPM != test.keep {
			t.Errorf("%s: PreserveTPM = %t, want %t", name, executor.PreserveTPM, test.keep)
		}
	}
}

func TestRemoveDomainRemovesTPMState(t *testing.T) {
	var undefine []string
	virsh := func(_ context.Context, args ...string) ([]byte, error) {
		switch args[0] {
		case "domstate":
			return []byte("shut off\n"), nil
		case "undefine":
			undefine = args
		}
		return nil, nil
	}

	if err := RemoveDomain(context.Background(), virsh, "katl-run-1"); err != nil {
		t.Fatal(err)
	}

	if !slices.Contains(undefine, "--tpm") {
		t.Fatalf("undefine arguments = %q, want --tpm", undefine)
	}
}

func TestTPMDomainNameFitsItsCertificate(t *testing.T) {
	const run = "installed-runtime-vtpm-seal-1798501053-1516583-"
	names := map[string]bool{}
	for _, id := range []string{run + "cp-1", run + "worker-1", "installed-runtime-vtpm-new-1798501053-1516583-cp-1", "dev-world-1a2b3c4d-cp-1"} {
		result, config := vmFixture(t)
		result.RunID, config.TPM = id, &TPM{}
		plan, err := planVM(result, config, tpmProbe(emulatedTPM))
		if err != nil {
			t.Fatal(err)
		}
		// libvirt's certificate subject is "<name>:<uuid>", at most 64.
		if subject := plan.DomainName + ":" + config.TPM.domainUUID(plan.DomainName); len(subject) > 64 {
			t.Errorf("run %s: certificate subject %q has %d characters", id, subject, len(subject))
		}
		names[plan.DomainName] = true
	}
	if len(names) != 4 {
		t.Errorf("four runs share domain names: %v", names)
	}
}

func TestDomainXMLRejectsOverlongTPMName(t *testing.T) {
	_, err := libvirtDomainXML(libvirtDomain{
		Name: "katl-" + strings.Repeat("a", 23), Accel: "kvm", RAMMiB: 64, CPUs: 1,
		TPMUUID: (&TPM{}).domainUUID("any"),
	})
	if err == nil {
		t.Fatal("a 28 character name with a TPM was accepted")
	}
}
