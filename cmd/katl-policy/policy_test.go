package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const baseSource = `
version = 3

[tier.implement]
model = "sonnet"
effort = "high"

[tier.search]
model = "haiku"

[codex.delivery]
model = "gpt-6.2-sol"
effort = "medium"

[host]
implementation_jobs = 7
`

var now = time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC)

func writeFile(t *testing.T, dir, name, content string) string {
	t.Helper()
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestLoadPolicy(t *testing.T) {
	for _, tc := range []struct {
		name         string
		local        string // empty means no override file
		wantVersion  string
		wantImpl     string
		wantSearch   string
		wantCodex    string
		wantJobs     int
		wantWarning  string
		wantErrorHas string
	}{
		{name: "no override", wantVersion: "r3", wantImpl: "sonnet high", wantSearch: "haiku", wantCodex: "gpt-6.2-sol medium", wantJobs: 7},
		{
			name: "override changes one field and keeps the rest",
			local: `version = 2
reason = "try opus"
expires = 2026-11-29T00:00:00Z
[tier.implement]
model = "opus"
[host]
implementation_jobs = 4
`,
			wantVersion: "r3+l2", wantImpl: "opus high", wantSearch: "haiku", wantCodex: "gpt-6.2-sol medium", wantJobs: 4,
		},
		{
			name: "override without expiry never lapses",
			local: `version = 1
reason = "standing"
[codex.delivery]
effort = "high"
`,
			wantVersion: "r3+l1", wantImpl: "sonnet high", wantSearch: "haiku", wantCodex: "gpt-6.2-sol high", wantJobs: 7,
		},
		{
			name: "expired override is ignored with a warning",
			local: `version = 2
reason = "yesterday only"
expires = 2026-11-28T11:59:59Z
[tier.implement]
model = "opus"
`,
			wantVersion: "r3", wantImpl: "sonnet high", wantSearch: "haiku", wantCodex: "gpt-6.2-sol medium", wantJobs: 7,
			wantWarning: "expired",
		},
		{
			name:         "override without reason",
			local:        "version = 2\n[tier.implement]\nmodel = \"opus\"\n",
			wantErrorHas: "needs a reason",
		},
		{
			name:         "override naming an unknown tier",
			local:        "version = 2\nreason = \"typo\"\n[tier.implemnt]\nmodel = \"opus\"\n",
			wantErrorHas: `unknown tier "implemnt"`,
		},
		{
			name:         "override with an unknown key",
			local:        "version = 2\nreason = \"typo\"\nexpiry = 2026-12-01T00:00:00Z\n",
			wantErrorHas: "expiry",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			base := writeFile(t, dir, "policy.toml", baseSource)
			local := filepath.Join(dir, "policy.local.toml")
			if tc.local != "" {
				writeFile(t, dir, "policy.local.toml", tc.local)
			}

			var warnings bytes.Buffer
			got, err := loadPolicy(base, local, now, &warnings)
			if tc.wantErrorHas != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErrorHas) {
					t.Fatalf("error = %v, want one containing %q", err, tc.wantErrorHas)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}

			if got.Version != tc.wantVersion {
				t.Errorf("version = %q, want %q", got.Version, tc.wantVersion)
			}
			for name, want := range map[string]string{"implement": tc.wantImpl, "search": tc.wantSearch} {
				if sel, err := got.lookup(name); err != nil || sel.String() != want {
					t.Errorf("%s = %q, %v; want %q", name, sel.String(), err, want)
				}
			}
			if sel, err := got.lookup("codex.delivery"); err != nil || sel.String() != tc.wantCodex {
				t.Errorf("codex.delivery = %q, %v; want %q", sel.String(), err, tc.wantCodex)
			}
			if got.Host.ImplementationJobs != tc.wantJobs {
				t.Errorf("jobs = %d, want %d", got.Host.ImplementationJobs, tc.wantJobs)
			}
			if tc.wantWarning == "" && warnings.Len() != 0 {
				t.Errorf("unexpected warning %q", &warnings)
			}
			if tc.wantWarning != "" && !strings.Contains(warnings.String(), tc.wantWarning) {
				t.Errorf("warning = %q, want one containing %q", &warnings, tc.wantWarning)
			}
		})
	}
}

func TestRepositoryPolicy(t *testing.T) {
	var warnings bytes.Buffer
	got, err := loadPolicy("../../"+repoPolicyPath, filepath.Join(t.TempDir(), "none.toml"), now, &warnings)
	if err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]string{
		"orchestrator":         "sonnet high",
		"coordinator":          "opus medium",
		"main":                 "sonnet low",
		"architect":            "opus medium",
		"implement":            "sonnet high",
		"implement-planned":    "sonnet medium",
		"implement-mechanical": "haiku",
		"design-review":        "fable medium",
		"mechanical":           "sonnet low",
		"search":               "haiku",
		"verifier":             "haiku",
		"codex.delivery":       "gpt-6.2-sol medium",
		"codex.reviewer":       "gpt-6.2-astra medium",
		"codex.debugger":       "gpt-6.2-astra high",
		"codex.rebase":         "gpt-6.1-terra medium",
	} {
		if sel, err := got.lookup(name); err != nil || sel.String() != want {
			t.Errorf("%s = %q, %v; want %q", name, sel.String(), err, want)
		}
	}
	if got.Host.ImplementationJobs != 7 {
		t.Errorf("jobs = %d, want 7", got.Host.ImplementationJobs)
	}
}

func TestRunCommands(t *testing.T) {
	dir := t.TempDir()
	t.Setenv(repoPolicyEnv, writeFile(t, dir, "policy.toml", baseSource))
	t.Setenv(localPolicyEnv, writeFile(t, dir, "policy.local.toml", "version = 2\nreason = \"trial\"\n[tier.search]\nmodel = \"sonnet\"\n"))

	var out, errOut bytes.Buffer
	if err := run([]string{"get", "search"}, nil, &out, &errOut, now); err != nil {
		t.Fatal(err)
	}
	if out.String() != "sonnet\n" {
		t.Errorf("get search = %q, want %q", &out, "sonnet\n")
	}

	out.Reset()
	if err := run([]string{"get", "codex.delivery"}, nil, &out, &errOut, now); err != nil || out.String() != "gpt-6.2-sol medium\n" {
		t.Errorf("get codex.delivery = %q, %v", &out, err)
	}

	out.Reset()
	if err := run([]string{"show"}, nil, &out, &errOut, now); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(out.String(), "policy r3+l2\n") || !strings.Contains(out.String(), "override: trial\n") {
		t.Errorf("show = %q, want the combined version and the override reason", &out)
	}

	if err := run([]string{"get", "nonesuch"}, nil, &out, &errOut, now); err == nil {
		t.Error("get of an unknown tier succeeded")
	}
}
