package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime/debug"
	"slices"
	"strings"
	"time"

	"github.com/katl-dev/katl/internal/generation"
	"github.com/katl-dev/katl/internal/installer"
	"github.com/katl-dev/katl/internal/installer/configapply"
	"github.com/katl-dev/katl/internal/installer/configbundle"
	"github.com/katl-dev/katl/internal/installer/discovery"
	"github.com/katl-dev/katl/internal/installer/disk"
	"github.com/katl-dev/katl/internal/installer/fetcherr"
	"github.com/katl-dev/katl/internal/installer/handoff"
	"github.com/katl-dev/katl/internal/installer/installmedia"
	"github.com/katl-dev/katl/internal/installer/katlosimage"
	"github.com/katl-dev/katl/internal/installer/kubeadmconfig"
	installstatus "github.com/katl-dev/katl/internal/installer/status"
	"github.com/katl-dev/katl/internal/operatorconsole"
	"github.com/katl-dev/katl/internal/recoverykey"
)

var (
	version            = "dev"
	commit             = "unknown"
	date               = "unknown"
	consoleHandoffPath = operatorconsole.HandoffPath
)

func main() {
	generation.SetWriterVersion(version)
	if err := run(context.Background(), os.Args[1:], os.Stdout, os.Stderr); err != nil {
		reportInstallerFailure(err)
		fmt.Fprintf(os.Stderr, "katlos-install: %v\n", err)
		os.Exit(1)
	}
}

func runManifest(ctx context.Context, manifestPath, stateDir, inputMode, inputSource string, stdout io.Writer, recoveryKeys map[string]recoverykey.Key, destructiveStorageAcknowledgements ...string) error {
	return runManifestWithBootPolicy(ctx, manifestPath, stateDir, inputMode, inputSource, false, stdout, recoveryKeys, destructiveStorageAcknowledgements...)
}

func runManifestWithBootPolicy(ctx context.Context, manifestPath, stateDir, inputMode, inputSource string, haltIfInstalled bool, stdout io.Writer, recoveryKeys map[string]recoverykey.Key, destructiveStorageAcknowledgements ...string) error {
	if manifestPath == "" {
		return fmt.Errorf("--manifest is required unless --list-states, --version, --apply-input, or --boot is set")
	}
	if stdout == nil {
		stdout = io.Discard
	}
	if strings.TrimSpace(inputSource) == "" {
		inputSource = manifestPath
	}

	install, err := manifestRunnerContext(manifestPath, stateDir, inputMode, inputSource, destructiveStorageAcknowledgements...)
	if err != nil {
		return err
	}
	install.ReportStep = func(step installer.StepID) {
		reportInstallerProgress(stdout, "install step "+string(step), false)
	}
	install.HaltIfInstalled = haltIfInstalled
	install.RecoveryKeys = recoveryKeys
	runner := installer.NewRunner(installer.PreseededManifestPlan(), install)

	if err := runner.Run(ctx); err != nil {
		return err
	}
	fmt.Fprintf(stdout, "katlos-install completed manifest=%s\n", manifestPath)
	return nil
}

func manifestRunnerContext(manifestPath, stateDir, inputMode, inputSource string, destructiveStorageAcknowledgements ...string) (*installer.Context, error) {
	mediaRoot, err := manifestMediaRoot(manifestPath)
	if err != nil {
		return nil, err
	}
	kubeadmConfigs, err := loadKubeadmConfigs(mediaRoot)
	if err != nil {
		return nil, err
	}
	commands := installer.NewExecCommandRunner()
	media, _, err := loadInstallMedia()
	if err != nil {
		return nil, err
	}
	return &installer.Context{
		ManifestPath: manifestPath,
		StateDir:     stateDir,
		TargetRoot:   "/mnt/target",
		Commands:     commands,
		Store:        installer.NewFileStateStore(stateDir),
		KatlosResolver: newMemoryStagedResolver(katlosimage.Resolver{
			MediaRoot: mediaRoot,
			Commands:  commands,
		}),
		MediaKatlosResolver: katlosimage.Resolver{
			MediaRoot: media.Root,
			WorkDir:   filepath.Join(stateDir, "katlos-image"),
			Commands:  commands,
		},
		DefaultKatlosImage:                 media.Image,
		Discovery:                          discovery.NewCommandDiscoverySource(commands),
		RootSlotOpener:                     disk.FileRootSlotDeviceOpener{},
		IdentityRandom:                     rand.Reader,
		Chown:                              os.Lchown,
		KubeadmConfigs:                     kubeadmConfigs,
		InputMode:                          inputMode,
		InputSource:                        inputSource,
		DestructiveStorageAcknowledgements: slices.Clone(destructiveStorageAcknowledgements),
	}, nil
}

func runBundle(ctx context.Context, bundlePath, selectedNode, expectedDigest, stateDir, inputMode, inputSource string, stdout io.Writer, recoveryKeys map[string]recoverykey.Key, destructiveStorageAcknowledgements ...string) error {
	return runBundleWithBootPolicy(ctx, bundlePath, selectedNode, expectedDigest, stateDir, inputMode, inputSource, false, false, stdout, recoveryKeys, destructiveStorageAcknowledgements...)
}

func runBundleWithBootPolicy(ctx context.Context, bundlePath, selectedNode, expectedDigest, stateDir, inputMode, inputSource string, haltIfInstalled, configureSSH bool, stdout io.Writer, recoveryKeys map[string]recoverykey.Key, destructiveStorageAcknowledgements ...string) error {
	if strings.TrimSpace(bundlePath) == "" {
		return fmt.Errorf("--bundle is required")
	}
	if stdout == nil {
		stdout = io.Discard
	}
	if strings.TrimSpace(inputSource) == "" {
		inputSource = bundlePath
	}
	media, _, err := loadInstallMedia()
	if err != nil {
		return err
	}
	selected, err := configbundle.ReadSelectedNodeFile(bundlePath, configbundle.ReadOptions{
		ExpectedDigest:     expectedDigest,
		NodeName:           selectedNode,
		DefaultKatlosImage: media.Image,
	})
	if err != nil {
		return err
	}
	if configureSSH {
		if err := configureInstallerSSH(ctx, "/", installer.NewExecCommandRunner(), selected.InstallManifest.Node.Identity.SSH.AuthorizedKeys); err != nil {
			return fmt.Errorf("configure installer SSH from selected node: %w", err)
		}
		reportInstallerProgress(stdout, "installer SSH configured from selected node", false)
	}
	manifestPath, err := writeBundleInstallManifest(stateDir, selected.InstallManifest)
	if err != nil {
		return err
	}
	install, err := bundleRunnerContext(bundlePath, manifestPath, stateDir, inputMode, inputSource, selected, destructiveStorageAcknowledgements)
	if err != nil {
		return err
	}
	install.ReportStep = func(step installer.StepID) {
		reportInstallerProgress(stdout, "install step "+string(step), false)
	}
	install.HaltIfInstalled = haltIfInstalled
	install.RecoveryKeys = recoveryKeys
	runner := installer.NewRunner(installer.PreseededManifestPlan(), install)
	if err := runner.Run(ctx); err != nil {
		return err
	}
	fmt.Fprintf(stdout, "katlos-install completed bundle=%s node=%s\n", bundlePath, selected.Node.Name)
	return nil
}

func bundleRunnerContext(bundlePath, manifestPath, stateDir, inputMode, inputSource string, selected configbundle.SelectedNodeMaterial, destructiveStorageAcknowledgements []string) (*installer.Context, error) {
	mediaRoot, err := manifestMediaRoot(bundlePath)
	if err != nil {
		return nil, err
	}
	commands := installer.NewExecCommandRunner()
	media, _, err := loadInstallMedia()
	if err != nil {
		return nil, err
	}
	return &installer.Context{
		ManifestPath: manifestPath,
		StateDir:     stateDir,
		TargetRoot:   "/mnt/target",
		Commands:     commands,
		Store:        installer.NewFileStateStore(stateDir),
		KatlosResolver: newMemoryStagedResolver(katlosimage.Resolver{
			MediaRoot: mediaRoot,
			Commands:  commands,
		}),
		MediaKatlosResolver: katlosimage.Resolver{
			MediaRoot: media.Root,
			WorkDir:   filepath.Join(stateDir, "katlos-image"),
			Commands:  commands,
		},
		DefaultKatlosImage:                 media.Image,
		KatlosImageFromMedia:               selected.KatlosImageFromMedia,
		Discovery:                          discovery.NewCommandDiscoverySource(commands),
		RootSlotOpener:                     disk.FileRootSlotDeviceOpener{},
		IdentityRandom:                     rand.Reader,
		Chown:                              os.Lchown,
		KubeadmConfigs:                     selected.KubeadmConfigs,
		NativeEtcFiles:                     slices.Clone(selected.NodeMaterial.NativeEtcFiles),
		SystemExtensionPayloads:            installSystemExtensionPayloads(selected.SystemExtensionPayloads),
		SystemExtensionAdmissions:          selected.Node.SystemExtensionAdmissions,
		InputMode:                          inputMode,
		InputSource:                        inputSource,
		BundleDigest:                       selected.BundleDigest,
		SourceDigest:                       selected.SourceDigest,
		NodeMaterialDigest:                 selected.NodeMaterialDigest,
		InstallMaterialDigest:              selected.InstallMaterialDigest,
		DestructiveStorageAcknowledgements: slices.Clone(destructiveStorageAcknowledgements),
	}, nil
}

func installSystemExtensionPayloads(payloads []configbundle.SystemExtensionPayload) []configapply.SystemExtensionPayload {
	out := make([]configapply.SystemExtensionPayload, 0, len(payloads))
	for _, payload := range payloads {
		out = append(out, configapply.SystemExtensionPayload{Ref: payload.Ref, Data: payload.Data, BundleManifest: payload.BundleManifest})
	}
	return out
}

func writeBundleInstallManifest(stateDir string, installManifest any) (string, error) {
	path := filepath.Join(stateDir, "input", "install-manifest.json")
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return "", fmt.Errorf("create bundle manifest dir: %w", err)
	}
	data, err := json.MarshalIndent(installManifest, "", "  ")
	if err != nil {
		return "", fmt.Errorf("encode bundle install material: %w", err)
	}
	if err := os.WriteFile(path, append(data, '\n'), 0o600); err != nil {
		return "", fmt.Errorf("write bundle install material: %w", err)
	}
	return path, nil
}

func manifestMediaRoot(manifestPath string) (string, error) {
	path, err := filepath.Abs(manifestPath)
	if err != nil {
		return "", fmt.Errorf("resolve manifest path: %w", err)
	}
	return filepath.Dir(path), nil
}

func loadInstallMedia() (installmedia.Media, bool, error) {
	root := strings.TrimSpace(os.Getenv("KATL_INSTALL_MEDIA_ROOT"))
	if root == "" {
		root = filepath.Join(installer.DefaultMediaMount, "katl")
	}
	return installmedia.Load(root)
}

func loadKubeadmConfigs(mediaRoot string) (map[string]kubeadmconfig.Plan, error) {
	objectDir := filepath.Join(mediaRoot, installer.KubeadmConfigObjectsDir)
	entries, err := os.ReadDir(objectDir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("read kubeadm config object dir: %w", err)
	}
	configs := make(map[string]kubeadmconfig.Plan)
	for _, entry := range entries {
		if entry.IsDir() || !isKubeadmConfigObjectFile(entry.Name()) {
			continue
		}
		path := filepath.Join(objectDir, entry.Name())
		file, err := os.Open(path)
		if err != nil {
			return nil, fmt.Errorf("open kubeadm config object %s: %w", path, err)
		}
		object, err := kubeadmconfig.Decode(file)
		closeErr := file.Close()
		if err != nil {
			return nil, fmt.Errorf("decode kubeadm config object %s: %w", path, err)
		}
		if closeErr != nil {
			return nil, fmt.Errorf("close kubeadm config object %s: %w", path, closeErr)
		}
		if _, exists := configs[object.Metadata.Name]; exists {
			return nil, fmt.Errorf("duplicate kubeadm config %q", object.Metadata.Name)
		}
		plan, err := kubeadmconfig.Resolve(kubeadmconfig.ResolveRequest{RepoRoot: mediaRoot, Object: object})
		if err != nil {
			return nil, fmt.Errorf("resolve kubeadm config %q: %w", object.Metadata.Name, err)
		}
		configs[object.Metadata.Name] = plan
	}
	return configs, nil
}

func isKubeadmConfigObjectFile(name string) bool {
	switch strings.ToLower(filepath.Ext(name)) {
	case ".yaml", ".yml", ".json":
		return true
	default:
		return false
	}
}

func runBoot(ctx context.Context, runDir, etcDir, handoffAddr string, stdout io.Writer) error {
	return runBootWithHandoff(ctx, runDir, etcDir, handoffAddr, stdout, runHandoff)
}

func runBootWithHandoff(ctx context.Context, runDir, etcDir, handoffAddr string, stdout io.Writer, handoffRunner func(context.Context, string, string, io.Writer, *installer.BootInput) error) error {
	reportInstallerProgress(stdout, "reading installer boot inputs", false)
	input, err := bootInput(runDir, etcDir)
	if err != nil {
		return err
	}
	for _, log := range input.Logs {
		fmt.Fprintf(stdout, "katlos-install input: %s\n", log)
	}
	inputMode := bootInputMode(input)
	manifestURL := redactURL(input.ManifestURL)
	bundleURL := redactURL(input.BundleURL)
	fmt.Fprintf(stdout, "katlos-install mode: action=%s installMode=%s manifestPath=%s manifestURL=%s bundlePath=%s bundleURL=%s node=%s inputMode=%s\n", input.Action, input.InstallMode, input.ManifestPath, manifestURL, input.BundlePath, bundleURL, input.NodeName, inputMode)

	switch input.Action {
	case installer.InstallActionHoldForDebug:
		status := installstatus.New(installstatus.StateDebugHold, time.Now().UTC())
		status.CurrentStep = "DebugHold"
		status.InputMode = inputMode
		status.InputSource = inputMode
		writeConsoleInstallStatus(runDir, status, stdout)
		reportInstallerProgress(stdout, "debug hold active", true)
		fmt.Fprintln(stdout, "katlos-install debug hold active")
		<-ctx.Done()
		return ctx.Err()
	case installer.InstallActionWaitForConfig:
		reportInstallerProgress(stdout, "configuration handoff mode selected; starting listener", true)
		return handoffRunner(ctx, runDir, handoffAddr, stdout, nil)
	case installer.InstallActionRun:
		return handoffRunner(ctx, runDir, handoffAddr, stdout, &input)
	default:
		return fmt.Errorf("unsupported install action %q", input.Action)
	}
}

func runAutomaticInstall(ctx context.Context, input installer.BootInput, runDir string, stdout io.Writer) error {
	inputMode := bootInputMode(input)
	manifestURL := redactURL(input.ManifestURL)
	bundleURL := redactURL(input.BundleURL)
	reportInstallerProgress(stdout, "automatic install mode selected", true)
	if input.BundleURL != "" {
		reportInstallerProgress(stdout, "downloading configuration bundle", false)
		bundlePath, err := fetchBundleURL(ctx, input.BundleURL, input.BundleSHA256, runDir)
		if err != nil {
			return err
		}
		fmt.Fprintf(stdout, "katlos-install downloaded bundle url=%s path=%s\n", bundleURL, bundlePath)
		err = runBundleWithBootPolicy(ctx, bundlePath, input.NodeName, input.BundleDigest, filepath.Join(runDir, "state"), inputMode, bundleURL, input.HaltIfInstalled, true, stdout, nil)
		return finishAutomaticInstall(ctx, err, stdout)
	}
	if input.BundlePath != "" {
		reportInstallerProgress(stdout, "loading local configuration bundle", false)
		err := runBundleWithBootPolicy(ctx, input.BundlePath, input.NodeName, input.BundleDigest, filepath.Join(runDir, "state"), inputMode, input.BundlePath, input.HaltIfInstalled, true, stdout, nil)
		return finishAutomaticInstall(ctx, err, stdout)
	}
	if input.ManifestURL != "" {
		reportInstallerProgress(stdout, "downloading install manifest", false)
		manifestPath, err := fetchManifestURL(ctx, input.ManifestURL, input.ManifestSHA256, runDir)
		if err != nil {
			return err
		}
		fmt.Fprintf(stdout, "katlos-install downloaded manifest url=%s path=%s\n", manifestURL, manifestPath)
		err = runManifestWithBootPolicy(ctx, manifestPath, filepath.Join(runDir, "state"), inputMode, manifestURL, input.HaltIfInstalled, stdout, nil)
		return finishAutomaticInstall(ctx, err, stdout)
	}
	reportInstallerProgress(stdout, "loading local install manifest", false)
	err := runManifestWithBootPolicy(ctx, input.ManifestPath, filepath.Join(runDir, "state"), inputMode, input.ManifestPath, input.HaltIfInstalled, stdout, nil)
	return finishAutomaticInstall(ctx, err, stdout)
}

func finishAutomaticInstall(ctx context.Context, err error, stdout io.Writer) error {
	if err == nil {
		return waitForInstallerReboot(ctx, stdout)
	}
	return err
}

// waitForAnnouncementAddress reports a failed automatic install before
// waiting, so an operator watching the console learns why the installer is
// waiting for a handoff instead of installing.
func waitForAnnouncementAddress(stdout io.Writer, initialErr error, wait func() (string, error)) (string, error) {
	if initialErr != nil {
		fmt.Fprintf(stdout, "katlos-install: automatic install failed: %v\n", initialErr)
	}
	fmt.Fprintln(stdout, "katlos-install waiting for handoff announcement address")
	reportInstallerProgress(stdout, "waiting for a network address to announce", false)
	return wait()
}

func waitForInstallerReboot(ctx context.Context, stdout io.Writer) error {
	reportInstallerProgress(stdout, "installation complete; waiting for scheduled reboot", false)
	return holdInstaller(ctx)
}

func holdInstaller(ctx context.Context) error {
	ticker := time.NewTicker(time.Hour)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
	}
}

func fetchBundleURL(ctx context.Context, bundleURL, wantSHA256, runDir string) (string, error) {
	if err := os.MkdirAll(runDir, 0o755); err != nil {
		return "", fmt.Errorf("create run dir: %w", err)
	}
	capacity, err := configBundleCapacity("/proc/meminfo", runDir)
	if err != nil {
		return "", fmt.Errorf("check memory for config bundle: %w", err)
	}
	path := filepath.Join(runDir, "config.katlcfg")
	tmp, err := os.CreateTemp(runDir, ".config-bundle-*.katlcfg")
	if err != nil {
		return "", fmt.Errorf("create bundle temp file: %w", err)
	}
	tmpPath := tmp.Name()
	defer os.Remove(tmpPath)
	// Written as it arrives, so that the download is not also held in memory.
	// The bundle carries extension images, so its transfer is given longer
	// than a manifest's.
	err = fetchURLWithSHA256(ctx, tmp, bundleURL, wantSHA256, "bundle", int64(capacity), 30*time.Minute, false)
	if err != nil {
		_ = tmp.Close()
		var tooLarge *responseTooLargeError
		if errors.As(err, &tooLarge) {
			return "", errors.New(handoff.BundleCapacityMessage(tooLarge.size, capacity))
		}
		return "", err
	}
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return "", fmt.Errorf("chmod bundle temp file: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return "", fmt.Errorf("close bundle temp file: %w", err)
	}
	if err := os.Rename(tmpPath, path); err != nil {
		return "", fmt.Errorf("install fetched bundle: %w", err)
	}
	return path, nil
}

func fetchManifestURL(ctx context.Context, manifestURL, wantSHA256, runDir string) (string, error) {
	var body bytes.Buffer
	if err := fetchURLWithSHA256(ctx, &body, manifestURL, wantSHA256, "manifest", 1<<20, 30*time.Second, true); err != nil {
		return "", err
	}
	if err := os.MkdirAll(runDir, 0o755); err != nil {
		return "", fmt.Errorf("create run dir: %w", err)
	}
	path := filepath.Join(runDir, "install-manifest.json")
	tmp, err := os.CreateTemp(runDir, ".install-manifest-*.json")
	if err != nil {
		return "", fmt.Errorf("create manifest temp file: %w", err)
	}
	tmpPath := tmp.Name()
	defer os.Remove(tmpPath)
	if _, err := tmp.Write(body.Bytes()); err != nil {
		_ = tmp.Close()
		return "", fmt.Errorf("write manifest temp file: %w", err)
	}
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return "", fmt.Errorf("chmod manifest temp file: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return "", fmt.Errorf("close manifest temp file: %w", err)
	}
	if err := os.Rename(tmpPath, path); err != nil {
		return "", fmt.Errorf("install fetched manifest: %w", err)
	}
	return path, nil
}

func fetchURLWithSHA256(ctx context.Context, dst io.Writer, rawURL, wantSHA256, label string, limit int64, timeout time.Duration, requireDigest bool) error {
	parsed, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil {
		return fmt.Errorf("parse %s URL: invalid URL", label)
	}
	if parsed.Scheme != "http" && parsed.Scheme != "https" {
		return fmt.Errorf("%s URL must use http or https", label)
	}
	if parsed.Host == "" {
		return fmt.Errorf("%s URL missing host", label)
	}
	wantSHA256 = strings.ToLower(strings.TrimSpace(wantSHA256))
	if requireDigest && wantSHA256 == "" {
		return fmt.Errorf("%s URL requires %sSHA256", label, label)
	}
	if wantSHA256 != "" {
		if len(wantSHA256) != 64 {
			return fmt.Errorf("%sSHA256 must be 64 hexadecimal characters", label)
		}
		if _, err := hex.DecodeString(wantSHA256); err != nil {
			return fmt.Errorf("%sSHA256 is not valid hex: %w", label, err)
		}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, parsed.String(), nil)
	if err != nil {
		return fmt.Errorf("create %s request for %s: invalid URL", label, redactURL(rawURL))
	}
	client := http.Client{
		Timeout: timeout,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("fetch %s URL %s: %w", label, redactURL(rawURL), fetcherr.Cause(err))
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("fetch %s URL: unexpected HTTP status %s", label, resp.Status)
	}
	if resp.ContentLength > limit {
		return &responseTooLargeError{label: label, limit: limit, size: resp.ContentLength}
	}
	digest := sha256.New()
	written, err := io.Copy(io.MultiWriter(dst, digest), io.LimitReader(resp.Body, limit+1))
	if err != nil {
		return fmt.Errorf("read %s URL response: %w", label, err)
	}
	if written > limit {
		return &responseTooLargeError{label: label, limit: limit}
	}
	if got := hex.EncodeToString(digest.Sum(nil)); wantSHA256 != "" && got != wantSHA256 {
		return fmt.Errorf("%s URL digest mismatch: got %s want %s", label, got, wantSHA256)
	}
	return nil
}

// responseTooLargeError reports a download over its limit. size is zero when
// the server did not declare it.
type responseTooLargeError struct {
	label       string
	limit, size int64
}

func (e *responseTooLargeError) Error() string {
	return fmt.Sprintf("%s URL response exceeds %d bytes", e.label, e.limit)
}

func redactURL(raw string) string {
	if strings.TrimSpace(raw) == "" {
		return ""
	}
	parsed, err := url.Parse(raw)
	if err != nil {
		return "<invalid-url>"
	}
	hadQuery := parsed.RawQuery != ""
	parsed.User = nil
	parsed.RawQuery = ""
	parsed.Fragment = ""
	if hadQuery {
		return parsed.String() + "?<redacted>"
	}
	return parsed.String()
}

func bootInputMode(input installer.BootInput) string {
	source := input.SelectedSources["manifestPath"]
	if input.SelectedSources["bundlePath"] != "" {
		source = input.SelectedSources["bundlePath"]
	}
	switch source {
	case installer.InputSourceRunKatl, installer.InputSourceEtcKatl, installer.InputSourceEmbeddedMedia, installer.InputSourceLocalFile:
		return installstatus.InputModeOfflineMedia
	default:
		return installstatus.InputModePXEPreseed
	}
}

func bootInput(runDir, etcDir string) (installer.BootInput, error) {
	var request installer.BootInputRequest
	request.KernelCmdline = readText("/proc/cmdline")
	addInputFile(&request, installer.InputSourceEtcKatl, filepath.Join(etcDir, "install-input.json"))
	addManifestFiles(&request, installer.InputSourceEtcKatl, etcDir)
	addBundleFiles(&request, installer.InputSourceEtcKatl, etcDir)
	addInputFile(&request, installer.InputSourceRunKatl, filepath.Join(runDir, "install-input.json"))
	addManifestFiles(&request, installer.InputSourceRunKatl, runDir)
	addBundleFiles(&request, installer.InputSourceRunKatl, runDir)
	return installer.DiscoverBootInput(request)
}

func addInputFile(request *installer.BootInputRequest, source installer.InputSource, path string) {
	data, ok := readFile(path)
	if !ok {
		return
	}
	request.Files = append(request.Files, installer.BootInputFile{
		Source:  source,
		Path:    path,
		Content: data,
	})
}

func addManifestFile(request *installer.BootInputRequest, source installer.InputSource, path string) {
	data, ok := readFile(path)
	if !ok {
		return
	}
	request.Manifest = data
	request.Files = append(request.Files, installer.BootInputFile{
		Source:  source,
		Path:    path + ".input",
		Content: []byte(fmt.Sprintf(`{"manifestPath":%q}`, path)),
	})
}

func addManifestFiles(request *installer.BootInputRequest, source installer.InputSource, dir string) {
	for _, name := range []string{"install-manifest.json", "install-manifest.yml", "install-manifest.yaml"} {
		addManifestFile(request, source, filepath.Join(dir, name))
	}
}

func addBundleFile(request *installer.BootInputRequest, source installer.InputSource, path string) {
	if _, ok := readFile(path); !ok {
		return
	}
	request.Files = append(request.Files, installer.BootInputFile{
		Source:  source,
		Path:    path + ".input",
		Content: []byte(fmt.Sprintf(`{"bundlePath":%q}`, path)),
	})
}

func addBundleFiles(request *installer.BootInputRequest, source installer.InputSource, dir string) {
	for _, name := range []string{"config.katlcfg", "cluster.katlcfg"} {
		addBundleFile(request, source, filepath.Join(dir, name))
	}
}

func readText(path string) string {
	data, ok := readFile(path)
	if !ok {
		return ""
	}
	return string(data)
}

func readFile(path string) ([]byte, bool) {
	data, err := os.ReadFile(path)
	return data, err == nil
}

func runHandoff(ctx context.Context, runDir, addr string, stdout io.Writer, initial *installer.BootInput) (resultErr error) {
	reportInstallerProgress(stdout, "starting configuration handoff listener on "+addr, false)
	media, _, err := loadInstallMedia()
	if err != nil {
		return err
	}
	server := handoff.NewHandoffServerWithDefaultImage(nil, media.Image)
	server.SetBundleCapacity(func() (uint64, error) { return configBundleCapacity("/proc/meminfo", runDir) })
	var mediaPayload katlosimage.Payload
	var extensionRoot *os.Root
	mediaConsumersClosed := true
	defer func() {
		if !mediaConsumersClosed {
			return
		}
		if extensionRoot != nil {
			if err := extensionRoot.Close(); err != nil {
				resultErr = errors.Join(resultErr, err)
				return
			}
		}
		resultErr = errors.Join(resultErr, mediaPayload.Close())
	}()
	if media.Image.ExtensionRelease != nil && len(media.Image.ExtensionRelease.Extensions) > 0 {
		payload, err := (katlosimage.LocalResolver{
			MediaRoot: media.Root,
			WorkDir:   filepath.Join(runDir, "image"),
			Commands:  installer.NewExecCommandRunner(),
		}).ResolveKatlosImage(ctx, media.Image)
		if err != nil {
			return fmt.Errorf("prepare installer extension artifacts: %w", err)
		}
		mediaPayload = payload
		extensionRoot, err = os.OpenRoot(filepath.Join(payload.Root, katlosimage.ExtensionLayoutPath))
		if err != nil {
			return err
		}
		server.SetExtensionLayout(extensionRoot.FS())
	}
	if initial != nil {
		server.BeginAutomatic(initial.NodeName)
	}
	server.SetSSHConfigurer(func(ctx context.Context, keys []string) error {
		return configureInstallerSSH(ctx, "/", installer.NewExecCommandRunner(), keys)
	})
	server.SetDiscovery(discovery.NewCommandDiscoverySource(installer.NewExecCommandRunner()))
	writeConsoleInstallStatus(runDir, server.Status().InstallStatus, stdout)
	server.SetStatusReader(func() (installstatus.Record, error) {
		return installstatus.ReadFile(filepath.Join(runDir, "state", "status.json"))
	})
	server.SetEncryptedVolumesReader(func() ([]installstatus.EncryptedVolume, error) {
		return installer.NewFileStateStore(filepath.Join(runDir, "state")).LoadEncryptedVolumes(context.Background())
	})
	server.SetContainerdRuntimesReader(func() ([]configapply.RuntimeField, error) {
		return installer.NewFileStateStore(filepath.Join(runDir, "state")).LoadContainerdRuntimes(context.Background())
	})
	server.SetWarningsReader(func() ([]string, error) {
		return installer.NewFileStateStore(filepath.Join(runDir, "state")).LoadWarnings(context.Background())
	})
	listener, err := net.Listen("tcp", addr)
	if err != nil {
		return fmt.Errorf("listen for handoff: %w", err)
	}
	defer listener.Close()

	httpServer := &http.Server{Handler: server.Handler()}
	mediaConsumersClosed = false
	errc := make(chan error, 1)
	go func() {
		if err := httpServer.Serve(listener); err != nil && err != http.ErrServerClosed {
			errc <- err
			return
		}
		errc <- nil
	}()
	defer func() {
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if err := httpServer.Shutdown(shutdownCtx); err != nil {
			resultErr = errors.Join(resultErr, fmt.Errorf("drain handoff requests before releasing installer media: %w", err))
			return
		}
		mediaConsumersClosed = true
	}()

	// Offline media can install without a network address. Only a handoff or
	// retry needs an address to announce; the API is already reserved and serving.
	wait := func() (string, error) {
		return waitHandoffAnnouncementBaseURL(ctx, listener.Addr(), stdout, func(now time.Time) {
			refreshRunningStatus(runDir, now, stdout)
		})
	}
	var initialErr error
	var initialFailure *installer.AttemptError
	if initial != nil {
		if err := waitForRemoteInputs(*initial, media, wait); err != nil {
			return err
		}
		initialErr = runAutomaticInstall(ctx, *initial, runDir, stdout)
		if ctx.Err() != nil {
			return initialErr
		}
		// Published before waiting for an address, so the console does not
		// show a failed attempt as running.
		initialFailure = endAttempt(server, runDir, initialErr, stdout)
	}

	baseURL, err := waitForAnnouncementAddress(stdout, initialErr, wait)
	if err != nil {
		return errors.Join(initialErr, err)
	}
	if err := operatorconsole.WriteHandoff(consoleHandoffPath, baseURL); err != nil {
		fmt.Fprintf(stdout, "katlos-install console handoff projection: %v\n", err)
	}
	if initial != nil {
		if !prepareHandoffRetry(server, runDir, baseURL, initialFailure, stdout) {
			return initialErr
		}
	}
	fmt.Fprintln(stdout, server.Announcement(baseURL))
	reportInstallerProgress(stdout, "waiting for configuration at "+baseURL, false)
	ticker := time.NewTicker(250 * time.Millisecond)
	defer ticker.Stop()
	for {
		var install func() error
		if bundle := server.Bundle(); len(bundle.Data) > 0 {
			install = func() error { return installHandoffBundle(ctx, server, &bundle, runDir, stdout) }
		} else if data := server.Manifest(); len(data) > 0 {
			install = func() error { return installHandoffManifest(ctx, server, data, runDir, stdout) }
		}
		if install != nil {
			err := install()
			if prepareHandoffRetry(server, runDir, baseURL, endAttempt(server, runDir, err, stdout), stdout) {
				continue
			}
			waitForHandoffStatusObservation(ctx)
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case err := <-errc:
			return err
		case <-ticker.C:
		}
	}
}

func installHandoffBundle(ctx context.Context, server *handoff.HandoffServer, bundle *handoff.BundlePayload, runDir string, stdout io.Writer) error {
	reportInstallerProgress(stdout, "configuration received for node "+bundle.NodeName, false)
	bundlePath, err := storeHandoffBundle(server, bundle, runDir)
	if err != nil {
		return err
	}
	fmt.Fprintf(stdout, "katlos-install handoff accepted bundle=%s node=%s\n", bundlePath, bundle.NodeName)
	return runBundle(ctx, bundlePath, bundle.NodeName, "", filepath.Join(runDir, "state"), installstatus.InputModeLocalHandoff, bundlePath, stdout, server.RecoveryKeys(), bundle.DestructiveStorageAcknowledgements...)
}

// storeHandoffBundle moves an accepted bundle from memory into runDir. The
// install reads the file back, so the upload is released first.
func storeHandoffBundle(server *handoff.HandoffServer, bundle *handoff.BundlePayload, runDir string) (string, error) {
	path := filepath.Join(runDir, "config.katlcfg")
	if err := os.MkdirAll(runDir, 0o755); err != nil {
		return "", fmt.Errorf("create handoff dir: %w", err)
	}
	if err := os.WriteFile(path, bundle.Data, 0o600); err != nil {
		return "", fmt.Errorf("write handoff config bundle: %w", err)
	}
	bundle.Data = nil
	server.ReleaseBundle()
	debug.FreeOSMemory()
	return path, nil
}

func installHandoffManifest(ctx context.Context, server *handoff.HandoffServer, data []byte, runDir string, stdout io.Writer) error {
	reportInstallerProgress(stdout, "install manifest received", false)
	manifestPath := filepath.Join(runDir, "install-manifest.json")
	if err := os.MkdirAll(runDir, 0o755); err != nil {
		return fmt.Errorf("create handoff dir: %w", err)
	}
	if err := os.WriteFile(manifestPath, data, 0o600); err != nil {
		return fmt.Errorf("write handoff manifest: %w", err)
	}
	if err := materializeHandoffPayloads(manifestPath, runDir, stdout); err != nil {
		return err
	}
	fmt.Fprintf(stdout, "katlos-install handoff accepted manifest=%s\n", manifestPath)
	return runManifest(ctx, manifestPath, filepath.Join(runDir, "state"), installstatus.InputModeLocalHandoff, manifestPath, stdout, server.RecoveryKeys(), server.DestructiveStorageAcknowledgements()...)
}

func configureInstallerSSH(ctx context.Context, root string, commands installer.CommandRunner, keys []string) error {
	if len(keys) == 0 {
		return fmt.Errorf("at least one authorized key is required")
	}
	sshDir := filepath.Join(root, "root", ".ssh")
	if err := os.MkdirAll(sshDir, 0o700); err != nil {
		return fmt.Errorf("create installer SSH directory: %w", err)
	}
	if err := os.Chmod(sshDir, 0o700); err != nil {
		return fmt.Errorf("secure installer SSH directory: %w", err)
	}
	content := strings.Join(keys, "\n") + "\n"
	authorizedKeysPath := filepath.Join(sshDir, "authorized_keys")
	if err := os.WriteFile(authorizedKeysPath, []byte(content), 0o600); err != nil {
		return fmt.Errorf("write installer SSH authorized keys: %w", err)
	}
	if err := os.Chmod(authorizedKeysPath, 0o600); err != nil {
		return fmt.Errorf("secure installer SSH authorized keys: %w", err)
	}
	marker := filepath.Join(root, "etc", "katl", "installer-ssh.enabled")
	if err := os.MkdirAll(filepath.Dir(marker), 0o755); err != nil {
		return fmt.Errorf("create installer SSH marker directory: %w", err)
	}
	if err := os.WriteFile(marker, []byte("enabled\n"), 0o644); err != nil {
		return fmt.Errorf("enable installer SSH: %w", err)
	}
	if err := commands.Run(ctx, "systemctl", "start", "sshd.service"); err != nil {
		return fmt.Errorf("start installer SSH: %w", err)
	}
	return nil
}

// endAttempt publishes the result of an attempt that ended with err, and
// returns nil for a successful one.
func endAttempt(server *handoff.HandoffServer, runDir string, err error, stdout io.Writer) *installer.AttemptError {
	if err == nil {
		return nil
	}
	store := installer.NewFileStateStore(filepath.Join(runDir, "state"))
	failure := installer.FailedAttempt(context.Background(), store, server.Status().InstallStatus, err)
	writeConsoleInstallStatus(runDir, failure.Record, stdout)
	return failure
}

// prepareHandoffRetry returns the installer to waiting for configuration when
// the failed attempt allows another.
func prepareHandoffRetry(server *handoff.HandoffServer, runDir, endpoint string, failure *installer.AttemptError, stdout io.Writer) bool {
	if failure == nil {
		return false
	}
	status := failure.Record
	command := "katlctl install apply --config " + installstatus.ConfigPlaceholder + " --endpoint " + endpoint
	if nodeName := server.Status().SelectedNode; nodeName != "" {
		command += " --node " + nodeName
	}
	// The API reports waiting for configuration as soon as PrepareRetry
	// returns, so the record it publishes must already carry the retry command.
	// Its newer UpdatedAt keeps it ahead of the durable record until that is
	// rewritten below.
	status.RetryHint = "correct the failure, then run " + command
	status.UpdatedAt = time.Now().UTC()
	if !server.PrepareRetry(status) {
		return false
	}
	writeConsoleInstallStatus(runDir, status, stdout)
	fmt.Fprintf(stdout, "katlos-install install failed: %s\n", status.FailureSummary())
	reportInstallerProgress(stdout, "install failed before disk mutation; waiting for corrected configuration", false)
	return true
}

// refreshRunningStatus keeps the record of a running install current while it
// waits for something that reports no steps, so the console can tell a waiting
// installer from one that stopped updating.
func refreshRunningStatus(runDir string, now time.Time, stdout io.Writer) {
	status, err := installstatus.ReadFile(filepath.Join(runDir, "state", "status.json"))
	if err != nil || status.Phase() != installstatus.PhaseInstalling {
		return
	}
	status.UpdatedAt = now.UTC()
	writeConsoleInstallStatus(runDir, status, stdout)
}

func writeConsoleInstallStatus(runDir string, status installstatus.Record, stdout io.Writer) {
	path := filepath.Join(runDir, "state", "status.json")
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		fmt.Fprintf(stdout, "katlos-install console status: %v\n", err)
		return
	}
	if err := installstatus.WriteFile(path, status); err != nil {
		fmt.Fprintf(stdout, "katlos-install console status: %v\n", err)
	}
}

func waitForHandoffStatusObservation(ctx context.Context) {
	timer := time.NewTimer(2 * time.Second)
	defer timer.Stop()
	select {
	case <-ctx.Done():
	case <-timer.C:
	}
}

func handoffAnnouncementBaseURL(addr net.Addr) (string, error) {
	return handoffAnnouncementBaseURLWithHost(addr, handoffAnnouncementHost)
}

func handoffAnnouncementBaseURLWithHost(addr net.Addr, detectHost func() (string, error)) (string, error) {
	tcpAddr, ok := addr.(*net.TCPAddr)
	if !ok {
		return "", fmt.Errorf("handoff listener has unexpected address: %s", addr)
	}
	host := tcpAddr.IP.String()
	if tcpAddr.IP == nil || tcpAddr.IP.IsUnspecified() {
		detected, err := detectHost()
		if err != nil {
			return "", err
		}
		host = detected
	}
	return "http://" + net.JoinHostPort(host, fmt.Sprintf("%d", tcpAddr.Port)), nil
}

func handoffAnnouncementHost() (string, error) {
	if ip, ok := outboundIP(); ok {
		return ip.String(), nil
	}
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		return "", fmt.Errorf("discover handoff announcement address: %w", err)
	}
	for _, addr := range addrs {
		ip := interfaceIP(addr)
		if handoffAnnouncementIP(ip) {
			return ip.String(), nil
		}
	}
	return "", errors.New("discover handoff announcement address: no non-loopback interface address found")
}

func outboundIP() (net.IP, bool) {
	conn, err := net.Dial("udp", "192.0.2.1:9")
	if err != nil {
		return nil, false
	}
	defer conn.Close()
	addr, ok := conn.LocalAddr().(*net.UDPAddr)
	if !ok || !handoffAnnouncementIP(addr.IP) {
		return nil, false
	}
	return addr.IP, true
}

func interfaceIP(addr net.Addr) net.IP {
	switch value := addr.(type) {
	case *net.IPNet:
		return value.IP
	case *net.IPAddr:
		return value.IP
	default:
		return nil
	}
}

func handoffAnnouncementIP(ip net.IP) bool {
	return ip != nil && !ip.IsUnspecified() && !ip.IsLoopback() && !ip.IsLinkLocalUnicast()
}

func materializeHandoffPayloads(manifestPath, runDir string, stdout io.Writer) error {
	copied, err := installer.CopyManifestPayloads(manifestPath, filepath.Join(runDir, "preseed"), runDir)
	if err != nil {
		return fmt.Errorf("materialize handoff payloads: %w", err)
	}
	for _, payload := range copied {
		fmt.Fprintf(stdout, "katlos-install handoff copied %s to %s\n", payload.Source, payload.Destination)
	}
	return nil
}

func run(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	flags := flag.NewFlagSet("katlos-install", flag.ContinueOnError)
	flags.SetOutput(stderr)

	manifestPath := flags.String("manifest", "", "path to install manifest")
	bundlePath := flags.String("bundle", "", "path to Katl config bundle")
	nodeName := flags.String("node", "", "selected node name for config bundle")
	bundleDigest := flags.String("bundle-digest", "", "expected config bundle digest")
	stateDir := flags.String("state-dir", "/var/lib/katl/install", "installer state directory")
	listStates := flags.Bool("list-states", false, "print the installer state order and exit")
	showVersion := flags.Bool("version", false, "print build metadata and exit")
	applyInput := flags.Bool("apply-input", false, "copy preseeded installer input and exit")
	boot := flags.Bool("boot", false, "run installer boot entrypoint")
	preseedDir := flags.String("preseed-dir", "", "additional installer preseed directory")
	seedWait := flags.Duration("seed-wait", 15*time.Second, "time to wait for installer seed devices")
	runDir := flags.String("run-dir", "/run/katl", "runtime installer input directory")
	etcDir := flags.String("etc-dir", "/etc/katl", "persistent installer input directory")
	handoffAddr := flags.String("handoff-addr", net.JoinHostPort("0.0.0.0", handoff.DefaultPort), "installer handoff listen address")

	if err := flags.Parse(args); err != nil {
		return err
	}

	if *showVersion {
		fmt.Fprintf(stdout, "katlos-install version=%s commit=%s date=%s\n", version, commit, date)
		return nil
	}

	if *applyInput {
		preseedDirs := installer.DefaultPreseedDirs()
		if strings.TrimSpace(*preseedDir) != "" {
			preseedDirs = append([]string{strings.TrimSpace(*preseedDir)}, preseedDirs...)
		}
		return installer.ApplyInput(installer.InputApplyRequest{
			Context:      ctx,
			PreseedDirs:  preseedDirs,
			MediaDevices: installer.DefaultMediaDevices,
			MediaMount:   installer.DefaultMediaMount,
			SeedDevices:  installer.DefaultSeedDevices,
			SeedMount:    installer.DefaultSeedMount,
			SeedWait:     *seedWait,
			Commands:     installer.NewExecCommandRunner(),
			RunDir:       *runDir,
			EtcDir:       *etcDir,
			Stdout:       stdout,
		})
	}

	if *boot {
		return runBoot(ctx, *runDir, *etcDir, *handoffAddr, stdout)
	}

	plan := installer.DefaultPlan()
	if *listStates {
		for _, id := range plan.IDs() {
			fmt.Fprintln(stdout, id)
		}
		return nil
	}

	if strings.TrimSpace(*bundlePath) != "" {
		return runBundle(ctx, strings.TrimSpace(*bundlePath), strings.TrimSpace(*nodeName), strings.TrimSpace(*bundleDigest), *stateDir, installstatus.InputModePXEPreseed, strings.TrimSpace(*bundlePath), stdout, nil)
	}
	return runManifest(ctx, strings.TrimSpace(*manifestPath), *stateDir, installstatus.InputModePXEPreseed, strings.TrimSpace(*manifestPath), stdout, nil)
}
