package main

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

func workflowJobText(t *testing.T, workflow, name string) string {
	t.Helper()
	marker := "\n  " + name + ":\n"
	start := strings.Index(workflow, marker)
	if start < 0 {
		t.Fatalf("workflow has no %s job", name)
	}
	rest := workflow[start+len(marker):]
	next := regexp.MustCompile(`(?m)^  [a-z][a-z0-9-]*:\n`).FindStringIndex(rest)
	if next == nil {
		return rest
	}
	return rest[:next[0]]
}

func TestNativeWorkflowGatesOnCompleteIdentityAndDoesNotCancel(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", nativeIdentityWorkflow))
	if err != nil {
		t.Fatal(err)
	}
	workflow := string(raw)
	for _, required := range []string{
		"cancel-in-progress: false",
		"fetch-depth: 0",
		"build_native: ${{ steps.native_identity.outputs.build_native }}",
		"go_changed: ${{ steps.native_identity.outputs.go_changed }}",
		"native_source_digest: ${{ steps.native_identity.outputs.native_source_digest }}",
		"native_recipe_digest: ${{ steps.native_identity.outputs.native_recipe_digest }}",
		"go run ./cmd/build-naive native-identity classify",
	} {
		if !strings.Contains(workflow, required) {
			t.Errorf("workflow is missing identity gate wiring %q", required)
		}
	}
	for _, condition := range []string{
		"if: needs.plan.outputs.profile != 'jiejiebox' && needs.plan.outputs.build_native == 'true'",
		"if: needs.plan.outputs.build_native == 'true' && (needs.plan.outputs.profile != 'jiejiebox' || needs.plan.outputs.reuse != 'true')",
		"if: needs.plan.outputs.profile == 'full' && needs.plan.outputs.build_native == 'true'",
	} {
		if !strings.Contains(workflow, condition) {
			t.Errorf("workflow is missing native job condition %q", condition)
		}
	}
	for _, job := range []string{"linux", "darwin", "windows", "android", "linux-musl"} {
		block := workflowJobText(t, workflow, job)
		for _, required := range []string{
			"id: native_runtime",
			"go run ./cmd/build-naive native-identity runtime",
			"Record producer-bound native input identity",
			"native-identity record",
		} {
			if !strings.Contains(block, required) {
				t.Errorf("%s producer is missing %q", job, required)
			}
		}
	}
	if strings.Contains(workflow, "hashFiles('cmd/build-naive/cmd_build.go', 'cmd/build-naive/cmd.go')") {
		t.Error("cache key still uses the old hand-maintained two-file hash")
	}
	if got := strings.Count(workflow, "key: naive-build-${{ needs.plan.outputs.native_source_digest }}-${{ needs.plan.outputs.native_recipe_digest }}-${{ steps.native_runtime.outputs.runtime_digest }}"); got != 5 {
		t.Errorf("native build cache keys using the authoritative identity = %d, want 5", got)
	}
	lightweight := workflowJobText(t, workflow, "go-only-check")
	for _, required := range []string{
		"needs: plan",
		"github.event_name != 'workflow_dispatch'",
		"needs.plan.outputs.build_native != 'true'",
		"needs.plan.outputs.go_changed == 'true'",
		"CGO_ENABLED=0 go test -tags with_purego -run '^$' ./...",
		"go test -count=1 -timeout 15m ./cmd/build-naive",
		"TestWriterGeometryFitsTheCeiling",
	} {
		if !strings.Contains(lightweight, required) {
			t.Errorf("go-only lightweight validation job is missing %q", required)
		}
	}
}

func TestPreviousPublishedTreeFetchForceUpdatesOnlyDedicatedTrackingRef(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", nativeIdentityWorkflow))
	if err != nil {
		t.Fatal(err)
	}
	workflow := string(raw)
	const unforced = `git fetch --no-tags --depth=1 origin "${TARGET_BRANCH}:refs/remotes/origin/${TARGET_BRANCH}"`
	const forced = `git fetch --no-tags --depth=1 origin "+refs/heads/${TARGET_BRANCH}:refs/remotes/origin/${TARGET_BRANCH}"`
	if strings.Contains(workflow, unforced) {
		t.Error("workflow still contains a non-forced previous-tree fetch that rejects a replaced go history")
	}
	if got := strings.Count(workflow, forced); got != 3 {
		t.Fatalf("forced dedicated remote-tracking refspec count = %d, want exactly 3", got)
	}
	for _, line := range strings.Split(workflow, "\n") {
		if strings.Contains(line, "git fetch") && strings.Contains(line, "refs/remotes/origin") && strings.TrimSpace(line) != forced {
			t.Errorf("previous-tree fetch is not the dedicated forced tracking-ref refspec: %s", line)
		}
	}
	for _, forbidden := range []string{"git fetch --prune", "git remote prune", "git update-ref -d"} {
		if strings.Contains(workflow, forbidden) {
			t.Errorf("workflow must not prune/delete refs while refreshing the previous-tree view: %q", forbidden)
		}
	}

	for _, jobName := range []string{"publish", "validate-go-only-apple", "publish-go-only"} {
		job := workflowJobText(t, workflow, jobName)
		if got := strings.Count(job, forced); got != 1 {
			t.Errorf("%s job forced tracking-ref fetch count = %d, want 1", jobName, got)
		}
		fetchAt := strings.Index(job, forced)
		publishAt := strings.Index(job, "go run ./cmd/build-naive publish")
		if fetchAt < 0 || publishAt < 0 || publishAt <= fetchAt {
			t.Errorf("%s job must refresh the previous-tree tracking ref before invoking publish", jobName)
		}
	}

	publishJob := workflowJobText(t, workflow, "publish")
	if !strings.Contains(publishJob, `extra+=(--previous-ref "origin/${TARGET_BRANCH}")`) {
		t.Error("publish preflight must keep resolving the previous tree from origin/${TARGET_BRANCH}")
	}
	apple := workflowJobText(t, workflow, "validate-go-only-apple")
	for _, required := range []string{
		`--previous-ref "origin/${TARGET_BRANCH}"`,
		`--previous-ref "${EXPECTED_PREVIOUS_GO_COMMIT}"`,
		`if [ "${actual_tip}" != "${expected_previous}" ]; then`,
		`echo "EXPECTED_PREVIOUS_GO_COMMIT=${expected_previous}" >> "$GITHUB_ENV"`,
	} {
		if !strings.Contains(apple, required) {
			t.Errorf("Apple validation lost previous-tip binding %q", required)
		}
	}
	writer := workflowJobText(t, workflow, "publish-go-only")
	if got := strings.Count(writer, `--previous-ref "origin/${TARGET_BRANCH}"`); got < 2 {
		t.Errorf("final writer go-only/declared publish previous-ref count = %d, want 2", got)
	}
}

func TestPublishAndValidateOnlyBoundariesStayManual(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", nativeIdentityWorkflow))
	if err != nil {
		t.Fatal(err)
	}
	workflow := string(raw)
	publish := workflowJobText(t, workflow, "publish")
	for _, required := range []string{
		"always() && !cancelled() && !contains(needs.*.result, 'failure')",
		"&& github.event_name == 'workflow_dispatch'",
		"&& (inputs.publish || inputs.validate_only || inputs.dry_run)",
		"&& inputs.profile == 'jiejiebox'",
		"&& !contains(github.event.head_commit.message, '[skip publish]')",
		"if: inputs.publish",
		"if: inputs.publish || inputs.validate_only || inputs.dry_run",
		"NATIVE_IDENTITY_RUN_ID: ${{ inputs.reuse_run_id || github.run_id }}",
		"--producer-evidence \"${RUNNER_TEMP}/e07-producer-evidence.json\"",
		"scripts/ci/fetch-producer-evidence.sh",
		"if [ \"${{ inputs.seed_upgrade || 'false' }}\" = \"true\" ]; then",
		"extra+=(--seed-upgrade)",
		"candidate_dir=\"${RUNNER_TEMP}/e07-candidate-${GITHUB_RUN_ID}-${GITHUB_RUN_ATTEMPT}\"",
		"candidate_identity=\"${candidate_dir}-identity.json\"",
		"extra+=(--go-only --validate-only --candidate-dir \"${candidate_dir}\")",
		"extra+=(--candidate-identity-output \"${candidate_identity}\")",
		"NATIVE_CANDIDATE_DIR: ${{ runner.temp }}/e07-candidate-${{ github.run_id }}-${{ github.run_attempt }}",
		"NATIVE_CANDIDATE_IDENTITY_FILE: ${{ runner.temp }}/e07-candidate-${{ github.run_id }}-${{ github.run_attempt }}-identity.json",
		"Upload the validated artifact manifest for cross-platform checks",
		"Check candidate Go link/ABI for Android",
		"Check candidate Go link/ABI for Windows purego",
	} {
		if !strings.Contains(publish, required) {
			t.Errorf("publish job is missing boundary/wiring %q", required)
		}
	}
	if strings.Contains(publish, "github.event_name == 'push'") {
		t.Error("push must never reach a publish/validate job")
	}
	if got := strings.Count(publish, "if: inputs.publish && !inputs.go_only && inputs.native_change_targets == ''"); got != 2 {
		t.Errorf("publish-only configure/record gates for the non-declared path = %d, want 2; declared native refresh must be preflight-only", got)
	}
	apple := workflowJobText(t, workflow, "validate-go-only-apple")
	for _, required := range []string{
		"needs: [plan, publish]",
		"inputs.go_only",
		"needs.publish.result == 'success'",
		"candidate_dir=\"${RUNNER_TEMP}/e07-candidate-${GITHUB_RUN_ID}-${GITHUB_RUN_ATTEMPT}\"",
		"--go-only --validate-only --candidate-dir \"${candidate_dir}\"",
		"--candidate-identity-output \"${candidate_dir}-identity.json\"",
		"--producer-evidence \"${RUNNER_TEMP}/e07-producer-evidence.json\"",
		"NATIVE_IDENTITY_RUN_ID: ${{ inputs.reuse_run_id }}",
		"check-native-link.sh darwin_arm64 darwin arm64 test",
		"check-native-link.sh ios_arm64 ios arm64 ios-c-archive",
		"--candidate-identity-output",
		"NATIVE_LINK_REPORT_DIR",
		"Upload go-only Apple link reports",
		"Fetch selected producer run and completed jobs (read-only API)",
		"NATIVE_CANDIDATE_DIR: ${{ runner.temp }}/e07-candidate-${{ github.run_id }}-${{ github.run_attempt }}",
		"NATIVE_CANDIDATE_IDENTITY_FILE: ${{ runner.temp }}/e07-candidate-${{ github.run_id }}-${{ github.run_attempt }}-identity.json",
	} {
		if !strings.Contains(apple, required) {
			t.Errorf("Apple validate-only job is missing %q", required)
		}
	}
	writer := workflowJobText(t, workflow, "publish-go-only")
	for _, required := range []string{
		"needs: [plan, publish, validate-go-only-apple]",
		"always() && !cancelled()",
		"inputs.publish && !inputs.dry_run && inputs.profile == 'jiejiebox'",
		"&& (inputs.go_only || inputs.native_change_targets != '')",
		"needs.publish.result == 'success'",
		"needs['validate-go-only-apple'].result == 'success'",
		"pattern: e07-link-reports-*",
		"merge-multiple: true",
		"--go-only --link-report-dir \"${GITHUB_WORKSPACE}/link-reports\"",
		"--producer-evidence \"${RUNNER_TEMP}/e07-producer-evidence.json\"",
	} {
		if !strings.Contains(writer, required) {
			t.Errorf("go-only final writer is missing mandatory gate %q", required)
		}
	}
	if got := strings.Count(publish, "if: inputs.go_only || inputs.native_change_targets != ''"); got < 5 {
		t.Errorf("Ubuntu native link/upload gates = %d, want at least 5", got)
	}
	if got := strings.Count(workflow, "if: inputs.seed_upgrade != true && (github.event_name != 'workflow_dispatch' || inputs.native_change_targets == '')"); got != 5 {
		t.Errorf("native whole-package build cache bypass for seed-upgrade and declared refresh = %d, want 5", got)
	}
	if got := strings.Count(workflow, "--seed-upgrade=${{ inputs.seed_upgrade || 'false' }}"); got != 5 {
		t.Errorf("seed-upgrade record wiring = %d, want 5", got)
	}
	for _, required := range []string{
		"      seed_upgrade:\n",
		"seed_upgrade requires publish=true, profile=jiejiebox, no reuse_run_id, and neither go_only nor validate_only",
	} {
		if !strings.Contains(workflow, required) {
			t.Errorf("workflow is missing seed-upgrade guard %q", required)
		}
	}
	for _, flag := range []string{"validate-only", "candidate-dir"} {
		definition := commandPublish.Flags().Lookup(flag)
		if definition == nil || definition.DefValue != "" && definition.DefValue != "false" {
			t.Errorf("publish --%s must exist and default off; got %#v", flag, definition)
		}
	}
}

func TestWorkflowCandidateWorktreesUseUniquePathsWithoutShellDeletion(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", nativeIdentityWorkflow))
	if err != nil {
		t.Fatal(err)
	}
	workflow := string(raw)
	for _, forbidden := range []string{
		`--candidate-dir "${RUNNER_TEMP}/e07-candidate"`,
		`path: ${{ runner.temp }}/e07-candidate-identity.json`,
		"NATIVE_CANDIDATE_DIR: ${{ runner.temp }}/e07-candidate\n",
		"NATIVE_CANDIDATE_IDENTITY_FILE: ${{ runner.temp }}/e07-candidate-identity.json",
		"e07-preflight-identity/e07-candidate-identity.json",
		"Remove this run's retained",
		"E07_CANDIDATE_DIR",
		"git worktree remove",
		"git worktree list",
		"git worktree prune",
	} {
		if strings.Contains(workflow, forbidden) {
			t.Errorf("workflow contains forbidden unverified candidate cleanup or run-independent path %q", forbidden)
		}
	}
	for _, line := range strings.Split(workflow, "\n") {
		if strings.Contains(line, "--candidate-dir") && !strings.Contains(line, `--candidate-dir "${candidate_dir}"`) {
			t.Errorf("candidate-dir is not the run/attempt-unique shell path: %s", line)
		}
	}
	const uniqueDir = "${{ runner.temp }}/e07-candidate-${{ github.run_id }}-${{ github.run_attempt }}"
	const uniqueIdentity = "${{ runner.temp }}/e07-candidate-${{ github.run_id }}-${{ github.run_attempt }}-identity.json"
	if got := strings.Count(workflow, uniqueDir); got < 6 {
		t.Errorf("run/attempt-unique candidate dir expression count = %d, want at least 6", got)
	}
	if got := strings.Count(workflow, uniqueIdentity); got < 5 {
		t.Errorf("run/attempt-unique candidate identity expression count = %d, want at least 5", got)
	}
	for _, jobName := range []string{"publish", "validate-go-only-apple"} {
		job := workflowJobText(t, workflow, jobName)
		for _, required := range []string{
			"candidate_dir=\"${RUNNER_TEMP}/e07-candidate-${GITHUB_RUN_ID}-${GITHUB_RUN_ATTEMPT}\"",
			"NATIVE_CANDIDATE_DIR: " + uniqueDir,
			"NATIVE_CANDIDATE_IDENTITY_FILE: " + uniqueIdentity,
		} {
			if !strings.Contains(job, required) {
				t.Errorf("%s job missing retry-safe candidate wiring %q", jobName, required)
			}
		}
		if jobName == "validate-go-only-apple" && !strings.Contains(job, "e07-preflight-identity/e07-candidate-${{ github.run_id }}-${{ github.run_attempt }}-identity.json") {
			t.Error("Apple job preflight identity path does not match the run/attempt-unique artifact basename")
		}
	}
}

func TestNativeLinkScriptRequiresCandidateAndNeverRunsNativeTools(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "scripts", "ci", "check-native-link.sh"))
	if err != nil {
		t.Fatal(err)
	}
	text := string(raw)
	for _, required := range []string{
		"NATIVE_CANDIDATE_DIR",
		"NATIVE_LINK_REPORT_DIR",
		"NATIVE_CANDIDATE_IDENTITY_FILE",
		`go mod edit "-replace=github.com/sagernet/cronet-go=${candidate}"`,
		`go mod edit "-replace=github.com/sagernet/cronet-go/lib/${target}=${candidate}/lib/${target}"`,
		"go test -mod=mod -tags with_purego -c",
		"go test -mod=mod -c",
		"go build -mod=mod -buildmode=c-archive",
		"//export e07CronetLinkProbe",
		"cronet.NewEngine()",
		"engine.Destroy()",
		`#include "smoke.h"`,
		"e07CronetLinkProbe();",
		"go list -mod=mod -deps -json",
		`"CgoLDFLAGS"`,
		"xcrun --sdk iphoneos --show-sdk-path",
		"xcrun --sdk iphoneos -f clang",
		`export CC="'${ios_clang}'"`,
		`export CGO_CFLAGS="${ios_cgo_flags}"`,
		`export CGO_CPPFLAGS="${ios_cgo_flags}"`,
		`export CGO_CXXFLAGS="${ios_cgo_flags}"`,
		`export CGO_LDFLAGS="${ios_cgo_flags}"`,
		`ios_target="arm64-apple-ios15.0"`,
		`ios_min="-miphoneos-version-min=15.0"`,
		`ios_cgo_flags="-target ${ios_target} ${ios_min} -isysroot \"${sdk_path}\""`,
		`"${ios_clang}"`,
		"-Wl,-undefined,error",
		`"${work}/smoke-consumer"`,
		`"${native_archive}"`,
		`-lobjc -lc++`,
		"\"status\": \"linked\"",
		"link-${target}.json",
	} {
		if !strings.Contains(text, required) {
			t.Errorf("link helper missing fail-closed link mode %q", required)
		}
	}
	for _, forbidden := range []string{"get-clang.sh", "ninja -C", "gn gen"} {
		if strings.Contains(text, forbidden) {
			t.Errorf("Go link helper must not invoke native build command %q", forbidden)
		}
	}
	archiveBuild := strings.Index(text, "go build -mod=mod -buildmode=c-archive")
	firstReplace := strings.Index(text, `go mod edit "-replace=github.com/sagernet/cronet-go=${candidate}"`)
	secondReplace := strings.Index(text, `go mod edit "-replace=github.com/sagernet/cronet-go/lib/${target}=${candidate}/lib/${target}"`)
	sdkResolve := strings.Index(text, "xcrun --sdk iphoneos --show-sdk-path")
	compilerResolve := strings.Index(text, "xcrun --sdk iphoneos -f clang")
	cgoExports := strings.Index(text, `export CGO_CFLAGS="${ios_cgo_flags}"`)
	finalLink := strings.Index(text, `"${ios_clang}" \`)
	reportWrite := strings.Index(text, `mkdir -p "${report_dir}"`)
	reportStatus := strings.Index(text, `"status": "linked"`)
	if sdkResolve < 0 || compilerResolve < sdkResolve || cgoExports < compilerResolve || archiveBuild < cgoExports {
		t.Error("iOS helper must resolve iphoneos SDK/clang and export the cgo target flags before building the c-archive")
	}
	if firstReplace < 0 || secondReplace < firstReplace || archiveBuild < secondReplace {
		t.Error("link helper must add both replace directives via go mod edit argv before any go build/list")
	}
	if archiveBuild < 0 || finalLink <= archiveBuild {
		t.Error("iOS helper must build the c-archive before invoking the final iphoneos consumer link")
	}
	if finalLink < 0 || reportWrite <= finalLink || reportStatus <= finalLink {
		t.Error("iOS success report must be written only after the final iphoneos consumer link succeeds")
	}
	for _, line := range strings.Split(text, "\n") {
		if strings.Contains(line, `"${ios_clang}" \`) && strings.Contains(line, "||") {
			t.Errorf("final ios link failure must not be ignored: %s", line)
		}
	}
}

func TestProducerEvidenceFetchScriptIsReadOnlyEvidence(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "scripts", "ci", "fetch-producer-evidence.sh"))
	if err != nil {
		t.Fatal(err)
	}
	text := string(raw)
	for _, required := range []string{
		`gh api "repos/${repo}/actions/runs/${run_id}"`,
		`repos/${repo}/actions/workflows/${workflow_file}`,
		`--paginate --slurp "repos/${repo}/actions/runs/${run_id}/attempts/${attempt}/jobs?per_page=100"`,
		`"run_attempt"`, `"head_sha"`, `"path"`, `"name"`, `"status"`, `"conclusion"`, `"workflow_id"`, `"steps"`,
	} {
		if !strings.Contains(text, required) {
			t.Errorf("producer evidence helper missing %q", required)
		}
	}
	for _, forbidden := range []string{"git push", "-X POST", "-X PATCH", "-X DELETE"} {
		if strings.Contains(text, forbidden) {
			t.Errorf("producer evidence helper must be read-only, found %q", forbidden)
		}
	}
}

func TestCronetMacIsExplicitTrustedMainDispatchOnly(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", nativeIdentityWorkflow))
	if err != nil {
		t.Fatal(err)
	}
	workflow := string(raw)
	dispatchStart := strings.Index(workflow, "\n  workflow_dispatch:\n")
	dispatchEnd := strings.Index(workflow[dispatchStart:], "\n  push:\n")
	if dispatchStart < 0 || dispatchEnd < 0 {
		t.Fatal("cannot find workflow_dispatch inputs block")
	}
	dispatch := workflow[dispatchStart : dispatchStart+dispatchEnd]
	for _, required := range []string{
		"options: [macos-15, macos-15-intel, cronet-mac]",
		"default: macos-15",
		"explicit self-hosted ARM64 fallback",
		"only for workflow_dispatch on refs/heads/main",
	} {
		if !strings.Contains(dispatch, required) {
			t.Errorf("workflow_dispatch macos_runner definition missing %q", required)
		}
	}
	runnerExpr := `runs-on: ${{ inputs.macos_runner == 'cronet-mac' && fromJSON('["self-hosted", "macOS", "ARM64", "cronet-mac"]') || inputs.macos_runner || 'macos-15' }}`
	guard := `(inputs.macos_runner != 'cronet-mac' || (github.event_name == 'workflow_dispatch' && github.ref == 'refs/heads/main'))`
	for _, job := range []string{"darwin", "validate-go-only-apple"} {
		block := workflowJobText(t, workflow, job)
		if !strings.Contains(block, runnerExpr) {
			t.Errorf("%s must select full self-hosted label set only for cronet-mac and keep hosted default", job)
		}
		if !strings.Contains(block, guard) {
			t.Errorf("%s is missing trusted-main-dispatch guard", job)
		}
		if !strings.Contains(block, "    permissions:\n      actions: read\n      contents: read\n") {
			t.Errorf("%s must explicitly limit token to actions:read and contents:read", job)
		}
		if strings.Contains(block, "contents: write") {
			t.Errorf("%s must not inherit contents:write", job)
		}
	}
	plan := workflowJobText(t, workflow, "plan")
	for _, required := range []string{
		"INPUT_MACOS_RUNNER: ${{ inputs.macos_runner }}",
		"TRIGGER_EVENT: ${{ github.event_name }}",
		"TRIGGER_REF: ${{ github.ref }}",
		`if [ "${INPUT_MACOS_RUNNER:-}" = "cronet-mac" ]; then`,
		`if [ "${TRIGGER_EVENT:-}" != "workflow_dispatch" ] || [ "${TRIGGER_REF:-}" != "refs/heads/main" ]; then`,
		"cronet-mac is only allowed for workflow_dispatch on refs/heads/main",
	} {
		if !strings.Contains(plan, required) {
			t.Errorf("plan is missing early cronet-mac trust guard %q", required)
		}
	}
	planStepStart := strings.Index(plan, "      - id: plan\n")
	if planStepStart < 0 {
		t.Fatal("cannot find plan step")
	}
	planStep := plan[planStepStart:]
	runStart := strings.Index(planStep, "\n        run: |")
	if runStart < 0 || strings.Contains(planStep[runStart:], "${{") {
		t.Error("plan shell must consume event/input values from step env, never interpolate expressions into Bash")
	}
	if !strings.Contains(workflow, "permissions:\n  actions: read\n  contents: write\n") {
		t.Error("workflow needs its existing top-level actions:read/contents:write for writers")
	}
	publishJob := workflowJobText(t, workflow, "publish")
	if strings.Contains(publishJob, "    permissions:\n") {
		t.Error("publish job must retain inherited contents:write")
	}
	push := strings.Index(workflow, "\n  push:\n")
	pull := strings.Index(workflow, "\n  pull_request:\n")
	if push < 0 || pull < 0 {
		t.Fatal("push/pull_request trigger block missing")
	}
	triggerEnd := strings.Index(workflow[push:], "\n# The publish")
	if triggerEnd < 0 {
		t.Fatal("cannot find end of push/pull_request trigger block")
	}
	triggers := workflow[push : push+triggerEnd]
	if strings.Contains(triggers, "macos_runner:") || strings.Contains(triggers, "cronet-mac") || strings.Contains(triggers, "inputs:") {
		t.Error("push/pull_request triggers must not supply or route the self-hosted macos_runner input")
	}
}
