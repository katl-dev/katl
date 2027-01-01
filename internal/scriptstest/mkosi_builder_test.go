package scriptstest

import (
	"bufio"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/katl-dev/katl/internal/workstationtest"
)

const (
	builderRepository = "ghcr.io/katl-dev/katl/mkosi-builder"
	builderDigest     = "sha256:" + "ab12ab12ab12ab12ab12ab12ab12ab12ab12ab12ab12ab12ab12ab12ab12ab12"
)

// builderFixture is a checkout holding only the builder's definition and the
// owner that resolves it.
func builderFixture(t *testing.T, release, containerfile string) string {
	t.Helper()
	repo, fixture := repoRoot(t), t.TempDir()
	if err := os.Mkdir(filepath.Join(fixture, "scripts"), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"scripts/mkosi-builder", "scripts/katl-devstorage", "scripts/retry", "scripts/fedora-release"} {
		workstationtest.WriteExecutable(t, filepath.Join(fixture, name), string(mustReadFile(t, filepath.Join(repo, name))))
	}
	policy := mustReadFile(t, filepath.Join(repo, "containers-policy.json"))
	if err := os.WriteFile(filepath.Join(fixture, "containers-policy.json"), policy, 0o644); err != nil {
		t.Fatal(err)
	}
	runGit(t, fixture, "init", "--quiet")
	writeBuilderInputs(t, fixture, release, containerfile)
	return fixture
}

func writeBuilderInputs(t *testing.T, fixture, release, containerfile string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(fixture, "mkosi.conf"), []byte("[Distribution]\nRelease="+release+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(fixture, "Containerfile.mkosi"), []byte(containerfile), 0o644); err != nil {
		t.Fatal(err)
	}
}

// contentTag derives the documented tag independently of the script.
func contentTag(release, containerfile string) string {
	sum := sha256.Sum256([]byte(containerfile))
	return "fedora-" + release + "-" + hex.EncodeToString(sum[:])[:16]
}

func writeBuilderLock(t *testing.T, fixture, content string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(fixture, "mkosi-builder.lock"), []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func runBuilder(t *testing.T, fixture string, env []string, args ...string) (string, int) {
	t.Helper()
	cmd := exec.Command(filepath.Join(fixture, "scripts", "mkosi-builder"), args...)
	cmd.Dir = t.TempDir()
	cmd.Env = append(os.Environ(), "GITHUB_ACTIONS=", "GITHUB_STEP_SUMMARY=", "GIT_CEILING_DIRECTORIES="+filepath.Dir(fixture))
	cmd.Env = append(cmd.Env, env...)
	output, err := cmd.Output()
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		return string(output), exit.ExitCode()
	}
	if err != nil {
		t.Fatal(err)
	}
	return string(output), 0
}

// The pin is current only for the exact Containerfile and Fedora release it was
// built from. Wrong implementations this separates: hashing only the
// Containerfile, accepting any well-formed lock, or treating a malformed lock
// as a reason to build locally.
func TestBuilderPin(t *testing.T) {
	t.Parallel()
	const containerfile = "ARG FEDORA_RELEASE\nFROM registry.fedoraproject.org/fedora:${FEDORA_RELEASE}\n"
	pinned := builderRepository + "@" + builderDigest
	current := "tag=" + contentTag("99", containerfile) + "\nimage=" + pinned + "\n"
	for _, tc := range []struct {
		name, lock, release, containerfile string
		want                               string
		exit                               int
	}{
		{name: "no lock", exit: 1},
		{name: "current", lock: current, want: pinned + "\n"},
		{name: "current without final newline", lock: strings.TrimSuffix(current, "\n"), want: pinned + "\n"},
		{name: "Containerfile changed", lock: current, containerfile: containerfile + "RUN true\n", exit: 1},
		{name: "Fedora release changed", lock: current, release: "100", exit: 1},
		{name: "tag reference", lock: "tag=" + contentTag("99", containerfile) + "\nimage=" + builderRepository + ":latest\n", exit: 3},
		{name: "other repository", lock: "tag=" + contentTag("99", containerfile) + "\nimage=ghcr.io/example/builder@" + builderDigest + "\n", exit: 3},
		{name: "unknown key", lock: current + "digest=" + builderDigest + "\n", exit: 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			release, file := "99", containerfile
			if tc.release != "" {
				release = tc.release
			}
			if tc.containerfile != "" {
				file = tc.containerfile
			}
			fixture := builderFixture(t, release, file)
			if tc.lock != "" {
				writeBuilderLock(t, fixture, tc.lock)
			}
			output, exit := runBuilder(t, fixture, nil, "pinned")
			if exit != tc.exit || output != tc.want {
				t.Fatalf("pinned = %q, exit %d; want %q, exit %d", output, exit, tc.want, tc.exit)
			}
		})
	}
}

// The lock the publishing workflow writes is the one builds accept.
func TestBuilderLockIsCurrent(t *testing.T) {
	t.Parallel()
	fixture := builderFixture(t, "99", "FROM scratch\n")
	lock, exit := runBuilder(t, fixture, nil, "lock", builderDigest)
	if exit != 0 {
		t.Fatalf("lock exit %d", exit)
	}
	writeBuilderLock(t, fixture, lock)
	if output, exit := runBuilder(t, fixture, nil, "pinned"); exit != 0 || output != builderRepository+"@"+builderDigest+"\n" {
		t.Fatalf("pinned = %q, exit %d", output, exit)
	}
	if output, _ := runBuilder(t, fixture, nil, "tag"); output != contentTag("99", "FROM scratch\n")+"\n" {
		t.Fatalf("tag = %q", output)
	}
}

func TestBuilderToolsTree(t *testing.T) {
	t.Parallel()
	const containerfile = "FROM scratch\n"
	fixture := builderFixture(t, "99", containerfile)
	writeBuilderLock(t, fixture, "tag="+contentTag("99", containerfile)+"\nimage="+builderRepository+"@"+builderDigest+"\n")
	bin := t.TempDir()
	copies := filepath.Join(bin, "copies")
	writeFakeExecutable(t, bin, "skopeo", `
    [[ "$*" == *"docker://$EXPECTED_BUILDER"* ]] || exit 42
    printf 'download\n' >> "$COPIES"
`)
	writeFakeExecutable(t, bin, "umoci", `
    tree="${@: -1}"
    mkdir -p "$tree/etc" "$tree/usr/bin"
    touch "$tree/usr/bin/dnf5"
    [[ "$EXPECTED_BUILDER" == *:cccc* ]] || chmod 0555 "$tree/usr/bin"
    [[ -z "${FAIL_UNPACK:-}" ]]
`)
	env := []string{"PATH=" + bin + ":" + os.Getenv("PATH"), "COPIES=" + copies, "EXPECTED_BUILDER=" + builderRepository + "@" + builderDigest, "GIT_CEILING_DIRECTORIES=" + filepath.Dir(fixture), "KATL_DEVSTORAGE=" + buildCommand(t, t.TempDir(), "katl-devstorage")}

	// A failed unpack already wrote files. Neither caller may reuse them.
	if output, exit := runBuilder(t, fixture, append(env, "FAIL_UNPACK=1"), "tools-tree"); exit == 0 || output != "" {
		t.Fatalf("failed unpack returned %q, exit %d", output, exit)
	}
	makeCommand := func() *exec.Cmd {
		cmd := exec.Command(filepath.Join(fixture, "scripts/mkosi-builder"), "tools-tree")
		cmd.Env = append(append(os.Environ(), "GITHUB_ACTIONS="), env...)
		return cmd
	}
	other := makeCommand()
	var otherOutput, otherStderr strings.Builder
	other.Stdout = &otherOutput
	other.Stderr = &otherStderr
	if err := other.Start(); err != nil {
		t.Fatal(err)
	}
	first := makeCommand()
	var firstStderr strings.Builder
	first.Stderr = &firstStderr
	output, err := first.Output()
	otherErr := other.Wait()
	if err != nil || otherErr != nil || string(output) != otherOutput.String() {
		t.Fatalf("concurrent requests returned %q, %v (%s) and %q, %v (%s)", output, err, &firstStderr, &otherOutput, otherErr, &otherStderr)
	}

	tree := strings.TrimSpace(string(output))
	// Tools trees live in the storage root, which every worktree shares.
	if want := filepath.Join(fixture, ".git", "katl-dev", "tools"); filepath.Dir(tree) != want {
		t.Fatalf("tools tree %s is not directly under %s", tree, want)
	}
	for _, path := range []string{"usr/bin/dnf5", "etc/resolv.conf"} {
		if _, err := os.Stat(filepath.Join(tree, path)); err != nil {
			t.Fatal(err)
		}
	}
	if got := string(mustReadFile(t, copies)); got != "download\ndownload\n" {
		t.Fatalf("downloads = %q, want one failed attempt and one shared successful attempt", got)
	}

	// A checkout using an old pin keeps its tree until its command exits.
	leased := exec.Command(filepath.Join(fixture, "scripts/mkosi-builder"), "tools-tree", "--",
		"bash", "-c", `printf '%s\n' "$KATL_MKOSI_TOOLS_TREE"; cat >/dev/null`)
	leased.Env = append(os.Environ(), env...)
	input, err := leased.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	defer input.Close()
	stdout, err := leased.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := leased.Start(); err != nil {
		t.Fatal(err)
	}
	leasedTree, err := bufio.NewReader(stdout).ReadString('\n')
	if err != nil || strings.TrimSpace(leasedTree) != tree {
		t.Fatalf("leased tree = %q, %v, want %q", leasedTree, err, tree)
	}

	next := builderRepository + "@sha256:" + strings.Repeat("c", 64)
	writeBuilderLock(t, fixture, "tag="+contentTag("99", containerfile)+"\nimage="+next+"\n")
	nextEnv := append(env, "EXPECTED_BUILDER="+next)
	if _, exit := runBuilder(t, fixture, nextEnv, "tools-tree"); exit != 0 {
		t.Fatalf("replacement tree exited %d", exit)
	}
	if _, err := os.Stat(filepath.Join(tree, "usr/bin/dnf5")); err != nil {
		t.Fatalf("old tree while leased: %v", err)
	}
	if err := input.Close(); err != nil {
		t.Fatal(err)
	}
	if err := leased.Wait(); err != nil {
		t.Fatal(err)
	}
	realRM := workstationtest.Tool(t, "rm")
	writeFakeExecutable(t, bin, "rm", `
    for path; do
        if [[ "$path" == */.retired.* && -n "${INTERRUPT_RETIREMENT:-}" ]]; then
            "$REAL_RM" -f -- "$path/usr/bin/dnf5"
            exit 1
        fi
    done
    exec "$REAL_RM" "$@"
`)
	nextEnv = append(nextEnv, "REAL_RM="+realRM, "INTERRUPT_RETIREMENT=1")
	if _, exit := runBuilder(t, fixture, nextEnv, "tools-tree"); exit != 0 {
		t.Fatalf("request for current tree during a retirement failure exited %d", exit)
	}
	if _, exit := runBuilder(t, fixture, nextEnv, "tools-tree"); exit != 0 {
		t.Fatalf("a persistent retirement failure prevents reuse of the complete current tree, exit %d", exit)
	}
	if _, err := os.Stat(tree); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("old tree after releasing lease: %v", err)
	}

}

// fakeRuntime is a container runtime whose image store is a directory, so a
// test can observe which image each name resolves to.
const fakeRuntime = `key() { printf '%s' "$1" | sha256sum | cut -c1-32; }
printf '%s\n' "$*" >> "$KATL_FAKE_CALLS"
name="${@: -1}"
case "$1" in
  image)
    [[ -f "$KATL_FAKE_STORE/$(key "$name")" ]] || exit 1
    key "$(cat "$KATL_FAKE_STORE/$(key "$name")")"
    ;;
  build)
    ls -A "$name" > "$KATL_FAKE_CONTEXT"
    args=("$@")
    for i in "${!args[@]}"; do [[ "${args[i]}" != --tag ]] || tag="${args[i+1]}"; done
    echo "built $tag" > "$KATL_FAKE_STORE/$(key "$tag")"
    ;;
  save)
    args=("$@")
    for i in "${!args[@]}"; do [[ "${args[i]}" != --output ]] || echo "saved $name" > "${args[i+1]}"; done
    ;;
  push)
    [[ -f "$KATL_FAKE_STORE/$(key "$name")" ]] || exit 1
    printf '{"manifest":"%s"}' "$(cat "$KATL_FAKE_STORE/$(key "$name")")" > "$KATL_FAKE_REMOTE/$(key "$name")"
    ;;
  *) exit 2 ;;
esac
`

// fakeSkopeo serves the remote store, accepts copies into an OCI layout, and answers a missing reference as GHCR
// does through skopeo. KATL_FAKE_MISSING overrides the error code a missing
// reference gets, and KATL_FAKE_REGISTRY_ERROR replaces every answer with that
// line, as for an outage or a denied token.
const fakeSkopeo = `key() { printf '%s' "$1" | sha256sum | cut -c1-32; }
printf 'skopeo %s\n' "$*" >> "$KATL_FAKE_CALLS"
if [[ "$1" == --policy && "$3" == copy ]]; then
  if [[ -n "${KATL_FAKE_COPY_FAILURES:-}" ]]; then
    failed=$(cat "$KATL_FAKE_STORE/failed-copies" 2>/dev/null || echo 0)
    if ((failed < KATL_FAKE_COPY_FAILURES)); then echo $((failed + 1)) > "$KATL_FAKE_STORE/failed-copies"; exit 1; fi
  fi
  layout="${5#oci:}"
  mkdir -p "${layout%:*}"
  exit 0
fi
[[ "$1 $2" == "inspect --raw" ]] || exit 2
ref="${3#docker://}"
[[ -z "${KATL_FAKE_REGISTRY_ERROR:-}" ]] || { echo "Error: $KATL_FAKE_REGISTRY_ERROR" >&2; exit 1; }
if [[ ! -f "$KATL_FAKE_REMOTE/$(key "$ref")" ]]; then
  printf 'Error: parsing image name "%s": reading manifest %s in %s: %s\n' "$3" "${ref##*:}" "${ref%:*}" "${KATL_FAKE_MISSING:-manifest unknown}" >&2
  exit 1
fi
cat "$KATL_FAKE_REMOTE/$(key "$ref")"
`

type fakeContainers struct {
	bin, store, calls, context, remote, devstorage string
}

func newFakeContainers(t *testing.T, runtime string) fakeContainers {
	t.Helper()
	dir := t.TempDir()
	f := fakeContainers{bin: filepath.Join(dir, "bin"), store: filepath.Join(dir, "store"), calls: filepath.Join(dir, "calls"), context: filepath.Join(dir, "context"), remote: filepath.Join(dir, "remote"), devstorage: buildCommand(t, dir, "katl-devstorage")}
	for _, path := range []string{f.bin, f.store, f.remote} {
		if err := os.MkdirAll(path, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	writeFakeExecutable(t, f.bin, runtime, fakeRuntime)
	writeFakeExecutable(t, f.bin, "skopeo", fakeSkopeo)
	return f
}

// env is the environment of a script that runs the fake runtimes. The fixture
// checkout holds no Go sources, so the storage owner it releases trees through
// is a prebuilt binary.
func (f fakeContainers) env(extra ...string) []string {
	return append([]string{
		"PATH=" + f.bin + string(os.PathListSeparator) + os.Getenv("PATH"),
		"KATL_DEVSTORAGE=" + f.devstorage,
		"KATL_FAKE_STORE=" + f.store, "KATL_FAKE_CALLS=" + f.calls, "KATL_FAKE_CONTEXT=" + f.context, "KATL_FAKE_REMOTE=" + f.remote,
	}, extra...)
}

// image reports what a name resolves to in the fake store.
func (f fakeContainers) image(t *testing.T, name string) string {
	t.Helper()
	sum := sha256.Sum256([]byte(name))
	data, err := os.ReadFile(filepath.Join(f.store, hex.EncodeToString(sum[:])[:32]))
	if errors.Is(err, os.ErrNotExist) {
		return ""
	}
	if err != nil {
		t.Fatal(err)
	}
	return strings.TrimSpace(string(data))
}

func (f fakeContainers) callsStartingWith(t *testing.T, verb string) []string {
	t.Helper()
	data, err := os.ReadFile(f.calls)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	var calls []string
	for _, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
		if strings.HasPrefix(line, verb+" ") {
			calls = append(calls, line)
		}
	}
	return calls
}

func recordValue(record, key string) string {
	for _, line := range strings.Split(record, "\n") {
		if value, ok := strings.CutPrefix(line, key+"="); ok {
			return value
		}
	}
	return ""
}

func keyFor(name string) string {
	sum := sha256.Sum256([]byte(name))
	return hex.EncodeToString(sum[:])[:32]
}

// toolsTreeEnv runs tools-tree against fake container tools whose unpack
// produces a tree holding only usr/bin/dnf5.
func toolsTreeEnv(t *testing.T, runtime string, extra ...string) (fakeContainers, []string) {
	t.Helper()
	containers := newFakeContainers(t, runtime)
	writeFakeExecutable(t, containers.bin, "umoci", `
    tree="${@: -1}"
    mkdir -p "$tree/etc" "$tree/usr/bin"
    touch "$tree/usr/bin/dnf5"
`)
	return containers, containers.env(extra...)
}

// pathWithout is a PATH that starts with first and offers every other
// executable of the current PATH except those named in skip, so a test can run
// without the real container runtime a developer has installed.
func pathWithout(t *testing.T, first string, skip ...string) string {
	t.Helper()
	dir := t.TempDir()
	for _, entry := range filepath.SplitList(os.Getenv("PATH")) {
		names, err := os.ReadDir(entry)
		if err != nil {
			continue
		}
		for _, name := range names {
			if slices.Contains(skip, name.Name()) {
				continue
			}
			// The first directory to offer a name wins, as in a PATH lookup.
			_ = os.Symlink(filepath.Join(entry, name.Name()), filepath.Join(dir, name.Name()))
		}
	}
	return first + string(os.PathListSeparator) + dir
}

// builderRecord is the evidence tools-tree writes about the builder it resolved.
type builderRecord struct{ file, summary string }

func newBuilderRecord(t *testing.T) builderRecord {
	t.Helper()
	dir := t.TempDir()
	return builderRecord{file: filepath.Join(dir, "record"), summary: filepath.Join(dir, "summary")}
}

func (r builderRecord) env() []string {
	return []string{"KATL_MKOSI_BUILDER_RECORD=" + r.file, "GITHUB_STEP_SUMMARY=" + r.summary}
}

// check compares the record with want and requires the job summary to show it.
func (r builderRecord) check(t *testing.T, want map[string]string) {
	t.Helper()
	record := string(mustReadFile(t, r.file))
	for key, value := range want {
		if got := recordValue(record, key); got != value {
			t.Errorf("record %s = %q, want %q\n%s", key, got, value, record)
		}
	}
	if summary := string(mustReadFile(t, r.summary)); !strings.Contains(summary, "### mkosi builder") || !strings.Contains(summary, strings.TrimSpace(record)) {
		t.Errorf("job summary does not show the record:\n%s", summary)
	}
}

// A checkout whose Containerfile has no published image still gets a tools
// tree, in CI as on a developer machine, so a Containerfile change qualifies
// before Builder Image publishes it. Wrong implementations this separates:
// failing in CI on a stale lock, pulling the stale lock's digest, building
// anything other than this checkout's Containerfile and release, importing
// through the wrong archive transport, and rebuilding the image on every call.
func TestBuilderToolsTreeBuildsUnpublishedBuilder(t *testing.T) {
	t.Parallel()
	const containerfile = "FROM scratch\n"
	pinned := builderRepository + "@" + builderDigest
	stale := "tag=" + contentTag("99", "FROM earlier\n") + "\nimage=" + pinned + "\n"
	for _, tc := range []struct {
		name, lock, runtime, transport, ci string
	}{
		{name: "no lock", runtime: "podman", transport: "oci-archive:"},
		{name: "stale lock", lock: stale, runtime: "podman", transport: "oci-archive:"},
		{name: "stale lock in CI", lock: stale, runtime: "podman", transport: "oci-archive:", ci: "true"},
		{name: "docker only", runtime: "docker", transport: "docker-archive:"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fixture := builderFixture(t, "99", containerfile)
			if tc.lock != "" {
				writeBuilderLock(t, fixture, tc.lock)
			}
			record := newBuilderRecord(t)
			containers, env := toolsTreeEnv(t, tc.runtime, append(record.env(), "GITHUB_ACTIONS="+tc.ci, "KATL_MKOSI_BUILDER_PULL_BACKOFF_SECONDS=0")...)
			if tc.runtime == "docker" {
				env = append(env, "PATH="+pathWithout(t, containers.bin, "podman"))
			}

			tree, exit := runBuilder(t, fixture, env, "tools-tree")
			if exit != 0 {
				t.Fatalf("tools-tree exit %d", exit)
			}
			if _, err := os.Stat(filepath.Join(strings.TrimSpace(tree), "usr/bin/dnf5")); err != nil {
				t.Fatalf("printed tree is not the unpacked builder: %v", err)
			}

			local := "localhost/katl-mkosi-builder:" + contentTag("99", containerfile)
			record.check(t, map[string]string{
				"reference": local,
				"source":    "built",
				"tag":       contentTag("99", containerfile),
				"digest":    "",
				"id":        keyFor("built " + local),
			})
			builds := containers.callsStartingWith(t, "build")
			if len(builds) != 1 || !strings.Contains(builds[0], "--build-arg FEDORA_RELEASE=99") ||
				!strings.Contains(builds[0], "--file "+filepath.Join(fixture, "Containerfile.mkosi")) ||
				!strings.Contains(builds[0], "--tag "+local) {
				t.Fatalf("builds = %q", builds)
			}
			if context := mustReadFile(t, containers.context); len(context) != 0 {
				t.Fatalf("build context is not empty: %s", context)
			}
			copies := containers.callsStartingWith(t, "skopeo")
			if len(copies) != 1 || !strings.Contains(copies[0], " copy "+tc.transport) || strings.Contains(copies[0], "docker://") {
				t.Fatalf("skopeo calls = %q, want one copy from a %s archive and no registry access", copies, tc.transport)
			}

			again, exit := runBuilder(t, fixture, env, "tools-tree")
			if exit != 0 || again != tree {
				t.Fatalf("repeated tools-tree = %q, exit %d; want %q", again, exit, tree)
			}
			if got := len(containers.callsStartingWith(t, "build")); got != 1 {
				t.Fatalf("repeated tools-tree built %d times in total", got)
			}
		})
	}
}

// In CI a current pin is the builder every job runs, so a pull that keeps
// failing stops the job after bounded retries instead of building locally,
// while one that recovers uses the pin. A developer gets one attempt. Wrong
// implementations this separates: the local fallback for a published pin,
// retrying without a bound, giving up after the first transient failure in CI,
// retrying outside CI, and treating a malformed override as a failed pull.
func TestBuilderToolsTreePullsPinnedBuilder(t *testing.T) {
	t.Parallel()
	const containerfile = "FROM scratch\n"
	pinned := builderRepository + "@" + builderDigest
	for _, tc := range []struct {
		name, ci, failures, attempts string
		exit                         int
		copies                       int
	}{
		{name: "CI recovers", ci: "true", failures: "2", copies: 3},
		{name: "CI keeps failing", ci: "true", failures: "99", exit: 1, copies: 3},
		{name: "developer fails once", failures: "1", exit: 1, copies: 1},
		{name: "malformed attempts override", ci: "true", attempts: "three", exit: 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fixture := builderFixture(t, "99", containerfile)
			writeBuilderLock(t, fixture, "tag="+contentTag("99", containerfile)+"\nimage="+pinned+"\n")
			record := newBuilderRecord(t)
			containers, env := toolsTreeEnv(t, "docker", append(record.env(), "GITHUB_ACTIONS="+tc.ci, "KATL_FAKE_COPY_FAILURES="+tc.failures,
				"KATL_MKOSI_BUILDER_PULL_BACKOFF_SECONDS=0", "KATL_MKOSI_BUILDER_PULL_ATTEMPTS="+tc.attempts)...)

			tree, exit := runBuilder(t, fixture, env, "tools-tree")
			if exit != tc.exit {
				t.Fatalf("tools-tree exit %d, want %d: %s", exit, tc.exit, tree)
			}
			copies := containers.callsStartingWith(t, "skopeo")
			if len(copies) != tc.copies {
				t.Fatalf("pull attempts = %d, want %d: %q", len(copies), tc.copies, copies)
			}
			for _, copy := range copies {
				if !strings.Contains(copy, " docker://"+pinned+" ") {
					t.Fatalf("pull %q does not name the pinned digest", copy)
				}
			}
			if builds := containers.callsStartingWith(t, "build"); len(builds) != 0 {
				t.Fatalf("a published pin was built locally: %q", builds)
			}
			if tc.exit == 0 {
				if _, err := os.Stat(filepath.Join(strings.TrimSpace(tree), "usr/bin/dnf5")); err != nil {
					t.Fatalf("printed tree is not the unpacked builder: %v", err)
				}
				record.check(t, map[string]string{
					"reference": pinned,
					"source":    "pinned",
					"tag":       contentTag("99", containerfile),
					"digest":    builderDigest,
					"id":        builderDigest,
				})
			} else {
				if tree != "" {
					t.Fatalf("failed pull printed a tree: %q", tree)
				}
				if _, err := os.Stat(record.file); err == nil {
					t.Fatal("a failed pull recorded a builder")
				}
			}
		})
	}
}

// publish never overwrites a tag: a push reuses the content tag it finds, and
// a refresh takes the first free dated tag. Only the registry's
// manifest-unknown and name-unknown codes mean a tag is missing. Wrong
// implementations this separates: rebuilding a push over an existing content
// tag, moving the content tag on refresh, overwriting the day's dated tag,
// recording a digest other than the manifest's, and treating any other
// registry error, even one that says "not found", as a missing tag.
func TestBuilderPublish(t *testing.T) {
	t.Parallel()
	const containerfile = "FROM scratch\n"
	content := builderRepository + ":" + contentTag("99", containerfile)
	dated := content + "-20261127"
	for _, tc := range []struct {
		name, event   string
		existing      []string
		missing       string
		registryError string
		target        string
		published     bool
	}{
		{name: "first push", event: "push", target: content, published: true},
		{name: "first push to a new package", event: "push", missing: "name unknown", target: content, published: true},
		{name: "push rerun", event: "push", existing: []string{content}, target: content},
		{name: "refresh without content tag", event: "refresh", target: content, published: true},
		{name: "refresh", event: "refresh", existing: []string{content}, target: dated, published: true},
		{name: "second refresh", event: "refresh", existing: []string{content, dated}, target: dated + "-2", published: true},
		{name: "third refresh", event: "refresh", existing: []string{content, dated, dated + "-2"}, target: dated + "-3", published: true},
		{name: "registry outage", event: "push", registryError: "reading manifest x in y: received unexpected HTTP status: 502 Bad Gateway"},
		{name: "denied token", event: "push", registryError: "fetching manifest x in y: Requesting bearer token: received unexpected HTTP status: 403 Forbidden"},
		{name: "404 without a registry code", event: "refresh", registryError: "reading manifest x in y: received unexpected HTTP status: 404 Not Found"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fixture := builderFixture(t, "99", containerfile)
			containers := newFakeContainers(t, "docker")
			before := map[string]string{}
			for i, ref := range tc.existing {
				manifest := fmt.Sprintf(`{"manifest":"existing %d"}`, i)
				before[ref] = manifest
				if err := os.WriteFile(filepath.Join(containers.remote, keyFor(ref)), []byte(manifest), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			env := containers.env("KATL_MKOSI_BUILDER_DATE=20261127", "KATL_FAKE_MISSING="+tc.missing, "KATL_FAKE_REGISTRY_ERROR="+tc.registryError)

			record, exit := runBuilder(t, fixture, env, "publish", tc.event)
			if tc.registryError != "" {
				if exit == 0 || len(containers.callsStartingWith(t, "build"))+len(containers.callsStartingWith(t, "push")) != 0 {
					t.Fatalf("registry error published anyway: exit %d", exit)
				}
				return
			}
			if exit != 0 {
				t.Fatalf("publish exit %d", exit)
			}
			if got := recordValue(record, "target"); got != tc.target {
				t.Fatalf("target = %q, want %q", got, tc.target)
			}
			if got := recordValue(record, "published"); got != fmt.Sprint(tc.published) {
				t.Fatalf("published = %q, want %t", got, tc.published)
			}
			manifest, err := os.ReadFile(filepath.Join(containers.remote, keyFor(tc.target)))
			if err != nil {
				t.Fatal(err)
			}
			sum := sha256.Sum256(manifest)
			if got, want := recordValue(record, "digest"), "sha256:"+hex.EncodeToString(sum[:]); got != want {
				t.Fatalf("digest = %q, registry manifest has %q", got, want)
			}
			for ref, manifest := range before {
				if got := string(mustReadFile(t, filepath.Join(containers.remote, keyFor(ref)))); got != manifest {
					t.Fatalf("%s was overwritten", ref)
				}
			}
			if pushes := containers.callsStartingWith(t, "push"); tc.published != (len(pushes) == 1) {
				t.Fatalf("pushes = %q", pushes)
			}
		})
	}
}

// A staging tree that cannot be released is reported, and the script still
// exits with the status of the failure it was handling. Wrong implementations
// this separates: a cleanup that replaces the exit status with its own, and
// one that fails without saying which tree stayed behind.
func TestBuilderToolsTreeKeepsItsStatusWhenTheStagingTreeCannotBeReleased(t *testing.T) {
	t.Parallel()
	const containerfile = "FROM scratch\n"
	fixture := builderFixture(t, "99", containerfile)
	writeBuilderLock(t, fixture, "tag="+contentTag("99", containerfile)+"\nimage="+builderRepository+"@"+builderDigest+"\n")
	_, env := toolsTreeEnv(t, "docker", "GITHUB_ACTIONS=true", "KATL_MKOSI_BUILDER_PULL_ATTEMPTS=three")
	// Only releasing fails: the tools tree still needs a storage root.
	failing := writeFakeExecutable(t, t.TempDir(), "katl-devstorage", `[[ "$1" != root ]] || { echo `+shellQuote(filepath.Join(t.TempDir(), "root"))+`; exit 0; }
exit 1
`)

	cmd := exec.Command(filepath.Join(fixture, "scripts", "mkosi-builder"), "tools-tree")
	cmd.Dir = t.TempDir()
	cmd.Env = append(append(os.Environ(), "GIT_CEILING_DIRECTORIES="+filepath.Dir(fixture)), env...)
	cmd.Env = append(cmd.Env, "KATL_DEVSTORAGE="+failing)
	_, err := cmd.Output()

	var exit *exec.ExitError
	if !errors.As(err, &exit) || exit.ExitCode() != 2 {
		t.Fatalf("tools-tree error = %v; want exit status 2 from the usage error", err)
	}
	if !strings.Contains(string(exit.Stderr), "could not release") {
		t.Fatalf("the unreleased staging tree was not reported:\n%s", exit.Stderr)
	}
}
