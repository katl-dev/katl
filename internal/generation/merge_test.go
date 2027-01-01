package generation

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/katl-dev/katl/internal/extensionfacts"
	"github.com/katl-dev/katl/internal/extensionrecord"
	"github.com/katl-dev/katl/internal/generation/generationtest"
	"github.com/katl-dev/katl/internal/installer/confext"
)

const mergeTestID = "1"

// mergedSystem renders systemd's reports in the shape that
// `systemd-sysext|confext status|list --json=short` prints on KatlOS.
type mergedSystem struct {
	// hierarchies maps a command and hierarchy to its merged image names.
	hierarchies map[string]map[string][]string
	// sources maps a command and image name to the resolved path list reports.
	sources map[string]map[string]string
}

func (s mergedSystem) run(_ context.Context, argv []string) ([]byte, error) {
	command := argv[0]
	var entries []string
	switch argv[1] {
	case "status":
		for _, hierarchy := range slices.Sorted(maps.Keys(s.hierarchies[command])) {
			quoted := make([]string, len(s.hierarchies[command][hierarchy]))
			for i, name := range s.hierarchies[command][hierarchy] {
				quoted[i] = fmt.Sprintf("%q", name)
			}
			entries = append(entries, fmt.Sprintf(`{"hierarchy":%q,"extensions":[%s],"since":null}`, hierarchy, strings.Join(quoted, ",")))
		}
	case "list":
		for _, name := range slices.Sorted(maps.Keys(s.sources[command])) {
			entries = append(entries, fmt.Sprintf(`{"name":%q,"type":"raw","path":%q,"time":1798740281511705}`, name, s.sources[command][name]))
		}
	}
	return []byte("[" + strings.Join(entries, ",") + "]\n"), nil
}

type mergeFixture struct {
	root   string
	system mergedSystem
}

// writeMergedRecord writes the release record that a merged image exposes.
func (f mergeFixture) writeMergedRecord(t *testing.T, class extensionrecord.Class, name, content string) {
	t.Helper()
	path, err := extensionrecord.Path(class, name)
	if err != nil {
		t.Fatal(err)
	}
	mustWrite(t, filepath.Join(f.root, path), content, 0o644)
}

// newMergeFixture publishes a generation that selects the Kubernetes payload,
// which is mounted, the endpoint advertiser sysext, a sysext bundle and a confext
// bundle both named alpha, and the generated confext, on a system that merged
// exactly what the generation merges.
func newMergeFixture(t *testing.T, attach func(*ExtensionRecords) *ExtensionRecords) mergeFixture {
	t.Helper()
	useWriterVersion(t, "2026.11.9")
	root := t.TempDir()
	record := activationRecord(t, root, mergeTestID, "kubernetes")
	record.Confexts[0].Name = GeneratedConfextName
	record.Confexts[0].ActivationPath = "/run/confexts/" + GeneratedConfextName

	sum := sha256.Sum256([]byte("alpha"))
	digest := hex.EncodeToString(sum[:])
	ref := record.Sysexts[0]
	ref.Name, ref.SHA256, ref.PayloadVersion, ref.ArtifactVersion = "alpha", digest, "1.0.0", "1.0.0"
	ref.Path = filepath.Join(GenerationRecordsDir, mergeTestID, "sysext", "alpha.raw")
	ref.ActivationPath = "/run/extensions/alpha.raw"
	record.Sysexts = append(record.Sysexts, ref)
	ref.Path = filepath.Join(GenerationRecordsDir, mergeTestID, "bundled-confext", "alpha.raw")
	ref.ActivationPath = "/run/confexts/alpha.raw"
	record.BundledConfexts = []ExtensionRef{ref}
	advertiser := record.Sysexts[0]
	advertiser.Name = EndpointAdvertiserExtensionName
	advertiser.Path = filepath.Join(GenerationRecordsDir, mergeTestID, "sysext", "endpoint-advertiser.raw")
	advertiser.ActivationPath = "/run/extensions/endpoint-advertiser.raw"
	record.Sysexts = append(record.Sysexts, advertiser)

	bundle := func(repository, oci, role string, class extensionrecord.Class, release extensionrecord.Record) ExtensionEntry {
		entry := testExtensionEntry(repository, oci, testBundleDigestA, "operator")
		// A kind that activation merges.
		entry.Record.ArtifactKind, entry.Record.Requires = "katl.system-extension.v1", nil
		entry.Payloads = []ExtensionPayload{{FileName: "alpha.raw", Role: role, SHA256: digest}}
		entry.Record.Images = []extensionfacts.Image{{FileName: "alpha.raw", Class: class, ReleaseRecord: release, Paths: kubeletPaths()}}
		return entry
	}
	entries := []ExtensionEntry{
		bundle("ghcr.io/example/alpha", testOCIDigestA, extensionrecord.SysextRole, extensionrecord.Sysext,
			extensionrecord.Record{extensionrecord.ID: "_any"}),
		bundle("ghcr.io/example/alpha-config", testOCIDigestB, extensionrecord.ConfextRole, extensionrecord.Confext,
			extensionrecord.Record{extensionrecord.ID: "katlos", extensionrecord.VersionID: "1"}),
	}
	layer := testLayer(advertiser.SHA256, "endpoint-advertiser.raw", kubeletPaths())

	spec := SpecFromRecord(record)
	status, err := NewGenerationStatus(spec, CommitStateCandidate, BootStatePending, HealthStateUnknown, time.Date(2026, 6, 10, 8, 0, 0, 0, time.UTC))
	if err != nil {
		t.Fatal(err)
	}
	records := &ExtensionRecords{Extensions: entries, Layers: []LayerEntry{layer}}
	if attach != nil {
		records = attach(records)
	}
	var written ExtensionRecords
	if records != nil {
		written = *records
	}
	if err := WriteGeneration(root, spec, status, written); err != nil {
		t.Fatal(err)
	}
	if records == nil {
		dir, err := GenerationDir(root, mergeTestID)
		if err != nil {
			t.Fatal(err)
		}
		generationtest.PredateAttachments(t, dir)
	}

	generation := filepath.Join(GenerationRecordsDir, mergeTestID)
	fixture := mergeFixture{root: root, system: mergedSystem{
		hierarchies: map[string]map[string][]string{
			"systemd-sysext":  {"/usr": {"alpha"}, "/opt": {"endpoint-advertiser"}},
			"systemd-confext": {"/etc": {"alpha", GeneratedConfextName}},
		},
		sources: map[string]map[string]string{
			"systemd-sysext": {
				"alpha":               generation + "/sysext/alpha.raw",
				"endpoint-advertiser": generation + "/sysext/endpoint-advertiser.raw",
			},
			"systemd-confext": {
				"alpha":              generation + "/bundled-confext/alpha.raw",
				GeneratedConfextName: generation + "/confext",
			},
		},
	}}
	fixture.writeMergedRecord(t, extensionrecord.Sysext, "alpha", "ID=_any\n")
	fixture.writeMergedRecord(t, extensionrecord.Sysext, "endpoint-advertiser", "ID=katlos\nSYSEXT_ID=katl-kubernetes\n")
	fixture.writeMergedRecord(t, extensionrecord.Confext, "alpha", "ID=katlos\nVERSION_ID=1\n")
	fixture.renderGeneratedConfext(t, record.Confexts[0].Compatibility)
	return fixture
}

// renderGeneratedConfext merges the release record that the confext renderer
// writes for a generation.
func (f mergeFixture) renderGeneratedConfext(t *testing.T, compatibility ConfextCompatibility) {
	t.Helper()
	tree, err := confext.RenderGenerationTree(confext.GenerationTreeRequest{
		GenerationsRoot: t.TempDir(),
		GenerationID:    mergeTestID,
		Extension: confext.ExtensionRelease{
			Name:         GeneratedConfextName,
			ID:           compatibility.ID,
			VersionID:    compatibility.VersionID,
			ConfextLevel: compatibility.ConfextLevel,
		},
		Chown: func(string, int, int) error { return nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	record, err := os.ReadFile(tree.ExtensionReleasePath)
	if err != nil {
		t.Fatal(err)
	}
	f.writeMergedRecord(t, extensionrecord.Confext, GeneratedConfextName, string(record))
}

func TestObserveMerge(t *testing.T) {
	generation := filepath.Join(GenerationRecordsDir, mergeTestID)
	for _, test := range []struct {
		name    string
		records func(*ExtensionRecords) *ExtensionRecords
		change  func(*testing.T, mergeFixture)
		want    []string
		summary string
	}{
		{
			name:    "merged set spread over hierarchies equals the selection",
			summary: "generation=1 sysexts=2 confexts=2 records=compared",
		},
		{
			name: "selected confext skipped by the merge",
			change: func(_ *testing.T, f mergeFixture) {
				f.system.hierarchies["systemd-confext"]["/etc"] = []string{GeneratedConfextName}
			},
			want: []string{"confext image alpha: selected but not merged"},
		},
		{
			name: "unexpected image merged",
			change: func(_ *testing.T, f mergeFixture) {
				f.system.hierarchies["systemd-sysext"]["/usr"] = []string{"alpha", "stray"}
				f.system.sources["systemd-sysext"]["stray"] = "/var/lib/extensions/stray.raw"
			},
			want: []string{"sysext image stray: merged but not selected (from /var/lib/extensions/stray.raw)"},
		},
		{
			name: "available image that is not merged",
			change: func(_ *testing.T, f mergeFixture) {
				f.system.sources["systemd-sysext"]["stray"] = "/var/lib/extensions/stray.raw"
			},
		},
		{
			name: "same name merged from another source",
			change: func(_ *testing.T, f mergeFixture) {
				f.system.sources["systemd-sysext"]["alpha"] = "/etc/extensions/alpha.raw"
			},
			want: []string{"sysext image alpha: activation source is /etc/extensions/alpha.raw, want " + generation + "/sysext/alpha.raw"},
		},
		{
			name: "confext record differs",
			change: func(t *testing.T, f mergeFixture) {
				f.writeMergedRecord(t, extensionrecord.Confext, "alpha", "ID=katlos\nVERSION_ID=2\n")
			},
			want: []string{`confext image alpha: release record differs in VERSION_ID: "2", want "1"`},
		},
		{
			name: "Katl layer and generated confext differ",
			change: func(t *testing.T, f mergeFixture) {
				f.writeMergedRecord(t, extensionrecord.Sysext, "endpoint-advertiser", "ID=katlos\nSYSEXT_ID=other\n")
				f.writeMergedRecord(t, extensionrecord.Confext, GeneratedConfextName, "ID=katlos\nVERSION_ID=0.0.9\nCONFEXT_LEVEL=1\n")
			},
			want: []string{
				`sysext image endpoint-advertiser: release record differs in SYSEXT_ID: "other", want "katl-kubernetes"`,
				`confext image zzzz-katl-node: release record differs in VERSION_ID: "0.0.9", want "0.1.0"`,
			},
		},
		{
			name: "merged release record absent",
			change: func(t *testing.T, f mergeFixture) {
				if err := os.Remove(filepath.Join(f.root, "usr/lib/extension-release.d/extension-release.alpha")); err != nil {
					t.Fatal(err)
				}
			},
			want: []string{"sysext image alpha: merged release record is missing"},
		},
		{
			name: "records lack a selected bundle image",
			records: func(records *ExtensionRecords) *ExtensionRecords {
				records.Extensions = records.Extensions[:1]
				return records
			},
			want: []string{"confext image alpha: the generation holds no record for it"},
		},
		{
			name: "uninventoried image keeps the set and source checks",
			records: func(records *ExtensionRecords) *ExtensionRecords {
				image := &records.Extensions[0].Record.Images[0]
				image.ReleaseRecord, image.Paths, image.Uninventoried = nil, nil, "no release record"
				return records
			},
			summary: "generation=1 sysexts=2 confexts=2 records=compared uncompared=sysext:alpha",
		},
		{
			name: "uninventoried image not merged",
			records: func(records *ExtensionRecords) *ExtensionRecords {
				image := &records.Extensions[0].Record.Images[0]
				image.ReleaseRecord, image.Paths, image.Uninventoried = nil, nil, "no release record"
				return records
			},
			change: func(_ *testing.T, f mergeFixture) {
				f.system.hierarchies["systemd-sysext"]["/usr"] = nil
			},
			want: []string{"sysext image alpha: selected but not merged"},
		},
		{
			name:    "records lack a selected Katl layer",
			records: func(records *ExtensionRecords) *ExtensionRecords { records.Layers = nil; return records },
			want:    []string{"sysext image endpoint-advertiser: the generation holds no record for it"},
		},
		{
			name:    "writer that recorded only layers",
			records: func(records *ExtensionRecords) *ExtensionRecords { records.Extensions = nil; return records },
			change: func(t *testing.T, f mergeFixture) {
				f.writeMergedRecord(t, extensionrecord.Sysext, "endpoint-advertiser", "ID=katlos\nSYSEXT_ID=other\n")
			},
			want: []string{`sysext image endpoint-advertiser: release record differs in SYSEXT_ID: "other", want "katl-kubernetes"`},
		},
		{
			name: "mounted extension is not expected in the merge",
			records: func(records *ExtensionRecords) *ExtensionRecords {
				records.Extensions[0].Record.ArtifactKind = extensionfacts.ABIArtifactKind
				return records
			},
			change: func(_ *testing.T, f mergeFixture) {
				f.system.hierarchies["systemd-sysext"]["/usr"] = nil
				delete(f.system.sources["systemd-sysext"], "alpha")
			},
			summary: "generation=1 sysexts=1 confexts=2 records=compared",
		},
		{
			name: "mounted extension merged as well",
			records: func(records *ExtensionRecords) *ExtensionRecords {
				records.Extensions[0].Record.ArtifactKind = extensionfacts.ABIArtifactKind
				return records
			},
			want: []string{"sysext image alpha: merged although the generation mounts it (from " + generation + "/sysext/alpha.raw)"},
		},
		{
			name:    "writer without records compares no Katl layer",
			records: func(*ExtensionRecords) *ExtensionRecords { return nil },
			summary: "generation=1 sysexts=2 confexts=2 records=none uncompared=confext:alpha,sysext:alpha,sysext:endpoint-advertiser",
		},
		{
			name:    "writer without records still compares the generated confext",
			records: func(*ExtensionRecords) *ExtensionRecords { return nil },
			change: func(t *testing.T, f mergeFixture) {
				f.writeMergedRecord(t, extensionrecord.Confext, GeneratedConfextName, "ID=katlos\nVERSION_ID=0.1.0\n")
			},
			want: []string{`confext image zzzz-katl-node: release record differs in CONFEXT_LEVEL: "", want "1"`},
		},
		{
			name:    "writer without records still requires the merge",
			records: func(*ExtensionRecords) *ExtensionRecords { return nil },
			change: func(_ *testing.T, f mergeFixture) {
				f.system.hierarchies["systemd-sysext"]["/usr"] = nil
			},
			want: []string{"sysext image alpha: selected but not merged"},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			fixture := newMergeFixture(t, test.records)
			if test.change != nil {
				test.change(t, fixture)
			}

			got, err := ObserveMerge(t.Context(), fixture.root, mergeTestID, fixture.system.run)
			if err != nil {
				t.Fatal(err)
			}

			if failures := got.Failures(); !slices.Equal(failures, test.want) {
				t.Errorf("Failures() = %q, want %q", failures, test.want)
			}
			if test.summary != "" && got.Summary() != test.summary {
				t.Errorf("Summary() = %q, want %q", got.Summary(), test.summary)
			}
		})
	}
}

// A generation whose records are lost must stay a rollback target once it has
// been accepted, while a candidate must not pass unchecked.
func TestObserveMergeDamagedRecords(t *testing.T) {
	for _, test := range []struct {
		name     string
		accepted bool
	}{
		{name: "candidate"},
		{name: "accepted generation", accepted: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			fixture := newMergeFixture(t, nil)
			dir, err := GenerationDir(fixture.root, mergeTestID)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.Remove(filepath.Join(dir, extensionRecordsFile)); err != nil {
				t.Fatal(err)
			}
			if test.accepted {
				spec, _, err := ReadGeneration(fixture.root, mergeTestID)
				if err != nil {
					t.Fatal(err)
				}
				status, err := NewGenerationStatus(spec, CommitStateCommitted, BootStateGood, HealthStateHealthy, time.Date(2026, 6, 10, 8, 5, 0, 0, time.UTC))
				if err != nil {
					t.Fatal(err)
				}
				if err := WriteGenerationStatus(fixture.root, spec, status); err != nil {
					t.Fatal(err)
				}
			}

			got, err := ObserveMerge(t.Context(), fixture.root, mergeTestID, fixture.system.run)

			if !test.accepted {
				if !errors.Is(err, ErrExtensionRecordsDamaged) {
					t.Fatalf("ObserveMerge() error = %v, want %v", err, ErrExtensionRecordsDamaged)
				}
				return
			}
			if err != nil || len(got.Failures()) != 0 || got.RecordsUnreadable == "" {
				t.Fatalf("ObserveMerge() = %+v, %v, want a pass that reports unreadable records", got, err)
			}
		})
	}
}

func TestObserveMergeFailsWithoutAReport(t *testing.T) {
	fixture := newMergeFixture(t, nil)
	failed := errors.New("exit status 1")

	_, err := ObserveMerge(t.Context(), fixture.root, mergeTestID, func(context.Context, []string) ([]byte, error) {
		return nil, failed
	})

	if !errors.Is(err, failed) {
		t.Fatalf("ObserveMerge() error = %v, want %v", err, failed)
	}
}

// After a live Kubernetes upgrade an unchanged image stays merged from the
// previous generation's copy. Only an identical copy that Katl keeps counts, and
// only on the running system.
func TestObserveRunningMergeAcceptsKatlCopies(t *testing.T) {
	for _, test := range []struct {
		name, path, content string
		passes              bool
	}{
		{name: "copy of another generation", path: GenerationRecordsDir + "/0/sysext/alpha.raw", content: "alpha", passes: true},
		{name: "other build of another generation", path: GenerationRecordsDir + "/0/sysext/alpha.raw", content: "other"},
		{name: "identical file elsewhere", path: "/etc/extensions/alpha.raw", content: "alpha"},
	} {
		t.Run(test.name, func(t *testing.T) {
			f := newMergeFixture(t, nil)
			file := filepath.Join(f.root, test.path)
			if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
				t.Fatal(err)
			}
			mustWrite(t, file, test.content, 0o644)
			f.system.sources["systemd-sysext"]["alpha"] = test.path

			running, err := ObserveRunningMerge(context.Background(), f.root, mergeTestID, f.system.run)
			if err != nil {
				t.Fatal(err)
			}
			if got := running.Passed(extensionrecord.Sysext, "alpha"); got != test.passes {
				t.Fatalf("running passed = %t, want %t: %v", got, test.passes, running.Failures())
			}
			boot, err := ObserveMerge(context.Background(), f.root, mergeTestID, f.system.run)
			if err != nil {
				t.Fatal(err)
			}
			if boot.Passed(extensionrecord.Sysext, "alpha") {
				t.Fatal("the boot check accepted a file that activation did not verify")
			}
		})
	}
}
