package vmtest

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/xml"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// TPM gives a VM an emulated TPM 2.0. libvirt keeps the TPM's state under the
// domain UUID, so VMs with the same identity have the same TPM.
//
// The zero value derives the identity from the domain name: the TPM survives
// power cycles and redefinitions of that domain, and undefining the domain
// removes its state. NewTPM returns an identity that outlives its domains.
type TPM struct {
	uuid string
	uri  string
	dir  string
}

// NewTPM returns a TPM that VMs on the libvirt connection uri share, as the
// boots of one machine do. An empty uri selects the connection a VM uses by
// default. Its state is kept when a domain is undefined and removed when the
// test ends.
func NewTPM(t testing.TB, uri string) *TPM {
	t.Helper()
	var random [16]byte
	if _, err := rand.Read(random[:]); err != nil {
		t.Fatalf("create TPM identity: %v", err)
	}
	tpm := &TPM{uuid: formatUUID(random, 4), uri: libvirtURI(uri, os.Getenv), dir: t.TempDir()}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		if err := tpm.Clear(ctx); err != nil {
			t.Errorf("remove TPM state: %v", err)
		}
	})
	return tpm
}

// Clear removes the state of a TPM from NewTPM, so that the next VM with it
// gets a new TPM. No domain may be using it.
func (tpm *TPM) Clear(ctx context.Context) error {
	if tpm.uuid == "" {
		return fmt.Errorf("only a TPM from NewTPM can be cleared")
	}
	virsh := runVirsh(tpm.uri)
	// libvirt removes TPM state only while undefining a domain with its UUID,
	// so define one that never starts. It carries vmtest ownership, so a sweep
	// removes it, and the state, if this process dies in between.
	name := "katl-tpm-" + tpm.uuid[:8]
	definition, err := libvirtDomainXML(libvirtDomain{
		Name:          name,
		Accel:         "qemu",
		RAMMiB:        64,
		CPUs:          1,
		Network:       "default",
		Metadata:      vmtestMetadata,
		MetadataLease: os.Getenv("KATL_VMTEST_RUN_LEASE"),
		MetadataRun:   os.Getenv("KATL_VMTEST_RUN_ID"),
		TPMUUID:       tpm.uuid,
	})
	if err != nil {
		return fmt.Errorf("render domain %s: %w", name, err)
	}
	path := filepath.Join(tpm.dir, name+".xml")
	if err := os.WriteFile(path, []byte(definition), 0o644); err != nil {
		return err
	}
	if _, err := virsh(ctx, "define", path); err != nil {
		return fmt.Errorf("define domain %s: %w", name, err)
	}
	if _, err := virsh(ctx, "undefine", name, "--tpm"); err != nil {
		return fmt.Errorf("undefine domain %s: %w", name, err)
	}
	return nil
}

// domainUUID returns the UUID of the domain named name that has this TPM.
func (tpm *TPM) domainUUID(name string) string {
	if tpm.uuid != "" {
		return tpm.uuid
	}
	sum := sha256.Sum256([]byte("katl-vmtest-tpm\x00" + name))
	return formatUUID([16]byte(sum[:16]), 8)
}

// outlivesDomain reports whether undefining a domain must keep the TPM state.
func (tpm *TPM) outlivesDomain() bool {
	return tpm != nil && tpm.uuid != ""
}

// formatUUID renders value as an RFC 9562 UUID of the given version.
func formatUUID(value [16]byte, version byte) string {
	value[6] = value[6]&0x0f | version<<4
	value[8] = value[8]&0x3f | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", value[0:4], value[4:6], value[6:8], value[8:10], value[10:16])
}

// requireTPMEmulation checks that the libvirt that will run the domain can
// emulate a TPM 2.0, which needs swtpm on the libvirt host.
func requireTPMEmulation(virsh, uri, virtType string, probe probe) error {
	output, err := probe.output(virsh, "-c", uri, "domcapabilities", "--virttype", virtType, "--machine", "q35")
	if err != nil {
		return fmt.Errorf("read libvirt domain capabilities: %w: %s", err, output)
	}
	var capabilities struct {
		TPM struct {
			Supported string `xml:"supported,attr"`
			Enums     []struct {
				Name   string   `xml:"name,attr"`
				Values []string `xml:"value"`
			} `xml:"enum"`
		} `xml:"devices>tpm"`
	}
	if err := xml.Unmarshal(output, &capabilities); err != nil {
		return fmt.Errorf("parse libvirt domain capabilities: %w", err)
	}
	if capabilities.TPM.Supported == "yes" {
		for _, enum := range capabilities.TPM.Enums {
			if enum.Name != "backendModel" {
				continue
			}
			for _, value := range enum.Values {
				if value == "emulator" {
					return nil
				}
			}
		}
	}
	return PrereqError{Missing: []MissingPrerequisite{{
		Name:   "swtpm",
		Detail: fmt.Sprintf("libvirt at %s cannot emulate a TPM; install swtpm and swtpm-tools where libvirtd runs", uri),
	}}}
}
