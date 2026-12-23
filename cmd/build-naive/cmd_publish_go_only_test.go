package main

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func commitGoOnlyTestChange(t *testing.T, directory, relative, addition string) string {
	t.Helper()
	path := filepath.Join(directory, filepath.FromSlash(relative))
	if info, err := os.Stat(path); err == nil && info.IsDir() {
		path = filepath.Join(path, "native-identity-change.txt")
	}
	contents, err := os.ReadFile(path)
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	writeTestFile(t, path, string(contents)+addition)
	if err := runTestCommand(directory, "git", "add", "-f", "-A"); err != nil {
		t.Fatal(err)
	}
	if err := runTestCommand(directory, "git", "commit", "-m", "go-only test change: "+relative); err != nil {
		t.Fatal(err)
	}
	return strings.TrimSpace(runCommandOutput(directory, "git", "rev-parse", "HEAD"))
}

func setupGoOnlyPublishEvidenceFixture(t *testing.T) (directory, mainCommit, manifestPath string, manifest controlledArtifactManifest) {
	t.Helper()
	directory = setupPreviousRefRestoreFixture(t)
	// This is the change the mode exists to publish: a root Go source update
	// with no native input or native payload change.
	writeTestFile(t, filepath.Join(directory, "naive_conn.go"), "package cronet\n\n// go-only source update\n")
	if err := runTestCommand(directory, "git", "add", "-f", "-A"); err != nil {
		t.Fatal(err)
	}
	if err := runTestCommand(directory, "git", "commit", "-m", "go-only root source update"); err != nil {
		t.Fatal(err)
	}
	mainCommit = strings.TrimSpace(runCommandOutput(directory, "git", "rev-parse", "HEAD"))
	manifest = controlledArtifactManifest{
		SchemaVersion:    1,
		Profile:          "jiejiebox",
		SourceCommit:     mainCommit,
		ChromiumBaseline: "154.0.8037.49",
	}
	for _, target := range controlledPublishTargets {
		nativePath := controlledNativeFiles[target]
		payload, err := gitBlobAtRef(directory, "go", nativePath)
		if err != nil {
			t.Fatal(err)
		}
		digest := sha256.Sum256(payload)
		manifest.Artifacts = append(manifest.Artifacts, artifactManifestEntry{
			Artifact: controlledArtifactNames[target],
			Target:   target,
			Files: map[string]artifactManifestFile{
				nativePath: {SHA256: hex.EncodeToString(digest[:]), Bytes: int64(len(payload))},
			},
		})
		identityPath := nativeIdentityRecordPath(target)
		identityPayload, err := os.ReadFile(filepath.Join(directory, filepath.FromSlash(identityPath)))
		if err != nil {
			t.Fatal(err)
		}
		identityDigest := sha256.Sum256(identityPayload)
		manifest.Artifacts[len(manifest.Artifacts)-1].Files[identityPath] = artifactManifestFile{
			SHA256: hex.EncodeToString(identityDigest[:]), Bytes: int64(len(identityPayload)),
		}
	}
	manifestPath = filepath.Join(t.TempDir(), "cronet-artifacts-manifest.json")
	writeArtifactManifest(t, manifestPath, manifest)
	return directory, mainCommit, manifestPath, manifest
}

func TestGoOnlyPublishEvidenceRequiresIdenticalNativePayloads(t *testing.T) {
	directory, mainCommit, manifestPath, manifest := setupGoOnlyPublishEvidenceFixture(t)
	if err := validateGoOnlyPublishEvidence(directory, mainCommit, "go", manifestPath); err != nil {
		t.Fatalf("root Go-only update with identical native payloads must pass the explicit proof: %v", err)
	}

	// This is the real failed full-rebuild shape: new native artifact bytes are
	// byte-identical to the previous go tree. The normal path still rejects it;
	// the explicit go-only proof accepts it after checking all five targets.
	drift := manifest
	drift.Artifacts = append([]artifactManifestEntry(nil), manifest.Artifacts...)
	driftPath := filepath.Join(t.TempDir(), "drift.json")
	for index := range drift.Artifacts {
		if drift.Artifacts[index].Target != "windows_amd64" {
			continue
		}
		files := make(map[string]artifactManifestFile, len(drift.Artifacts[index].Files))
		for path, recorded := range drift.Artifacts[index].Files {
			files[path] = recorded
		}
		nativePath := controlledNativeFiles["windows_amd64"]
		recorded := files[nativePath]
		recorded.SHA256 = strings.Repeat("00", 32)
		files[nativePath] = recorded
		drift.Artifacts[index].Files = files
	}
	writeArtifactManifest(t, driftPath, drift)
	err := validateGoOnlyPublishEvidence(directory, mainCommit, "go", driftPath)
	if err == nil || !strings.Contains(err.Error(), "windows_amd64") || !strings.Contains(err.Error(), "match previous published go exactly") {
		t.Fatalf("go-only proof must reject a changed native payload hash, got %v", err)
	}

	// The normal metadata-only rejection is intentionally unchanged. Restore
	// the old payloads into the staged main tree to reproduce that exact shape.
	if err := runTestCommand(directory, "git", "restore", "--source=go", "--staged", "--worktree", "--", "lib"); err != nil {
		t.Fatal(err)
	}
	if err := validateNativeRefreshEvidence(directory, "go"); err == nil || !strings.Contains(err.Error(), "metadata-only") {
		t.Fatalf("normal native refresh evidence guard must still reject byte-identical payloads, got %v", err)
	}
}

func TestGoOnlyPublishEvidenceRequiresAllNativeInputsUnchanged(t *testing.T) {
	for _, nativeInput := range controlledNativeInputPaths {
		t.Run(nativeInput, func(t *testing.T) {
			directory, _, _, manifest := setupGoOnlyPublishEvidenceFixture(t)
			mainCommit := commitGoOnlyTestChange(t, directory, nativeInput, "native input drift\n")
			manifest.SourceCommit = mainCommit
			manifestPath := filepath.Join(t.TempDir(), "cronet-artifacts-manifest.json")
			writeArtifactManifest(t, manifestPath, manifest)
			err := validateGoOnlyPublishEvidence(directory, mainCommit, "go", manifestPath)
			if err == nil || !strings.Contains(err.Error(), "native inputs") || !strings.Contains(err.Error(), "unchanged from previous published") {
				t.Fatalf("go-only proof must reject %s drift, got %v", nativeInput, err)
			}
		})
	}
}

func TestGoOnlyStagedTreeRejectsLibraryOrIncludeChanges(t *testing.T) {
	directory := setupPreviousRefRestoreFixture(t)
	if err := runTestCommand(directory, "git", "restore", "--source=go", "--staged", "--worktree", "--", "lib", "include", "include_cgo.go", "all"); err != nil {
		t.Fatal(err)
	}
	if err := validateGoOnlyStagedTree(directory, "go"); err != nil {
		t.Fatalf("restored previous published tree must pass the go-only staging proof: %v", err)
	}
	writeTestFile(t, filepath.Join(directory, "lib", "windows_amd64", "libcronet.a"), "metadata-only change")
	if err := runTestCommand(directory, "git", "add", "-f", "-A"); err != nil {
		t.Fatal(err)
	}
	err := validateGoOnlyStagedTree(directory, "go")
	if err == nil || !strings.Contains(err.Error(), "lib/windows_amd64/libcronet.a") {
		t.Fatalf("go-only staged-tree proof must reject a library change, got %v", err)
	}
}

func TestGoOnlyPublishKeepsEveryLibraryVersion(t *testing.T) {
	targets := sortedAll29()
	previous := make(map[string]string, len(targets))
	for _, target := range targets {
		previous[target] = "v0.0.0-previous-" + target
	}
	const unusedNewLibVersion = "v0.0.0-go-only-must-not-use"
	versions, err := libraryVersionsForPublish(targets, nil, unusedNewLibVersion, previous)
	if err != nil {
		t.Fatal(err)
	}
	for _, target := range targets {
		if versions[target] != previous[target] {
			t.Errorf("go-only lib/%s version = %q, want retained %q", target, versions[target], previous[target])
		}
	}
	if err := validateLibraryVersionMapping(targets, nil, unusedNewLibVersion, previous, versions); err != nil {
		t.Fatalf("go-only all-libraries-retained mapping rejected: %v", err)
	}
	allDirectory := t.TempDir()
	generateAllGoMod(allDirectory, "example/cronet-go", "v0.0.1-new-root", targets, versions)
	content, err := os.ReadFile(filepath.Join(allDirectory, "go.mod"))
	if err != nil {
		t.Fatal(err)
	}
	text := string(content)
	if !strings.Contains(text, "example/cronet-go v0.0.1-new-root") {
		t.Error("go-only all/go.mod must reference the new root version")
	}
	if strings.Contains(text, unusedNewLibVersion) {
		t.Error("go-only all/go.mod must not assign a new version to any lib")
	}
}

func TestPublicGoOnlyModeIsOptInAndWorkflowWired(t *testing.T) {
	flag := commandPublish.Flags().Lookup("go-only")
	if flag == nil {
		t.Fatal("publish command has no --go-only flag")
	}
	if flag.DefValue != "false" {
		t.Fatalf("--go-only default = %q, want false for the normal strict path", flag.DefValue)
	}
	raw, err := os.ReadFile(filepath.Join("..", "..", ".github", "workflows", "naive-build.yml"))
	if err != nil {
		t.Fatal(err)
	}
	text := string(raw)
	dispatchStart := strings.Index(text, "\n  workflow_dispatch:\n")
	dispatchEnd := strings.Index(text, "\n  push:\n")
	if dispatchStart < 0 || dispatchEnd < 0 {
		t.Fatal("cannot find workflow_dispatch inputs block")
	}
	inputs := text[dispatchStart:dispatchEnd]
	for _, required := range []string{
		"      go_only:\n",
		"        type: boolean\n",
		"        default: false\n",
		"Optional Go-only root module update",
	} {
		if !strings.Contains(inputs, required) {
			t.Errorf("workflow_dispatch missing fail-closed go-only input requirement %q", required)
		}
	}
	planStart := strings.Index(text, "\n  plan:\n")
	planEnd := strings.Index(text, "\n  linux:\n")
	if planStart < 0 || planEnd < 0 {
		t.Fatal("cannot find plan job block")
	}
	plan := text[planStart:planEnd]
	for _, required := range []string{
		`if [ "${{ inputs.go_only }}" = "true" ]; then`,
		`[ "$profile" != "jiejiebox" ] || [ -z "${{ inputs.reuse_run_id }}" ]`,
		"go_only requires profile=jiejiebox, reuse_run_id, and publish=true or validate_only=true (no native rebuild)",
		`if [ "${{ inputs.validate_only }}" = "true" ]; then`,
		"validate_only requires go_only=true, publish=false, profile=jiejiebox and reuse_run_id (it must never write)",
	} {
		if !strings.Contains(plan, required) {
			t.Errorf("plan job missing go-only fail-closed requirement %q", required)
		}
	}
	publishStart := strings.Index(text, "\n  publish:\n")
	consumeStart := strings.Index(text[publishStart:], "\n  consume:\n")
	if publishStart < 0 || consumeStart < 0 {
		t.Fatal("cannot find publish job block")
	}
	publishJob := text[publishStart : publishStart+consumeStart]
	for _, required := range []string{
		`if [ "${{ inputs.go_only || 'false' }}" = "true" ]; then`,
		"extra+=(--go-only --validate-only --candidate-dir",
		"--artifact-manifest cronet-artifacts-manifest.json",
	} {
		if !strings.Contains(publishJob, required) {
			t.Errorf("publish job missing go-only wiring %q", required)
		}
	}
}
