package vmtest

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/katl-dev/katl/internal/generation"
	"github.com/katl-dev/katl/internal/installer/configapply"
	"github.com/katl-dev/katl/internal/installer/manifest"
)

func TestConfigApplyVMJourneyUsesPublicConfigFlag(t *testing.T) {
	want := []string{"--config", "/tmp/cluster.yaml"}
	if got := configApplyConfigArgs("/tmp/cluster.yaml"); !reflect.DeepEqual(got, want) {
		t.Fatalf("config apply input args = %q, want %q", got, want)
	}
}

func TestConfigApplySmokeRejectsLiveAndStagesNextBoot(t *testing.T) {
	generation.SetWriterVersion("0.0.0-vmtest")
	fixture := runtimeUserspaceFixture(t)
	work := t.TempDir()
	if err := copyOptionalDir(fixture.Root, work); err != nil {
		t.Fatalf("copy runtime fixture: %v", err)
	}
	currentManifest, err := manifest.Decode(strings.NewReader(configApplyCurrentManifest))
	if err != nil {
		t.Fatalf("Decode() error = %v", err)
	}
	metadataPath, err := generation.MetadataPath(work, fixture.GenerationID)
	if err != nil {
		t.Fatalf("MetadataPath() error = %v", err)
	}
	currentRecord, err := generation.ReadRecord(metadataPath)
	if err != nil {
		t.Fatalf("ReadRecord() error = %v", err)
	}
	base := configapply.TrustedBundleRequest{
		Root:            work,
		NodeName:        "cp-1",
		CurrentManifest: currentManifest,
		CurrentRecord:   currentRecord,
		Chown:           func(string, int, int) error { return nil },
		Now:             func() time.Time { return time.Date(2026, 6, 6, 13, 0, 0, 0, time.UTC) },
	}

	rejectedGeneration := "2026.06.06-101"
	rejected, err := configapply.ApplyNodeConfigurationChange(t.Context(), strings.NewReader(configApplyRejectedRequest), withGeneration(base, rejectedGeneration))
	if err == nil || !strings.Contains(err.Error(), "request rejected") {
		t.Fatalf("rejected ApplyNodeConfigurationChange() error = %v, result = %#v", err, rejected)
	}
	if rejected.Audit.Decision != configapply.DecisionRejected || rejected.Audit.RequestedApplyMode != generation.ApplyModeLive {
		t.Fatalf("rejected audit = %#v", rejected.Audit)
	}
	if len(rejected.Audit.Diagnostics) != 1 ||
		rejected.Audit.Diagnostics[0].Domain != configapply.DomainHostConfiguration ||
		rejected.Audit.Diagnostics[0].Decision != configapply.DecisionStagedRequired ||
		rejected.Audit.Diagnostics[0].Classification != configapply.ClassificationOnlineApplicable ||
		!strings.Contains(rejected.Audit.Diagnostics[0].Message, "kernel module configuration is next-boot-only") {
		t.Fatalf("rejected diagnostics = %#v", rejected.Audit.Diagnostics)
	}
	if !strings.Contains(rejected.Audit.FailureReason, "config apply live request rejected for 1 domain") {
		t.Fatalf("rejected failure reason = %q", rejected.Audit.FailureReason)
	}
	assertPathMissing(t, filepath.Join(work, "var/lib/katl/generations", rejectedGeneration))
	assertPathMissing(t, filepath.Join(work, "run/extensions/kubernetes.raw"))
	assertPathMissing(t, filepath.Join(work, "run/confexts/katl-node"))

	acceptedGeneration := "2026.06.06-102"
	accepted, err := configapply.ApplyNodeConfigurationChange(context.Background(), strings.NewReader(configApplyAcceptedRequest), withGeneration(base, acceptedGeneration))
	if err != nil {
		t.Fatalf("accepted ApplyNodeConfigurationChange() error = %v", err)
	}
	if accepted.Audit.Decision != configapply.DecisionAccepted || accepted.Audit.CandidateGeneration != acceptedGeneration {
		t.Fatalf("accepted audit = %#v", accepted.Audit)
	}
	if accepted.Status.AcceptedApplyMode != generation.ApplyModeNextBoot || accepted.Status.Phase != generation.ConfigApplyPhaseNextBoot {
		t.Fatalf("accepted status = %#v", accepted.Status)
	}
	assertFileContains(t, accepted.AuditPath, `"decision": "accepted"`, `"candidateGenerationID": "`+acceptedGeneration+`"`)
	assertFileContains(t, filepath.Join(filepath.Dir(accepted.MetadataPath), "spec.json"), `"previousGenerationID": "`+fixture.GenerationID+`"`, `"payloadVersion": "v1.36.0"`)
	assertFileContains(t, accepted.StatusPath, `"acceptedApplyMode": "next-boot"`, `"phase": "next-boot"`, `"domain": "host-configuration"`)
	assertFileContains(t, filepath.Join(work, "var/lib/katl/generations", acceptedGeneration, "confext/etc/systemd/network/20-unprivileged-accepted.network"), "Address=192.0.2.10/24")
	assertFileContains(t, filepath.Join(work, "var/lib/katl/generations", acceptedGeneration, "confext/etc/extension-release.d/extension-release.katl-node"), "CONFEXT_LEVEL=1")
	assertPathMissing(t, filepath.Join(work, "run/extensions/kubernetes.raw"))
	assertPathMissing(t, filepath.Join(work, "run/confexts/katl-node"))
}

func TestConfigApplyNetworkFixtures(t *testing.T) {
	fixture := runtimeUserspaceFixture(t)
	// The fixtures assign vm.swappiness, which the running kernel exposes.
	swappiness := filepath.Join(fixture.Root, "proc/sys/vm/swappiness")
	if err := os.MkdirAll(filepath.Dir(swappiness), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(swappiness, []byte("60\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	currentManifest, err := manifest.Decode(strings.NewReader(configApplyCurrentManifest))
	if err != nil {
		t.Fatal(err)
	}
	metadataPath, err := generation.MetadataPath(fixture.Root, fixture.GenerationID)
	if err != nil {
		t.Fatal(err)
	}
	currentRecord, err := generation.ReadRecord(metadataPath)
	if err != nil {
		t.Fatal(err)
	}
	base := configapply.TrustedBundleRequest{Root: fixture.Root, NodeName: "cp-1", GenerationID: "planned-network", CurrentManifest: currentManifest, CurrentRecord: currentRecord}
	identities := map[string]string{}

	for _, test := range []struct {
		file, mode string
		network    bool
	}{
		{"live-udev.yaml", generation.ApplyModeLive, false},
		{"live-network.yaml", generation.ApplyModeLive, true},
		{"next-boot-networkd.yaml", generation.ApplyModeNextBoot, true},
	} {
		t.Run(test.file, func(t *testing.T) {
			data, err := os.ReadFile(configApplyFixture(t, test.file))
			if err != nil {
				t.Fatal(err)
			}
			request, err := configapply.DecodeNodeConfigurationChange(strings.NewReader(string(data)), base)
			if err != nil {
				t.Fatal(err)
			}
			identity := request.SourceID + "/" + request.DesiredVersion
			if previous, exists := identities[identity]; exists {
				t.Fatalf("request identity %s is shared with %s", identity, previous)
			}
			identities[identity] = test.file

			plan, err := configapply.PlanTrustedBundle(request)
			if err != nil {
				t.Fatal(err)
			}
			if plan.Plan.Decision.AcceptedMode != test.mode {
				t.Fatalf("apply mode = %s, want %s", plan.Plan.Decision.AcceptedMode, test.mode)
			}
			if !test.network {
				return
			}
			for path, content := range map[string]string{
				"/etc/systemd/network/80-katl-vmtest-dhcp.network": "Name=en*",
				"/etc/systemd/network/30-vmtest-live.netdev":       "Name=katllive0",
				"/etc/systemd/network/10-vmtest-live.link":         "Alias=katl-live-netdev",
			} {
				found := false
				for _, file := range plan.Files {
					found = found || (file.Path == path && strings.Contains(file.Content, content))
				}
				if !found {
					t.Errorf("desired network is missing %s with %q", path, content)
				}
			}
		})
	}
}

func withGeneration(request configapply.TrustedBundleRequest, generationID string) configapply.TrustedBundleRequest {
	request.GenerationID = generationID
	return request
}

func assertFileContains(t *testing.T, path string, wants ...string) {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	text := string(data)
	for _, want := range wants {
		if !strings.Contains(text, want) {
			t.Fatalf("%s missing %q:\n%s", path, want, text)
		}
	}
}

func assertPathMissing(t *testing.T, path string) {
	t.Helper()
	if _, err := os.Stat(path); err == nil {
		t.Fatalf("%s exists, want missing", path)
	} else if !os.IsNotExist(err) {
		t.Fatalf("stat %s: %v", path, err)
	}
}

const configApplyCurrentManifest = `{
  "apiVersion": "install.katl.dev/v1alpha1",
  "kind": "InstallManifest",
  "node": {
    "identity": {
      "hostname": "cp-1",
      "ssh": {
        "authorizedKeys": [
          "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIDAxMjM0NTY3ODlhYmNkZWYwMTIzNDU2Nzg5YWJjZGVm katl"
        ]
      }
    },
    "systemRole": "control-plane"
  },
  "install": {
    "wipeTarget": true,
    "targetDisk": {
      "byID": "disk/by-id/test"
    }
  },
  "katlosImage": {
    "localRef": "images/katlos.raw",
    "sha256": "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
    "sizeBytes": 1024,
    "version": "0.1.0",
    "architecture": "x86_64",
    "role": "install"
  }
}
`

const configApplyRejectedRequest = `apiVersion: katl.dev/v1alpha1
kind: NodeConfigurationChange
metadata:
  sourceID: operator
  desiredVersion: "3"
apply:
  mode: live
spec:
  clusterDefaults:
    hostConfiguration:
      sets:
        rejected-modules:
          files:
            - path: /etc/modprobe.d/80-rejected.conf
              content: |
                options loop max_loop=64
`

const configApplyAcceptedRequest = `apiVersion: katl.dev/v1alpha1
kind: NodeConfigurationChange
metadata:
  sourceID: operator
  desiredVersion: "4"
apply:
  mode: next-boot
spec:
  clusterDefaults:
    hostConfiguration:
      sets:
        accepted-network:
          files:
            - path: /etc/systemd/network/20-unprivileged-accepted.network
              content: |
                [Match]
                Name=*
                [Network]
                Address=192.0.2.10/24
`
