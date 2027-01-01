package scriptstest

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/katl-dev/katl/internal/systemdunit"
)

func TestNodeProgramsExcludeSigstore(t *testing.T) {
	t.Parallel()
	root := repoRoot(t)
	paths, err := filepath.Glob(filepath.Join(root, "mkosi.profiles", "*", "mkosi.build"))
	if err != nil {
		t.Fatal(err)
	}

	var programs []string
	for _, path := range paths {
		lines, numbers := logicalLines(string(mustReadFile(t, path)))
		for i, line := range lines {
			fields := strings.Fields(line)
			// Image recipes prefix the build command with environment assignments.
			for len(fields) > 0 && strings.Contains(fields[0], "=") {
				fields = fields[1:]
			}
			if len(fields) < 2 || fields[0] != "go" || fields[1] != "build" {
				continue
			}
			before := len(programs)
			for _, field := range fields[2:] {
				if pkg := strings.Trim(field, `"'`); strings.HasPrefix(pkg, "./cmd/") {
					programs = append(programs, pkg)
				}
			}
			if len(programs) == before {
				t.Fatalf("%s:%d: go build has no ./cmd/ package", path, numbers[i])
			}
		}
	}
	slices.Sort(programs)
	programs = slices.Compact(programs)
	for _, required := range []string{
		"./cmd/katl-api-proxy",
		"./cmd/katl-boot-health",
		"./cmd/katl-console",
		"./cmd/katl-endpoint-advertiser",
		"./cmd/katl-generation-activate",
		"./cmd/katl-host-config-activate",
		"./cmd/katl-kubelet-startup",
		"./cmd/katl-ssh-host-keys",
		"./cmd/katl-system-disk-generator",
		"./cmd/katl-vmtest-agent",
		"./cmd/katlc",
		"./cmd/katlos-install",
	} {
		if !slices.Contains(programs, required) {
			t.Fatalf("could not find %s in mkosi build recipes", required)
		}
	}

	args := append([]string{"list", "-deps", "-buildvcs=false"}, programs...)
	cmd := exec.CommandContext(t.Context(), "go", args...)
	cmd.Dir = root
	cmd.Env = append(os.Environ(), "GOOS=linux", "GOARCH=amd64", "CGO_ENABLED=0")
	output, err := cmd.Output()
	if err != nil {
		if failure, ok := err.(*exec.ExitError); ok {
			t.Fatalf("go list node dependencies: %v\n%s", err, failure.Stderr)
		}
		t.Fatal(err)
	}
	for _, pkg := range strings.Fields(string(output)) {
		if strings.HasPrefix(pkg, "github.com/sigstore/") {
			t.Errorf("node programs depend on %s", pkg)
		}
	}
}

// TestKatlctlExcludesTestAndDevelopmentPackages keeps VM test support and
// development tooling out of the released workstation binary.
func TestKatlctlExcludesTestAndDevelopmentPackages(t *testing.T) {
	t.Parallel()
	forbidden := []string{
		"internal/automationpr",
		"internal/checkoutcheck",
		"internal/devclean",
		"internal/gittest",
		"internal/gotestlog",
		"internal/nettest",
		"internal/queueadmission",
		"internal/queuemarker",
		"internal/resourcetest",
		"internal/reviewrecord",
		"internal/scriptstest",
		"internal/vmtest",
		"internal/workstationtest",
	}

	for _, rel := range katlctlDependencies(t) {
		for _, prefix := range forbidden {
			if rel == prefix || strings.HasPrefix(rel, prefix+"/") {
				t.Errorf("katlctl depends on %s; release binaries must not link test or development packages", rel)
			}
		}
	}
}

// TestKatlctlExcludesExtensionAuthoring keeps the author commands and the SDK
// launcher in katl-extension, whose release a recipe repository chooses
// independently of the cluster's katlctl.
func TestKatlctlExcludesExtensionAuthoring(t *testing.T) {
	t.Parallel()
	for _, rel := range katlctlDependencies(t) {
		if rel == "internal/extensionbuild" || rel == "internal/extensionsdk" || strings.HasPrefix(rel, "internal/extensionsdk/") {
			t.Errorf("katlctl depends on %s; authoring belongs to katl-extension", rel)
		}
	}
}

// katlctlDependencies lists the packages of this module that katlctl links, by
// their paths in the repository.
func katlctlDependencies(t *testing.T) []string {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), "go", "list", "-deps", "-buildvcs=false", "./cmd/katlctl")
	cmd.Dir = repoRoot(t)
	output, err := cmd.Output()
	if err != nil {
		if failure, ok := err.(*exec.ExitError); ok {
			t.Fatalf("go list katlctl dependencies: %v\n%s", err, failure.Stderr)
		}
		t.Fatal(err)
	}
	var packages []string
	for _, pkg := range strings.Fields(string(output)) {
		if rel, ok := strings.CutPrefix(pkg, "github.com/katl-dev/katl/"); ok {
			packages = append(packages, rel)
		}
	}
	return packages
}

func TestRuntimeSysctlOwnership(t *testing.T) {
	t.Parallel()
	paths, err := filepath.Glob(filepath.Join(repoRoot(t), "mkosi.profiles", "runtime", "mkosi.extra", "usr", "lib", "sysctl.d", "*.conf"))
	if err != nil {
		t.Fatal(err)
	}

	forwarding := false
	for _, path := range paths {
		config, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		for line := range strings.SplitSeq(string(config), "\n") {
			key, value, ok := strings.Cut(strings.TrimSpace(line), "=")
			if !ok || strings.HasPrefix(key, "#") {
				continue
			}
			key, value = strings.TrimSpace(key), strings.TrimSpace(value)
			if key == "net.ipv4.ip_forward" {
				forwarding = value == "1"
			}
			if strings.HasSuffix(key, ".rp_filter") {
				t.Errorf("runtime sets CNI-owned reverse-path filtering: %s", key)
			}
		}
	}
	if !forwarding {
		t.Fatal("runtime must enable Kubernetes IPv4 forwarding")
	}
}

func TestInstallerDHCPOnlyMatchesUnkindedEthernetLinks(t *testing.T) {
	t.Parallel()
	config, err := os.ReadFile(filepath.Join(repoRoot(t), "mkosi.profiles", "installer-image", "mkosi.extra", "usr", "lib", "systemd", "network", "80-katl-installer-dhcp.network"))
	if err != nil {
		t.Fatal(err)
	}
	text := string(config)
	for _, want := range []string{
		"[Match]",
		"Type=ether",
		"Kind=!*",
		"DHCP=yes",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("installer DHCP fallback missing %q", want)
		}
	}
}

func TestRuntimeRootShellUsesKubeadmAdminContext(t *testing.T) {
	t.Parallel()
	profile, err := os.ReadFile(filepath.Join(repoRoot(t), "mkosi.profiles", "runtime", "mkosi.extra", "etc", "profile.d", "katl-kubernetes.sh"))
	if err != nil {
		t.Fatal(err)
	}
	admin := filepath.Join(t.TempDir(), "admin.conf")
	if err := os.WriteFile(admin, []byte("kubeconfig"), 0o600); err != nil {
		t.Fatal(err)
	}
	fixture := filepath.Join(t.TempDir(), "katl-kubernetes.sh")
	contents := strings.ReplaceAll(string(profile), "/etc/kubernetes/admin.conf", admin)
	if err := os.WriteFile(fixture, []byte(contents), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, euid, explicit, want string
		removeAdmin                bool
	}{
		{name: "root", euid: "0", want: admin},
		{name: "nonroot", euid: "1000", want: "unset"},
		{name: "explicit", euid: "0", explicit: "/tmp/operator.conf", want: "/tmp/operator.conf"},
		{name: "missing admin", euid: "0", want: "unset", removeAdmin: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.removeAdmin {
				if err := os.Remove(admin); err != nil {
					t.Fatal(err)
				}
			}
			cmd := exec.Command("sh", "-c", `. "$1"; printf '%s' "${KUBECONFIG-unset}"`, "sh", fixture)
			cmd.Env = append(environmentWithout("KUBECONFIG", "EUID"), "EUID="+tc.euid)
			if tc.explicit != "" {
				cmd.Env = append(cmd.Env, "KUBECONFIG="+tc.explicit)
			}
			output, err := cmd.CombinedOutput()
			if err != nil || string(output) != tc.want {
				t.Fatalf("KUBECONFIG = %q, error = %v, want %q", output, err, tc.want)
			}
		})
	}
}

func TestRuntimeBuildExcludesVMTestSupportByDefault(t *testing.T) {
	t.Parallel()
	repo := repoRoot(t)
	bin := filepath.Join(t.TempDir(), "bin")
	if err := os.MkdirAll(bin, 0o755); err != nil {
		t.Fatalf("mkdir fake bin: %v", err)
	}
	stubMkosiGoBuilds(t, bin)

	production := filepath.Join(t.TempDir(), "production")
	runRuntimeBuild(t, repo, bin, production, "0")
	for _, path := range vmtestRuntimePaths(production) {
		if _, err := os.Lstat(path); !os.IsNotExist(err) {
			t.Errorf("production runtime contains VM-test path %s: %v", path, err)
		}
	}
	assertRuntimeServicePolicy(t, production)
	for unit, expected := range map[string]string{
		"katl-system-extensions-activate.service":    "agent run-extension-activation",
		"katl-deadline-expire@.service":              "agent expire-deadline %i",
		"katl-deadline-extension-activation@.timer":  "OnActiveSec=3min\n",
		"katl-deadline-kubelet-config-health@.timer": "OnActiveSec=2min\n",
		"katl-deadline-management-link@.timer":       "OnActiveSec=90s\n",
		"katl-deadline-management-link-retry@.timer": "OnActiveSec=30s\n",
		"katl-deadline-management-carrier@.timer":    "OnActiveSec=20s\n",
		"katl-boot-deadman.timer":                    "OnBootSec=10min\n",
		"katl-link-recovery.service":                 "agent recover-links",
		"katl-recovery-network.service":              "katl-generation-activate --root=/ --recovery-network",
	} {
		data, err := os.ReadFile(filepath.Join(production, "usr", "lib", "systemd", "system", unit))
		if err != nil || !strings.Contains(string(data), expected) {
			t.Errorf("runtime unit %s lacks %q: %v", unit, expected, err)
		}
	}
	// The image and the generation renderer share one unit source.
	shared, err := systemdunit.RuntimeUnits.ReadDir("units")
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range shared {
		want, err := systemdunit.RuntimeUnits.ReadFile("units/" + entry.Name())
		if err != nil {
			t.Fatal(err)
		}
		got, err := os.ReadFile(filepath.Join(production, "usr", "lib", "systemd", "system", entry.Name()))
		if err != nil || !bytes.Equal(got, want) {
			t.Errorf("runtime image %s differs from the embedded unit: %v", entry.Name(), err)
		}
	}

	instrumented := filepath.Join(t.TempDir(), "instrumented")
	runRuntimeBuild(t, repo, bin, instrumented, "1")
	for _, path := range vmtestRuntimePaths(instrumented) {
		if _, err := os.Lstat(path); err != nil {
			t.Errorf("instrumented runtime missing VM-test path %s: %v", path, err)
		}
	}
}

func assertRuntimeServicePolicy(t *testing.T, root string) {
	t.Helper()
	machineID, err := os.ReadFile(filepath.Join(root, "etc", "machine-id"))
	if err != nil || len(machineID) != 0 {
		t.Errorf("runtime machine-id = %q, %v; want empty file to suppress first-boot presets", machineID, err)
	}
	for _, unit := range []string{
		"authselect-apply-changes.service",
		"fips-crypto-policy-overlay.service",
		"systemd-homed-activate.service",
		"systemd-homed.service",
		"systemd-oomd.service",
		"systemd-oomd.socket",
		"systemd-preset-all.service",
		"systemd-tpm2-clear.service",
	} {
		path := filepath.Join(root, "etc", "systemd", "system", unit)
		target, err := os.Readlink(path)
		if err != nil {
			t.Errorf("runtime mask %s: %v", unit, err)
			continue
		}
		if target != "/dev/null" {
			t.Errorf("runtime mask %s = %q, want /dev/null", unit, target)
		}
	}
	getty := filepath.Join(root, "usr", "lib", "systemd", "system", "getty.target.wants", "getty@tty2.service")
	if _, err := os.Lstat(getty); !os.IsNotExist(err) {
		t.Errorf("runtime includes unsupported tty2 getty %s: %v", getty, err)
	}
}

func runRuntimeBuild(t *testing.T, repo, bin, dest, support string) {
	t.Helper()
	cmd := exec.Command(filepath.Join(repo, "mkosi.profiles", "runtime", "mkosi.build"))
	cmd.Dir = repo
	cmd.Env = append(
		os.Environ(),
		"PATH="+bin+string(os.PathListSeparator)+os.Getenv("PATH"),
		"BUILDDIR="+t.TempDir(),
		"BUILDROOT="+t.TempDir(),
		"DESTDIR="+dest,
		"SRCDIR="+repo,
		"KATL_MKOSI_BUILD_DIR="+t.TempDir(),
		"KATL_BUILD_COMMIT=test",
		"KATL_VERSION=0.0.0-test",
		"KATL_VMTEST_IMAGE_SUPPORT="+support,
	)
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("runtime build support=%s failed: %v\n%s", support, err, output)
	}
}

func vmtestRuntimePaths(root string) []string {
	return []string{
		filepath.Join(root, "usr", "lib", "katl", "vmtest"),
		filepath.Join(root, "usr", "lib", "katl", "vmtest", "katl-vmtest-agent"),
		filepath.Join(root, "usr", "lib", "systemd", "system", "katl-deadline-management-link@.timer.d", "90-vmtest-management-link.conf"),
		filepath.Join(root, "usr", "lib", "systemd", "system", "katl-deadline-management-link-retry@.timer.d", "90-vmtest-disable.conf"),
		filepath.Join(root, "usr", "lib", "systemd", "system", "katl-vmtest-agent-ready.target"),
		filepath.Join(root, "usr", "lib", "systemd", "system", "katl-vmtest-agent.service"),
		filepath.Join(root, "usr", "lib", "systemd", "system", "katl-vmtest-debug-shell.service"),
		filepath.Join(root, "usr", "lib", "systemd", "system", "multi-user.target.wants", "katl-vmtest-agent-ready.target"),
		filepath.Join(root, "usr", "lib", "systemd", "system", "multi-user.target.wants", "katl-vmtest-debug-shell.service"),
	}
}

// A program that writes generations states its release in every spec it
// writes, so each image build must stamp it and key its cache on the version.
func TestGenerationWritersAreStamped(t *testing.T) {
	t.Parallel()
	root := repoRoot(t)
	mains, err := filepath.Glob(filepath.Join(root, "cmd", "*", "main.go"))
	if err != nil {
		t.Fatal(err)
	}
	var writers []string
	for _, path := range mains {
		if bytes.Contains(mustReadFile(t, path), []byte("generation.SetWriterVersion(")) {
			writers = append(writers, "./cmd/"+filepath.Base(filepath.Dir(path)))
		}
	}
	if len(writers) == 0 {
		t.Fatal("found no program that states a generation writer version")
	}

	builds, err := filepath.Glob(filepath.Join(root, "mkosi.profiles", "*", "mkosi.build"))
	if err != nil {
		t.Fatal(err)
	}
	stamped := map[string]bool{}
	for _, path := range builds {
		lines, _ := logicalLines(string(mustReadFile(t, path)))
		for _, line := range lines {
			if !strings.Contains(line, "go build") || !strings.Contains(line, "-X main.version=") {
				continue
			}
			for _, field := range strings.Fields(line) {
				stamped[strings.Trim(field, `"'`)] = true
			}
		}
	}
	cacheLines, _ := logicalLines(string(mustReadFile(t, filepath.Join(root, "scripts", "mkosi"))))
	for _, program := range writers {
		if !stamped[program] {
			t.Errorf("no mkosi.build stamps main.version into %s", program)
		}
		listed := false
		for _, line := range cacheLines {
			if strings.Contains(line, `"`+program+`"`) && strings.Contains(line, "included-binary:") {
				listed = true
				if !strings.HasSuffix(strings.TrimSpace(line), `"versioned"`) {
					t.Errorf("scripts/mkosi does not key the cache of %s on the version: %s", program, strings.TrimSpace(line))
				}
			}
		}
		if !listed {
			t.Errorf("scripts/mkosi lists no included binary for %s", program)
		}
	}
}
