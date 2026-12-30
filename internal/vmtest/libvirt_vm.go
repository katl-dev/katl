package vmtest

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/creack/pty"

	"github.com/katl-dev/katl/internal/devstorage"
	"github.com/katl-dev/katl/internal/retry"
)

type VMBoot struct {
	UKI           string
	ISO           string
	DiskFirst     bool
	Kernel        string
	Initrd        string
	CommandLine   []string
	EFITree       string
	EFIImage      string
	Image         string
	ImageFormat   DiskFormat
	ImageSnapshot bool
	ImageSerial   string
	// ImageWithoutSerial attaches the image with no serial, like a virtual disk
	// that reports no hardware identity.
	ImageWithoutSerial bool
}

type VMConfig struct {
	Boot           VMBoot
	EFIDiskImage   bool
	PreseedDir     string
	PreseedImage   string
	MediaRunner    DiskRunner
	CommandPath    string
	VirshPath      string
	ImageTool      string
	LibvirtURI     string
	LibvirtNetwork string
	OVMFCode       string
	OVMFVars       string
	PreserveNVRAM  bool
	// TPM attaches an emulated TPM 2.0.
	TPM               *TPM
	KVM               KVMPolicy
	RAMMiB            int
	CPUs              int
	Phase             string
	Expect            string
	Timeout           time.Duration
	SerialIdleTimeout time.Duration
	PollInterval      time.Duration
	Network           VMNetworkConfig
	HostForwards      []HostForward
	SerialHooks       []SerialHook
	// HandoffHooks need Network.Address, the reserved address of the installer.
	HandoffHooks     []HandoffHook
	VSock            VSockConfig
	Agent            AgentControlConfig
	DomainMetadata   string
	PersistentSerial bool
	// Graphics gives the domain a VGA display and a localhost VNC server, so a
	// screenshot shows the virtual console an operator sees on a monitor.
	Graphics        bool
	HotplugPCISlots int

	// notifyPort is the host vsock port of the runner's notify listener. Zero
	// leaves the guest without the vmm.notify_socket credential.
	notifyPort uint32

	// agentAfterReboot says this domain first boots something without the
	// agent, so the wait starts at that boot's shutdown.
	agentAfterReboot bool
}

type SerialHook struct {
	Name   string
	Signal string
	Run    func(context.Context, SerialHookEvent) error
}

type SerialHookEvent struct {
	Result     Result
	Config     VMConfig
	Plan       VMPlan
	SerialText string

	vm *VMHandle
}

type VMNetworkMode string

const (
	VMNetworkUser VMNetworkMode = "user"
)

type VMNetworkConfig struct {
	Mode VMNetworkMode
	MAC  string
	// Name is the libvirt network the VM attaches to.
	Name string
	// Address is the address the network's DHCP reservation gives the VM.
	// When set, a VM that starts on another address fails.
	Address           string
	ExtraDisconnected bool
	// LinkDown holds the primary interface down from domain definition, so
	// the guest never sees a carrier.
	LinkDown bool
}

// attach returns network with the name, MAC and address of n; its mode and link
// flags stay.
func (n VMNetworkConfig) attach(network VMNetworkConfig) VMNetworkConfig {
	network.Name = n.Name
	network.MAC = n.MAC
	network.Address = n.Address
	return network
}

type HostForward struct {
	HostPort  int
	GuestPort int
}

type VSockConfig struct {
	Enabled  bool
	GuestCID uint32
	Port     uint32
}

type VSockPlan struct {
	Enabled  bool   `json:"enabled,omitempty"`
	GuestCID uint32 `json:"guestCid,omitempty"`
	Port     uint32 `json:"port,omitempty"`
	Device   string `json:"device,omitempty"`
}

type AgentControlConfig struct {
	RequireHealth bool
}

const defaultSerialIdleTimeout = 45 * time.Second

type VMPlan struct {
	CommandPath    string
	VirshPath      string
	Args           []string
	Accel          string
	DomainName     string
	MACAddress     string
	DomainXML      string
	DomainXMLFile  string
	LibvirtURI     string
	LibvirtNetwork string
	SerialLog      string
	CommandFile    string
	OVMFVars       string
	OVMFVarsSource string
	EFITree        string
	EFIImage       string
	PreseedImage   string
	PreseedDir     string
	DomainDisks    []libvirtDisk
	VSock          VSockPlan
	NotifyPort     uint32
	NotifyLog      string
}

type VMExecutor interface {
	Run(ctx context.Context, name string, args []string, serial io.Writer) error
}

type AgentHealthClient interface {
	Health(ctx context.Context) error
	Close() error
}

type ExecVMExecutor struct {
	TempDir string
}

func (e ExecVMExecutor) Run(ctx context.Context, name string, args []string, serial io.Writer) error {
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Stdout = serial
	cmd.Stderr = serial
	if e.TempDir != "" {
		if err := os.MkdirAll(e.TempDir, 0o755); err != nil {
			return err
		}
		cmd.Env = append(os.Environ(), "TMPDIR="+e.TempDir)
	}
	return cmd.Run()
}

type LibvirtVMExecutor struct {
	TempDir           string
	VirshPath         string
	URI               string
	DomainName        string
	DomainXMLFile     string
	PollInterval      time.Duration
	CleanupTimeout    time.Duration
	PreserveOnFailure bool
	PreserveNVRAM     bool
	// PreserveTPM keeps the TPM state when the domain is undefined.
	PreserveTPM    bool
	Preservation   *DomainPreservation
	captureFailure func(context.Context, uint32)
	runVirsh       func(context.Context, ...string) (string, error)
	// cycle is shared by copies of the executor. It is nil for executors
	// whose domain cannot be power cycled.
	cycle *domainCycle
	// console is shared by copies of the executor. It is nil for executors
	// that cannot type at their domain's console.
	console *consoleInput
}

// consoleInput is the terminal input of the current console session.
type consoleInput struct {
	mu     sync.Mutex
	master *os.File
}

// domainCycle records power cycles of a running domain, so that Run can tell a
// requested hard power-off from the guest stopping on its own.
type domainCycle struct {
	mu        sync.Mutex
	begun     int
	cutting   bool
	restarted chan struct{}
}

func newDomainCycle() *domainCycle {
	return &domainCycle{restarted: make(chan struct{}, 1)}
}

func (c *domainCycle) count() int {
	if c == nil {
		return 0
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.begun
}

// interrupted reports whether a power cycle began after observed cycles had
// begun, or is still between power-off and start. A domain state read before
// that cannot show that the guest stopped by itself.
func (c *domainCycle) interrupted(observed int) bool {
	if c == nil {
		return false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.cutting || c.begun != observed
}

func (c *domainCycle) restartedSignal() <-chan struct{} {
	if c == nil {
		return nil
	}
	return c.restarted
}

func (c *domainCycle) begin() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.begun++
	c.cutting = true
}

func (c *domainCycle) end(restarted bool) {
	c.mu.Lock()
	c.cutting = false
	c.mu.Unlock()
	if restarted {
		select {
		case c.restarted <- struct{}{}:
		default:
		}
	}
}

// powerCycle destroys the domain without a guest shutdown and starts it again
// with the same disks and firmware variables. It returns the vsock CID of the
// new boot, which libvirt may assign anew.
func (e LibvirtVMExecutor) powerCycle(ctx context.Context) (uint32, error) {
	if e.cycle == nil {
		return 0, fmt.Errorf("libvirt domain %q cannot be power cycled", e.DomainName)
	}
	e.cycle.begin()
	restarted := false
	defer func() { e.cycle.end(restarted) }()
	if err := e.virsh(ctx, "destroy", e.DomainName); err != nil {
		return 0, fmt.Errorf("power off libvirt domain %q: %w", e.DomainName, err)
	}
	if err := e.virsh(ctx, "start", e.DomainName); err != nil {
		return 0, fmt.Errorf("start libvirt domain %q after power off: %w", e.DomainName, err)
	}
	restarted = true
	return e.liveGuestCID(ctx)
}

type DomainPreservation struct {
	Preserved bool
	Reason    string
}

var (
	errVMRunComplete = errors.New("vmtest VM run complete")
	errVMRunFailed   = errors.New("vmtest VM run failed")
)

// qemuWakeInterval is how often a running domain's QEMU is woken. QEMU 10.2
// and later can lose a wakeup of its io_uring main loop. A guest waiting for an
// emulated TPM's answer then spins, for up to ten minutes before firmware
// output, until something else wakes QEMU. domstate does not, because libvirt
// answers it without asking QEMU.
// https://gitlab.com/qemu-project/qemu/-/issues/4581
const qemuWakeInterval = 2 * time.Second

func (e LibvirtVMExecutor) Run(ctx context.Context, _ string, _ []string, serial io.Writer) (runErr error) {
	if e.TempDir != "" {
		if err := os.MkdirAll(e.TempDir, 0o755); err != nil {
			return err
		}
	}
	if err := e.virsh(ctx, "define", e.DomainXMLFile); err != nil {
		return fmt.Errorf("define libvirt domain %q: %w", e.DomainName, err)
	}
	defined := true
	started := false
	defer func() {
		if defined && !e.preserveDomain(ctx, runErr, started) {
			args := []string{"undefine", e.DomainName}
			if e.PreserveNVRAM {
				args = append(args, "--keep-nvram")
			} else {
				args = append(args, "--nvram")
			}
			if e.PreserveTPM {
				args = append(args, "--keep-tpm")
			}
			_ = e.cleanupVirsh(args...)
		}
	}()
	if err := e.virsh(ctx, "start", e.DomainName); err != nil {
		return fmt.Errorf("start libvirt domain %q: %w", e.DomainName, err)
	}
	started = true
	var guestCID uint32
	defer func() {
		cause := context.Cause(ctx)
		if e.captureFailure != nil && (errors.Is(cause, errVMRunFailed) || errors.Is(cause, context.DeadlineExceeded)) {
			// The tap and vsock session are only available while the domain is live.
			e.captureFailure(context.WithoutCancel(ctx), guestCID)
		}
		if started && !e.preserveDomain(ctx, runErr, started) {
			_ = e.cleanupVirsh("destroy", e.DomainName)
		}
	}()
	if report := cidReporter(ctx); report != nil {
		cid, err := e.liveGuestCID(ctx)
		if err != nil {
			return err
		}
		guestCID = cid
		report(cid)
	}
	startConsole := func() (<-chan error, context.CancelFunc, error) {
		consoleCtx, stop := context.WithCancel(ctx)
		done, err := e.startConsoleCapture(consoleCtx, serial)
		if err != nil {
			stop()
			return nil, nil, err
		}
		return done, stop, nil
	}
	consoleDone, stopConsole, err := startConsole()
	if err != nil {
		return err
	}
	// The console session ends with the domain, so each power cycle needs a new one.
	cyclesHandled := e.cycle.count()
	defer func() {
		stopConsole()
		if consoleDone != nil {
			select {
			case <-consoleDone:
			case <-time.After(e.cleanupTimeout()):
			}
		}
	}()
	interval := e.PollInterval
	if interval <= 0 {
		interval = 250 * time.Millisecond
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	var woken time.Time
	for {
		observedCycles := e.cycle.count()
		state, err := e.virshOutput(ctx, "domstate", e.DomainName)
		if err == nil {
			switch strings.TrimSpace(state) {
			case "shut off":
				if e.cycle.interrupted(observedCycles) {
					break
				}
				if consoleDone != nil {
					select {
					case <-consoleDone:
						consoleDone = nil
					case <-time.After(e.cleanupTimeout()):
					}
				}
				return nil
			case "crashed":
				return errors.New("libvirt domain crashed")
			}
		}
		if err == nil && time.Since(woken) >= qemuWakeInterval {
			queryCtx, cancel := context.WithTimeout(ctx, blockStatsTimeout)
			// Only reaching the QEMU monitor matters. The query fails while
			// the domain is off between power cycles.
			_, _ = e.blockStats(queryCtx)
			cancel()
			woken = time.Now()
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case err, ok := <-consoleDone:
			if !ok {
				consoleDone = nil
				continue
			}
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if e.cycle.count() != cyclesHandled {
				consoleDone = nil
				continue
			}
			if err != nil && e.awaitStop(ctx, cyclesHandled, interval) != nil {
				if ctx.Err() != nil {
					return ctx.Err()
				}
				return fmt.Errorf("libvirt console capture for %q exited: %w", e.DomainName, err)
			}
			consoleDone = nil
		case <-e.cycle.restartedSignal():
			stopConsole()
			if consoleDone != nil {
				select {
				case <-consoleDone:
				case <-time.After(e.cleanupTimeout()):
				}
			}
			cyclesHandled = e.cycle.count()
			stopConsole = func() {}
			if consoleDone, stopConsole, err = startConsole(); err != nil {
				stopConsole = func() {}
				return err
			}
		case <-ticker.C:
		}
	}
}

// awaitStop waits until the domain state shows that the domain stopped, or a
// power cycle after cycles supersedes the console session. A console ends with
// its domain, possibly before libvirt reports the stop, so its exit alone does
// not show whether the console was lost. The caller classifies the state.
func (e LibvirtVMExecutor) awaitStop(ctx context.Context, cycles int, interval time.Duration) error {
	ctx, cancel := context.WithTimeout(ctx, e.cleanupTimeout())
	defer cancel()
	backoff := retry.NewBackoff(interval, interval)
	_, err := retry.Await(ctx, &backoff, func(ctx context.Context) (struct{}, bool, error) {
		// An unreadable state is empty and shows no stop yet.
		state, _ := e.virshOutput(ctx, "domstate", e.DomainName)
		state = strings.TrimSpace(state)
		return struct{}{}, state == "shut off" || state == "crashed" || e.cycle.interrupted(cycles), nil
	}, nil)
	return err
}

// reportsGuestCID marks executors that report the libvirt-allocated vsock CID
// through the callback carried by the Run context.
func (LibvirtVMExecutor) reportsGuestCID() {}

type cidReporterKey struct{}

func withCIDReporter(ctx context.Context, report func(cid uint32)) context.Context {
	return context.WithValue(ctx, cidReporterKey{}, report)
}

func cidReporter(ctx context.Context) func(cid uint32) {
	report, _ := ctx.Value(cidReporterKey{}).(func(cid uint32))
	return report
}

// liveGuestCID reads the vsock CID libvirt assigned to the started domain.
func (e LibvirtVMExecutor) liveGuestCID(ctx context.Context) (uint32, error) {
	output, err := e.virshOutput(ctx, "dumpxml", e.DomainName)
	if err != nil {
		return 0, fmt.Errorf("read vsock CID of libvirt domain %q: %w", e.DomainName, err)
	}
	var doc struct {
		VSock *domainVSock `xml:"devices>vsock"`
	}
	if err := xml.Unmarshal([]byte(output), &doc); err != nil {
		return 0, fmt.Errorf("parse libvirt domain %q XML: %w", e.DomainName, err)
	}
	if doc.VSock == nil || doc.VSock.CID.Address == 0 {
		return 0, fmt.Errorf("libvirt domain %q has no vsock CID", e.DomainName)
	}
	return doc.VSock.CID.Address, nil
}

func (e LibvirtVMExecutor) preserveDomain(ctx context.Context, runErr error, started bool) bool {
	if !e.PreserveOnFailure || runErr == nil || !started {
		e.recordPreservation(false, "")
		return false
	}
	if errors.Is(context.Cause(ctx), errVMRunComplete) {
		e.recordPreservation(false, "")
		return false
	}
	stateCtx, cancel := context.WithTimeout(context.Background(), e.cleanupTimeout())
	defer cancel()
	state, err := e.virshOutput(stateCtx, "domstate", e.DomainName)
	if err != nil {
		e.recordPreservation(false, "libvirt domain state could not be confirmed: "+err.Error())
		return false
	}
	switch strings.TrimSpace(state) {
	case "running", "paused", "idle", "in shutdown", "pmsuspended":
		e.recordPreservation(true, "debug-on-failure preserved live libvirt domain")
		return true
	default:
		e.recordPreservation(false, "libvirt domain is not live: "+strings.TrimSpace(state))
		return false
	}
}

func (e LibvirtVMExecutor) recordPreservation(preserved bool, reason string) {
	if e.Preservation == nil {
		return
	}
	if preserved || e.Preservation.Reason == "" {
		e.Preservation.Preserved = preserved
		e.Preservation.Reason = reason
	}
}

func (e LibvirtVMExecutor) cleanupVirsh(args ...string) error {
	ctx, cancel := context.WithTimeout(context.Background(), e.cleanupTimeout())
	defer cancel()
	return e.virsh(ctx, args...)
}

func (e LibvirtVMExecutor) cleanupTimeout() time.Duration {
	timeout := e.CleanupTimeout
	if timeout <= 0 {
		timeout = 5 * time.Second
	}
	return timeout
}

func (e LibvirtVMExecutor) virsh(ctx context.Context, args ...string) error {
	_, err := e.virshOutput(ctx, args...)
	return err
}

func (e LibvirtVMExecutor) virshOutput(ctx context.Context, args ...string) (string, error) {
	if e.runVirsh != nil {
		return e.runVirsh(ctx, args...)
	}
	cmd := e.virshCommand(ctx, args...)
	output, err := cmd.CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("%s %s: %w: %s", cmd.Path, strings.Join(cmd.Args[1:], " "), err, strings.TrimSpace(string(output)))
	}
	return string(output), nil
}

func (e LibvirtVMExecutor) startConsoleCapture(ctx context.Context, serial io.Writer) (<-chan error, error) {
	if serial == nil {
		return nil, nil
	}
	cmd := e.virshCommand(ctx, "console", e.DomainName, "--force")
	cmd.Stdout = serial
	cmd.Stderr = serial
	// Only this process owns the master. Closing it on exit also disconnects
	// virsh's terminal input if the test process dies without cleanup.
	// The lock is held across the start, so that a caller who has already seen
	// the session's output finds its terminal.
	if e.console != nil {
		e.console.mu.Lock()
	}
	master, err := pty.Start(cmd)
	if e.console != nil {
		e.console.master = master
		e.console.mu.Unlock()
	}
	if err != nil {
		return nil, fmt.Errorf("start libvirt console capture for %q: %w", e.DomainName, err)
	}
	done := make(chan error, 1)
	go func() {
		err := cmd.Wait()
		e.console.forget(master)
		_ = master.Close()
		done <- err
		close(done)
	}()
	return done, nil
}

// forget drops master, unless a newer session has replaced it.
func (c *consoleInput) forget(master *os.File) {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.master == master {
		c.master = nil
	}
}

func (e LibvirtVMExecutor) typeConsole(input string) error {
	if e.console == nil {
		return fmt.Errorf("libvirt domain %q has no console to type at", e.DomainName)
	}
	e.console.mu.Lock()
	defer e.console.mu.Unlock()
	if e.console.master == nil {
		return fmt.Errorf("libvirt domain %q has no console session", e.DomainName)
	}
	if _, err := io.WriteString(e.console.master, input); err != nil {
		return fmt.Errorf("type at the console of libvirt domain %q: %w", e.DomainName, err)
	}
	return nil
}

func (e LibvirtVMExecutor) virshCommand(ctx context.Context, args ...string) *exec.Cmd {
	virsh, fullArgs := e.virshInvocation(args...)
	// Ordinary commands stay in the terminal group so Ctrl-C reaches them
	// even if the Go test process exits before cancelling its context.
	cmd := exec.CommandContext(ctx, virsh, fullArgs...)
	if e.TempDir != "" {
		cmd.Env = append(os.Environ(), "TMPDIR="+e.TempDir)
	}
	cmd.WaitDelay = 100 * time.Millisecond
	return cmd
}

func (e LibvirtVMExecutor) virshInvocation(args ...string) (string, []string) {
	virsh := e.VirshPath
	if virsh == "" {
		virsh = "virsh"
	}
	fullArgs := []string{}
	if e.URI != "" {
		fullArgs = append(fullArgs, "-c", e.URI)
	}
	fullArgs = append(fullArgs, args...)
	return virsh, fullArgs
}

func shellQuote(value string) string {
	if value == "" {
		return "''"
	}
	return "'" + strings.ReplaceAll(value, "'", `'\''`) + "'"
}

type VMRunner struct {
	Executor       VMExecutor
	AgentConnector func(ctx context.Context, plan VSockPlan, transcript string) (AgentHealthClient, error)
	probe          probe
	// handoffProbe replaces the HTTP probe of the installer handoff API.
	handoffProbe func(ctx context.Context, base string) error

	// notifyListen replaces the host vsock notify listener in tests.
	notifyListen func() (notifySocket, uint32, error)

	// guestConnector replaces the vmtest agent transport in tests.
	guestConnector func(ctx context.Context, plan VSockPlan, transcript string) (guestConn, error)

	// managementDial replaces the TCP dial used for installed-node readiness.
	managementDial managementDialFunc
}

type guestConn interface {
	GuestAgentClient
	Close() error
}

func (r VMRunner) connectGuest(ctx context.Context, plan VSockPlan, transcript string) (guestConn, error) {
	if r.guestConnector != nil {
		return r.guestConnector(ctx, plan, transcript)
	}
	client, err := DialAgent(ctx, plan.GuestCID, plan.Port, transcript)
	if err != nil {
		return nil, err
	}
	return client, nil
}

type VMHandle struct {
	Result  Result
	Config  VMConfig
	Plan    VMPlan
	Started time.Time

	ctx           context.Context
	cancel        context.CancelCauseFunc
	timeoutCancel context.CancelFunc
	done          <-chan struct{}
	waitMu        sync.Mutex
	waitErr       error
	runner        VMRunner
	preservation  *DomainPreservation
	notify        *notifyRecorder
	// blockStats is nil when the executor cannot sample guest block I/O.
	blockStats blockStatsSource
	// cycler is nil when the executor cannot power cycle its domain.
	cycler powerCycler
	// typer is nil when the executor cannot type at its domain's console.
	typer consoleTyper

	// agentCursor counts the notify events from before the boot whose agent
	// CheckAgent waits for. agentRebooting says the previous boot was still
	// running then.
	agentCursor    int
	agentRebooting bool
}

// notifyEvents returns what the guest's PID 1 has reported so far, in order.
// It is empty when the run has no notify listener.
func (h *VMHandle) notifyEvents() []notifyEvent {
	return h.notify.snapshot()
}

func PlanVM(result Result, config VMConfig) (VMPlan, error) {
	return planVM(result, config, systemProbe())
}

func RunVM(ctx context.Context, result Result, config VMConfig) Result {
	return VMRunner{probe: systemProbe()}.Run(ctx, result, config)
}

func (r VMRunner) Run(ctx context.Context, result Result, config VMConfig) Result {
	return r.RunWithVM(ctx, result, config, func(vm *VMHandle) error {
		if vm.Config.Expect != "" {
			return vm.WaitForExpectedSerial()
		}
		if err := vm.Wait(); err != nil {
			return errors.New(libvirtDomainExitSummary(vm.ctx, err, vm.Plan.SerialLog))
		}
		return nil
	})
}

func (r VMRunner) RunWithVM(ctx context.Context, result Result, config VMConfig, run func(*VMHandle) error) (out Result) {
	handle, setupResult, ok := r.startVM(ctx, result, config)
	if !ok {
		return setupResult
	}
	// A test hook can call Fatal, which exits the goroutine through its defers.
	// Finalize the VM before the scenario can release its network in that case too.
	runErr := errors.New("vmtest VM handler did not complete")
	defer func() {
		if runErr == nil {
			handle.StopSuccess()
			_ = handle.Wait()
			out = handle.Pass()
			return
		}
		handle.StopFailure()
		_ = handle.Wait()
		out = handle.Fail(runErr.Error())
	}()
	if run == nil {
		runErr = errors.New("vmtest VM handler is required")
	} else {
		runErr = run(handle)
	}
	return
}

func (r VMRunner) startVM(ctx context.Context, result Result, config VMConfig) (*VMHandle, Result, bool) {
	started := time.Now().UTC()
	// The listener must exist before planning because the domain XML carries
	// its port. It is closed whenever startup fails or the domain exits, so a
	// guest never blocks on a socket nobody reads.
	var notify notifySocket
	var listenErr error
	if listen := r.notifyListener(); listen != nil {
		if socket, port, err := listen(); err == nil {
			notify = socket
			config.notifyPort = port
		} else {
			listenErr = err
		}
	}
	if notify == nil && config.Agent.RequireHealth {
		return nil, finishVM(result, phaseName(config), StatusFailed, missingNotifyListener(listenErr).Error(), started, time.Now().UTC()), false
	}
	closeNotify := func() {
		if notify != nil {
			_ = notify.Close()
		}
	}
	plan, err := planVM(result, config, r.probe)
	if err != nil {
		closeNotify()
		return nil, finishVM(result, phaseName(config), StatusFailed, err.Error(), started, time.Now().UTC()), false
	}
	result.DomainName = plan.DomainName
	result.MACAddress = plan.MACAddress
	result.VSock = plan.VSock
	if err := prepareVM(plan, config); err != nil {
		closeNotify()
		return nil, finishVM(result, phaseName(config), StatusFailed, err.Error(), started, time.Now().UTC()), false
	}
	var timeoutCancel context.CancelFunc
	if config.Timeout > 0 {
		ctx, timeoutCancel = context.WithTimeout(ctx, config.Timeout)
	}
	runCtx, cancel := context.WithCancelCause(ctx)
	file, err := os.OpenFile(plan.SerialLog, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		closeNotify()
		cancel(errVMRunFailed)
		if timeoutCancel != nil {
			timeoutCancel()
		}
		return nil, finishVM(result, phaseName(config), StatusFailed, err.Error(), started, time.Now().UTC()), false
	}
	var recorder *notifyRecorder
	notifyDone := make(chan struct{})
	if notify != nil {
		notifyLog, err := os.OpenFile(plan.NotifyLog, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
		if err != nil {
			closeNotify()
			_ = file.Close()
			cancel(errVMRunFailed)
			if timeoutCancel != nil {
				timeoutCancel()
			}
			return nil, finishVM(result, phaseName(config), StatusFailed, err.Error(), started, time.Now().UTC()), false
		}
		recorder = &notifyRecorder{log: json.NewEncoder(notifyLog)}
		go func() {
			defer close(notifyDone)
			defer notifyLog.Close()
			serveNotify(notify, recorder.record, func() time.Time { return time.Now().UTC() })
		}()
	} else {
		close(notifyDone)
	}
	executor := r.Executor
	defaultExecutor := executor == nil
	var preservation *DomainPreservation
	if executor == nil {
		executor, preservation = r.defaultVMExecutor(result, plan, config)
	}
	if defaultExecutor && config.Expect != "" && config.SerialIdleTimeout == 0 {
		config.SerialIdleTimeout = defaultSerialIdleTimeout
	}
	if defaultExecutor {
		go tailLiveSerial(runCtx, plan.SerialLog, os.Stderr, 100*time.Millisecond)
	}
	done := make(chan struct{})
	handle := &VMHandle{
		agentRebooting: config.agentAfterReboot,
		Result:         result,
		Config:         config,
		Plan:           plan,
		Started:        started,
		ctx:            runCtx,
		cancel:         cancel,
		timeoutCancel:  timeoutCancel,
		done:           done,
		runner:         r,
		preservation:   preservation,
		notify:         recorder,
	}
	handle.blockStats, _ = executor.(blockStatsSource)
	handle.cycler, _ = executor.(powerCycler)
	handle.typer, _ = executor.(consoleTyper)
	// libvirt assigns auto CIDs when the domain starts. Consumers read the CID
	// from the handle, so it must be known before the handle is returned.
	_, reportsCID := executor.(interface{ reportsGuestCID() })
	awaitCID := plan.VSock.Enabled && plan.VSock.GuestCID == 0 && reportsCID
	liveCID := make(chan uint32, 1)
	execCtx := runCtx
	if awaitCID {
		execCtx = withCIDReporter(runCtx, func(cid uint32) { liveCID <- cid })
	}
	go func() {
		defer file.Close()
		err := executor.Run(execCtx, first(plan.VirshPath, plan.CommandPath), plan.Args, io.Writer(file))
		closeNotify()
		<-notifyDone
		handle.waitMu.Lock()
		handle.waitErr = err
		handle.waitMu.Unlock()
		close(done)
	}()
	if awaitCID {
		select {
		case cid := <-liveCID:
			handle.Plan.VSock.GuestCID = cid
			handle.Plan.VSock.Device = fmt.Sprintf("virtio-vsock,cid=%d", cid)
			handle.Result.VSock = handle.Plan.VSock
		case <-done:
			// The executor failed before reporting a CID; Wait returns why.
		}
	}
	return handle, result, true
}

// notifyListener selects how the runner hears from the guest's PID 1. Only
// the default libvirt executor runs a real guest, and a host without vsock
// runs without the listener.
func (r VMRunner) notifyListener() func() (notifySocket, uint32, error) {
	if r.notifyListen != nil {
		return r.notifyListen
	}
	if r.Executor != nil {
		return nil
	}
	if err := r.probe.withDefaults().access("/dev/vhost-vsock"); err != nil {
		return nil
	}
	return listenVSockNotify
}

func (h *VMHandle) Wait() error {
	if h.done == nil {
		return nil
	}
	<-h.done
	h.waitMu.Lock()
	defer h.waitMu.Unlock()
	return h.waitErr
}

// powerCycler is implemented by executors that can cut power to their running
// domain and start it again.
type powerCycler interface {
	powerCycle(context.Context) (uint32, error)
}

// PowerCycle cuts power to the running domain without a guest shutdown and
// starts it again on the same disks and firmware variables. The handle then
// describes the new boot, whose vsock CID libvirt may have assigned anew.
func (h *VMHandle) PowerCycle(ctx context.Context) error {
	if h.cycler == nil {
		return errors.New("vmtest VM cannot be power cycled")
	}
	cursor := len(h.notifyEvents())
	cid, err := h.cycler.powerCycle(ctx)
	if err != nil {
		return err
	}
	// A power cut reports no shutdown.
	h.agentCursor, h.agentRebooting = cursor, false
	h.Plan.VSock.GuestCID = cid
	h.Plan.VSock.Device = fmt.Sprintf("virtio-vsock,cid=%d", cid)
	h.Result.VSock = h.Plan.VSock
	return nil
}

// consoleTyper is implemented by executors that can send input to their
// domain's serial console.
type consoleTyper interface {
	typeConsole(string) error
}

// TypeConsole sends input to the guest's serial console as typed at its
// keyboard: nothing is added, and "\r" is the Enter key. The guest drops or
// misdirects input that nothing is reading yet, so wait with WaitForConsole for
// text that only the reader writes. Unit status lines quote unit descriptions
// and commands, often with the prompt in them. AnswerPasswordPrompt answers
// systemd password prompts.
func (h *VMHandle) TypeConsole(input string) error {
	if h.typer == nil {
		return errors.New("vmtest VM has no console to type at")
	}
	return h.typer.typeConsole(input)
}

// TypeKeyboard types input at the guest's keyboard, which its foreground
// virtual terminal reads, as at a machine with a monitor attached. It takes
// lower-case letters, "-" and "\r" for Enter, which cover recovery keys. Like
// TypeConsole it needs the reader to be waiting already.
func (h *VMHandle) TypeKeyboard(ctx context.Context, input string) error {
	virsh := runVirsh(h.Plan.LibvirtURI)
	for _, char := range input {
		var key string
		switch {
		case char >= 'a' && char <= 'z':
			key = "KEY_" + strings.ToUpper(string(char))
		case char == '-':
			key = "KEY_MINUS"
		case char == '\r':
			key = "KEY_ENTER"
		default:
			return fmt.Errorf("vmtest has no key for %q", char)
		}
		if _, err := virsh(ctx, "send-key", h.Plan.DomainName, "--codeset", "linux", "--holdtime", "10", key); err != nil {
			return fmt.Errorf("type at the keyboard of libvirt domain %q: %w", h.Plan.DomainName, err)
		}
	}
	return nil
}

// AnswerPasswordPrompt waits for systemd to prompt with message on the console
// after mark, then types password and Enter.
//
// systemd's password agent flushes the terminal's pending input before it
// writes its prompt, so input sent any earlier is lost. The message alone can
// appear earlier, in a unit status line. Only the agent's prompt follows it
// with the TAB hint.
func (h *VMHandle) AnswerPasswordPrompt(ctx context.Context, mark int, message, password string) error {
	if err := h.WaitForConsole(ctx, mark, message+" (press TAB for no echo)"); err != nil {
		return err
	}
	return h.TypeConsole(password + "\r")
}

// ConsoleMark returns the current end of the console output. Take it before
// the action whose console reply WaitForConsole should wait for.
func (h *VMHandle) ConsoleMark() int {
	data, _ := os.ReadFile(h.Plan.SerialLog)
	return len(data)
}

// WaitForConsole waits until the console output after mark contains text,
// which may be on an unterminated line, as a prompt is. It returns an error
// when ctx ends or the VM stops first.
func (h *VMHandle) WaitForConsole(ctx context.Context, mark int, text string) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	go func() {
		select {
		case <-h.done:
		case <-h.ctx.Done():
		case <-ctx.Done():
		}
		cancel()
	}()
	_, err := AwaitState(ctx, 0, 100*time.Millisecond, func(context.Context) (struct{}, bool, error) {
		data, err := os.ReadFile(h.Plan.SerialLog)
		if err != nil {
			return struct{}{}, false, err
		}
		return struct{}{}, strings.Contains(consoleText(string(data[min(mark, len(data)):])), text), nil
	})
	if err != nil {
		return errors.New(libvirtSerialIdleSummary(h.Plan.SerialLog, fmt.Sprintf("console did not show %q: %v", text, err)))
	}
	return nil
}

func (h *VMHandle) StopSuccess() {
	h.stop(errVMRunComplete)
}

func (h *VMHandle) StopFailure() {
	h.stop(errVMRunFailed)
}

func (h *VMHandle) stop(cause error) {
	if h.cancel != nil {
		h.cancel(cause)
	}
	if h.timeoutCancel != nil {
		h.timeoutCancel()
	}
}

func (h *VMHandle) WaitForSerialSignal(expect string, interval time.Duration) (bool, error) {
	return waitForSerialSignal(h.ctx, h.done, h.Wait, h.Plan.SerialLog, expect, interval)
}

// CheckAgent waits for the current boot to report its agent and checks the
// agent's health, if the VM requires it.
func (h *VMHandle) CheckAgent() error {
	if !h.Config.Agent.RequireHealth {
		return nil
	}
	if !h.Result.VSock.Enabled {
		return errors.New("vmtest agent health requires vsock")
	}
	return h.awaitAgent(h.ctx, h.agentCursor, h.agentRebooting, func(ctx context.Context) error {
		return h.runner.probeAgent(ctx, h.Result)
	})
}

func (h *VMHandle) Fail(failure string) Result {
	result := finishVM(h.Result, phaseName(h.Config), StatusFailed, failure, h.Started, time.Now().UTC())
	result = h.DebugResult(result)
	return result
}

func (h *VMHandle) Pass() Result {
	return finishVM(h.Result, phaseName(h.Config), StatusPassed, "", h.Started, time.Now().UTC())
}

func (h *VMHandle) DebugFailedResult() Result {
	result := h.Result
	result.Status = StatusFailed
	return h.DebugResult(result)
}

func (h *VMHandle) DebugResult(result Result) Result {
	return h.runner.withDebugTarget(result, h.Plan, h.preservation)
}

func (h *VMHandle) WaitForExpectedSerial() error {
	interval := h.Config.PollInterval
	if interval == 0 {
		interval = 250 * time.Millisecond
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	hooksRun := make([]bool, len(h.Config.SerialHooks))
	handoffRun := make([]bool, len(h.Config.HandoffHooks))
	lastSerialLen := -1
	idle := newSerialIdleWatch(h.Config.SerialIdleTimeout, serialIOBound, time.Now())
	var lastBlockSample time.Time
	for {
		serialText := readSerial(h.Plan.SerialLog)
		if len(serialText) != lastSerialLen {
			lastSerialLen = len(serialText)
			idle.serialProgress(time.Now())
		}
		if err := h.runSerialHooks(serialText, hooksRun); err != nil {
			return err
		}
		if err := h.runHandoffHooks(handoffRun); err != nil {
			return err
		}
		if strings.Contains(serialText, h.Config.Expect) && allRun(handoffRun) {
			if err := h.CheckAgent(); err != nil {
				return err
			}
			return nil
		}
		select {
		case <-h.done:
			err := h.Wait()
			serialText := readSerial(h.Plan.SerialLog)
			if hookErr := h.runSerialHooks(serialText, hooksRun); hookErr != nil {
				return hookErr
			}
			if strings.Contains(serialText, h.Config.Expect) && allRun(handoffRun) {
				if checkErr := h.CheckAgent(); checkErr != nil {
					return checkErr
				}
				return nil
			}
			if err == nil {
				err = errors.New("libvirt domain exited before serial signal appeared")
			}
			if !allRun(handoffRun) {
				return fmt.Errorf("libvirt domain exited before the installer handoff API waited for configuration: %v", err)
			}
			return fmt.Errorf("libvirt domain exited before serial signal %q appeared: %v", h.Config.Expect, err)
		case <-h.ctx.Done():
			return errors.New(libvirtTimeoutSummary(h.Plan.SerialLog))
		case <-ticker.C:
			if h.Config.SerialIdleTimeout <= 0 {
				continue
			}
			if h.blockStats != nil && time.Since(lastBlockSample) >= blockStatsInterval {
				sampleCtx, cancel := context.WithTimeout(h.ctx, blockStatsTimeout)
				stats, err := h.blockStats.blockStats(sampleCtx)
				cancel()
				lastBlockSample = time.Now()
				idle.blockSample(lastBlockSample, stats, err)
			}
			if summary, expired := idle.expired(time.Now()); expired {
				return errors.New(libvirtSerialIdleSummary(h.Plan.SerialLog, summary))
			}
		}
	}
}

func (r VMRunner) defaultVMExecutor(result Result, plan VMPlan, config VMConfig) (VMExecutor, *DomainPreservation) {
	var preservation *DomainPreservation
	preserve := result.Debug != nil && result.Debug.OnFailure
	if preserve {
		preservation = &DomainPreservation{}
	}
	executor := LibvirtVMExecutor{
		TempDir:           filepath.Join(result.VMDir, "tmp"),
		VirshPath:         plan.VirshPath,
		URI:               plan.LibvirtURI,
		DomainName:        plan.DomainName,
		DomainXMLFile:     plan.DomainXMLFile,
		PreserveOnFailure: preserve,
		PreserveNVRAM:     config.PreserveNVRAM,
		PreserveTPM:       config.TPM.outlivesDomain(),
		Preservation:      preservation,
		cycle:             newDomainCycle(),
		console:           &consoleInput{},
	}
	if plan.LibvirtNetwork != "" || plan.VSock.Enabled {
		executor.captureFailure = func(ctx context.Context, guestCID uint32) {
			livePlan := plan
			if guestCID != 0 {
				livePlan.VSock.GuestCID = guestCID
			}
			r.captureNetworkFailure(ctx, livePlan, result, executor.virshOutput)
		}
	}
	return executor, preservation
}

func tailLiveSerial(ctx context.Context, path string, out io.Writer, interval time.Duration) {
	if interval <= 0 {
		interval = 250 * time.Millisecond
	}
	var offset int64
	if info, err := os.Stat(path); err == nil {
		offset = info.Size()
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		if err := copySerialFromOffset(path, out, &offset, false); err != nil && !errors.Is(err, os.ErrNotExist) {
			_, _ = fmt.Fprintf(out, "\nvmtest live serial tail error: %v\n", err)
		}
		select {
		case <-ctx.Done():
			_ = copySerialFromOffset(path, out, &offset, true)
			return
		case <-ticker.C:
		}
	}
}

// copySerialFromOffset writes the complete lines the serial log has gained
// since offset. out is go test's output stream, where a fragment would join
// whatever is written next, such as a test result line. A trailing fragment
// is held back until its newline arrives, or written with one when final.
func copySerialFromOffset(path string, out io.Writer, offset *int64, final bool) error {
	file, err := os.Open(path)
	if err != nil {
		return err
	}
	defer file.Close()
	if _, err := file.Seek(*offset, io.SeekStart); err != nil {
		return err
	}
	data, err := io.ReadAll(file)
	if err != nil {
		return err
	}
	consumed := bytes.LastIndexByte(data, '\n') + 1
	chunk := data[:consumed]
	if final && consumed < len(data) {
		consumed = len(data)
		chunk = append(data, '\n')
	}
	if _, err := out.Write(chunk); err != nil {
		return err
	}
	*offset += int64(consumed)
	return nil
}

func libvirtDomainExitSummary(ctx context.Context, err error, serialLog string) string {
	summary := fmt.Sprintf("libvirt domain exited: %v", err)
	if errors.Is(ctx.Err(), context.DeadlineExceeded) || errors.Is(err, context.DeadlineExceeded) {
		summary = libvirtTimeoutSummary(serialLog)
	}
	return summary
}

func libvirtTimeoutSummary(serialLog string) string {
	const prefix = "libvirt domain timed out"
	tail := serialTail(serialLog, 12, 4000)
	if tail == "" {
		return prefix
	}
	return prefix + "; serial tail:\n" + tail
}

func libvirtSerialIdleSummary(serialLog string, prefix string) string {
	tail := serialTail(serialLog, 12, 4000)
	if tail == "" {
		return prefix
	}
	return prefix + "; serial tail:\n" + tail
}

func (r VMRunner) withDebugTarget(result Result, plan VMPlan, preservation *DomainPreservation) Result {
	if result.Debug == nil || !result.Debug.OnFailure || result.Status == StatusPassed || plan.DomainName == "" {
		return result
	}
	target := DebugTarget{
		DomainName:     plan.DomainName,
		LibvirtURI:     plan.LibvirtURI,
		Network:        plan.LibvirtNetwork,
		SerialLog:      plan.SerialLog,
		ConsoleCommand: consoleCommandLine(plan.LibvirtURI, plan.DomainName),
		CleanupCommand: cleanupCommandLine(result.Artifacts.Result),
		ShellMode:      "serial-root",
		VSock:          plan.VSock,
	}
	if preservation != nil {
		target.Preserved = preservation.Preserved
		target.Reason = preservation.Reason
	}
	if target.Reason == "" {
		target.Reason = "debug-on-failure requested after VM failure"
	}
	result.Debug.Targets = append(result.Debug.Targets, target)
	return result
}

func debugMetadata(enabled bool) *DebugMetadata {
	if !enabled {
		return nil
	}
	return &DebugMetadata{OnFailure: true, Shell: true}
}

func consoleCommandLine(uri, domain string) string {
	args := []string{"virsh"}
	if strings.TrimSpace(uri) != "" {
		args = append(args, "-c", uri)
	}
	args = append(args, "console", domain, "--force")
	return ShellCommand(args...)
}

func cleanupCommandLine(resultPath string) string {
	return ShellCommand("scripts/vmtest-clean", resultPath)
}

// ShellCommand renders args as one POSIX shell command line in which each
// argument reaches the command unchanged.
func ShellCommand(args ...string) string {
	quoted := make([]string, 0, len(args))
	for _, arg := range args {
		quoted = append(quoted, shellQuote(arg))
	}
	return strings.Join(quoted, " ")
}

func serialTail(path string, maxLines int, maxBytes int) string {
	if maxLines <= 0 || maxBytes <= 0 {
		return ""
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	text := strings.TrimSpace(string(data))
	if text == "" {
		return ""
	}
	lines := strings.Split(text, "\n")
	truncated := len(lines) > maxLines
	if truncated {
		lines = lines[len(lines)-maxLines:]
	}
	tail := strings.TrimSpace(strings.Join(lines, "\n"))
	if len(tail) > maxBytes {
		// Keep only whole lines within the byte budget.
		start := len(tail) - maxBytes
		if tail[start-1] != '\n' {
			if i := strings.IndexByte(tail[start:], '\n'); i >= 0 {
				start += i + 1
			} else {
				start = len(tail)
			}
		}
		tail = tail[start:]
		truncated = true
	}
	if !truncated {
		return tail
	}
	note := "(serial tail truncated; full serial log: " + path + ")"
	if tail == "" {
		return note
	}
	return note + "\n" + tail
}

func (h *VMHandle) runSerialHooks(serialText string, hooksRun []bool) error {
	// Hooks see only complete lines; the unterminated tail may be mid-write.
	serialText = completeLines(serialText)
	for i, hook := range h.Config.SerialHooks {
		if hooksRun[i] || hook.Signal == "" || !strings.Contains(serialText, hook.Signal) {
			continue
		}
		if hook.Run == nil {
			return fmt.Errorf("serial hook %q has no runner", serialHookName(hook))
		}
		if err := hook.Run(h.ctx, SerialHookEvent{
			Result:     h.Result,
			Config:     h.Config,
			Plan:       h.Plan,
			SerialText: serialText,
			vm:         h,
		}); err != nil {
			return fmt.Errorf("serial hook %q failed: %w", serialHookName(hook), err)
		}
		hooksRun[i] = true
	}
	return nil
}

func serialHookName(hook SerialHook) string {
	if hook.Name != "" {
		return hook.Name
	}
	return hook.Signal
}

// probeAgent makes the one connection and health check that an agent which
// reported ready must answer.
func (r VMRunner) probeAgent(ctx context.Context, result Result) error {
	connector := r.AgentConnector
	if connector == nil {
		connector = func(ctx context.Context, plan VSockPlan, transcript string) (AgentHealthClient, error) {
			client, err := DialAgent(ctx, plan.GuestCID, plan.Port, transcript)
			if err != nil {
				return nil, err
			}
			return agentHealthClient{client: client}, nil
		}
	}
	client, err := connector(ctx, result.VSock, result.Artifacts.VSockTranscript)
	if err != nil {
		return fmt.Errorf("connect vmtest agent: %w", err)
	}
	if err := client.Health(ctx); err != nil {
		_ = client.Close()
		return fmt.Errorf("vmtest agent health failed: %w", err)
	}
	return client.Close()
}

type agentHealthClient struct {
	client *AgentClient
}

func (c agentHealthClient) Health(ctx context.Context) error {
	_, err := c.client.Health(ctx)
	return err
}

func (c agentHealthClient) Close() error {
	return c.client.Close()
}

func planVM(result Result, config VMConfig, probe probe) (VMPlan, error) {
	probe = probe.withDefaults()
	config = normalizeVM(config)
	virsh := config.VirshPath
	if virsh == "" {
		found, err := probe.lookPath("virsh")
		if err != nil {
			return VMPlan{}, PrereqError{Missing: []MissingPrerequisite{{
				Name:   "virsh",
				Detail: "not found in PATH",
			}}}
		}
		virsh = found
	}
	libvirtURI := libvirtURI(config.LibvirtURI, probe.env)
	libvirtNetwork := first(config.LibvirtNetwork, config.Network.Name)
	if libvirtNetwork == "" {
		// A run lease owns the libvirt networks of its scenarios, so a VM
		// outside them would share the host default network with other runs.
		if probe.env("KATL_VMTEST_RUN_LEASE") != "" {
			return VMPlan{}, errors.New("VM has no libvirt network: a run-leased VM attaches to its scenario network; take it from Node.VMNetwork or WorldScenario.VMNetwork")
		}
		libvirtNetwork = first(probe.env("KATL_VMTEST_LIBVIRT_NETWORK"), "default")
	}
	directKernel := config.Boot.Kernel != ""
	if directKernel {
		if _, err := probe.stat(config.Boot.Kernel); err != nil {
			return VMPlan{}, fmt.Errorf("VM kernel not readable: %w", err)
		}
		if config.Boot.Initrd != "" {
			if _, err := probe.stat(config.Boot.Initrd); err != nil {
				return VMPlan{}, fmt.Errorf("VM initrd not readable: %w", err)
			}
		}
	} else {
		if config.OVMFCode == "" {
			config.OVMFCode = probe.env("KATL_OVMF_CODE")
		}
		if config.OVMFVars == "" {
			config.OVMFVars = probe.env("KATL_OVMF_VARS")
		}
		if config.OVMFCode == "" || config.OVMFVars == "" {
			return VMPlan{}, errors.New("OVMF firmware is required: set OVMFCode/OVMFVars or KATL_OVMF_CODE/KATL_OVMF_VARS")
		}
		if _, err := probe.stat(config.OVMFCode); err != nil {
			return VMPlan{}, fmt.Errorf("OVMF code not readable: %w", err)
		}
		if _, err := probe.stat(config.OVMFVars); err != nil {
			return VMPlan{}, fmt.Errorf("OVMF vars not readable: %w", err)
		}
		if config.Boot.ISO != "" {
			if _, err := probe.stat(config.Boot.ISO); err != nil {
				return VMPlan{}, fmt.Errorf("VM ISO not readable: %w", err)
			}
		}
	}
	accel, err := libvirtAccel(config.KVM, probe)
	if err != nil {
		return VMPlan{}, err
	}
	if len(config.HostForwards) > 0 {
		return VMPlan{}, errors.New("host forwards are not supported by libvirt VM execution")
	}
	serial := result.Artifacts.InstallerSerial
	notifyLog := result.Artifacts.InstallerNotify
	if runtimeSerialPhase(config.Phase) {
		serial = result.Artifacts.RuntimeSerial
		notifyLog = result.Artifacts.RuntimeNotify
	}
	if config.notifyPort == 0 {
		notifyLog = ""
	}
	disks, efiTree, efiImage, preseedImage, preseedDir, err := vmDomainDisks(result, config)
	if err != nil {
		return VMPlan{}, err
	}
	vsock, err := planVSock(config.VSock, probe)
	if err != nil {
		return VMPlan{}, err
	}
	domainName := vmDomainName(result.RunID, config.TPM != nil)
	macAddress := strings.TrimSpace(config.Network.MAC)
	tpmUUID := ""
	if config.TPM != nil {
		if err := requireTPMEmulation(virsh, libvirtURI, accel, probe); err != nil {
			return VMPlan{}, err
		}
		tpmUUID = config.TPM.domainUUID(domainName)
	}
	domainXML, err := libvirtDomainXML(libvirtDomain{
		Name:              domainName,
		Accel:             accel,
		RAMMiB:            config.RAMMiB,
		CPUs:              config.CPUs,
		OVMFCode:          firstPath(!directKernel, config.OVMFCode),
		OVMFVars:          firstPath(!directKernel, filepath.Join(result.VMDir, "OVMF_VARS.fd")),
		Kernel:            config.Boot.Kernel,
		Initrd:            config.Boot.Initrd,
		CommandLine:       strings.Join(config.Boot.CommandLine, " "),
		SerialLog:         serial,
		Network:           libvirtNetwork,
		ExtraDisconnected: config.Network.ExtraDisconnected,
		LinkDown:          config.Network.LinkDown,
		MACAddress:        macAddress,
		Disks:             disks,
		VSock:             vsock,
		NotifyPort:        config.notifyPort,
		Metadata:          first(config.DomainMetadata, vmtestMetadata),
		MetadataLease:     firstPath(config.DomainMetadata == "", probe.env("KATL_VMTEST_RUN_LEASE")),
		MetadataRun:       firstPath(config.DomainMetadata == "", probe.env("KATL_VMTEST_RUN_ID")),
		PersistentSerial:  config.PersistentSerial,
		Graphics:          config.Graphics,
		HotplugPCISlots:   config.HotplugPCISlots,
		TPMUUID:           tpmUUID,
	})
	if err != nil {
		return VMPlan{}, fmt.Errorf("marshal libvirt domain XML: %w", err)
	}
	xmlFile := result.Artifacts.DomainXML
	args := []string{"-c", libvirtURI, "define", xmlFile}
	return VMPlan{
		CommandPath:    virsh,
		VirshPath:      virsh,
		Args:           args,
		Accel:          accel,
		DomainName:     domainName,
		MACAddress:     macAddress,
		DomainXML:      domainXML,
		DomainXMLFile:  xmlFile,
		LibvirtURI:     libvirtURI,
		LibvirtNetwork: libvirtNetwork,
		SerialLog:      serial,
		CommandFile:    result.Artifacts.LaunchCommand,
		OVMFVars:       firstPath(!directKernel, filepath.Join(result.VMDir, "OVMF_VARS.fd")),
		OVMFVarsSource: firstPath(!directKernel, config.OVMFVars),
		EFITree:        efiTree,
		EFIImage:       efiImage,
		PreseedImage:   preseedImage,
		PreseedDir:     preseedDir,
		DomainDisks:    disks,
		VSock:          vsock,
		NotifyPort:     config.notifyPort,
		NotifyLog:      notifyLog,
	}, nil
}

// maxTPMDomainName bounds the name of a domain with an emulated TPM. libvirt
// has swtpm certify a new TPM for "<name>:<uuid>", and a certificate common
// name holds 64 characters.
const maxTPMDomainName = 64 - len(":") - 36

// vmDomainName names the domain of a run. A name too long for a TPM keeps the
// end of the run ID, which tells the nodes of a run apart, behind a digest of
// the whole ID that keeps runs apart. Cleanup finds domains by ownership
// metadata and recorded names, never by deriving them again.
func vmDomainName(runID string, tpm bool) string {
	id := clean(runID)
	name := "katl-" + id
	if !tpm || len(name) <= maxTPMDomainName {
		return name
	}
	sum := sha256.Sum256([]byte(id))
	digest := fmt.Sprintf("%x", sum[:5])
	tail := id[len(id)-(maxTPMDomainName-len("katl--")-len(digest)):]
	return "katl-" + digest + "-" + strings.TrimLeft(tail, "-")
}

// libvirtURI returns the libvirt connection of a VM, preferring configured.
func libvirtURI(configured string, env func(string) string) string {
	return first(configured, env("KATL_VMTEST_LIBVIRT_URI"), "qemu:///system")
}

func prepareVM(plan VMPlan, config VMConfig) error {
	if err := os.MkdirAll(filepath.Dir(plan.SerialLog), 0o755); err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(plan.CommandFile), 0o755); err != nil {
		return err
	}
	if plan.OVMFVarsSource != "" {
		if sameFilePath(plan.OVMFVarsSource, plan.OVMFVars) {
			info, err := os.Stat(plan.OVMFVarsSource)
			if err != nil {
				return fmt.Errorf("stat OVMF vars image: %w", err)
			}
			if !info.Mode().IsRegular() {
				return fmt.Errorf("OVMF vars image %s is not a regular file", plan.OVMFVarsSource)
			}
		} else if err := devstorage.CloneFile(plan.OVMFVarsSource, plan.OVMFVars, 0o600); err != nil {
			return err
		}
	}
	if config.Boot.UKI != "" {
		bootPath := filepath.Join(plan.EFITree, "EFI", "BOOT", "BOOTX64.EFI")
		if err := devstorage.CloneFile(config.Boot.UKI, bootPath, 0o644); err != nil {
			return err
		}
	}
	if plan.EFIImage != "" {
		if config.Boot.EFIImage != "" {
			info, err := os.Stat(config.Boot.EFIImage)
			if err != nil {
				return fmt.Errorf("stat VM EFI image: %w", err)
			}
			if !info.Mode().IsRegular() {
				return fmt.Errorf("VM EFI image %s is not a regular file", config.Boot.EFIImage)
			}
		} else {
			if err := createFATImage(context.Background(), plan.EFITree, plan.EFIImage, "KATLEFI", config.MediaRunner); err != nil {
				return err
			}
		}
	}
	if config.PreseedDir != "" {
		info, err := os.Stat(config.PreseedDir)
		if err != nil {
			return fmt.Errorf("stat VM preseed dir: %w", err)
		}
		if !info.IsDir() {
			return fmt.Errorf("VM preseed path %s is not a directory", config.PreseedDir)
		}
	}
	if plan.PreseedDir != "" && plan.PreseedImage != "" {
		if err := createFATImage(context.Background(), plan.PreseedDir, plan.PreseedImage, "KATLSEED", config.MediaRunner); err != nil {
			return err
		}
	}
	for _, disk := range plan.DomainDisks {
		if disk.BackingPath == "" {
			continue
		}
		imageTool := imageTool(config.ImageTool)
		if err := runTool(context.Background(), imageTool, "create", "-f", string(DiskQCOW2), "-F", string(disk.BackingFormat), "-b", disk.BackingPath, disk.Path); err != nil {
			return err
		}
	}
	if config.PreseedImage != "" {
		info, err := os.Stat(config.PreseedImage)
		if err != nil {
			return fmt.Errorf("stat VM preseed image: %w", err)
		}
		if !info.Mode().IsRegular() {
			return fmt.Errorf("VM preseed image %s is not a regular file", config.PreseedImage)
		}
	}
	if err := os.WriteFile(plan.DomainXMLFile, []byte(plan.DomainXML), 0o644); err != nil {
		return err
	}
	return os.WriteFile(plan.CommandFile, []byte(commandLine(plan.VirshPath, plan.Args)+"\n"), 0o644)
}

// PrepareVM materializes a planned VM's firmware state, generated boot media,
// domain XML, and launch command without defining or starting the domain.
func PrepareVM(plan VMPlan, config VMConfig) error {
	return prepareVM(plan, config)
}

func normalizeVM(config VMConfig) VMConfig {
	if config.KVM == "" {
		config.KVM = KVMAuto
	}
	if config.RAMMiB == 0 {
		// Keep vmtest guests small; if kubeadm or boot tests fail, check guest OOM logs before raising this.
		config.RAMMiB = 2048
	}
	if config.CPUs == 0 {
		config.CPUs = 2
	}
	if config.Network.Mode == "" {
		config.Network.Mode = VMNetworkUser
	}
	if config.Boot.ImageFormat == "" {
		config.Boot.ImageFormat = DiskRaw
	}
	if len(config.Boot.CommandLine) == 0 && config.Boot.Kernel != "" {
		config.Boot.CommandLine = []string{
			"console=ttyS0,115200n8",
			"systemd.log_target=console",
			"loglevel=6",
		}
	}
	if config.VSock.Enabled && config.VSock.Port == 0 {
		config.VSock.Port = 10240
	}
	return config
}

func serialHas(path, text string) bool {
	return strings.Contains(readSerial(path), text)
}

// SerialText returns the console text in the serial log at path, as serial
// signals and hooks match it. The log file itself stays raw evidence.
func SerialText(path string) string {
	return readSerial(path)
}

func readSerial(path string) string {
	data, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	return consoleText(string(data))
}

func libvirtAccel(policy KVMPolicy, probe probe) (string, error) {
	switch policy {
	case KVMOff:
		return "qemu", nil
	case KVMOn:
		if err := probe.access("/dev/kvm"); err != nil {
			return "", fmt.Errorf("/dev/kvm required by KVM policy on: %w", err)
		}
		return "kvm", nil
	default:
		if err := probe.access("/dev/kvm"); err == nil {
			return "kvm", nil
		}
		return "qemu", nil
	}
}

type libvirtDisk struct {
	Path          string
	Format        DiskFormat
	Target        string
	Serial        string
	BackingPath   string
	BackingFormat DiskFormat
	Device        string
	Bus           string
	ReadOnly      bool
	BootOrder     int
}

type libvirtDomain struct {
	Name              string
	Accel             string
	RAMMiB            int
	CPUs              int
	OVMFCode          string
	OVMFVars          string
	Kernel            string
	Initrd            string
	CommandLine       string
	SerialLog         string
	Network           string
	ExtraDisconnected bool
	LinkDown          bool
	MACAddress        string
	Disks             []libvirtDisk
	VSock             VSockPlan
	NotifyPort        uint32
	Metadata          string
	MetadataLease     string
	MetadataRun       string
	PersistentSerial  bool
	Graphics          bool
	HotplugPCISlots   int
	// TPMUUID is the domain UUID of a VM with an emulated TPM.
	TPMUUID string
}

type domainXML struct {
	XMLName  xml.Name       `xml:"domain"`
	Type     string         `xml:"type,attr"`
	Name     string         `xml:"name"`
	UUID     string         `xml:"uuid,omitempty"`
	Metadata domainMetadata `xml:"metadata"`
	Memory   domainMemory   `xml:"memory"`
	VCPU     int            `xml:"vcpu"`
	CPU      *domainCPU     `xml:"cpu,omitempty"`
	OS       domainOS       `xml:"os"`
	Sysinfo  *domainSysinfo `xml:"sysinfo,omitempty"`
	Features domainFeatures `xml:"features"`
	Devices  domainDevices  `xml:"devices"`
}

// domainSysinfo carries SMBIOS type 11 OEM strings. systemd imports
// io.systemd.credential:* entries as system credentials, and systemd-stub reads
// io.systemd.stub.kernel-cmdline-extra to extend the command line of a UKI that
// firmware boots, where libvirt has no <cmdline>.
type domainSysinfo struct {
	Type       string   `xml:"type,attr"`
	OEMStrings []string `xml:"oemStrings>entry"`
}

// domainCPU passes the host CPU through to a KVM guest, so the guest has the
// host's instruction set and, where the host enables nested KVM, its own
// /dev/kvm for workloads such as Kata Containers. Without it libvirt presents
// qemu64, which hides VMX and SVM. TCG cannot pass the host CPU through.
type domainCPU struct {
	Mode       string `xml:"mode,attr"`
	Check      string `xml:"check,attr"`
	Migratable string `xml:"migratable,attr"`
}

type domainSMBIOS struct {
	Mode string `xml:"mode,attr"`
}

type domainMetadata struct {
	VMTest domainVMTest `xml:"https://katlos.io/xmlns/vmtest/1 vmtest"`
}

// domainVMTest marks a libvirt object as created by Katl. Lease names the run
// lease of the scripts/vmtest-run invocation that owns the object, which other
// runs leave alone while that lease is held; Run is the run ID of that run.
type domainVMTest struct {
	Lease string `xml:"lease,attr,omitempty"`
	Run   string `xml:"run,attr,omitempty"`
	Value string `xml:",chardata"`
}

type domainMemory struct {
	Unit  string `xml:"unit,attr"`
	Value int    `xml:",chardata"`
}

type domainOS struct {
	Type    domainOSType  `xml:"type"`
	Loader  *domainLoader `xml:"loader,omitempty"`
	NVRAM   string        `xml:"nvram,omitempty"`
	Kernel  string        `xml:"kernel,omitempty"`
	Initrd  string        `xml:"initrd,omitempty"`
	Cmdline string        `xml:"cmdline,omitempty"`
	SMBIOS  *domainSMBIOS `xml:"smbios,omitempty"`
}

type domainOSType struct {
	Arch    string `xml:"arch,attr"`
	Machine string `xml:"machine,attr"`
	Value   string `xml:",chardata"`
}

type domainLoader struct {
	ReadOnly string `xml:"readonly,attr"`
	Type     string `xml:"type,attr"`
	Path     string `xml:",chardata"`
}

type domainFeatures struct {
	ACPI struct{} `xml:"acpi"`
	APIC struct{} `xml:"apic"`
}

type domainDevices struct {
	RNG         domainRNG          `xml:"rng"`
	Interfaces  []domainInterface  `xml:"interface"`
	Disks       []domainDisk       `xml:"disk"`
	Controllers []domainController `xml:"controller,omitempty"`
	Serial      domainSerial       `xml:"serial"`
	Console     domainConsole      `xml:"console"`
	VSock       *domainVSock       `xml:"vsock,omitempty"`
	Graphics    *domainGraphics    `xml:"graphics,omitempty"`
	Video       *domainVideo       `xml:"video,omitempty"`
	TPM         *domainTPM         `xml:"tpm,omitempty"`
}

type domainTPM struct {
	Model   string           `xml:"model,attr"`
	Backend domainTPMBackend `xml:"backend"`
}

type domainTPMBackend struct {
	Type    string `xml:"type,attr"`
	Version string `xml:"version,attr"`
}

type domainGraphics struct {
	Type     string               `xml:"type,attr"`
	AutoPort string               `xml:"autoport,attr"`
	Listen   domainGraphicsListen `xml:"listen"`
}

type domainGraphicsListen struct {
	Type    string `xml:"type,attr"`
	Address string `xml:"address,attr"`
}

type domainVideo struct {
	Model domainVideoModel `xml:"model"`
}

type domainVideoModel struct {
	Type string `xml:"type,attr"`
	VRAM int    `xml:"vram,attr"`
}

type domainRNG struct {
	Model   string           `xml:"model,attr"`
	Backend domainRNGBackend `xml:"backend"`
}

type domainController struct {
	Type  string `xml:"type,attr"`
	Index int    `xml:"index,attr"`
	Model string `xml:"model,attr"`
}

type domainRNGBackend struct {
	Model string `xml:"model,attr"`
	Path  string `xml:",chardata"`
}

type domainInterface struct {
	Type   string                 `xml:"type,attr"`
	Link   *domainInterfaceLink   `xml:"link,omitempty"`
	MAC    *domainInterfaceMAC    `xml:"mac,omitempty"`
	Source domainInterfaceSource  `xml:"source"`
	Model  domainInterfaceModel   `xml:"model"`
	Target *domainInterfaceTarget `xml:"target,omitempty"`
}
type domainInterfaceTarget struct {
	Dev string `xml:"dev,attr"`
}

type domainInterfaceLink struct {
	State string `xml:"state,attr"`
}

type domainInterfaceMAC struct {
	Address string `xml:"address,attr"`
}

type domainInterfaceSource struct {
	Network string `xml:"network,attr"`
}

type domainInterfaceModel struct {
	Type string `xml:"type,attr"`
}

type domainDisk struct {
	Type     string           `xml:"type,attr"`
	Device   string           `xml:"device,attr"`
	Driver   domainDiskDriver `xml:"driver"`
	Source   domainDiskSource `xml:"source"`
	Target   domainDiskTarget `xml:"target"`
	Serial   string           `xml:"serial,omitempty"`
	ReadOnly *struct{}        `xml:"readonly,omitempty"`
	Boot     *domainBoot      `xml:"boot,omitempty"`
}

type domainBoot struct {
	Order int `xml:"order,attr"`
}

type domainDiskDriver struct {
	Name  string `xml:"name,attr"`
	Type  string `xml:"type,attr"`
	Cache string `xml:"cache,attr,omitempty"`
}

type domainDiskSource struct {
	File string `xml:"file,attr"`
}

type domainDiskTarget struct {
	Dev string `xml:"dev,attr"`
	Bus string `xml:"bus,attr"`
}

type domainSerial struct {
	Type   string              `xml:"type,attr"`
	Source *domainSerialSource `xml:"source,omitempty"`
	Log    *domainSerialLog    `xml:"log,omitempty"`
	Target domainSerialTarget  `xml:"target"`
}

type domainSerialLog struct {
	File   string `xml:"file,attr"`
	Append string `xml:"append,attr"`
}

type domainSerialSource struct {
	Path string `xml:"path,attr"`
}

type domainSerialTarget struct {
	Port int `xml:"port,attr"`
}

type domainConsole struct {
	Type   string              `xml:"type,attr"`
	Source *domainSerialSource `xml:"source,omitempty"`
	Target domainConsoleTarget `xml:"target"`
}

type domainConsoleTarget struct {
	Type string `xml:"type,attr"`
	Port int    `xml:"port,attr"`
}

type domainVSock struct {
	Model string         `xml:"model,attr"`
	CID   domainVSockCID `xml:"cid"`
}

type domainVSockCID struct {
	Auto    string `xml:"auto,attr"`
	Address uint32 `xml:"address,attr,omitempty"`
}

func vmDomainDisks(result Result, config VMConfig) ([]libvirtDisk, string, string, string, string, error) {
	boot := config.Boot
	bootImageSerial := first(boot.ImageSerial, "katl-boot")
	if boot.ImageWithoutSerial {
		bootImageSerial = ""
	}
	var disks []libvirtDisk
	efiTree := filepath.Join(result.VMDir, "efi")
	efiImage := ""
	preseedImage := ""
	preseedDir := ""
	nextTarget := byte('a')
	var diskErr error
	add := func(path string, format DiskFormat, serial string, snapshot bool) {
		if diskErr != nil {
			return
		}
		target := "vd" + string(nextTarget)
		disk := libvirtDisk{
			Path:   path,
			Format: format,
			Target: target,
			Serial: serial,
		}
		if snapshot {
			snapshotPath := filepath.Join(result.VMDir, target+".snapshot.qcow2")
			if sameFilePath(path, snapshotPath) {
				diskErr = fmt.Errorf("VM disk snapshot %s would use itself as backing file", snapshotPath)
				return
			}
			disk.BackingPath = path
			disk.BackingFormat = format
			disk.Format = DiskQCOW2
			disk.Path = snapshotPath
		}
		disks = append(disks, libvirtDisk{
			Path:          disk.Path,
			Format:        disk.Format,
			Target:        disk.Target,
			Serial:        disk.Serial,
			BackingPath:   disk.BackingPath,
			BackingFormat: disk.BackingFormat,
		})
		nextTarget++
	}
	bootModes := 0
	for _, value := range []string{boot.UKI, boot.ISO, boot.EFITree, boot.EFIImage, boot.Kernel} {
		if value != "" {
			bootModes++
		}
	}
	if bootModes > 1 {
		return nil, "", "", "", "", errors.New("VM boot requires at most one of ISO, UKI, EFI tree, EFI image, or kernel")
	}
	if boot.Kernel != "" {
		if boot.Image != "" {
			add(boot.Image, boot.ImageFormat, bootImageSerial, boot.ImageSnapshot)
		}
	} else if boot.ISO != "" {
		isoBootOrder := 1
		if boot.DiskFirst {
			isoBootOrder = 2
		}
		// The ISO sits on virtio-scsi rather than SATA. QEMU's AHCI CD-ROM
		// intermittently stops completing OVMF's reads until something
		// unrelated wakes QEMU's main loop, so firmware spins before it
		// loads a boot entry (#533).
		disks = append(disks, libvirtDisk{
			Path:      boot.ISO,
			Format:    DiskRaw,
			Target:    "sda",
			Device:    "cdrom",
			Bus:       "scsi",
			ReadOnly:  true,
			BootOrder: isoBootOrder,
		})
		if boot.Image != "" {
			add(boot.Image, boot.ImageFormat, bootImageSerial, boot.ImageSnapshot)
		}
	} else if boot.EFIImage != "" {
		efiImage = boot.EFIImage
		add(efiImage, DiskRaw, "katl-efi", false)
		if boot.Image == "" {
			return nil, "", "", "", "", errors.New("VM boot from EFI image requires disk image")
		}
		add(boot.Image, boot.ImageFormat, bootImageSerial, boot.ImageSnapshot)
	} else if boot.UKI != "" {
		efiImage = filepath.Join(result.VMDir, "efi.img")
		add(efiImage, DiskRaw, "katl-efi", false)
		if boot.Image != "" {
			add(boot.Image, boot.ImageFormat, bootImageSerial, boot.ImageSnapshot)
		}
	} else if boot.EFITree != "" {
		efiTree = boot.EFITree
		efiImage = filepath.Join(result.VMDir, "efi.img")
		add(efiImage, DiskRaw, "katl-efi", false)
		if boot.Image == "" {
			return nil, "", "", "", "", errors.New("VM boot from EFI tree requires disk image")
		}
		add(boot.Image, boot.ImageFormat, bootImageSerial, boot.ImageSnapshot)
	} else {
		if boot.Image == "" {
			return nil, "", "", "", "", errors.New("VM boot requires UKI or disk image")
		}
		add(boot.Image, boot.ImageFormat, bootImageSerial, boot.ImageSnapshot)
	}
	for _, disk := range result.Disks {
		add(disk.HostPath, disk.Format, "katl-"+clean(disk.Name), false)
	}
	if config.PreseedImage != "" {
		add(config.PreseedImage, DiskRaw, "katl-seed", false)
	} else if config.PreseedDir != "" {
		preseedDir = config.PreseedDir
		preseedImage = filepath.Join(result.VMDir, "preseed.img")
		add(preseedImage, DiskRaw, "katl-seed", false)
	}
	if diskErr != nil {
		return nil, "", "", "", "", diskErr
	}
	if boot.ISO != "" && boot.DiskFirst {
		for i := range disks {
			if disks[i].Device == "" {
				disks[i].BootOrder = 1
				break
			}
		}
	}
	return disks, efiTree, efiImage, preseedImage, preseedDir, nil
}

func libvirtDomainXML(domain libvirtDomain) (string, error) {
	if domain.TPMUUID != "" && len(domain.Name) > maxTPMDomainName {
		return "", fmt.Errorf("domain name %q of a VM with a TPM is over %d characters", domain.Name, maxTPMDomainName)
	}
	doc := domainXML{
		Type:     domain.Accel,
		Name:     domain.Name,
		Metadata: domainMetadata{VMTest: domainVMTest{Lease: domain.MetadataLease, Run: domain.MetadataRun, Value: domain.Metadata}},
		Memory:   domainMemory{Unit: "MiB", Value: domain.RAMMiB},
		VCPU:     domain.CPUs,
		OS: domainOS{
			Type: domainOSType{Arch: "x86_64", Machine: "q35", Value: "hvm"},
		},
		Features: domainFeatures{},
		Devices: domainDevices{
			RNG: domainRNG{
				Model:   "virtio",
				Backend: domainRNGBackend{Model: "random", Path: "/dev/urandom"},
			},
			Interfaces: []domainInterface{{
				Type:   "network",
				Source: domainInterfaceSource{Network: domain.Network},
				Model:  domainInterfaceModel{Type: "virtio"},
			}},
			Serial: domainSerial{
				Type:   "pty",
				Target: domainSerialTarget{Port: 0},
			},
			Console: domainConsole{
				Type:   "pty",
				Target: domainConsoleTarget{Type: "serial", Port: 0},
			},
		},
	}
	if domain.Accel == "kvm" {
		doc.CPU = &domainCPU{Mode: "host-passthrough", Check: "none", Migratable: "off"}
	}
	if domain.Kernel != "" {
		doc.OS.Kernel = domain.Kernel
		doc.OS.Initrd = domain.Initrd
		doc.OS.Cmdline = domain.CommandLine
	} else if domain.OVMFCode != "" {
		doc.OS.Loader = &domainLoader{ReadOnly: "yes", Type: "pflash", Path: domain.OVMFCode}
		doc.OS.NVRAM = domain.OVMFVars
	}
	if strings.TrimSpace(domain.MACAddress) != "" {
		doc.Devices.Interfaces[0].MAC = &domainInterfaceMAC{Address: strings.TrimSpace(domain.MACAddress)}
	}
	if domain.LinkDown {
		doc.Devices.Interfaces[0].Link = &domainInterfaceLink{State: "down"}
	}
	if domain.ExtraDisconnected {
		doc.Devices.Interfaces = append(doc.Devices.Interfaces, domainInterface{
			Type:   "network",
			Source: domainInterfaceSource{Network: domain.Network},
			Model:  domainInterfaceModel{Type: "virtio"},
			Link:   &domainInterfaceLink{State: "down"},
		})
	}
	if domain.Graphics {
		doc.Devices.Graphics = &domainGraphics{Type: "vnc", AutoPort: "yes", Listen: domainGraphicsListen{Type: "address", Address: "127.0.0.1"}}
		doc.Devices.Video = &domainVideo{Model: domainVideoModel{Type: "vga", VRAM: 16384}}
	}
	if domain.TPMUUID != "" {
		doc.UUID = domain.TPMUUID
		doc.Devices.TPM = &domainTPM{Model: "tpm-crb", Backend: domainTPMBackend{Type: "emulator", Version: "2.0"}}
	}
	if domain.PersistentSerial {
		doc.Devices.Serial.Log = &domainSerialLog{File: domain.SerialLog, Append: "on"}
	}
	scsiDisks := false
	for _, disk := range domain.Disks {
		if disk.Bus == "scsi" {
			scsiDisks = true
		}
	}
	if domain.HotplugPCISlots > 0 {
		doc.Devices.Controllers = append(doc.Devices.Controllers, domainController{
			Type:  "pci",
			Model: "pcie-root",
		})
		rootPorts := 4 + domain.HotplugPCISlots
		for _, disk := range domain.Disks {
			if disk.Bus == "" || disk.Bus == "virtio" {
				rootPorts++
			}
		}
		if domain.VSock.Enabled || domain.NotifyPort != 0 {
			rootPorts++
		}
		if scsiDisks {
			rootPorts++
		}
		for index := 1; index <= rootPorts; index++ {
			doc.Devices.Controllers = append(doc.Devices.Controllers, domainController{
				Type:  "pci",
				Index: index,
				Model: "pcie-root-port",
			})
		}
	}
	if scsiDisks {
		// Name the model: libvirt's default SCSI controller on x86 is LSI,
		// which OVMF does not drive by default.
		doc.Devices.Controllers = append(doc.Devices.Controllers, domainController{
			Type:  "scsi",
			Model: "virtio-scsi",
		})
	}
	for _, disk := range domain.Disks {
		device := disk.Device
		if device == "" {
			device = "disk"
		}
		bus := disk.Bus
		if bus == "" {
			bus = "virtio"
		}
		xmlDisk := domainDisk{
			Type:   "file",
			Device: device,
			Driver: domainDiskDriver{
				Name: "qemu",
				Type: string(disk.Format),
			},
			Source: domainDiskSource{File: disk.Path},
			Target: domainDiskTarget{Dev: disk.Target, Bus: bus},
			Serial: disk.Serial,
		}
		if disk.ReadOnly {
			xmlDisk.ReadOnly = &struct{}{}
		}
		if disk.BootOrder > 0 {
			xmlDisk.Boot = &domainBoot{Order: disk.BootOrder}
		}
		doc.Devices.Disks = append(doc.Devices.Disks, xmlDisk)
	}
	if domain.VSock.Enabled {
		cid := domainVSockCID{Auto: "yes"}
		if domain.VSock.GuestCID != 0 {
			cid = domainVSockCID{Auto: "no", Address: domain.VSock.GuestCID}
		}
		doc.Devices.VSock = &domainVSock{Model: "virtio", CID: cid}
	} else if domain.NotifyPort != 0 {
		// The guest connects to the host, so libvirt may pick any free CID.
		doc.Devices.VSock = &domainVSock{Model: "virtio", CID: domainVSockCID{Auto: "yes"}}
	}
	// The only place that builds the SMBIOS block: libvirt accepts a single
	// <sysinfo type="smbios"> and a single <os><smbios>, so every feature adds
	// its OEM string here instead of emitting its own.
	var oemStrings []string
	if domain.NotifyPort != 0 {
		oemStrings = append(oemStrings, notifySocketCredential(domain.NotifyPort))
	}
	if domain.Kernel == "" && domain.CommandLine != "" {
		oemStrings = append(oemStrings, "io.systemd.stub.kernel-cmdline-extra="+domain.CommandLine)
	}
	if len(oemStrings) > 0 {
		doc.OS.SMBIOS = &domainSMBIOS{Mode: "sysinfo"}
		doc.Sysinfo = &domainSysinfo{Type: "smbios", OEMStrings: oemStrings}
	}
	data, err := xml.MarshalIndent(doc, "", "  ")
	if err != nil {
		return "", err
	}
	return string(data) + "\n", nil
}

func firstPath(ok bool, path string) string {
	if !ok {
		return ""
	}
	return path
}

// planVSock leaves the CID unset unless the config requests one. Otherwise
// libvirt allocates it when the domain starts and the executor reports it.
func planVSock(config VSockConfig, probe probe) (VSockPlan, error) {
	if !config.Enabled {
		return VSockPlan{}, nil
	}
	if err := probe.access("/dev/vhost-vsock"); err != nil {
		return VSockPlan{}, fmt.Errorf("/dev/vhost-vsock required for vmtest vsock: %w", err)
	}
	if config.GuestCID != 0 && config.GuestCID < 3 {
		return VSockPlan{}, fmt.Errorf("vsock guest CID %d is reserved", config.GuestCID)
	}
	port := config.Port
	if port == 0 {
		port = 10240
	}
	device := "virtio-vsock,cid=auto"
	if config.GuestCID != 0 {
		device = fmt.Sprintf("virtio-vsock,cid=%d", config.GuestCID)
	}
	return VSockPlan{
		Enabled:  true,
		GuestCID: config.GuestCID,
		Port:     port,
		Device:   device,
	}, nil
}

func finishVM(result Result, phase string, status Status, failure string, started, finished time.Time) Result {
	result.Status = status
	result.FailureSummary = failure
	if result.Started.IsZero() {
		result.Started = started
	}
	result.Finished = finished
	result.DurationMS = finished.Sub(result.Started).Milliseconds()
	result.addPhase(phase, status, failure, started, finished)
	return result
}

func phaseName(config VMConfig) string {
	if config.Phase != "" {
		return config.Phase
	}
	return "vm"
}

func runtimeSerialPhase(phase string) bool {
	return phase == "runtime" || phase == "kubeadm-api-smoke"
}

func sameFilePath(a, b string) bool {
	if a == "" || b == "" {
		return false
	}
	return filepath.Clean(a) == filepath.Clean(b)
}

func commandLine(name string, args []string) string {
	parts := append([]string{name}, args...)
	quoted := make([]string, 0, len(parts))
	for _, part := range parts {
		quoted = append(quoted, quoteArg(part))
	}
	return strings.Join(quoted, " ")
}

func quoteArg(arg string) string {
	if arg == "" {
		return "''"
	}
	if strings.IndexFunc(arg, func(r rune) bool {
		return r == '\'' || r == ' ' || r == '\t' || r == '\n'
	}) == -1 {
		return arg
	}
	return "'" + strings.ReplaceAll(arg, "'", "'\\''") + "'"
}

func allRun(ran []bool) bool {
	for _, done := range ran {
		if !done {
			return false
		}
	}
	return true
}

// completeLines returns the newline-terminated prefix of serialText. Serial
// output arrives in arbitrary chunks, so the unterminated tail may be a line
// that is still being written.
func completeLines(serialText string) string {
	return serialText[:strings.LastIndex(serialText, "\n")+1]
}
