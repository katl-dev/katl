package manifest

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"

	"github.com/katl-dev/katl/internal/managementidentity"
)

const testServerKey = "-----BEGIN PRIVATE KEY-----\nTESTKEYBODY\n-----END PRIVATE KEY-----\n"

func credentialed(t *testing.T) Manifest {
	t.Helper()
	value := Manifest{
		APIVersion: APIVersion,
		Kind:       Kind,
		Node: NodeConfig{
			Identity: NodeIdentity{
				Hostname: "cp-1",
				SSH:      SSHIdentity{AuthorizedKeys: []string{"ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIDAxMjM0NTY3ODlhYmNkZWYwMTIzNDU2Nzg5YWJjZGVm katl"}},
				Management: ManagementIdentity{
					Authentication:    managementidentity.MutualTLS,
					CACertificate:     "ca",
					ServerCertificate: "cert",
					ServerPrivateKey:  testServerKey,
				},
			},
			SystemRole: "control-plane",
		},
		Install: InstallConfig{WipeTarget: true, TargetDisk: DiskSelector{ByID: "disk/by-id/test"}},
		KatlosImage: KatlosImage{
			LocalRef: "images/katlos.raw", SHA256: strings.Repeat("a", 64), SizeBytes: 1024,
			Version: "0.1.0", Architecture: "x86_64", Role: "install",
		},
	}
	if err := Validate(value); err != nil {
		t.Fatal(err)
	}
	return value
}

// Rejects an encoder that strips only the private key: the stored manifest
// must not keep any part of the block, and the caller's value is unchanged.
func TestPersistDropsManagementBlock(t *testing.T) {
	value := credentialed(t)

	data, err := Persist(value).Encode()
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(data, []byte("management")) || bytes.Contains(data, []byte("TESTKEYBODY")) {
		t.Fatalf("persisted manifest keeps management material:\n%s", data)
	}
	if value.Node.Identity.Management.ServerPrivateKey != testServerKey {
		t.Fatal("Persist modified its argument")
	}
}

// Rejects a validator that accepts a persisted manifest still holding the block.
func TestValidatePersistedRefusesManagementBlock(t *testing.T) {
	if err := ValidatePersisted(credentialed(t)); err == nil {
		t.Fatal("ValidatePersisted accepted a management block")
	}
	if err := ValidatePersisted(Persist(credentialed(t)).Manifest()); err != nil {
		t.Fatalf("ValidatePersisted(persisted) = %v", err)
	}
}

// Rejects a reader that fails on, or returns, a legacy block.
func TestDecodePersistedDropsLegacyBlock(t *testing.T) {
	legacy, err := json.Marshal(credentialed(t))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(legacy, []byte("TESTKEYBODY")) {
		t.Fatal("legacy fixture lacks the key")
	}

	got, err := DecodePersisted(bytes.NewReader(legacy))
	if err != nil {
		t.Fatal(err)
	}
	if !got.Node.Identity.Management.Empty() {
		t.Fatalf("DecodePersisted kept %#v", got.Node.Identity.Management)
	}
}

// A rolled-back pre-fix generation decodes the stored manifest with the
// unchanged Validate rule, which requires an mTLS block to be complete. Only
// an absent block passes both rules, so a key-only strip would break boot.
func TestPersistedManifestDecodesUnderLegacyValidation(t *testing.T) {
	data, err := Persist(credentialed(t)).Encode()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Decode(bytes.NewReader(data)); err != nil {
		t.Fatalf("Decode(persisted) = %v", err)
	}

	keyOnly := credentialed(t)
	keyOnly.Node.Identity.Management.ServerPrivateKey = ""
	if err := Validate(keyOnly); err == nil {
		t.Fatal("a key-only strip validates; the whole block would not need to go")
	}
}
