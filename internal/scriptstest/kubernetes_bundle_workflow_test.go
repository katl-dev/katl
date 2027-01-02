package scriptstest

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/katl-dev/katl/internal/workstationtest"
	"gopkg.in/yaml.v3"
)

func TestKubernetesReleaseAutomation(t *testing.T) {
	t.Parallel()
	data, err := os.ReadFile(filepath.Join(repoRoot(t), ".github/workflows/kubernetes-bundles.yml"))
	if err != nil {
		t.Fatal(err)
	}
	var workflow struct {
		On   map[string]any `yaml:"on"`
		Jobs map[string]struct {
			Name     string `yaml:"name"`
			Needs    any    `yaml:"needs"`
			Strategy struct {
				FailFast *bool `yaml:"fail-fast"`
			} `yaml:"strategy"`
			Steps []workflowStep `yaml:"steps"`
		} `yaml:"jobs"`
	}
	if err := yaml.Unmarshal(data, &workflow); err != nil {
		t.Fatal(err)
	}
	if _, ok := workflow.On["schedule"]; !ok {
		t.Fatal("release discovery is not scheduled")
	}
	if _, ok := workflow.On["push"]; ok {
		t.Fatal("Katl commits must not trigger Kubernetes publication")
	}
	if _, ok := workflow.On["pull_request"]; ok {
		t.Fatal("PR validation must use read-only CI rather than the publication workflow")
	}
	if _, ok := workflow.Jobs["compatibility"]; ok {
		t.Fatal("publication still depends on a shared catalog update")
	}
	build := workflow.Jobs["build"]
	if build.Strategy.FailFast == nil || *build.Strategy.FailFast {
		t.Fatal("one release failure cancels other releases")
	}
	stages := map[string]int{}
	for i, step := range build.Steps {
		stages[step.Name] = i
		if step.Name == "Check the bundle against the current release" &&
			(!strings.Contains(step.Run, "released-runtime-root") || !strings.Contains(step.Run, "scripts/check-kubernetes-sysext") ||
				!strings.Contains(step.Run, "check-bundle")) {
			t.Fatal("the candidate must be checked against the released runtime root and bundle form")
		}
		if step.Name == "Attest published OCI manifest" {
			if usedAction(step) != "actions/attest" || step.With["push-to-registry"] != "true" ||
				step.With["subject-name"] != "${{ env.OCI_REPOSITORY }}" ||
				step.With["subject-digest"] != "${{ steps.published.outputs.digest }}" {
				t.Fatal("attestation must attach to the published OCI manifest through actions/attest")
			}
		}
		if step.Name == "Publish immutable OCI bundle" || step.Name == "Promote compatible bundle" {
			if !strings.Contains(step.If, "env.PUBLISH == 'true'") {
				t.Fatalf("%s can run in presubmit", step.Name)
			}
		}
	}
	for _, pair := range [][2]string{
		{"Inspect published upstream release", "Build package query environment"},
		{"Resume existing candidate", "Build compatible runtime and Kubernetes sysext"},
		{"Verify built runtime and Kubernetes sysext", "Publish immutable OCI bundle"},
		{"Check the bundle against the current release", "Publish immutable OCI bundle"},
		{"Attest published OCI manifest", "Promote compatible bundle"},
		{"Verify public bundle and provenance", "Promote compatible bundle"},
		{"Bootstrap and upgrade to the candidate on the current release", "Promote compatible bundle"},
	} {
		before, haveBefore := stages[pair[0]]
		after, haveAfter := stages[pair[1]]
		if !haveBefore || !haveAfter || before >= after {
			t.Fatalf("%s must precede %s", pair[0], pair[1])
		}
	}
	// A candidate that did not boot must not be promoted, and a published
	// bundle may predate the checks that only a new build has to pass.
	published := stages["Publish immutable OCI bundle"]
	for i, step := range build.Steps {
		if strings.Contains(step.Run, "hosted-vmtest-run") &&
			(step.ContinueOnError || step.If != "env.PUBLISH == 'true' && steps.candidate.outputs.promoted != 'true'") {
			t.Fatalf("%s does not gate every promotion", step.Name)
		}
		if i < published && strings.Contains(step.Run, "--published") {
			t.Fatalf("%s checks a candidate as a published bundle", step.Name)
		}
		if step.Name == "Promote compatible bundle" && step.If != "env.PUBLISH == 'true'" {
			t.Fatal("promotion must not run after a failed step")
		}
	}
}

func TestKubernetesReleasePlan(t *testing.T) {
	data, err := os.ReadFile(filepath.Join(repoRoot(t), ".github/workflows/kubernetes-bundles.yml"))
	if err != nil {
		t.Fatal(err)
	}
	var workflow struct {
		Jobs map[string]struct {
			Steps []struct{ ID, Run string } `yaml:"steps"`
		} `yaml:"jobs"`
	}
	if err := yaml.Unmarshal(data, &workflow); err != nil {
		t.Fatal(err)
	}
	var script string
	for _, step := range workflow.Jobs["plan"].Steps {
		if step.ID == "plan" {
			script = step.Run
		}
	}
	if script == "" {
		t.Fatal("release plan script is missing")
	}

	for _, test := range []struct {
		name, event, ref, version, publish string
		empty, queryFailure, wantFailure   bool
		wantPublish                        bool
	}{
		{name: "scheduled", event: "schedule", ref: "refs/heads/main", wantPublish: true},
		{name: "no upstream changes", event: "schedule", ref: "refs/heads/main", empty: true, wantPublish: true},
		{name: "main push", event: "push", ref: "refs/heads/main"},
		{name: "branch push", event: "push", ref: "refs/heads/topic"},
		{name: "manual defaults", event: "workflow_dispatch", ref: "refs/heads/main"},
		{name: "manual publish", event: "workflow_dispatch", ref: "refs/heads/main", version: "v1.37.0", publish: "true", queryFailure: true, wantPublish: true},
		{name: "branch cannot publish", event: "workflow_dispatch", ref: "refs/heads/topic", version: "v1.37.0", publish: "true"},
		{name: "reject prerelease", event: "workflow_dispatch", ref: "refs/heads/main", version: "v1.37.0-rc.1", wantFailure: true},
		{name: "upstream failure", event: "schedule", ref: "refs/heads/main", queryFailure: true, wantFailure: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			dir := t.TempDir()
			// Substitute only the external discovery process; execute the real workflow policy.
			stub := "#!/bin/sh\n[ \"$3\" = \"$EXPECTED_COMMAND\" ] || exit 2\n[ \"$QUERY_FAILURE\" != true ] || exit 1\nprintf '%s\\n' \"$RELEASE_MATRIX\"\n"
			workstationtest.WriteExecutable(t, filepath.Join(dir, "go"), stub)
			output := filepath.Join(dir, "output")
			matrix := `{"include":[{"payloadVersion":"v1.37.0"}]}`
			if test.empty {
				matrix = `{"include":[]}`
			}
			t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
			t.Setenv("GITHUB_EVENT_NAME", test.event)
			t.Setenv("GITHUB_REF", test.ref)
			t.Setenv("GITHUB_OUTPUT", output)
			t.Setenv("PAYLOAD_VERSION", test.version)
			t.Setenv("REQUEST_PUBLISH", test.publish)
			t.Setenv("EXPECTED_COMMAND", "discover")
			t.Setenv("RELEASE_MATRIX", matrix)
			t.Setenv("QUERY_FAILURE", strconv.FormatBool(test.queryFailure))
			cmd := exec.Command("bash", "-euo", "pipefail", "-c", script)
			log, err := cmd.CombinedOutput()
			if test.wantFailure {
				if err == nil {
					t.Fatalf("invalid release plan succeeded: %s", log)
				}
				if data, _ := os.ReadFile(output); strings.Contains(string(data), "publish=true") {
					t.Fatal("failed plan enabled publication")
				}
				return
			}
			if err != nil {
				t.Fatalf("release plan: %v\n%s", err, log)
			}
			data, err := os.ReadFile(output)
			if err != nil {
				t.Fatal(err)
			}
			values := map[string]string{}
			for _, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
				key, value, _ := strings.Cut(line, "=")
				values[key] = value
			}
			if values["publish"] != strconv.FormatBool(test.wantPublish) || values["build"] != strconv.FormatBool(!test.empty) {
				t.Fatalf("release decisions = %v", values)
			}
			var got struct {
				Include []struct {
					PayloadVersion string `json:"payloadVersion"`
				} `json:"include"`
			}
			if err := json.Unmarshal([]byte(values["matrix"]), &got); err != nil {
				t.Fatal(err)
			}
			if test.empty {
				if len(got.Include) != 0 {
					t.Fatalf("unexpected releases: %+v", got.Include)
				}
			} else if len(got.Include) != 1 || got.Include[0].PayloadVersion != "v1.37.0" {
				t.Fatalf("release matrix = %+v", got.Include)
			}
		})
	}
}

func TestPublicKubernetesBundleWorkflowUsesImmutableTag(t *testing.T) {
	t.Parallel()
	data, err := os.ReadFile(filepath.Join(repoRoot(t), ".github/workflows/public-kubernetes-bundle.yml"))
	if err != nil {
		t.Fatal(err)
	}
	var workflow struct {
		Jobs map[string]struct {
			Steps []struct{ ID, Run string } `yaml:"steps"`
		} `yaml:"jobs"`
	}
	if err := yaml.Unmarshal(data, &workflow); err != nil {
		t.Fatal(err)
	}
	var script string
	for _, step := range workflow.Jobs["verify"].Steps {
		if step.ID == "bundle" {
			script = step.Run
		}
	}
	if script == "" {
		t.Fatal("public bundle resolution script is missing")
	}

	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "scripts"), 0o755); err != nil {
		t.Fatal(err)
	}
	digest := "sha256:" + strings.Repeat("a", 64)
	writeFakeExecutable(t, dir, "go", `
printf '{"artifactVersion":"v1.37.1-1","bundle":"ghcr.io/katl-dev/kubernetes@%s"}\n' "$KATL_TEST_DIGEST"
`)
	writeFakeExecutable(t, filepath.Join(dir, "scripts"), "check-public-kubernetes-bundle", `
printf '%s\n' "$@" > "$KATL_TEST_ARGS"
`)
	argsPath := filepath.Join(dir, "args")
	outputPath := filepath.Join(dir, "output")
	cmd := exec.Command("bash", "-euo", "pipefail", "-c", script)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(),
		"PATH="+dir+string(os.PathListSeparator)+os.Getenv("PATH"),
		"PAYLOAD_VERSION=v1.37.1",
		"GITHUB_OUTPUT="+outputPath,
		"KATL_TEST_ARGS="+argsPath,
		"KATL_TEST_DIGEST="+digest,
	)
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("resolve public bundle: %v\n%s", err, output)
	}
	args, err := os.ReadFile(argsPath)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := string(args), "ghcr.io/katl-dev/kubernetes:v1.37.1-1\n"+digest+"\n"; got != want {
		t.Fatalf("public bundle verifier arguments = %q, want %q", got, want)
	}
	output, err := os.ReadFile(outputPath)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := string(output), "digest="+digest+"\n"; got != want {
		t.Fatalf("workflow output = %q, want %q", got, want)
	}
}

func TestPublicKubernetesBundleCheckRequiresUpstreamRelease(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, url, payload string
		valid              bool
	}{
		{name: "upstream release", url: "https://github.com/kubernetes/kubernetes/releases/tag/v1.37.0", payload: "v1.37.0", valid: true},
		{name: "wrong upstream", url: "https://github.com/katl-dev/katl/releases/tag/v1.37.0", payload: "v1.37.0"},
		{name: "wrong payload", url: "https://github.com/kubernetes/kubernetes/releases/tag/v1.37.0", payload: "v1.36.0"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			blobs := filepath.Join(dir, "blobs")
			if err := os.Mkdir(blobs, 0o755); err != nil {
				t.Fatal(err)
			}
			blob := func(content []byte, mediaType string) map[string]any {
				t.Helper()
				digest := sha256.Sum256(content)
				name := hex.EncodeToString(digest[:])
				if err := os.WriteFile(filepath.Join(blobs, name), content, 0o644); err != nil {
					t.Fatal(err)
				}
				return map[string]any{"digest": "sha256:" + name, "size": len(content), "mediaType": mediaType}
			}
			config, err := json.Marshal(map[string]any{
				"apiVersion": "payload.katl.dev/v1alpha1", "kind": "KubernetesPayloadBundle", "name": "katl-kubernetes",
				"artifactVersion": "v1.37.0-katl.1", "payloadVersion": "v1.37.0",
				"supportedRuntimeInterfaces":        []string{"katl-runtime-1"},
				"supportedKubeadmConfigAPIFamilies": []string{"kubeadm.k8s.io/v1beta4"},
				"packageVersions":                   map[string]string{"kubeadm": "1.37.0"},
			})
			if err != nil {
				t.Fatal(err)
			}
			layers := make([]map[string]any, 4)
			for i := range layers {
				layers[i] = blob([]byte(fmt.Sprintf("layer %d", i)), "application/octet-stream")
			}
			manifest, err := json.Marshal(map[string]any{
				"schemaVersion": 2, "mediaType": "application/vnd.oci.image.manifest.v1+json",
				"artifactType": "application/vnd.katl.kubernetes.payload.bundle.v1",
				"config":       blob(config, "application/vnd.katl.kubernetes.payload.bundle.v1+json"), "layers": layers,
				"annotations": map[string]string{
					"org.opencontainers.image.version":    "v1.37.0-katl.1",
					"org.opencontainers.image.source":     "https://github.com/katl-dev/katl",
					"org.opencontainers.image.url":        tc.url,
					"org.opencontainers.image.licenses":   "MIT",
					"dev.katl.kubernetes.payload.version": tc.payload,
				},
			})
			if err != nil {
				t.Fatal(err)
			}
			manifestPath := filepath.Join(dir, "manifest.json")
			if err := os.WriteFile(manifestPath, manifest, 0o644); err != nil {
				t.Fatal(err)
			}
			writeFakeExecutable(t, dir, "curl", `
url=""
output=""
while [[ $# -gt 0 ]]; do
  if [[ "$1" == https://* ]]; then url="$1"; fi
  if [[ "$1" == --output ]]; then output="$2"; break; fi
  shift
done
case "$url" in
  *'/token?'*) printf '{"token":"test"}\n' ;;
  *'/manifests/'*) cp "$KATL_TEST_MANIFEST" "$output" ;;
  *'/blobs/'*) cp "$KATL_TEST_BLOBS/${url##*sha256:}" "$output" ;;
  *) exit 2 ;;
esac
`)
			cmd := exec.Command(filepath.Join(repoRoot(t), "scripts/check-public-kubernetes-bundle"), "ghcr.io/katl-dev/kubernetes:v1.37.0-katl.1")
			cmd.Env = append(os.Environ(), "PATH="+dir+string(os.PathListSeparator)+os.Getenv("PATH"), "KATL_TEST_MANIFEST="+manifestPath, "KATL_TEST_BLOBS="+blobs)
			output, err := cmd.CombinedOutput()
			if (err == nil) != tc.valid {
				t.Fatalf("check exit = %v, want valid=%t:\n%s", err, tc.valid, output)
			}
		})
	}
}
