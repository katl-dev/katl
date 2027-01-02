package configbundle

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"unicode"

	"github.com/distribution/reference"
	"github.com/katl-dev/katl/internal/extensionprovenance"
	"github.com/katl-dev/katl/internal/extensionrelease"
	"github.com/katl-dev/katl/internal/installer/manifest"
	"github.com/katl-dev/katl/internal/installer/systemextensionbundle"
)

var admissionTestDigest = "sha256:" + strings.Repeat("a", 64)

// fakeAdmitter counts what reaches the registry and the verifier.
type fakeAdmitter struct {
	verdicts map[string]extensionprovenance.Record
	cancel   context.CancelFunc
	resolved []string
	admitted []string
	// held is each node's stored record and running its recorded references.
	held    map[string]extensionprovenance.Record
	running map[string]string
}

func (f *fakeAdmitter) Runs(_ context.Context, node, ref, digest string) (bool, error) {
	return f.running[node] == ref && digest == admissionTestDigest, nil
}

func (f *fakeAdmitter) Recorded(_ context.Context, node string, repository reference.Named, digest string, policy extensionprovenance.Policy) (*extensionprovenance.Record, error) {
	record, ok := f.held[node]
	if !ok {
		return nil, nil
	}
	policyDigest, err := policy.Digest(extensionrelease.ValidateRepository)
	if err != nil {
		return nil, err
	}
	record.Repository, record.OCIManifestDigest, record.PolicyDigest = repository.Name(), digest, policyDigest
	return &record, nil
}

func (f *fakeAdmitter) ResolveTag(_ context.Context, ref string) (string, error) {
	f.resolved = append(f.resolved, ref)
	return admissionTestDigest, nil
}

func (f *fakeAdmitter) Admit(_ context.Context, repository reference.Named, digest string, policy extensionprovenance.Policy) (extensionprovenance.Record, []extensionprovenance.Source, error) {
	f.admitted = append(f.admitted, repository.Name())
	if f.cancel != nil {
		f.cancel()
	}
	record := f.verdicts[repository.Name()]
	if record.Verdict == "" {
		record.Verdict = extensionprovenance.Unsigned
	}
	policyDigest, err := policy.Digest(extensionrelease.ValidateRepository)
	record.Repository, record.OCIManifestDigest, record.PolicyDigest = repository.Name(), digest, policyDigest
	return record, []extensionprovenance.Source{{Repository: repository.Name(), GitHub: "owner/repo"}}, err
}

func bundleSelections(references ...string) []systemextensionbundle.Selection {
	var selections []systemextensionbundle.Selection
	for _, ref := range references {
		selections = append(selections, systemextensionbundle.Selection{Bundle: ref})
	}
	return selections
}

func TestAdmissionPinsAndJudgesOnce(t *testing.T) {
	const tagged = "registry.invalid/driver:stable"
	pinned := tagged + "@" + admissionTestDigest
	other := extensionprovenance.Policy{Sources: []extensionprovenance.Source{{Repository: "registry.invalid/team/*", GitHub: "owner/repo"}}}
	for _, test := range []struct {
		name     string
		nodes    []admissionNode
		resolved []string
		admitted []string
		want     []string
	}{
		{
			name: "one bundle on three nodes",
			nodes: []admissionNode{
				{name: "a", selections: bundleSelections(tagged)},
				{name: "b", selections: bundleSelections(tagged)},
				{name: "c", selections: bundleSelections(tagged)},
			},
			resolved: []string{tagged},
			admitted: []string{"registry.invalid/driver"},
			want:     []string{pinned, pinned, pinned},
		},
		{
			name:     "one manifest in two repositories",
			nodes:    []admissionNode{{name: "a", selections: bundleSelections(tagged, "registry.invalid/copy:stable")}},
			resolved: []string{tagged, "registry.invalid/copy:stable"},
			admitted: []string{"registry.invalid/driver", "registry.invalid/copy"},
			want:     []string{pinned, "registry.invalid/copy:stable@" + admissionTestDigest},
		},
		{
			name: "another policy",
			nodes: []admissionNode{
				{name: "a", selections: bundleSelections(tagged)},
				{name: "b", policy: other, selections: bundleSelections(tagged)},
			},
			resolved: []string{tagged},
			admitted: []string{"registry.invalid/driver", "registry.invalid/driver"},
			want:     []string{pinned, pinned},
		},
		{
			name:     "already pinned",
			nodes:    []admissionNode{{name: "a", selections: bundleSelections(pinned)}},
			admitted: []string{"registry.invalid/driver"},
			want:     []string{pinned},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			admitter := &fakeAdmitter{}
			got, err := admitExtensions(context.Background(), admitter, test.nodes)
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(admitter.resolved, test.resolved) || !reflect.DeepEqual(admitter.admitted, test.admitted) {
				t.Fatalf("resolved %v and admitted %v, want %v and %v", admitter.resolved, admitter.admitted, test.resolved, test.admitted)
			}

			var references []string
			for _, node := range test.nodes {
				records := got.records[node.name]
				if len(records) != len(node.selections) {
					t.Fatalf("node %s records = %+v", node.name, records)
				}
				policyDigest, err := node.policy.Digest(extensionrelease.ValidateRepository)
				if err != nil {
					t.Fatal(err)
				}
				for i, selection := range got.selections[node.name] {
					references = append(references, selection.Bundle)
					repository := manifest.SystemExtension{Bundle: selection.Bundle}.Repository()
					if records[i].Repository != repository || records[i].OCIManifestDigest != admissionTestDigest || records[i].PolicyDigest != policyDigest {
						t.Fatalf("node %s record %d does not bind its selection: %+v", node.name, i, records[i])
					}
				}
			}
			if !reflect.DeepEqual(references, test.want) {
				t.Fatalf("selections = %v, want %v", references, test.want)
			}
		})
	}
}

func TestAdmissionSkipsReleaseOwned(t *testing.T) {
	nodes := []admissionNode{{name: "a", selections: []systemextensionbundle.Selection{
		{Release: "registry.invalid/driver"},
		{Bundle: "registry.invalid/removed:stable", State: manifest.SystemExtensionAbsent},
	}}}
	admitter := &fakeAdmitter{}
	got, err := admitExtensions(context.Background(), admitter, nodes)
	if err != nil {
		t.Fatal(err)
	}
	if len(admitter.resolved)+len(admitter.admitted) != 0 || len(got.records["a"]) != 0 {
		t.Fatalf("admitted a selection that takes no admission: %v %v %+v", admitter.resolved, admitter.admitted, got.records)
	}
	want := []ExtensionReportEntry{{Node: "a", Repository: "registry.invalid/driver"}}
	if !reflect.DeepEqual(got.report, want) || !reflect.DeepEqual(got.selections["a"], nodes[0].selections) {
		t.Fatalf("report = %+v, selections = %+v", got.report, got.selections["a"])
	}
}

func TestAdmissionRefusesInvalid(t *testing.T) {
	admitter := &fakeAdmitter{verdicts: map[string]extensionprovenance.Record{
		"registry.invalid/forged": {Verdict: extensionprovenance.Invalid, Reason: "sha256:11: bad signature\nsha256:22: subject \x1b[31mmismatch\r"},
	}}
	got, err := admitExtensions(context.Background(), admitter, []admissionNode{
		{name: "a", selections: bundleSelections("registry.invalid/driver:stable")},
		{name: "b", selections: bundleSelections("registry.invalid/forged:stable")},
	})
	if err == nil {
		t.Fatal("an invalid selection was admitted")
	}
	message := err.Error()
	want := "node b: system extension registry.invalid/forged@" + admissionTestDigest + " failed provenance verification: sha256:11: bad signature; sha256:22: subject"
	if !strings.HasPrefix(message, want) || !strings.Contains(message, "no node was changed") || strings.ContainsFunc(message, func(c rune) bool { return !unicode.IsPrint(c) }) {
		t.Fatalf("refusal = %q", message)
	}
	if !reflect.DeepEqual(got, admissions{}) {
		t.Fatalf("a refusal returned material: %+v", got)
	}
}

func TestAdmissionRefusesUnverifiedUnderRequiredPolicy(t *testing.T) {
	nodes := []admissionNode{{name: "a", policy: extensionprovenance.Policy{Provenance: extensionprovenance.Required}, selections: bundleSelections("registry.invalid/driver:stable")}}
	_, err := admitExtensions(context.Background(), &fakeAdmitter{}, nodes)
	if err == nil || !strings.Contains(err.Error(), "requires verified provenance") {
		t.Fatalf("error = %v, want a refusal", err)
	}
}

func TestAdmissionCutShortIsNotAVerdict(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	admitter := &fakeAdmitter{cancel: cancel}
	_, err := admitExtensions(ctx, admitter, []admissionNode{{name: "a", selections: bundleSelections("registry.invalid/driver:stable")}})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("error = %v, want cancellation", err)
	}
}

func TestPlanConfigurationAdmitsPlannedNodes(t *testing.T) {
	source := strings.Replace(validSourceConfig(), "  defaults:\n", "  defaults:\n    systemExtensions:\n      - bundle: registry.invalid/userspace:stable\n", 1)
	path := writeSource(t, source)
	unadmitted, err := PlanConfiguration(BuildRequest{SourcePath: path})
	if err != nil {
		t.Fatal(err)
	}
	if len(unadmitted.SystemExtensionAdmissions) != 0 || len(unadmitted.SystemExtensionReport) != 0 {
		t.Fatalf("admitted without an admitter: %+v", unadmitted.SystemExtensionAdmissions)
	}
	names := make([]string, 0, len(unadmitted.Plan.Nodes))
	for _, node := range unadmitted.Plan.Nodes {
		names = append(names, node.Name)
		if got := unadmitted.SystemExtensionSelections[node.Name][0].Bundle; got != "registry.invalid/userspace:stable" {
			t.Fatalf("selection without an admitter = %q", got)
		}
	}

	admitter := &fakeAdmitter{}
	planned, err := PlanConfiguration(BuildRequest{SourcePath: path, ExtensionAdmitter: admitter, Planning: PlanningInputs{Nodes: names[:1]}})
	if err != nil {
		t.Fatal(err)
	}
	want := fmt.Sprintf("registry.invalid/userspace:stable@%s", admissionTestDigest)
	if got := planned.SystemExtensionSelections[names[0]][0].Bundle; got != want {
		t.Fatalf("planned selection = %q, want %q", got, want)
	}
	if len(planned.SystemExtensionAdmissions) != 1 || len(planned.SystemExtensionAdmissions[names[0]]) != 1 || len(planned.SystemExtensionReport) != 1 {
		t.Fatalf("admissions = %+v, report = %+v", planned.SystemExtensionAdmissions, planned.SystemExtensionReport)
	}
}

func TestAdmissionKeepsWhatTheNodeHolds(t *testing.T) {
	const tagged = "registry.invalid/driver:stable"
	verdicts := func(verdict extensionprovenance.Verdict, reason string) extensionprovenance.Record {
		return extensionprovenance.Record{Verdict: verdict, Reason: reason}
	}
	pinned := tagged + "@" + admissionTestDigest
	for _, test := range []struct {
		name       string
		held       extensionprovenance.Record
		running    string
		collected  extensionprovenance.Record
		want       extensionprovenance.Record
		reference  string
		reverified bool
		collects   int
	}{
		{name: "verified is not collected again", held: verdicts(extensionprovenance.Verified, "a"), want: verdicts(extensionprovenance.Verified, "a"), reference: pinned, reverified: true},
		{name: "unsigned is not collected again", held: verdicts(extensionprovenance.Unsigned, ""), want: verdicts(extensionprovenance.Unsigned, ""), reference: pinned, reverified: true},
		{name: "unavailable recovers", held: verdicts(extensionprovenance.Unavailable, "a"), collected: verdicts(extensionprovenance.Unsigned, ""), want: verdicts(extensionprovenance.Unsigned, ""), reference: pinned, collects: 1},
		{name: "still unavailable is unchanged", held: verdicts(extensionprovenance.Unavailable, "a"), collected: verdicts(extensionprovenance.Unavailable, "b"), want: verdicts(extensionprovenance.Unavailable, "a"), reference: pinned, reverified: true, collects: 1},
		{name: "running reference is kept", held: verdicts(extensionprovenance.Verified, "a"), running: tagged, want: verdicts(extensionprovenance.Verified, "a"), reference: tagged, reverified: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			admitter := &fakeAdmitter{
				held:     map[string]extensionprovenance.Record{"a": test.held},
				running:  map[string]string{"a": test.running},
				verdicts: map[string]extensionprovenance.Record{"registry.invalid/driver": test.collected},
			}
			got, err := admitExtensions(context.Background(), admitter, []admissionNode{{name: "a", selections: bundleSelections(tagged)}})
			if err != nil {
				t.Fatal(err)
			}
			record := got.records["a"][0]
			if record.Verdict != test.want.Verdict || record.Reason != test.want.Reason || got.report[0].Reverified != test.reverified || len(admitter.admitted) != test.collects {
				t.Fatalf("record = %+v, reverified = %v, collected %d times", record, got.report[0].Reverified, len(admitter.admitted))
			}
			if reference := got.selections["a"][0].Bundle; reference != test.reference {
				t.Fatalf("reference = %q, want %q", reference, test.reference)
			}
		})
	}
}
