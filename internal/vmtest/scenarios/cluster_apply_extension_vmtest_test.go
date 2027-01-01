package scenarios

import (
	"context"
	"encoding/json"
	"fmt"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/katl-dev/katl/internal/installer/configbundle"
	"github.com/katl-dev/katl/internal/installer/manifest"
	"github.com/katl-dev/katl/internal/installer/systemextensionbundle"
	"github.com/katl-dev/katl/internal/vmtest"
)

// runLiveExtensionKeepsKubelet installs, updates and removes a daemon extension
// on a joined node through cluster apply, which must leave the node's kubelet
// process and Kubernetes payload mount alone. source is the configuration that
// the cluster runs, and it is what the node runs again on return.
func runLiveExtensionKeepsKubelet(t *testing.T, ctx context.Context, katlctl katlctlRunner, dir string, source configbundle.SourceConfig, planning configbundle.PlanningInputs, node vmtest.RunningInstalledRuntimeNode, address string) error {
	t.Helper()
	client, err := vmtest.DialAgent(ctx, node.VSock.GuestCID, node.VSock.Port, node.Result.Artifacts.VSockTranscript)
	if err != nil {
		return err
	}
	defer client.Close()
	host, err := netip.ParseAddr(address)
	if err != nil {
		return err
	}
	if err := vmtest.WaitManagementEndpoint(ctx, node.Name, netip.AddrPortFrom(host, 9443), time.Minute); err != nil {
		return err
	}
	status, err := readAgentNodeStatus(ctx, node.Name, address)
	if err != nil {
		return err
	}
	extension := vmtest.ServeLiveExtension(t, ctx, vmtest.NewGuestControl(node.Result, client), status.GetCurrentGenerationId())
	// The helper restarts the management agent.
	if err := vmtest.WaitManagementEndpoint(ctx, node.Name, netip.AddrPortFrom(host, 9443), time.Minute); err != nil {
		return err
	}

	// A compiled configuration judges its v3 extensions against the image that
	// it names. Applying it does not install that image.
	planning.KatlosImage = manifest.KatlosImage{
		LocalRef:         "images/katlos-install.squashfs",
		SHA256:           strings.Repeat("0", 64),
		SizeBytes:        1,
		Version:          extension.Target.Version,
		Architecture:     extension.Target.Architecture,
		RuntimeInterface: extension.Target.RuntimeInterface,
		Role:             "install",
	}

	read := func(argv ...string) (string, error) {
		result, err := runNodeCommand(ctx, node, argv, 32<<10)
		if err == nil && result.ExitStatus != 0 {
			err = commandErrorDetail(result)
		}
		if err != nil {
			return "", fmt.Errorf("%s: %w", strings.Join(argv, " "), err)
		}
		return strings.TrimSpace(string(result.Stdout)), nil
	}
	kubernetes := func() (string, error) {
		process, err := read("systemctl", "show", "--property=MainPID", "--value", "kubelet.service")
		if err != nil {
			return "", err
		}
		if process == "0" {
			return "", fmt.Errorf("kubelet has no running process")
		}
		mount, err := read("findmnt", "--noheadings", "--output", "ID,SOURCE", "--mountpoint", "/run/katl/kubernetes")
		if err != nil {
			return "", err
		}
		return "kubelet process " + process + ", payload mount " + mount, nil
	}
	want, err := kubernetes()
	if err != nil {
		return err
	}

	var daemon string
	for _, step := range []struct{ name, bundle string }{
		{"extension-install", extension.Bundles[0]},
		{"extension-update", extension.Bundles[1]},
		{"extension-removal", ""},
	} {
		selections := []configbundle.SourceSystemExtension{}
		if step.bundle != "" {
			selections = append(selections, configbundle.SourceSystemExtension{
				Bundle: step.bundle,
				Units:  []manifest.SystemExtensionUnit{{Name: extension.Unit, Enable: true}},
			})
		}
		desired := source
		desired.Spec.Nodes = slices.Clone(source.Spec.Nodes)
		for i := range desired.Spec.Nodes {
			if desired.Spec.Nodes[i].Name == node.Name {
				desired.Spec.Nodes[i].SystemExtensions = configbundle.Some(selections)
			}
		}
		data, err := yaml.Marshal(desired)
		if err != nil {
			return err
		}
		sourcePath := filepath.Join(dir, step.name+"-cluster.yaml")
		if err := os.WriteFile(sourcePath, data, 0o600); err != nil {
			return err
		}
		config := filepath.Join(dir, step.name+".katlcfg")
		if _, err := configbundle.WriteArchive(config, configbundle.BuildRequest{
			Context: ctx, SourcePath: sourcePath, Planning: planning,
			ResolveSystemExtension: func(ctx context.Context, request systemextensionbundle.ResolveRequest) (systemextensionbundle.Resolved, error) {
				request.Client = extension.Client
				return systemextensionbundle.Resolve(ctx, request)
			},
		}); err != nil {
			return err
		}

		stdout, stderr, err := runProofKatlctl(ctx, katlctl, dir, step.name, "cluster", "apply", "--config", config, "--node", node.Name, "-o", "json")
		if err != nil {
			return fmt.Errorf("%s: %w: %s", step.name, err, stderr)
		}
		var report struct {
			Result         string `json:"result"`
			RebootRequired bool   `json:"rebootRequired"`
		}
		if err := json.Unmarshal(stdout, &report); err != nil {
			return err
		}
		if report.Result != "succeeded" || report.RebootRequired {
			return fmt.Errorf("%s did not apply live: %s", step.name, stdout)
		}
		got, err := kubernetes()
		if err != nil {
			return fmt.Errorf("%s: %w", step.name, err)
		}
		if got != want {
			return fmt.Errorf("%s left %s, want %s", step.name, got, want)
		}

		// The daemon shows that the change took effect on the running node.
		if step.bundle == "" {
			state, err := read("systemctl", "show", "--property=ActiveState", "--value", extension.Unit)
			if err != nil {
				return err
			}
			if state != "inactive" {
				return fmt.Errorf("%s leaves %s %s", step.name, extension.Unit, state)
			}
			continue
		}
		process, err := read("systemctl", "show", "--property=MainPID", "--value", extension.Unit)
		if err != nil {
			return err
		}
		if process == "0" || process == daemon {
			return fmt.Errorf("%s runs %s as process %s, want a new one", step.name, extension.Unit, process)
		}
		daemon = process
	}
	return nil
}
