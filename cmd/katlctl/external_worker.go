package main

import (
	"context"
	"fmt"
	"io"
	"os"

	"github.com/katl-dev/katl/internal/bootstrap/cluster"
	"github.com/katl-dev/katl/internal/bootstrap/inventory"
	"github.com/katl-dev/katl/internal/installer/configbundle"
)

var runAgentExternalWorkerJoin = cluster.RunAgentExternalWorkerJoin

func runExternalNodeJoin(ctx context.Context, opts nodeJoinOptions, inv inventory.Inventory, target inventory.Node, stdout, stderr io.Writer) error {
	if opts.coordinator != "" {
		return fmt.Errorf("--coordinator is not used for an external control plane; provide --bootstrap-kubeconfig")
	}
	plan, err := planNodeJoin(ctx, opts, target, inv.ControlPlaneEndpoint, stderr)
	if err != nil {
		return err
	}
	result := "unchanged"
	switch plan.action {
	case joinFinish:
		if err := finishNodeJoin(ctx, opts.configPath, target, plan.enrollment != nil, plan.enrollment.GetOperationId(), stderr); err != nil {
			return err
		}
		result = "joined"
	case joinSubmit:
		var bootstrap []byte
		if opts.bootstrapKubeconfig != "" {
			bootstrap, err = os.ReadFile(opts.bootstrapKubeconfig)
			if err != nil {
				return fmt.Errorf("read bootstrap kubeconfig: %w", err)
			}
		}
		configuration, err := loadNodeConfiguration(ctx, opts.configPath, configbundle.PlanningInputs{Nodes: []string{target.Name}}, newExtensionAdmitter(ctx, stderr, nil))
		if err != nil {
			return err
		}
		inv = configuration.Inventory
		inv.Nodes, err = selectConfigNodes(inv.Nodes, []string{target.Name})
		if err != nil {
			return err
		}
		inv.Nodes[0].Address, inv.Nodes[0].EnrollmentID, inv.Nodes[0].MachineID = target.Address, target.EnrollmentID, target.MachineID
		ctx, err = managementContextForNode(ctx, opts.configPath, target.Name)
		if err != nil {
			return err
		}
		deps := agentBootstrapDependencies(configuration.ClusterName)
		deps.Actor = "katlctl node join"
		deps.Progress = func(progress cluster.AgentBootstrapProgress) {
			if progress.Phase != "" {
				phase := progress.Phase
				switch phase {
				case "start-external-kubelet":
					phase = "requesting-client-certificate"
				case "post-kubeadm-health":
					phase = "waiting-for-node-readiness"
				case "configure-local-api-access":
					phase = "resuming-enrollment"
				}
				_, _ = fmt.Fprintf(stderr, "node join node=%s step=%s status=running\n", target.Name, phase)
			}
		}
		_, _ = fmt.Fprintf(stderr, "node join node=%s control-plane=external status=started\nWaiting for kubelet certificate approval; inspect 'kubectl get csr' on the external cluster if this step remains pending.\n", target.Name)
		joined, err := runAgentExternalWorkerJoin(ctx, cluster.Request{Inventory: inv, ClusterName: configuration.ClusterName}, target.Name, bootstrap, deps)
		if err != nil {
			return fmt.Errorf("join %s: %w; inspect 'katlctl node status %s --config %s' and 'kubectl get csr', then retry the same join", target.Name, err, target.Name, opts.configPath)
		}
		if err := finishNodeJoin(ctx, opts.configPath, target, plan.enrollment != nil, joinOperationID(joined, target.Name), stderr); err != nil {
			return err
		}
		result = "joined"
	}
	return writeNodeJoinResult(stdout, opts.output, target.Name, result, plan.enrollment.GetState() == "none" && result == "unchanged")
}
