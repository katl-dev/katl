package vmtest

import (
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

func TestDisconnectedInterface(t *testing.T) {
	result, config := vmFixture(t)
	config.Network.ExtraDisconnected = true
	plan, err := planVM(result, config, probe{
		lookPath: func(string) (string, error) { return "/usr/bin/virsh", nil },
		stat:     os.Stat,
		access:   func(string) error { return nil },
	})
	if err != nil {
		t.Fatal(err)
	}

	var domain struct {
		Interfaces []struct {
			Link struct {
				State string `xml:"state,attr"`
			} `xml:"link"`
		} `xml:"devices>interface"`
	}
	if err := xml.Unmarshal([]byte(plan.DomainXML), &domain); err != nil {
		t.Fatal(err)
	}
	if len(domain.Interfaces) != 2 || domain.Interfaces[0].Link.State == "down" || domain.Interfaces[1].Link.State != "down" {
		t.Fatalf("expected one connected and one disconnected interface: %+v", domain.Interfaces)
	}
}

func TestVMPlan(t *testing.T) {
	result, config := vmFixture(t)
	config.Network.MAC = "52:54:ab:cd:01:02"
	result.Disks = []DiskPlan{{
		Name:            "root",
		Format:          DiskQCOW2,
		HostPath:        filepath.Join(result.DiskDir, "00-root.qcow2"),
		AttachmentOrder: 0,
	}}
	plan, err := planVM(result, config, probe{
		lookPath: func(string) (string, error) { return "/usr/bin/virsh", nil },
		stat:     os.Stat,
		access:   func(string) error { return nil },
	})
	if err != nil {
		t.Fatalf("planVM() error = %v", err)
	}
	if plan.Accel != "kvm" {
		t.Fatalf("Accel = %q", plan.Accel)
	}
	if plan.VirshPath != "/usr/bin/virsh" || plan.DomainName != "katl-run-1" || plan.MACAddress != "52:54:ab:cd:01:02" {
		t.Fatalf("plan libvirt fields = %#v", plan)
	}
	wantArgs := []string{"-c", "qemu:///system", "define", filepath.Join(result.VMDir, "domain.xml")}
	if strings.Join(plan.Args, "\x00") != strings.Join(wantArgs, "\x00") {
		t.Fatalf("Args = %#v, want %#v", plan.Args, wantArgs)
	}
	for _, want := range []string{
		`<domain type="kvm">`,
		`<cpu mode="host-passthrough" check="none" migratable="off"></cpu>`,
		`<metadata>`,
		`<vmtest xmlns="https://katlos.io/xmlns/vmtest/1">katl/vmtest</vmtest>`,
		`<name>katl-run-1</name>`,
		`<memory unit="MiB">2048</memory>`,
		`<loader readonly="yes" type="pflash">` + config.OVMFCode + `</loader>`,
		`<nvram>` + filepath.Join(result.VMDir, "OVMF_VARS.fd") + `</nvram>`,
		`<source network="default"></source>`,
		`<mac address="52:54:ab:cd:01:02"></mac>`,
		`<source file="` + filepath.Join(result.VMDir, "efi.img") + `"></source>`,
		`<source file="` + filepath.Join(result.VMDir, "vdb.snapshot.qcow2") + `"></source>`,
		`<source file="` + filepath.Join(result.DiskDir, "00-root.qcow2") + `"></source>`,
		`<serial>katl-root</serial>`,
		`<serial type="pty">`,
		`<console type="pty">`,
	} {
		if !strings.Contains(plan.DomainXML, want) {
			t.Fatalf("domain XML missing %q:\n%s", want, plan.DomainXML)
		}
	}
}

func TestVMPlanSupportsIndependentDomainOwnershipAndPersistentSerial(t *testing.T) {
	result, config := vmFixture(t)
	config.DomainMetadata = "katl/katldev-installer"
	config.PersistentSerial = true
	plan, err := planVM(result, config, probe{
		lookPath: func(string) (string, error) { return "/usr/bin/virsh", nil },
		stat:     os.Stat,
		access:   func(string) error { return nil },
	})
	if err != nil {
		t.Fatalf("planVM() error = %v", err)
	}
	for _, want := range []string{
		`<vmtest xmlns="https://katlos.io/xmlns/vmtest/1">katl/katldev-installer</vmtest>`,
		`<log file="` + plan.SerialLog + `" append="on"></log>`,
	} {
		if !strings.Contains(plan.DomainXML, want) {
			t.Fatalf("domain XML missing %q:\n%s", want, plan.DomainXML)
		}
	}
	if strings.Contains(plan.DomainXML, ">katl/vmtest</vmtest>") {
		t.Fatalf("independently owned VM uses automated vmtest metadata:\n%s", plan.DomainXML)
	}
}

func TestVMDomainDisksUsesConfiguredBootImageSerial(t *testing.T) {
	result := Result{
		VMDir: t.TempDir(),
	}
	disks, _, _, _, _, err := vmDomainDisks(result, VMConfig{
		Boot: VMBoot{
			Image:       "/tmp/installed.qcow2",
			ImageFormat: DiskQCOW2,
			ImageSerial: "katl-root",
		},
	})
	if err != nil {
		t.Fatalf("vmDomainDisks() error = %v", err)
	}
	if len(disks) != 1 || disks[0].Serial != "katl-root" {
		t.Fatalf("disks = %#v, want boot image serial katl-root", disks)
	}
}

func TestVMDomainDisksOmitsSerialForIdentitylessBootImage(t *testing.T) {
	disks, _, _, _, _, err := vmDomainDisks(Result{VMDir: t.TempDir()}, VMConfig{
		Boot: VMBoot{Image: "/tmp/root.raw", ImageFormat: DiskRaw, ImageWithoutSerial: true},
	})
	if err != nil {
		t.Fatalf("vmDomainDisks() error = %v", err)
	}
	if len(disks) != 1 || disks[0].Serial != "" {
		t.Fatalf("disks = %#v, want one boot disk without a serial", disks)
	}
}

func TestVMPlanReservesHotplugPCISlots(t *testing.T) {
	result, config := vmFixture(t)
	probe := probe{
		lookPath: func(string) (string, error) { return "/usr/bin/virsh", nil },
		stat:     os.Stat,
		access:   func(string) error { return nil },
	}
	config.HotplugPCISlots = 1
	plan, err := planVM(result, config, probe)
	if err != nil {
		t.Fatalf("planVM() error = %v", err)
	}
	baseline := countPCIeRootPorts(t, plan.DomainXML)
	config.HotplugPCISlots = 4
	plan, err = planVM(result, config, probe)
	if err != nil {
		t.Fatalf("planVM() error = %v", err)
	}
	if got := countPCIeRootPorts(t, plan.DomainXML) - baseline; got != 3 {
		t.Fatalf("additional hotplug PCI slots = %d, want 3", got)
	}
}

func TestVMPlanAttachesISOToVirtioSCSI(t *testing.T) {
	result, config := vmFixture(t)
	iso := filepath.Join(t.TempDir(), "katl-installer.iso")
	if err := os.WriteFile(iso, []byte("iso"), 0o644); err != nil {
		t.Fatal(err)
	}
	config.Boot = VMBoot{ISO: iso}

	plan, err := planVM(result, config, probe{
		lookPath: func(string) (string, error) { return "/usr/bin/virsh", nil },
		stat:     os.Stat,
		access:   func(string) error { return nil },
	})
	if err != nil {
		t.Fatalf("planVM() error = %v", err)
	}

	var domain struct {
		Devices struct {
			Controllers []domainController `xml:"controller"`
			Disks       []domainDisk       `xml:"disk"`
		} `xml:"devices"`
	}
	if err := xml.Unmarshal([]byte(plan.DomainXML), &domain); err != nil {
		t.Fatalf("decode domain XML: %v", err)
	}
	var cdroms []domainDisk
	for _, disk := range domain.Devices.Disks {
		if disk.Device == "cdrom" {
			cdroms = append(cdroms, disk)
		}
	}
	if len(cdroms) != 1 || cdroms[0].Source.File != iso || cdroms[0].Target.Bus != "scsi" {
		t.Fatalf("cdrom disks = %#v, want the ISO on the scsi bus", cdroms)
	}
	var scsiModels []string
	for _, controller := range domain.Devices.Controllers {
		if controller.Type == "scsi" {
			scsiModels = append(scsiModels, controller.Model)
		}
	}
	if len(scsiModels) != 1 || scsiModels[0] != "virtio-scsi" {
		t.Fatalf("scsi controller models = %q, want one virtio-scsi", scsiModels)
	}
}

func TestDomainXMLReservesPortForSCSIController(t *testing.T) {
	image := libvirtDisk{Path: "/vm/root.qcow2", Format: DiskQCOW2, Target: "vda"}
	cdrom := func(target string) libvirtDisk {
		return libvirtDisk{Path: "/vm/" + target + ".iso", Format: DiskRaw, Target: target, Device: "cdrom", Bus: "scsi", ReadOnly: true}
	}
	ports := func(disks ...libvirtDisk) int {
		domainXML, err := libvirtDomainXML(libvirtDomain{Accel: "kvm", Name: "vm", RAMMiB: 1024, CPUs: 1, HotplugPCISlots: 3, Disks: disks})
		if err != nil {
			t.Fatalf("libvirtDomainXML() error = %v", err)
		}
		return countPCIeRootPorts(t, domainXML)
	}

	withoutCDROM := ports(image)
	// The controller takes one PCIe slot however many SCSI disks share it,
	// so hotplug capacity stays the same with the ISO attached.
	if got := ports(image, cdrom("sda")) - withoutCDROM; got != 1 {
		t.Fatalf("root ports added by one SCSI CD-ROM = %d, want 1", got)
	}
	if got := ports(image, cdrom("sda"), cdrom("sdb")) - withoutCDROM; got != 1 {
		t.Fatalf("root ports added by two SCSI CD-ROMs = %d, want 1", got)
	}
}

func countPCIeRootPorts(t *testing.T, domainXML string) int {
	t.Helper()
	var domain struct {
		Devices struct {
			Controllers []domainController `xml:"controller"`
		} `xml:"devices"`
	}
	if err := xml.Unmarshal([]byte(domainXML), &domain); err != nil {
		t.Fatalf("decode domain XML: %v", err)
	}
	var hotplugSlots int
	for _, controller := range domain.Devices.Controllers {
		if controller.Type == "pci" && controller.Model == "pcie-root-port" {
			hotplugSlots++
		}
	}
	return hotplugSlots
}

func TestVMLibvirtNetworkFromConfigAndEnv(t *testing.T) {
	result, config := vmFixture(t)
	config.LibvirtNetwork = "katl-net"

	plan, err := planVM(result, config, probe{
		lookPath: func(string) (string, error) { return "/usr/bin/virsh", nil },
		stat:     os.Stat,
		access:   func(string) error { return nil },
	})
	if err != nil {
		t.Fatalf("planVM() error = %v", err)
	}
	if !strings.Contains(plan.DomainXML, `<source network="katl-net"></source>`) {
		t.Fatalf("domain XML missing configured network:\n%s", plan.DomainXML)
	}

	config.LibvirtNetwork = ""
	plan, err = planVM(result, config, probe{
		lookPath: func(string) (string, error) { return "/usr/bin/virsh", nil },
		stat:     os.Stat,
		access:   func(string) error { return nil },
		env: func(name string) string {
			if name == "KATL_VMTEST_LIBVIRT_NETWORK" {
				return "env-net"
			}
			return ""
		},
	})
	if err != nil {
		t.Fatalf("planVM() error = %v", err)
	}
	if !strings.Contains(plan.DomainXML, `<source network="env-net"></source>`) {
		t.Fatalf("domain XML missing env network:\n%s", plan.DomainXML)
	}
}

func TestVMLibvirtRejectsHostForwards(t *testing.T) {
	result, config := vmFixture(t)
	config.HostForwards = []HostForward{{HostPort: 18080, GuestPort: 8080}}
	_, err := planVM(result, config, probe{
		lookPath: func(string) (string, error) { return "/usr/bin/virsh", nil },
		stat:     os.Stat,
		access:   func(string) error { return nil },
	})
	if err == nil || !strings.Contains(err.Error(), "host forwards") {
		t.Fatalf("planVM() error = %v, want host forwards rejection", err)
	}
}

func TestVMPrepare(t *testing.T) {
	result, config := vmFixture(t)
	plan, err := planVM(result, config, probe{
		lookPath: func(string) (string, error) { return "/usr/bin/virsh", nil },
		stat:     os.Stat,
		access: func(string) error {
			return os.ErrNotExist
		},
	})
	if err != nil {
		t.Fatalf("planVM() error = %v", err)
	}
	if plan.Accel != "qemu" {
		t.Fatalf("Accel = %q", plan.Accel)
	}
	if err := prepareVM(plan, config); err != nil {
		t.Fatalf("prepareVM() error = %v", err)
	}
	vars, err := os.ReadFile(plan.OVMFVars)
	if err != nil {
		t.Fatalf("read vars copy: %v", err)
	}
	if string(vars) != "vars" {
		t.Fatalf("vars copy = %q", vars)
	}
	if _, err := os.Stat(filepath.Join(plan.EFITree, "EFI", "BOOT", "BOOTX64.EFI")); err != nil {
		t.Fatalf("EFI copy missing: %v", err)
	}
	command, err := os.ReadFile(plan.CommandFile)
	if err != nil {
		t.Fatalf("read command: %v", err)
	}
	if !strings.Contains(string(command), "/usr/bin/virsh -c qemu:///system define "+plan.DomainXMLFile) {
		t.Fatalf("command = %q", command)
	}
	domainXML, err := os.ReadFile(plan.DomainXMLFile)
	if err != nil {
		t.Fatalf("read domain XML: %v", err)
	}
	if !strings.Contains(string(domainXML), `<domain type="qemu">`) {
		t.Fatalf("domain XML = %s", domainXML)
	}
	// TCG rejects host-passthrough, so a software-emulated guest keeps
	// libvirt's default CPU.
	if strings.Contains(string(domainXML), "<cpu") {
		t.Fatalf("TCG domain XML sets a CPU mode:\n%s", domainXML)
	}
}

func TestVMPrepareReusesExistingOVMFVars(t *testing.T) {
	result, config := vmFixture(t)
	existingVars := filepath.Join(result.VMDir, "OVMF_VARS.fd")
	if err := os.MkdirAll(filepath.Dir(existingVars), 0o755); err != nil {
		t.Fatalf("create VM dir: %v", err)
	}
	if err := os.WriteFile(existingVars, []byte("mutated vars"), 0o600); err != nil {
		t.Fatalf("write existing OVMF vars: %v", err)
	}
	config.OVMFVars = existingVars
	plan, err := planVM(result, config, probe{
		lookPath: func(string) (string, error) { return "/usr/bin/virsh", nil },
		stat:     os.Stat,
		access:   func(string) error { return nil },
	})
	if err != nil {
		t.Fatalf("planVM() error = %v", err)
	}
	if plan.OVMFVarsSource != existingVars || plan.OVMFVars != existingVars {
		t.Fatalf("OVMF vars source=%q target=%q, want existing image %q", plan.OVMFVarsSource, plan.OVMFVars, existingVars)
	}
	if err := prepareVM(plan, config); err != nil {
		t.Fatalf("prepareVM() error = %v", err)
	}
	vars, err := os.ReadFile(existingVars)
	if err != nil {
		t.Fatalf("read existing OVMF vars: %v", err)
	}
	if string(vars) != "mutated vars" {
		t.Fatalf("existing OVMF vars were overwritten: %q", vars)
	}
}

func TestExecVMExecutorSetsTMPDIR(t *testing.T) {
	tmp := filepath.Join(t.TempDir(), "vm-tmp")
	var serial strings.Builder
	err := (ExecVMExecutor{TempDir: tmp}).Run(context.Background(), "sh", []string{"-c", "printf %s \"$TMPDIR\""}, &serial)
	if err != nil {
		t.Fatalf("Run() error = %v", err)
	}
	if got := serial.String(); got != tmp {
		t.Fatalf("TMPDIR = %q, want %q", got, tmp)
	}
	if info, err := os.Stat(tmp); err != nil || !info.IsDir() {
		t.Fatalf("TMPDIR was not created: %v", err)
	}
}

func TestLibvirtVMExecutorCapturesConsole(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("KATL_CONSOLE_CAPTURED", filepath.Join(tmp, "console-captured"))
	virsh := filepath.Join(tmp, "virsh")
	writeExecutable(t, virsh, `#!/usr/bin/env bash
set -euo pipefail
if [[ "${1:-}" == "-c" ]]; then
    shift 2
fi
case "${1:-}" in
    define|start|destroy|undefine)
        exit 0
        ;;
    console)
        [[ -t 0 ]] || exit 41
        printf 'Katl installer ready\n'
        touch "$KATL_CONSOLE_CAPTURED"
        exit 0
        ;;
    domstate)
        if [[ -e "$KATL_CONSOLE_CAPTURED" ]]; then printf 'shut off\n'; else printf 'running\n'; fi
        exit 0
        ;;
    *)
        echo "unexpected virsh args: $*" >&2
        exit 40
        ;;
esac
`)
	xmlPath := filepath.Join(tmp, "domain.xml")
	if err := os.WriteFile(xmlPath, []byte("<domain/>"), 0o644); err != nil {
		t.Fatalf("write domain XML: %v", err)
	}

	var serial strings.Builder
	err := LibvirtVMExecutor{
		VirshPath:     virsh,
		URI:           "qemu:///system",
		DomainName:    "katl-run-1",
		DomainXMLFile: xmlPath,
		PollInterval:  time.Millisecond,
	}.Run(context.Background(), "", nil, &serial)
	if err != nil {
		t.Fatalf("Run() error = %v", err)
	}
	if !strings.Contains(serial.String(), "Katl installer ready") {
		t.Fatalf("serial capture = %q", serial.String())
	}
}

func TestLibvirtVMExecutorCleansUpOnCancellation(t *testing.T) {
	tmp := t.TempDir()
	logPath := filepath.Join(tmp, "virsh.log")
	domstateStarted := filepath.Join(tmp, "domstate-started")
	virsh := filepath.Join(tmp, "virsh")
	writeExecutable(t, virsh, `#!/usr/bin/env bash
set -euo pipefail
printf '%s\n' "$*" >> "$KATL_FAKE_VIRSH_LOG"
if [[ "${1:-}" == "-c" ]]; then
    shift 2
fi
case "${1:-}" in
    define|start|destroy|undefine)
        exit 0
        ;;
    domstate)
        touch "$KATL_FAKE_DOMSTATE_STARTED"
        exec sleep 60
        ;;
    *)
        echo "unexpected virsh args: $*" >&2
        exit 40
        ;;
esac
`)
	t.Setenv("KATL_FAKE_VIRSH_LOG", logPath)
	t.Setenv("KATL_FAKE_DOMSTATE_STARTED", domstateStarted)
	xmlPath := filepath.Join(tmp, "domain.xml")
	if err := os.WriteFile(xmlPath, []byte("<domain/>"), 0o644); err != nil {
		t.Fatalf("write domain XML: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	cancelDone := cancelWhenFileExists(t, ctx, cancel, domstateStarted)
	err := LibvirtVMExecutor{
		TempDir:       filepath.Join(tmp, "run-tmp"),
		VirshPath:     virsh,
		URI:           "qemu:///system",
		DomainName:    "katl-run-1",
		DomainXMLFile: xmlPath,
		PollInterval:  time.Millisecond,
	}.Run(ctx, "", nil, nil)
	<-cancelDone
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("Run() error = %v, want cancellation", err)
	}
	if _, err := os.Stat(domstateStarted); err != nil {
		t.Fatalf("domstate was not started before cancellation: %v", err)
	}
	logData, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatalf("ReadFile(%s) error = %v", logPath, err)
	}
	log := string(logData)
	for _, want := range []string{
		"-c qemu:///system define " + xmlPath,
		"-c qemu:///system start katl-run-1",
		"-c qemu:///system domstate katl-run-1",
		"-c qemu:///system destroy katl-run-1",
		"-c qemu:///system undefine katl-run-1 --nvram",
	} {
		if !strings.Contains(log, want) {
			t.Fatalf("virsh log missing %q:\n%s", want, log)
		}
	}
}

func TestLibvirtVMExecutorPreservesLiveDomainOnDebugFailure(t *testing.T) {
	tmp := t.TempDir()
	logPath := filepath.Join(tmp, "virsh.log")
	domstateStarted := filepath.Join(tmp, "domstate-started")
	virsh := filepath.Join(tmp, "virsh")
	writeExecutable(t, virsh, `#!/usr/bin/env bash
set -euo pipefail
printf '%s\n' "$*" >> "$KATL_FAKE_VIRSH_LOG"
if [[ "${1:-}" == "-c" ]]; then
    shift 2
fi
case "${1:-}" in
    define|start)
        exit 0
        ;;
    domstate)
        if [[ ! -e "$KATL_FAKE_DOMSTATE_STARTED" ]]; then
            touch "$KATL_FAKE_DOMSTATE_STARTED"
            exec sleep 60
        fi
        printf 'running\n'
        exit 0
        ;;
    destroy|undefine)
        exit 0
        ;;
    *)
        echo "unexpected virsh args: $*" >&2
        exit 40
        ;;
esac
`)
	t.Setenv("KATL_FAKE_VIRSH_LOG", logPath)
	t.Setenv("KATL_FAKE_DOMSTATE_STARTED", domstateStarted)
	xmlPath := filepath.Join(tmp, "domain.xml")
	if err := os.WriteFile(xmlPath, []byte("<domain/>"), 0o644); err != nil {
		t.Fatalf("write domain XML: %v", err)
	}

	preservation := &DomainPreservation{}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	cancelDone := cancelWhenFileExists(t, ctx, cancel, domstateStarted)
	err := LibvirtVMExecutor{
		VirshPath:         virsh,
		URI:               "qemu:///system",
		DomainName:        "katl-run-1",
		DomainXMLFile:     xmlPath,
		PollInterval:      time.Millisecond,
		PreserveOnFailure: true,
		Preservation:      preservation,
	}.Run(ctx, "", nil, nil)
	<-cancelDone
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("Run() error = %v, want cancellation", err)
	}
	if _, err := os.Stat(domstateStarted); err != nil {
		t.Fatalf("domstate was not started before cancellation: %v", err)
	}
	if !preservation.Preserved || !strings.Contains(preservation.Reason, "preserved live") {
		t.Fatalf("preservation = %#v", preservation)
	}
	log := readFile(t, logPath)
	if strings.Contains(log, "destroy katl-run-1") || strings.Contains(log, "undefine katl-run-1") {
		t.Fatalf("preserved domain was cleaned up:\n%s", log)
	}
}

func cancelWhenFileExists(t *testing.T, ctx context.Context, cancel context.CancelFunc, path string) <-chan struct{} {
	t.Helper()
	done := make(chan struct{})
	go func() {
		defer close(done)
		ticker := time.NewTicker(time.Millisecond)
		defer ticker.Stop()
		for {
			if _, err := os.Stat(path); err == nil {
				cancel()
				return
			}
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
			}
		}
	}()
	fallback := time.AfterFunc(5*time.Second, cancel)
	t.Cleanup(func() {
		fallback.Stop()
		cancel()
		<-done
	})
	return done
}

func TestLibvirtVMExecutorCleansUpSuccessfulRunWithDebugEnabled(t *testing.T) {
	tmp := t.TempDir()
	logPath := filepath.Join(tmp, "virsh.log")
	virsh := filepath.Join(tmp, "virsh")
	writeExecutable(t, virsh, `#!/usr/bin/env bash
set -euo pipefail
printf '%s\n' "$*" >> "$KATL_FAKE_VIRSH_LOG"
if [[ "${1:-}" == "-c" ]]; then
    shift 2
fi
case "${1:-}" in
    define|start|destroy|undefine)
        exit 0
        ;;
    domstate)
        printf 'shut off\n'
        exit 0
        ;;
    *)
        echo "unexpected virsh args: $*" >&2
        exit 40
        ;;
esac
`)
	t.Setenv("KATL_FAKE_VIRSH_LOG", logPath)
	xmlPath := filepath.Join(tmp, "domain.xml")
	if err := os.WriteFile(xmlPath, []byte("<domain/>"), 0o644); err != nil {
		t.Fatalf("write domain XML: %v", err)
	}

	preservation := &DomainPreservation{}
	err := LibvirtVMExecutor{
		VirshPath:         virsh,
		URI:               "qemu:///system",
		DomainName:        "katl-run-1",
		DomainXMLFile:     xmlPath,
		PollInterval:      time.Millisecond,
		PreserveOnFailure: true,
		Preservation:      preservation,
	}.Run(context.Background(), "", nil, nil)
	if err != nil {
		t.Fatalf("Run() error = %v", err)
	}
	if preservation.Preserved {
		t.Fatalf("preservation = %#v, want not preserved", preservation)
	}
	log := readFile(t, logPath)
	for _, want := range []string{
		"-c qemu:///system destroy katl-run-1",
		"-c qemu:///system undefine katl-run-1 --nvram",
	} {
		if !strings.Contains(log, want) {
			t.Fatalf("virsh log missing %q:\n%s", want, log)
		}
	}
}

func TestLibvirtVMExecutorCanPreserveNVRAMOnCleanup(t *testing.T) {
	tmp := t.TempDir()
	logPath := filepath.Join(tmp, "virsh.log")
	virsh := filepath.Join(tmp, "virsh")
	writeExecutable(t, virsh, `#!/usr/bin/env bash
set -euo pipefail
printf '%s\n' "$*" >> "$KATL_FAKE_VIRSH_LOG"
if [[ "${1:-}" == "-c" ]]; then
    shift 2
fi
case "${1:-}" in
    define|start|destroy|undefine)
        exit 0
        ;;
    domstate)
        printf 'shut off\n'
        exit 0
        ;;
    *)
        echo "unexpected virsh args: $*" >&2
        exit 40
        ;;
esac
`)
	t.Setenv("KATL_FAKE_VIRSH_LOG", logPath)
	xmlPath := filepath.Join(tmp, "domain.xml")
	if err := os.WriteFile(xmlPath, []byte("<domain/>"), 0o644); err != nil {
		t.Fatalf("write domain XML: %v", err)
	}

	err := LibvirtVMExecutor{
		VirshPath:     virsh,
		URI:           "qemu:///system",
		DomainName:    "katl-run-1",
		DomainXMLFile: xmlPath,
		PollInterval:  time.Millisecond,
		PreserveNVRAM: true,
		PreserveTPM:   true,
	}.Run(context.Background(), "", nil, nil)
	if err != nil {
		t.Fatalf("Run() error = %v", err)
	}
	log := readFile(t, logPath)
	if !strings.Contains(log, "-c qemu:///system undefine katl-run-1 --keep-nvram --keep-tpm") {
		t.Fatalf("virsh log missing keep-NVRAM undefine:\n%s", log)
	}
	if strings.Contains(log, "undefine katl-run-1 --nvram") {
		t.Fatalf("NVRAM cleanup was not preserved:\n%s", log)
	}
}

// A domain's QEMU needs waking even while nothing watches its serial output or
// its block I/O, so the fake domain stops only after QEMU was asked twice.
func TestLibvirtVMExecutorKeepsWakingQEMU(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("KATL_FAKE_QUERIES", filepath.Join(tmp, "queries"))
	virsh := filepath.Join(tmp, "virsh")
	writeExecutable(t, virsh, `#!/usr/bin/env bash
set -euo pipefail
if [[ "${1:-}" == "-c" ]]; then
    shift 2
fi
case "${1:-}" in
    define|start|destroy|undefine)
        exit 0
        ;;
    domblkstat)
        echo query >>"$KATL_FAKE_QUERIES"
        printf 'rd_req 0\n'
        ;;
    domstate)
        if [[ -e "$KATL_FAKE_QUERIES" ]] && (( $(wc -l <"$KATL_FAKE_QUERIES") >= 2 )); then
            printf 'shut off\n'
        else
            printf 'running\n'
        fi
        ;;
    *)
        exit 40
        ;;
esac
`)
	xmlPath := filepath.Join(tmp, "domain.xml")
	if err := os.WriteFile(xmlPath, []byte("<domain/>"), 0o644); err != nil {
		t.Fatalf("write domain XML: %v", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	err := LibvirtVMExecutor{
		VirshPath:     virsh,
		DomainName:    "katl-run-1",
		DomainXMLFile: xmlPath,
		PollInterval:  time.Millisecond,
	}.Run(ctx, "", nil, nil)
	if err != nil {
		t.Fatalf("Run() error = %v, want a domain that stopped after two QEMU queries", err)
	}
}

func TestLibvirtVMExecutorFailsCrashedDomain(t *testing.T) {
	tmp := t.TempDir()
	virsh := filepath.Join(tmp, "virsh")
	writeExecutable(t, virsh, `#!/usr/bin/env bash
set -euo pipefail
if [[ "${1:-}" == "-c" ]]; then
    shift 2
fi
case "${1:-}" in
    define|start|destroy|undefine)
        exit 0
        ;;
    domstate)
        printf 'crashed\n'
        exit 0
        ;;
    *)
        exit 40
        ;;
esac
`)
	xmlPath := filepath.Join(tmp, "domain.xml")
	if err := os.WriteFile(xmlPath, []byte("<domain/>"), 0o644); err != nil {
		t.Fatalf("write domain XML: %v", err)
	}

	err := LibvirtVMExecutor{
		VirshPath:     virsh,
		URI:           "qemu:///system",
		DomainName:    "katl-run-1",
		DomainXMLFile: xmlPath,
		PollInterval:  time.Millisecond,
	}.Run(context.Background(), "", nil, nil)
	if err == nil || !strings.Contains(err.Error(), "crashed") {
		t.Fatalf("Run() error = %v, want crashed failure", err)
	}
}

func TestLibvirtVMExecutorJudgesConsoleExitByDomainState(t *testing.T) {
	virsh := filepath.Join(t.TempDir(), "virsh")
	writeExecutable(t, virsh, "#!/usr/bin/env bash\nexit 1\n")
	tests := []struct {
		name string
		// states are read after the console exit; the last one repeats and
		// an empty one is a failed read.
		states  []string
		wantErr string
	}{
		{name: "shut off", states: []string{"shut off"}},
		{name: "stop reported late", states: []string{"running", "", "in shutdown", "shut off"}},
		{name: "crash reported late", states: []string{"running", "crashed"}, wantErr: "domain crashed"},
		{name: "still running", states: []string{"running"}, wantErr: "exit status 1"},
		{name: "unreadable", states: []string{""}, wantErr: "exit status 1"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			// The bubble's clock stands still while the console process
			// runs, so no poll tick can overtake its exit.
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
				defer cancel()
				reads := 0
				executor := LibvirtVMExecutor{
					VirshPath:  virsh,
					DomainName: "katl-run-1",
					runVirsh: func(_ context.Context, args ...string) (string, error) {
						if args[0] != "domstate" {
							return "", nil
						}
						reads++
						// The first read began before the domain changed.
						if reads == 1 {
							return "running\n", nil
						}
						state := tc.states[min(reads-2, len(tc.states)-1)]
						if state == "" {
							return "", errors.New("domain state unavailable")
						}
						return state + "\n", nil
					},
				}

				err := executor.Run(ctx, "", nil, io.Discard)
				if tc.wantErr == "" && err != nil {
					t.Fatalf("Run() error = %v, want a clean stop", err)
				}
				if tc.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tc.wantErr)) {
					t.Fatalf("Run() error = %v, want %q", err, tc.wantErr)
				}
			})
		})
	}
}

func TestLibvirtVMExecutorBoundsCleanup(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		const cleanupBudget = 5 * time.Millisecond
		var cleaned []string
		executor := LibvirtVMExecutor{
			CleanupTimeout: cleanupBudget,
			runVirsh: func(commandCtx context.Context, args ...string) (string, error) {
				switch args[0] {
				case "define", "start":
					return "", commandCtx.Err()
				case "domstate":
					<-commandCtx.Done()
					return "", commandCtx.Err()
				case "destroy", "undefine":
					cleaned = append(cleaned, args[0])
					if commandCtx.Err() != nil {
						t.Fatalf("%s inherited the expired run context", args[0])
					}
					if deadline, ok := commandCtx.Deadline(); !ok || time.Until(deadline) != cleanupBudget {
						t.Fatalf("%s deadline = %v (set: %t), want a fresh %s budget", args[0], deadline, ok, cleanupBudget)
					}
					<-commandCtx.Done()
					if !errors.Is(commandCtx.Err(), context.DeadlineExceeded) {
						t.Fatalf("%s ended with %v, want deadline exceeded", args[0], commandCtx.Err())
					}
					return "", commandCtx.Err()
				default:
					t.Fatalf("unexpected virsh command: %v", args)
					return "", nil
				}
			},
		}

		if err := executor.Run(ctx, "", nil, nil); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("Run() error = %v, want deadline", err)
		}
		if strings.Join(cleaned, " ") != "destroy undefine" {
			t.Fatalf("cleanup commands = %v, want destroy then undefine", cleaned)
		}
	})
}

func TestPlanVMRejectsSelfBackingSnapshot(t *testing.T) {
	result, config := vmFixture(t)
	efiImage := filepath.Join(result.VMDir, "efi.img")
	bootImage := filepath.Join(result.VMDir, "vdb.snapshot.qcow2")
	if err := os.MkdirAll(result.VMDir, 0o755); err != nil {
		t.Fatalf("create VM dir: %v", err)
	}
	if err := os.WriteFile(efiImage, []byte("efi"), 0o644); err != nil {
		t.Fatalf("write EFI image: %v", err)
	}
	config.Boot = VMBoot{
		EFIImage:      efiImage,
		Image:         bootImage,
		ImageFormat:   DiskQCOW2,
		ImageSnapshot: true,
	}
	_, err := planVM(result, config, probe{
		lookPath: func(string) (string, error) { return "/usr/bin/virsh", nil },
		stat:     os.Stat,
		access:   func(string) error { return nil },
	})
	if err == nil || !strings.Contains(err.Error(), "would use itself as backing file") {
		t.Fatalf("planVM() error = %v, want self-backing snapshot rejection", err)
	}
}

func TestVMDiskBoot(t *testing.T) {
	result, config := vmFixture(t)
	config.Boot.UKI = ""
	config.Boot.ImageSnapshot = false
	plan, err := planVM(result, config, probe{
		lookPath: func(string) (string, error) { return "/usr/bin/virsh", nil },
		stat:     os.Stat,
		access:   func(string) error { return nil },
	})
	if err != nil {
		t.Fatalf("planVM() error = %v", err)
	}
	if strings.Contains(plan.DomainXML, "katl-efi") {
		t.Fatalf("disk boot XML contains EFI disk:\n%s", plan.DomainXML)
	}
	if !strings.Contains(plan.DomainXML, `<source file="`+config.Boot.Image+`"></source>`) {
		t.Fatalf("disk boot XML = %s", plan.DomainXML)
	}
}

func TestVMDirectKernelBoot(t *testing.T) {
	result, config := vmFixture(t)
	kernel := writeFixture(t, t.TempDir(), "installer.vmlinuz", "kernel")
	initrd := writeFixture(t, t.TempDir(), "installer.initrd", "initrd")
	config.Boot = VMBoot{
		Kernel:      kernel,
		Initrd:      initrd,
		CommandLine: []string{"console=ttyS0,115200n8", "katl.install.mode=auto"},
	}
	config.OVMFCode = ""
	config.OVMFVars = ""
	plan, err := planVM(result, config, probe{
		lookPath: func(string) (string, error) { return "/usr/bin/virsh", nil },
		stat:     os.Stat,
		access:   func(string) error { return nil },
		env:      func(string) string { return "" },
	})
	if err != nil {
		t.Fatalf("planVM() error = %v", err)
	}
	for _, want := range []string{
		`<kernel>` + kernel + `</kernel>`,
		`<initrd>` + initrd + `</initrd>`,
		`<cmdline>console=ttyS0,115200n8 katl.install.mode=auto</cmdline>`,
	} {
		if !strings.Contains(plan.DomainXML, want) {
			t.Fatalf("direct kernel XML missing %q:\n%s", want, plan.DomainXML)
		}
	}
	if strings.Contains(plan.DomainXML, "pflash") || strings.Contains(plan.DomainXML, "OVMF") {
		t.Fatalf("direct kernel XML includes firmware boot media:\n%s", plan.DomainXML)
	}
	if err := prepareVM(plan, config); err != nil {
		t.Fatalf("prepareVM() error = %v", err)
	}
}

func TestVMEFITreeBoot(t *testing.T) {
	result, config := vmFixture(t)
	efiTree := filepath.Join(t.TempDir(), "esp")
	config.Boot.UKI = ""
	config.Boot.EFITree = efiTree
	config.Boot.ImageSnapshot = false
	plan, err := planVM(result, config, probe{
		lookPath: func(string) (string, error) { return "/usr/bin/virsh", nil },
		stat:     os.Stat,
		access:   func(string) error { return nil },
	})
	if err != nil {
		t.Fatalf("planVM() error = %v", err)
	}
	if plan.EFITree != efiTree {
		t.Fatalf("EFITree = %q, want %q", plan.EFITree, efiTree)
	}
	if !strings.Contains(plan.DomainXML, `<source file="`+filepath.Join(result.VMDir, "efi.img")+`"></source>`) {
		t.Fatalf("EFI image disk missing from XML:\n%s", plan.DomainXML)
	}
	if !strings.Contains(plan.DomainXML, `<source file="`+config.Boot.Image+`"></source>`) {
		t.Fatalf("disk drive missing from XML:\n%s", plan.DomainXML)
	}
}

func TestVMExistingEFIImageBoot(t *testing.T) {
	result, config := vmFixture(t)
	efiImage := filepath.Join(t.TempDir(), "efi.img")
	if err := os.WriteFile(efiImage, []byte("existing efi image"), 0o644); err != nil {
		t.Fatalf("write EFI image: %v", err)
	}
	config.Boot.UKI = ""
	config.Boot.EFIImage = efiImage
	config.Boot.ImageSnapshot = false
	plan, err := planVM(result, config, probe{
		lookPath: func(string) (string, error) { return "/usr/bin/virsh", nil },
		stat:     os.Stat,
		access:   func(string) error { return nil },
	})
	if err != nil {
		t.Fatalf("planVM() error = %v", err)
	}
	if plan.EFIImage != efiImage || plan.EFITree != filepath.Join(result.VMDir, "efi") {
		t.Fatalf("EFI plan image=%q tree=%q", plan.EFIImage, plan.EFITree)
	}
	if !strings.Contains(plan.DomainXML, `<source file="`+efiImage+`"></source>`) {
		t.Fatalf("existing EFI image disk missing from XML:\n%s", plan.DomainXML)
	}
	if !strings.Contains(plan.DomainXML, `<source file="`+config.Boot.Image+`"></source>`) {
		t.Fatalf("boot disk missing from XML:\n%s", plan.DomainXML)
	}
	if err := prepareVM(plan, config); err != nil {
		t.Fatalf("prepareVM() error = %v", err)
	}
	if data, err := os.ReadFile(efiImage); err != nil || string(data) != "existing efi image" {
		t.Fatalf("EFI image was modified: %q err=%v", data, err)
	}
}

func TestVMUKIEFIImage(t *testing.T) {
	result, config := vmFixture(t)
	config.EFIDiskImage = true
	config.MediaRunner = fakePreseedRunner{}
	plan, err := planVM(result, config, probe{
		lookPath: func(string) (string, error) { return "/usr/bin/virsh", nil },
		stat:     os.Stat,
		access:   func(string) error { return nil },
	})
	if err != nil {
		t.Fatalf("planVM() error = %v", err)
	}
	efiImage := filepath.Join(result.VMDir, "efi.img")
	if !strings.Contains(plan.DomainXML, `<source file="`+efiImage+`"></source>`) {
		t.Fatalf("EFI image drive missing from XML:\n%s", plan.DomainXML)
	}
	if strings.Contains(plan.DomainXML, "fat:rw:") {
		t.Fatalf("EFI image plan still uses fat:rw:\n%s", plan.DomainXML)
	}
	if err := prepareVM(plan, config); err != nil {
		t.Fatalf("prepareVM() error = %v", err)
	}
	if _, err := os.Stat(efiImage); err != nil {
		t.Fatalf("EFI image missing: %v", err)
	}
}

func TestVMPreseedDrive(t *testing.T) {
	result, config := vmFixture(t)
	result.Disks = []DiskPlan{{
		Name:     "root",
		Format:   DiskQCOW2,
		HostPath: filepath.Join(result.DiskDir, "00-root.qcow2"),
	}}
	preseed := filepath.Join(t.TempDir(), "preseed")
	if err := os.MkdirAll(preseed, 0o755); err != nil {
		t.Fatalf("MkdirAll() error = %v", err)
	}
	config.PreseedDir = preseed
	config.MediaRunner = fakePreseedRunner{}

	plan, err := planVM(result, config, probe{
		lookPath: func(string) (string, error) { return "/usr/bin/virsh", nil },
		stat:     os.Stat,
		access:   func(string) error { return nil },
	})
	if err != nil {
		t.Fatalf("planVM() error = %v", err)
	}
	preseedImage := filepath.Join(result.VMDir, "preseed.img")
	if !strings.Contains(plan.DomainXML, `<source file="`+preseedImage+`"></source>`) || !strings.Contains(plan.DomainXML, `<serial>katl-seed</serial>`) {
		t.Fatalf("preseed disk missing from XML:\n%s", plan.DomainXML)
	}
	if err := prepareVM(plan, config); err != nil {
		t.Fatalf("prepareVM() error = %v", err)
	}
}

func TestVMPreseedImage(t *testing.T) {
	result, config := vmFixture(t)
	result.Disks = []DiskPlan{{
		Name:     "root",
		Format:   DiskQCOW2,
		HostPath: filepath.Join(result.DiskDir, "00-root.qcow2"),
	}}
	image := filepath.Join(t.TempDir(), "preseed.img")
	if err := os.WriteFile(image, []byte("seed"), 0o644); err != nil {
		t.Fatalf("WriteFile() error = %v", err)
	}
	config.PreseedImage = image

	plan, err := planVM(result, config, probe{
		lookPath: func(string) (string, error) { return "/usr/bin/virsh", nil },
		stat:     os.Stat,
		access:   func(string) error { return nil },
	})
	if err != nil {
		t.Fatalf("planVM() error = %v", err)
	}
	if !strings.Contains(plan.DomainXML, `<source file="`+image+`"></source>`) || !strings.Contains(plan.DomainXML, `<serial>katl-seed</serial>`) {
		t.Fatalf("preseed image disk missing from XML:\n%s", plan.DomainXML)
	}
	if err := prepareVM(plan, config); err != nil {
		t.Fatalf("prepareVM() error = %v", err)
	}
}

func TestVMVSock(t *testing.T) {
	result, config := vmFixture(t)
	config.VSock.Enabled = true
	config.VSock.GuestCID = 2048
	plan, err := planVM(result, config, probe{
		lookPath: func(string) (string, error) { return "/usr/bin/virsh", nil },
		stat:     os.Stat,
		access:   func(string) error { return nil },
		output: func(string, ...string) ([]byte, error) {
			return []byte("vhost-vsock-pci guest-cid=<uint32>"), nil
		},
	})
	if err != nil {
		t.Fatalf("planVM() error = %v", err)
	}
	if plan.VSock.GuestCID != 2048 || plan.VSock.Port != 10240 {
		t.Fatalf("vsock = %#v", plan.VSock)
	}
	if plan.VSock.Device != "virtio-vsock,cid=2048" {
		t.Fatalf("vsock device = %q", plan.VSock.Device)
	}
	if !strings.Contains(plan.DomainXML, `<vsock model="virtio">`) || !strings.Contains(plan.DomainXML, `<cid auto="no" address="2048"></cid>`) {
		t.Fatalf("vsock missing from XML:\n%s", plan.DomainXML)
	}
	runner := VMRunner{
		Executor: vmExec{write: "serial ready"},
		probe: probe{
			lookPath: func(string) (string, error) { return "/usr/bin/virsh", nil },
			stat:     os.Stat,
			access:   func(string) error { return nil },
			output: func(string, ...string) ([]byte, error) {
				return []byte("vhost-vsock-pci guest-cid=<uint32>"), nil
			},
		},
	}
	result = runner.Run(context.Background(), result, config)
	if result.VSock.GuestCID != 2048 || result.VSock.Port != 10240 {
		t.Fatalf("result vsock = %#v", result.VSock)
	}
}

func TestVMVSockAutoCID(t *testing.T) {
	result, config := vmFixture(t)
	config.VSock.Enabled = true
	plan, err := planVM(result, config, probe{
		lookPath: func(string) (string, error) { return "/usr/bin/virsh", nil },
		stat:     os.Stat,
		access:   func(string) error { return nil },
		output: func(string, ...string) ([]byte, error) {
			return []byte("vhost-vsock-pci guest-cid=<uint32>"), nil
		},
	})
	if err != nil {
		t.Fatalf("planVM() error = %v", err)
	}
	if plan.VSock.GuestCID != 0 {
		t.Fatalf("planned CID = %d, want libvirt to allocate it", plan.VSock.GuestCID)
	}
	if !strings.Contains(plan.DomainXML, `<cid auto="yes"></cid>`) {
		t.Fatalf("auto CID missing from XML:\n%s", plan.DomainXML)
	}
}

func TestVMVSockLiveCID(t *testing.T) {
	tmp := t.TempDir()
	virsh := filepath.Join(tmp, "virsh")
	writeExecutable(t, virsh, `#!/usr/bin/env bash
set -euo pipefail
if [[ "${1:-}" == "-c" ]]; then
    shift 2
fi
case "${1:-}" in
    define|start|destroy|undefine|console)
        exit 0
        ;;
    dumpxml)
        printf "<domain><devices><vsock model='virtio'><cid auto='yes' address='4321'/></vsock></devices></domain>\n"
        exit 0
        ;;
    domstate)
        printf 'running\n'
        exit 0
        ;;
    *)
        echo "unexpected virsh args: $*" >&2
        exit 40
        ;;
esac
`)
	xmlPath := filepath.Join(tmp, "domain.xml")
	if err := os.WriteFile(xmlPath, []byte("<domain/>"), 0o644); err != nil {
		t.Fatalf("write domain XML: %v", err)
	}
	result, config := vmFixture(t)
	config.VSock.Enabled = true
	config.Agent.RequireHealth = true
	dialed := 0
	runner := VMRunner{
		Executor: LibvirtVMExecutor{
			VirshPath:     virsh,
			DomainName:    "katl-run-1",
			DomainXMLFile: xmlPath,
			PollInterval:  time.Millisecond,
		},
		notifyListen: agentReadyNotify(t),
		AgentConnector: func(_ context.Context, plan VSockPlan, _ string) (AgentHealthClient, error) {
			dialed++
			if plan.GuestCID != 4321 {
				return nil, fmt.Errorf("dialed CID %d, want the live CID", plan.GuestCID)
			}
			return fakeAgentHealth{}, nil
		},
		probe: probe{
			lookPath: func(string) (string, error) { return "/usr/bin/virsh", nil },
			stat:     os.Stat,
			access:   func(string) error { return nil },
			output: func(string, ...string) ([]byte, error) {
				return []byte("vhost-vsock-pci guest-cid=<uint32>"), nil
			},
		},
	}

	var handleCID, planCID uint32
	result = runner.RunWithVM(context.Background(), result, config, func(vm *VMHandle) error {
		handleCID = vm.Result.VSock.GuestCID
		planCID = vm.Plan.VSock.GuestCID
		return vm.CheckAgent()
	})

	if result.Status != StatusPassed {
		t.Fatalf("Status = %q, failure = %q", result.Status, result.FailureSummary)
	}
	if handleCID != 4321 || planCID != 4321 || result.VSock.GuestCID != 4321 {
		t.Fatalf("CIDs handle=%d plan=%d result=%d, want live CID 4321", handleCID, planCID, result.VSock.GuestCID)
	}
	if dialed == 0 {
		t.Fatal("agent was never dialed")
	}
}

type fakeAgentHealth struct{}

func (fakeAgentHealth) Health(context.Context) error { return nil }
func (fakeAgentHealth) Close() error                 { return nil }

func TestVSockHostCheck(t *testing.T) {
	result, config := vmFixture(t)
	config.VSock.Enabled = true
	_, err := planVM(result, config, probe{
		lookPath: func(string) (string, error) { return "/usr/bin/virsh", nil },
		stat:     os.Stat,
		access: func(path string) error {
			if path == "/dev/vhost-vsock" {
				return os.ErrNotExist
			}
			return nil
		},
		output: func(string, ...string) ([]byte, error) {
			return []byte("vhost-vsock-pci guest-cid=<uint32>"), nil
		},
	})
	if err == nil || !strings.Contains(err.Error(), "/dev/vhost-vsock") {
		t.Fatalf("planVM() error = %v", err)
	}

	_, err = planVM(result, config, probe{
		lookPath: func(string) (string, error) { return "/usr/bin/virsh", nil },
		stat:     os.Stat,
		access:   func(string) error { return nil },
	})
	if err != nil {
		t.Fatalf("planVM() error = %v", err)
	}
}

func TestVMRun(t *testing.T) {
	result, config := vmFixture(t)
	runner := VMRunner{
		Executor: vmExec{write: "serial ready"},
		probe: probe{
			lookPath: func(string) (string, error) { return "/usr/bin/virsh", nil },
			stat:     os.Stat,
			access:   func(string) error { return nil },
		},
	}
	result = runner.Run(context.Background(), result, config)
	if result.Status != StatusPassed {
		t.Fatalf("Status = %q", result.Status)
	}
	serial, err := os.ReadFile(result.Artifacts.InstallerSerial)
	if err != nil {
		t.Fatalf("read serial: %v", err)
	}
	if string(serial) != "serial ready" {
		t.Fatalf("serial = %q", serial)
	}
}

func TestVMRunWithVMReportsClosureError(t *testing.T) {
	result, config := vmFixture(t)
	result.Debug = debugMetadata(true)
	runner := VMRunner{
		Executor: vmExec{write: "serial ready", waitForCancel: true},
		probe: probe{
			lookPath: func(string) (string, error) { return "/usr/bin/virsh", nil },
			stat:     os.Stat,
			access:   func(string) error { return nil },
		},
	}

	called := false
	result = runner.RunWithVM(context.Background(), result, config, func(vm *VMHandle) error {
		called = true
		if vm.Result.DomainName != "katl-run-1" {
			t.Fatalf("DomainName = %q", vm.Result.DomainName)
		}
		return errors.New("guest assertion failed")
	})

	if !called {
		t.Fatal("RunWithVM handler was not called")
	}
	if result.Status != StatusFailed || result.FailureSummary != "guest assertion failed" {
		t.Fatalf("result = %#v", result)
	}
	if result.Debug == nil || len(result.Debug.Targets) != 1 {
		t.Fatalf("debug metadata = %#v", result.Debug)
	}
	if result.Debug.Targets[0].DomainName != "katl-run-1" || result.Debug.Targets[0].CleanupCommand == "" {
		t.Fatalf("debug target = %#v", result.Debug.Targets[0])
	}
}

func TestVMExpect(t *testing.T) {
	result, config := vmFixture(t)
	config.Expect = "runtime ready"
	runner := VMRunner{
		Executor: vmExec{write: "runtime ready"},
		probe: probe{
			lookPath: func(string) (string, error) { return "/usr/bin/virsh", nil },
			stat:     os.Stat,
			access:   func(string) error { return nil },
		},
	}
	result = runner.Run(context.Background(), result, config)
	if result.Status != StatusPassed {
		t.Fatalf("Status = %q, failure = %q", result.Status, result.FailureSummary)
	}
}

func TestVMSerialHook(t *testing.T) {
	result, config := vmFixture(t)
	config.Expect = "runtime ready"
	called := false
	config.SerialHooks = []SerialHook{{
		Name:   "handoff",
		Signal: "waiting for config",
		Run: func(_ context.Context, event SerialHookEvent) error {
			called = true
			if !strings.Contains(event.SerialText, "runtime ready") {
				t.Fatalf("SerialText = %q, want final signal", event.SerialText)
			}
			return nil
		},
	}}
	runner := VMRunner{
		Executor: vmExec{write: "waiting for config\nruntime ready\n"},
		probe: probe{
			lookPath: func(string) (string, error) { return "/usr/bin/virsh", nil },
			stat:     os.Stat,
			access:   func(string) error { return nil },
		},
	}
	result = runner.Run(context.Background(), result, config)
	if result.Status != StatusPassed {
		t.Fatalf("Status = %q, failure = %q", result.Status, result.FailureSummary)
	}
	if !called {
		t.Fatal("serial hook was not called")
	}
}

func TestVMFailure(t *testing.T) {
	result, config := vmFixture(t)
	runner := VMRunner{
		Executor: vmExec{err: errors.New("exit status 1")},
		probe: probe{
			lookPath: func(string) (string, error) { return "/usr/bin/virsh", nil },
			stat:     os.Stat,
			access:   func(string) error { return nil },
		},
	}
	result = runner.Run(context.Background(), result, config)
	if result.Status != StatusFailed {
		t.Fatalf("Status = %q", result.Status)
	}
	if !strings.Contains(result.FailureSummary, "exit status 1") {
		t.Fatalf("FailureSummary = %q", result.FailureSummary)
	}
}

func TestVMTimeout(t *testing.T) {
	result, config := vmFixture(t)
	runner := VMRunner{
		Executor: vmExec{write: "boot line 1\nboot line 2\n", err: context.DeadlineExceeded},
		probe: probe{
			lookPath: func(string) (string, error) { return "/usr/bin/virsh", nil },
			stat:     os.Stat,
			access:   func(string) error { return nil },
		},
	}
	result = runner.Run(context.Background(), result, config)
	if result.Status != StatusFailed {
		t.Fatalf("Status = %q", result.Status)
	}
	if !strings.Contains(result.FailureSummary, "libvirt domain timed out; serial tail:") || !strings.Contains(result.FailureSummary, "boot line 2") {
		t.Fatalf("FailureSummary = %q", result.FailureSummary)
	}
}

func TestVMSerialIdleTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		result, config := vmFixture(t)
		config.Expect = "runtime ready"
		config.PollInterval = time.Millisecond
		config.SerialIdleTimeout = 5 * time.Millisecond
		runner := VMRunner{
			Executor: vmExec{write: "Boot0002\n", waitForCancel: true},
			probe: probe{
				lookPath: func(string) (string, error) { return "/usr/bin/virsh", nil },
				stat:     os.Stat,
				access:   func(string) error { return nil },
			},
		}

		result = runner.Run(context.Background(), result, config)
		if result.Status != StatusFailed {
			t.Fatalf("Status = %q", result.Status)
		}
		if !strings.Contains(result.FailureSummary, "libvirt domain serial idle timed out") || !strings.Contains(result.FailureSummary, "Boot0002") {
			t.Fatalf("FailureSummary = %q", result.FailureSummary)
		}
	})
}

func TestVMSerialIdleBlockIO(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		result, config := vmFixture(t)
		config.Expect = "runtime ready"
		config.Timeout = time.Hour
		config.PollInterval = 100 * time.Millisecond
		config.SerialIdleTimeout = 10 * time.Second
		started := time.Now()
		runner := VMRunner{
			Executor: blockIOExec{vmExec: vmExec{write: "Boot0002\n", waitForCancel: true}},
			probe: probe{
				lookPath: func(string) (string, error) { return "/usr/bin/virsh", nil },
				stat:     os.Stat,
				access:   func(string) error { return nil },
			},
		}

		result = runner.Run(context.Background(), result, config)
		if result.Status != StatusFailed {
			t.Fatalf("Status = %q", result.Status)
		}
		if !strings.Contains(result.FailureSummary, "bound while guest block I/O kept advancing") || !strings.Contains(result.FailureSummary, "Boot0002") {
			t.Fatalf("FailureSummary = %q", result.FailureSummary)
		}
		if elapsed := time.Since(started); elapsed < serialIOBound {
			t.Fatalf("failed after %s, before the %s bound", elapsed, serialIOBound)
		}
	})
}

// blockIOExec is a guest whose block I/O advances on every sample.
type blockIOExec struct {
	vmExec
}

func (blockIOExec) blockStats(context.Context) (blockStats, error) {
	return blockStats{WriteReqs: uint64(time.Now().UnixNano())}, nil
}

func TestLibvirtTimeoutSummaryWithoutSerial(t *testing.T) {
	if got := libvirtTimeoutSummary(filepath.Join(t.TempDir(), "missing.log")); got != "libvirt domain timed out" {
		t.Fatalf("libvirtTimeoutSummary() = %q", got)
	}
}

type vmExec struct {
	write         string
	err           error
	waitForCancel bool
}

func (e vmExec) Run(ctx context.Context, _ string, _ []string, serial io.Writer) error {
	if e.write != "" {
		_, _ = io.WriteString(serial, e.write)
	}
	if e.waitForCancel {
		<-ctx.Done()
		return ctx.Err()
	}
	return e.err
}

func hasArg(args []string, want string) bool {
	for _, arg := range args {
		if arg == want {
			return true
		}
	}
	return false
}

func hasArgPrefix(args []string, want string) bool {
	for _, arg := range args {
		if strings.HasPrefix(arg, want) {
			return true
		}
	}
	return false
}

func readDomainXML(t *testing.T, result Result) string {
	t.Helper()
	data, err := os.ReadFile(result.Artifacts.DomainXML)
	if err != nil {
		t.Fatalf("read domain XML: %v", err)
	}
	return string(data)
}

func vmFixture(t *testing.T) (Result, VMConfig) {
	t.Helper()
	root := t.TempDir()
	code := filepath.Join(root, "OVMF_CODE.fd")
	vars := filepath.Join(root, "OVMF_VARS.fd")
	uki := filepath.Join(root, "installer.efi")
	image := filepath.Join(root, "root.raw")
	imageTool := filepath.Join(root, "qemu-img")
	for path, content := range map[string]string{
		code:  "code",
		vars:  "vars",
		uki:   "uki",
		image: "image",
	} {
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatalf("write %s: %v", path, err)
		}
	}
	writeExecutable(t, imageTool, `#!/usr/bin/env bash
set -euo pipefail
touch "${@: -1}"
`)
	result, err := NewRunner(Options{
		StateRoot: root,
		RunID:     "run-1",
	}).Plan(Scenario{Name: "boot"})
	if err != nil {
		t.Fatalf("Plan() error = %v", err)
	}
	return result, VMConfig{
		Boot: VMBoot{
			UKI:           uki,
			Image:         image,
			ImageFormat:   DiskQCOW2,
			ImageSnapshot: true,
		},
		OVMFCode:  code,
		OVMFVars:  vars,
		ImageTool: imageTool,
		KVM:       KVMAuto,
	}
}

func TestCopySerialFromOffsetWritesCompleteLines(t *testing.T) {
	path := filepath.Join(t.TempDir(), "serial.log")
	var out strings.Builder
	var offset int64
	steps := []struct {
		append string
		final  bool
		want   string
	}{
		{"one\ntwo", false, "one\n"},
		{"", false, "one\n"},
		{"\nlast", false, "one\ntwo\n"},
		{"", true, "one\ntwo\nlast\n"},
		{"", true, "one\ntwo\nlast\n"},
	}
	for i, step := range steps {
		f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
		if err != nil {
			t.Fatal(err)
		}
		_, err = f.WriteString(step.append)
		f.Close()
		if err != nil {
			t.Fatal(err)
		}

		if err := copySerialFromOffset(path, &out, &offset, step.final); err != nil {
			t.Fatal(err)
		}
		if got := out.String(); got != step.want {
			t.Errorf("step %d output = %q, want %q", i, got, step.want)
		}
	}
}

func TestLinkDownPrimaryInterface(t *testing.T) {
	result, config := vmFixture(t)
	config.Network.LinkDown = true
	plan, err := planVM(result, config, probe{
		lookPath: func(string) (string, error) { return "/usr/bin/virsh", nil },
		stat:     os.Stat,
		access:   func(string) error { return nil },
	})
	if err != nil {
		t.Fatal(err)
	}

	var domain struct {
		Interfaces []struct {
			Link struct {
				State string `xml:"state,attr"`
			} `xml:"link"`
		} `xml:"devices>interface"`
	}
	if err := xml.Unmarshal([]byte(plan.DomainXML), &domain); err != nil {
		t.Fatal(err)
	}
	if len(domain.Interfaces) != 1 || domain.Interfaces[0].Link.State != "down" {
		t.Fatalf("expected the only interface to be link-down: %+v", domain.Interfaces)
	}
}

func TestVMCommandLineReachesFirmwareBootedGuest(t *testing.T) {
	probeOK := probe{
		lookPath: func(string) (string, error) { return "/usr/bin/virsh", nil },
		stat:     os.Stat,
		access:   func(string) error { return nil },
	}
	type domainDoc struct {
		Cmdline string   `xml:"os>cmdline"`
		OEM     []string `xml:"sysinfo>oemStrings>entry"`
	}
	smbiosMode := regexp.MustCompile(`<smbios mode="sysinfo">`)

	t.Run("ISO boot extends the UKI command line through SMBIOS", func(t *testing.T) {
		result, config := vmFixture(t)
		iso := filepath.Join(t.TempDir(), "installer.iso")
		if err := os.WriteFile(iso, []byte("iso"), 0o644); err != nil {
			t.Fatal(err)
		}
		config.Boot = VMBoot{ISO: iso, DiskFirst: true, CommandLine: []string{"katl.install.mode=auto", "katl.bundle.url=http://192.0.2.1/c.katlcfg"}}
		plan, err := planVM(result, config, probeOK)
		if err != nil {
			t.Fatal(err)
		}
		var domain domainDoc
		if err := xml.Unmarshal([]byte(plan.DomainXML), &domain); err != nil {
			t.Fatal(err)
		}
		want := "io.systemd.stub.kernel-cmdline-extra=katl.install.mode=auto katl.bundle.url=http://192.0.2.1/c.katlcfg"
		if len(domain.OEM) != 1 || domain.OEM[0] != want || !smbiosMode.MatchString(plan.DomainXML) || domain.Cmdline != "" {
			t.Fatalf("domain = %+v, want one OEM string %q and no <cmdline>:\n%s", domain, want, plan.DomainXML)
		}
	})

	t.Run("ISO boot without arguments adds no SMBIOS strings", func(t *testing.T) {
		result, config := vmFixture(t)
		iso := filepath.Join(t.TempDir(), "installer.iso")
		if err := os.WriteFile(iso, []byte("iso"), 0o644); err != nil {
			t.Fatal(err)
		}
		config.Boot = VMBoot{ISO: iso, DiskFirst: true}
		plan, err := planVM(result, config, probeOK)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(plan.DomainXML, "sysinfo") || strings.Contains(plan.DomainXML, "smbios") {
			t.Fatalf("domain XML has SMBIOS data:\n%s", plan.DomainXML)
		}
	})

	t.Run("direct kernel boot keeps its command line", func(t *testing.T) {
		result, config := vmFixture(t)
		dir := t.TempDir()
		kernel, initrd := filepath.Join(dir, "vmlinuz"), filepath.Join(dir, "initrd")
		for _, path := range []string{kernel, initrd} {
			if err := os.WriteFile(path, []byte("x"), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		config.Boot = VMBoot{Kernel: kernel, Initrd: initrd, CommandLine: []string{"console=ttyS0", "katl.install.mode=auto"}}
		plan, err := planVM(result, config, probeOK)
		if err != nil {
			t.Fatal(err)
		}
		var domain domainDoc
		if err := xml.Unmarshal([]byte(plan.DomainXML), &domain); err != nil {
			t.Fatal(err)
		}
		if domain.Cmdline != "console=ttyS0 katl.install.mode=auto" || len(domain.OEM) != 0 {
			t.Fatalf("domain = %+v, want <cmdline> only", domain)
		}
	})
}

func TestPlanVMRunLeaseRequiresNetwork(t *testing.T) {
	env := func(values map[string]string) probe {
		return probe{
			lookPath: func(string) (string, error) { return "/usr/bin/virsh", nil },
			stat:     os.Stat,
			access:   func(string) error { return nil },
			env:      func(name string) string { return values[name] },
		}
	}
	leased := map[string]string{"KATL_VMTEST_RUN_LEASE": "lease-1", "KATL_VMTEST_LIBVIRT_NETWORK": "default"}

	t.Run("refuses default fallback", func(t *testing.T) {
		result, config := vmFixture(t)
		_, err := planVM(result, config, env(leased))
		if err == nil || !strings.Contains(err.Error(), "no libvirt network") {
			t.Fatalf("planVM() error = %v, want refusal for a VM without a network", err)
		}
	})

	t.Run("attached VM plans", func(t *testing.T) {
		result, config := vmFixture(t)
		config.Network.Name = "katl-run-scenario"
		plan, err := planVM(result, config, env(leased))
		if err != nil {
			t.Fatalf("planVM() error = %v", err)
		}
		if !strings.Contains(plan.DomainXML, `<source network="katl-run-scenario"></source>`) {
			t.Fatalf("domain XML missing scenario network:\n%s", plan.DomainXML)
		}
	})

	t.Run("without lease falls back", func(t *testing.T) {
		result, config := vmFixture(t)
		plan, err := planVM(result, config, env(nil))
		if err != nil {
			t.Fatalf("planVM() error = %v", err)
		}
		if !strings.Contains(plan.DomainXML, `<source network="default"></source>`) {
			t.Fatalf("domain XML missing default network:\n%s", plan.DomainXML)
		}
	})
}

func TestVMPlanGraphicsAddsLocalVNCDisplay(t *testing.T) {
	plan := func(graphics bool) string {
		result, config := vmFixture(t)
		config.Graphics = graphics
		planned, err := planVM(result, config, probe{
			lookPath: func(string) (string, error) { return "/usr/bin/virsh", nil },
			stat:     os.Stat,
			access:   func(string) error { return nil },
		})
		if err != nil {
			t.Fatalf("planVM() error = %v", err)
		}
		return planned.DomainXML
	}

	with := plan(true)
	for _, want := range []string{`<graphics type="vnc" autoport="yes">`, `<listen type="address" address="127.0.0.1">`, `<model type="vga" vram="16384">`} {
		if !strings.Contains(with, want) {
			t.Errorf("graphics domain XML missing %q:\n%s", want, with)
		}
	}
	if without := plan(false); strings.Contains(without, "<graphics") || strings.Contains(without, "<video") {
		t.Errorf("domain without graphics has a display:\n%s", without)
	}
}

func TestSerialTail(t *testing.T) {
	serialLog := filepath.Join(t.TempDir(), "runtime-serial.log")
	if err := os.WriteFile(serialLog, []byte("first line\nsecond line\nthird line\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	note := "(serial tail truncated; full serial log: " + serialLog + ")"

	tests := []struct {
		name     string
		maxLines int
		maxBytes int
		want     string
	}{
		{"whole log", 10, 4000, "first line\nsecond line\nthird line"},
		{"line limit", 2, 4000, note + "\nsecond line\nthird line"},
		{"byte limit mid-line", 10, 15, note + "\nthird line"},
		{"byte limit at line start", 10, 10, note + "\nthird line"},
		{"byte limit inside the last line", 10, 5, note},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := serialTail(serialLog, tc.maxLines, tc.maxBytes); got != tc.want {
				t.Errorf("serialTail() = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestLibvirtVMExecutorSurvivesPowerCycle(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("KATL_FAKE_DOMAIN", tmp)
	virsh := filepath.Join(tmp, "virsh")
	writeExecutable(t, virsh, `#!/usr/bin/env bash
set -euo pipefail
if [[ "${1:-}" == "-c" ]]; then
    shift 2
fi
case "${1:-}" in
    define|undefine)
        exit 0
        ;;
    start)
        rm -f "$KATL_FAKE_DOMAIN/stopped"
        echo start >>"$KATL_FAKE_DOMAIN/calls"
        exit 0
        ;;
    destroy)
        touch "$KATL_FAKE_DOMAIN/stopped"
        echo destroy >>"$KATL_FAKE_DOMAIN/calls"
        # The domain stays off long enough for the executor to poll it.
        sleep 0.3
        exit 0
        ;;
    console)
        echo console >>"$KATL_FAKE_DOMAIN/calls"
        while [[ ! -e "$KATL_FAKE_DOMAIN/stopped" ]]; do sleep 0.01; done
        exit 1
        ;;
    domstate)
        if [[ -e "$KATL_FAKE_DOMAIN/stopped" ]]; then printf 'shut off\n'; else printf 'running\n'; fi
        exit 0
        ;;
    dumpxml)
        printf "<domain><devices><vsock model='virtio'><cid auto='yes' address='%s'/></vsock></devices></domain>\n" "$(( 100 + $(grep -c '^start$' "$KATL_FAKE_DOMAIN/calls") ))"
        exit 0
        ;;
    *)
        echo "unexpected virsh args: $*" >&2
        exit 40
        ;;
esac
`)
	xmlPath := filepath.Join(tmp, "domain.xml")
	if err := os.WriteFile(xmlPath, []byte("<domain/>"), 0o644); err != nil {
		t.Fatalf("write domain XML: %v", err)
	}
	executor := LibvirtVMExecutor{
		VirshPath:     virsh,
		DomainName:    "katl-run-1",
		DomainXMLFile: xmlPath,
		PollInterval:  time.Millisecond,
		cycle:         newDomainCycle(),
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- executor.Run(ctx, "", nil, io.Discard) }()
	consoleSessions := func() int {
		data, _ := os.ReadFile(filepath.Join(tmp, "calls"))
		return strings.Count(string(data), "console\n")
	}
	waitForConsoleSessions := func(want int) {
		t.Helper()
		deadline := time.Now().Add(10 * time.Second)
		for consoleSessions() < want {
			if time.Now().After(deadline) {
				t.Fatalf("console sessions = %d, want %d", consoleSessions(), want)
			}
			time.Sleep(5 * time.Millisecond)
		}
	}
	waitForConsoleSessions(1)

	cid, err := executor.powerCycle(ctx)
	if err != nil {
		t.Fatalf("powerCycle() error = %v", err)
	}
	if cid != 102 {
		t.Fatalf("powerCycle() CID = %d, want the CID of the second start", cid)
	}

	// Run must keep owning the domain after the cycle, with a fresh console.
	waitForConsoleSessions(2)
	select {
	case err := <-done:
		t.Fatalf("Run() returned after a power cycle: %v", err)
	default:
	}

	// A stop that no one requested still ends the run.
	if err := os.WriteFile(filepath.Join(tmp, "stopped"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Run() error = %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Run() did not return after the domain shut off")
	}
	if got := consoleSessions(); got != 2 {
		t.Fatalf("console sessions = %d, want one per boot", got)
	}
}

func TestLibvirtVMExecutorWithoutCycleRefusesPowerCycle(t *testing.T) {
	if _, err := (LibvirtVMExecutor{DomainName: "katl-run-1"}).powerCycle(context.Background()); err == nil {
		t.Fatal("powerCycle() error = nil, want refusal")
	}
}
