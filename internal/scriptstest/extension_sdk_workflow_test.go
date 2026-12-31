package scriptstest

import (
	"slices"
	"strings"
	"testing"
)

// The release build attests the SDK image and publishes nothing; a build job
// that could push would publish an image no publish gate approved. Wrong
// behaviour this catches: attesting a nightly, taking the subject from a
// literal, or granting the build package write access.
func TestReleaseArtifactsBuildAndAttestTheSDKImage(t *testing.T) {
	t.Parallel()
	workflow, source := readWorkflow(t, "release-artifacts.yml")
	job, ok := workflow.Jobs["extension-sdk"]
	if !ok {
		t.Fatal("release-artifacts.yml has no extension-sdk job")
	}

	var permissions map[string]string
	if err := job.Permissions.Decode(&permissions); err != nil {
		t.Fatal(err)
	}
	if permissions["attestations"] != "write" || permissions["id-token"] != "write" || permissions["packages"] != "" {
		t.Errorf("extension-sdk permissions = %v, want attestations and id-token write and no packages access", permissions)
	}

	var built, attested, uploaded bool
	for _, step := range job.Steps {
		switch {
		case strings.Contains(step.Run, "scripts/extension-sdk build"):
			built = true
			if step.ID != "image" || !strings.Contains(step.Run, "$GITHUB_OUTPUT") {
				t.Errorf("build step %q must record its digest as the image step output", step.Name)
			}
		case strings.HasPrefix(step.Uses, "actions/attest@"):
			attested = true
			if step.If != "inputs.commit" {
				t.Errorf("attestation condition = %q; only a release's called run attests", step.If)
			}
			if step.With["subject-digest"] != "${{ steps.image.outputs.digest }}" ||
				step.With["subject-name"] != "${{ steps.names.outputs.repository }}" ||
				step.With["push-to-registry"] != "false" {
				t.Errorf("attestation inputs = %v, want the built digest named by the inventory repository, without pushing", step.With)
			}
		case strings.HasPrefix(step.Uses, "actions/upload-artifact@"):
			uploaded = true
			if step.With["name"] != "${{ steps.names.outputs.artifact }}" {
				t.Errorf("SDK artifact name = %q, want the release inventory's", step.With["name"])
			}
		}
		for _, forbidden := range []string{"docker push", "podman push", "docker login", "skopeo"} {
			if strings.Contains(step.Run, forbidden) {
				t.Errorf("extension-sdk step %q publishes with %q", step.Name, forbidden)
			}
		}
	}
	if !built || !attested || !uploaded {
		t.Errorf("extension-sdk builds=%v attests=%v uploads=%v, want all three", built, attested, uploaded)
	}
	if !workflow.Jobs["release-validation"].needs("extension-sdk") || !strings.Contains(source, `test "$SDK" = success`) {
		t.Error("release validation must require the SDK build")
	}
}

// Each publish job verifies the attested manifest through katl-release
// before pushing, under that job's own credentials and gate, after the
// registry login and before the release is published.
func TestReleasePublishJobsPushTheSDKByAttestedDigest(t *testing.T) {
	t.Parallel()
	workflow, _ := readWorkflow(t, "release.yml")
	for _, name := range []string{"publish-candidate", "publish"} {
		job := workflow.Jobs[name]
		var login, push, release = -1, -1, -1
		for i, step := range job.Steps {
			switch {
			case strings.Contains(step.Run, "docker login"):
				login = i
			case strings.Contains(step.Run, "scripts/katl-release push-extension-sdk"):
				push = i
				if !strings.Contains(step.Run, `"$VERSION" "$COMMIT" "artifacts/$name"`) ||
					!strings.Contains(step.Run, `jq -er '.sdk.name' <<< "$EXTENSION_BUNDLES"`) {
					t.Errorf("%s pushes %q, want the inventory's artifact for its own version and commit", name, step.Run)
				}
			case strings.Contains(step.Run, "scripts/katl-release publish "):
				release = i
			case strings.Contains(step.Run, "katl-extension-sdk-"):
				t.Errorf("%s spells the SDK artifact name instead of using the inventory", name)
			}
		}
		if login < 0 || push <= login || release <= push {
			t.Errorf("%s orders login %d, SDK push %d, release %d; want login < push < release", name, login, push, release)
		}
		downloads := 0
		for _, step := range job.Steps {
			if strings.Contains(step.Run, `jq -er '.sdk.name'`) && strings.Contains(step.Run, "hosted-download") {
				downloads++
			}
		}
		if downloads != 1 {
			t.Errorf("%s downloads the SDK artifact in %d steps, want one", name, downloads)
		}
	}

	// A superseded candidate's SDK stays published: no step deletes tags.
	_, source := readWorkflow(t, "release.yml")
	for _, forbidden := range []string{"extension-sdk\" --", "gh api --method DELETE"} {
		if strings.Contains(source, forbidden) {
			t.Errorf("release.yml contains %q", forbidden)
		}
	}
}

func TestSDKArtifactNameIsNotSpelledInWorkflows(t *testing.T) {
	t.Parallel()
	for _, name := range workflowNames(t) {
		_, source := readWorkflow(t, name)
		if strings.Contains(source, "katl-extension-sdk-") {
			t.Errorf("%s spells the SDK artifact name instead of using katl-release extension-bundles", name)
		}
	}
	if !slices.Contains(workflowNames(t), "release-artifacts.yml") {
		t.Fatal("workflow listing does not include release-artifacts.yml")
	}
}
