package config

import (
	"reflect"
	"slices"
	"strings"
	"testing"
)

func TestValidateNodeConfigurationChangeDiagnostics(t *testing.T) {
	input := `
apiVersion: katl.dev/v1alpha1
kind: NodeConfigurationChange
metadata:
  sourceID: operator
  desiredVersion: "2"
apply:
  mode: next-boot
spec:
  clusterDefaults:
    identity:
      hostname: Bad_Host
      authorizedKeys: []
    hostAccountPolicy: {}
    networkd: {}
    kubernetes:
      kubeadm:
        configRef: missing
      sysext:
        activationPath: /run/extensions/kubernetes.raw
  nodeOverrides:
    cp-1:
      identity:
        authorizedKeys:
          - not-a-key
          - ssh-ed25519 not-a-real-public-key
    cp-1:
      identity:
        hostname: cp-1
`
	result := ValidateNodeConfigurationChange(input, Options{
		CheckKubeadmRefs: true,
		KubeadmConfigNames: map[string]struct{}{
			"control-plane": {},
		},
	})
	got := result.Strings()
	want := []string{
		`duplicate-node-name: spec.nodeOverrides.cp-1: node name "cp-1" is duplicated`,
		`invalid-hostname: spec.clusterDefaults.identity.hostname: "Bad_Host" must be a DNS hostname label`,
		`invalid-kubeadm-ref: spec.clusterDefaults.kubernetes.kubeadm.configRef: KubeadmConfig "missing" was not resolved`,
		`invalid-ssh-key: spec.nodeOverrides.cp-1.identity.authorizedKeys[0]: must be an SSH public key`,
		`invalid-ssh-key: spec.nodeOverrides.cp-1.identity.authorizedKeys[1]: must be an SSH public key`,
		`missing-ssh-key: spec.clusterDefaults.identity.authorizedKeys: authorizedKeys must contain at least one SSH public key`,
		`unsupported-activation-input: spec.clusterDefaults.kubernetes.sysext: direct Kubernetes sysext/confext activation input is not supported`,
		`unsupported-domain: spec.clusterDefaults.hostAccountPolicy: configuration domain is not supported`,
		`unsupported-domain: spec.clusterDefaults.networkd: configuration domain is not supported`,
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("diagnostics = %#v, want %#v", got, want)
	}
	if result.Accepted() {
		t.Fatal("Accepted() = true, want false")
	}
}

func TestValidateNodeConfigurationChangeAcceptsMinimalRuntimeConfig(t *testing.T) {
	input := `
apiVersion: katl.dev/v1alpha1
kind: NodeConfigurationChange
metadata:
  sourceID: operator
  desiredVersion: "2"
apply:
  mode: next-boot
spec:
  clusterDefaults:
    identity:
      hostname: cp-2
      authorizedKeys:
        - ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIDAxMjM0NTY3ODlhYmNkZWYwMTIzNDU2Nzg5YWJjZGVm katl
    hostConfiguration:
      enabledUnits:
        - systemd-timesyncd.service
      maskedUnits:
        - bluetooth.service
      sysfs:
        - name: /sys/module/printk/parameters/time
          value: N
      sets:
        uplink:
          files:
            - path: /etc/systemd/network/20-uplink.network
              content: |
                [Match]
                Name=ens3
                [Network]
                DHCP=yes
    kubernetes:
      kubeadm:
        configRef: control-plane
`
	result := ValidateNodeConfigurationChange(input, Options{
		CheckKubeadmRefs: true,
		KubeadmConfigNames: map[string]struct{}{
			"control-plane": {},
		},
	})
	if !result.Accepted() {
		t.Fatalf("diagnostics = %#v, want accepted", result.Strings())
	}
}

func TestValidateNodeConfigurationChangeAcceptsControlPlaneEndpointOwnership(t *testing.T) {
	tests := map[string]string{
		"external": `
      controlPlaneEndpoint:
        managed: false`,
		"managed": `
      controlPlaneEndpoint:
        managed: true
        config:
          host: 192.0.2.10
          advertisement:
            vip: 192.0.2.10`,
	}
	for name, overlay := range tests {
		t.Run(name, func(t *testing.T) {
			input := `
apiVersion: katl.dev/v1alpha1
kind: NodeConfigurationChange
metadata:
  sourceID: operator
  desiredVersion: "2"
apply:
  mode: auto
spec:
  nodeOverrides:
    cp-1:` + overlay + "\n"
			result := ValidateNodeConfigurationChange(input, Options{})
			if !result.Accepted() {
				t.Fatalf("diagnostics = %#v, want accepted", result.Strings())
			}
		})
	}
}

func TestValidateNodeConfigurationChangeRejectsInvalidControlPlaneEndpointOwnership(t *testing.T) {
	input := `
apiVersion: katl.dev/v1alpha1
kind: NodeConfigurationChange
metadata:
  sourceID: operator
  desiredVersion: "2"
apply:
  mode: auto
spec:
  nodeOverrides:
    cp-1:
      controlPlaneEndpoint:
        managed: false
        config:
          host: 192.0.2.10
        internal: true
`
	result := ValidateNodeConfigurationChange(input, Options{})
	want := []string{
		`invalid-field: spec.nodeOverrides.cp-1.controlPlaneEndpoint.config: config must be omitted when managed is false`,
		`unsupported-field: spec.nodeOverrides.cp-1.controlPlaneEndpoint.internal: controlPlaneEndpoint field is not supported`,
	}
	if got := result.Strings(); !reflect.DeepEqual(got, want) {
		t.Fatalf("diagnostics = %#v, want %#v", got, want)
	}
}

func TestValidateNodeConfigurationChangeAcceptsInlineKubeadmRef(t *testing.T) {
	input := `
apiVersion: katl.dev/v1alpha1
kind: NodeConfigurationChange
metadata:
  sourceID: operator
  desiredVersion: "2"
apply:
  mode: next-boot
spec:
  kubeadmConfigs:
    control-plane-profiled:
      config: |
        apiVersion: kubeadm.k8s.io/v1beta4
        kind: ClusterConfiguration
        kubernetesVersion: v1.36.0
  clusterDefaults:
    kubernetes:
      kubeadm:
        configRef: control-plane-profiled
`
	result := ValidateNodeConfigurationChange(input, Options{CheckKubeadmRefs: true})
	if !result.Accepted() {
		t.Fatalf("diagnostics = %#v, want accepted", result.Strings())
	}
}

func TestValidateNodeConfigurationChangeAcceptsCompiledSystemExtensions(t *testing.T) {
	input := `
apiVersion: katl.dev/v1alpha1
kind: NodeConfigurationChange
metadata:
  sourceID: operator
  desiredVersion: "2"
apply:
  mode: next-boot
spec:
  systemExtensionPayloads:
    - ref:
        name: routing.raw
        role: systemd-sysext
        mediaType: application/vnd.katl.sysext.raw.v1
        digest: sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa
        sizeBytes: 2
      data: AQI=
  clusterDefaults:
    systemExtensions:
      - name: routing
        state: present
        bundle: registry.example/routing:v1
`
	result := ValidateNodeConfigurationChange(input, Options{})
	if !result.Accepted() {
		t.Fatalf("diagnostics = %#v, want accepted", result.Strings())
	}
}

func TestValidateNodeConfigurationChangeAcceptsVolumes(t *testing.T) {
	input := `
apiVersion: katl.dev/v1alpha1
kind: NodeConfigurationChange
metadata:
  sourceID: operator
  desiredVersion: "2"
apply:
  mode: live
spec:
  nodeOverrides:
    cp-1:
      volumes:
        - name: data
          selector:
            partition: {}
          filesystem: xfs
`
	result := ValidateNodeConfigurationChange(input, Options{})
	if !result.Accepted() {
		t.Fatalf("diagnostics = %#v, want accepted", result.Strings())
	}
}

func TestValidateNodeConfigurationChangeRejectsRemovedTypedSysctl(t *testing.T) {
	input := `
apiVersion: katl.dev/v1alpha1
kind: NodeConfigurationChange
metadata:
  sourceID: operator
  desiredVersion: "2"
apply:
  mode: live
spec:
  clusterDefaults:
    sysctl:
      settings:
        net.ipv4.ip_forward: "1"
`
	result := ValidateNodeConfigurationChange(input, Options{})
	got := result.Strings()
	want := []string{
		`unsupported-domain: spec.clusterDefaults.sysctl: configuration domain is not supported`,
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("diagnostics = %#v, want %#v", got, want)
	}
	if result.Accepted() {
		t.Fatal("Accepted() = true, want false")
	}
}

func TestValidateNodeConfigurationChangeRejectsProtectedHostConfiguration(t *testing.T) {
	input := `
apiVersion: katl.dev/v1alpha1
kind: NodeConfigurationChange
metadata:
  sourceID: operator
  desiredVersion: "2"
apply:
  mode: live
spec:
  clusterDefaults:
    hostConfiguration:
      sets:
        identity:
          files:
            - path: /etc/hostname
              content: node-1
`
	result := ValidateNodeConfigurationChange(input, Options{})
	got := result.Strings()
	if len(got) != 1 || !strings.Contains(got[0], "owned by KatlOS") {
		t.Fatalf("diagnostics = %#v, want protected host path", got)
	}
}

func TestValidateNodeConfigurationChangeRefusesSuppliedBundles(t *testing.T) {
	result := ValidateNodeConfigurationChange(`apiVersion: katl.dev/v1alpha1
kind: NodeConfigurationChange
metadata:
  sourceID: operator
  desiredVersion: "2"
apply:
  mode: live
spec:
  systemExtensionBundles:
    - reference: registry.example/driver
`, Options{})
	want := []string{"unsupported-field: spec.systemExtensionBundles: systemExtensionBundles is accepted only with an OS upgrade; stage it with 'katlctl node upgrade --apply-config', or remove it to apply the configuration live"}
	if !slices.Equal(result.Strings(), want) {
		t.Fatalf("diagnostics = %q", result.Strings())
	}
}
