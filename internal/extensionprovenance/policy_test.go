package extensionprovenance

import (
	"reflect"
	"strings"
	"testing"

	"github.com/katl-dev/katl/internal/extensionrelease"
)

func TestDecide(t *testing.T) {
	for _, tt := range []struct {
		name    string
		classes []Class
		listed  bool
		want    Verdict
	}{
		{"unrelated signer", []Class{OutOfScope}, true, Unsigned},
		{"wrong source", []Class{Failed}, true, Invalid},
		{"stale root", []Class{Indeterminate}, true, Unavailable},
		{"bad signature and stale root", []Class{Indeterminate, Failed}, true, Invalid},
		{"valid, other predicate and unrelated signer", []Class{Valid, OutOfScope, OutOfScope}, true, Verified},
		{"valid despite failed and indeterminate", []Class{Failed, Indeterminate, Valid}, false, Verified},
		{"failed despite listing error", []Class{Failed}, false, Invalid},
		{"listing error", nil, false, Unavailable},
		{"no referrers", nil, true, Unsigned},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if got := Decide(tt.classes, tt.listed); got != tt.want {
				t.Fatalf("Decide(%v, %t) = %q, want %q", tt.classes, tt.listed, got, tt.want)
			}
		})
	}
}

func TestRefusal(t *testing.T) {
	record := Record{
		Repository: "ghcr.io/example/extensions/tailscale", OCIManifestDigest: "sha256:" + strings.Repeat("a", 64),
		Reason: "signature does not verify",
	}
	const refusal = "system extension ghcr.io/example/extensions/tailscale@sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa failed provenance verification: signature does not verify"
	for _, policy := range []Policy{{}, {Provenance: Report}, {Provenance: Required}} {
		record.Verdict = Invalid
		if err := policy.Refusal(record); err == nil || err.Error() != refusal {
			t.Errorf("provenance %q refusal of an invalid record = %v, want %q", policy.Provenance, err, refusal)
		}
	}
	for _, policy := range []Policy{{}, {Provenance: Report}} {
		for _, verdict := range []Verdict{Verified, Unavailable, Unsigned, Inherited} {
			record.Verdict = verdict
			if err := policy.Refusal(record); err != nil {
				t.Errorf("provenance %q refused a %s record: %v", policy.Provenance, verdict, err)
			}
		}
	}
}

func TestPolicyDigest(t *testing.T) {
	for _, tt := range []struct {
		name   string
		policy Policy
		want   string
	}{
		{"absent", Policy{}, "sha256:e5dd28ba516cba0a480810d6fdd34832c3733dde65294668e009ba964976c2b4"},
		{"explicit defaults", Policy{Provenance: Report, Sources: []Source{}}, "sha256:e5dd28ba516cba0a480810d6fdd34832c3733dde65294668e009ba964976c2b4"},
		{"normalized sources", Policy{Provenance: Required, Sources: []Source{
			{Repository: "registry.example/extensions", GitHub: "C/Source"},
			{Repository: "ghcr.io/Example/Extensions/*", GitHub: "z/source"},
			{Repository: "GHCR.IO/EXAMPLE/EXTENSIONS/*", GitHub: "A/Source"},
			{Repository: "ghcr.io/example/extensions/*", GitHub: "a/source"},
		}}, "sha256:09b68094f2970f9e97bdc900660594418eb2864d2bc4516b8496c0d9afd44c79"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			before := append([]Source(nil), tt.policy.Sources...)
			got, err := tt.policy.Digest(extensionrelease.ValidateRepository)
			if err != nil || got != tt.want {
				t.Fatalf("Digest() = %q, %v, want %q", got, err, tt.want)
			}
			if len(before) != 0 && !reflect.DeepEqual(tt.policy.Sources, before) {
				t.Fatalf("Digest mutated sources to %v", tt.policy.Sources)
			}
		})
	}
}

func TestInvalidPolicy(t *testing.T) {
	for _, tt := range []struct {
		name   string
		policy Policy
		want   string
	}{
		{"unknown mode", Policy{Provenance: "enforce"}, "unknown provenance policy"},
		{"bad GitHub source", Policy{Sources: []Source{{"ghcr.io/acme/driver", "acme"}}}, "sources[0].github"},
		{"empty repository", Policy{Sources: []Source{{"/*", "acme/driver"}}}, "sources[0].repository"},
		{"tagged repository", Policy{Sources: []Source{{"ghcr.io/acme/driver:latest", "acme/driver"}}}, "sources[0].repository"},
		{"registry-wide wildcard", Policy{Sources: []Source{{"registry.example.com/*", "acme/driver"}}}, "name a repository subtree instead, such as registry.example.com/team/*"},
		{"unterminated wildcard", Policy{Sources: []Source{{"ghcr.io/acme/*/driver", "acme/driver"}}}, "sources[0].repository"},
		{"noncanonical repository", Policy{Sources: []Source{{"acme/driver", "acme/driver"}}}, "sources[0].repository"},
		{"trailing whitespace", Policy{Sources: []Source{{"ghcr.io/acme/driver ", "acme/driver"}}}, "sources[0].repository"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if err := tt.policy.Validate(extensionrelease.ValidateRepository); err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("Validate() = %v, want %s", err, tt.want)
			}
			if got, err := tt.policy.Digest(extensionrelease.ValidateRepository); got != "" || err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("Digest() = %q, %v, want empty digest and %s", got, err, tt.want)
			}
		})
	}
}

func TestSourceBinding(t *testing.T) {
	policy := Policy{Sources: []Source{
		{Repository: "GHCR.IO/Example/Extensions/*", GitHub: "Build/Recipes"},
		{Repository: "ghcr.io/example/extensions/tailscale", GitHub: "Team/Tailscale"},
		{Repository: "registry.example/team/extension", GitHub: "Team/Extension"},
	}}
	for _, tt := range []struct {
		name, repository, source string
		class                    Class
		hint                     *Source
	}{
		{"GHCR default", "ghcr.io/example/extensions", "https://github.com/Example/Extensions", Valid, nil},
		{"prefix does not match sibling", "ghcr.io/example/extensions-other/tailscale", "https://github.com/example/extensions-other", Valid, nil},
		{"subtree match", "ghcr.io/example/extensions/tailscale", "https://github.com/BUILD/recipes", Valid, nil},
		{"exact match joins subtree", "ghcr.io/example/extensions/tailscale", "https://github.com/team/tailscale", Valid, nil},
		{"override replaces default", "ghcr.io/example/extensions/tailscale", "https://github.com/example/extensions", Failed, nil},
		{"explicit third-party registry", "registry.example/team/extension", "https://github.com/team/extension", Valid, nil},
		{"missing third-party mapping", "registry.example/team/other", "https://github.com/Team/Other", OutOfScope,
			&Source{Repository: "registry.example/team/other", GitHub: "team/other"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got := policy.BindSource(tt.repository, tt.source)
			if got.Class != tt.class || !reflect.DeepEqual(got.Hint, tt.hint) {
				t.Fatalf("BindSource = %q, hint %+v, want %q, hint %+v", got.Class, got.Hint, tt.class, tt.hint)
			}
		})
	}
}

func TestRegistryWideSourceBinding(t *testing.T) {
	policy := Policy{Sources: []Source{{Repository: "ghcr.io/*", GitHub: "registry/recipes"}}}
	got := policy.AllowedSources("ghcr.io/example/extension")
	want := []string{"https://github.com/example/extension"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("AllowedSources() = %v, want %v", got, want)
	}
}

func TestMatchSigner(t *testing.T) {
	const workflow = "https://github.com/katl-dev/katl/.github/workflows/extension-build.yml@"
	const issuer = "https://token.actions.githubusercontent.com"
	const runner = "github-hosted"
	const final = "extension-workflow/v2026.11.9"
	const rc = "extension-workflow/v2026.11.9-rc.1"
	const revision = "899531e0f885501b5b8520a9bd95bc83345eaa5b"
	const later = "extension-workflow/v2026.11.10"
	ordered := strings.Repeat("b", 40)
	other := strings.Repeat("a", 40)
	released := map[string]string{
		final: revision, rc: revision,
		"extension-workflow/v2026.11.10-beta.1": revision,
		"extension-workflow/v2026.11.9-dev.1":   other,
		"v2026.11.9":                            other,
		"extension-workflow/v2026.11.1":         ordered,
		"extension-workflow/v2026.11.9-rc.2":    ordered,
		later:                                   ordered,
	}
	for _, tt := range []struct {
		name, san, signer, issuer, runner, want string
	}{
		{"final tag", workflow + "refs/tags/" + final, "", issuer, runner, final},
		{"rc tag", workflow + "refs/tags/" + rc, "", issuer, runner, rc},
		{"released SHA", workflow + revision, "", issuer, runner, final},
		{"released SHA in version order", workflow + ordered, "", issuer, runner, later},
		{"SHA with no qualifying tag", workflow + other, "", issuer, runner, ""},
		{"branch", workflow + "refs/heads/main", "", issuer, runner, ""},
		{"alpha tag", workflow + "refs/tags/extension-workflow/v2026.11.9-alpha.1", "", issuer, runner, ""},
		{"tag overflows version grammar", workflow + "refs/tags/extension-workflow/v2026.11.18446744073709551616", "", issuer, runner, ""},
		{"wrong workflow", strings.Replace(workflow, "extension-build.yml", "other.yml", 1) + revision, "", issuer, runner, ""},
		{"wrong signer URI", workflow + revision, workflow + other, issuer, runner, ""},
		{"wrong issuer", workflow + revision, "", "https://example.invalid", runner, ""},
		{"wrong runner", workflow + revision, "", issuer, "self-hosted", ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if tt.signer == "" {
				tt.signer = tt.san
			}
			got, ok := MatchSigner(tt.issuer, tt.san, tt.signer, tt.runner, released)
			if got != tt.want || ok != (tt.want != "") {
				t.Fatalf("MatchSigner = %q, %t, want %q", got, ok, tt.want)
			}
		})
	}
}

func TestRequiredRefusal(t *testing.T) {
	record := Record{Repository: "ghcr.io/example/extensions/tailscale", OCIManifestDigest: "sha256:" + strings.Repeat("a", 64)}
	required := Policy{Provenance: Required}
	for verdict, refused := range map[Verdict]bool{Verified: false, Unsigned: true, Unavailable: true, Inherited: true, Invalid: true} {
		record.Verdict = verdict
		if err := required.Refusal(record); (err != nil) != refused {
			t.Errorf("required Refusal(%s) = %v, want refused %t", verdict, err, refused)
		}
		if err := (Policy{}).Refusal(record); (err != nil) != (verdict == Invalid) {
			t.Errorf("report Refusal(%s) = %v", verdict, err)
		}
	}
}
