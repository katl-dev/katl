package handoff

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"math"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/katl-dev/katl/internal/installer/configapply"
	"github.com/katl-dev/katl/internal/installer/configbundle"
	"github.com/katl-dev/katl/internal/installer/discovery"
	"github.com/katl-dev/katl/internal/installer/disk"
	"github.com/katl-dev/katl/internal/installer/manifest"
	installstatus "github.com/katl-dev/katl/internal/installer/status"
	"github.com/katl-dev/katl/internal/recoverykey"
)

// DefaultPort is the port the installer's handoff API listens on.
const DefaultPort = "8080"

const (
	// announcementPrefix starts the console line on which the installer tells
	// an operator where to send configuration.
	announcementPrefix = "katlos-install waiting for config at "
	configBundlePath   = "/v1/config-bundle"
)

type HandoffState string

const (
	HandoffWaiting  HandoffState = "waiting-for-config"
	HandoffAccepted HandoffState = "install-starting"
)

type HandoffServer struct {
	validate           func([]byte) error
	defaultKatlosImage manifest.KatlosImage
	statusReader       func() (installstatus.Record, error)
	encryptedReader    func() ([]installstatus.EncryptedVolume, error)
	warningsReader     func() ([]string, error)
	runtimesReader     func() ([]configapply.RuntimeField, error)
	extensionLayout    fs.FS
	bundleCapacity     func() (uint64, error)

	// receiving admits one config bundle at a time, so that each is measured
	// against memory that no other upload is about to take.
	receiving sync.Mutex

	mu                                 sync.Mutex
	state                              HandoffState
	manifest                           []byte
	bundle                             []byte
	bundleAccepted                     bool
	nodeName                           string
	destructiveStorageAcknowledgements []string
	// staged is the latest posted key set; recoveryKeys is the one the
	// accepted request named. Both stay in memory.
	staged       stagedKeys
	recoveryKeys map[string]recoverykey.Key
	status       installstatus.Record
	discovery    discovery.DiscoverySource
	sshAccess    SSHAccessStatus
	configureSSH func(context.Context, []string) error
}

type HandoffStatus struct {
	Image            manifest.KatlosImage `json:"image,omitzero"`
	State            HandoffState         `json:"state"`
	ManifestAccepted bool                 `json:"manifestAccepted"`
	BundleAccepted   bool                 `json:"bundleAccepted,omitempty"`
	SelectedNode     string               `json:"selectedNode,omitempty"`
	InstallStatus    installstatus.Record `json:"installStatus"`
	// EncryptedVolumes are the volumes the install encrypted.
	EncryptedVolumes []installstatus.EncryptedVolume `json:"encryptedVolumes,omitempty"`
	// Warnings are conditions the operator should act on that did not stop the
	// install.
	Warnings []string `json:"warnings,omitempty"`
	// ContainerdRuntimes is the effective configuration of the containerd
	// runtime handlers that the installed extensions define.
	ContainerdRuntimes []configapply.RuntimeField `json:"containerdRuntimes,omitempty"`
	Disks              []HandoffDisk              `json:"disks,omitempty"`
	// DiskInventoryError reports why the disks could not be discovered.
	DiskInventoryError string          `json:"diskInventoryError,omitempty"`
	SSHAccess          SSHAccessStatus `json:"sshAccess,omitzero"`
}

type SSHAccessStatus struct {
	Enabled            bool   `json:"enabled"`
	Account            string `json:"account,omitempty"`
	AuthorizedKeyCount int    `json:"authorizedKeyCount,omitempty"`
}

type SSHAccessRequest struct {
	AuthorizedKeys []string `json:"authorizedKeys"`
}

// HandoffDisk reports a whole disk and the identities that can select it.
type HandoffDisk struct {
	Path       string   `json:"path"`
	ByID       []string `json:"byID,omitempty"`
	WWN        string   `json:"wwn,omitempty"`
	Serial     string   `json:"serial,omitempty"`
	ByPath     []string `json:"byPath,omitempty"`
	GPTGUID    string   `json:"gptGUID,omitempty"`
	Model      string   `json:"model,omitempty"`
	Type       string   `json:"type"`
	SizeBytes  uint64   `json:"sizeBytes"`
	ReadOnly   bool     `json:"readOnly,omitempty"`
	Mounted    bool     `json:"mounted,omitempty"`
	Selectable bool     `json:"selectable"`
}

type BundlePayload struct {
	Data                               []byte
	NodeName                           string
	DestructiveStorageAcknowledgements []string
}

func NewHandoffServer(validate func([]byte) error) *HandoffServer {
	return NewHandoffServerWithDefaultImage(validate, manifest.KatlosImage{})
}

func NewHandoffServerWithDefaultImage(validate func([]byte) error, defaultImage manifest.KatlosImage) *HandoffServer {
	if validate == nil {
		validate = func(data []byte) error {
			_, _, err := manifest.DecodeWithDefaultImage(bytes.NewReader(data), defaultImage)
			return err
		}
	}

	status := installstatus.New(installstatus.StateWaitingForConfig, time.Now().UTC())
	status.InputMode = installstatus.InputModeLocalHandoff
	status.InputSource = installstatus.InputModeLocalHandoff
	return &HandoffServer{
		validate:           validate,
		defaultKatlosImage: defaultImage,
		state:              HandoffWaiting,
		status:             status,
	}
}

func (s *HandoffServer) Manifest() []byte {
	s.mu.Lock()
	defer s.mu.Unlock()

	return append([]byte(nil), s.manifest...)
}

func (s *HandoffServer) DestructiveStorageAcknowledgements() []string {
	s.mu.Lock()
	defer s.mu.Unlock()

	return append([]string(nil), s.destructiveStorageAcknowledgements...)
}

func (s *HandoffServer) Bundle() BundlePayload {
	s.mu.Lock()
	defer s.mu.Unlock()

	return BundlePayload{
		// Shared rather than copied: the bundle is held in memory, and
		// nothing modifies it once it is accepted.
		Data:                               s.bundle,
		NodeName:                           s.nodeName,
		DestructiveStorageAcknowledgements: append([]string(nil), s.destructiveStorageAcknowledgements...),
	}
}

// ReleaseBundle drops the server's reference to the accepted bundle once the
// installer has stored it, so that it is not held in memory twice.
func (s *HandoffServer) ReleaseBundle() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.bundle = nil
}

func (s *HandoffServer) Status() HandoffStatus {
	return s.statusAt(context.Background())
}

// statusAt reports the inventory only while the installer waits for
// config: once a request is accepted, planning owns disk discovery and the
// selected disks are bound.
func (s *HandoffServer) statusAt(ctx context.Context) HandoffStatus {
	s.mu.Lock()
	status := HandoffStatus{
		Image:            s.defaultKatlosImage,
		State:            s.state,
		ManifestAccepted: len(s.manifest) > 0,
		BundleAccepted:   s.bundleAccepted,
		SelectedNode:     s.nodeName,
		InstallStatus:    s.status,
		SSHAccess:        s.sshAccess,
	}
	reader, encryptedReader, warningsReader, runtimesReader := s.statusReader, s.encryptedReader, s.warningsReader, s.runtimesReader
	s.mu.Unlock()

	if status.State == HandoffWaiting {
		status.Disks, status.DiskInventoryError = s.inventory(ctx)
	}

	if reader != nil {
		if durable, err := reader(); err == nil {
			if !durable.UpdatedAt.Before(status.InstallStatus.UpdatedAt) {
				status.InstallStatus = durable
				// Read after the record: the installer writes them first.
				if encryptedReader != nil {
					status.EncryptedVolumes, _ = encryptedReader()
				}
				if warningsReader != nil {
					status.Warnings, _ = warningsReader()
				}
				if runtimesReader != nil {
					status.ContainerdRuntimes, _ = runtimesReader()
				}
			}
		}
	}
	return status
}

// BeginAutomatic reserves the installer before exposing the API so a caller
// cannot submit a competing installation while boot-provided inputs run.
func (s *HandoffServer) BeginAutomatic(nodeName string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.state = HandoffAccepted
	s.nodeName = nodeName
	s.status = installstatus.New(installstatus.StateRunning, time.Now().UTC())
	s.status.InputMode = installstatus.InputModePXEPreseed
}

// PrepareRetry returns the handoff server to its waiting state after an
// installer attempt failed without mutating the target disk. The failure
// remains visible through Status until another request is accepted.
func (s *HandoffServer) PrepareRetry(status installstatus.Record) bool {
	if status.Phase() != installstatus.PhaseFailedUnchanged {
		return false
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	if s.state != HandoffAccepted {
		return false
	}
	s.state = HandoffWaiting
	s.manifest = nil
	s.bundle = nil
	s.bundleAccepted = false
	s.nodeName = ""
	s.destructiveStorageAcknowledgements = nil
	s.staged = stagedKeys{}
	s.recoveryKeys = nil
	s.status = status
	return true
}

// SetBundleCapacity bounds config bundles by the largest one this machine can
// hold. A server that runs from memory must set it before serving.
func (s *HandoffServer) SetBundleCapacity(capacity func() (uint64, error)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.bundleCapacity = capacity
}

// SetDiscovery sets the source of the disk inventory. Each status and
// validation request rediscovers, so disks attached or removed while the
// installer waits are reflected without a reboot.
func (s *HandoffServer) SetDiscovery(source discovery.DiscoverySource) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.discovery = source
}

// discover returns the current hardware facts, or none when the installer
// has no discovery source.
func (s *HandoffServer) discover(ctx context.Context) (discovery.HardwareFacts, error) {
	s.mu.Lock()
	source := s.discovery
	s.mu.Unlock()
	if source == nil {
		return discovery.HardwareFacts{}, nil
	}
	return source.Discover(ctx)
}

// inventory reports the whole disks present now, or why they could not be
// discovered.
func (s *HandoffServer) inventory(ctx context.Context) ([]HandoffDisk, string) {
	facts, err := s.discover(ctx)
	if err != nil {
		return nil, err.Error()
	}
	return handoffDisks(facts), ""
}

func handoffDisks(facts discovery.HardwareFacts) []HandoffDisk {
	disks := make([]HandoffDisk, 0, len(facts.BlockDevices))
	for _, device := range facts.BlockDevices {
		if device.Type != discovery.DeviceDisk {
			continue
		}
		mounted := discovery.Mounted(facts, device)
		byID := append([]string(nil), device.ByID...)
		sort.Strings(byID)
		byPath := append([]string(nil), device.ByPath...)
		sort.Strings(byPath)
		gptGUID := ""
		if device.PartitionSignature == "gpt" {
			gptGUID = device.PartitionTableUUID
		}
		// Every writable whole disk that is not in use can be selected: by
		// name and size if it reports no stronger identity.
		disks = append(disks, HandoffDisk{
			Path: device.Path, ByID: byID, WWN: device.WWN, Serial: device.Serial,
			ByPath: byPath, GPTGUID: gptGUID, Model: device.Model, Type: discovery.DiskType(device),
			SizeBytes: device.SizeBytes, ReadOnly: device.ReadOnly,
			Mounted: mounted, Selectable: !device.ReadOnly && !mounted && !discovery.HasActiveMapping(device),
		})
	}
	sort.Slice(disks, func(i, j int) bool { return disks[i].Path < disks[j].Path })
	return disks
}

func (s *HandoffServer) SetStatusReader(reader func() (installstatus.Record, error)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.statusReader = reader
}

// SetEncryptedVolumesReader sets the source of the volumes reported beside the
// status SetStatusReader supplies.
func (s *HandoffServer) SetEncryptedVolumesReader(reader func() ([]installstatus.EncryptedVolume, error)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.encryptedReader = reader
}

// SetContainerdRuntimesReader sets the source of the containerd handlers
// reported beside the status SetStatusReader supplies.
func (s *HandoffServer) SetContainerdRuntimesReader(reader func() ([]configapply.RuntimeField, error)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.runtimesReader = reader
}

// SetWarningsReader sets the source of the warnings reported beside the status
// SetStatusReader supplies.
func (s *HandoffServer) SetWarningsReader(reader func() ([]string, error)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.warningsReader = reader
}

func (s *HandoffServer) SetSSHConfigurer(configure func(context.Context, []string) error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.configureSSH = configure
}

func (s *HandoffServer) Announcement(baseURL string) string {
	return announcementPrefix + strings.TrimRight(baseURL, "/") + configBundlePath
}

func (s *HandoffServer) Handler() http.Handler {
	mux := http.NewServeMux()
	if s.extensionLayout != nil {
		mux.Handle("GET /v1/extension-layout/", http.StripPrefix("/v1/extension-layout/", http.FileServerFS(s.extensionLayout)))
	}
	mux.HandleFunc("GET /healthz", s.handleHealthz)
	mux.HandleFunc("GET /v1/status", s.handleStatus)
	mux.HandleFunc("POST /v1/install", s.handleInstall)
	mux.HandleFunc("POST /v1/config-bundle", s.handleConfigBundle)
	mux.HandleFunc("POST /v1/recovery-keys", s.handleRecoveryKeys)
	mux.HandleFunc("POST /v1/ssh-access", s.handleSSHAccess)
	return mux
}

func (s *HandoffServer) handleSSHAccess(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 64<<10))
	if err != nil {
		http.Error(w, "read SSH access request", http.StatusBadRequest)
		return
	}
	var request SSHAccessRequest
	if err := json.Unmarshal(body, &request); err != nil {
		http.Error(w, "invalid SSH access request: "+err.Error(), http.StatusBadRequest)
		return
	}
	keys := request.AuthorizedKeys
	if len(keys) == 0 {
		http.Error(w, "selected node has no SSH authorized keys", http.StatusBadRequest)
		return
	}

	for _, key := range keys {
		if strings.ContainsAny(key, "\r\n\x00") || !manifest.ValidAuthorizedKey(key) {
			http.Error(w, "SSH access requires valid public keys", http.StatusBadRequest)
			return
		}
	}
	disks, inventoryErr := s.inventory(r.Context())
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.state != HandoffWaiting {
		http.Error(w, "installer SSH can only be configured while waiting for config", http.StatusConflict)
		return
	}
	if s.configureSSH == nil {
		http.Error(w, "installer SSH configuration is unavailable", http.StatusNotImplemented)
		return
	}
	if err := s.configureSSH(r.Context(), keys); err != nil {
		http.Error(w, "configure installer SSH: "+err.Error(), http.StatusInternalServerError)
		return
	}
	s.sshAccess = SSHAccessStatus{
		Enabled:            true,
		Account:            "root",
		AuthorizedKeyCount: len(keys),
	}
	writeJSON(w, HandoffStatus{
		State:              s.state,
		InstallStatus:      s.status,
		Disks:              disks,
		DiskInventoryError: inventoryErr,
		SSHAccess:          s.sshAccess,
	})
}

func (s *HandoffServer) handleHealthz(w http.ResponseWriter, _ *http.Request) {
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte("ok\n"))
}

func (s *HandoffServer) handleStatus(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, s.statusAt(r.Context()))
}

func (s *HandoffServer) handleInstall(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 1<<20))
	if err != nil {
		http.Error(w, "read manifest", http.StatusBadRequest)
		return
	}
	if err := s.validate(body); err != nil {
		http.Error(w, "invalid manifest: "+err.Error(), http.StatusBadRequest)
		return
	}
	decoded, _, err := manifest.DecodeWithDefaultImage(bytes.NewReader(body), s.defaultKatlosImage)
	if err != nil {
		http.Error(w, "invalid manifest: "+err.Error(), http.StatusBadRequest)
		return
	}
	acknowledgements, err := destructiveStorageAcknowledgements(r)
	if err != nil {
		http.Error(w, "invalid destructive storage acknowledgement: "+err.Error(), http.StatusBadRequest)
		return
	}
	if err := s.validateStorage(r.Context(), decoded); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	digest, err := installstatus.DigestManifest(decoded)
	if err != nil {
		http.Error(w, "invalid manifest: "+err.Error(), http.StatusBadRequest)
		return
	}

	s.mu.Lock()
	if s.state != HandoffWaiting {
		s.mu.Unlock()
		http.Error(w, "install already started", http.StatusConflict)
		return
	}

	recoveryKeys, refusal := s.namedKeys(r, decoded)
	if refusal != nil {
		s.mu.Unlock()
		http.Error(w, refusal.Error(), refusal.status)
		return
	}
	s.recoveryKeys = recoveryKeys
	s.manifest = append([]byte(nil), body...)
	s.destructiveStorageAcknowledgements = acknowledgements
	s.state = HandoffAccepted
	status := installstatus.New(installstatus.StateRunning, time.Now().UTC())
	status.InputMode = installstatus.InputModeLocalHandoff
	status.InputSource = installstatus.InputModeLocalHandoff
	status.RequestDigest = digest
	status.KatlosImage = installstatus.ImageFromManifest(decoded)
	status.CurrentStep = "WaitForLocalConfig"
	status.CompletedSteps = []string{"WaitForLocalConfig"}
	s.status = status
	response := HandoffStatus{
		State:            s.state,
		ManifestAccepted: true,
		InstallStatus:    s.status,
	}
	s.mu.Unlock()

	writeJSON(w, response)
}

func (s *HandoffServer) handleConfigBundle(w http.ResponseWriter, r *http.Request) {
	nodeName := strings.TrimSpace(firstNonEmpty(r.URL.Query().Get("node"), r.Header.Get("X-Katl-Node-Name")))
	expectedDigest := strings.TrimSpace(firstNonEmpty(r.URL.Query().Get("digest"), r.Header.Get("X-Katl-Bundle-Digest")))
	s.receiving.Lock()
	defer s.receiving.Unlock()
	body, refusal := s.receiveBundle(w, r)
	if refusal != nil {
		http.Error(w, refusal.Error(), refusal.status)
		return
	}
	selected, err := configbundle.ReadSelectedNodeData(body, configbundle.ReadOptions{
		ExpectedDigest:     expectedDigest,
		NodeName:           nodeName,
		DefaultKatlosImage: s.defaultKatlosImage,
	})
	if err != nil {
		http.Error(w, "invalid config bundle: "+err.Error(), http.StatusBadRequest)
		return
	}
	acknowledgements, err := destructiveStorageAcknowledgements(r)
	if err != nil {
		http.Error(w, "invalid destructive storage acknowledgement: "+err.Error(), http.StatusBadRequest)
		return
	}
	if err := s.validateStorage(r.Context(), selected.InstallManifest); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	digest, err := installstatus.DigestManifest(selected.InstallManifest)
	if err != nil {
		http.Error(w, "invalid config bundle: "+err.Error(), http.StatusBadRequest)
		return
	}

	s.mu.Lock()
	if s.state != HandoffWaiting {
		s.mu.Unlock()
		http.Error(w, "install already started", http.StatusConflict)
		return
	}

	recoveryKeys, refusal := s.namedKeys(r, selected.InstallManifest)
	if refusal != nil {
		s.mu.Unlock()
		http.Error(w, refusal.Error(), refusal.status)
		return
	}
	s.recoveryKeys = recoveryKeys
	s.bundle = body
	s.bundleAccepted = true
	s.nodeName = selected.Node.Name
	s.destructiveStorageAcknowledgements = acknowledgements
	s.state = HandoffAccepted
	status := installstatus.New(installstatus.StateRunning, time.Now().UTC())
	status.InputMode = installstatus.InputModeLocalHandoff
	status.InputSource = installstatus.InputModeLocalHandoff
	status.RequestDigest = digest
	status.BundleDigest = selected.BundleDigest
	status.SourceDigest = selected.SourceDigest
	status.NodeMaterialDigest = selected.NodeMaterialDigest
	status.InstallMaterialDigest = selected.InstallMaterialDigest
	status.KatlosImage = installstatus.ImageFromManifest(selected.InstallManifest)
	status.CurrentStep = "WaitForLocalConfig"
	status.CompletedSteps = []string{"WaitForLocalConfig"}
	s.status = status
	response := HandoffStatus{
		State:            s.state,
		ManifestAccepted: false,
		BundleAccepted:   true,
		SelectedNode:     s.nodeName,
		InstallStatus:    s.status,
	}
	s.mu.Unlock()

	writeJSON(w, response)
}

// receiveBundle reads the posted config bundle, refusing one that this machine
// cannot hold before reading it.
func (s *HandoffServer) receiveBundle(w http.ResponseWriter, r *http.Request) ([]byte, *requestError) {
	s.mu.Lock()
	waiting := s.state == HandoffWaiting
	s.mu.Unlock()
	if !waiting {
		return nil, &requestError{http.StatusConflict, "install already started"}
	}
	// A declared length lets the bundle be refused before it is sent and read
	// into a buffer of exactly its size.
	if r.ContentLength < 0 {
		return nil, &requestError{http.StatusLengthRequired, "config bundle upload needs a Content-Length"}
	}
	capacity := uint64(math.MaxInt64)
	if s.bundleCapacity != nil {
		var err error
		if capacity, err = s.bundleCapacity(); err != nil {
			return nil, &requestError{http.StatusInternalServerError, "check memory for config bundle: " + err.Error()}
		}
	}
	if uint64(r.ContentLength) > capacity {
		return nil, &requestError{http.StatusRequestEntityTooLarge, BundleCapacityMessage(r.ContentLength, capacity)}
	}
	body := make([]byte, r.ContentLength)
	if _, err := io.ReadFull(r.Body, body); err != nil {
		return nil, &requestError{http.StatusBadRequest, "read config bundle"}
	}
	return body, nil
}

// BundleCapacityMessage explains that a config bundle of size bytes, or of
// unknown size when size is not positive, does not fit in capacity bytes.
func BundleCapacityMessage(size int64, capacity uint64) string {
	bundle := "the config bundle"
	if size > 0 {
		bundle = fmt.Sprintf("the %d MiB config bundle", (size+1<<20-1)>>20)
	}
	return fmt.Sprintf("not enough installer memory for %s, which carries the selected system extensions: it has room for %d MiB; select fewer or smaller extensions, or boot the installer on a machine with more RAM; no disk changes were made", bundle, capacity>>20)
}

func destructiveStorageAcknowledgements(r *http.Request) ([]string, error) {
	acknowledgements := append([]string(nil), r.URL.Query()["acknowledgeStorageWipe"]...)
	for i := range acknowledgements {
		acknowledgements[i] = strings.TrimSpace(acknowledgements[i])
	}
	sort.Strings(acknowledgements)
	if err := disk.ValidateDestructiveVolumeAcknowledgementKeys(acknowledgements); err != nil {
		return nil, err
	}
	return acknowledgements, nil
}

// validateStorage checks storage selectors against the disks present now.
// Planning rediscovers and revalidates after acceptance, so a disk that
// changes in between is still caught before any mutation.
func (s *HandoffServer) validateStorage(ctx context.Context, installManifest manifest.Manifest) error {
	facts, err := s.discover(ctx)
	if err != nil {
		return fmt.Errorf("discover installer disks: %w; retry install apply", err)
	}
	if len(facts.BlockDevices) == 0 {
		return nil
	}
	root, err := discovery.MatchTargetDisk(facts, installManifest.Install.TargetDisk.Target())
	if err != nil {
		return fmt.Errorf("%s%w", rootDiskRejection, err)
	}
	_, err = disk.PlanVolumes(facts, root.Device, manifest.BuildVolumeRequests(installManifest.Install.Volumes), nil)
	if err != nil {
		return fmt.Errorf("%s%w", storageRejection, err)
	}
	return nil
}

// The storage rejection text is the contract katlctl reads through
// StorageSelectorField, so earlier installers that send the same text get the
// same guidance.
const (
	storageRejection  = "plan storage targets: "
	rootDiskRejection = storageRejection + "resolve install root disk: "
)

// MissingImageRejection reports whether a rejection message says that neither
// the submitted configuration nor the installer has a KatlOS image.
func MissingImageRejection(message string) bool {
	return strings.Contains(message, manifest.MissingKatlosImage)
}

// StorageSelectorField names the ClusterConfig field, relative to the node,
// whose selector failed to resolve in a storage rejection message. It reports
// false for every other rejection, including volume rejections that editing
// the selector would not fix.
func StorageSelectorField(message string) (string, bool) {
	if strings.HasPrefix(message, rootDiskRejection) {
		// Every root disk rejection comes from resolving install.systemDisk
		// to exactly one whole disk that is safe to erase.
		return "install.systemDisk", true
	}
	rest, ok := strings.CutPrefix(message, storageRejection+"volume ")
	if !ok {
		return "", false
	}
	quoted, err := strconv.QuotedPrefix(rest)
	if err != nil {
		return "", false
	}
	name, err := strconv.Unquote(quoted)
	if err != nil {
		return "", false
	}
	field := fmt.Sprintf("storage.volumes[name=%q].selector", name)
	rest = rest[len(quoted):]
	if cause, ok := strings.CutPrefix(rest, " disk: "); ok {
		// A disk volume's selector resolves through the same whole-disk match
		// as the system disk; its other rejections concern existing partitions.
		if strings.HasPrefix(cause, "target disk selector") || strings.HasPrefix(cause, discovery.ErrUnsafeTargetDisk.Error()) {
			return field + ".disk", true
		}
		return "", false
	}
	if strings.HasPrefix(rest, " partition: ") {
		return field + ".partition", true
	}
	return "", false
}

func ValidateInstallManifestEnvelope(data []byte) error {
	_, err := manifest.Decode(bytes.NewReader(data))
	return err
}

func writeJSON(w http.ResponseWriter, value any) {
	w.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(w).Encode(value); err != nil {
		http.Error(w, "encode response", http.StatusInternalServerError)
	}
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if strings.TrimSpace(value) != "" {
			return value
		}
	}
	return ""
}
