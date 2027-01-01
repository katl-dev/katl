package vmtest

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"io"
	"maps"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/katl-dev/katl/internal/extensionfacts"
	"github.com/katl-dev/katl/internal/extensionimage"
	"github.com/katl-dev/katl/internal/extensionrecord"
	"github.com/katl-dev/katl/internal/extensionrelease"
	"github.com/katl-dev/katl/internal/generation"
	"github.com/katl-dev/katl/internal/installer/payloadbundle"
	"github.com/katl-dev/katl/internal/installer/systemextensionbundle"
	"github.com/katl-dev/katl/internal/targetfacts"
	"github.com/katl-dev/katl/internal/workstationtest"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
)

const (
	daemonExtension    = "vmtest-daemon"
	bystanderExtension = "vmtest-bystander"
	// A development KatlOS version, whose runtime admits v3 bundles.
	developmentVersion = "2027.1.0-dev.0"
)

// LiveExtension is a daemon extension that a running node can install, update
// and remove.
type LiveExtension struct {
	// Unit runs the daemon once the extension is installed.
	Unit string
	// Bundles pin two versions of the extension, oldest first.
	Bundles []string
	// Client reaches the registry that serves Bundles.
	Client *http.Client
	// Target is the release that the node is recorded as running, against
	// which a configuration that selects the extension compiles.
	Target extensionrelease.Target
}

// ServeLiveExtension makes the node behind guest admit v3 bundles and serves it
// a daemon extension. current is the generation that the node reports as
// current, which after a live apply is not the one that it booted. It restarts
// the node's management agent.
func ServeLiveExtension(t *testing.T, ctx context.Context, guest *GuestControl, current string) LiveExtension {
	t.Helper()
	recordAsDevelopment(t, ctx, guest, current)
	facts := guestTargetFacts(t, ctx, guest)
	level := guestOSReleaseValue(t, ctx, guest, "SYSEXT_LEVEL")
	registry := serveGuestExtensionRegistry(t, ctx, guest,
		daemonExtensionRequest(t, ctx, facts, level, bystanderExtension, "v1", false),
		daemonExtensionRequest(t, ctx, facts, level, bystanderExtension, "v2", false))
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM([]byte(readFile(t, filepath.Join(registry.caDir, "extension-registry-ca.pem")))) {
		t.Fatal("read the extension registry CA")
	}
	return LiveExtension{
		Unit:    bystanderExtension + ".service",
		Bundles: registry.refs,
		Target:  extensionrelease.Target{Version: developmentVersion, Architecture: "x86_64", RuntimeInterface: level},
		Client:  &http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12}}},
	}
}

const extensionRegistryCAPath = "/var/lib/katl/test-artifacts/extension-registry-ca.pem"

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

// buildGuestProgram returns the testdata program name, built to run on a node.
func buildGuestProgram(t *testing.T, ctx context.Context, name string) []byte {
	t.Helper()
	binary := filepath.Join(t.TempDir(), name)
	build := exec.CommandContext(ctx, "go", "build", "-buildvcs=false", "-trimpath", "-ldflags", "-s -w", "-o", binary, "./internal/vmtest/testdata/"+name)
	build.Dir = repoRoot(t)
	build.Env = append(os.Environ(), "CGO_ENABLED=0", "GOOS=linux", "GOARCH=amd64")
	if output, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build %s program: %v: %s", name, err, output)
	}
	return []byte(readFile(t, binary))
}

func guestTargetFacts(t *testing.T, ctx context.Context, guest *GuestControl) targetfacts.Facts {
	t.Helper()
	// The base path inventory makes the record larger than a default read.
	record, err := guest.ReadFile(ctx, GuestFileRequest{Path: "/" + targetfacts.RecordPath, MaxBytes: 6 << 20, StoreContent: true})
	if err != nil || record.Truncated {
		t.Fatalf("read target facts: truncated %t: %v", record.Truncated, err)
	}
	facts, err := targetfacts.Decode([]byte(readFile(t, record.Artifact)))
	if err != nil {
		t.Fatal(err)
	}
	return facts
}

func provided(class string) extensionfacts.Requirement {
	return extensionfacts.Requirement{Kind: "path-class", Comparison: "provided", Operand: json.RawMessage(`"` + class + `"`)}
}

// inspectV3Extension requires that inspection accepts the images of request for
// the target as a v3 bundle with these requirements.
func inspectV3Extension(t *testing.T, request systemextensionbundle.BuildRequest, facts targetfacts.Facts, requires []extensionfacts.Requirement, claims ...extensionfacts.Claim) {
	t.Helper()
	request.Requires = append([]extensionfacts.Requirement{
		{Kind: "abi", Comparison: "equals", Operand: json.RawMessage(`"` + systemextensionbundle.ABI + `"`)},
	}, requires...)
	request.Claims = claims
	built, err := systemextensionbundle.Build(request)
	if err != nil {
		t.Fatal(err)
	}
	images := map[string]io.ReaderAt{}
	for _, payload := range request.Payloads {
		image, err := os.Open(payload.Path)
		if err != nil {
			t.Fatal(err)
		}
		defer image.Close()
		images[payload.FileName] = image
	}
	if _, err := systemextensionbundle.Inspect(built.Bundle, images, facts); err != nil {
		t.Fatalf("inspection refuses the extension for this node: %v", err)
	}
}

type prefixEntry struct {
	mode          int64
	content, link string
}

// prefixImages writes entries and their parent directories twice, as a v3
// extension image and as a squashfs image.
func prefixImages(t *testing.T, ctx context.Context, entries map[string]prefixEntry) (string, string) {
	t.Helper()
	all := maps.Clone(entries)
	for name := range entries {
		for parent := path.Dir(name); parent != "."; parent = path.Dir(parent) {
			all[parent+"/"] = prefixEntry{mode: 0o755}
		}
	}
	var stream bytes.Buffer
	writer := tar.NewWriter(&stream)
	for _, name := range slices.Sorted(maps.Keys(all)) {
		entry := all[name]
		header := &tar.Header{Name: name, Typeflag: tar.TypeReg, Mode: entry.mode, Size: int64(len(entry.content))}
		switch {
		case strings.HasSuffix(name, "/"):
			header.Typeflag = tar.TypeDir
		case entry.link != "":
			header.Typeflag, header.Linkname, header.Mode = tar.TypeSymlink, entry.link, 0o777
		case entry.mode == 0:
			header.Mode = 0o644
		}
		if err := writer.WriteHeader(header); err != nil {
			t.Fatal(err)
		}
		if _, err := io.WriteString(writer, entry.content); err != nil {
			t.Fatal(err)
		}
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	directory := t.TempDir()
	image, squashfs := filepath.Join(directory, "extension.raw"), filepath.Join(directory, "extension.squashfs")
	if err := extensionimage.MakeImage(ctx, workstationtest.Tool(t, "mkfs.erofs"), image, bytes.NewReader(stream.Bytes())); err != nil {
		t.Fatal(err)
	}
	pack := exec.CommandContext(ctx, workstationtest.Tool(t, "sqfstar"), "-all-root", "-root-mode", "0755", "-no-xattrs", "-quiet", "-no-progress", squashfs)
	pack.Stdin = &stream
	if output, err := pack.CombinedOutput(); err != nil {
		t.Fatalf("sqfstar: %v: %s", err, output)
	}
	return image, squashfs
}

// daemonExtensionRequest builds a v3 extension whose unit runs a program from
// the extension's own prefix. A broken version's unit fails when it starts.
func daemonExtensionRequest(t *testing.T, ctx context.Context, facts targetfacts.Facts, level, name, version string, broken bool, claims ...extensionfacts.Claim) systemextensionbundle.BuildRequest {
	t.Helper()
	architecture, err := extensionrecord.Architecture("x86_64")
	if err != nil {
		t.Fatal(err)
	}
	release, err := extensionrecord.V3Sysext(level, architecture, systemextensionbundle.ABI).Render()
	if err != nil {
		t.Fatal(err)
	}
	prefix := "/" + extensionrecord.Prefix(name)
	program := prefix + "/bin/" + name
	if broken {
		program = "/usr/bin/false"
	}
	unit := "[Unit]\nDescription=Run a daemon from a private prefix\n"
	for _, claim := range claims {
		if claim.Kind == extensionfacts.ReplacesUnitClaim {
			unit += "Conflicts=" + claim.Name + "\n"
		}
	}
	releasePath, err := extensionrecord.Path(extensionrecord.Sysext, name)
	if err != nil {
		t.Fatal(err)
	}
	entries := map[string]prefixEntry{
		releasePath:                                   {content: string(release)},
		prefix[1:] + "/bin/" + name:                   {mode: 0o755, content: string(buildGuestProgram(t, ctx, "pause"))},
		prefix[1:] + "/share/version":                 {content: version},
		"usr/lib/systemd/system/" + name + ".service": {content: unit + "[Service]\nExecStart=" + program + "\n[Install]\nWantedBy=multi-user.target\n"},
	}
	// The daemon extension carries a oneshot that never finishes, as a wait for
	// an unreachable time server does.
	if name == daemonExtension {
		entries["usr/lib/systemd/system/"+name+"-wait.service"] = prefixEntry{content: "[Unit]\nRequires=" + name + ".service\nAfter=" + name + ".service\n[Service]\nType=oneshot\nRemainAfterExit=yes\nExecStart=/usr/bin/sleep infinity\n[Install]\nWantedBy=multi-user.target\n"}
	}
	sysext, _ := prefixImages(t, ctx, entries)
	request := systemextensionbundle.BuildRequest{
		Name: name, ArtifactVersion: version, PayloadVersion: version, Architecture: "x86_64",
		SupportedRuntimeInterfaces: []string{level}, CreatedAt: time.Date(2026, 11, 22, 0, 0, 0, 0, time.UTC),
		Payloads: []systemextensionbundle.Input{{Path: sysext, Role: systemextensionbundle.SysextRole, FileName: name + ".raw"}},
	}
	inspectV3Extension(t, request, facts, []extensionfacts.Requirement{provided("core"), provided("systemd.units")}, claims...)
	request.Requires = []extensionfacts.Requirement{
		{Kind: "abi", Comparison: "equals", Operand: []byte(`"` + systemextensionbundle.ABI + `"`)},
		provided("core"), provided("systemd.units"),
	}
	request.Claims = claims
	return request
}

// recordAsDevelopment records generation id as running a development release,
// so that the node admits v3 bundles, which no released version does yet.
func recordAsDevelopment(t *testing.T, ctx context.Context, guest *GuestControl, id string) {
	t.Helper()
	directory := "/var/lib/katl/generations/" + id
	local, rewritten := t.TempDir(), t.TempDir()
	localDir, err := generation.GenerationDir(local, id)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(localDir, 0o700); err != nil {
		t.Fatal(err)
	}
	names := strings.Fields(guestCommandOutput(t, ctx, guest, "generation-records", "find", directory, "-maxdepth", "1", "-type", "f", "-name", "*.json"))
	for _, name := range names {
		record, err := guest.ReadFile(ctx, GuestFileRequest{Path: name, MaxBytes: 6 << 20, StoreContent: true})
		if err != nil || record.Truncated {
			t.Fatalf("read %s: truncated %t: %v", name, record.Truncated, err)
		}
		if err := os.WriteFile(filepath.Join(localDir, path.Base(name)), []byte(readFile(t, record.Artifact)), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	spec, status, err := generation.ReadGeneration(local, id)
	if err != nil {
		t.Fatal(err)
	}
	var records generation.ExtensionRecords
	if read, err := generation.ReadExtensionRecords(local, id); err == nil {
		records = *read
	} else if !os.IsNotExist(err) {
		t.Fatal(err)
	}
	spec.RuntimeVersion, spec.Root.RuntimeVersion = developmentVersion, developmentVersion
	if spec.ExtensionRelease != nil {
		spec.ExtensionRelease.Target.Version = developmentVersion
	}
	fresh, err := generation.NewGenerationStatus(spec, status.CommitState, status.BootState, status.HealthState, status.UpdatedAt)
	if err != nil {
		t.Fatal(err)
	}
	status.SpecDigest = fresh.SpecDigest
	generation.SetWriterVersion(developmentVersion)
	if err := generation.WriteGeneration(rewritten, spec, status, records); err != nil {
		t.Fatal(err)
	}
	rewrittenDir, err := generation.GenerationDir(rewritten, id)
	if err != nil {
		t.Fatal(err)
	}
	entries, err := os.ReadDir(rewrittenDir)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		writeGuestFile(t, ctx, guest, directory+"/"+entry.Name(), []byte(readFile(t, filepath.Join(rewrittenDir, entry.Name()))), 0o644)
	}
}

func currentGenerationFromGuest(t *testing.T, ctx context.Context, guest *GuestControl) string {
	t.Helper()
	cmdline := readGuestFile(t, ctx, guest, "/proc/cmdline")
	for _, field := range strings.Fields(cmdline) {
		if value, ok := strings.CutPrefix(field, "katl.generation="); ok && value != "" {
			return value
		}
	}
	t.Fatalf("guest /proc/cmdline has no katl.generation: %s", cmdline)
	return ""
}

func readGuestFile(t *testing.T, ctx context.Context, guest *GuestControl, path string) string {
	t.Helper()
	record, err := guest.ReadFile(ctx, GuestFileRequest{
		Name:         filepath.Base(path),
		Path:         path,
		StoreContent: true,
	})
	if err != nil {
		t.Fatalf("read guest file %s: %v", path, err)
	}
	return readFile(t, record.Artifact)
}

// repoRoot returns the module root above the test's package directory.
func repoRoot(t *testing.T) string {
	t.Helper()
	dir, err := os.Getwd()
	if err != nil {
		t.Fatalf("resolve repository root: %v", err)
	}
	for {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			return dir
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			t.Fatal("resolve repository root: no go.mod above the working directory")
		}
		dir = parent
	}
}
