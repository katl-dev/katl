package vmtest

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/katl-dev/katl/internal/generation"
	"github.com/katl-dev/katl/internal/installer/payloadbundle"
	"github.com/katl-dev/katl/internal/installer/systemextensionbundle"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
)

const extensionRegistryCAPath = "/var/lib/katl/test-artifacts/extension-registry-ca.pem"

// serveGuestSystemExtension publishes a sysext containing files and returns a
// pinned bundle reference, as serveGuestExtensionBundle does.
func serveGuestSystemExtension(t *testing.T, ctx context.Context, guest *GuestControl, name string, files map[string]string) string {
	t.Helper()
	return serveGuestExtensionBundle(t, ctx, guest, guestSysextRequest(t, ctx, guest, name, "v1", files))
}

// guestSysextRequest describes a bundle holding one sysext, built from files
// for the guest's extension level.
func guestSysextRequest(t *testing.T, ctx context.Context, guest *GuestControl, name, version string, files map[string]string) systemextensionbundle.BuildRequest {
	t.Helper()
	level := guestOSReleaseValue(t, ctx, guest, "SYSEXT_LEVEL")
	image := buildGuestSysext(t, ctx, level, name, files)
	return systemextensionbundle.BuildRequest{
		Name: name, ArtifactVersion: version, PayloadVersion: version, Architecture: "x86_64",
		SupportedRuntimeInterfaces: []string{level}, CreatedAt: time.Date(2026, 11, 22, 0, 0, 0, 0, time.UTC),
		Payloads: []systemextensionbundle.Input{{Path: image, Role: systemextensionbundle.SysextRole, FileName: name + ".raw"}},
	}
}

// buildGuestSysext builds a sysext image that the guest's runtime accepts.
func buildGuestSysext(t *testing.T, ctx context.Context, level, name string, files map[string]string) string {
	t.Helper()
	tree := t.TempDir()
	files["usr/lib/extension-release.d/extension-release."+name] = "ID=_any\nSYSEXT_LEVEL=" + level + "\nARCHITECTURE=x86-64\n"
	for path, content := range files {
		full := filepath.Join(tree, filepath.FromSlash(path))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	image := filepath.Join(t.TempDir(), name+".raw")
	if output, err := exec.CommandContext(ctx, "mksquashfs", tree, image, "-noappend", "-all-root", "-no-xattrs", "-quiet").CombinedOutput(); err != nil {
		t.Fatalf("build %s sysext: %v\n%s", name, err, output)
	}
	return image
}

// serveGuestExtensionBundle publishes the bundle that request describes and
// returns its pinned reference, as serveGuestExtensionRegistry does.
func serveGuestExtensionBundle(t *testing.T, ctx context.Context, guest *GuestControl, request systemextensionbundle.BuildRequest) string {
	t.Helper()
	return serveGuestExtensionRegistry(t, ctx, guest, request).refs[0]
}

// guestExtensionRegistry is a TLS bundle registry on the guest's default
// gateway, so the guest and the workstation reach it by the same references.
type guestExtensionRegistry struct {
	// refs pins each published version in the order requested.
	refs []string
	// caDir holds the workstation's copy of the registry CA.
	caDir string

	mu          sync.Mutex
	connections map[netip.Addr]int
}

// connectionsFrom counts accepted connections, including those of a client
// that does not trust the registry CA and so never sends a request.
func (r *guestExtensionRegistry) connectionsFrom(client netip.Addr) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.connections[client]
}

// serveGuestExtensionRegistry publishes each request, tagged by its artifact
// version, into the repository named after it. The node resolves extension
// selections itself, so its management agent is restarted to trust the
// registry CA for the rest of this boot.
func serveGuestExtensionRegistry(t *testing.T, ctx context.Context, guest *GuestControl, requests ...systemextensionbundle.BuildRequest) *guestExtensionRegistry {
	t.Helper()
	repository := func(request systemextensionbundle.BuildRequest) string { return "katl-vmtest/" + request.Name }
	// published is keyed by manifest path.
	published := make(map[string]payloadbundle.Packed)
	var layouts []string
	for _, request := range requests {
		layout := t.TempDir()
		packed, _, err := systemextensionbundle.Export(ctx, layout, request, nil)
		if err != nil {
			t.Fatalf("export %s %s bundle: %v", request.Name, request.ArtifactVersion, err)
		}
		manifests := "/v2/" + repository(request) + "/manifests/"
		published[manifests+request.ArtifactVersion], published[manifests+packed.ManifestDigest] = packed, packed
		layouts = append(layouts, layout)
	}

	gateway := guestDefaultGateway(t, ctx, guest)
	cert, caPEM := extensionRegistryCertificate(t, gateway)
	registry := &guestExtensionRegistry{caDir: t.TempDir(), connections: make(map[netip.Addr]int)}
	if err := os.WriteFile(filepath.Join(registry.caDir, "extension-registry-ca.pem"), caPEM, 0o644); err != nil {
		t.Fatal(err)
	}
	listener, err := net.Listen("tcp4", "0.0.0.0:0")
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/v2/":
			w.WriteHeader(http.StatusOK)
		case strings.Contains(r.URL.Path, "/manifests/"):
			packed, ok := published[r.URL.Path]
			if !ok {
				http.NotFound(w, r)
				return
			}
			w.Header().Set("Content-Type", ocispec.MediaTypeImageManifest)
			w.Header().Set("Docker-Content-Digest", packed.ManifestDigest)
			http.ServeContent(w, r, "manifest.json", time.Time{}, bytes.NewReader(packed.Manifest))
		case strings.Contains(r.URL.Path, "/blobs/"):
			_, digest, _ := strings.Cut(r.URL.Path, "/blobs/")
			if !strings.HasPrefix(digest, "sha256:") || strings.Contains(digest, "/") {
				http.NotFound(w, r)
				return
			}
			for _, layout := range layouts {
				path := filepath.Join(layout, "blobs", "sha256", strings.TrimPrefix(digest, "sha256:"))
				if _, err := os.Stat(path); err == nil {
					w.Header().Set("Docker-Content-Digest", digest)
					http.ServeFile(w, r, path)
					return
				}
			}
			http.NotFound(w, r)
		default:
			http.NotFound(w, r)
		}
	}))
	server.Listener = listener
	server.Config.ConnState = func(conn net.Conn, state http.ConnState) {
		if client, err := netip.ParseAddrPort(conn.RemoteAddr().String()); err == nil && state == http.StateNew {
			registry.mu.Lock()
			defer registry.mu.Unlock()
			registry.connections[client.Addr().Unmap()]++
		}
	}
	server.TLS = &tls.Config{Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS12}
	server.StartTLS()
	t.Cleanup(server.Close)

	writeGuestFile(t, ctx, guest, extensionRegistryCAPath, caPEM, 0o644)
	trustGuestExtensionRegistry(t, ctx, guest)
	port := listener.Addr().(*net.TCPAddr).Port
	host := net.JoinHostPort(gateway, strconv.Itoa(port))
	for _, request := range requests {
		version := request.ArtifactVersion
		digest := published["/v2/"+repository(request)+"/manifests/"+version].ManifestDigest
		registry.refs = append(registry.refs, host+"/"+repository(request)+":"+version+"@"+digest)
	}
	return registry
}

// trustGuestExtensionRegistry makes the agent trust the registry until the
// node next boots.
func trustGuestExtensionRegistry(t *testing.T, ctx context.Context, guest *GuestControl) {
	t.Helper()
	guestCommand(t, ctx, guest, "trust-extension-registry", "systemctl", "set-environment", "SSL_CERT_FILE="+extensionRegistryCAPath)
	guestCommand(t, ctx, guest, "restart-agent-for-extension-registry", "systemctl", "restart", "katlc-agent.service")
	guestCommand(t, ctx, guest, "agent-after-extension-registry", "systemctl", "is-active", "--quiet", "katlc-agent.service")
}

func guestOSReleaseValue(t *testing.T, ctx context.Context, guest *GuestControl, key string) string {
	t.Helper()
	for _, line := range strings.Split(readGuestFile(t, ctx, guest, "/usr/lib/os-release"), "\n") {
		if value, ok := strings.CutPrefix(line, key+"="); ok {
			return strings.Trim(value, `"`)
		}
	}
	t.Fatalf("guest os-release has no %s", key)
	return ""
}

func guestDefaultGateway(t *testing.T, ctx context.Context, guest *GuestControl) string {
	t.Helper()
	fields := strings.Fields(guestCommandOutput(t, ctx, guest, "default-route", "ip", "-4", "route", "show", "default"))
	for i := range len(fields) - 1 {
		if fields[i] == "via" && net.ParseIP(fields[i+1]) != nil {
			return fields[i+1]
		}
	}
	t.Fatalf("guest has no IPv4 default gateway: %q", fields)
	return ""
}

func extensionRegistryCertificate(t *testing.T, gateway string) (tls.Certificate, []byte) {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	template := x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "katl vmtest extension registry"},
		NotBefore: now.Add(-time.Hour), NotAfter: now.Add(24 * time.Hour),
		KeyUsage:    x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment | x509.KeyUsageCertSign,
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}, BasicConstraintsValid: true, IsCA: true,
		IPAddresses: []net.IP{net.ParseIP(gateway)},
	}
	der, err := x509.CreateCertificate(rand.Reader, &template, &template, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)})
	cert, err := tls.X509KeyPair(certPEM, keyPEM)
	if err != nil {
		t.Fatal(err)
	}
	return cert, certPEM
}

// runExtensionBootHealthSmoke stages a trial generation whose extension
// breaks configured-unit activation at boot, then requires that boot health
// rejects it and Katl returns to the fallback generation with management
// access. fallbackFails says that the fallback cannot pass boot health either.
func runExtensionBootHealthSmoke(t *testing.T, ctx context.Context, node *RunningInstalledRuntimeNode, guest *GuestControl, client *AgentClient, result Result, katlctl katlctlRunner, endpoint, fallbackGeneration, scenario, version string, fallbackFails bool, files map[string]string, units string, wantJournal ...string) (*GuestControl, *AgentClient) {
	t.Helper()
	ref := serveGuestSystemExtension(t, ctx, guest, scenario, files)
	// The restarted agent is active before it accepts management connections.
	for deadline := time.Now().Add(time.Minute); ; time.Sleep(2 * time.Second) {
		if _, err := runKatlctlOutcome(t, ctx, result, katlctl, scenario+"-agent-ready", "node", "status", "cp-1"); err == nil {
			break
		} else if time.Now().After(deadline) {
			t.Fatalf("%s: management agent did not return after trusting the registry: %v", scenario, err)
		}
	}
	change := `apiVersion: katl.dev/v1alpha1
kind: NodeConfigurationChange
metadata:
  sourceID: operator
  desiredVersion: "` + version + `"
apply:
  mode: next-boot
spec:
  systemExtensionSelections:
    - bundle: ` + ref + `
` + units
	path := filepath.Join(t.TempDir(), scenario+".yaml")
	if err := os.WriteFile(path, []byte(change), 0o600); err != nil {
		t.Fatal(err)
	}
	candidate := "2026.11.22-" + scenario
	submitKatlctlConfigApply(t, ctx, result, katlctl, endpoint, "config-apply-"+scenario, "next-boot", candidate, path, false)
	if selection := bootSelectionFromGuest(t, ctx, guest); selection.TrialGenerationID != candidate || selection.PreviousKnownGoodGenerationID != fallbackGeneration {
		t.Fatalf("%s selection = %#v", scenario, selection)
	}

	previousBootID := guestBootID(t, ctx, client)
	_, rebootErr := runKatlctlOutcome(t, ctx, result, katlctl, "host-reboot-"+scenario, "node", "reboot", "cp-1", "--timeout", "10m")
	reports := [][]string{{"rejected generation " + candidate + " during boot health and returned on generation " + fallbackGeneration}}
	if fallbackFails {
		// Either report can come first: whether boot health has already failed
		// on the fallback when katlctl first observes it is a race.
		reports = append(reports, []string{"booted generation " + fallbackGeneration + " instead of " + candidate + ", and it failed boot health", "Generation " + candidate + " was rejected"})
	}
	reported := func(report []string) bool {
		return !slices.ContainsFunc(report, func(want string) bool { return !strings.Contains(rebootErr.Error(), want) })
	}
	if rebootErr == nil || !strings.Contains(rebootErr.Error(), "--boot=-1") || !slices.ContainsFunc(reports, reported) {
		t.Fatalf("%s reboot error = %v, want one of the fallback reports %q with --boot=-1", scenario, rebootErr, reports)
	}
	_ = client.Close()
	guest, client = reconnectGuestAfterGeneration(t, ctx, node, previousBootID, fallbackGeneration)

	if _, status := generationRecordsFromGuest(t, ctx, guest, candidate); status.BootState != generation.BootStateFailed || status.HealthState != generation.HealthStateUnhealthy {
		t.Fatalf("%s candidate status = %#v, want failed/unhealthy", scenario, status)
	}
	// Recovery can reboot before the vsock agent is reachable on the rejected boot.
	journal := guestCommandOutput(t, ctx, guest, scenario+"-journal", "journalctl", "-b", "-1", "--no-pager", "-o", "short-monotonic",
		"-u", "katl-extension-merge-check.service", "-u", "katl-system-extensions-activate.service", "-u", "katl-configured-units-check.service", "-u", "katl-boot-health.service", "-u", "katl-boot-recovery.service")
	for _, want := range append(wantJournal, "Dependency failed for katl-boot-health.service", "rebootRequested=true") {
		if !strings.Contains(journal, want) {
			t.Fatalf("%s rejected boot journal lacks %q:\n%s", scenario, want, journal)
		}
	}
	// Recovery reboots the rejected trial at once; management must work again
	// on the fallback generation.
	if status := string(runKatlctl(t, ctx, result, katlctl, scenario+"-status", "node", "status", "cp-1")); !strings.Contains(status, fallbackGeneration) {
		t.Fatalf("%s katlctl status after fallback does not report %s:\n%s", scenario, fallbackGeneration, status)
	}
	return guest, client
}

// runExtensionMergeCheckSmoke requires that the merged set equals the
// selection, as systemd reports it: a skipped confext, a same-name image from
// another source and an unexpected image each fail, and the last one rejects a
// boot trial and keeps containerd stopped until it is removed.
func runExtensionMergeCheckSmoke(t *testing.T, ctx context.Context, node *RunningInstalledRuntimeNode, guest *GuestControl, client *AgentClient, result Result, katlctl katlctlRunner, endpoint, fallbackGeneration string) (*GuestControl, *AgentClient) {
	t.Helper()
	shell := func(name, script string) string {
		t.Helper()
		return guestCommandOutput(t, ctx, guest, name, "systemd-run", "--quiet", "--wait", "--collect", "--pipe", "/usr/bin/sh", "-ec", script)
	}
	live := shell("merge-check-live", `
check() { /usr/lib/katl/runtime/katl-generation-activate --root=/ --observe-merge 2>&1 || true; }
refresh() { systemd-confext refresh --always-refresh=yes >/dev/null 2>&1; }
link=/run/confexts/`+generation.GeneratedConfextName+`
source=$(readlink "$link")
echo '== selected'; check
cp -a "$source" /run/vmtest-confext
ln -sfn /run/vmtest-confext "$link"; refresh
echo '== other-source'; check
sed -i 's/^ID=.*/ID=vmtest-other/' /run/vmtest-confext/etc/extension-release.d/extension-release.`+generation.GeneratedConfextName+`
refresh
echo '== skipped'; check
ln -sfn "$source" "$link"; refresh
echo '== restored'; check
`)
	_, rest, _ := strings.Cut(live, "== selected\n")
	selected, rest, _ := strings.Cut(rest, "== other-source\n")
	otherSource, rest, _ := strings.Cut(rest, "== skipped\n")
	skipped, restored, _ := strings.Cut(rest, "== restored\n")
	image := "confext image " + generation.GeneratedConfextName + ": "
	for _, check := range []struct{ output, want string }{
		{selected, "katl-extension-merge-check generation=" + fallbackGeneration},
		{otherSource, image + "activation source is /run/vmtest-confext, want "},
		{skipped, image + "selected but not merged"},
		{restored, "katl-extension-merge-check generation=" + fallbackGeneration},
	} {
		if !strings.Contains(check.output, check.want) {
			t.Fatalf("merge check output lacks %q:\n%s", check.want, live)
		}
	}

	// The decoder's fixtures in internal/generation/testdata are this output.
	for _, class := range []string{"sysext", "confext"} {
		for _, verb := range []string{"status", "list"} {
			t.Logf("captured systemd-%s %s:\n%s", class, verb, shell("capture-"+class+"-"+verb, "systemd-"+class+" "+verb+" --json=short"))
		}
	}

	const stray = "/var/lib/extensions/vmtest-stray.raw"
	strayImage, err := os.ReadFile(buildGuestSysext(t, ctx, guestOSReleaseValue(t, ctx, guest, "SYSEXT_LEVEL"), "vmtest-stray", map[string]string{"usr/share/vmtest-stray": "stray\n"}))
	if err != nil {
		t.Fatal(err)
	}
	const staged = "/var/lib/katl/test-artifacts/vmtest-stray.raw"
	writeGuestFile(t, ctx, guest, staged, strayImage, 0o644)
	shell("plant-stray", "mkdir -p "+filepath.Dir(stray)+" && cp "+staged+" "+stray)
	guest, client = runExtensionBootHealthSmoke(t, ctx, node, guest, client, result, katlctl, endpoint, fallbackGeneration, "vmtest-merge", "29", true,
		map[string]string{"usr/share/vmtest-merge": "selected\n"}, "",
		"sysext image vmtest-stray: merged but not selected (from "+stray+")")
	// The image is still there, so the fallback runs without consumers.
	shell("containerd-refused", "! systemctl start containerd.service")

	shell("remove-stray", "rm "+stray)
	previousBootID := guestBootID(t, ctx, client)
	runKatlctl(t, ctx, result, katlctl, "reboot-after-stray-removal", "node", "reboot", "cp-1", "--timeout", "5m")
	_ = client.Close()
	guest, client = reconnectGuestAfterBoot(t, ctx, node, previousBootID)
	guestCommand(t, ctx, guest, "containerd-after-repair", "systemctl", "start", "containerd.service")
	guestCommand(t, ctx, guest, "merge-check-after-repair", "systemctl", "is-active", "--quiet", generation.MergeCheckUnit)
	return guest, client
}
