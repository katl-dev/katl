package agent

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/katl-dev/katl/internal/bootstrap/kubeconfig"
	agentapi "github.com/katl-dev/katl/internal/katlc/agentapi"
	"github.com/katl-dev/katl/internal/kubernetesrelease"
	"github.com/katl-dev/katl/internal/retry"
)

const joinVersionTimeout = 15 * time.Second

// readAPIServerVersion asks the API server a token kubeconfig names for its
// version. A node that has not joined has no active Kubernetes sysext, so there
// is no kubectl to ask with.
func readAPIServerVersion(ctx context.Context, data []byte) (string, error) {
	credentials, err := kubeconfig.ParseTokenCredentials(data)
	if err != nil {
		return "", err
	}
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(credentials.CertificateAuthority) {
		return "", errors.New("kubeconfig certificate authority holds no certificate")
	}
	transport := &http.Transport{Proxy: http.ProxyFromEnvironment, TLSClientConfig: &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12}}
	defer transport.CloseIdleConnections()
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(credentials.Server, "/")+"/version", nil)
	if err != nil {
		return "", err
	}
	request.Header.Set("Authorization", "Bearer "+credentials.Token)
	response, err := (&http.Client{Transport: transport}).Do(request)
	if err != nil {
		return "", err
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return "", fmt.Errorf("API server answered %s", response.Status)
	}
	var observed struct {
		GitVersion string `json:"gitVersion"`
	}
	if err := json.NewDecoder(io.LimitReader(response.Body, 64<<10)).Decode(&observed); err != nil {
		return "", fmt.Errorf("decode API server version: %w", err)
	}
	return observed.GitVersion, nil
}

// checkJoinSkew refuses a join that would start a kubelet the running control
// plane does not support. It asks the API server with the join's own restricted
// credentials, before anything on the node changes.
func (s *Server) checkJoinSkew(ctx context.Context, request *agentapi.BootstrapOperationRequest) error {
	// A retry of a pending external enrollment carries no credentials.
	credentials := request.GetWorkerJoinMaterial().GetDiscoveryKubeconfig()
	if request.GetExternalWorker() {
		credentials = request.GetBootstrapKubeconfig()
	}
	if len(credentials) == 0 {
		return nil
	}

	ctx, cancel := context.WithTimeout(ctx, joinVersionTimeout)
	defer cancel()
	backoff := retry.NewBackoff(250*time.Millisecond, 2*time.Second)
	var observed error
	server, err := retry.Await(ctx, &backoff, func(ctx context.Context) (string, bool, error) {
		version, err := s.readAPIServerVersion(ctx, credentials)
		observed = err
		return version, err == nil, nil
	}, nil)
	if err != nil {
		return fmt.Errorf("read the control plane's API server version: %w", errors.Join(err, observed))
	}
	target := request.GetKubernetesPayloadVersion()
	err = kubernetesrelease.CheckKubeletSkew(target, server)
	reinstall := fmt.Sprintf("set spec.kubernetes.version to %s and reinstall this node", server)
	remedy := reinstall
	switch {
	case err == nil:
		return nil
	case !errors.Is(err, kubernetesrelease.ErrKubeletNewer):
	case request.GetExternalWorker():
		remedy = "upgrade the external control plane first, or " + reinstall
	default:
		remedy = "run 'katlctl kubernetes upgrade --config cluster.yaml' first and retry node join, or " + reinstall
	}
	return fmt.Errorf("this node is installed with Kubernetes %s and the control plane runs %s: %w; %s", target, server, err, remedy)
}
