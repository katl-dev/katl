package main

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	agentapi "github.com/katl-dev/katl/internal/katlc/agentapi"
	"github.com/katl-dev/katl/internal/katlc/transport"
	"github.com/katl-dev/katl/internal/managementidentity"
	"github.com/katl-dev/katl/internal/nodeidentity"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
	"google.golang.org/protobuf/proto"
)

// recoveryNode is an installed mTLS node whose management server restarts
// when its authority is replaced, with SSH replaced by direct calls.
type recoveryNode struct {
	name            string
	root            string
	endpoint        string
	server          *grpc.Server
	listener        net.Listener
	status          *agentapi.NodeStatus
	applied         int
	failOnce        bool
	interruptReload bool
	reportTrust     bool
	extraAuthority  string
}

func newRecoveryNode(t *testing.T, name string, installed managementidentity.Bundle) *recoveryNode {
	t.Helper()
	node := &recoveryNode{name: name, root: t.TempDir()}
	machineID, err := nodeidentity.WriteMachineID(node.root, nil)
	if err != nil {
		t.Fatal(err)
	}
	enrollment, err := nodeidentity.WriteEnrollment(node.root, name, machineID, nil)
	if err != nil {
		t.Fatal(err)
	}
	credentials, _, err := managementidentity.EnsureNode(&installed, name, time.Now(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := nodeidentity.WriteManagementIdentity(node.root, name, credentials); err != nil {
		t.Fatal(err)
	}
	node.status = enrolledStatus(name, enrollment.ID, machineID)
	node.start(t)
	t.Cleanup(func() { node.server.Stop(); node.listener.Close() })
	return node
}

func (n *recoveryNode) start(t *testing.T) {
	t.Helper()
	if n.server != nil {
		n.server.Stop()
		n.listener.Close()
	}
	tlsConfig, authorities, err := transport.ServerTLSConfig(n.root)
	if err != nil {
		t.Fatal(err)
	}
	address := n.endpoint
	if address == "" {
		address = "127.0.0.1:0"
	}
	listener, err := net.Listen("tcp", address)
	if err != nil {
		t.Fatal(err)
	}

	// Each server reports the trust of its own listener, even as RPCs from
	// the previous listener finish during a restart.
	status := proto.Clone(n.status).(*agentapi.NodeStatus)
	if n.reportTrust {
		status.Management = &agentapi.ManagementStatus{
			Authentication: "mtls", Authority: authorities[0],
			ServedClientTrust: &agentapi.ManagementClientTrust{Authorities: authorities},
		}
		if n.extraAuthority != "" {
			status.Management.ServedClientTrust.Authorities = append(authorities, n.extraAuthority)
		}
	}

	server := grpc.NewServer(grpc.Creds(credentials.NewTLS(tlsConfig)))
	agentapi.RegisterKatlcAgentServer(server, &clusterApplyIdentityServer{client: &fakeKatlcAgentClient{nodeStatus: status}})
	n.server, n.listener = server, listener
	n.endpoint = listener.Addr().String()
	go server.Serve(listener)
}

// installRecoverySSH routes the SSH-backed node commands to the node each
// request names.
func installRecoverySSH(t *testing.T, nodes ...*recoveryNode) {
	t.Helper()
	byName := make(map[string]*recoveryNode, len(nodes))
	for _, n := range nodes {
		byName[n.name] = n
	}
	previousInspect, previousRotate := runManagementAuthoritySSH, runManagementRotationSSH
	runManagementAuthoritySSH = func(_ context.Context, node managementRotationNode, _ managementRotationOptions) (nodeidentity.ManagementAuthorityStatus, error) {
		return nodeidentity.InspectManagementAuthority(byName[node.name].root)
	}
	runManagementRotationSSH = func(_ context.Context, node managementRotationNode, _ managementRotationOptions, dryRun bool) (nodeidentity.ManagementRotationStatus, error) {
		n := byName[node.name]
		if dryRun {
			return nodeidentity.InspectManagementRotation(n.root, node.request)
		}
		if n.failOnce {
			n.failOnce = false
			return nodeidentity.ManagementRotationStatus{}, errors.New("connection reset")
		}
		n.applied++
		status, err := nodeidentity.RotateManagementIdentity(n.root, node.request)
		if err == nil {
			if n.interruptReload {
				n.interruptReload = false
				return status, errors.New("connection reset before reload")
			}
			n.start(t)
		}
		return status, err
	}
	t.Cleanup(func() { runManagementAuthoritySSH, runManagementRotationSSH = previousInspect, previousRotate })
}

type recoveryWorld struct {
	configPath string
	secrets    string
	old        managementidentity.Bundle
	node       *recoveryNode
	nodes      []*recoveryNode
}

const recoveryWorkerNode = `    - name: wk-1
      management:
        address: 10.0.0.12
      install:
        systemDisk:
          byID: /dev/disk/by-id/ata-wk-root
`

// newRecoveryWorld installs a node under an authority whose secrets file is
// then deleted, as after a lost workstation.
func newRecoveryWorld(t *testing.T) recoveryWorld {
	return newRecoveryWorldOf(t, "cp-1")
}

func TestManagementIdentityRecoverLateCredentialCheck(t *testing.T) {
	testEnableMTLSWithVirtualTime(t, []string{"cp-1", "worker-1"}, func(t *testing.T, world enableMTLSWorld) {
		if _, stderr, err := world.enable(); err != nil {
			t.Fatalf("enable-mtls: %v\n%s", err, stderr)
		}
		output := filepath.Join(filepath.Dir(world.configPath), "next.yaml")
		if err := os.Rename(world.secretsPath, output); err != nil {
			t.Fatal(err)
		}
		// The node already uses the replacement authority, as on a rerun
		// after SSH succeeded and before the config reference was written.
		node := world.nodes[0]
		inspect, rotate := runManagementAuthoritySSH, runManagementRotationSSH
		t.Cleanup(func() { runManagementAuthoritySSH, runManagementRotationSSH = inspect, rotate })
		runManagementAuthoritySSH = func(_ context.Context, target managementRotationNode, _ managementRotationOptions) (nodeidentity.ManagementAuthorityStatus, error) {
			authority := node.authority
			if target.name != node.name {
				authority = "previous-authority"
			}
			return nodeidentity.ManagementAuthorityStatus{
				NodeName: target.name, MachineID: "machine-" + target.name, Authority: authority,
			}, nil
		}
		runManagementRotationSSH = func(_ context.Context, target managementRotationNode, _ managementRotationOptions, dryRun bool) (nodeidentity.ManagementRotationStatus, error) {
			if !dryRun {
				t.Errorf("recovery advanced to %s after an inconclusive result", target.name)
			}
			return nodeidentity.ManagementRotationStatus{}, nil
		}
		node.interceptRPC = delayManagementStatus

		var stdout, stderr bytes.Buffer
		err := run(t.Context(), []string{"management", "identity", "recover", "--config", world.configPath, "--output", output, "--timeout", "1s"}, &stdout, &stderr)
		if _, reference := world.configMode(t); reference != defaultManagementSecrets {
			t.Fatalf("recovery published %q after late credential verification", reference)
		}
		if !errors.Is(err, context.DeadlineExceeded) || !strings.Contains(err.Error(), "rerun the same command") ||
			!strings.Contains(err.Error(), "could not confirm the node accepts the replacement authority; the node may still trust the previous authority") {
			t.Fatalf("recovery = %v\n%s\nwant a deadline error with rerun guidance", err, &stderr)
		}
	})
}

// newRecoveryWorldOf installs the named nodes (cp-1 and optionally wk-1)
// under one lost authority.
func newRecoveryWorldOf(t *testing.T, names ...string) recoveryWorld {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("KATLCTL_CONFIG", filepath.Join(dir, "no-context.yaml"))
	t.Setenv("KATLCTL_CONFIG_DIR", "")
	configPath := filepath.Join(dir, "cluster.yaml")
	source := configBundleSource()
	if len(names) > 1 {
		source += recoveryWorkerNode
	}
	if err := os.WriteFile(configPath, []byte(source), 0o644); err != nil {
		t.Fatal(err)
	}
	createTestManagementSecrets(t, configPath)
	secrets := filepath.Join(dir, defaultManagementSecrets)
	old, err := readManagementIdentity(secrets)
	if err != nil {
		t.Fatal(err)
	}
	var nodes []*recoveryNode
	created, err := os.ReadFile(configPath)
	if err != nil {
		t.Fatal(err)
	}
	config := string(created)
	for i, name := range names {
		node := newRecoveryNode(t, name, old)
		nodes = append(nodes, node)
		config = strings.ReplaceAll(config, "10.0.0.1"+string(rune('1'+i)), node.endpoint)
	}
	installRecoverySSH(t, nodes...)
	if err := os.WriteFile(configPath, []byte(config), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(secrets); err != nil {
		t.Fatal(err)
	}
	previousDial := dialKatlcAgent
	dialKatlcAgent = func(ctx context.Context, endpoint string) (katlcAgentConnection, error) {
		return dialKatlcAgentTCP(ctx, endpoint)
	}
	t.Cleanup(func() { dialKatlcAgent = previousDial })
	return recoveryWorld{configPath: configPath, secrets: secrets, old: old, node: nodes[0], nodes: nodes}
}

func (w recoveryWorld) recover(t *testing.T, extra ...string) (string, string, error) {
	t.Helper()
	var stdout, stderr bytes.Buffer
	args := append([]string{"management", "identity", "recover", "--config", w.configPath, "--timeout", "3s"}, extra...)
	err := run(context.Background(), args, &stdout, &stderr)
	return stdout.String(), stderr.String(), err
}

func TestManagementIdentityRecoverReplacesLostAuthority(t *testing.T) {
	w := newRecoveryWorld(t)
	configBefore, err := os.ReadFile(w.configPath)
	if err != nil {
		t.Fatal(err)
	}

	stdout, stderr, err := w.recover(t)
	if err != nil {
		t.Fatalf("recover: %v\n%s", err, stderr)
	}
	if !strings.Contains(stdout, "Recovered management trust") || !strings.Contains(stdout, w.secrets) {
		t.Fatalf("recover output = %q", stdout)
	}

	// The node itself, not the command, reports which authority it trusts.
	next, err := readManagementIdentity(w.secrets)
	if err != nil {
		t.Fatalf("recovered secrets were not written at the referenced path: %v", err)
	}
	nextInfo, err := managementidentity.Validate(next, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	installed, err := nodeidentity.InspectManagementAuthority(w.node.root)
	if err != nil || installed.Authority != nextInfo.Fingerprint {
		t.Fatalf("node authority = %+v, %v; want %s", installed, err, nextInfo.Fingerprint)
	}
	oldInfo, err := managementidentity.Validate(w.old, time.Now())
	if err != nil || oldInfo.Fingerprint == nextInfo.Fingerprint {
		t.Fatalf("authority was not replaced: %v", err)
	}
	if _, err := checkManagementCredential(context.Background(), managementRotationNode{name: "cp-1", endpoint: mustHostPort(t, w.node.endpoint)}, mustManagementClient(t, next), nextInfo.Fingerprint, 3*time.Second); err != nil {
		t.Fatalf("recovered credentials cannot manage the node: %v", err)
	}

	// Recovery must not widen access: the lost authority and an anonymous
	// client are both refused, and the node stays mTLS.
	node := managementRotationNode{name: "cp-1", endpoint: mustHostPort(t, w.node.endpoint)}
	if err := verifyOldManagementAuthorityRejected(context.Background(), node, next.CertificateAuthority.Certificate, w.old.Operator, 2*time.Second); err != nil {
		t.Fatalf("lost authority was not verifiably rejected: %v", err)
	}
	roots := x509.NewCertPool()
	roots.AppendCertsFromPEM([]byte(next.CertificateAuthority.Certificate))
	conn, err := tls.Dial("tcp", w.node.endpoint, &tls.Config{RootCAs: roots, ServerName: "cp-1", MinVersion: tls.VersionTLS13})
	if err == nil {
		// TLS 1.3 reports the missing client certificate on first use.
		conn.SetReadDeadline(time.Now().Add(2 * time.Second))
		_, err = conn.Read(make([]byte, 1))
		conn.Close()
	}
	var timeout net.Error
	if err == nil || (errors.As(err, &timeout) && timeout.Timeout()) {
		t.Fatalf("anonymous client was not refused: %v", err)
	}
	mode, err := nodeidentity.ManagementAuthentication(w.node.root)
	if err != nil || mode != managementidentity.MutualTLS {
		t.Fatalf("node mode = %q, %v", mode, err)
	}

	configAfter, err := os.ReadFile(w.configPath)
	if err != nil || !bytes.Equal(configBefore, configAfter) {
		t.Fatalf("config changed although the referenced path was reused: %v", err)
	}
	if info, err := os.Stat(w.secrets); err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("secrets file mode = %v, %v", info, err)
	}
}

func TestManagementIdentityRecoverRequiresExactServedTrust(t *testing.T) {
	w := newRecoveryWorld(t)
	authority, err := managementidentity.CAFingerprint(w.old.CertificateAuthority.Certificate)
	if err != nil {
		t.Fatal(err)
	}
	w.node.reportTrust, w.node.extraAuthority = true, authority
	before, err := os.ReadFile(w.configPath)
	if err != nil {
		t.Fatal(err)
	}
	output := filepath.Join(filepath.Dir(w.configPath), "next.yaml")
	args := []string{"management", "identity", "recover", "--config", w.configPath, "--output", output}
	var stdout, stderr bytes.Buffer
	if err := run(t.Context(), args, &stdout, &stderr); err == nil ||
		!strings.Contains(err.Error(), "listener trusts client CAs") || !strings.Contains(err.Error(), "rerun the same command") {
		t.Fatalf("recover with extra trust = %v", err)
	}
	after, err := os.ReadFile(w.configPath)
	if err != nil || !bytes.Equal(before, after) || w.node.applied != 1 {
		t.Fatalf("recovery applied %d times and changed config before exact verification: %v", w.node.applied, err)
	}

	// SSH sees the replacement already installed. Only the fresh status from
	// the replacement client can now unblock publication.
	stdout.Reset()
	if err := run(t.Context(), args, &stdout, &stderr); err == nil || !strings.Contains(err.Error(), "listener trusts client CAs") {
		t.Fatalf("recover with extra trust when already installed = %v", err)
	}
	w.node.extraAuthority = ""
	w.node.start(t)
	if err := run(t.Context(), args, &stdout, &stderr); err != nil ||
		!strings.Contains(stdout.String(), "nothing to recover") || w.node.applied != 1 {
		t.Fatalf("resume recovery = %v with %d applies, output %s", err, w.node.applied, &stdout)
	}
	if data, err := os.ReadFile(w.configPath); err != nil || !strings.Contains(string(data), "managementIdentity: next.yaml") {
		t.Fatalf("verified recovery did not publish its secrets reference: %v", err)
	}
}

func TestManagementIdentityRecoverIsIdempotent(t *testing.T) {
	w := newRecoveryWorld(t)
	if _, stderr, err := w.recover(t); err != nil {
		t.Fatalf("recover: %v\n%s", err, stderr)
	}
	if w.node.applied != 1 {
		t.Fatalf("applied = %d, want 1", w.node.applied)
	}

	stdout, stderr, err := w.recover(t)
	if err != nil {
		t.Fatalf("repeat recover: %v\n%s", err, stderr)
	}
	if !strings.Contains(stdout, "nothing to recover") || w.node.applied != 1 {
		t.Fatalf("repeat output = %q, applied = %d", stdout, w.node.applied)
	}
}

func TestManagementIdentityRecoverResumesAfterFailure(t *testing.T) {
	w := newRecoveryWorld(t)
	w.node.failOnce = true

	_, _, err := w.recover(t)
	if err == nil || !strings.Contains(err.Error(), "connection reset") || !strings.Contains(err.Error(), "rerun the same command") {
		t.Fatalf("interrupted recover = %v", err)
	}
	kept, err := readManagementIdentity(w.secrets)
	if err != nil {
		t.Fatalf("replacement secrets were not kept for resume: %v", err)
	}
	trusted, err := nodeidentity.InspectManagementAuthority(w.node.root)
	if err != nil {
		t.Fatal(err)
	}
	oldInfo, err := managementidentity.Validate(w.old, time.Now())
	if err != nil || trusted.Authority != oldInfo.Fingerprint {
		t.Fatalf("node authority changed by a failed recover: %+v, %v", trusted, err)
	}

	if _, stderr, err := w.recover(t); err != nil {
		t.Fatalf("resume: %v\n%s", err, stderr)
	}
	resumed, err := readManagementIdentity(w.secrets)
	if err != nil || resumed.CertificateAuthority != kept.CertificateAuthority {
		t.Fatalf("resume generated another authority: %v", err)
	}
	trusted, err = nodeidentity.InspectManagementAuthority(w.node.root)
	keptInfo, _ := managementidentity.Validate(kept, time.Now())
	if err != nil || trusted.Authority != keptInfo.Fingerprint {
		t.Fatalf("node authority after resume = %+v, %v", trusted, err)
	}
}

func TestManagementIdentityRecoverResumesInterruptedReload(t *testing.T) {
	w := newRecoveryWorld(t)
	w.node.reportTrust = true
	w.node.interruptReload = true
	output := filepath.Join(filepath.Dir(w.configPath), "next.yaml")
	before, err := os.ReadFile(w.configPath)
	if err != nil {
		t.Fatal(err)
	}

	if _, _, err := w.recover(t, "--output", output); err == nil || !strings.Contains(err.Error(), "connection reset before reload") {
		t.Fatalf("interrupted recover = %v", err)
	}
	next, err := readManagementIdentity(output)
	if err != nil {
		t.Fatal(err)
	}
	want, err := managementidentity.CAFingerprint(next.CertificateAuthority.Certificate)
	if err != nil {
		t.Fatal(err)
	}
	old, err := managementidentity.CAFingerprint(w.old.CertificateAuthority.Certificate)
	if err != nil {
		t.Fatal(err)
	}
	installed, err := nodeidentity.InspectManagementAuthority(w.node.root)
	if err != nil || installed.Authority != want {
		t.Fatalf("disk authority = %v, %v, want %s", installed, err, want)
	}
	target := managementRotationNode{name: "cp-1", endpoint: mustHostPort(t, w.node.endpoint), machineID: installed.MachineID}
	if _, err := checkManagementCredential(t.Context(), target, mustManagementClient(t, w.old), old, time.Second); err != nil {
		t.Fatalf("old credentials could not reach the interrupted listener: %v", err)
	}
	if after, err := os.ReadFile(w.configPath); err != nil || !bytes.Equal(before, after) {
		t.Fatalf("published config before the replacement was served: %v", err)
	}

	if stdout, stderr, err := w.recover(t, "--output", output); err != nil || !strings.Contains(stdout, "Recovered management trust") {
		t.Fatalf("resume recover = %v\n%s%s", err, stdout, stderr)
	}
	reply, err := checkManagementCredential(t.Context(), target, mustManagementClient(t, next), want, time.Second)
	trust := reply.GetManagement().GetServedClientTrust().GetAuthorities()
	if err != nil || len(trust) != 1 || trust[0] != want {
		t.Fatalf("replacement listener served %q, %v, want [%s]", trust, err, want)
	}
	if after, err := os.ReadFile(w.configPath); err != nil || !strings.Contains(string(after), "managementIdentity: next.yaml") {
		t.Fatalf("verified recovery did not publish its secrets reference: %v", err)
	}
	if stdout, stderr, err := w.recover(t, "--output", output); err != nil || !strings.Contains(stdout, "nothing to recover") {
		t.Fatalf("repeat recover = %v\n%s%s", err, stdout, stderr)
	}
}

// olderRotationHelper answers rotate-management as the v2026.11.5 katlc does
// (internal/nodeidentity/rotation.go and cmd/katlc/management_rotation.go at
// that tag): it rejects an expected authority equal to the replacement,
// refuses an installed authority that is neither, installs only when the
// expected authority is installed, and reloads after every accepted request.
// beforeReload runs just before the reload.
type olderRotationHelper struct {
	node         *recoveryNode
	reloads      int
	beforeReload func()
}

func (h *olderRotationHelper) rotate(t *testing.T, request nodeidentity.ManagementRotation, dryRun bool) (nodeidentity.ManagementRotationStatus, error) {
	t.Helper()
	next, err := managementidentity.CAFingerprint(request.Replacement.CACertificate)
	if err != nil {
		return nodeidentity.ManagementRotationStatus{}, err
	}
	if _, err := hex.DecodeString(request.ExpectedAuthority); err != nil || len(request.ExpectedAuthority) != 64 {
		return nodeidentity.ManagementRotationStatus{}, errors.New("expected authority fingerprint is invalid")
	}
	if request.ExpectedAuthority == next {
		return nodeidentity.ManagementRotationStatus{}, errors.New("replacement authority must differ from the installed authority")
	}
	installed, err := nodeidentity.InspectManagementAuthority(h.node.root)
	if err != nil {
		return nodeidentity.ManagementRotationStatus{}, err
	}
	current := installed.Authority
	if current != request.ExpectedAuthority && current != next {
		return nodeidentity.ManagementRotationStatus{}, fmt.Errorf("installed management authority %s differs from both expected and replacement authorities", current)
	}
	if current == next {
		ca, cert, key, err := nodeidentity.ManagementCredentialsPaths(h.node.root)
		if err != nil {
			t.Fatal(err)
		}
		for path, want := range map[string]string{ca: request.Replacement.CACertificate, cert: request.Replacement.ServerCertificate, key: request.Replacement.ServerPrivateKey} {
			if got, err := os.ReadFile(path); err != nil || string(got) != want {
				return nodeidentity.ManagementRotationStatus{}, errors.New("installed credentials differ from replacement material under the same authority")
			}
		}
	}
	status := nodeidentity.ManagementRotationStatus{
		NodeName: request.NodeName, MachineID: installed.MachineID,
		CurrentAuthority: current, NextAuthority: next, AlreadyRotated: current == next,
	}
	if dryRun {
		return status, nil
	}
	if !status.AlreadyRotated {
		h.node.applied++
		if status, err = nodeidentity.RotateManagementIdentity(h.node.root, request); err != nil {
			return status, err
		}
	}
	if h.beforeReload != nil {
		h.beforeReload()
	}
	h.reloads++
	h.node.start(t)
	return status, nil
}

// useOlderHelper routes rotation requests for node to an older helper and
// leaves the other nodes on the current one.
func useOlderHelper(t *testing.T, node *recoveryNode) *olderRotationHelper {
	t.Helper()
	helper := &olderRotationHelper{node: node}
	current := runManagementRotationSSH
	t.Cleanup(func() { runManagementRotationSSH = current })
	runManagementRotationSSH = func(ctx context.Context, target managementRotationNode, opts managementRotationOptions, dryRun bool) (nodeidentity.ManagementRotationStatus, error) {
		if target.name != node.name {
			return current(ctx, target, opts, dryRun)
		}
		return helper.rotate(t, target.request, dryRun)
	}
	return helper
}

// requireMTLS completes a TLS 1.3 session with node as the operator of
// bundle and checks that the node's server speaks first, which it does only
// after accepting the client certificate.
func requireMTLS(t *testing.T, node *recoveryNode, bundle managementidentity.Bundle) {
	t.Helper()
	roots := x509.NewCertPool()
	roots.AppendCertsFromPEM([]byte(bundle.CertificateAuthority.Certificate))
	operator, err := tls.X509KeyPair([]byte(bundle.Operator.Certificate), []byte(bundle.Operator.PrivateKey))
	if err != nil {
		t.Fatal(err)
	}
	conn, err := tls.Dial("tcp", node.endpoint, &tls.Config{
		RootCAs: roots, ServerName: node.name, Certificates: []tls.Certificate{operator},
		MinVersion: tls.VersionTLS13, NextProtos: []string{"h2"},
	})
	if err != nil {
		t.Fatalf("%s: TLS handshake: %v", node.name, err)
	}
	defer conn.Close()
	if _, err := conn.Write([]byte("PRI * HTTP/2.0\r\n\r\nSM\r\n\r\n")); err != nil {
		t.Fatalf("%s: %v", node.name, err)
	}
	conn.SetReadDeadline(time.Now().Add(2 * time.Second))
	if _, err := conn.Read(make([]byte, 1)); err != nil {
		t.Fatalf("%s refused the operator certificate: %v", node.name, err)
	}
}

func TestManagementIdentityRecoverOlderNodeReloadsOnRerun(t *testing.T) {
	w := newRecoveryWorldOf(t, "cp-1", "wk-1")
	older := w.nodes[1]
	older.interruptReload = true
	output := filepath.Join(filepath.Dir(w.configPath), "next.yaml")
	before, err := os.ReadFile(w.configPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := w.recover(t, "--output", output); err == nil || !strings.Contains(err.Error(), "connection reset before reload") {
		t.Fatalf("interrupted recover = %v", err)
	}
	saved, err := os.ReadFile(output)
	if err != nil {
		t.Fatal(err)
	}
	bundle, err := readManagementIdentity(output)
	if err != nil {
		t.Fatal(err)
	}

	helper := useOlderHelper(t, older)
	helper.beforeReload = func() {
		if during, err := os.ReadFile(w.configPath); err != nil || !bytes.Equal(before, during) {
			t.Errorf("ClusterConfig changed before %s served the replacement: %v", older.name, err)
		}
	}
	stdout, stderr, err := w.recover(t, "--output", output)
	if err != nil || !strings.Contains(stdout, "Recovered management trust") {
		t.Fatalf("rerun recover = %v\n%s%s", err, stdout, stderr)
	}
	if helper.reloads != 1 || older.applied != 1 {
		t.Fatalf("older helper reloaded %d and installed %d times on rerun, want one reload and no install", helper.reloads, older.applied-1)
	}
	for _, n := range w.nodes {
		requireMTLS(t, n, bundle)
	}

	if after, err := os.ReadFile(output); err != nil || !bytes.Equal(saved, after) {
		t.Fatalf("rerun replaced the saved authority: %v", err)
	}
	if files, err := os.ReadDir(filepath.Dir(output)); err != nil || len(files) != 2 {
		t.Fatalf("rerun left files %v, %v; want only the ClusterConfig and %s", files, err, filepath.Base(output))
	}
	if after, err := os.ReadFile(w.configPath); err != nil || !strings.Contains(string(after), "managementIdentity: next.yaml") {
		t.Fatalf("verified recovery did not publish its secrets reference: %v", err)
	}
}

func TestManagementIdentityRecoverOlderNodeRefusesUnrelatedAuthority(t *testing.T) {
	w := newRecoveryWorld(t)
	w.node.interruptReload = true
	output := filepath.Join(filepath.Dir(w.configPath), "next.yaml")
	if _, _, err := w.recover(t, "--output", output); err == nil {
		t.Fatal("interrupted recover succeeded")
	}
	bundle, err := readManagementIdentity(output)
	if err != nil {
		t.Fatal(err)
	}
	replacement, err := managementidentity.CAFingerprint(bundle.CertificateAuthority.Certificate)
	if err != nil {
		t.Fatal(err)
	}

	// After inspection reports the replacement, the disk moves to an
	// authority unrelated to this recovery.
	inspected, err := nodeidentity.InspectManagementAuthority(w.node.root)
	if err != nil {
		t.Fatal(err)
	}
	unrelated, err := managementidentity.Generate(managementidentity.GenerateOptions{ClusterName: "lab", Now: time.Now().UTC()})
	if err != nil {
		t.Fatal(err)
	}
	unrelatedCredentials, _, err := managementidentity.EnsureNode(&unrelated, w.node.name, time.Now(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := nodeidentity.RotateManagementIdentity(w.node.root, nodeidentity.ManagementRotation{
		NodeName: w.node.name, ExpectedAuthority: replacement, Replacement: unrelatedCredentials,
	}); err != nil {
		t.Fatal(err)
	}
	unrelatedAuthority, err := managementidentity.CAFingerprint(unrelated.CertificateAuthority.Certificate)
	if err != nil {
		t.Fatal(err)
	}
	runManagementAuthoritySSH = func(context.Context, managementRotationNode, managementRotationOptions) (nodeidentity.ManagementAuthorityStatus, error) {
		return inspected, nil
	}
	before, err := os.ReadFile(w.configPath)
	if err != nil {
		t.Fatal(err)
	}

	helper := useOlderHelper(t, w.node)
	if _, _, err := w.recover(t, "--output", output); err == nil || !strings.Contains(err.Error(), "differs from both") {
		t.Fatalf("recover over an unrelated authority = %v", err)
	}
	if helper.reloads != 0 {
		t.Fatalf("older helper reloaded %d times over an unrelated authority", helper.reloads)
	}
	if installed, err := nodeidentity.InspectManagementAuthority(w.node.root); err != nil || installed.Authority != unrelatedAuthority {
		t.Fatalf("node authority = %+v, %v; want the unrelated %s", installed, err, unrelatedAuthority)
	}
	if after, err := os.ReadFile(w.configPath); err != nil || !bytes.Equal(before, after) {
		t.Fatalf("refused recovery changed ClusterConfig: %v", err)
	}
}

func TestManagementIdentityRecoverWritesNothingWhenANodeIsUnreachable(t *testing.T) {
	w := newRecoveryWorld(t)
	runManagementAuthoritySSH = func(context.Context, managementRotationNode, managementRotationOptions) (nodeidentity.ManagementAuthorityStatus, error) {
		return nodeidentity.ManagementAuthorityStatus{}, errors.New("host key verification failed")
	}
	before, err := os.ReadFile(w.configPath)
	if err != nil {
		t.Fatal(err)
	}

	_, _, err = w.recover(t)
	if err == nil || !strings.Contains(err.Error(), "host key verification failed") || !strings.Contains(err.Error(), "no node credentials were changed") {
		t.Fatalf("recover = %v", err)
	}
	if _, err := os.Stat(w.secrets); !os.IsNotExist(err) {
		t.Fatalf("secrets were generated before every node was reached: %v", err)
	}
	if w.node.applied != 0 {
		t.Fatal("node changed although inspection failed")
	}
	after, err := os.ReadFile(w.configPath)
	if err != nil || !bytes.Equal(before, after) {
		t.Fatalf("config changed: %v", err)
	}
}

func TestManagementIdentityRecoverRefusesTrustedNetwork(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("KATLCTL_CONFIG", filepath.Join(dir, "no-context.yaml"))
	configPath := filepath.Join(dir, "cluster.yaml")
	config := strings.Replace(configBundleSource(), "managementAuthentication: mtls", "managementAuthentication: trusted-network", 1)
	if err := os.WriteFile(configPath, []byte(config), 0o644); err != nil {
		t.Fatal(err)
	}
	previous := runManagementAuthoritySSH
	t.Cleanup(func() { runManagementAuthoritySSH = previous })
	runManagementAuthoritySSH = func(context.Context, managementRotationNode, managementRotationOptions) (nodeidentity.ManagementAuthorityStatus, error) {
		t.Fatal("trusted-network config reached a node")
		return nodeidentity.ManagementAuthorityStatus{}, nil
	}

	err := run(context.Background(), []string{"management", "identity", "recover", "--config", configPath}, &bytes.Buffer{}, &bytes.Buffer{})
	if err == nil || !strings.Contains(err.Error(), "trusted-network") {
		t.Fatalf("recover = %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, defaultManagementSecrets)); !os.IsNotExist(err) {
		t.Fatalf("secrets were created: %v", err)
	}
}

func TestMissingManagementIdentityNamesRecover(t *testing.T) {
	err := missingManagementIdentity("lab", "/x/secrets.yaml")
	if !strings.Contains(err.Error(), "katlctl management identity recover --config") {
		t.Fatalf("error = %v", err)
	}
}

func TestManagementIdentityRecoverNamesOutputWhenSecretsUnreadable(t *testing.T) {
	w := newRecoveryWorld(t)
	if err := os.WriteFile(w.secrets, []byte("clusterName: lab\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	before, err := nodeidentity.InspectManagementAuthority(w.node.root)
	if err != nil {
		t.Fatal(err)
	}

	_, _, err = w.recover(t)
	if err == nil || !strings.Contains(err.Error(), w.secrets+" cannot be read") || !strings.Contains(err.Error(), "--output <new path>") {
		t.Fatalf("recover = %v", err)
	}
	after, err := nodeidentity.InspectManagementAuthority(w.node.root)
	if err != nil || after != before || w.node.applied != 0 {
		t.Fatalf("node changed: %+v, %v, applied %d", after, err, w.node.applied)
	}
}

func TestManagementIdentityRecoverReportsAuthoritySource(t *testing.T) {
	w := newRecoveryWorld(t)
	w.node.failOnce = true

	_, stderr, _ := w.recover(t)
	generated := regexp.MustCompile(`Generated new authority ([0-9a-f]{64}) at ` + regexp.QuoteMeta(w.secrets)).FindStringSubmatch(stderr)
	if generated == nil || strings.Index(stderr, "Generated new authority") > strings.Index(stderr, "Preflight") {
		t.Fatalf("first run stderr = %q", stderr)
	}

	_, stderr, err := w.recover(t)
	if err != nil {
		t.Fatalf("resume: %v\n%s", err, stderr)
	}
	want := "Reusing existing secrets at " + w.secrets + " (authority " + generated[1] + ")"
	if !strings.Contains(stderr, want) || strings.Contains(stderr, "Generated new authority") {
		t.Fatalf("resume stderr = %q, want %q", stderr, want)
	}
}

func TestManagementIdentityRecoverRefusesChangedMachine(t *testing.T) {
	w := newRecoveryWorld(t)
	inspect := runManagementAuthoritySSH
	runManagementAuthoritySSH = func(ctx context.Context, node managementRotationNode, opts managementRotationOptions) (nodeidentity.ManagementAuthorityStatus, error) {
		status, err := inspect(ctx, node, opts)
		if err != nil {
			return status, err
		}
		// The node is reinstalled after it was inspected.
		other, err := nodeidentity.GenerateMachineID(nil)
		if err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(w.node.root, nodeidentity.EnrollmentPath)
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, bytes.ReplaceAll(data, []byte(status.MachineID), []byte(other)), 0o444); err != nil {
			t.Fatal(err)
		}
		return status, nil
	}
	before, err := os.ReadFile(w.configPath)
	if err != nil {
		t.Fatal(err)
	}

	_, _, err = w.recover(t)
	if err == nil || !strings.Contains(err.Error(), "machine ID changed") || !strings.Contains(err.Error(), "no node credentials were changed") {
		t.Fatalf("recover = %v", err)
	}
	if w.node.applied != 0 {
		t.Fatal("node changed although its machine ID differs from the inspected install")
	}
	after, err := os.ReadFile(w.configPath)
	if err != nil || !bytes.Equal(before, after) {
		t.Fatalf("config changed: %v", err)
	}
}

func TestManagementIdentityRecoverRefusesChangedAuthority(t *testing.T) {
	w := newRecoveryWorld(t)
	inspect := runManagementAuthoritySSH
	runManagementAuthoritySSH = func(ctx context.Context, node managementRotationNode, opts managementRotationOptions) (nodeidentity.ManagementAuthorityStatus, error) {
		status, err := inspect(ctx, node, opts)
		if err != nil {
			return status, err
		}
		// Another operator installs a different authority after inspection.
		other, err := managementidentity.Generate(managementidentity.GenerateOptions{ClusterName: "lab"})
		if err != nil {
			t.Fatal(err)
		}
		path, _, _, err := nodeidentity.ManagementCredentialsPaths(w.node.root)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(other.CertificateAuthority.Certificate), 0o644); err != nil {
			t.Fatal(err)
		}
		return status, nil
	}

	_, _, err := w.recover(t)
	if err == nil || !strings.Contains(err.Error(), "differs from both expected and replacement") {
		t.Fatalf("recover = %v", err)
	}
	if w.node.applied != 0 {
		t.Fatal("node changed although its authority differs from the inspected one")
	}
}

func TestManagementIdentityRecoverResumesTwoNodes(t *testing.T) {
	w := newRecoveryWorldOf(t, "cp-1", "wk-1")
	a, b := w.nodes[0], w.nodes[1]
	b.failOnce = true
	output := filepath.Join(filepath.Dir(w.configPath), "next.yaml")
	before, err := os.ReadFile(w.configPath)
	if err != nil {
		t.Fatal(err)
	}

	_, _, err = w.recover(t, "--output", output)
	if err == nil || !strings.Contains(err.Error(), "wk-1") {
		t.Fatalf("interrupted recover = %v", err)
	}
	if a.applied != 1 || b.applied != 0 {
		t.Fatalf("applied = %d, %d; want 1, 0", a.applied, b.applied)
	}
	mid, err := os.ReadFile(w.configPath)
	if err != nil || !bytes.Equal(before, mid) {
		t.Fatalf("config rewritten before every node verified: %v", err)
	}

	if _, stderr, err := w.recover(t, "--output", output); err != nil {
		t.Fatalf("resume: %v\n%s", err, stderr)
	}
	if a.applied != 1 || b.applied != 1 {
		t.Fatalf("resume applied = %d, %d; want node A skipped and node B applied once", a.applied, b.applied)
	}
	next, err := readManagementIdentity(output)
	if err != nil {
		t.Fatal(err)
	}
	nextInfo, err := managementidentity.Validate(next, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	for _, node := range w.nodes {
		trusted, err := nodeidentity.InspectManagementAuthority(node.root)
		if err != nil || trusted.Authority != nextInfo.Fingerprint {
			t.Fatalf("%s authority = %+v, %v; want %s", node.name, trusted, err, nextInfo.Fingerprint)
		}
	}
	after, err := os.ReadFile(w.configPath)
	if err != nil || !strings.Contains(string(after), "managementIdentity: "+filepath.Base(output)) {
		t.Fatalf("config does not reference %s after recovery: %v\n%s", output, err, after)
	}
}

// fakeSSH replaces ssh on PATH with a script that records its arguments and
// prints the given output.
func fakeSSH(t *testing.T, output string) string {
	t.Helper()
	dir := t.TempDir()
	argv := filepath.Join(dir, "argv")
	reply := filepath.Join(dir, "reply")
	if err := os.WriteFile(reply, []byte(output), 0o600); err != nil {
		t.Fatal(err)
	}
	script := "#!/bin/sh\nprintf '%s\\n' \"$@\" > " + argv + "\ncat " + reply + "\n"
	if err := os.WriteFile(filepath.Join(dir, "ssh"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	return argv
}

func TestRootSSHPinsHostKeys(t *testing.T) {
	argvPath := fakeSSH(t, `{"nodeName":"cp-1","machineID":"m","authority":"a"}`)
	node := managementRotationNode{name: "cp-1", endpoint: mustManagement(t, "192.0.2.10").Endpoint()}

	_, err := sshManagementAuthority(context.Background(), node, managementRotationOptions{sshPort: 22, timeout: 5 * time.Second, knownHosts: "/keys/known_hosts"})
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(argvPath)
	if err != nil {
		t.Fatal(err)
	}
	args := strings.Split(strings.TrimSpace(string(data)), "\n")
	have := strings.Join(args, " ")
	for _, want := range []string{"StrictHostKeyChecking=yes", "BatchMode=yes", "UserKnownHostsFile=/keys/known_hosts", "GlobalKnownHostsFile=/dev/null"} {
		if !strings.Contains(have, want) {
			t.Errorf("ssh arguments %q lack %s", have, want)
		}
	}
	for _, arg := range args {
		if strings.Contains(arg, "accept-new") || arg == "StrictHostKeyChecking=no" {
			t.Errorf("ssh arguments %q weaken host key checking", have)
		}
	}
}

func TestSSHManagementAuthorityRefusesOtherNode(t *testing.T) {
	fakeSSH(t, `{"nodeName":"cp-9","machineID":"m","authority":"a"}`)

	_, err := sshManagementAuthority(context.Background(), managementRotationNode{name: "cp-1", endpoint: mustManagement(t, "192.0.2.10").Endpoint()}, managementRotationOptions{sshPort: 22, timeout: 5 * time.Second})
	if err == nil || !strings.Contains(err.Error(), `SSH endpoint is node "cp-9", not cp-1`) {
		t.Fatalf("error = %v", err)
	}
}
