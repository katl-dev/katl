package vmtest

import (
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

const katldevMetadata = `<vmtest xmlns="https://katlos.io/xmlns/vmtest/1">katl/katldev-world/dev-world-1</vmtest>`

func vmtestMetadataFor(lease string) string {
	if lease == "" {
		return `<vmtest xmlns="https://katlos.io/xmlns/vmtest/1">katl/vmtest</vmtest>`
	}
	return `<vmtest xmlns="https://katlos.io/xmlns/vmtest/1" lease="` + lease + `" run="r">katl/vmtest</vmtest>`
}

func TestSweepReapsKilledRun(t *testing.T) {
	fake := newFakeLibvirt(t)
	leases := useRunLeaseDir(t)
	live, killed := filepath.Join(leases, "live"), filepath.Join(leases, "killed")
	startLeaseHolder(t, live)
	holder := startLeaseHolder(t, killed)

	for _, run := range []struct{ name, lease string }{{"live", live}, {"killed", killed}} {
		fake.addDomain(t, "domain-"+run.name, vmtestMetadataFor(run.lease), "net-"+run.name)
		fake.addNetwork(t, OwnedNetwork{Name: "net-" + run.name, Owner: vmtestMetadata, Lease: run.lease, CIDR: "10.200.1.0/24", Gateway: "10.200.1.1"})
	}
	// A domain that names no lease has no owner to ask, and objects another tool
	// owns.
	fake.addDomain(t, "domain-leaseless", vmtestMetadataFor(""), "default")
	fake.addDomain(t, "domain-katldev", katldevMetadata, "default")
	fake.addNetwork(t, OwnedNetwork{Name: "net-katldev", Owner: "katl/katldev-world/dev-world-1", CIDR: "10.200.3.0/24", Gateway: "10.200.3.1"})

	if err := holder.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	_ = holder.Wait()
	if err := sweep(context.Background(), fake.virsh(), io.Discard); err != nil {
		t.Fatal(err)
	}

	if got, want := fake.objects(t, "domains"), []string{"domain-katldev", "domain-leaseless", "domain-live"}; !slices.Equal(got, want) {
		t.Fatalf("domains = %v, want %v", got, want)
	}
	if got, want := fake.objects(t, "networks"), []string{"net-katldev", "net-live"}; !slices.Equal(got, want) {
		t.Fatalf("networks = %v, want %v", got, want)
	}
}

// A run holds its lease for as long as it lives, which can be minutes while it
// waits for the build lock, so the lease must outlast garbage collections in
// the holder. A holder whose file nothing refers to loses the lock when the
// runtime collects the file, and a sweep then removes a live run's objects.
func TestLeaseHolderKeepsLeaseThroughGarbageCollection(t *testing.T) {
	lease := filepath.Join(useRunLeaseDir(t), "live")
	holder := startLeaseHolder(t, lease)

	holder.collectGarbage(t)

	held, err := leaseHeld(lease)
	if err != nil {
		t.Fatal(err)
	}
	if !held {
		t.Error("the lease was free after the holder collected garbage, so a sweep would remove the live run's objects")
	}
}

func TestSweepKeepsObjectsOfMissingLease(t *testing.T) {
	// A run under another private /tmp writes its lease at this path, but out
	// of this sandbox's sight, so a lease that looks missing may be live.
	missing := filepath.Join(useRunLeaseDir(t), "unseen")
	fake := newFakeLibvirt(t)
	fake.addDomain(t, "unseen", vmtestMetadataFor(missing), "net-unseen")
	fake.addNetwork(t, OwnedNetwork{Name: "net-unseen", Owner: vmtestMetadata, Lease: missing, CIDR: "10.200.1.0/24", Gateway: "10.200.1.1"})

	if err := sweep(context.Background(), fake.virsh(), io.Discard); err != nil {
		t.Fatal(err)
	}

	if got := fake.objects(t, "domains"); !slices.Equal(got, []string{"unseen"}) {
		t.Fatalf("domains = %v, want the domain of the unseen lease kept", got)
	}
	if got := fake.objects(t, "networks"); !slices.Equal(got, []string{"net-unseen"}) {
		t.Fatalf("networks = %v, want the network of the unseen lease kept", got)
	}
}

func TestSweepRemovesFreeLeasesNoObjectNames(t *testing.T) {
	leases := useRunLeaseDir(t)
	live := filepath.Join(leases, "live")
	startLeaseHolder(t, live)
	finished := finishedLease(t, leases, "finished")
	stuck := finishedLease(t, leases, "stuck")
	idle := finishedLease(t, leases, "idle")
	fake := newFakeLibvirt(t)
	for name, lease := range map[string]string{"live": live, "finished": finished, "stuck": stuck} {
		fake.addDomain(t, "domain-"+name, vmtestMetadataFor(lease), "default")
	}
	// The stuck run's domain cannot be removed, so its lease must stay for a
	// later sweep to judge it.
	virsh := func(ctx context.Context, args ...string) ([]byte, error) {
		if args[0] == "undefine" && args[1] == "domain-stuck" {
			return nil, errors.New("error: operation failed")
		}
		return fake.virsh()(ctx, args...)
	}

	if err := sweep(context.Background(), virsh, io.Discard); err != nil {
		t.Fatal(err)
	}

	for _, gone := range []string{finished, idle} {
		if _, err := os.Lstat(gone); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("free lease %s that no object names survived the sweep: %v", gone, err)
		}
	}
	for _, kept := range []string{live, stuck} {
		if _, err := os.Lstat(kept); err != nil {
			t.Errorf("lease %s, which a process holds or an object still names, was removed: %v", kept, err)
		}
	}
}

func TestSweepKeepsHeldLeaseNoObjectNames(t *testing.T) {
	leases := useRunLeaseDir(t)
	held := filepath.Join(leases, "held")
	startLeaseHolder(t, held)

	if err := sweep(context.Background(), newFakeLibvirt(t).virsh(), io.Discard); err != nil {
		t.Fatal(err)
	}

	if _, err := os.Lstat(held); err != nil {
		t.Errorf("lease a process holds was removed because no object names it: %v", err)
	}
}

func TestSweepKeepsObjectsOfLeasesOutsideLeaseDir(t *testing.T) {
	// A run from an older checkout keeps its lease in its run directory, which
	// a sandboxed run cannot see; a lease that looks missing there may be live.
	useRunLeaseDir(t)
	fake := newFakeLibvirt(t)
	elsewhere := filepath.Join(t.TempDir(), "katl-vmtest", "old-run", "lease")
	fake.addDomain(t, "old-run", vmtestMetadataFor(elsewhere), "net-old-run")
	fake.addNetwork(t, OwnedNetwork{Name: "net-old-run", Owner: vmtestMetadata, Lease: elsewhere, CIDR: "10.200.1.0/24", Gateway: "10.200.1.1"})

	if err := sweep(context.Background(), fake.virsh(), io.Discard); err != nil {
		t.Fatal(err)
	}

	if got := fake.objects(t, "domains"); !slices.Equal(got, []string{"old-run"}) {
		t.Fatalf("domains = %v, want the old run's domain kept", got)
	}
	if got := fake.objects(t, "networks"); !slices.Equal(got, []string{"net-old-run"}) {
		t.Fatalf("networks = %v, want the old run's network kept", got)
	}
}

func TestSweepToleratesObjectsRemovedMidSweep(t *testing.T) {
	// A second sweeper removes objects between this sweep's listing and its
	// removal, which must neither fail the sweep nor the scenario.
	fake := newFakeLibvirt(t)
	gone := finishedLease(t, useRunLeaseDir(t), "removed")
	fake.addDomain(t, "vanishing", vmtestMetadataFor(gone), "net-vanishing")
	fake.addNetwork(t, OwnedNetwork{Name: "net-vanishing", Owner: vmtestMetadata, Lease: gone, CIDR: "10.200.1.0/24", Gateway: "10.200.1.1"})
	fake.addDomain(t, "stays", vmtestMetadataFor(gone), "net-stays")
	fake.vanishAfterMetadata(t, "vanishing", "net-vanishing")
	var stderr strings.Builder

	if err := sweep(context.Background(), fake.virsh(), &stderr); err != nil {
		t.Fatalf("sweep() error = %v", err)
	}

	if strings.Contains(stderr.String(), "failed") {
		t.Fatalf("sweep reported a failure for an object that was already gone: %s", stderr.String())
	}
	if got := fake.objects(t, "domains"); len(got) != 0 {
		t.Fatalf("domains = %v, want none: the other domain is still swept", got)
	}
	if got := fake.objects(t, "networks"); len(got) != 0 {
		t.Fatalf("networks = %v, want none", got)
	}
}

func TestSweepContinuesAfterRemovalFailure(t *testing.T) {
	fake := newFakeLibvirt(t)
	gone := finishedLease(t, useRunLeaseDir(t), "removed")
	fake.addDomain(t, "first", vmtestMetadataFor(gone), "default")
	fake.addDomain(t, "second", vmtestMetadataFor(gone), "default")
	// Undefining the first fails for a reason other than being gone.
	virsh := func(ctx context.Context, args ...string) ([]byte, error) {
		if args[0] == "undefine" && args[1] == "first" {
			return nil, errors.New("error: operation failed")
		}
		return fake.virsh()(ctx, args...)
	}
	var stderr strings.Builder

	if err := sweep(context.Background(), virsh, &stderr); err != nil {
		t.Fatalf("sweep() error = %v, want removal failures only logged", err)
	}

	if got := fake.objects(t, "domains"); !slices.Equal(got, []string{"first"}) {
		t.Fatalf("domains = %v, want only the one that failed to remove", got)
	}
	if !strings.Contains(stderr.String(), "first") {
		t.Fatalf("sweep did not report the failure: %q", stderr.String())
	}
}

func TestLeaseHeldDoesNotReapOddLeasePaths(t *testing.T) {
	dir := useRunLeaseDir(t)
	fifo := filepath.Join(dir, "fifo")
	if err := unix.Mkfifo(fifo, 0o600); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(dir, "target")
	if err := os.WriteFile(target, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "link")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	for name, path := range map[string]string{"fifo": fifo, "symlink": link} {
		t.Run(name, func(t *testing.T) {
			fake := newFakeLibvirt(t)
			fake.addDomain(t, "odd", vmtestMetadataFor(path), "default")
			done := make(chan error, 1)
			go func() { done <- sweep(context.Background(), fake.virsh(), io.Discard) }()

			select {
			case err := <-done:
				if err != nil {
					t.Fatal(err)
				}
			case <-time.After(10 * time.Second):
				t.Fatal("sweep hung on the lease path")
			}

			if got := fake.objects(t, "domains"); !slices.Equal(got, []string{"odd"}) {
				t.Fatalf("domains = %v, want the domain kept: a lease path that is not a regular file is not a free lease", got)
			}
		})
	}
}

// useRunLeaseDir gives the test its own host coordination directory and
// returns the lease directory in it.
func useRunLeaseDir(t *testing.T) string {
	t.Helper()
	useHostStateDir(t)
	dir := runLeaseDir()
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	return dir
}

// useHostStateDir gives the test its own host coordination directory, in
// place of any paths that a surrounding vmtest run passes.
func useHostStateDir(t *testing.T) {
	t.Helper()
	t.Setenv("KATL_VMTEST_HOST_STATE_DIR", t.TempDir())
	t.Setenv(runLeaseDirEnv, "")
	t.Setenv(networkLockEnv, "")
}

// finishedLease creates the lease file of a run that has ended: it exists and
// no process holds it.
func finishedLease(t *testing.T, dir, name string) string {
	t.Helper()
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// ownedScenarioWorld returns a world with a held run lease, fake libvirt, and
// fixed host admission inputs.
func ownedScenarioWorld(t *testing.T) (World, fakeLibvirt) {
	t.Helper()
	t.Setenv(admissionDirEnv, t.TempDir())
	t.Setenv(admissionVCPUsEnv, "8")
	t.Setenv(admissionMemoryEnv, "40000")
	t.Setenv(admissionTimeoutEnv, "")
	useHostMemory(t, 64<<10, 48<<10)
	fake := newFakeLibvirt(t)
	world := testWorld(t)
	world.Lease = filepath.Join(useRunLeaseDir(t), world.RunID)
	startLeaseHolder(t, world.Lease)
	world.Libvirt.URI = "qemu:///fixture"
	return world, fake
}

func TestScenarioReservesPlannedAddresses(t *testing.T) {
	world, fake := ownedScenarioWorld(t)
	scenario := world.NewScenario(t, "reserve", Nodes(2))
	network := scenario.World.Network.Name
	if network == world.Network.Name {
		t.Fatalf("scenario shares the world network %q", network)
	}
	if got, want := fake.objects(t, "networks"), []string{network}; !slices.Equal(got, want) {
		t.Fatalf("networks = %v, want %v", got, want)
	}
	if !fake.active(network) {
		t.Fatalf("network %s is not running", network)
	}

	cp := scenario.NewNode(t, NodeSpec{Name: "cp-1", Role: ControlPlane})
	worker := scenario.NewNode(t, NodeSpec{Name: "worker-1", Role: Worker})
	if cp.Network != network || cp.VMNetwork().Name != network || cp.VMNetwork().MAC != cp.MACAddress {
		t.Fatalf("node attaches to %+v, want network %s with its MAC", cp.VMNetwork(), network)
	}
	want := map[string]string{cp.MACAddress: cp.Address, worker.MACAddress: worker.Address}
	assertReservations(t, fake, network, want)

	moved, err := scenario.ReassignAddress("worker-1", "")
	if err != nil {
		t.Fatal(err)
	}
	if moved.Address == worker.Address {
		t.Fatalf("reassignment kept %s", moved.Address)
	}
	want[worker.MACAddress] = moved.Address
	assertReservations(t, fake, network, want)

	if err := scenario.ConfirmAddress("worker-1", moved.Address); err != nil {
		t.Fatal(err)
	}
	assertReservations(t, fake, network, want)

	scenario.Release()
	if got := fake.objects(t, "networks"); len(got) != 0 {
		t.Fatalf("networks after release = %v, want none", got)
	}
}

// assertReservations checks the running network and its persistent definition,
// which libvirt updates separately.
func assertReservations(t *testing.T, fake fakeLibvirt, network string, want map[string]string) {
	t.Helper()
	lower := map[string]string{}
	for mac, address := range want {
		lower[strings.ToLower(mac)] = address
	}
	if got := fake.reservations(t, network); !maps.Equal(got, lower) {
		t.Fatalf("live reservations = %v, want %v", got, lower)
	}
	if got := fake.configReservations(t, network); !maps.Equal(got, lower) {
		t.Fatalf("persistent reservations = %v, want %v", got, lower)
	}
}

func TestScenarioReleaseKeepsNetworkOfPreservedDomain(t *testing.T) {
	world, fake := ownedScenarioWorld(t)
	scenario := world.NewScenario(t, "preserved")
	network := scenario.World.Network.Name
	fake.addDomain(t, "debug", vmtestMetadataFor(world.Lease), network)
	fake.addDomain(t, "other-run", vmtestMetadataFor(filepath.Join(t.TempDir(), "other")), network)
	fake.addDomain(t, "elsewhere", vmtestMetadataFor(world.Lease), "default")

	scenario.Release()

	if got := fake.objects(t, "networks"); !slices.Equal(got, []string{network}) {
		t.Fatalf("networks = %v, want %s kept for the preserved domain", got, network)
	}
}

func TestScenarioNetworkRejectsForeignOwner(t *testing.T) {
	world, fake := ownedScenarioWorld(t)
	name := "katl-" + world.RunID + "-foreign"
	foreignLease := filepath.Join(t.TempDir(), "other")
	startLeaseHolder(t, foreignLease)
	fake.addNetwork(t, OwnedNetwork{Name: name, Owner: vmtestMetadata, Lease: foreignLease, CIDR: "10.200.9.0/24", Gateway: "10.200.9.1"})

	before := fake.reservations(t, name)

	scenario, err := world.PlanScenario("foreign")

	if err == nil {
		t.Fatalf("PlanScenario() reused a network of another lease: %+v", scenario.World.Network)
	}
	if !strings.Contains(err.Error(), "refusing to manage libvirt network "+name) {
		t.Fatalf("PlanScenario() error = %v, want the ownership refusal", err)
	}
	if got := fake.objects(t, "networks"); !slices.Equal(got, []string{name}) {
		t.Fatalf("networks = %v, want the foreign network untouched", got)
	}
	if fake.active(name) {
		t.Fatalf("foreign network %s was started", name)
	}
	if got := fake.reservations(t, name); !maps.Equal(got, before) || len(fake.configReservations(t, name)) != 0 {
		t.Fatalf("foreign network reservations changed: live %v, config %v", got, fake.configReservations(t, name))
	}
}

func TestPlanScenarioRefusesPlannedID(t *testing.T) {
	world, fake := ownedScenarioWorld(t)
	first := world.NewScenario(t, "shared")
	node := first.NewNode(t, NodeSpec{Name: "cp-1", Role: ControlPlane})
	want := map[string]string{node.MACAddress: node.Address}

	second, err := world.PlanScenario("shared")

	if !errors.Is(err, ErrScenarioPlanned) {
		t.Fatalf("PlanScenario() = %+v, %v, want ErrScenarioPlanned", second, err)
	}
	// The refused planner leaves the first scenario's reservations alone.
	assertReservations(t, fake, first.World.Network.Name, want)
}

func TestPlanScenarioRefusesIDOfPreservedDomain(t *testing.T) {
	world, fake := ownedScenarioWorld(t)
	first := world.NewScenario(t, "preserved-id")
	first.NewNode(t, NodeSpec{Name: "cp-1", Role: ControlPlane})
	fake.addDomain(t, "cp-1", vmtestMetadataFor(world.Lease), first.World.Network.Name)
	first.Release()

	second, err := world.PlanScenario("preserved-id")

	if !errors.Is(err, ErrScenarioPlanned) {
		t.Fatalf("PlanScenario() = %+v, %v, want a refusal while a preserved domain holds the network", second, err)
	}
}

func TestCreateNetworkConcurrentPicksDistinctSubnets(t *testing.T) {
	// Two names whose preferred subnet is the same race for one /24 unless
	// choosing and defining are serialised.
	var names []string
	seen := map[string]string{}
	for i := 0; len(names) == 0; i++ {
		name := fmt.Sprintf("katl-run-%d", i)
		cidr, _, err := ChooseNetworkCIDR(name, nil)
		if err != nil {
			t.Fatal(err)
		}
		if other, ok := seen[cidr]; ok {
			names = []string{other, name}
		}
		seen[cidr] = name
	}
	fake := newFakeLibvirt(t)
	t.Setenv("FAKE_DEFINE_DELAY", "0.2")
	lock := filepath.Join(t.TempDir(), "networks")

	networks := make([]OwnedNetwork, len(names))
	errs := make([]error, len(names))
	var wg sync.WaitGroup
	for i, name := range names {
		wg.Add(1)
		go func() {
			defer wg.Done()
			networks[i], errs[i] = createNetwork(context.Background(), fake.virsh(), lock, OwnedNetwork{Name: name, Owner: vmtestMetadata, Lease: "/l/" + name}, filepath.Join(t.TempDir(), "network.xml"))
		}()
	}
	wg.Wait()

	for _, err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	if networks[0].CIDR == networks[1].CIDR {
		t.Fatalf("concurrent networks share subnet %s", networks[0].CIDR)
	}
}

func TestCreateNetworkRetriesRefusedSubnet(t *testing.T) {
	fake := newFakeLibvirt(t)
	_, preferredGateway, err := ChooseNetworkCIDR("katl-run-1-retry", nil)
	if err != nil {
		t.Fatal(err)
	}
	fake.failStartOn(t, preferredGateway)

	network, err := createNetwork(context.Background(), fake.virsh(), filepath.Join(t.TempDir(), "networks"), OwnedNetwork{Name: "katl-run-1-retry", Owner: vmtestMetadata, Lease: "/l/retry"}, filepath.Join(t.TempDir(), "network.xml"))
	if err != nil {
		t.Fatal(err)
	}

	if network.Gateway == preferredGateway {
		t.Fatalf("network kept the subnet that libvirt refused: %s", network.CIDR)
	}
	if got := fake.objects(t, "networks"); !slices.Equal(got, []string{"katl-run-1-retry"}) || !fake.active("katl-run-1-retry") {
		t.Fatalf("networks = %v, active = %v; want one running network", got, fake.active("katl-run-1-retry"))
	}
}

func TestCreateNetworkGivesUpAfterRefusals(t *testing.T) {
	fake := newFakeLibvirt(t)
	// Every /24 the chooser can return is refused.
	for i := 0; i < 8*256; i++ {
		fake.failStartOn(t, fmt.Sprintf("10.%d.%d.1", 200+i/256, i%256))
	}

	_, err := createNetwork(context.Background(), fake.virsh(), filepath.Join(t.TempDir(), "networks"), OwnedNetwork{Name: "katl-run-1-refused", Owner: vmtestMetadata, Lease: "/l/refused"}, filepath.Join(t.TempDir(), "network.xml"))

	if err == nil || !strings.Contains(err.Error(), "tun0") {
		t.Fatalf("createNetwork() error = %v, want the libvirt refusal", err)
	}
	if got := fake.objects(t, "networks"); len(got) != 0 {
		t.Fatalf("refused network left defined: %v", got)
	}
}

// The dynamic DHCP range is the only place dnsmasq hands out addresses, so a
// guest without a reservation never receives one that Katl planned.
func TestPlannedAddressesAvoidDynamicRange(t *testing.T) {
	for _, cidr := range []string{"10.200.4.0/24", "10.200.8.0/26", "10.200.8.0/22"} {
		t.Run(cidr, func(t *testing.T) {
			_, subnet, err := net.ParseCIDR(cidr)
			if err != nil {
				t.Fatal(err)
			}
			gateway := uint32ToIP(ipToUint32(subnet.IP) + 1).String()
			world := World{Network: WorldNetwork{CIDR: cidr, Gateway: gateway}}
			data, err := OwnedNetwork{Name: "n", Owner: vmtestMetadata, CIDR: cidr, Gateway: gateway}.XML()
			if err != nil {
				t.Fatal(err)
			}
			var doc struct {
				Ranges []struct {
					Start string `xml:"start,attr"`
					End   string `xml:"end,attr"`
				} `xml:"ip>dhcp>range"`
			}
			if err := xml.Unmarshal([]byte(data), &doc); err != nil || len(doc.Ranges) != 1 {
				t.Fatalf("rendered ranges = %+v, %v", doc.Ranges, err)
			}
			start, end := ipToUint32(net.ParseIP(doc.Ranges[0].Start)), ipToUint32(net.ParseIP(doc.Ranges[0].End))

			leased := map[string]bool{}
			planned := 0
			for {
				address, err := firstAvailableAddress(world, leased)
				if err != nil {
					break
				}
				value := ipToUint32(net.ParseIP(address))
				if (value >= start && value <= end) || address == gateway || !subnet.Contains(net.ParseIP(address)) {
					t.Fatalf("planned address %s collides with the dynamic range %s-%s, the gateway, or leaves %s", address, doc.Ranges[0].Start, doc.Ranges[0].End, cidr)
				}
				if value == ipToUint32(subnet.IP) || value == broadcast(subnet) {
					t.Fatalf("planned address %s is the network or broadcast address of %s", address, cidr)
				}
				leased[address] = true
				planned++
			}
			if planned == 0 {
				t.Fatal("no address can be planned")
			}
			for address := start; address <= end; address++ {
				if err := validateRequestedAddress(world, nil, uint32ToIP(address).String()); err == nil {
					t.Fatalf("requested address %s in the dynamic range was accepted", uint32ToIP(address))
				}
			}
			if err := validateRequestedAddress(world, nil, uint32ToIP(start-1).String()); err != nil {
				t.Fatalf("address just below the dynamic range was rejected: %v", err)
			}
		})
	}
}

func TestPlannedAddressesSplitOfSlash24(t *testing.T) {
	world := World{Network: WorldNetwork{CIDR: "10.200.4.0/24", Gateway: "10.200.4.1"}}
	leased := map[string]bool{}

	first, err := firstAvailableAddress(world, leased)
	if err != nil {
		t.Fatal(err)
	}
	// Reservable .2 through .191, with the gateway .1 excluded, so 190 nodes.
	count, last := 0, ""
	for {
		address, err := firstAvailableAddress(world, leased)
		if err != nil {
			break
		}
		leased[address] = true
		count, last = count+1, address
	}

	if first != "10.200.4.2" || last != "10.200.4.191" || count != 190 {
		t.Fatalf("planned %d addresses from %s to %s, want 190 from 10.200.4.2 to 10.200.4.191", count, first, last)
	}
	for _, address := range []string{"10.200.4.0", "10.200.4.1", "10.200.4.192", "10.200.4.254", "10.200.4.255"} {
		if err := validateRequestedAddress(world, nil, address); err == nil {
			t.Fatalf("requested address %s was accepted", address)
		}
	}
	if err := validateRequestedAddress(world, nil, "10.200.4.191"); err != nil {
		t.Fatalf("last reservable address was rejected: %v", err)
	}
}

func TestOwnedNetworkXMLRunOwnership(t *testing.T) {
	got, err := OwnedNetwork{Name: "katl-run-1-a", Owner: "katl/vmtest", Lease: "/runs/1/lease", Run: "run-1", CIDR: "10.200.4.0/24", Gateway: "10.200.4.1"}.XML()
	if err != nil {
		t.Fatal(err)
	}
	want := `<network>
  <name>katl-run-1-a</name>
  <metadata>
    <vmtest xmlns="https://katlos.io/xmlns/vmtest/1" lease="/runs/1/lease" run="run-1">katl/vmtest</vmtest>
  </metadata>
  <forward mode="nat"></forward>
  <ip address="10.200.4.1" prefix="24">
    <dhcp>
      <range start="10.200.4.192" end="10.200.4.254">
        <lease expiry="0"></lease>
      </range>
    </dhcp>
  </ip>
  <options xmlns="http://libvirt.org/schemas/network/dnsmasq/1.0">
    <option value="log-dhcp"></option>
  </options>
</network>
`
	if got != want {
		t.Fatalf("XML =\n%s\nwant\n%s", got, want)
	}
}

func TestReleaseRunNetworksOwnsOnlyLeasedNetworks(t *testing.T) {
	fake := newFakeLibvirt(t)
	lease := filepath.Join(t.TempDir(), "lease")
	add := func(name, owner, lease string) {
		fake.addNetwork(t, OwnedNetwork{Name: name, Owner: owner, Lease: lease, CIDR: "10.200.1.0/24", Gateway: "10.200.1.1"})
	}
	add("katl-run-1-idle", vmtestMetadata, lease)
	add("katl-run-1-preserved", vmtestMetadata, lease)
	fake.addDomain(t, "debug", vmtestMetadataFor(lease), "katl-run-1-preserved")
	add("katl-dev-world-1", "katl/katldev-world/dev-world-1", "")
	add("katl-run-1-leaseless", vmtestMetadata, "")

	names := []string{"katl-run-1-idle", "katl-run-1-preserved", "katl-dev-world-1", "katl-run-1-leaseless", "missing"}
	if err := ReleaseRunNetworks(context.Background(), "qemu:///fixture", names, io.Discard); err != nil {
		t.Fatal(err)
	}

	want := []string{"katl-dev-world-1", "katl-run-1-leaseless", "katl-run-1-preserved"}
	if got := fake.objects(t, "networks"); !slices.Equal(got, want) {
		t.Fatalf("networks = %v, want %v", got, want)
	}
}
