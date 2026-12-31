package scriptstest

import (
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"

	"github.com/katl-dev/katl/internal/gittest"
)

// releaseNoteEntries commits each message in turn and returns the entries of
// the resulting release notes, in order and without their commit links.
func releaseNoteEntries(t *testing.T, messages []string) []string {
	t.Helper()
	dir := t.TempDir()
	runGit(t, dir, "init", "--quiet")
	for _, message := range messages {
		runGit(t, dir, "commit", "--quiet", "--allow-empty", "--cleanup=verbatim", "-m", message)
	}
	cmd := exec.Command(filepath.Join(repoRoot(t), "scripts", "katl-release-artifacts"), "notes", "2026.7.0-dev.1")
	cmd.Dir = dir
	cmd.Env = append(gittest.Env(environmentWithout("KATL_RELEASE_TARGET"), dir), "KATL_REPO_ROOT="+dir)
	output, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("notes failed: %v\n%s", err, output)
	}
	changes, _, _ := strings.Cut(string(output), "\n## Verify\n")
	var entries []string
	for _, line := range strings.Split(changes, "\n") {
		if entry, ok := strings.CutPrefix(line, "- "); ok {
			entry, _, _ = strings.Cut(entry, " ([`")
			entries = append(entries, entry)
		}
	}
	return entries
}

func TestReleaseNoteKeys(t *testing.T) {
	t.Parallel()
	// A squash body ends with co-author lines, which leaves the trailers that
	// the pull request wrote outside the final trailer block.
	const coAuthors = "\n\nCo-authored-by: Someone <someone@example.com>\n"
	note := func(subject, text string, keys ...string) string {
		message := subject + "\n\nRelease-Note: " + text
		for _, key := range keys {
			message += "\nRelease-Note-Key: " + key
		}
		return message
	}

	got := releaseNoteEntries(t, []string{
		note("kernel: a", "standard 1", "kernel-standard") + coAuthors,
		note("kernel: b", "lts 1", "kernel-lts"),
		note("kernel: c", "both 2", "kernel-standard", "kernel-lts"),
		note("kernel: d", "lts 3", "kernel-lts") + coAuthors,
		note("tool: a", "tool 1", "tool"),
		note("tool: b", "skip", "tool"),
		note("other: a", "both 4", "a", "b"),
		note("other: b", "a 5", "a"),
		note("other: c", "b 6", "b"),
		"storage: Zeroed disks",
		"Boot: keep the menu",
		note("area: unkeyed", "repeated"),
		note("area: unkeyed again", "repeated"),
	})

	// "both 2" still carries the newest standard kernel; "both 4" is covered
	// by the two later entries together.
	want := []string{
		"a 5",
		"b 6",
		"**Boot:** keep the menu",
		"both 2",
		"lts 3",
		"repeated",
		"repeated",
		"**storage:** Zeroed disks",
		"tool 1",
	}
	if !slices.Equal(got, want) {
		t.Fatalf("entries = %q, want %q", got, want)
	}
}

// proposalBody runs the step of an automation workflow that writes its pull
// request description, which becomes the squash commit message.
func proposalBody(t *testing.T, workflow string, files map[string]string, env ...string) string {
	t.Helper()
	var document kernelWorkflow
	if err := yaml.Unmarshal(mustReadFile(t, filepath.Join(repoRoot(t), ".github/workflows", workflow)), &document); err != nil {
		t.Fatal(err)
	}
	var scripts []string
	for _, job := range document.Jobs {
		for _, step := range job.Steps {
			if strings.Contains(step.Run, "> body.md") {
				scripts = append(scripts, step.Run)
			}
		}
	}
	if len(scripts) != 1 {
		t.Fatalf("%s writes body.md in %d steps, want 1", workflow, len(scripts))
	}
	dir := t.TempDir()
	for name, content := range files {
		path := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	cmd := exec.Command("bash", "-euo", "pipefail", "-c", scripts[0])
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), env...)
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("describe %s: %v\n%s", workflow, err, output)
	}
	return string(mustReadFile(t, filepath.Join(dir, "body.md")))
}

func TestAutomationProposalReleaseNotes(t *testing.T) {
	t.Parallel()
	kernel := func(flavour, release string) string {
		lock := "_build/kernel-locks/" + flavour + "/" + flavour + ".json"
		return "kernel: update retained " + flavour + " kernel inputs\n\n" + proposalBody(t, "kernel-update.yml",
			map[string]string{lock: `{"kernelRelease":"` + release + `"}`}, "KATL_FLAVOUR="+flavour,
			"GITHUB_SERVER_URL=https://github.example", "GITHUB_REPOSITORY=katl-dev/katl", "GITHUB_RUN_ID=1")
	}
	builder := "mkosi: pin the published builder image\n\n" + proposalBody(t, "mkosi-builder.yml",
		map[string]string{"_build/mkosi-builder/mkosi-builder.lock": "tag=example\n"},
		"GITHUB_SHA=0000", "GITHUB_SERVER_URL=https://github.example", "GITHUB_REPOSITORY=katl-dev/katl", "GITHUB_RUN_ID=1")

	got := releaseNoteEntries(t, []string{
		kernel("standard", "1.0"), kernel("lts", "2.0"), builder,
		kernel("standard", "1.1"), kernel("lts", "2.1"),
	})

	want := []string{"kernel: update lts to 2.1", "kernel: update standard to 1.1"}
	if !slices.Equal(got, want) {
		t.Fatalf("entries = %q, want %q", got, want)
	}
}
