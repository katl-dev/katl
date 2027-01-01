package scriptstest

import (
	"slices"

	"github.com/katl-dev/katl/internal/releasestate"
)

const (
	artifactsWorkflowPath    = ".github/workflows/release-artifacts.yml"
	productionWorkflowPath   = ".github/workflows/" + productionBuild
	productionVMWorkflowPath = ".github/workflows/production-vmtests.yml"
	hostedVMWorkflowPath     = ".github/workflows/hosted-vmtests.yml"
)

// Each row exempts only the named obligations at one site. A gap expires
// when its obligation is covered or removed. #780 owns rehearsal evidence
// for the operations that need a real GitHub release or attestation.
var releaseExceptions = withKernelPublication([]releaseException{
	// Hosted setup and the alternate ARC runner in the regression graph.
	{workflowSite{".github/actions/hosted-vmtest/action.yml", "(composite)", "Provision libvirt and device access"}, "gap", 989, "", []string{"shell"}},
	{workflowSite{".github/actions/hosted-vmtest/action.yml", "(composite)", "Record host"}, "gap", 989, "", []string{"shell"}},
	{workflowSite{".github/actions/hosted-vmtest/action.yml", "(composite)", "Verify host capabilities"}, "gap", 989, "", []string{"shell"}},

	// Shared build orchestration in the graph that #935 consolidates.
	{workflowSite{".github/actions/image-caches/action.yml", "(composite)", "Resolve RPM cache inputs"}, "gap", 935, "", []string{"shell"}},
	{workflowSite{".github/actions/image-caches/action.yml", "(composite)", "Resolve cache paths"}, "gap", 935, "", []string{"shell"}},
	{workflowSite{".github/actions/image-caches/action.yml", "(composite)", "Resolve cache week"}, "gap", 935, "", []string{"shell"}},

	{workflowSite{".github/actions/mkosi-builder/action.yml", "(composite)", "Configure build downloads"}, "gap", 935, "", []string{"shell"}},
	{workflowSite{".github/actions/mkosi-builder/action.yml", "(composite)", "builder"}, "gap", 935, "", []string{"shell"}},

	// The App credential needs an environment's App secret.
	{workflowSite{".github/actions/release-credential/action.yml", "(composite)", "Mint the App token"}, "credential", 0, releaseRehearsal, []string{"reach"}},
	{workflowSite{".github/actions/release-credential/action.yml", "(composite)", "Mint the App token"}, "credential", 0, "TestReleaseCredentialScope", []string{
		"with.app-id ${{ inputs.app-id }}",
		"with.private-key ${{ inputs.private-key }}",
		"with.repositories ${{ github.event.repository.name }}",
	}},
	{workflowSite{".github/actions/release-credential/action.yml", "(composite)", "Verify installation scope and repository access"}, "credential", 0, "TestReleaseCredentialScope", []string{
		"reach",
		"shell",
		"env.ENVIRONMENT ${{ inputs.environment }}",
	}},

	{workflowSite{".github/actions/setup-go/action.yml", "(composite)", "Resolve Go cache"}, "gap", 935, "", []string{"shell"}},

	{workflowSite{".github/actions/setup-tools/action.yml", "(composite)", "Check the source has the ci shell"}, "gap", 989, "", []string{"shell"}},
	{workflowSite{".github/actions/setup-tools/action.yml", "(composite)", "Realise the ci shell"}, "gap", 989, "", []string{"shell"}},

	// The release call runs the old standalone VM path without the CI plan.
	{workflowSite{hostedVMWorkflowPath, "(on)", "workflow_dispatch"}, "gap", 989, "", []string{"trigger"}},
	{workflowSite{hostedVMWorkflowPath, "(on)", "workflow_dispatch.flavour"}, "gap", 989, "", []string{"input"}},
	{workflowSite{hostedVMWorkflowPath, "(on)", "workflow_dispatch.ref"}, "gap", 989, "", []string{"input"}},
	{workflowSite{hostedVMWorkflowPath, "(on)", "workflow_dispatch.runner"}, "gap", 989, "", []string{"input"}},
	{workflowSite{hostedVMWorkflowPath, "(workflow)", "(workflow)"}, "gap", 989, "", []string{
		"concurrency.group github.event.pull_request.number github.event_name github.ref github.workflow inputs.flavour",
	}},
	{workflowSite{hostedVMWorkflowPath, "images", "./_build/workflow-actions/.github/actions/image-caches #1"}, "gap", 989, "", []string{"if inputs.ref"}},
	{workflowSite{hostedVMWorkflowPath, "images", "./_build/workflow-actions/.github/actions/mkosi-builder #1"}, "gap", 989, "", []string{"if inputs.ref"}},
	{workflowSite{hostedVMWorkflowPath, "images", "Check Kubernetes compatibility"}, "gap", 989, "", []string{"if inputs.kubernetes-version"}},
	{workflowSite{hostedVMWorkflowPath, "images", "Build shared installer and lifecycle inputs"}, "gap", 989, "", []string{"shell"}},
	{workflowSite{hostedVMWorkflowPath, "images", "Record builder identity"}, "gap", 989, "", []string{"shell"}},
	{workflowSite{hostedVMWorkflowPath, "images", "Resolve Kubernetes candidate"}, "gap", 989, "", []string{"if inputs.kubernetes-version"}},
	{workflowSite{hostedVMWorkflowPath, "images", "Save host package archives"}, "gap", 937, "", []string{"if github.event_name github.ref"}},
	{workflowSite{hostedVMWorkflowPath, "images", "Save mkosi RPM cache"}, "gap", 937, "", []string{"if github.event_name github.ref"}},
	{workflowSite{hostedVMWorkflowPath, "images", "Set up tools from the workflow revision"}, "gap", 989, "", []string{"if inputs.ref"}},
	{workflowSite{hostedVMWorkflowPath, "images", "Verify and stage Kubernetes bundle"}, "gap", 989, "", []string{"shell"}},
	{workflowSite{hostedVMWorkflowPath, "images", "checkout-2"}, "gap", 989, "", []string{"if inputs.ref"}},
	{workflowSite{hostedVMWorkflowPath, "plan", "Select VM groups"}, "gap", 989, "", []string{"env.SCENARIOS ${{ inputs.scenarios }}", "reach", "shell"}},
	{workflowSite{hostedVMWorkflowPath, "plan", "Select VM runner"}, "gap", 989, "", []string{
		"run-reference GITHUB_EVENT_NAME",
		"run-reference GITHUB_REF",
		"shell",
	}},
	{workflowSite{hostedVMWorkflowPath, "plan", "Set up tools"}, "gap", 989, "", []string{"if inputs.ref inputs.scenarios"}},
	{workflowSite{hostedVMWorkflowPath, "plan", "Set up tools from the workflow revision"}, "gap", 989, "", []string{"if inputs.ref inputs.scenarios"}},
	{workflowSite{hostedVMWorkflowPath, "plan", "checkout-2"}, "gap", 989, "", []string{"if inputs.ref inputs.scenarios"}},
	{workflowSite{hostedVMWorkflowPath, "scenarios", "Derive component and proof inputs from the install image"}, "gap", 989, "", []string{"shell"}},
	{workflowSite{hostedVMWorkflowPath, "scenarios", "Download VM inputs"}, "gap", 989, "", []string{"shell"}},
	{workflowSite{hostedVMWorkflowPath, "scenarios", "Run existing scenarios"}, "gap", 989, "", []string{"shell"}},
	{workflowSite{hostedVMWorkflowPath, "scenarios", "Set up tools from the workflow revision"}, "gap", 989, "", []string{"if inputs.ref"}},
	{workflowSite{hostedVMWorkflowPath, "scenarios", "Verify and import producer inputs"}, "gap", 989, "", []string{"shell"}},
	{workflowSite{hostedVMWorkflowPath, "scenarios", "checkout-2"}, "gap", 989, "", []string{"if inputs.ref"}},

	// The production release call still selects release versions.
	{workflowSite{productionWorkflowPath, "(workflow)", "(workflow)"}, "gap", 992, "TestKatlReleaseArtifactVersion", []string{"env.KATL_VERSION ${{ inputs.version }}"}},
	{workflowSite{productionWorkflowPath, "assemble", "Assemble and verify installer ISO"}, "gap", 935, "", []string{"shell"}},
	{workflowSite{productionWorkflowPath, "assemble", "Build katlctl and katl-extension"}, "gap", 935, "", []string{"shell"}},
	{workflowSite{productionWorkflowPath, "assemble", "Download release extension closures"}, "gap", 935, "", []string{"shell"}},
	{workflowSite{productionWorkflowPath, "assemble", "Package install and upgrade images concurrently"}, "gap", 935, "", []string{"shell"}},
	{workflowSite{productionWorkflowPath, "assemble", "Record disk margin"}, "gap", 935, "", []string{"shell"}},
	{workflowSite{productionWorkflowPath, "assemble", "Resolve artifact names"}, "gap", 935, "", []string{"shell"}},
	{workflowSite{productionWorkflowPath, "assemble", "Stage supported publication artifacts"}, "gap", 992, "TestKatlReleaseArtifactStage, TestKatlReleaseArtifactNotes, TestKatlReleaseArtifactNotesSiblingRelease, TestKatlReleaseArtifactNotesAfterPromotion", []string{"version"}},
	{workflowSite{productionWorkflowPath, "assemble", "Verify KatlOS images"}, "gap", 935, "", []string{"shell"}},
	{workflowSite{productionWorkflowPath, "runtime", "Resolve extension bundle for the selected flavour"}, "gap", 935, "", []string{"shell"}},
	{workflowSite{productionWorkflowPath, "installer", "Resolve extension bundle for the selected flavour"}, "gap", 935, "", []string{"shell"}},
	{workflowSite{productionWorkflowPath, "runtime", "Inventory release extensions"}, "gap", 935, "", []string{"shell"}},
	{workflowSite{productionWorkflowPath, "runtime", "Resolve mkosi version"}, "gap", 935, "", []string{"shell"}},
	{workflowSite{productionWorkflowPath, "runtime", "Verify runtime"}, "gap", 935, "", []string{"shell"}},

	// Production VM retains the legacy manual qualification interface.
	{workflowSite{productionVMWorkflowPath, "(on)", "workflow_dispatch"}, "gap", 935, "", []string{"trigger"}},
	{workflowSite{productionVMWorkflowPath, "(on)", "workflow_dispatch.artifact-name"}, "gap", 935, "", []string{"input"}},
	{workflowSite{productionVMWorkflowPath, "(on)", "workflow_dispatch.flavour"}, "gap", 935, "", []string{"input"}},
	{workflowSite{productionVMWorkflowPath, "(on)", "workflow_dispatch.previous-tag"}, "gap", 935, "", []string{"input"}},
	{workflowSite{productionVMWorkflowPath, "(on)", "workflow_dispatch.run-id"}, "gap", 935, "", []string{"input"}},
	{workflowSite{productionVMWorkflowPath, "qualification", "Verify candidate and previous release checksums"}, "gap", 935, "", []string{"shell"}},
	{workflowSite{productionVMWorkflowPath, "nonreader", "Download the pre-reader release"}, "gap", 935, "", []string{"shell"}},

	// Legacy triggers and steps, and the as-yet unshared called mode.
	{workflowSite{artifactsWorkflowPath, "(on)", "schedule"}, "gap", 937, "", []string{"trigger"}},
	{workflowSite{artifactsWorkflowPath, "(on)", "workflow_dispatch"}, "gap", 935, "", []string{"trigger"}},
	{workflowSite{artifactsWorkflowPath, "(on)", "workflow_dispatch.version"}, "gap", 935, "", []string{"input"}},
	{workflowSite{artifactsWorkflowPath, "(workflow)", "(workflow)"}, "gap", 935, "", []string{
		"concurrency.group github.event_name github.workflow inputs.commit",
	}},
	{workflowSite{artifactsWorkflowPath, "build-lts", "(job)"}, "gap", 935, "", []string{"reach"}},
	{workflowSite{artifactsWorkflowPath, "build-standard", "(job)"}, "gap", 935, "", []string{"reach"}},
	{workflowSite{artifactsWorkflowPath, "bundle", "Attest staged release artifacts"}, "external write", 0, releaseRehearsal, []string{"reach"}},
	{workflowSite{artifactsWorkflowPath, "bundle", "Attest staged release artifacts"}, "gap", 998, "", []string{"if inputs.commit"}},
	{workflowSite{artifactsWorkflowPath, "bundle", "Digest release checksums"}, "gap", 935, "", []string{
		"if inputs.commit",
		"reach",
		"shell",
	}},
	{workflowSite{artifactsWorkflowPath, "bundle", "actions/upload-artifact #1"}, "gap", 935, "", []string{"reach"}},
	// The SDK image is built before merge in no merge-group path, and its
	// attestation and registry push need a real release.
	{workflowSite{artifactsWorkflowPath, "extension-sdk", "Attest the SDK image"}, "external write", 0, releaseRehearsal, []string{"reach"}},
	{workflowSite{artifactsWorkflowPath, "extension-sdk", "Attest the SDK image"}, "gap", 998, "", []string{"if inputs.commit"}},
	{workflowSite{artifactsWorkflowPath, "extension-sdk", "Build the SDK image"}, "gap", 1159, "TestReleaseArtifactsBuildAndAttestTheSDKImage", []string{"reach", "shell"}},
	{workflowSite{artifactsWorkflowPath, "extension-sdk", "Name the SDK image"}, "gap", 1159, "TestReleaseArtifactsBuildAndAttestTheSDKImage", []string{"reach", "shell"}},
	{workflowSite{artifactsWorkflowPath, "extension-sdk", "actions/upload-artifact #1"}, "gap", 1159, "", []string{"reach"}},
	// CI combines metadata. Exercise the release byte download and combine
	// through the actual composite action with small archives.
	{workflowSite{artifactsWorkflowPath, "bundle", "./.github/actions/combine-flavours #1"}, "release-only", 0, "TestReleaseBundleHandoff", []string{"reach"}},
	{workflowSite{".github/actions/combine-flavours/action.yml", "(composite)", "Download assembled flavours"}, "release-only", 0, "TestReleaseBundleHandoff", []string{"reach"}},
	{workflowSite{".github/actions/combine-flavours/action.yml", "(composite)", "Combine flavours"}, "release-only", 0, "TestReleaseBundleHandoff", []string{"reach"}},
	{workflowSite{artifactsWorkflowPath, "identity", "Resolve release identity"}, "gap", 935, "", []string{
		"env.CALLED_COMMIT ${{ inputs.commit }}",
		"reach",
		"run-reference GITHUB_EVENT_NAME",
		"run-reference GITHUB_REF_NAME",
		"shell",
	}},
	{workflowSite{artifactsWorkflowPath, "identity", "Resolve release identity"}, "gap", 992, "TestKatlReleaseArtifactVersion", []string{"env.MANUAL_VERSION ${{ inputs.version }}", "version"}},
	{workflowSite{artifactsWorkflowPath, "identity", "Resolve supported upgrade source"}, "gap", 935, "", []string{"reach", "shell"}},
	{workflowSite{artifactsWorkflowPath, "qualified-bytes", " #1"}, "gap", 935, "", []string{"reach"}},
	{workflowSite{artifactsWorkflowPath, "qualified-bytes", "Download qualified checksums"}, "gap", 935, "", []string{"reach"}},
	{workflowSite{artifactsWorkflowPath, "qualified-bytes", "Download the bundle"}, "gap", 935, "", []string{"reach"}},
	{workflowSite{artifactsWorkflowPath, "release-validation", "verdict"}, "gap", 989, "", []string{"reach", "shell"}},
	{workflowSite{artifactsWorkflowPath, "unit", "Run fast checks"}, "gap", 989, "", []string{"reach"}},
	{workflowSite{artifactsWorkflowPath, "vmtests", "(job)"}, "gap", 989, "", []string{"reach"}},
	{workflowSite{artifactsWorkflowPath, "unit", "(job)"}, "release-only", 0, "TestCalledReleaseCommitGateScheduling", []string{"if inputs.skip-unit"}},
	{workflowSite{artifactsWorkflowPath, "vmtests", "(job)"}, "release-only", 0, "TestCalledReleaseCommitGateScheduling", []string{"if inputs.vm-flavours"}},
	{workflowSite{artifactsWorkflowPath, "release-validation", "verdict"}, "release-only", 0, "TestReleaseValidation", []string{
		"env.EXPECTED_REGRESSION ${{ inputs.vm-flavours == '[]' && 'skipped' || 'success' }}",
		"env.EXPECTED_UNIT ${{ inputs.skip-unit && 'skipped' || 'success' }}",
	}},

	// Release orchestration and operations that require real release authority.
	{workflowSite{releasestate.ReleaseWorkflow, "(workflow)", "(workflow)"}, "gap", 991, "", []string{"concurrency.group github.ref"}},
	{workflowSite{releasestate.ReleaseWorkflow, "build", "(job)"}, "gap", 935, "", []string{"call"}},
	{workflowSite{releasestate.ReleaseWorkflow, "build", "(job)"}, "gap", 992, "TestKatlReleaseArtifactVersion", []string{"reach"}},
	{workflowSite{releasestate.ReleaseWorkflow, "decide", "Decide the release action"}, "gap", 991, "", []string{
		"env.RETRY ${{ inputs.retry }}",
		"reach",
		"shell",
	}},
	{workflowSite{releasestate.ReleaseWorkflow, "publish", "./.github/actions/setup-go #1"}, "gap", 991, "", []string{"reach"}},
	{workflowSite{releasestate.ReleaseWorkflow, "publish", "checkout"}, "gap", 991, "", []string{"reach"}},
	{workflowSite{releasestate.ReleaseWorkflow, "publish", "(environment)"}, "approval", 0, releaseRehearsal, []string{"reach"}},
	{workflowSite{releasestate.ReleaseWorkflow, "publish", "Authenticate registry publication"}, "credential", 0, releaseRehearsal, []string{"reach", "run-reference GITHUB_ACTOR", "shell"}},
	{workflowSite{releasestate.ReleaseWorkflow, "publish", "Compare extension inputs with the bundle"}, "gap", 991, "", []string{"reach", "shell"}},
	{workflowSite{releasestate.ReleaseWorkflow, "publish", "Confirm the bytes qualified by Production VM"}, "gap", 991, "", []string{"reach", "shell"}},
	{workflowSite{releasestate.ReleaseWorkflow, "publish", "Confirm the final decision after approval"}, "approval", 0, "TestConfirmFinal", []string{"reach"}},
	{workflowSite{releasestate.ReleaseWorkflow, "publish", "Confirm the qualified bundle digest"}, "gap", 991, "", []string{"reach", "shell"}},
	{workflowSite{releasestate.ReleaseWorkflow, "publish", "Download both qualification records"}, "gap", 991, "", []string{"reach"}},
	{workflowSite{releasestate.ReleaseWorkflow, "publish", "Download final extension publication inputs"}, "gap", 991, "", []string{"reach", "shell"}},
	{workflowSite{releasestate.ReleaseWorkflow, "publish", "Download the qualified bundle"}, "gap", 991, "", []string{"reach"}},
	{workflowSite{releasestate.ReleaseWorkflow, "publish", "Draft the final release"}, "external write", 0, "TestDraftRelease", []string{"reach"}},
	{workflowSite{releasestate.ReleaseWorkflow, "publish", "Publish qualified extension bundles"}, "external write", 0, releaseRehearsal, []string{"reach", "shell"}},
	{workflowSite{releasestate.ReleaseWorkflow, "publish", "Download the final extension SDK"}, "gap", 1159, "", []string{"reach", "shell"}},
	{workflowSite{releasestate.ReleaseWorkflow, "publish", "Push the extension SDK"}, "external write", 0, releaseRehearsal, []string{"reach", "shell"}},
	{workflowSite{releasestate.ReleaseWorkflow, "publish", "Publish the final release and tag"}, "external write", 0, "TestPublishRelease", []string{"reach"}},
	{workflowSite{releasestate.ReleaseWorkflow, "publish", "Require a decision from this attempt"}, "gap", 991, "", []string{"reach", "shell"}},
	{workflowSite{releasestate.ReleaseWorkflow, "publish", "Resolve the bundle name"}, "gap", 991, "", []string{"reach", "shell"}},
	{workflowSite{releasestate.ReleaseWorkflow, "publish", "Resolve the bundle name"}, "gap", 992, "TestKatlReleaseArtifactVersion", []string{"version"}},
	{workflowSite{releasestate.ReleaseWorkflow, "publish", "Verify the publishing credential"}, "credential", 0, releaseRehearsal, []string{"reach"}},
	{workflowSite{releasestate.ReleaseWorkflow, "publish", "Summarize the publishing credential"}, "gap", 991, "", []string{"reach", "shell"}},
	{workflowSite{releasestate.ReleaseWorkflow, "publish-candidate", "./.github/actions/setup-go #1"}, "gap", 991, "", []string{"reach"}},
	{workflowSite{releasestate.ReleaseWorkflow, "publish-candidate", "checkout"}, "gap", 991, "", []string{"reach"}},
	{workflowSite{releasestate.ReleaseWorkflow, "publish-candidate", "Authenticate registry publication"}, "credential", 0, releaseRehearsal, []string{"reach", "run-reference GITHUB_ACTOR", "shell"}},
	{workflowSite{releasestate.ReleaseWorkflow, "publish-candidate", "Compare extension inputs with the bundle"}, "gap", 991, "", []string{"reach", "shell"}},
	{workflowSite{releasestate.ReleaseWorkflow, "publish-candidate", "Confirm the qualified bundle digest"}, "gap", 991, "", []string{"reach", "shell"}},
	{workflowSite{releasestate.ReleaseWorkflow, "publish-candidate", "Download candidate extension publication inputs"}, "gap", 991, "", []string{"reach", "shell"}},
	{workflowSite{releasestate.ReleaseWorkflow, "publish-candidate", "Download the candidate bundle"}, "gap", 991, "", []string{"reach"}},
	{workflowSite{releasestate.ReleaseWorkflow, "publish-candidate", "Download the recorded candidate bundle"}, "gap", 991, "", []string{"reach"}},
	{workflowSite{releasestate.ReleaseWorkflow, "publish-candidate", "Draft the pre-release"}, "external write", 0, "TestDraftRelease", []string{"reach"}},
	{workflowSite{releasestate.ReleaseWorkflow, "publish-candidate", "Find artifacts of the recorded build attempt"}, "gap", 991, "", []string{"reach", "shell"}},
	{workflowSite{releasestate.ReleaseWorkflow, "publish-candidate", "Publish qualified extension bundles"}, "external write", 0, releaseRehearsal, []string{"reach", "shell"}},
	{workflowSite{releasestate.ReleaseWorkflow, "publish-candidate", "Download the candidate extension SDK"}, "gap", 1159, "", []string{"reach", "shell"}},
	{workflowSite{releasestate.ReleaseWorkflow, "publish-candidate", "Push the extension SDK"}, "external write", 0, releaseRehearsal, []string{"reach", "shell"}},
	{workflowSite{releasestate.ReleaseWorkflow, "publish-candidate", "Publish the pre-release"}, "external write", 0, "TestPublishRelease", []string{"reach"}},
	{workflowSite{releasestate.ReleaseWorkflow, "publish-candidate", "Require a decision from this attempt"}, "gap", 991, "", []string{"reach", "shell"}},
	{workflowSite{releasestate.ReleaseWorkflow, "publish-candidate", "Require a release candidate"}, "gap", 991, "", []string{"reach"}},
	{workflowSite{releasestate.ReleaseWorkflow, "publish-candidate", "Resolve the bundle name"}, "gap", 991, "", []string{"reach", "shell"}},
	{workflowSite{releasestate.ReleaseWorkflow, "publish-candidate", "Resolve the bundle name"}, "gap", 992, "TestKatlReleaseArtifactVersion", []string{"version"}},
	{workflowSite{releasestate.ReleaseWorkflow, "qualify", "./.github/actions/setup-go #1"}, "gap", 991, "", []string{"reach"}},
	{workflowSite{releasestate.ReleaseWorkflow, "qualify", "checkout"}, "gap", 991, "", []string{"reach"}},
	{workflowSite{releasestate.ReleaseWorkflow, "qualify", "Download the validated bundle"}, "gap", 991, "", []string{"reach"}},
	{workflowSite{releasestate.ReleaseWorkflow, "qualify", "Record failure before qualification"}, "external write", 0, "TestRecord", []string{"reach"}},
	{workflowSite{releasestate.ReleaseWorkflow, "qualify", "Require a decision from this attempt"}, "gap", 991, "", []string{"reach", "shell"}},
	{workflowSite{releasestate.ReleaseWorkflow, "qualify", "Require a validated bundle"}, "gap", 991, "", []string{"reach", "shell"}},
	{workflowSite{releasestate.ReleaseWorkflow, "qualify", "Require a validated bundle"}, "gap", 992, "TestKatlReleaseArtifactVersion", []string{"version"}},
	{workflowSite{releasestate.ReleaseWorkflow, "qualify", "Verify, summarize and record qualification"}, "external write", 0, releaseRehearsal, []string{"reach", "shell"}},
	{workflowSite{releasestate.ReleaseWorkflow, "start", "./.github/actions/setup-go #1"}, "gap", 991, "", []string{"reach"}},
	{workflowSite{releasestate.ReleaseWorkflow, "start", "checkout"}, "gap", 991, "", []string{"reach"}},
	{workflowSite{releasestate.ReleaseWorkflow, "start", "Create the candidate tag"}, "external write", 0, "TestReleaseCandidateTag", []string{"reach", "shell"}},
	{workflowSite{releasestate.ReleaseWorkflow, "start", "Record the start of the build"}, "external write", 0, "TestRecord", []string{"reach"}},
	{workflowSite{releasestate.ReleaseWorkflow, "start", "Require a decision from this attempt"}, "gap", 991, "", []string{"reach", "shell"}},
})

// publish-kernel runs publish's steps through the same anchors, so what
// exempts one of those steps there exempts it here too. It runs only on a
// dispatch from main, so no pre-merge path reaches what is its own.
func withKernelPublication(rows []releaseException) []releaseException {
	own := []string{"(environment)", "Confirm the final decision after approval", "Require a decision from this attempt"}
	for _, row := range rows {
		if row.site.file == releasestate.ReleaseWorkflow && row.site.job == "publish" && !slices.Contains(own, row.site.step) {
			row.site.job = "publish-kernel"
			rows = append(rows, row)
		}
	}
	site := func(job, step string) workflowSite {
		return workflowSite{releasestate.ReleaseWorkflow, job, step}
	}
	const jobs = "TestKernelPublicationJobs"
	return append(rows,
		releaseException{site("decide", "(job)"), "release-only", 0, jobs, []string{"if inputs.kernel-release"}},
		releaseException{site("publish", "(job)"), "release-only", 0, jobs, []string{"if github.actor"}},
		releaseException{site("publish-kernel", "(job)"), "release-only", 0, jobs, []string{
			"env.COMMIT ${{ inputs.kernel-commit }}",
			"env.VERSION ${{ inputs.kernel-release }}",
			"if github.actor github.ref inputs.kernel-release",
		}},
		releaseException{site("publish-kernel", "(environment)"), "release-only", 0, jobs, []string{"reach"}},
		releaseException{site("publish-kernel", "Confirm the kernel release"), "release-only", 0, "TestConfirmKernelRelease", []string{"reach", "shell"}},
		releaseException{site("publish-kernel", "Check out the release commit"), "release-only", 0, "TestKernelPublicationConfirmsFirst", []string{"reach"}},
		releaseException{site("publish-kernel", "./.github/actions/setup-go #2"), "release-only", 0, "TestKernelPublicationConfirmsFirst", []string{"reach"}},
		releaseException{site("publish-kernel", "Resolve the release extension inventory"), "release-only", 0, "TestExtensionBundles", []string{"reach", "shell"}},
	)
}
