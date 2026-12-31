package renovate_test

import (
	"encoding/json"
	"os"
	"regexp"
	"testing"

	"github.com/katl-dev/katl/internal/installer/kubernetescompat"
)

// The preset offers the Kubernetes versions katlctl can resolve, which it reads
// from the tags that promotion writes.
func TestClusterPresetReadsPromotionTags(t *testing.T) {
	data, err := os.ReadFile("cluster.json")
	if err != nil {
		t.Fatal(err)
	}
	var preset struct {
		CustomManagers []struct {
			DepType        string `json:"depTypeTemplate"`
			ExtractVersion string `json:"extractVersionTemplate"`
		} `json:"customManagers"`
	}
	if err := json.Unmarshal(data, &preset); err != nil {
		t.Fatal(err)
	}
	var pattern *regexp.Regexp
	for _, manager := range preset.CustomManagers {
		if manager.DepType == "katl-kubernetes" {
			pattern = regexp.MustCompile(manager.ExtractVersion)
		}
	}
	if pattern == nil {
		t.Fatal("cluster.json has no katl-kubernetes manager")
	}

	const version = "v1.36.10"
	tag, err := kubernetescompat.PromotionTag(kubernetescompat.Request{KubernetesVersion: version})
	if err != nil {
		t.Fatal(err)
	}
	if match := pattern.FindStringSubmatch(tag); match == nil || match[pattern.SubexpIndex("version")] != version {
		t.Errorf("preset pattern %q does not read %s from promotion tag %q", pattern, version, tag)
	}
}
