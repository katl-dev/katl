package scenarios

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"time"

	"github.com/katl-dev/katl/internal/devstorage"
	"github.com/katl-dev/katl/internal/installer/configbundle"
	"github.com/katl-dev/katl/internal/installer/manifest"
	"github.com/katl-dev/katl/internal/vmtest"
	"gopkg.in/yaml.v3"
)

// installConfiguredFixture installs spec from the fixture's cluster
// configuration as configure changes it, and returns the changed
// cluster.yaml. It lives in the run's dir named inputs, where configure also
// puts the files it names and a later public operation reads it again.
func installConfiguredFixture(world vmtest.World, repo string, spec vmtest.NodeSpec, version string, kvm vmtest.KVMPolicy, inputs string, configure func(source *configbundle.SourceConfig, dir string) error) (string, error) {
	input := vmtest.DefaultFirstInstallWorldInputFromEnv(vmtest.FirstInstallWorldPreseed, katlctlEnvBool("KATL_FIRST_INSTALL_USE_INSTALLED_ESP"))
	_, key, err := vmtest.EnsureWorldSSHKey(world)
	if err != nil {
		return "", err
	}
	input.SSHAuthorizedKey, input.KubernetesVersion = key, version
	contract, err := vmtest.FirstInstallRuntimeFixtureContractForWorld(world, repo, spec, input, kvm)
	if err != nil {
		return "", err
	}
	data, err := os.ReadFile(filepath.Join(contract.WorldScenario.Dir, "inputs/config-bundle-source", spec.Name, "cluster.yaml"))
	if err != nil {
		return "", err
	}
	source, err := configbundle.DecodeSource(bytes.NewReader(data))
	if err != nil {
		return "", err
	}
	// Fixture planning recreates producer inputs. Keep the desired source
	// outside that directory for installation and later public operations.
	dir := filepath.Join(world.RunDir, inputs)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	if err := configure(&source, dir); err != nil {
		return "", err
	}
	data, err = yaml.Marshal(source)
	if err != nil {
		return "", err
	}
	sourcePath := filepath.Join(dir, "cluster.yaml")
	if err := os.WriteFile(sourcePath, data, 0o600); err != nil {
		return "", err
	}

	data, err = os.ReadFile(contract.ManifestPath)
	if err != nil {
		return "", err
	}
	installed, err := manifest.Decode(bytes.NewReader(data))
	if err != nil {
		return "", err
	}
	imagePath, err := filepath.EvalSymlinks(filepath.Join(filepath.Dir(contract.ManifestPath), installed.KatlosImage.LocalRef))
	if err != nil {
		return "", err
	}
	// The staged image is removed with its producer; retain the file itself.
	if err := devstorage.Pin(imagePath, filepath.Join(dir, installed.KatlosImage.LocalRef)); err != nil {
		return "", err
	}
	management, err := vmtest.VMTestManagementPlanning(vmtest.VMTestManagementClusterName, []string{spec.Name})
	if err != nil {
		return "", err
	}
	input.ConfigBundle = filepath.Join(dir, "install.katlcfg")
	if _, err := configbundle.WriteArchive(input.ConfigBundle, configbundle.BuildRequest{SourcePath: sourcePath, Planning: configbundle.PlanningInputs{KatlosImage: installed.KatlosImage, ManagementIdentities: management}}); err != nil {
		return "", err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Minute)
	defer cancel()
	return sourcePath, vmtest.EnsurePublishedFirstInstallRuntimeFixtures(ctx, world, repo, []vmtest.NodeSpec{spec}, vmtest.FirstInstallRuntimeFixtureOptions{Input: input, KVM: kvm, RequireInstallerProvenance: true})
}
