package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestParseReleasePin(t *testing.T) {
	for _, tc := range []struct {
		name, content, want string
	}{
		{name: "final", content: "v2026.11.7\n", want: "v2026.11.7"},
		{name: "no trailing newline", content: "v2026.11.7", want: "v2026.11.7"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := parseReleasePin(upgradeBaselineFile, []byte(tc.content))
			if err != nil || got.Tag() != tc.want {
				t.Fatalf("parseReleasePin(%q) = %v, %v, want %s", tc.content, got, err, tc.want)
			}
		})
	}

	for _, tc := range []struct {
		name, content, offending string
	}{
		{name: "candidate", content: "v2026.11.7-rc.1\n", offending: `"v2026.11.7-rc.1"`},
		{name: "missing v", content: "2026.11.7\n", offending: `"2026.11.7"`},
		{name: "empty", content: "", offending: `""`},
		{name: "blank line", content: "\n", offending: `""`},
		{name: "second tag", content: "v2026.11.7\nv2026.11.6\n", offending: `"v2026.11.7\nv2026.11.6"`},
		{name: "trailing blank line", content: "v2026.11.7\n\n", offending: `"v2026.11.7\n"`},
		{name: "CRLF", content: "v2026.11.7\r\n", offending: `"v2026.11.7\r"`},
		{name: "leading space", content: " v2026.11.7\n", offending: `" v2026.11.7"`},
		{name: "trailing space", content: "v2026.11.7 \n", offending: `"v2026.11.7 "`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := parseReleasePin(upgradeBaselineFile, []byte(tc.content))
			if err == nil {
				t.Fatalf("parseReleasePin(%q) = %v, want an error", tc.content, got)
			}
			for _, part := range []string{upgradeBaselineFile, "final KatlOS release tag", tc.offending} {
				if !strings.Contains(err.Error(), part) {
					t.Errorf("parseReleasePin(%q) error %q does not contain %s", tc.content, err, part)
				}
			}
		})
	}
}

func TestBaselineTag(t *testing.T) {
	pin := filepath.Join(t.TempDir(), "pin.txt")
	if err := os.WriteFile(pin, []byte("v2026.11.5\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	var stdout strings.Builder
	// The file wins over stdin, which names another release.
	if err := baselineTag([]string{pin}, strings.NewReader("v2026.11.8\n"), &stdout); err != nil || stdout.String() != "v2026.11.5\n" {
		t.Fatalf("baseline-tag %s = %q, %v, want v2026.11.5", pin, stdout.String(), err)
	}

	stdout.Reset()
	if err := baselineTag(nil, strings.NewReader("v2026.11.8\n"), &stdout); err != nil || stdout.String() != "v2026.11.8\n" {
		t.Fatalf("baseline-tag < pin = %q, %v, want v2026.11.8", stdout.String(), err)
	}

	if err := os.WriteFile(pin, []byte("v2026.11.5-rc.1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	err := baselineTag([]string{pin}, strings.NewReader(""), &stdout)
	if err == nil || !strings.Contains(err.Error(), pin) || strings.Contains(err.Error(), upgradeBaselineFile) {
		t.Errorf("baseline-tag %s error = %v, want one naming %s and not %s", pin, err, pin, upgradeBaselineFile)
	}
}
