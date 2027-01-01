package systemextensionbundle

import (
	"strings"
	"testing"

	"github.com/katl-dev/katl/internal/extensionprovenance"
	"github.com/katl-dev/katl/internal/extensionrelease"
	"github.com/katl-dev/katl/internal/installer/manifest"
)

func TestRequireAdmissions(t *testing.T) {
	const repository = "registry.example/driver"
	pin := "sha256:" + strings.Repeat("a", 64)
	node := manifest.NodeConfig{
		SystemExtensionPolicy: extensionprovenance.Policy{Provenance: extensionprovenance.Required},
		SystemExtensions:      []manifest.SystemExtension{{Bundle: repository + "@" + pin, OCIManifestDigest: pin}},
	}
	policy, err := node.SystemExtensionPolicy.Digest(extensionrelease.ValidateRepository)
	if err != nil {
		t.Fatal(err)
	}
	report, err := extensionprovenance.Policy{}.Digest(extensionrelease.ValidateRepository)
	if err != nil {
		t.Fatal(err)
	}
	verified := extensionprovenance.Record{Repository: repository, OCIManifestDigest: pin, PolicyDigest: policy, Verdict: extensionprovenance.Verified}
	record := func(change func(*extensionprovenance.Record)) []extensionprovenance.Record {
		changed := verified
		change(&changed)
		return []extensionprovenance.Record{changed}
	}
	for _, test := range []struct {
		name    string
		records []extensionprovenance.Record
		want    string // empty means accepted
	}{
		{name: "verified", records: []extensionprovenance.Record{verified}},
		{name: "no record", want: "has no provenance record"},
		{name: "admitted under the looser policy", records: record(func(r *extensionprovenance.Record) { r.PolicyDigest = report }), want: "has no provenance record for the current policy"},
		{name: "another digest", records: record(func(r *extensionprovenance.Record) { r.OCIManifestDigest = "sha256:" + strings.Repeat("b", 64) }), want: "has no provenance record"},
		{name: "unsigned", records: record(func(r *extensionprovenance.Record) { r.Verdict = extensionprovenance.Unsigned }), want: "is unsigned"},
	} {
		t.Run(test.name, func(t *testing.T) {
			err := RequireAdmissions(node, test.records, nil)
			if test.want == "" && err != nil || test.want != "" && (err == nil || !strings.Contains(err.Error(), test.want)) {
				t.Fatalf("RequireAdmissions() = %v, want %q", err, test.want)
			}
		})
	}

	reporting := node
	reporting.SystemExtensionPolicy = extensionprovenance.Policy{}
	if err := RequireAdmissions(reporting, nil, nil); err != nil {
		t.Fatalf("report policy requires a record: %v", err)
	}
}

// Only the artifact that the target release binds is exempt: a release name on
// another digest earns no trust.
func TestRequireAdmissionsExemptsTheReleaseArtifact(t *testing.T) {
	const repository = "ghcr.io/katl-dev/extensions/driver"
	target := extensionrelease.Target{Version: "2027.1.1", Flavour: "standard", Architecture: "x86_64", RuntimeInterface: "katl-runtime-1"}
	target.Kernel.Release, target.Kernel.RuntimeSHA256 = "6.12.0-katl", strings.Repeat("c", 64)
	bound := "sha256:" + strings.Repeat("a", 64)
	release := &extensionrelease.Manifest{
		Target:     target,
		Extensions: map[string]string{repository: repository + ":v1@" + bound},
	}
	if err := release.Validate(); err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		name    string
		digest  string
		release *extensionrelease.Manifest
		refused bool
	}{
		{name: "bound artifact", digest: bound, release: release},
		{name: "another digest", digest: "sha256:" + strings.Repeat("b", 64), release: release, refused: true},
		{name: "no release manifest", digest: bound, refused: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			node := manifest.NodeConfig{
				SystemExtensionPolicy: extensionprovenance.Policy{Provenance: extensionprovenance.Required},
				SystemExtensions: []manifest.SystemExtension{{
					Release: repository, ReleaseTarget: &target, OCIManifestDigest: test.digest, ResolvedBundle: repository + "@" + test.digest,
				}},
			}
			if err := RequireAdmissions(node, nil, test.release); (err != nil) != test.refused {
				t.Fatalf("RequireAdmissions() = %v, want refused %t", err, test.refused)
			}
		})
	}
}
