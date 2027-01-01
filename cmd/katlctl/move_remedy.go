package main

import (
	"errors"
	"fmt"
	"net/netip"
	"regexp"
	"strings"

	"github.com/katl-dev/katl/internal/bootstrap/inventory"
)

// This file owns the remedies of every refusal that sends the reader through a
// wipe and reinstall: a control plane or pinned-kubelet worker that cluster
// apply cannot move, and the last control plane that node wipe cannot remove.
// A remedy is built from the commands that work from the refused state, so the
// refusals cannot name different steps for the same topology.

// errNoSurvivingControlPlane means no other control plane can coordinate etcd
// maintenance for a node that would leave the cluster.
var errNoSurvivingControlPlane = errors.New("no surviving control-plane node can coordinate etcd maintenance")

// addressField is the cluster.yaml address field that an addressEdit sets.
type addressField uint8

const (
	editManagementAddress addressField = iota
	editKubernetesAddress
)

// addressEdit sets one address field of a node in cluster.yaml, which no
// command does.
type addressEdit struct {
	node    string
	field   addressField
	address inventory.HostPort
}

func (e addressEdit) String() string {
	if e.field == editKubernetesAddress {
		// kubernetes.address is a literal IP, so a DNS name stands for the
		// address the node answers at.
		if _, ok := e.address.Host.Addr(); !ok {
			return fmt.Sprintf("set nodes[].kubernetes.address of %s to the IP address %s now uses in cluster.yaml", e.node, e.node)
		}
		return fmt.Sprintf("set kubernetes.address of %s to %s in cluster.yaml", e.node, e.address.Host)
	}
	return fmt.Sprintf("set management.address of %s to %s in cluster.yaml", e.node, e.address.Host)
}

// remedyStep is one step of a remedy: a katlctl invocation, or an edit of
// cluster.yaml.
type remedyStep struct {
	// argv holds the arguments after "katlctl"; it is empty for an edit.
	argv []string
	edit *addressEdit
}

func commandStep(argv ...string) remedyStep { return remedyStep{argv: argv} }

// remedy is an ordered sequence of steps that succeeds from the refused state.
type remedy struct {
	// scope says what the remedy replaces.
	scope string
	steps []remedyStep
	// notes are facts that hold for the whole remedy.
	notes []string
}

// commands returns the katlctl invocations in order, without the edits.
func (r remedy) commands() [][]string {
	var commands [][]string
	for _, step := range r.steps {
		if len(step.argv) > 0 {
			commands = append(commands, step.argv)
		}
	}
	return commands
}

func (r remedy) String() string {
	var text strings.Builder
	text.WriteString(r.scope)
	for i, step := range r.steps {
		text.WriteString(fmt.Sprintf("\n  %d. ", i+1))
		if step.edit != nil {
			text.WriteString(step.edit.String())
			continue
		}
		text.WriteString("katlctl")
		for _, arg := range step.argv {
			text.WriteString(" " + shellWord(arg))
		}
	}
	for _, note := range r.notes {
		text.WriteString("\n  note: " + note)
	}
	return text.String()
}

var plainShellWord = regexp.MustCompile(`^[A-Za-z0-9_./:=@%+,-]+$`)

func shellWord(arg string) string {
	if plainShellWord.MatchString(arg) {
		return arg
	}
	return shellQuote(arg)
}

// refusalError is a refusal that carries its remedy for callers that run it.
type refusalError struct {
	message string
	remedy  remedy
}

func (e *refusalError) Error() string { return e.message }

// clusterShape is the part of a cluster's topology that decides a remedy.
type clusterShape struct {
	controlPlanes []string
	workers       []string
	// endpointDerived reports that controlPlaneEndpoint is not configured, so
	// it follows a control plane's address.
	endpointDerived bool
}

func clusterShapeOf(inv inventory.Inventory) clusterShape {
	shape := clusterShape{endpointDerived: inv.ControlPlaneEndpointDerived}
	for _, node := range inv.Nodes {
		switch node.SystemRole {
		case inventory.RoleControlPlane:
			shape.controlPlanes = append(shape.controlPlanes, node.Name)
		case inventory.RoleWorker:
			shape.workers = append(shape.workers, node.Name)
		}
	}
	return shape
}

// moveContext is what a refusal needs besides the move itself.
type moveContext struct {
	configPath string
	shape      clusterShape
	// pinned is the nodes[].kubernetes.address of the node that moves.
	pinned netip.Addr
}

const kubeconfigPlaceholder = "./kubeconfig"

func configArg(path string) string {
	if strings.TrimSpace(path) == "" {
		return "cluster.yaml"
	}
	return path
}

// pinEdit returns the edit that moves a kubernetes.address pin off the address
// a node leaves, or nil when the pin names another address or there is none.
// Both the single-node and the whole-cluster remedy place it after the wipe and
// before install apply, so the reinstalled node advertises its new address.
func pinEdit(node string, pin netip.Addr, left, movesTo inventory.HostPort) *addressEdit {
	if addr, ok := left.Host.Addr(); ok && pin.IsValid() && addr == pin {
		return &addressEdit{node: node, field: editKubernetesAddress, address: movesTo}
	}
	return nil
}

// kubernetesPin returns the nodes[].kubernetes.address of node, or the zero
// address when it is not pinned.
func kubernetesPin(inv inventory.Inventory, node string) netip.Addr {
	for _, n := range inv.Nodes {
		if n.Name == node {
			return n.KubernetesAddress
		}
	}
	return netip.Addr{}
}

// replaceNode wipes one node at the address it answers at now, reinstalls it
// where cluster.yaml places it, and joins it to the cluster that remains. A
// kubernetes.address pin on the address the node leaves would still name it
// after the reinstall, so the remedy moves the pin to the node's new address
// before the install.
func replaceNode(node, configPath string, answersAt, movesTo inventory.HostPort, pin netip.Addr) remedy {
	config := configArg(configPath)
	r := remedy{
		scope: fmt.Sprintf("replace %s alone; the rest of the cluster keeps running", node),
		steps: []remedyStep{
			commandStep("node", "wipe", node, "--config", config, "--endpoint", managementHost(answersAt), "--kubeconfig", kubeconfigPlaceholder, "--plan"),
			commandStep("node", "wipe", node, "--config", config, "--endpoint", managementHost(answersAt), "--kubeconfig", kubeconfigPlaceholder),
		},
	}
	if edit := pinEdit(node, pin, answersAt, movesTo); edit != nil {
		r.steps = append(r.steps, remedyStep{edit: edit})
	}
	r.steps = append(r.steps,
		commandStep("install", "apply", "--config", config, "--node", node),
		commandStep("node", "join", node, "--config", config),
	)
	return r
}

// replaceCluster wipes every node, reinstalls them all and bootstraps a new
// cluster. cluster wipe reaches each node at its management.address, so when
// moved is not nil, cluster.yaml holds the address moved.node answers at while
// the nodes are wiped, and its new address afterwards.
func replaceCluster(configPath string, shape clusterShape, moved *addressMove) remedy {
	config := configArg(configPath)
	r := remedy{scope: "replace the whole cluster, workers included: every node is wiped and reinstalled, and Kubernetes and etcd state is discarded"}
	if moved != nil {
		r.steps = append(r.steps, remedyStep{edit: &addressEdit{node: moved.node, address: moved.from}})
	}
	r.steps = append(r.steps,
		commandStep("cluster", "wipe", "--config", config, "--all", "--plan"),
		commandStep("cluster", "wipe", "--config", config, "--all"),
	)
	if moved != nil {
		r.steps = append(r.steps, remedyStep{edit: &addressEdit{node: moved.node, address: moved.to}})
		if edit := pinEdit(moved.node, moved.pin, moved.from, moved.to); edit != nil {
			r.steps = append(r.steps, remedyStep{edit: edit})
		}
	}
	r.steps = append(r.steps,
		commandStep("install", "apply", "--config", config),
		commandStep("context", "save", "--config", config),
		commandStep("cluster", "bootstrap", "--config", config),
	)
	if len(shape.workers) > 0 {
		r.notes = append(r.notes, fmt.Sprintf("workers %s are wiped and reinstalled with the control plane", strings.Join(shape.workers, ", ")))
	}
	return r
}

// recoverInPlace is the route that keeps a node whose generation activation
// failed: a corrected configuration staged for the next boot.
func recoverInPlace(node, configPath, endpoint string) remedy {
	apply := []string{"cluster", "apply", "--config", configArg(configPath), "--node", node, "--mode", "next-boot"}
	reboot := []string{"node", "reboot", node, "--config", configArg(configPath)}
	if endpoint != "" {
		apply = append(apply, "--endpoint", endpoint)
		reboot = append(reboot, "--endpoint", endpoint)
	}
	return remedy{
		scope: fmt.Sprintf("%s failed generation activation, which is repaired in place: remove the cause in cluster.yaml", node),
		steps: []remedyStep{{argv: apply}, {argv: reboot}},
	}
}

// addressMove is where a node answers now and where cluster.yaml places it.
type addressMove struct {
	node     string
	from, to inventory.HostPort
	// pin is the node's nodes[].kubernetes.address, if any.
	pin netip.Addr
}

func (m move) addressMove(pin netip.Addr) *addressMove {
	return &addressMove{node: m.from.candidate.node, from: m.from.candidate.endpoint, to: m.to, pin: pin}
}

// endpointNote warns that the cluster's API endpoint follows a control plane's
// address when spec.controlPlaneEndpoint is unset.
func endpointNote(node string, shape clusterShape, moveTo inventory.HostPort) string {
	if !shape.endpointDerived {
		return ""
	}
	return fmt.Sprintf("spec.controlPlaneEndpoint is unset, so the API endpoint is derived from %s's address and a reinstall at %s changes it for every node; set spec.controlPlaneEndpoint to a stable VIP or DNS name to keep one endpoint", node, moveTo.Host)
}

// moveRemedy returns the remedy for a refused move. A control plane that has
// another control plane is replaced alone, which needs that survivor for etcd
// and for the join. The only control plane has none, so the whole cluster is
// replaced.
func (m move) remedy(ctx moveContext) remedy {
	node := m.from.candidate.node
	answersAt := m.from.candidate.endpoint
	var r remedy
	switch {
	case m.from.candidate.role == inventory.RoleControlPlane && len(ctx.shape.controlPlanes) <= 1:
		r = replaceCluster(ctx.configPath, ctx.shape, m.addressMove(ctx.pinned))
	default:
		r = replaceNode(node, ctx.configPath, answersAt, m.to, ctx.pinned)
	}
	if m.from.candidate.role == inventory.RoleControlPlane {
		if note := endpointNote(node, ctx.shape, m.to); note != "" {
			r.notes = append(r.notes, note)
		}
	}
	return r
}

// refusePinnedKubeletMove and refuseControlPlaneMove are built by move.refuse.
func (m move) refusePinnedKubeletMove(ctx moveContext) error {
	node := m.from.candidate.node
	from, to := m.from.candidate.endpoint.Host.String(), m.to.Host.String()
	r := m.remedy(ctx)
	return &refusalError{
		remedy: r,
		message: fmt.Sprintf("refusing to move worker %s from %s to %s: nodes[].kubernetes.address pins its kubelet node IP to %s, and cluster apply cannot change it; restore management.address to %s, or %s; no node was changed",
			node, from, to, ctx.pinned, managementHost(m.from.candidate.endpoint), r),
	}
}

func (m move) refuseControlPlaneMove(ctx moveContext) error {
	node := m.from.candidate.node
	from, to := m.from.candidate.endpoint.Host.String(), m.to.Host.String()
	r := m.remedy(ctx)
	return &refusalError{
		remedy: r,
		message: fmt.Sprintf("refusing to move control-plane node %s from %s to %s: %s answers at %s, and Katl cannot change a control plane's advertise address, etcd peer URLs, serving certificate SANs, or a control-plane endpoint derived from its address; restore management.address to %s, or %s; no node was changed",
			node, from, to, node, managementHost(m.from.candidate.endpoint), managementHost(m.from.candidate.endpoint), r),
	}
}

// lastControlPlaneRefusal is the refusal to wipe the only control plane. Its
// remedy discards the whole cluster, because no other control plane can
// coordinate etcd removal or accept a join. moved is not nil when cluster.yaml
// already places the node at another address.
func lastControlPlaneRefusal(node, configPath string, shape clusterShape, moved *addressMove) error {
	r := replaceCluster(configPath, shape, moved)
	if moved != nil {
		if note := endpointNote(node, shape, moved.to); note != "" {
			r.notes = append(r.notes, note)
		}
	}
	return &refusalError{
		remedy: r,
		message: fmt.Sprintf("%s is the last control plane: wiping it alone would discard the cluster, and node join needs another ready control plane; to discard the cluster instead, %s",
			node, r),
	}
}
