package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/katl-dev/katl/internal/installer/apivip"
	"gopkg.in/yaml.v3"
)

const (
	endpointAdvertiserUnit     = "katl-app-api-vip.service"
	endpointAdvertiserPathUnit = "katl-app-api-vip.path"
	endpointAdvertiserCommand  = "/usr/lib/katl/endpoint-advertiser/katl-endpoint-advertiser"
	managedEndpointIP          = "/usr/bin/ip"
	managedEndpointKubectl     = "/usr/bin/kubectl"
	// managedJoinRouteProtocol tags the join route, so that one left behind can
	// be removed without touching a route to the VIP that something else made.
	managedJoinRouteProtocol = "197"
)

type managedJoinEndpoint struct {
	VIP string
	API string
}

type managedJoinRoute struct {
	VIP     string
	NextHop string
	Device  string
}

func pauseManagedEndpoint(ctx context.Context, root string, run ToolRunner) (bool, error) {
	configured, err := managedEndpointConfigured(root)
	if err != nil || !configured {
		return false, err
	}
	if run == nil {
		return false, fmt.Errorf("endpoint lifecycle runner is not configured")
	}
	result := run(ctx, []string{"systemctl", "stop", endpointAdvertiserPathUnit}, nil)
	if result.Err != nil || result.ExitStatus != 0 {
		return false, fmt.Errorf("stop managed control-plane endpoint watcher: %s", toolFailure(result))
	}
	result = run(ctx, []string{"systemctl", "stop", endpointAdvertiserUnit}, nil)
	if result.Err != nil || result.ExitStatus != 0 {
		return false, fmt.Errorf("stop managed control-plane endpoint: %s", toolFailure(result))
	}
	result = run(ctx, []string{endpointAdvertiserCommand, "withdraw"}, nil)
	if result.Err != nil || result.ExitStatus != 0 {
		return false, fmt.Errorf("confirm managed control-plane endpoint withdrawal: %s", toolFailure(result))
	}
	return true, nil
}

func resumeManagedEndpoint(ctx context.Context, root string, run ToolRunner) error {
	configured, err := managedEndpointConfigured(root)
	if err != nil || !configured {
		return err
	}
	if run == nil {
		return fmt.Errorf("endpoint lifecycle runner is not configured")
	}
	result := run(ctx, []string{"systemctl", "start", endpointAdvertiserPathUnit}, nil)
	if result.Err != nil || result.ExitStatus != 0 {
		return fmt.Errorf("resume managed control-plane endpoint watcher: %s", toolFailure(result))
	}
	result = run(ctx, []string{"systemctl", "start", endpointAdvertiserUnit}, nil)
	if result.Err != nil || result.ExitStatus != 0 {
		return fmt.Errorf("resume managed control-plane endpoint: %s", toolFailure(result))
	}
	return nil
}

// suspendManagedEndpointForJoin keeps a joining control-plane node from
// capturing stable-endpoint traffic before its local API server exists.
func suspendManagedEndpointForJoin(ctx context.Context, root, discoveryPath string, run ToolRunner) (bool, *managedJoinRoute, error) {
	configured, err := managedEndpointConfigured(root)
	if err != nil || !configured {
		return false, nil, err
	}
	if _, err := pauseManagedEndpoint(ctx, root, run); err != nil {
		return false, nil, err
	}
	route, err := pinManagedEndpointForJoin(ctx, root, discoveryPath, run)
	if err != nil {
		return false, nil, errors.Join(err, resumeManagedEndpoint(ctx, root, run))
	}
	return true, route, nil
}

// pinManagedEndpointForJoin keeps kubeadm's use of the stable endpoint on the
// selected coordinator until the joining control plane has a healthy local API.
func pinManagedEndpointForJoin(ctx context.Context, root, discoveryPath string, run ToolRunner) (*managedJoinRoute, error) {
	endpoint, configured, err := managedJoinEndpointConfig(root)
	if err != nil || !configured {
		return nil, err
	}
	if run == nil {
		return nil, fmt.Errorf("endpoint lifecycle runner is not configured")
	}
	route, err := installManagedJoinRoute(ctx, root, discoveryPath, endpoint, run)
	if err != nil {
		return nil, err
	}
	result := run(ctx, []string{
		managedEndpointKubectl,
		"--kubeconfig", rootedRuntimePath(root, discoveryPath),
		"--server", endpoint.API,
		"--request-timeout=10s",
		"get", "--raw=/version",
	}, nil)
	if result.Err != nil || result.ExitStatus != 0 {
		cleanupErr := removeManagedJoinRoute(ctx, route, run)
		return nil, errors.Join(fmt.Errorf("verify managed control-plane endpoint through the join path: %s", toolFailure(result)), cleanupErr)
	}
	return route, nil
}

func installManagedJoinRoute(ctx context.Context, root, discoveryPath string, endpoint managedJoinEndpoint, run ToolRunner) (*managedJoinRoute, error) {
	discoveryHost, err := joinDiscoveryHost(root, discoveryPath)
	if err != nil {
		return nil, err
	}
	// An agent that stopped while kubeadm ran leaves its route, which would
	// make adding this one fail.
	if err := removeManagedJoinRoutes(ctx, run); err != nil {
		return nil, err
	}
	result := run(ctx, []string{managedEndpointIP, "-json", "route", "get", discoveryHost}, nil)
	if result.Err != nil || result.ExitStatus != 0 {
		return nil, fmt.Errorf("inspect init-node route for managed control-plane join: %s", toolFailure(result))
	}
	var routes []struct {
		Destination string `json:"dst"`
		Gateway     string `json:"gateway"`
		Device      string `json:"dev"`
	}
	if err := json.Unmarshal(result.Stdout, &routes); err != nil || len(routes) != 1 {
		return nil, fmt.Errorf("inspect init-node route for managed control-plane join: invalid ip route response")
	}
	// A gateway means the init node is already reached through the fabric. The
	// direct override is only needed when the fabric would hairpin the stable
	// endpoint back onto the joining node's own link.
	device := strings.TrimSpace(routes[0].Device)
	if strings.TrimSpace(routes[0].Gateway) != "" {
		return nil, nil
	}
	nextHop, err := netip.ParseAddr(strings.TrimSpace(routes[0].Destination))
	if err != nil {
		return nil, fmt.Errorf("inspect init-node route for managed control-plane join: direct route has no IP destination")
	}
	vip, err := netip.ParsePrefix(endpoint.VIP)
	if err != nil {
		return nil, fmt.Errorf("inspect managed control-plane endpoint route: invalid VIP prefix")
	}
	if vip.Addr().Is4() != nextHop.Is4() {
		return nil, nil
	}
	if device == "" {
		return nil, fmt.Errorf("inspect init-node route for managed control-plane join: direct route has no device")
	}
	route := &managedJoinRoute{VIP: endpoint.VIP, NextHop: nextHop.String(), Device: device}
	result = run(ctx, []string{managedEndpointIP, "route", "add", route.VIP, "via", route.NextHop, "dev", route.Device, "proto", managedJoinRouteProtocol}, nil)
	if result.Err != nil || result.ExitStatus != 0 {
		return nil, fmt.Errorf("install temporary managed control-plane join route: %s", toolFailure(result))
	}
	return route, nil
}

// removeManagedJoinRoutes removes every join route the host holds. Only the
// holder of the node mutation lock may call it.
func removeManagedJoinRoutes(ctx context.Context, run ToolRunner) error {
	var failures []error
	for _, family := range []string{"-4", "-6"} {
		result := run(ctx, []string{managedEndpointIP, family, "route", "flush", "proto", managedJoinRouteProtocol}, nil)
		if result.Err != nil || result.ExitStatus != 0 {
			failures = append(failures, fmt.Errorf("remove stale managed control-plane join route: %s", toolFailure(result)))
		}
	}
	return errors.Join(failures...)
}

func removeManagedJoinRoute(ctx context.Context, route *managedJoinRoute, run ToolRunner) error {
	if route == nil {
		return nil
	}
	result := run(ctx, []string{managedEndpointIP, "route", "del", route.VIP, "via", route.NextHop, "dev", route.Device}, nil)
	if result.Err != nil || result.ExitStatus != 0 {
		return fmt.Errorf("remove temporary managed control-plane join route: %s", toolFailure(result))
	}
	return nil
}

func joinDiscoveryHost(root, discoveryPath string) (string, error) {
	discoveryPath = strings.TrimSpace(discoveryPath)
	if !strings.HasPrefix(discoveryPath, "/run/katl/bootstrap-join/") || filepath.Base(discoveryPath) != "discovery.conf" {
		return "", fmt.Errorf("managed control-plane join requires an operation-scoped discovery kubeconfig")
	}
	data, err := os.ReadFile(rootedRuntimePath(root, discoveryPath))
	if err != nil {
		return "", fmt.Errorf("read managed control-plane join discovery kubeconfig: %w", err)
	}
	var config struct {
		Clusters []struct {
			Cluster struct {
				Server string `yaml:"server"`
			} `yaml:"cluster"`
		} `yaml:"clusters"`
	}
	if err := yaml.Unmarshal(data, &config); err != nil || len(config.Clusters) != 1 {
		return "", fmt.Errorf("read managed control-plane join discovery kubeconfig: expected one cluster")
	}
	server, err := url.Parse(strings.TrimSpace(config.Clusters[0].Cluster.Server))
	if err != nil || server.Scheme != "https" || server.Hostname() == "" {
		return "", fmt.Errorf("read managed control-plane join discovery kubeconfig: invalid HTTPS server")
	}
	return server.Hostname(), nil
}

func resumeManagedEndpointAfterJoin(ctx context.Context, root string, run ToolRunner) error {
	return resumeManagedEndpoint(ctx, root, run)
}

func managedJoinEndpointConfig(root string) (managedJoinEndpoint, bool, error) {
	configured, err := managedEndpointConfigured(root)
	if err != nil || !configured {
		return managedJoinEndpoint{}, false, err
	}
	file, err := os.Open(rootedRuntimePath(root, apivip.ConfigPath))
	if err != nil {
		return managedJoinEndpoint{}, false, fmt.Errorf("open managed control-plane endpoint configuration: %w", err)
	}
	object, decodeErr := apivip.Decode(file)
	closeErr := file.Close()
	if decodeErr != nil || closeErr != nil {
		return managedJoinEndpoint{}, false, errors.Join(decodeErr, closeErr)
	}
	config, err := apivip.Normalize(object.Spec)
	if err != nil {
		return managedJoinEndpoint{}, false, fmt.Errorf("normalize managed control-plane endpoint configuration: %w", err)
	}
	if config.VIPInterface.Kind != "dummy" {
		return managedJoinEndpoint{}, false, fmt.Errorf("managed control-plane join requires a Katl-owned dummy VIP interface, got %q", config.VIPInterface.Kind)
	}
	return managedJoinEndpoint{
		VIP: strings.TrimSpace(config.Endpoint.VIP),
		API: "https://" + net.JoinHostPort(config.Endpoint.Host, strconv.Itoa(config.Endpoint.Port)),
	}, true, nil
}

func managedEndpointConfigured(root string) (bool, error) {
	_, err := os.Stat(rootedRuntimePath(root, apivip.OwnershipEnabledPath))
	switch {
	case err == nil:
		return true, nil
	case errors.Is(err, os.ErrNotExist):
		return false, nil
	default:
		return false, fmt.Errorf("inspect managed control-plane endpoint: %w", err)
	}
}
