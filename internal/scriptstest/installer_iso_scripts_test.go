package scriptstest

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/katl-dev/katl/internal/workstationtest"
)

func TestBuildInstallerISO(t *testing.T) {
	t.Parallel()
	repo := repoRoot(t)
	tmp := t.TempDir()
	for _, tool := range []string{"mkfs.vfat", "mcopy", "mmd", "xorriso"} {
		workstationtest.Tool(t, tool)
	}
	installer := writeArtifact(t, tmp, "katl-installer.efi", "installer")
	if err := os.WriteFile(installer+".json", []byte(`{"version":"2026.7.0-dev.1","architecture":"x86_64"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	katlosImage := writeArtifact(t, tmp, "katlos-install-2026.7.0-dev.1-x86_64.squashfs", "katlos")
	writeKatlosImageSidecars(t, katlosImage, "2026.7.0-dev.1")
	output := filepath.Join(tmp, "katl-installer.iso")
	cmd := exec.Command(filepath.Join(repo, "scripts", "build-installer-iso"))
	cmd.Dir = repo
	cmd.Env = append(
		os.Environ(),
		"KATL_INSTALLER_UKI="+installer,
		"KATL_KATLOS_IMAGE="+katlosImage,
		"KATL_VERSION=2026.7.0-dev.1",
		"KATL_ARCHITECTURE=x86_64",
		"KATL_INSTALLER_ISO="+output,
		"TMPDIR="+tmp,
	)
	if result, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("build installer ISO failed: %v\n%s", err, result)
	}
	for _, path := range []string{"/efiboot.img", "/katl/media.json", "/katl/images/" + filepath.Base(katlosImage)} {
		extracted := filepath.Join(tmp, filepath.Base(path))
		cmd := exec.Command("xorriso", "-osirrox", "on", "-indev", output, "-extract", path, extracted)
		if result, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("extract %s: %v\n%s", path, err, result)
		}
	}
	if result, err := exec.Command("mcopy", "-i", filepath.Join(tmp, "efiboot.img"), "::/EFI/BOOT/BOOTX64.EFI", filepath.Join(tmp, "extracted-installer.efi")).CombinedOutput(); err != nil {
		t.Fatalf("extract EFI executable: %v\n%s", err, result)
	}
	for _, pair := range [][2]string{
		{installer, filepath.Join(tmp, "extracted-installer.efi")},
		{katlosImage, filepath.Join(tmp, filepath.Base(katlosImage))},
		{katlosImage + ".json", filepath.Join(tmp, "media.json")},
	} {
		if string(mustReadFile(t, pair[0])) != string(mustReadFile(t, pair[1])) {
			t.Errorf("ISO payload differs from %s", pair[0])
		}
	}
	digest := sha256.Sum256(mustReadFile(t, output))
	info, err := os.Stat(output)
	if err != nil {
		t.Fatal(err)
	}
	checksum := hex.EncodeToString(digest[:])
	metadata, err := json.Marshal(map[string]any{
		"kind": "InstallerBootArtifact", "artifactRole": "installer-iso", "format": "iso",
		"sha256": checksum, "sizeBytes": info.Size(), "version": "2026.7.0-dev.1", "architecture": "x86_64",
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(output+".json", append(metadata, '\n'), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(output+".sha256", []byte(checksum+"  "+filepath.Base(output)+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	check := exec.Command(filepath.Join(repo, "scripts", "check-installer-iso"), output)
	check.Dir = repo
	check.Env = cmd.Env
	if result, err := check.CombinedOutput(); err != nil {
		t.Fatalf("verify built installer ISO: %v\n%s", err, result)
	}
}

func TestInstallerOwnsNetworkWait(t *testing.T) {
	t.Parallel()
	unit, err := os.ReadFile(filepath.Join(repoRoot(t), "mkosi.profiles", "installer-image", "mkosi.extra", "usr", "lib", "systemd", "system", "katlos-install.service"))
	if err != nil {
		t.Fatal(err)
	}
	text := string(unit)
	if !strings.Contains(text, "\nType=oneshot\n") || strings.Contains(text, "\nType=notify\n") {
		t.Fatal("installer service must block initrd completion as a oneshot")
	}
	if !strings.Contains(text, "\nTimeoutStartSec=infinity\n") {
		t.Fatal("installer handoff and safety holds must not expire")
	}
	if strings.Contains(text, "network-online.target") {
		t.Fatal("installer unit must not wait for network-online.target before katlos-install reports address progress")
	}
}

func writeKatlosImageSidecars(t *testing.T, image, version string) {
	t.Helper()
	content := mustReadFile(t, image)
	digest := sha256.Sum256(content)
	digestText := hex.EncodeToString(digest[:])
	metadata, err := json.Marshal(map[string]any{
		"apiVersion":       "katl.dev/v1alpha1",
		"kind":             "KatlOSImageArtifact",
		"imageRole":        "install",
		"format":           "squashfs",
		"path":             filepath.Base(image),
		"sha256":           digestText,
		"sizeBytes":        len(content),
		"version":          version,
		"architecture":     "x86_64",
		"runtimeInterface": "katl-runtime-1",
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(image+".json", append(metadata, '\n'), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(image+".sha256", []byte(digestText+"  "+filepath.Base(image)+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
}

// The offline journal repair runbook runs katlc from installer media, and its
// local shell is on tty2. An installer without either leaves the runbook
// unusable on real hardware.
func TestInstallerImageShipsRepairToolAndTTY2Shell(t *testing.T) {
	t.Parallel()
	repo := repoRoot(t)
	bin := filepath.Join(t.TempDir(), "bin")
	if err := os.MkdirAll(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	stubMkosiGoBuilds(t, bin)

	dest := t.TempDir()
	build := exec.Command(filepath.Join(repo, "mkosi.profiles", "installer-image", "mkosi.build"))
	build.Dir = repo
	build.Env = append(
		os.Environ(),
		"PATH="+bin+string(os.PathListSeparator)+os.Getenv("PATH"),
		"DESTDIR="+dest,
		"SRCDIR="+repo,
		"KATL_BUILD_COMMIT=test",
		"KATL_VERSION=0.0.0-test",
	)
	if output, err := build.CombinedOutput(); err != nil {
		t.Fatalf("installer build failed: %v\n%s", err, output)
	}
	for binary, pkg := range map[string]string{
		"katlos-install": "./cmd/katlos-install",
		"katl-console":   "./cmd/katl-console",
		"katlc":          "./cmd/katlc",
	} {
		got, err := os.ReadFile(filepath.Join(dest, "usr", "bin", binary))
		if err != nil {
			t.Errorf("installer image lacks /usr/bin/%s: %v", binary, err)
			continue
		}
		if strings.TrimSpace(string(got)) != pkg {
			t.Errorf("/usr/bin/%s was built from %q, want %s", binary, got, pkg)
		}
	}

	system := filepath.Join(repo, "mkosi.profiles", "installer-image", "mkosi.extra", "usr", "lib", "systemd", "system")
	if target, err := os.Readlink(filepath.Join(system, "autovt@tty2.service")); err != nil || target != "getty@tty2.service" {
		t.Errorf("autovt@tty2.service = %q, %v; logind needs it to start the tty2 shell", target, err)
	}
	dropin := string(mustReadFile(t, filepath.Join(system, "getty@tty2.service.d", "10-katl-autologin.conf")))
	if !strings.Contains(dropin, "--autologin root") {
		t.Errorf("tty2 getty does not open a root shell:\n%s", dropin)
	}
}

// The installer image check must reject an image whose tty2 shell cannot
// start, and must accept the real initrd listing even when it arrives through
// a one-shot pipe, as check-installer-image passes it. Wrong implementations:
// checking only the autovt link and drop-in leaves tty2 blank when agetty or
// getty@.service is missing, and reading the list once per path finds a
// drained pipe after the first path.
func TestCheckInstallerShellRequiresGettyPieces(t *testing.T) {
	t.Parallel()
	sample := filepath.Join("testdata", "installer-shell", "initrd-list.txt")
	script := filepath.Join(repoRoot(t), "scripts", "check-installer-shell")
	// Piped like the image check does, with the sample in the cpio -it format.
	check := func(omit string) (string, error) {
		list := filepath.Join(t.TempDir(), "list")
		var kept []string
		for _, line := range strings.Split(strings.TrimSpace(string(mustReadFile(t, sample))), "\n") {
			if line != omit {
				kept = append(kept, line)
			}
		}
		if err := os.WriteFile(list, []byte(strings.Join(kept, "\n")+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		output, err := exec.Command("bash", "-c", `"$0" <(cat "$1")`, script, list).CombinedOutput()
		return string(output), err
	}

	if output, err := check(""); err != nil {
		t.Fatalf("real installer listing rejected: %v\n%s", err, output)
	}
	for _, missing := range []string{
		"usr/bin/agetty",
		"usr/lib/systemd/system/getty@.service",
		"usr/lib/systemd/system/autovt@tty2.service",
		"usr/lib/systemd/system/getty@tty2.service.d/10-katl-autologin.conf",
	} {
		output, err := check(missing)
		if err == nil || !strings.Contains(output, "/"+missing) {
			t.Errorf("image without %s accepted or unnamed: %v\n%s", missing, err, output)
		}
	}
}
