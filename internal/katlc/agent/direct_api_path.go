package agent

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/katl-dev/katl/internal/bootstrap/inventory"
	"github.com/katl-dev/katl/internal/installer/kubeadmconfig"
	"gopkg.in/yaml.v3"
)

const (
	directAPIHostsMarker = "# katl-direct-control-plane"
	directAPINFT         = "/usr/sbin/nft"
	directAPINFTTable    = "katl_direct_api"
	directAPIMount       = "/usr/bin/mount"
	directAPIUnmount     = "/usr/bin/umount"
)

// directAPIPath is the temporary host state that sends the canonical
// control-plane endpoint to one API server's own address while kubeadm runs.
type directAPIPath struct {
	hostsPath    string
	hostsMounted bool
	nft          bool
}

func installDirectControlPlaneJoinPath(ctx context.Context, root, canonicalEndpoint, discoveryPath string, run ToolRunner) (*directAPIPath, error) {
	canonicalHost, canonicalPort, err := splitAPIEndpoint(canonicalEndpoint)
	if err != nil {
		return nil, fmt.Errorf("canonical control-plane endpoint: %w", err)
	}
	discoveryHost, discoveryPort, err := readJoinDiscoveryEndpoint(root, discoveryPath)
	if err != nil {
		return nil, err
	}
	discoveryAddress, err := resolveJoinAddress(ctx, discoveryHost)
	if err != nil {
		return nil, err
	}
	target := netip.AddrPortFrom(discoveryAddress, uint16(discoveryPort))
	return installDirectAPIPath(ctx, root, canonicalHost, canonicalPort, target, filepath.Dir(discoveryPath), run)
}

// installDirectControlPlaneInitPath points the canonical endpoint at this
// node's own API server: kubeadm v1.36.0 init reaches the API through the
// canonical endpoint, which need not resolve or route yet.
func installDirectControlPlaneInitPath(ctx context.Context, root, canonicalEndpoint, operationID string, run ToolRunner) (*directAPIPath, error) {
	// Without a canonical endpoint kubeadm uses this node's own address.
	if canonicalEndpoint == "" {
		return nil, nil
	}
	canonicalHost, canonicalPort, err := splitAPIEndpoint(canonicalEndpoint)
	if err != nil {
		return nil, fmt.Errorf("canonical control-plane endpoint: %w", err)
	}
	canonicalAddress, addressErr := netip.ParseAddr(canonicalHost)
	target, err := readInitAPIEndpoint(root, addressErr == nil && canonicalAddress.Is6())
	if err != nil {
		return nil, err
	}
	// A packet cannot be redirected across address families, and kubeadm from
	// v1.36.1 does not need the redirect.
	if addressErr == nil && canonicalAddress.Is4() != target.Addr().Is4() {
		return nil, nil
	}
	stateDir := filepath.Join("/run/katl/bootstrap-init", operationID)
	if err := os.MkdirAll(rootedRuntimePath(root, stateDir), 0o700); err != nil {
		return nil, fmt.Errorf("create direct control-plane path directory: %w", err)
	}
	return installDirectAPIPath(ctx, root, canonicalHost, canonicalPort, target, stateDir, run)
}

// readInitAPIEndpoint returns the address of the API server that the rendered
// init config creates. Without an advertise address kubeadm chooses one, and
// the API server also answers on loopback.
func readInitAPIEndpoint(root string, ipv6 bool) (netip.AddrPort, error) {
	data, err := os.ReadFile(rootedRuntimePath(root, kubeadmconfig.BootstrapInitConfigPath))
	if err != nil {
		return netip.AddrPort{}, fmt.Errorf("read kubeadm init config: %w", err)
	}
	address := netip.AddrFrom4([4]byte{127, 0, 0, 1})
	if ipv6 {
		address = netip.IPv6Loopback()
	}
	port := uint16(inventory.KubernetesPort)
	decoder := yaml.NewDecoder(bytes.NewReader(data))
	for {
		var document struct {
			Kind             string `yaml:"kind"`
			LocalAPIEndpoint struct {
				AdvertiseAddress string `yaml:"advertiseAddress"`
				BindPort         uint16 `yaml:"bindPort"`
			} `yaml:"localAPIEndpoint"`
		}
		if err := decoder.Decode(&document); errors.Is(err, io.EOF) {
			return netip.AddrPortFrom(address, port), nil
		} else if err != nil {
			return netip.AddrPort{}, fmt.Errorf("read kubeadm init config: %w", err)
		}
		if document.Kind != "InitConfiguration" {
			continue
		}
		if value := document.LocalAPIEndpoint.AdvertiseAddress; value != "" {
			if address, err = netip.ParseAddr(value); err != nil {
				return netip.AddrPort{}, fmt.Errorf("read kubeadm init config: localAPIEndpoint.advertiseAddress: %w", err)
			}
		}
		if document.LocalAPIEndpoint.BindPort != 0 {
			port = document.LocalAPIEndpoint.BindPort
		}
	}
}

// installDirectAPIPath keeps its hosts file in stateDir, a directory under
// /run that belongs to the operation.
func installDirectAPIPath(ctx context.Context, root, canonicalHost string, canonicalPort int, target netip.AddrPort, stateDir string, run ToolRunner) (*directAPIPath, error) {
	if run == nil {
		return nil, fmt.Errorf("direct control-plane path runner is required")
	}
	// An agent that stopped while kubeadm ran leaves its path installed, and a
	// hosts mount over it would survive this operation's cleanup.
	if err := removeDirectAPIPath(ctx, root, run); err != nil {
		return nil, fmt.Errorf("remove stale direct control-plane path: %w", err)
	}
	path := &directAPIPath{}
	sourceAddress, err := netip.ParseAddr(canonicalHost)
	if err != nil {
		if strings.ContainsAny(canonicalHost, " \t\r\n#") {
			return nil, fmt.Errorf("canonical control-plane endpoint host %q is invalid", canonicalHost)
		}
		hostsPath, err := mountDirectAPIHosts(ctx, root, stateDir, target.Addr().String()+" "+canonicalHost+" "+directAPIHostsMarker, run)
		if err != nil {
			return nil, err
		}
		path.hostsPath = hostsPath
		path.hostsMounted = true
		sourceAddress = target.Addr()
	}

	if sourceAddress == target.Addr() && canonicalPort == int(target.Port()) {
		return path, nil
	}
	if sourceAddress.Is4() != target.Addr().Is4() {
		cleanupErr := path.cleanup(ctx, root, run)
		return nil, errors.Join(fmt.Errorf("canonical and direct control-plane endpoints use different address families"), cleanupErr)
	}
	if err := runDirectAPINFT(ctx, run, "add", "table", "inet", directAPINFTTable); err != nil {
		cleanupErr := path.cleanup(ctx, root, run)
		return nil, errors.Join(fmt.Errorf("create direct control-plane redirect table: %w", err), cleanupErr)
	}
	path.nft = true
	commands := [][]string{
		{"add", "chain", "inet", directAPINFTTable, "output", "{ type nat hook output priority dstnat; policy accept; }"},
		{"add", "rule", "inet", directAPINFTTable, "output", nftAddressFamily(sourceAddress), "daddr", sourceAddress.String(), "tcp", "dport", strconv.Itoa(canonicalPort), "dnat", "to", target.String()},
	}
	for _, command := range commands {
		if err := runDirectAPINFT(ctx, run, command...); err != nil {
			cleanupErr := path.cleanup(ctx, root, run)
			return nil, errors.Join(fmt.Errorf("configure direct control-plane redirect: %w", err), cleanupErr)
		}
	}
	return path, nil
}

func (path *directAPIPath) cleanup(ctx context.Context, root string, run ToolRunner) error {
	if path == nil {
		return nil
	}
	var err error
	if path.nft {
		if run == nil {
			err = errors.Join(err, fmt.Errorf("remove direct control-plane redirect: runner is required"))
		} else if cleanupErr := runDirectAPINFT(ctx, run, "destroy", "table", "inet", directAPINFTTable); cleanupErr != nil {
			err = errors.Join(err, fmt.Errorf("remove direct control-plane redirect: %w", cleanupErr))
		}
	}
	if path.hostsMounted {
		if unmountErr := unmountDirectAPIHosts(ctx, root, run); unmountErr != nil {
			err = errors.Join(err, unmountErr)
		} else {
			path.hostsMounted = false
		}
	}
	if path.hostsPath != "" && !path.hostsMounted {
		if cleanupErr := os.Remove(path.hostsPath); cleanupErr != nil && !errors.Is(cleanupErr, os.ErrNotExist) {
			err = errors.Join(err, fmt.Errorf("remove direct control-plane hosts file: %w", cleanupErr))
		} else {
			path.hostsPath = ""
		}
	}
	return err
}

// removeDirectAPIPath removes whatever direct path the host holds, whichever
// operation installed it. Only the holder of the node mutation lock may call it.
func removeDirectAPIPath(ctx context.Context, root string, run ToolRunner) error {
	var err error
	if destroyErr := runDirectAPINFT(ctx, run, "destroy", "table", "inet", directAPINFTTable); destroyErr != nil {
		err = fmt.Errorf("remove direct control-plane redirect: %w", destroyErr)
	}
	// Each unmount removes the top mount only, and only Katl's hosts files
	// carry the marker.
	for {
		data, readErr := os.ReadFile(rootedRuntimePath(root, "/etc/hosts"))
		if errors.Is(readErr, os.ErrNotExist) {
			return err
		}
		if readErr != nil {
			return errors.Join(err, fmt.Errorf("read hosts file: %w", readErr))
		}
		if !bytes.Contains(data, []byte(directAPIHostsMarker)) {
			return err
		}
		if unmountErr := unmountDirectAPIHosts(ctx, root, run); unmountErr != nil {
			return errors.Join(err, unmountErr)
		}
	}
}

func unmountDirectAPIHosts(ctx context.Context, root string, run ToolRunner) error {
	result := run(ctx, []string{directAPIUnmount, rootedRuntimePath(root, "/etc/hosts")}, func(int) {})
	if result.Err != nil || result.ExitStatus != 0 {
		return fmt.Errorf("unmount direct control-plane hosts file: %s", toolFailure(result))
	}
	return nil
}

func mountDirectAPIHosts(ctx context.Context, root, stateDir, entry string, run ToolRunner) (string, error) {
	target := rootedRuntimePath(root, "/etc/hosts")
	data, err := os.ReadFile(target)
	if err != nil {
		return "", fmt.Errorf("read hosts file for direct control-plane path: %w", err)
	}
	output := directAPIHostsData(data, entry)
	hostsPath := rootedRuntimePath(root, filepath.Join(stateDir, "hosts"))
	if err := os.WriteFile(hostsPath, output, 0o600); err != nil {
		return "", fmt.Errorf("write direct control-plane hosts file: %w", err)
	}
	// The bind mount keeps the immutable runtime untouched and scopes the
	// canonical-name override to this kubeadm operation.
	result := run(ctx, []string{directAPIMount, "--bind", hostsPath, target}, func(int) {})
	if result.Err != nil || result.ExitStatus != 0 {
		removeErr := os.Remove(hostsPath)
		if errors.Is(removeErr, os.ErrNotExist) {
			removeErr = nil
		}
		return "", errors.Join(fmt.Errorf("mount direct control-plane hosts file: %s", toolFailure(result)), removeErr)
	}
	return hostsPath, nil
}

func directAPIHostsData(data []byte, entry string) []byte {
	var output bytes.Buffer
	for len(data) > 0 {
		line := data
		if index := bytes.IndexByte(data, '\n'); index >= 0 {
			line = data[:index+1]
			data = data[index+1:]
		} else {
			data = nil
		}
		if !bytes.Contains(line, []byte(directAPIHostsMarker)) {
			_, _ = output.Write(line)
		}
	}
	if entry != "" {
		if output.Len() > 0 && output.Bytes()[output.Len()-1] != '\n' {
			_ = output.WriteByte('\n')
		}
		_, _ = output.WriteString(entry)
		_ = output.WriteByte('\n')
	}
	return output.Bytes()
}

func splitAPIEndpoint(endpoint string) (string, int, error) {
	host, portText, err := net.SplitHostPort(strings.TrimSpace(endpoint))
	if err != nil || strings.TrimSpace(host) == "" {
		return "", 0, fmt.Errorf("endpoint %q must include a host and port", endpoint)
	}
	port, err := strconv.Atoi(portText)
	if err != nil || port < 1 || port > 65535 {
		return "", 0, fmt.Errorf("endpoint %q has an invalid port", endpoint)
	}
	return host, port, nil
}

func readJoinDiscoveryEndpoint(root, discoveryPath string) (string, int, error) {
	discoveryPath = strings.TrimSpace(discoveryPath)
	if !strings.HasPrefix(discoveryPath, "/run/katl/bootstrap-join/") || filepath.Base(discoveryPath) != "discovery.conf" {
		return "", 0, fmt.Errorf("direct control-plane join requires an operation-scoped discovery kubeconfig")
	}
	data, err := os.ReadFile(rootedRuntimePath(root, discoveryPath))
	if err != nil {
		return "", 0, fmt.Errorf("read direct control-plane join discovery kubeconfig: %w", err)
	}
	var config struct {
		Clusters []struct {
			Cluster struct {
				Server string `yaml:"server"`
			} `yaml:"cluster"`
		} `yaml:"clusters"`
	}
	if err := yaml.Unmarshal(data, &config); err != nil || len(config.Clusters) != 1 {
		return "", 0, fmt.Errorf("read direct control-plane join discovery kubeconfig: expected one cluster")
	}
	server, err := url.Parse(strings.TrimSpace(config.Clusters[0].Cluster.Server))
	if err != nil || server.Scheme != "https" || server.Hostname() == "" {
		return "", 0, fmt.Errorf("read direct control-plane join discovery kubeconfig: invalid HTTPS server")
	}
	return splitAPIEndpoint(server.Host)
}

func resolveJoinAddress(ctx context.Context, host string) (netip.Addr, error) {
	if address, err := netip.ParseAddr(host); err == nil {
		return address, nil
	}
	addresses, err := net.DefaultResolver.LookupNetIP(ctx, "ip", host)
	if err != nil {
		return netip.Addr{}, fmt.Errorf("resolve direct control-plane join endpoint %q: %w", host, err)
	}
	if len(addresses) == 0 {
		return netip.Addr{}, fmt.Errorf("resolve direct control-plane join endpoint %q: no addresses", host)
	}
	return addresses[0].Unmap(), nil
}

func runDirectAPINFT(ctx context.Context, run ToolRunner, args ...string) error {
	argv := slices.Concat([]string{directAPINFT}, args)
	result := run(ctx, argv, func(int) {})
	if result.Err != nil || result.ExitStatus != 0 {
		return fmt.Errorf("%s", toolFailure(result))
	}
	return nil
}

func nftAddressFamily(address netip.Addr) string {
	if address.Is4() {
		return "ip"
	}
	return "ip6"
}
