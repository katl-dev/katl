package generation

import (
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/katl-dev/katl/internal/systemdunit"
	"github.com/katl-dev/katl/internal/workstationtest"
)

func TestRenderState(t *testing.T) {
	assets, err := RenderState(StateRequest{})
	if err != nil {
		t.Fatalf("RenderState() error = %v", err)
	}
	for _, want := range []string{
		"d /run/systemd/logind.conf.d 0755 root root -",
		"d /var/lib/katl 0755 root root -",
		"d /var/lib/katl/boot 0755 root root -",
		"d /var/lib/katl/generations 0755 root root -",
		"d /var/lib/katl/install/logs 0755 root root -",
		"d /var/lib/katl/operations 0750 root root -",
		"d /var/lib/katl/agent 0700 root root -",
		"d /var/lib/katl/cluster 0750 root root -",
		"d /var/lib/katl/config-requests 0750 root root -",
		"d /var/lib/katl/kubernetes/etc-kubernetes 0755 root root -",
		"z /var/lib/katl/kubernetes/etc-kubernetes/pki 0755 root root -",
		"z /var/lib/katl/kubernetes/etc-kubernetes/pki/etcd 0755 root root -",
		"d /var/lib/katl/kubernetes/cni/bin 0755 root root -",
		"d /var/lib/katl/kubernetes/cni/net.d 0755 root root -",
		"d /var/lib/katl/home 0755 root root -",
		"d /var/lib/katl/home/katl 0700 katl katl -",
		"d /var/lib/containerd 0755 root root -",
		"d /var/lib/etcd 0755 root root -",
		"d /var/lib/kubelet 0755 root root -",
		"d /var/log/journal 2755 root systemd-journal -",
	} {
		if !strings.Contains(assets.Tmpfiles, want) {
			t.Fatalf("tmpfiles missing %q:\n%s", want, assets.Tmpfiles)
		}
	}
	if strings.Contains(assets.Tmpfiles, "/etc/kubernetes") {
		t.Fatalf("tmpfiles must not create mutable /etc projection target:\n%s", assets.Tmpfiles)
	}
}

func TestRenderKubernetesProjection(t *testing.T) {
	unit, err := RenderKubernetesProjection(KubernetesProjectionRequest{})
	if err != nil {
		t.Fatalf("RenderKubernetesProjection() error = %v", err)
	}
	want := `[Unit]
Description=Project persistent Kubernetes configuration
Documentation=man:systemd.mount(5)
DefaultDependencies=no
After=var.mount systemd-confext.service
Before=kubelet.service katl-kubeadm-ready.target
Conflicts=umount.target
Before=umount.target
RequiresMountsFor=/var/lib/katl/kubernetes/etc-kubernetes

[Mount]
What=/var/lib/katl/kubernetes/etc-kubernetes
Where=/etc/kubernetes
Type=none
Options=bind,rw
`
	if unit != want {
		t.Fatalf("etc-kubernetes.mount:\n%s\nwant:\n%s", unit, want)
	}
}

func TestStateCheckService(t *testing.T) {
	assets, err := RenderState(StateRequest{})
	if err != nil {
		t.Fatalf("RenderState() error = %v", err)
	}
	want := `[Unit]
Description=Check Katl writable state projections
Requires=var.mount etc-kubernetes.mount
After=var.mount etc-kubernetes.mount
Before=katl-kubeadm-ready.target

[Service]
Type=oneshot
StandardOutput=journal+console
SyslogIdentifier=katl-state-projection
ExecStart=/usr/bin/printf 'Katl state projection ready\n'

[Install]
`
	if assets.StateCheckService != want {
		t.Fatalf("katl-state-projection-check.service:\n%s\nwant:\n%s", assets.StateCheckService, want)
	}
}

func TestGenerationActivationService(t *testing.T) {
	assets, err := RenderState(StateRequest{})
	if err != nil {
		t.Fatalf("RenderState() error = %v", err)
	}
	want := `[Unit]
Description=Activate selected Katl generation extensions
Documentation=man:systemd-sysext(8) man:systemd-confext(8)
DefaultDependencies=no
Requires=var.mount
After=var.mount
# Activation reads boot state on the EFI partition.
RequiresMountsFor=/efi
Before=systemd-sysext.service systemd-confext.service
# Only systemd-confext.service pulls activation in. systemd-sysext.service stays
# inactive when it has nothing to merge, so every later start job for it would
# rerun activation over a configuration applied live.

[Service]
Type=oneshot
StandardOutput=journal+console
SyslogIdentifier=katl-generation-activate
ExecStart=/usr/lib/katl/runtime/katl-generation-activate --root=/

[Install]
RequiredBy=systemd-confext.service
`
	if assets.GenerationActivate != want {
		t.Fatalf("katl-generation-activate.service:\n%s\nwant:\n%s", assets.GenerationActivate, want)
	}
	if !strings.Contains(assets.HostConfigPrepare, "After=systemd-sysext.service systemd-confext.service") ||
		!strings.Contains(assets.HostConfigPrepare, "Requires=systemd-sysext.service systemd-confext.service") ||
		!strings.Contains(assets.HostConfigPrepare, "Before=systemd-networkd.service") ||
		strings.Contains(assets.HostConfigPrepare, "systemd-udev-trigger.service") {
		t.Fatalf("katl-host-config-prepare.service:\n%s", assets.HostConfigPrepare)
	}
	if !strings.Contains(assets.HostConfigVerify, "After=katl-host-config-prepare.service") ||
		strings.Contains(assets.HostConfigVerify, "systemd-udev-trigger.service") {
		t.Fatalf("katl-host-config-verify.service:\n%s", assets.HostConfigVerify)
	}
}

func TestKubeadmReadyRuntimeUnits(t *testing.T) {
	assets, err := RenderState(StateRequest{})
	if err != nil {
		t.Fatalf("RenderState() error = %v", err)
	}
	wantTarget := `[Unit]
Description=Katl kubeadm-ready handoff point
Documentation=man:systemd.target(5)
ConditionFileIsExecutable=/usr/bin/kubeadm
ConditionFileIsExecutable=/usr/bin/crictl
# systemd-sysext.service is only ordered: a kubelet restart queues start jobs
# for what this target requires, and on a node that merged nothing at boot
# that job would merge images placed since.
Requires=systemd-confext.service containerd.service kubelet.service etc-kubernetes.mount katl-state-projection-check.service katlc-agent.service
After=systemd-sysext.service systemd-confext.service containerd.service kubelet.service etc-kubernetes.mount katl-state-projection-check.service katlc-agent.service
# kubeadm and the kubelet come from the mounted Kubernetes payload.
After=katl-extension-mount.service

[Install]
`
	if assets.KubeadmReadyTarget != wantTarget {
		t.Fatalf("katl-kubeadm-ready.target:\n%s\nwant:\n%s", assets.KubeadmReadyTarget, wantTarget)
	}
	wantActivate := `[Unit]
Description=Activate the committed Katl Kubernetes runtime
Documentation=man:systemd-confext(8) man:systemd-sysext(8)
Requires=katl-system-extensions-reload.service
After=katl-system-extensions-reload.service
ConditionFileIsExecutable=/usr/bin/kubeadm
ConditionFileIsExecutable=/usr/bin/kubelet

[Service]
Type=oneshot
RemainAfterExit=yes
ExecStart=/usr/bin/systemctl start katl-kubeadm-ready.target

[Install]
WantedBy=multi-user.target
`
	if assets.KubeadmActivate != wantActivate {
		t.Fatalf("katl-kubeadm-activate.service:\n%s\nwant:\n%s", assets.KubeadmActivate, wantActivate)
	}
	wantContainerd := `[Unit]
Requires=var.mount katl-extension-merge-check.service
After=var.mount katl-extension-merge-check.service
Before=katl-kubeadm-ready.target
RequiresMountsFor=/var/lib/containerd
`
	if assets.ContainerdDropIn != wantContainerd {
		t.Fatalf("containerd drop-in:\n%s\nwant:\n%s", assets.ContainerdDropIn, wantContainerd)
	}
	wantKubelet := `[Unit]
ConditionPathExists=/var/lib/kubelet/config.yaml
Requires=containerd.service etc-kubernetes.mount
Wants=systemd-logind.service
After=var.mount containerd.service etc-kubernetes.mount systemd-logind.service systemd-tmpfiles-setup.service
# A pod started before a volume mounts keeps the empty directory beneath it.
# Ordering only: kubelet still starts when activation fails.
After=katl-volumes-activate.service
# The kubelet comes from the mounted Kubernetes payload.
After=katl-extension-mount.service
Before=katl-kubeadm-ready.target
RequiresMountsFor=/var/lib/kubelet /etc/kubernetes

[Service]
Type=notify
NotifyAccess=main
ExecStartPre=/usr/lib/katl/runtime/katl-kubelet-startup
Environment=KUBELET_EXTRA_ARGS=
`
	if assets.KubeletDropIn != wantKubelet {
		t.Fatalf("kubelet drop-in:\n%s\nwant:\n%s", assets.KubeletDropIn, wantKubelet)
	}
}

func TestBootHealthRuntimeUnits(t *testing.T) {
	assets, err := RenderState(StateRequest{})
	if err != nil {
		t.Fatalf("RenderState() error = %v", err)
	}
	wantComplete := `[Unit]
Description=Katl boot-complete promotion point
Documentation=man:systemd.target(5)
# Reached once boot health passed, after any wait for a missing management
# link. katl-boot-health.service pulls it in, so no wait holds multi-user.target.
Requires=katl-boot-health.service katl-boot-link-wait.service
After=katl-boot-health.service katl-boot-link-wait.service
`
	if assets.BootCompleteTarget != wantComplete {
		t.Fatalf("katl-boot-complete.target:\n%s\nwant:\n%s", assets.BootCompleteTarget, wantComplete)
	}
	wantSettled := `[Unit]
Description=Katl boot health settled for this boot
Documentation=man:systemd.target(5)
# Reached when boot health finishes with any result, including when a unit it
# requires fails to start. Management holds node mutations until then.
Wants=katl-boot-health.service
After=katl-boot-health.service katl-boot-recovery.service
# A hung boot-health dependency must not hold management mutations forever.
# Encrypted state lifts this: its console wait for a recovery key has no limit.
JobTimeoutSec=10min

[Install]
WantedBy=multi-user.target
`
	if assets.BootHealthSettled != wantSettled {
		t.Fatalf("katl-boot-health-settled.target:\n%s\nwant:\n%s", assets.BootHealthSettled, wantSettled)
	}
	wantHealth := `[Unit]
Description=Record successful Katl boot health
Documentation=man:systemd.service(5)
Requires=etc-kubernetes.mount katl-extension-merge-check.service katl-system-extensions-activate.service katl-configured-units-check.service katlc-agent.service systemd-networkd.service sshd.service
# Volume identity is disk state, not generation health: a refused volume is
# reported in node status without failing or rolling back the generation.
Wants=katl-volumes-activate.service
# Pulls the success barrier into the boot. Unlike a target's, a service's
# Wants= adds no ordering, so a link wait holds only units ordered after it.
Wants=katl-boot-complete.target
After=etc-kubernetes.mount katl-extension-merge-check.service katl-system-extensions-activate.service katl-configured-units-check.service katl-volumes-activate.service katlc-agent.service systemd-networkd.service sshd.service
Before=katl-boot-complete.target
OnFailure=katl-boot-recovery.service
RequiresMountsFor=/efi /var/lib/katl

[Service]
Type=oneshot
StandardOutput=journal+console
SyslogIdentifier=katl-boot-health
ExecStart=/usr/lib/katl/runtime/katl-boot-health --root=/ --result=success --reason=katl-boot-complete.target

[Install]
RequiredBy=katl-boot-complete.target
`
	if assets.BootHealthService != wantHealth {
		t.Fatalf("katl-boot-health.service:\n%s\nwant:\n%s", assets.BootHealthService, wantHealth)
	}
	wantRecovery := `[Unit]
Description=Recover a failed Katl boot trial
Documentation=man:systemd.unit(5) man:systemd.service(5)
SuccessAction=reboot
Requires=var.mount
After=var.mount
RequiresMountsFor=/efi /var/lib/katl

[Service]
Type=oneshot
StandardOutput=journal+console
SyslogIdentifier=katl-boot-recovery
ExecStart=/usr/lib/katl/runtime/katl-boot-health --root=/ --result=failure --reason=katl-boot-health.service-failed
`
	if assets.BootRecoveryService != wantRecovery {
		t.Fatalf("katl-boot-recovery.service:\n%s\nwant:\n%s", assets.BootRecoveryService, wantRecovery)
	}
	wantDeadman := `[Unit]
Description=Fail Katl boot health after deadline
Documentation=man:systemd.service(5)
SuccessAction=reboot
Requires=var.mount
After=var.mount
RequiresMountsFor=/efi /var/lib/katl

[Service]
Type=oneshot
StandardOutput=journal+console
SyslogIdentifier=katl-boot-deadman
ExecStart=/usr/lib/katl/runtime/katl-boot-health --root=/ --result=timeout --reason=katl-boot-health-deadline-expired
`
	if assets.BootDeadmanService != wantDeadman {
		t.Fatalf("katl-boot-deadman.service:\n%s\nwant:\n%s", assets.BootDeadmanService, wantDeadman)
	}

	// The wait holds the barrier until it ends; a failed or restarted wait
	// must neither trigger recovery nor repeat a confirm.
	wait, err := systemdunit.RuntimeUnits.ReadFile("units/katl-boot-link-wait.service")
	if err != nil {
		t.Fatal(err)
	}
	for _, line := range []string{
		"Requires=katl-boot-health.service", "After=katl-boot-health.service", "Before=katl-boot-complete.target",
		"Type=oneshot", "TimeoutStartSec=infinity", "ExecStart=/usr/lib/katl/runtime/katl-boot-health --root=/ --await-link",
	} {
		if !slices.Contains(strings.Split(string(wait), "\n"), line) {
			t.Errorf("katl-boot-link-wait.service lacks %q:\n%s", line, wait)
		}
	}
	for _, directive := range []string{"OnFailure=", "Restart="} {
		if strings.Contains(string(wait), directive) {
			t.Errorf("katl-boot-link-wait.service sets %s:\n%s", directive, wait)
		}
	}
}

func TestAgentRuntimeUnit(t *testing.T) {
	assets, err := RenderState(StateRequest{})
	if err != nil {
		t.Fatalf("RenderState() error = %v", err)
	}
	want := `[Unit]
Description=Run Katl node management agent
Documentation=man:systemd.service(5)
Requires=var.mount
Wants=network-online.target
# Ordered after generation activation without pulling it in: a start job for
# that oneshot runs it again, so restarting the agent would rerun it. Boot
# health requires activation through the extension units, so a failed
# activation still fails boot health while the agent stays reachable.
After=local-fs.target var.mount katl-generation-activate.service network-online.target
Before=katl-kubeadm-ready.target
RequiresMountsFor=/efi /var/lib/katl

[Service]
Type=notify-reload
ExecStart=/usr/bin/katlc agent serve --root=/ --listen tcp://0.0.0.0:9443
Restart=on-failure
RestartSec=5s
StandardOutput=journal
StandardError=journal
SyslogIdentifier=katlc-agent
NoNewPrivileges=yes

[Install]
WantedBy=multi-user.target
`
	if assets.AgentService != want {
		t.Fatalf("katlc-agent.service:\n%s\nwant:\n%s", assets.AgentService, want)
	}
}

func TestWriteState(t *testing.T) {
	root := t.TempDir()
	legacySystemdRoot := filepath.Join(root, "etc/systemd/system")
	if err := os.MkdirAll(filepath.Join(legacySystemdRoot, "katl-kubeadm-ready.target.requires"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(legacySystemdRoot, "multi-user.target.wants"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(legacySystemdRoot, "katl-operation@.service"), []byte("old operation unit"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(legacySystemdRoot, "katl-operation-reconcile.service"), []byte("old reconcile unit"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("../katl-operation-reconcile.service", filepath.Join(legacySystemdRoot, "katl-kubeadm-ready.target.requires/katl-operation-reconcile.service")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("../katl-state-projection-check.service", filepath.Join(legacySystemdRoot, "multi-user.target.wants/katl-state-projection-check.service")); err != nil {
		t.Fatal(err)
	}
	// Before the management-link wait, multi-user.target wanted the success barrier.
	if err := os.Symlink("../katl-boot-complete.target", filepath.Join(legacySystemdRoot, "multi-user.target.wants/katl-boot-complete.target")); err != nil {
		t.Fatal(err)
	}

	assets, err := WriteState(root, StateRequest{})
	if err != nil {
		t.Fatalf("WriteState() error = %v", err)
	}
	assertMissing(t, filepath.Join(root, "etc/systemd/system/var.mount"))
	assertMissing(t, filepath.Join(root, "etc/systemd/system/efi.mount"))
	assertFile(t, filepath.Join(root, "etc/systemd/system/etc-kubernetes.mount"), assets.EtcKubernetesMount)
	assertFile(t, filepath.Join(root, "etc/systemd/system/katl-generation-activate.service"), assets.GenerationActivate)
	assertFile(t, filepath.Join(root, "etc/systemd/system/katl-host-config-prepare.service"), assets.HostConfigPrepare)
	assertFile(t, filepath.Join(root, "etc/systemd/system/katl-host-config-verify.service"), assets.HostConfigVerify)
	assertFile(t, filepath.Join(root, "etc/systemd/system/katl-system-extensions-reload.service"), assets.ExtensionReload)
	assertFile(t, filepath.Join(root, "etc/systemd/system/katl-system-extensions-activate.service"), assets.ExtensionActivate)
	assertFile(t, filepath.Join(root, "etc/systemd/system/katl-configured-units-check.service"), assets.ConfiguredUnitsCheck)
	assertFile(t, filepath.Join(root, "etc/systemd/system/katl-kubeadm-activate.service"), assets.KubeadmActivate)
	assertSymlink(t, filepath.Join(root, "etc/systemd/system/multi-user.target.wants/katl-kubeadm-activate.service"), "../katl-kubeadm-activate.service")
	assertFile(t, filepath.Join(root, "etc/systemd/system/katl-kubeadm-ready.target"), assets.KubeadmReadyTarget)
	assertMissing(t, filepath.Join(root, "etc/systemd/system/multi-user.target.wants/katl-kubeadm-ready.target"))
	assertFile(t, filepath.Join(root, "etc/systemd/system/katl-boot-complete.target"), assets.BootCompleteTarget)
	assertFile(t, filepath.Join(root, "etc/systemd/system/katl-boot-health.service"), assets.BootHealthService)
	assertFile(t, filepath.Join(root, "etc/systemd/system/katl-boot-health-settled.target"), assets.BootHealthSettled)
	assertSymlink(t, filepath.Join(root, "etc/systemd/system/multi-user.target.wants/katl-boot-health-settled.target"), "../katl-boot-health-settled.target")
	assertFile(t, filepath.Join(root, "etc/systemd/system/katl-boot-recovery.service"), assets.BootRecoveryService)
	assertFile(t, filepath.Join(root, "etc/systemd/system/katl-boot-deadman.service"), assets.BootDeadmanService)
	assertMissing(t, filepath.Join(root, "etc/systemd/system/multi-user.target.wants/katl-boot-complete.target"))
	assertSymlink(t, filepath.Join(root, "etc/systemd/system/katl-boot-complete.target.requires/katl-boot-health.service"), "../katl-boot-health.service")
	// Only activation starts the deadline, for a boot trial.
	if _, err := os.Lstat(filepath.Join(root, "etc/systemd/system/timers.target.wants/katl-boot-deadman.timer")); !os.IsNotExist(err) {
		t.Fatalf("katl-boot-deadman.timer is enabled at boot: %v", err)
	}
	assertFile(t, filepath.Join(root, "etc/systemd/system/containerd.service.d/10-katl-runtime.conf"), assets.ContainerdDropIn)
	assertFile(t, filepath.Join(root, "etc/systemd/system/kubelet.service.d/10-katl-runtime.conf"), assets.KubeletDropIn)
	assertSymlink(t, filepath.Join(root, "etc/systemd/logind.conf.d/99-kubelet.conf"), "/run/systemd/logind.conf.d/99-kubelet.conf")
	assertMissing(t, filepath.Join(root, "etc/systemd/system/systemd-sysext.service.requires/katl-generation-activate.service"))
	assertSymlink(t, filepath.Join(root, "etc/systemd/system/systemd-confext.service.requires/katl-generation-activate.service"), "../katl-generation-activate.service")
	assertFile(t, filepath.Join(root, "etc/systemd/system/katl-state-projection-check.service"), assets.StateCheckService)
	assertMissing(t, filepath.Join(root, "etc/systemd/system/multi-user.target.wants/katl-state-projection-check.service"))
	assertFile(t, filepath.Join(root, "etc/systemd/system/katlc-agent.service"), assets.AgentService)
	assertSymlink(t, filepath.Join(root, "etc/systemd/system/multi-user.target.wants/katlc-agent.service"), "../katlc-agent.service")
	assertMissing(t, filepath.Join(root, "etc/systemd/system/katl-operation@.service"))
	assertMissing(t, filepath.Join(root, "etc/systemd/system/katl-operation-reconcile.service"))
	assertMissing(t, filepath.Join(root, "etc/systemd/system/katl-kubeadm-ready.target.requires/katl-operation-reconcile.service"))
	assertMissing(t, filepath.Join(root, "etc/systemd/system/multi-user.target.wants/kubelet.service"))
	assertMissing(t, filepath.Join(root, "etc/systemd/system/katl-kubeadm-init.service"))
	assertMissing(t, filepath.Join(root, "etc/systemd/system/katl-kubeadm-join.service"))
	assertFile(t, filepath.Join(root, "etc/tmpfiles.d/katl-state.conf"), assets.Tmpfiles)
	assertDir(t, filepath.Join(root, "var/lib/katl"), 0o755)
	assertDir(t, filepath.Join(root, "var/lib/katl/boot"), 0o755)
	assertDir(t, filepath.Join(root, "var/lib/katl/generations"), 0o755)
	assertDir(t, filepath.Join(root, "var/lib/katl/install/logs"), 0o755)
	assertDir(t, filepath.Join(root, "var/lib/katl/operations"), 0o750)
	assertDir(t, filepath.Join(root, "var/lib/katl/agent"), 0o700)
	assertDir(t, filepath.Join(root, "var/lib/katl/cluster"), 0o750)
	assertDir(t, filepath.Join(root, "var/lib/katl/config-requests"), 0o750)
	assertDir(t, filepath.Join(root, "var/lib/katl/kubernetes/etc-kubernetes"), 0o755)
	assertDir(t, filepath.Join(root, "var/lib/katl/ssh/host-keys"), 0o700)
	assertDir(t, filepath.Join(root, "var/lib/containerd"), 0o755)
	assertDir(t, filepath.Join(root, "var/lib/kubelet"), 0o755)
	assertDir(t, filepath.Join(root, "var/log/journal"), 0o755)
	assertDir(t, filepath.Join(root, "etc/kubernetes"), 0o755)
}

func TestRuntimeStaticStateUnits(t *testing.T) {
	assets, err := RenderState(StateRequest{})
	if err != nil {
		t.Fatalf("RenderState() error = %v", err)
	}
	root := repoRoot(t)
	systemdRoot := filepath.Join(root, "mkosi.profiles/runtime/mkosi.extra/usr/lib/systemd/system")

	// The system disk generator owns /efi and /var; static units would mount
	// partitions by label from whichever disk carries it.
	assertMissing(t, filepath.Join(systemdRoot, "var.mount"))
	assertMissing(t, filepath.Join(systemdRoot, "efi.mount"))
	assertRepoFile(t, filepath.Join(systemdRoot, "etc-kubernetes.mount"), assets.EtcKubernetesMount)
	assertRepoFile(t, filepath.Join(systemdRoot, "katl-generation-activate.service"), assets.GenerationActivate)
	assertRepoFile(t, filepath.Join(systemdRoot, "katl-host-config-prepare.service"), assets.HostConfigPrepare)
	assertRepoFile(t, filepath.Join(systemdRoot, "katl-extension-merge-check.service"), assets.ExtensionMergeCheck)
	assertRepoFile(t, filepath.Join(systemdRoot, "katl-host-config-verify.service"), assets.HostConfigVerify)
	assertRepoFile(t, filepath.Join(systemdRoot, "katl-system-extensions-reload.service"), assets.ExtensionReload)
	assertRepoFile(t, filepath.Join(systemdRoot, "katl-configured-units-check.service"), assets.ConfiguredUnitsCheck)
	assertRepoFile(t, filepath.Join(systemdRoot, "katl-volumes.target"), assets.VolumesTarget)
	assertRepoFile(t, filepath.Join(systemdRoot, "katl-volumes-activate.service"), assets.VolumesActivate)
	assertRepoFile(t, filepath.Join(systemdRoot, "katl-kubeadm-activate.service"), assets.KubeadmActivate)
	assertRepoFile(t, filepath.Join(systemdRoot, "katl-kubeadm-ready.target"), assets.KubeadmReadyTarget)
	assertRepoFile(t, filepath.Join(systemdRoot, "katl-boot-complete.target"), assets.BootCompleteTarget)
	assertRepoFile(t, filepath.Join(systemdRoot, "katl-boot-health.service"), assets.BootHealthService)
	assertRepoFile(t, filepath.Join(systemdRoot, "katl-boot-health-settled.target"), assets.BootHealthSettled)
	assertSymlink(t, filepath.Join(systemdRoot, "multi-user.target.wants/katl-boot-health-settled.target"), "../katl-boot-health-settled.target")
	assertRepoFile(t, filepath.Join(systemdRoot, "katl-boot-recovery.service"), assets.BootRecoveryService)
	assertRepoFile(t, filepath.Join(systemdRoot, "katl-boot-deadman.service"), assets.BootDeadmanService)
	assertRepoFile(t, filepath.Join(systemdRoot, "containerd.service.d/10-katl-runtime.conf"), assets.ContainerdDropIn)
	assertRepoFile(t, filepath.Join(systemdRoot, "kubelet.service.d/10-katl-runtime.conf"), assets.KubeletDropIn)
	assertSymlink(t, filepath.Join(root, "mkosi.profiles/runtime/mkosi.extra/etc/systemd/logind.conf.d/99-kubelet.conf"), "/run/systemd/logind.conf.d/99-kubelet.conf")
	assertRepoFile(t, filepath.Join(systemdRoot, "katl-state-projection-check.service"), assets.StateCheckService)
	assertRepoFile(t, filepath.Join(systemdRoot, "katlc-agent.service"), assets.AgentService)
	assertRepoFile(t, filepath.Join(root, "mkosi.profiles/runtime/mkosi.extra/usr/lib/tmpfiles.d/katl-state.conf"), assets.Tmpfiles)

	assertMissing(t, filepath.Join(systemdRoot, "local-fs.target.wants/etc-kubernetes.mount"))
	assertMissing(t, filepath.Join(systemdRoot, "multi-user.target.wants/katl-kubeadm-ready.target"))
	assertSymlink(t, filepath.Join(systemdRoot, "multi-user.target.wants/katl-kubeadm-activate.service"), "../katl-kubeadm-activate.service")
	assertMissing(t, filepath.Join(systemdRoot, "multi-user.target.wants/katl-boot-complete.target"))
	assertSymlink(t, filepath.Join(systemdRoot, "multi-user.target.wants/katlc-agent.service"), "../katlc-agent.service")
	assertMissing(t, filepath.Join(systemdRoot, "multi-user.target.wants/katl-state-projection-check.service"))
	assertMissing(t, filepath.Join(systemdRoot, "timers.target.wants/katl-boot-deadman.timer"))
	assertMissing(t, filepath.Join(systemdRoot, "systemd-sysext.service.requires/katl-generation-activate.service"))
	assertSymlink(t, filepath.Join(systemdRoot, "systemd-confext.service.requires/katl-generation-activate.service"), "../katl-generation-activate.service")
	assertSymlink(t, filepath.Join(systemdRoot, "katl-boot-complete.target.requires/katl-boot-health.service"), "../katl-boot-health.service")
	assertMissing(t, filepath.Join(systemdRoot, "katl-operation@.service"))
	assertMissing(t, filepath.Join(systemdRoot, "katl-operation-reconcile.service"))
	assertMissing(t, filepath.Join(systemdRoot, "katl-kubeadm-ready.target.requires/katl-operation-reconcile.service"))
}

func TestKubernetesProjectionRejectsPath(t *testing.T) {
	tests := []struct {
		name    string
		request KubernetesProjectionRequest
		want    string
	}{
		{name: "run source", request: KubernetesProjectionRequest{Source: "/run/katl/kubernetes", Target: KubernetesTarget}, want: "source"},
		{name: "broad etc target", request: KubernetesProjectionRequest{Source: KubernetesSource, Target: "/etc"}, want: "target"},
		{name: "sibling etc target", request: KubernetesProjectionRequest{Source: KubernetesSource, Target: "/etc/ssh"}, want: "target"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := RenderKubernetesProjection(tt.request)
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("RenderKubernetesProjection() error = %v, want %q", err, tt.want)
			}
		})
	}
}

func TestStateUnitsVerify(t *testing.T) {
	if os.Getenv("KATL_VERIFY_SYSTEMD_UNITS") != "1" {
		t.Skip("set KATL_VERIFY_SYSTEMD_UNITS=1 to run systemd-analyze verify")
	}
	workstationtest.Tool(t, "systemd-analyze")
	root := t.TempDir()
	writeStateVerifyFixture(t, root)

	argv := append([]string{"systemd-analyze", "verify", "--root=" + root}, stateVerifyUnits()...)
	cmd := exec.Command(argv[0], argv[1:]...)
	output, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("systemd-analyze verify failed: %v\n%s", err, output)
	}
}

func writeStateVerifyFixture(t *testing.T, root string) {
	t.Helper()
	if _, err := WriteState(root, StateRequest{}); err != nil {
		t.Fatalf("WriteState() error = %v", err)
	}
	// katl-system-disk-generator supplies var.mount at boot.
	writeUnit(t, root, "usr/lib/systemd/system/var.mount", "[Unit]\nDescription=Katl state\n[Mount]\nWhat=/dev/disk/by-diskseq/1-part5\nWhere=/var\nType=ext4\n")
	writeUnit(t, root, "usr/lib/systemd/system/local-fs.target", "[Unit]\nDescription=Local File Systems\n")
	writeUnit(t, root, "usr/lib/systemd/system/multi-user.target", "[Unit]\nDescription=Multi-User System\n")
	writeUnit(t, root, "usr/lib/systemd/system/timers.target", "[Unit]\nDescription=Timers\n")
	writeUnit(t, root, "usr/lib/systemd/system/umount.target", "[Unit]\nDescription=Unmount All Filesystems\n")
	writeUnit(t, root, "usr/lib/systemd/system/sysinit.target", "[Unit]\nDescription=System Initialization\n")
	writeUnit(t, root, "usr/lib/systemd/system/systemd-sysext.service", "[Unit]\nDescription=System Extension Images\nDefaultDependencies=no\nAfter=local-fs.target\nBefore=sysinit.target systemd-tmpfiles-setup.service\n[Service]\nType=oneshot\nExecStart=/usr/bin/true\n")
	writeUnit(t, root, "usr/lib/systemd/system/systemd-confext.service", "[Unit]\nDescription=System Configuration Extension Images\nDefaultDependencies=no\nAfter=local-fs.target\nBefore=sysinit.target systemd-tmpfiles-setup.service\n[Service]\nType=oneshot\nExecStart=/usr/bin/true\n")
	writeUnit(t, root, "usr/lib/systemd/system/systemd-modules-load.service", "[Unit]\nDescription=Load Kernel Modules\n[Service]\nType=oneshot\nExecStart=/usr/bin/true\n")
	writeUnit(t, root, "usr/lib/systemd/system/systemd-sysctl.service", "[Unit]\nDescription=Apply Kernel Variables\n[Service]\nType=oneshot\nExecStart=/usr/bin/true\n")
	writeUnit(t, root, "usr/lib/systemd/system/systemd-udev-trigger.service", "[Unit]\nDescription=Coldplug Devices\n[Service]\nType=oneshot\nExecStart=/usr/bin/true\n")
	writeUnit(t, root, "usr/lib/systemd/system/systemd-logind.service", "[Unit]\nDescription=Login Management\n[Service]\nType=oneshot\nExecStart=/usr/bin/true\n")
	writeUnit(t, root, "usr/lib/systemd/system/systemd-tmpfiles-setup.service", "[Unit]\nDescription=Create Volatile Files\nDefaultDependencies=no\nAfter=local-fs.target\nBefore=sysinit.target\n[Service]\nType=oneshot\nExecStart=/usr/bin/true\n")
	writeUnit(t, root, "usr/lib/systemd/system/containerd.service", "[Unit]\nDescription=Containerd\n[Service]\nType=oneshot\nExecStart=/usr/bin/true\n")
	writeUnit(t, root, "usr/lib/systemd/system/kubelet.service", "[Unit]\nDescription=Kubelet\n[Service]\nType=oneshot\nExecStart=/usr/bin/true\n")
	writeUnit(t, root, "usr/lib/systemd/system/network-online.target", "[Unit]\nDescription=Network Online\n")
	writeUnit(t, root, "usr/lib/systemd/system/network-pre.target", "[Unit]\nDescription=Preparation for Network\n")
	writeUnit(t, root, "usr/lib/systemd/system/systemd-networkd.service", "[Unit]\nDescription=Network Configuration\nDefaultDependencies=no\nAfter=network-pre.target\n[Service]\nType=oneshot\nExecStart=/usr/bin/true\n")
	writeUnit(t, root, "usr/lib/systemd/system/sshd.service", "[Unit]\nDescription=OpenSSH server daemon\n[Service]\nType=oneshot\nExecStart=/usr/bin/true\n")
	writeUnit(t, root, "usr/lib/katl/runtime/katl-generation-activate", "#!/bin/sh\nexit 0\n")
	writeUnit(t, root, "usr/lib/katl/runtime/katl-host-config-activate", "#!/bin/sh\nexit 0\n")
	writeUnit(t, root, "usr/lib/katl/runtime/katl-boot-health", "#!/bin/sh\nexit 0\n")
	writeUnit(t, root, "usr/lib/katl/runtime/katl-kubelet-startup", "#!/bin/sh\nexit 0\n")
	writeUnit(t, root, "usr/bin/katlc", "#!/bin/sh\nexit 0\n")
	writeUnit(t, root, "usr/bin/printf", "#!/bin/sh\nexit 0\n")
	writeUnit(t, root, "usr/bin/systemctl", "#!/bin/sh\nexit 0\n")
	writeUnit(t, root, "usr/bin/true", "#!/bin/sh\nexit 0\n")
	for _, fixture := range []string{"usr/bin/katlc", "usr/bin/printf", "usr/bin/systemctl", "usr/bin/true", "usr/lib/katl/runtime/katl-generation-activate", "usr/lib/katl/runtime/katl-host-config-activate", "usr/lib/katl/runtime/katl-boot-health", "usr/lib/katl/runtime/katl-kubelet-startup"} {
		if err := os.Chmod(filepath.Join(root, filepath.FromSlash(fixture)), 0o755); err != nil {
			t.Fatalf("chmod %s fixture: %v", fixture, err)
		}
	}
	// These services run under the shipped sandbox, so verify them with the
	// drop-ins the image installs.
	for _, unit := range []string{"katl-volumes-activate.service", "katl-link-recovery.service", "katl-recovery-network.service"} {
		dropIns := filepath.Join(repoRoot(t), "mkosi.profiles/runtime/mkosi.extra/usr/lib/systemd/system", unit+".d")
		entries, err := os.ReadDir(dropIns)
		if err != nil {
			t.Fatalf("read %s drop-ins: %v", unit, err)
		}
		for _, entry := range entries {
			data, err := os.ReadFile(filepath.Join(dropIns, entry.Name()))
			if err != nil {
				t.Fatal(err)
			}
			writeUnit(t, root, "usr/lib/systemd/system/"+unit+".d/"+entry.Name(), string(data))
		}
	}
}

func repoRoot(t *testing.T) string {
	t.Helper()
	root, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatalf("resolve repository root: %v", err)
	}
	return root
}

func stateVerifyUnits() []string {
	return []string{
		"/etc/systemd/system/etc-kubernetes.mount",
		"/etc/systemd/system/katl-generation-activate.service",
		"/etc/systemd/system/katl-host-config-prepare.service",
		"/etc/systemd/system/katl-extension-merge-check.service",
		"/etc/systemd/system/katl-host-config-verify.service",
		"/etc/systemd/system/katl-system-extensions-reload.service",
		"/etc/systemd/system/katl-system-extensions-activate.service",
		"/etc/systemd/system/katl-deadline-expire@verify.service",
		"/etc/systemd/system/katl-deadline-extension-activation@verify.timer",
		"/etc/systemd/system/katl-deadline-kubelet-config-health@verify.timer",
		"/etc/systemd/system/katl-deadline-management-carrier@verify.timer",
		"/etc/systemd/system/katl-deadline-management-link@verify.timer",
		"/etc/systemd/system/katl-deadline-management-link-retry@verify.timer",
		"/etc/systemd/system/katl-link-recovery.service",
		"/etc/systemd/system/katl-recovery-network.service",
		"/etc/systemd/system/katl-configured-units-check.service",
		"/etc/systemd/system/katl-volumes-activate.service",
		"/etc/systemd/system/katl-kubeadm-ready.target",
		"/etc/systemd/system/katl-boot-complete.target",
		"/etc/systemd/system/katl-boot-health.service",
		"/etc/systemd/system/katl-boot-link-wait.service",
		"/etc/systemd/system/katl-boot-recovery.service",
		"/etc/systemd/system/katl-boot-deadman.service",
		"/etc/systemd/system/katl-boot-deadman.timer",
		"/etc/systemd/system/katl-state-projection-check.service",
		"/etc/systemd/system/katlc-agent.service",
		"/usr/lib/systemd/system/containerd.service",
		"/usr/lib/systemd/system/kubelet.service",
	}
}

func assertFile(t *testing.T, path string, want string) {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	if string(data) != want {
		t.Fatalf("%s:\n%s\nwant:\n%s", path, data, want)
	}
}

func assertRepoFile(t *testing.T, path string, want string) {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	if got := string(data); got != want {
		t.Fatalf("%s:\n%s\nwant:\n%s", path, got, want)
	}
}

func assertDir(t *testing.T, path string, mode os.FileMode) {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat %s: %v", path, err)
	}
	if !info.IsDir() {
		t.Fatalf("%s is not a directory", path)
	}
	if got := info.Mode().Perm(); got != mode {
		t.Fatalf("%s mode = %04o, want %04o", path, got, mode)
	}
}

func assertSymlink(t *testing.T, path string, want string) {
	t.Helper()
	got, err := os.Readlink(path)
	if err != nil {
		t.Fatalf("readlink %s: %v", path, err)
	}
	if got != want {
		t.Fatalf("%s -> %s, want %s", path, got, want)
	}
}

func writeUnit(t *testing.T, root string, rel string, content string) {
	t.Helper()
	path := filepath.Join(root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", rel, err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatalf("write %s: %v", rel, err)
	}
}
