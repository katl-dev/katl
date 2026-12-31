package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"time"

	agentapi "github.com/katl-dev/katl/internal/katlc/agentapi"
	"github.com/katl-dev/katl/internal/kubernetesrelease"
	"github.com/katl-dev/katl/internal/retry"
)

const joinVersionTimeout = 15 * time.Second

// apiServerVersion reads the version the API server named by kubeconfig reports.
func apiServerVersion(ctx context.Context, run ToolRunner, kubeconfig string) (string, error) {
	if run == nil {
		run = runChildProcess
	}
	result := run(ctx, []string{"/usr/bin/kubectl", "--kubeconfig", kubeconfig, "--request-timeout=10s", "get", "--raw=/version"}, nil)
	if result.Err != nil || result.ExitStatus != 0 {
		return "", errors.New(toolFailure(result))
	}
	var observed struct {
		GitVersion string `json:"gitVersion"`
	}
	if err := json.Unmarshal(result.Stdout, &observed); err != nil {
		return "", fmt.Errorf("decode API server version: %w", err)
	}
	return observed.GitVersion, nil
}

// checkJoinSkew refuses a join that would start a kubelet the running control
// plane does not support. It asks the API server with the join's own restricted
// credentials, before anything on the node changes.
func (s *Server) checkJoinSkew(ctx context.Context, request *agentapi.BootstrapOperationRequest) error {
	// A retry of a pending external enrollment carries no credentials.
	kubeconfig := request.GetWorkerJoinMaterial().GetDiscoveryKubeconfig()
	if request.GetExternalWorker() {
		kubeconfig = request.GetBootstrapKubeconfig()
	}
	if len(kubeconfig) == 0 {
		return nil
	}
	file, err := os.CreateTemp("", "katl-join-kubeconfig-*")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	_, err = file.Write(kubeconfig)
	if err := errors.Join(err, file.Close()); err != nil {
		return err
	}

	ctx, cancel := context.WithTimeout(ctx, joinVersionTimeout)
	defer cancel()
	backoff := retry.NewBackoff(250*time.Millisecond, 2*time.Second)
	var observed error
	server, err := retry.Await(ctx, &backoff, func(ctx context.Context) (string, bool, error) {
		version, err := apiServerVersion(ctx, s.RunKubernetesStatus, file.Name())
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
