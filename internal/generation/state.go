package generation

import (
	"fmt"
	"os"
	"path"
	"path/filepath"
	"strings"

	"github.com/katl-dev/katl/internal/systemdunit"
)

const (
	KubernetesSource = "/var/lib/katl/kubernetes/etc-kubernetes"
	KubernetesTarget = "/etc/kubernetes"
)

type StateRequest struct {
	ExtraMounts []ExtraMountRequest
}

type ExtraMountRequest struct {
	// Source identifies the partition, as PARTUUID= or UUID=.
	Source     string
	Path       string
	Filesystem string
	// Mapping names the device-mapper mapping the filesystem is mounted from
	// when the partition is encrypted.
	Mapping string
}

type ExtraMountUnit struct {
	Name    string
	Content string
}

type KubernetesProjectionRequest struct {
	Source string
	Target string
}

type StateAssets struct {
	EtcKubernetesMount   string
	GenerationActivate   string
	HostConfigPrepare    string
	HostConfigVerify     string
	ExtensionMergeCheck  string
	ExtensionReload      string
	ExtensionActivate    string
	ConfiguredUnitsCheck string
	VolumesTarget        string
	VolumesActivate      string
	KubeadmActivate      string
	KubeadmReadyTarget   string
	BootCompleteTarget   string
	BootHealthSettled    string
	BootHealthService    string
	BootRecoveryService  string
	BootDeadmanService   string
	ContainerdDropIn     string
	KubeletDropIn        string
	StateCheckService    string
	AgentService         string
	Tmpfiles             string
	ExtraMounts          []ExtraMountUnit
	Dirs                 []StateDir
	MountPoints          []StateDir
}

type StateDir struct {
	Path string
	Mode os.FileMode
}

func RenderState(request StateRequest) (StateAssets, error) {
	kubernetesMount, err := RenderKubernetesProjection(KubernetesProjectionRequest{})
	if err != nil {
		return StateAssets{}, err
	}
	extraMounts, extraMountPoints, err := RenderExtraMounts(request.ExtraMounts)
	if err != nil {
		return StateAssets{}, err
	}
	dirs := stateDirs()
	extensionActivate, err := systemdunit.RuntimeUnits.ReadFile("units/katl-system-extensions-activate.service")
	if err != nil {
		return StateAssets{}, err
	}
	assets := StateAssets{
		EtcKubernetesMount:   kubernetesMount,
		GenerationActivate:   renderGenerationActivateService(),
		HostConfigPrepare:    renderHostConfigPrepareService(),
		HostConfigVerify:     renderHostConfigVerifyService(),
		ExtensionReload:      renderSystemExtensionReloadService(),
		ExtensionMergeCheck:  renderExtensionMergeCheckService(),
		ExtensionActivate:    string(extensionActivate),
		ConfiguredUnitsCheck: renderConfiguredUnitsCheckService(),
		VolumesTarget:        renderVolumesTarget(),
		VolumesActivate:      renderVolumesActivateService(),
		KubeadmActivate:      renderKubeadmActivateService(),
		KubeadmReadyTarget:   renderKubeadmReadyTarget(),
		BootCompleteTarget:   renderBootCompleteTarget(),
		BootHealthSettled:    renderBootHealthSettledTarget(),
		BootHealthService:    renderBootHealthService(),
		BootRecoveryService:  renderBootRecoveryService(),
		BootDeadmanService:   renderBootDeadmanService(),
		ContainerdDropIn:     renderContainerdDropIn(),
		KubeletDropIn:        renderKubeletDropIn(),
		StateCheckService:    renderStateCheckService(),
		AgentService:         renderAgentService(),
		Tmpfiles:             renderTmpfiles(dirs),
		ExtraMounts:          extraMounts,
		Dirs:                 dirs,
		MountPoints:          append([]StateDir{{Path: KubernetesTarget, Mode: 0o755}}, extraMountPoints...),
	}
	return assets, nil
}

func RenderExtraMounts(requests []ExtraMountRequest) ([]ExtraMountUnit, []StateDir, error) {
	units := make([]ExtraMountUnit, 0, len(requests))
	mountPoints := make([]StateDir, 0, len(requests))
	for _, request := range requests {
		name, err := MountUnitName(request.Path)
		if err != nil {
			return nil, nil, err
		}
		source := strings.TrimSpace(request.Source)
		if source == "" || strings.ContainsAny(source, "\r\n\x00") {
			return nil, nil, fmt.Errorf("extra mount %s source is invalid", request.Path)
		}
		if request.Mapping != "" {
			source = "/dev/mapper/" + request.Mapping
		}
		filesystem := strings.TrimSpace(request.Filesystem)
		if filesystem == "" || strings.ContainsAny(filesystem, "\r\n\x00") {
			return nil, nil, fmt.Errorf("extra mount %s filesystem is invalid", request.Path)
		}
		units = append(units, ExtraMountUnit{
			Name: name,
			Content: strings.Join([]string{
				"[Unit]",
				"Description=Katl managed volume",
				"Documentation=man:systemd.mount(5)",
				"Requires=var.mount",
				"After=var.mount",
				"Before=local-fs.target",
				"Conflicts=umount.target",
				"Before=umount.target",
				"",
				"[Mount]",
				"What=" + source,
				"Where=" + request.Path,
				"Type=" + filesystem,
				"Options=rw",
				"",
				"[Install]",
				"WantedBy=local-fs.target",
				"",
			}, "\n"),
		})
		mountPoints = append(mountPoints, StateDir{Path: request.Path, Mode: 0o755})
	}
	return units, mountPoints, nil
}

// RenderVolumeCrypttab lists the mappings of the encrypted extra mounts, or
// returns "" when there are none. noauto leaves each mapping to its mount
// unit, and nofail and headless keep a volume that stays locked from holding
// up the boot or prompting.
func RenderVolumeCrypttab(requests []ExtraMountRequest) (string, error) {
	var lines strings.Builder
	for _, request := range requests {
		if request.Mapping == "" {
			continue
		}
		source := strings.TrimSpace(request.Source)
		for _, field := range []string{request.Mapping, source} {
			if field == "" || strings.ContainsAny(field, " \t\r\n\x00") {
				return "", fmt.Errorf("extra mount %s crypttab field %q is invalid", request.Path, field)
			}
		}
		fmt.Fprintf(&lines, "%s %s - luks,tpm2-device=auto,noauto,nofail,headless=true\n", request.Mapping, source)
	}
	return lines.String(), nil
}

func MountUnitName(mountPath string) (string, error) {
	clean := path.Clean(strings.TrimSpace(mountPath))
	if clean == "." || clean == "/" || !path.IsAbs(clean) || clean != mountPath || strings.ContainsAny(clean, "\r\n\x00") {
		return "", fmt.Errorf("extra mount path %q is invalid", mountPath)
	}
	var name strings.Builder
	for _, value := range []byte(strings.TrimPrefix(clean, "/")) {
		switch {
		case value == '/':
			name.WriteByte('-')
		case value >= 'a' && value <= 'z',
			value >= 'A' && value <= 'Z',
			value >= '0' && value <= '9',
			value == '_',
			value == '.':
			name.WriteByte(value)
		default:
			fmt.Fprintf(&name, "\\x%02x", value)
		}
	}
	return name.String() + ".mount", nil
}

func RenderKubernetesProjection(request KubernetesProjectionRequest) (string, error) {
	source, target, err := kubernetesProjectionPaths(request)
	if err != nil {
		return "", err
	}
	return strings.Join([]string{
		"[Unit]",
		"Description=Project persistent Kubernetes configuration",
		"Documentation=man:systemd.mount(5)",
		"DefaultDependencies=no",
		"After=var.mount systemd-confext.service",
		"Before=kubelet.service katl-kubeadm-ready.target",
		"Conflicts=umount.target",
		"Before=umount.target",
		"RequiresMountsFor=" + source,
		"",
		"[Mount]",
		"What=" + source,
		"Where=" + target,
		"Type=none",
		"Options=bind,rw",
		"",
	}, "\n"), nil
}

func renderGenerationActivateService() string {
	return strings.Join([]string{
		"[Unit]",
		"Description=Activate selected Katl generation extensions",
		"Documentation=man:systemd-sysext(8) man:systemd-confext(8)",
		"DefaultDependencies=no",
		"Requires=var.mount",
		"After=var.mount",
		"# Activation reads boot state on the EFI partition.",
		"RequiresMountsFor=/efi",
		"Before=systemd-sysext.service systemd-confext.service",
		"# Only systemd-confext.service pulls activation in. systemd-sysext.service stays",
		"# inactive when it has nothing to merge, so every later start job for it would",
		"# rerun activation over a configuration applied live.",
		"",
		"[Service]",
		"Type=oneshot",
		"StandardOutput=journal+console",
		"SyslogIdentifier=katl-generation-activate",
		"ExecStart=/usr/lib/katl/runtime/katl-generation-activate --root=/",
		"",
		"[Install]",
		"RequiredBy=systemd-confext.service",
		"",
	}, "\n")
}

func renderExtensionMergeCheckService() string {
	return strings.Join([]string{
		"[Unit]",
		"Description=Check that the merged and mounted extensions are the selected ones",
		"Documentation=man:systemd-sysext(8) man:systemd-confext(8)",
		"DefaultDependencies=no",
		"Requires=var.mount",
		"# Wants= rather than Requires=: a failed merge is still reported by image,",
		"# and restarting a merge does not restart containerd through this unit.",
		"Wants=systemd-sysext.service systemd-confext.service katl-extension-mount.service",
		"After=var.mount systemd-sysext.service systemd-confext.service katl-extension-mount.service",
		"Before=katl-host-config-prepare.service katl-system-extensions-reload.service katl-system-extensions-activate.service containerd.service katl-boot-health.service",
		"Conflicts=shutdown.target",
		"Before=shutdown.target",
		"",
		"[Service]",
		"Type=oneshot",
		"RemainAfterExit=yes",
		"StandardOutput=journal+console",
		"SyslogIdentifier=katl-extension-merge-check",
		"# Boot reaches sysinit.target only after this unit; a stall must fail",
		"# so networking and management start and boot health can recover.",
		"TimeoutStartSec=90s",
		"ExecStart=/usr/lib/katl/runtime/katl-generation-activate --root=/ --observe-merge",
		"",
	}, "\n")
}

func renderHostConfigPrepareService() string {
	return strings.Join([]string{
		"[Unit]",
		"Description=Prepare selected Katl native host configuration",
		"Documentation=man:systemd-confext(8) man:sysctl.d(5) man:modules-load.d(5) man:tmpfiles.d(5) man:udev(7)",
		"DefaultDependencies=no",
		"Requires=systemd-sysext.service systemd-confext.service",
		"After=systemd-sysext.service systemd-confext.service",
		"# Reload link configuration before networkd creates virtual interfaces.",
		"Before=systemd-networkd.service",
		"",
		"[Service]",
		"Type=oneshot",
		"StandardOutput=journal+console",
		"SyslogIdentifier=katl-host-config-prepare",
		"# Boot reaches sysinit.target only after this unit; a stall must fail",
		"# so networking and management start and boot health can recover.",
		"TimeoutStartSec=3min",
		"ExecStart=/usr/lib/katl/runtime/katl-host-config-activate --root=/ --phase=prepare",
		"",
	}, "\n")
}

func renderHostConfigVerifyService() string {
	return strings.Join([]string{
		"[Unit]",
		"Description=Verify selected Katl native host configuration",
		"Documentation=man:sysctl.d(5) man:modules-load.d(5) man:tmpfiles.d(5)",
		"DefaultDependencies=no",
		"Requires=katl-host-config-prepare.service",
		"After=katl-host-config-prepare.service",
		"Before=katl-boot-health.service",
		"",
		"[Service]",
		"Type=oneshot",
		"StandardOutput=journal+console",
		"SyslogIdentifier=katl-host-config-verify",
		"# Boot reaches sysinit.target only after this unit; a stall must fail",
		"# so networking and management start and boot health can recover.",
		"TimeoutStartSec=3min",
		"ExecStart=/usr/lib/katl/runtime/katl-host-config-activate --root=/ --phase=verify",
		"",
	}, "\n")
}

func renderSystemExtensionReloadService() string {
	return strings.Join([]string{
		"[Unit]",
		"Description=Reload systemd after merging system extension configuration",
		"Documentation=man:systemd-sysext(8) man:systemd-confext(8)",
		"DefaultDependencies=no",
		"Requires=systemd-sysext.service systemd-confext.service",
		"# Host preparation may reload unit definitions before applying notifications.",
		"After=systemd-sysext.service systemd-confext.service katl-host-config-prepare.service",
		"Before=katl-system-extensions-activate.service",
		"Conflicts=shutdown.target",
		"Before=shutdown.target",
		"",
		"[Service]",
		"Type=oneshot",
		"RemainAfterExit=yes",
		"StandardOutput=journal+console",
		"SyslogIdentifier=katl-system-extensions-reload",
		"# Boot reaches sysinit.target only after this unit; a stall must fail",
		"# so networking and management start and boot health can recover.",
		"TimeoutStartSec=90s",
		"ExecStart=/usr/bin/systemctl daemon-reload",
		"",
	}, "\n")
}

func renderConfiguredUnitsCheckService() string {
	return strings.Join([]string{
		"[Unit]",
		"Description=Check configured systemd units required for boot health",
		"Documentation=man:systemd.target(5)",
		"Requires=katl-system-extensions-activate.service",
		"# Activation queues the target without waiting for it. Its job holds this",
		"# check until units required for boot health have started or failed.",
		"After=katl-system-extensions-activate.service katl-configured-units.target",
		"Before=katl-boot-health.service",
		"",
		"[Service]",
		"Type=oneshot",
		"RemainAfterExit=yes",
		"StandardOutput=journal+console",
		"SyslogIdentifier=katl-configured-units-check",
		"ExecStart=/usr/bin/systemctl is-active --quiet katl-configured-units.target",
		"",
	}, "\n")
}

func renderKubeadmReadyTarget() string {
	return strings.Join([]string{
		"[Unit]",
		"Description=Katl kubeadm-ready handoff point",
		"Documentation=man:systemd.target(5)",
		"ConditionFileIsExecutable=/usr/bin/kubeadm",
		"ConditionFileIsExecutable=/usr/bin/crictl",
		"# systemd-sysext.service is only ordered: a kubelet restart queues start jobs",
		"# for what this target requires, and on a node that merged nothing at boot",
		"# that job would merge images placed since.",
		"Requires=systemd-confext.service containerd.service kubelet.service etc-kubernetes.mount katl-state-projection-check.service katlc-agent.service",
		"After=systemd-sysext.service systemd-confext.service containerd.service kubelet.service etc-kubernetes.mount katl-state-projection-check.service katlc-agent.service",
		"# kubeadm and the kubelet come from the mounted Kubernetes payload.",
		"After=katl-extension-mount.service",
		"",
		"[Install]",
		"",
	}, "\n")
}

func renderVolumesTarget() string {
	return strings.Join([]string{
		"[Unit]",
		"Description=Katl managed volumes",
		"Documentation=man:systemd.target(5)",
		"",
	}, "\n")
}

func renderVolumesActivateService() string {
	return strings.Join([]string{
		"[Unit]",
		"Description=Activate Katl managed volumes",
		"Documentation=man:systemd.mount(5) man:systemd.target(5)",
		"Requires=katl-system-extensions-reload.service",
		"After=katl-system-extensions-reload.service",
		"Before=katl-boot-health.service",
		"",
		"[Service]",
		"Type=oneshot",
		"RemainAfterExit=yes",
		"StandardOutput=journal+console",
		"SyslogIdentifier=katl-volumes-activate",
		"# The check waits for udev and for volume disks that attach late.",
		"TimeoutStartSec=3min",
		"# Created outside the sandbox so ReadWritePaths= has a directory to open.",
		"ExecStartPre=+/usr/bin/mkdir -p /var/mnt",
		"ExecStartPre=/usr/bin/katlc volumes check --root=/",
		"ExecStart=/usr/bin/systemctl start katl-volumes.target",
		"",
	}, "\n")
}

func renderKubeadmActivateService() string {
	return strings.Join([]string{
		"[Unit]",
		"Description=Activate the committed Katl Kubernetes runtime",
		"Documentation=man:systemd-confext(8) man:systemd-sysext(8)",
		"Requires=katl-system-extensions-reload.service",
		"After=katl-system-extensions-reload.service",
		"ConditionFileIsExecutable=/usr/bin/kubeadm",
		"ConditionFileIsExecutable=/usr/bin/kubelet",
		"",
		"[Service]",
		"Type=oneshot",
		"RemainAfterExit=yes",
		"ExecStart=/usr/bin/systemctl start katl-kubeadm-ready.target",
		"",
		"[Install]",
		"WantedBy=multi-user.target",
		"",
	}, "\n")
}

func renderBootCompleteTarget() string {
	return strings.Join([]string{
		"[Unit]",
		"Description=Katl boot-complete promotion point",
		"Documentation=man:systemd.target(5)",
		"# Reached once boot health passed, after any wait for a missing management",
		"# link. katl-boot-health.service pulls it in, so no wait holds multi-user.target.",
		"Requires=katl-boot-health.service katl-boot-link-wait.service",
		"After=katl-boot-health.service katl-boot-link-wait.service",
		"",
	}, "\n")
}

func renderBootHealthSettledTarget() string {
	return strings.Join([]string{
		"[Unit]",
		"Description=Katl boot health settled for this boot",
		"Documentation=man:systemd.target(5)",
		"# Reached when boot health finishes with any result, including when a unit it",
		"# requires fails to start. Management holds node mutations until then.",
		"Wants=katl-boot-health.service",
		"After=katl-boot-health.service katl-boot-recovery.service",
		"# A hung boot-health dependency must not hold management mutations forever.",
		"# Encrypted state lifts this: its console wait for a recovery key has no limit.",
		"JobTimeoutSec=10min",
		"",
		"[Install]",
		"WantedBy=multi-user.target",
		"",
	}, "\n")
}

func renderBootHealthService() string {
	return strings.Join([]string{
		"[Unit]",
		"Description=Record successful Katl boot health",
		"Documentation=man:systemd.service(5)",
		"Requires=etc-kubernetes.mount " + MergeCheckUnit + " katl-system-extensions-activate.service katl-configured-units-check.service katlc-agent.service systemd-networkd.service sshd.service",
		"# Volume identity is disk state, not generation health: a refused volume is",
		"# reported in node status without failing or rolling back the generation.",
		"Wants=katl-volumes-activate.service",
		"# Pulls the success barrier into the boot. Unlike a target's, a service's",
		"# Wants= adds no ordering, so a link wait holds only units ordered after it.",
		"Wants=katl-boot-complete.target",
		"After=etc-kubernetes.mount " + MergeCheckUnit + " katl-system-extensions-activate.service katl-configured-units-check.service katl-volumes-activate.service katlc-agent.service systemd-networkd.service sshd.service",
		"Before=katl-boot-complete.target",
		"OnFailure=katl-boot-recovery.service",
		"RequiresMountsFor=/efi /var/lib/katl",
		"",
		"[Service]",
		"Type=oneshot",
		"StandardOutput=journal+console",
		"SyslogIdentifier=katl-boot-health",
		"ExecStart=/usr/lib/katl/runtime/katl-boot-health --root=/ --result=success --reason=katl-boot-complete.target",
		"",
		"[Install]",
		"RequiredBy=katl-boot-complete.target",
		"",
	}, "\n")
}

func renderBootRecoveryService() string {
	return strings.Join([]string{
		"[Unit]",
		"Description=Recover a failed Katl boot trial",
		"Documentation=man:systemd.unit(5) man:systemd.service(5)",
		"SuccessAction=reboot",
		"Requires=var.mount",
		"After=var.mount",
		"RequiresMountsFor=/efi /var/lib/katl",
		"",
		"[Service]",
		"Type=oneshot",
		"StandardOutput=journal+console",
		"SyslogIdentifier=katl-boot-recovery",
		"ExecStart=/usr/lib/katl/runtime/katl-boot-health --root=/ --result=failure --reason=katl-boot-health.service-failed",
		"",
	}, "\n")
}

func renderBootDeadmanService() string {
	return strings.Join([]string{
		"[Unit]",
		"Description=Fail Katl boot health after deadline",
		"Documentation=man:systemd.service(5)",
		"SuccessAction=reboot",
		"Requires=var.mount",
		"After=var.mount",
		"RequiresMountsFor=/efi /var/lib/katl",
		"",
		"[Service]",
		"Type=oneshot",
		"StandardOutput=journal+console",
		"SyslogIdentifier=katl-boot-deadman",
		"ExecStart=/usr/lib/katl/runtime/katl-boot-health --root=/ --result=timeout --reason=katl-boot-health-deadline-expired",
		"",
	}, "\n")
}

func renderContainerdDropIn() string {
	return strings.Join([]string{
		"[Unit]",
		"Requires=var.mount " + MergeCheckUnit,
		"After=var.mount " + MergeCheckUnit,
		"Before=katl-kubeadm-ready.target",
		"RequiresMountsFor=/var/lib/containerd",
		"",
	}, "\n")
}

func renderKubeletDropIn() string {
	return strings.Join([]string{
		"[Unit]",
		"ConditionPathExists=/var/lib/kubelet/config.yaml",
		"Requires=containerd.service etc-kubernetes.mount",
		"Wants=systemd-logind.service",
		"After=var.mount containerd.service etc-kubernetes.mount systemd-logind.service systemd-tmpfiles-setup.service",
		"# A pod started before a volume mounts keeps the empty directory beneath it.",
		"# Ordering only: kubelet still starts when activation fails.",
		"After=katl-volumes-activate.service",
		"# The kubelet comes from the mounted Kubernetes payload.",
		"After=katl-extension-mount.service",
		"Before=katl-kubeadm-ready.target",
		"RequiresMountsFor=/var/lib/kubelet /etc/kubernetes",
		"",
		"[Service]",
		"Type=notify",
		"NotifyAccess=main",
		"ExecStartPre=/usr/lib/katl/runtime/katl-kubelet-startup",
		"Environment=KUBELET_EXTRA_ARGS=",
		"",
	}, "\n")
}

func renderStateCheckService() string {
	return strings.Join([]string{
		"[Unit]",
		"Description=Check Katl writable state projections",
		"Requires=var.mount etc-kubernetes.mount",
		"After=var.mount etc-kubernetes.mount",
		"Before=katl-kubeadm-ready.target",
		"",
		"[Service]",
		"Type=oneshot",
		"StandardOutput=journal+console",
		"SyslogIdentifier=katl-state-projection",
		"ExecStart=/usr/bin/printf 'Katl state projection ready\\n'",
		"",
		"[Install]",
		"",
	}, "\n")
}

func renderAgentService() string {
	return strings.Join([]string{
		"[Unit]",
		"Description=Run Katl node management agent",
		"Documentation=man:systemd.service(5)",
		"Requires=var.mount",
		"Wants=network-online.target",
		"# Ordered after generation activation without pulling it in: a start job for",
		"# that oneshot runs it again, so restarting the agent would rerun it. Boot",
		"# health requires activation through the extension units, so a failed",
		"# activation still fails boot health while the agent stays reachable.",
		"After=local-fs.target var.mount katl-generation-activate.service network-online.target",
		"Before=katl-kubeadm-ready.target",
		"RequiresMountsFor=/efi /var/lib/katl",
		"",
		"[Service]",
		"Type=notify-reload",
		"ExecStart=/usr/bin/katlc agent serve --root=/ --listen tcp://0.0.0.0:9443",
		"Restart=on-failure",
		"RestartSec=5s",
		"StandardOutput=journal",
		"StandardError=journal",
		"SyslogIdentifier=katlc-agent",
		"NoNewPrivileges=yes",
		"",
		"[Install]",
		"WantedBy=multi-user.target",
		"",
	}, "\n")
}

func WriteState(root string, request StateRequest) (StateAssets, error) {
	if strings.TrimSpace(root) == "" {
		return StateAssets{}, fmt.Errorf("target root is required")
	}
	assets, err := RenderState(request)
	if err != nil {
		return StateAssets{}, err
	}
	if err := writeFile(root, "etc/systemd/system/etc-kubernetes.mount", assets.EtcKubernetesMount, 0o644); err != nil {
		return StateAssets{}, err
	}
	for _, mount := range assets.ExtraMounts {
		unitPath := filepath.Join("etc/systemd/system", mount.Name)
		if err := writeFile(root, unitPath, mount.Content, 0o644); err != nil {
			return StateAssets{}, err
		}
		linkPath := filepath.Join("etc/systemd/system/local-fs.target.wants", mount.Name)
		if err := writeSymlink(root, linkPath, "../"+mount.Name); err != nil {
			return StateAssets{}, err
		}
	}
	if err := writeFile(root, "etc/systemd/system/katl-generation-activate.service", assets.GenerationActivate, 0o644); err != nil {
		return StateAssets{}, err
	}
	if err := writeFile(root, "etc/systemd/system/katl-host-config-prepare.service", assets.HostConfigPrepare, 0o644); err != nil {
		return StateAssets{}, err
	}
	if err := writeFile(root, "etc/systemd/system/katl-host-config-verify.service", assets.HostConfigVerify, 0o644); err != nil {
		return StateAssets{}, err
	}
	if err := writeFile(root, "etc/systemd/system/katl-system-extensions-reload.service", assets.ExtensionReload, 0o644); err != nil {
		return StateAssets{}, err
	}
	if err := writeFile(root, "etc/systemd/system/"+MergeCheckUnit, assets.ExtensionMergeCheck, 0o644); err != nil {
		return StateAssets{}, err
	}
	units, err := systemdunit.RuntimeUnits.ReadDir("units")
	if err != nil {
		return StateAssets{}, err
	}
	for _, unit := range units {
		data, err := systemdunit.RuntimeUnits.ReadFile("units/" + unit.Name())
		if err != nil {
			return StateAssets{}, err
		}
		if err := writeFile(root, "etc/systemd/system/"+unit.Name(), string(data), 0o644); err != nil {
			return StateAssets{}, err
		}
	}
	if err := writeFile(root, "etc/systemd/system/katl-configured-units-check.service", assets.ConfiguredUnitsCheck, 0o644); err != nil {
		return StateAssets{}, err
	}
	if err := writeFile(root, "etc/systemd/system/katl-volumes.target", assets.VolumesTarget, 0o644); err != nil {
		return StateAssets{}, err
	}
	if err := writeFile(root, "etc/systemd/system/katl-volumes-activate.service", assets.VolumesActivate, 0o644); err != nil {
		return StateAssets{}, err
	}
	if err := writeFile(root, "etc/systemd/system/katl-kubeadm-activate.service", assets.KubeadmActivate, 0o644); err != nil {
		return StateAssets{}, err
	}
	if err := writeSymlink(root, "etc/systemd/system/multi-user.target.wants/katl-kubeadm-activate.service", "../katl-kubeadm-activate.service"); err != nil {
		return StateAssets{}, err
	}
	if err := writeFile(root, "etc/systemd/system/katl-kubeadm-ready.target", assets.KubeadmReadyTarget, 0o644); err != nil {
		return StateAssets{}, err
	}
	if err := writeFile(root, "etc/systemd/system/katl-boot-complete.target", assets.BootCompleteTarget, 0o644); err != nil {
		return StateAssets{}, err
	}
	if err := writeFile(root, "etc/systemd/system/katl-boot-health.service", assets.BootHealthService, 0o644); err != nil {
		return StateAssets{}, err
	}
	if err := writeFile(root, "etc/systemd/system/katl-boot-health-settled.target", assets.BootHealthSettled, 0o644); err != nil {
		return StateAssets{}, err
	}
	if err := writeSymlink(root, "etc/systemd/system/multi-user.target.wants/katl-boot-health-settled.target", "../katl-boot-health-settled.target"); err != nil {
		return StateAssets{}, err
	}
	if err := writeFile(root, "etc/systemd/system/katl-boot-recovery.service", assets.BootRecoveryService, 0o644); err != nil {
		return StateAssets{}, err
	}
	if err := writeFile(root, "etc/systemd/system/katl-boot-deadman.service", assets.BootDeadmanService, 0o644); err != nil {
		return StateAssets{}, err
	}
	if err := writeSymlink(root, "etc/systemd/system/katl-boot-complete.target.requires/katl-boot-health.service", "../katl-boot-health.service"); err != nil {
		return StateAssets{}, err
	}
	if err := writeFile(root, "etc/systemd/system/containerd.service.d/10-katl-runtime.conf", assets.ContainerdDropIn, 0o644); err != nil {
		return StateAssets{}, err
	}
	if err := writeFile(root, "etc/systemd/system/kubelet.service.d/10-katl-runtime.conf", assets.KubeletDropIn, 0o644); err != nil {
		return StateAssets{}, err
	}
	// Kubelet owns the derived logind budget; only that file is writable.
	if err := writeSymlink(root, "etc/systemd/logind.conf.d/99-kubelet.conf", "/run/systemd/logind.conf.d/99-kubelet.conf"); err != nil {
		return StateAssets{}, err
	}
	if err := writeSymlink(root, "etc/systemd/system/systemd-confext.service.requires/katl-generation-activate.service", "../katl-generation-activate.service"); err != nil {
		return StateAssets{}, err
	}
	if err := writeFile(root, "etc/systemd/system/katl-state-projection-check.service", assets.StateCheckService, 0o644); err != nil {
		return StateAssets{}, err
	}
	for _, rel := range []string{
		"etc/systemd/system/katl-operation@.service",
		"etc/systemd/system/katl-operation-reconcile.service",
		"etc/systemd/system/katl-runtime-handoff-status.service",
		"etc/systemd/system/katl-boot-complete.target.requires/katl-runtime-handoff-status.service",
		"etc/systemd/system/katl-kubeadm-ready.target.requires/katl-operation-reconcile.service",
		"etc/systemd/system/katl-kubeadm-ready.target.requires/katl-runtime-handoff-status.service",
		"etc/systemd/system/multi-user.target.wants/katl-kubeadm-ready.target",
		"etc/systemd/system/multi-user.target.wants/katl-state-projection-check.service",
		// katl-boot-health.service pulls the target, which a link wait holds.
		"etc/systemd/system/multi-user.target.wants/katl-boot-complete.target",
	} {
		if err := removePath(root, rel); err != nil {
			return StateAssets{}, err
		}
	}
	if err := writeFile(root, "etc/systemd/system/katlc-agent.service", assets.AgentService, 0o644); err != nil {
		return StateAssets{}, err
	}
	if err := writeSymlink(root, "etc/systemd/system/multi-user.target.wants/katlc-agent.service", "../katlc-agent.service"); err != nil {
		return StateAssets{}, err
	}
	if err := writeFile(root, "etc/tmpfiles.d/katl-state.conf", assets.Tmpfiles, 0o644); err != nil {
		return StateAssets{}, err
	}
	for _, dir := range append(append([]StateDir{}, assets.Dirs...), assets.MountPoints...) {
		path := filepath.Join(root, strings.TrimPrefix(dir.Path, "/"))
		if err := os.MkdirAll(path, dir.Mode); err != nil {
			return StateAssets{}, fmt.Errorf("create %s: %w", dir.Path, err)
		}
		if err := os.Chmod(path, dir.Mode); err != nil {
			return StateAssets{}, fmt.Errorf("chmod %s: %w", dir.Path, err)
		}
	}
	return assets, nil
}

func stateDirs() []StateDir {
	return []StateDir{
		{Path: "/efi", Mode: 0o755},
		{Path: "/var/lib/katl", Mode: 0o755},
		{Path: "/var/lib/katl/boot", Mode: 0o755},
		{Path: "/var/lib/katl/generations", Mode: 0o755},
		{Path: "/var/lib/katl/install", Mode: 0o755},
		{Path: "/var/lib/katl/install/logs", Mode: 0o755},
		{Path: "/var/lib/katl/artifacts", Mode: 0o750},
		{Path: "/var/lib/katl/artifacts/katlos-image", Mode: 0o750},
		{Path: "/var/lib/katl/identity", Mode: 0o755},
		{Path: "/var/lib/katl/operations", Mode: 0o750},
		{Path: "/var/lib/katl/agent", Mode: 0o700},
		{Path: "/var/lib/katl/cluster", Mode: 0o750},
		{Path: "/var/lib/katl/config-requests", Mode: 0o750},
		{Path: "/var/lib/katl/kubernetes", Mode: 0o755},
		{Path: KubernetesSource, Mode: 0o755},
		{Path: "/var/lib/katl/kubernetes/cni", Mode: 0o755},
		{Path: "/var/lib/katl/kubernetes/cni/bin", Mode: 0o755},
		{Path: "/var/lib/katl/kubernetes/cni/net.d", Mode: 0o755},
		{Path: "/var/lib/katl/ssh", Mode: 0o755},
		{Path: "/var/lib/katl/ssh/host-keys", Mode: 0o700},
		{Path: "/var/lib/katl/home", Mode: 0o755},
		{Path: "/var/lib/katl/home/katl", Mode: 0o700},
		{Path: "/var/lib/containerd", Mode: 0o755},
		{Path: "/var/lib/etcd", Mode: 0o755},
		{Path: "/var/lib/kubelet", Mode: 0o755},
		{Path: "/var/log/journal", Mode: 0o2755},
	}
}

func renderTmpfiles(dirs []StateDir) string {
	lines := []string{
		"# Katl writable state seed directories",
		"d /run/systemd/logind.conf.d 0755 root root -",
	}
	for _, dir := range dirs {
		owner := "root"
		group := "root"
		switch dir.Path {
		case "/var/lib/katl/home/katl":
			owner = "katl"
			group = "katl"
		case "/var/log/journal":
			group = "systemd-journal"
		}
		lines = append(lines, fmt.Sprintf("d %s %04o %s %s -", dir.Path, dir.Mode, owner, group))
		if dir.Path == KubernetesSource {
			lines = append(lines,
				"# The unprivileged API proxy reads pki/ca.crt. Earlier releases created these",
				"# directories 0700; z repairs an existing directory without creating one or",
				"# touching the files inside, whose keys stay 0600.",
				"z "+KubernetesSource+"/pki 0755 root root -",
				"z "+KubernetesSource+"/pki/etcd 0755 root root -",
			)
		}
	}
	return strings.Join(append(lines, ""), "\n")
}

func kubernetesProjectionPaths(request KubernetesProjectionRequest) (string, string, error) {
	source := cleanProjectionPath(request.Source, KubernetesSource)
	target := cleanProjectionPath(request.Target, KubernetesTarget)
	if source != KubernetesSource {
		return "", "", fmt.Errorf("kubernetes source must be %s", KubernetesSource)
	}
	if target != KubernetesTarget {
		return "", "", fmt.Errorf("kubernetes target must be %s", KubernetesTarget)
	}
	return source, target, nil
}

func cleanProjectionPath(value, fallback string) string {
	value = strings.TrimSpace(value)
	if value == "" {
		value = fallback
	}
	return path.Clean("/" + strings.TrimPrefix(value, "/"))
}

func writeFile(root, rel, content string, mode os.FileMode) error {
	path := filepath.Join(root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return fmt.Errorf("create parent for %s: %w", rel, err)
	}
	if err := os.WriteFile(path, []byte(content), mode); err != nil {
		return fmt.Errorf("write %s: %w", rel, err)
	}
	return nil
}

func writeSymlink(root, rel, target string) error {
	path := filepath.Join(root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return fmt.Errorf("create parent for %s: %w", rel, err)
	}
	current, err := os.Readlink(path)
	if err == nil {
		if current == target {
			return nil
		}
		return fmt.Errorf("symlink %s points to %s, want %s", rel, current, target)
	}
	if !os.IsNotExist(err) {
		return fmt.Errorf("inspect %s: %w", rel, err)
	}
	if err := os.Symlink(target, path); err != nil {
		return fmt.Errorf("link %s: %w", rel, err)
	}
	return nil
}

func removePath(root, rel string) error {
	path := filepath.Join(root, filepath.FromSlash(rel))
	if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("remove %s: %w", rel, err)
	}
	return nil
}
