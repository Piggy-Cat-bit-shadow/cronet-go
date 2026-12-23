package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func commitNativeIdentityFixtureFile(t *testing.T, directory, relative, contents string) string {
	t.Helper()
	writeTestFile(t, filepath.Join(directory, filepath.FromSlash(relative)), contents)
	if err := runTestCommand(directory, "git", "add", "-f", "-A"); err != nil {
		t.Fatal(err)
	}
	if err := runTestCommand(directory, "git", "commit", "-m", "native identity fixture: "+relative); err != nil {
		t.Fatal(err)
	}
	return strings.TrimSpace(runCommandOutput(directory, "git", "rev-parse", "HEAD"))
}

func TestNativeSourceInventoryIsCompleteAndSpecific(t *testing.T) {
	required := []string{
		"naiveproxy",
		"cmd/build-naive/cmd.go",
		"cmd/build-naive/cmd_build.go",
		"cmd/build-naive/cmd_env.go",
		"cmd/build-naive/cmd_package.go",
		"cmd/build-naive/cmd_download_toolchain.go",
	}
	seen := make(map[string]bool)
	for _, path := range nativeSourcePaths {
		if seen[path] {
			t.Fatalf("duplicate native source input %q", path)
		}
		seen[path] = true
	}
	for _, path := range required {
		if !seen[path] {
			t.Errorf("authoritative native source inventory is missing %q", path)
		}
	}
	for _, excluded := range []string{"cmd/build-naive/cmd_publish.go", "cmd/build-naive/cmd_identity.go"} {
		if seen[excluded] {
			t.Errorf("publication/identity code %q must not invalidate native builds", excluded)
		}
	}
}

func TestNativeRecipeDigestInvalidatesProducerButNotPublisher(t *testing.T) {
	workflow, err := os.ReadFile(filepath.Join("..", "..", nativeIdentityWorkflow))
	if err != nil {
		t.Fatal(err)
	}
	base, err := nativeRecipeDigest(workflow)
	if err != nil {
		t.Fatal(err)
	}
	if again, err := nativeRecipeDigest(workflow); err != nil || again != base {
		t.Fatalf("recipe digest is not deterministic: %q vs %q, %v", again, base, err)
	}
	producerChanges := [][2]string{
		{"sudo apt install -y ninja-build ccache", "sudo apt install -y ninja-build ccache zstd"},
		{"actions/checkout@v4", "actions/checkout@v5"},
	}
	for _, change := range producerChanges {
		if !strings.Contains(string(workflow), change[0]) {
			t.Fatalf("workflow no longer contains recipe test input %q", change[0])
		}
		changed := strings.ReplaceAll(string(workflow), change[0], change[1])
		got, err := nativeRecipeDigest([]byte(changed))
		if err != nil {
			t.Fatal(err)
		}
		if got == base {
			t.Errorf("producer recipe change %q did not invalidate digest", change[1])
		}
	}
	publishOnly := strings.Replace(string(workflow), "if: inputs.publish || inputs.validate_only", "if: inputs.publish || inputs.validate_only # publish-only edit", 1)
	if publishOnly == string(workflow) {
		t.Fatal("test control did not edit the publish block")
	}
	got, err := nativeRecipeDigest([]byte(publishOnly))
	if err != nil {
		t.Fatal(err)
	}
	if got != base {
		t.Error("publish-only workflow edit must not invalidate native recipe")
	}
	if _, err := nativeRecipeDigest([]byte("name: Build\njobs:\n  publish: {}\n")); err == nil {
		t.Error("missing native producer jobs must fail closed")
	}
}

func TestNativeClassificationUsesCompleteIdentityAndFailsClosed(t *testing.T) {
	cases := []struct {
		name       string
		mutate     func(t *testing.T, directory string)
		event      string
		base       string
		wantBuild  bool
		wantReason string
	}{
		{name: "unchanged push", event: "push", wantBuild: false, wantReason: "native-inputs-unchanged"},
		{name: "go source only", event: "push", mutate: func(t *testing.T, d string) {
			commitGoOnlyTestChange(t, d, "naive_conn.go", "go-only\n")
		}, wantBuild: false, wantReason: "native-inputs-unchanged"},
		{name: "cmd env only", event: "push", mutate: func(t *testing.T, d string) {
			commitGoOnlyTestChange(t, d, "cmd/build-naive/cmd_env.go", "sysroot change\n")
		}, wantBuild: true, wantReason: "native-source-changed"},
		{name: "cmd package only", event: "pull_request", mutate: func(t *testing.T, d string) {
			commitGoOnlyTestChange(t, d, "cmd/build-naive/cmd_package.go", "header generation change\n")
		}, wantBuild: true, wantReason: "native-source-changed"},
		{name: "real native source change", event: "push", mutate: func(t *testing.T, d string) {
			commitGoOnlyTestChange(t, d, "naiveproxy", "native patch change\n")
		}, wantBuild: true, wantReason: "native-source-changed"},
		{name: "producer recipe change", event: "push", mutate: func(t *testing.T, d string) {
			path := filepath.Join(d, filepath.FromSlash(nativeIdentityWorkflow))
			raw, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			change := strings.Replace(string(raw), "sudo apt install -y ninja-build ccache", "sudo apt install -y ninja-build ccache zstd", 1)
			if change == string(raw) {
				t.Fatal("workflow fixture has no producer recipe control")
			}
			commitNativeIdentityFixtureFile(t, d, nativeIdentityWorkflow, change)
		}, wantBuild: true, wantReason: "native-recipe-changed"},
		{name: "publish only workflow change", event: "push", mutate: func(t *testing.T, d string) {
			commitGoOnlyTestChange(t, d, nativeIdentityWorkflow, "# publication-only trailing comment\n")
		}, wantBuild: false, wantReason: "native-inputs-unchanged"},
		{name: "unknown base", event: "push", base: strings.Repeat("a", 40), wantBuild: true, wantReason: "unknown-base"},
		{name: "zero base", event: "pull_request", base: strings.Repeat("0", 40), wantBuild: true, wantReason: "unknown-base"},
		{name: "manual dispatch", event: "workflow_dispatch", wantBuild: true, wantReason: "manual-dispatch"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			directory := setupPreviousRefRestoreFixture(t)
			base := strings.TrimSpace(runCommandOutput(directory, "git", "rev-parse", "HEAD"))
			if tc.mutate != nil {
				tc.mutate(t, directory)
			}
			if tc.base != "" {
				base = tc.base
			}
			decision, err := classifyNativeChange(directory, tc.event, base, "HEAD")
			if err != nil {
				t.Fatal(err)
			}
			if decision.BuildNative != tc.wantBuild || decision.Reason != tc.wantReason {
				t.Fatalf("classification = build=%t reason=%s, want build=%t reason=%s", decision.BuildNative, decision.Reason, tc.wantBuild, tc.wantReason)
			}
		})
	}
}

func TestNativeIdentityObservesOutputAndEnvironmentDrift(t *testing.T) {
	identity := nativeRuntimeIdentity{
		SchemaVersion: nativeIdentitySchemaVersion,
		GOOS:          "linux",
		GOARCH:        "amd64",
		Environment:   []string{"ImageVersion=20261201.1.0"},
		Probes: []nativeProbe{
			{Name: "go version", Status: "ok", Output: "go version go1.25.5 linux/amd64"},
		},
	}
	base, err := runtimeIdentityDigest(identity)
	if err != nil {
		t.Fatal(err)
	}
	changedOutput := identity
	changedOutput.Probes = append([]nativeProbe(nil), identity.Probes...)
	changedOutput.Probes[0].Output = "go version go1.25.6 linux/amd64"
	got, err := runtimeIdentityDigest(changedOutput)
	if err != nil || got == base {
		t.Fatalf("toolchain output drift did not change runtime digest: %q vs %q, %v", got, base, err)
	}
	changedRunner := identity
	changedRunner.Environment = []string{"ImageVersion=20261202.1.0"}
	got, err = runtimeIdentityDigest(changedRunner)
	if err != nil || got == base {
		t.Fatalf("runner image drift did not change runtime digest: %q vs %q, %v", got, base, err)
	}
}

func TestRecordUsesObservedToolchainRuntimeNotCallerSuppliedLabel(t *testing.T) {
	directory := setupPreviousRefRestoreFixture(t)
	target := Target{OS: "android", CPU: "arm64", GOOS: "android", ARCH: "arm64"}
	outputDirectory := getOutputDirectory(target)
	toolchainPath := filepath.Join(directory, "naiveproxy", "src", filepath.FromSlash(outputDirectory), nativeToolchainFileName)
	observed := nativeRuntimeIdentity{
		SchemaVersion: nativeIdentitySchemaVersion,
		GOOS:          "linux",
		GOARCH:        "amd64",
		Probes:        []nativeProbe{{Name: "go version", Status: "ok", Output: "go version go1.25.5 linux/amd64"}},
	}
	observedRuntime, err := runtimeIdentityDigest(observed)
	if err != nil {
		t.Fatal(err)
	}
	observed.SHA256 = observedRuntime
	toolchain := nativeToolchainIdentity{
		SchemaVersion:   nativeIdentitySchemaVersion,
		OutputDirectory: outputDirectory,
		GOOS:            "linux",
		GOARCH:          "amd64",
		Runtime:         observed,
		RuntimeSHA256:   observedRuntime,
	}
	raw, err := json.MarshalIndent(toolchain, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, toolchainPath, string(raw))
	t.Setenv("GITHUB_RUN_ID", "fixture-run")
	t.Setenv("GITHUB_JOB", "android")
	output := filepath.Join(directory, filepath.FromSlash(nativeIdentityRecordPath("android_arm64")))
	if err := writeNativeIdentityRecord(directory, target, output, ""); err != nil {
		t.Fatal(err)
	}
	record, err := readNativeIdentityRecord(output)
	if err != nil {
		t.Fatal(err)
	}
	if record.RuntimeSHA256 != observedRuntime {
		t.Fatalf("recorded runtime = %s, want observed toolchain runtime %s", record.RuntimeSHA256, observedRuntime)
	}
	if err := os.Remove(toolchainPath); err != nil {
		t.Fatal(err)
	}
	if err := writeNativeIdentityRecord(directory, target, output, ""); err == nil || !strings.Contains(err.Error(), "observed native toolchain") {
		t.Fatalf("missing observed toolchain must fail closed, got %v", err)
	}
}

func TestNativeIdentityRecordRejectsForgeryAndUnknowns(t *testing.T) {
	directory := setupPreviousRefRestoreFixture(t)
	record, err := readNativeIdentityRecord(filepath.Join(directory, filepath.FromSlash(nativeIdentityRecordPath("darwin_arm64"))))
	if err != nil {
		t.Fatal(err)
	}
	if err := validateNativeIdentityRecord(record, "darwin_arm64"); err != nil {
		t.Fatalf("fixture record must be valid: %v", err)
	}
	if err := validateNativeIdentityEvidence(directory, "fixture-run"); err != nil {
		t.Fatalf("complete fixture identity must validate: %v", err)
	}
	if err := validateGoOnlyNativeIdentityEvidence(directory, "go"); err != nil {
		t.Fatalf("fixture artifact and previous-go identities must match: %v", err)
	}

	for _, tc := range []struct {
		name   string
		mutate func(*nativeIdentityRecord)
		want   string
	}{
		{name: "wrong target", mutate: func(r *nativeIdentityRecord) { r.Target = "ios_arm64" }, want: "does not match"},
		{name: "missing runtime", mutate: func(r *nativeIdentityRecord) { r.RuntimeSHA256 = "" }, want: "runtime_sha256"},
		{name: "invalid toolchain digest", mutate: func(r *nativeIdentityRecord) { r.ToolchainSHA256 = "not-a-digest" }, want: "toolchain_sha256"},
		{name: "missing producer", mutate: func(r *nativeIdentityRecord) { r.ProducerRunID = "" }, want: "producer run"},
		{name: "wrong schema", mutate: func(r *nativeIdentityRecord) { r.SchemaVersion = 2 }, want: "schema_version"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bad := record
			tc.mutate(&bad)
			if err := validateNativeIdentityRecord(bad, "darwin_arm64"); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("forged record error = %v, want %q", err, tc.want)
			}
		})
	}

	// A record from another run cannot be presented as evidence for the selected seed.
	if err := validateNativeIdentityEvidence(directory, "another-run"); err == nil || !strings.Contains(err.Error(), "producer run") {
		t.Fatalf("wrong producer run must be rejected, got %v", err)
	}
	path := filepath.Join(directory, filepath.FromSlash(nativeIdentityRecordPath("android_arm64")))
	bad := record
	bad.Target = "android_arm64"
	bad.ProducerRunID = "fixture-run"
	bad.SourceSHA256 = strings.Repeat("33", 32)
	raw, err := json.MarshalIndent(bad, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, path, string(append(raw, '\n')))
	if err := validateNativeIdentityEvidence(directory, "fixture-run"); err == nil || !strings.Contains(err.Error(), "source identity") {
		t.Fatalf("self-asserted source identity must be compared with the git tree, got %v", err)
	}

	missing := setupPreviousRefRestoreFixture(t)
	if err := os.Remove(filepath.Join(missing, filepath.FromSlash(nativeIdentityRecordPath("windows_amd64")))); err != nil {
		t.Fatal(err)
	}
	if err := validateNativeIdentityEvidence(missing, "fixture-run"); err == nil || !strings.Contains(err.Error(), "windows_amd64") {
		t.Fatalf("missing target identity must fail closed, got %v", err)
	}
}

func TestValidateOnlyMaterializesCandidateWithoutChangingRefs(t *testing.T) {
	directory := setupPreviousRefRestoreFixture(t)
	commitGoOnlyTestChange(t, directory, "naive_conn.go", "candidate-only root change\n")
	before := runCommandOutput(directory, "git", "show-ref")
	candidate := filepath.Join(t.TempDir(), "candidate")
	got, cleanup, err := materializeValidatedGoOnlyCandidate(directory, "go", controlledPublishTargets, candidate)
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	if got != candidate {
		t.Fatalf("candidate path = %q, want %q", got, candidate)
	}
	after := runCommandOutput(directory, "git", "show-ref")
	if before != after {
		t.Fatalf("validate-only changed refs before/after:\n%s", after)
	}
	payload, err := os.ReadFile(filepath.Join(candidate, "lib", "android_arm64", "libcronet.a"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(payload), "go-old-generation") {
		t.Fatalf("candidate native payload was not restored from previous go generation: %q", string(payload))
	}
	source, err := os.ReadFile(filepath.Join(candidate, "naive_conn.go"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(source), "candidate-only root change") {
		t.Fatalf("candidate did not retain candidate root source: %q", string(source))
	}
}

func TestNativeIdentityPathsCoverPackageMetadata(t *testing.T) {
	// This is an explicit regression for the original three-path hole. Compare
	// the actual digests, not just membership of the list.
	directory := setupPreviousRefRestoreFixture(t)
	base, err := staticNativeIdentityAt(directory, "HEAD")
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"cmd/build-naive/cmd_env.go", "cmd/build-naive/cmd_package.go"} {
		changed := setupPreviousRefRestoreFixture(t)
		commitGoOnlyTestChange(t, changed, path, "identity drift\n")
		got, err := staticNativeIdentityAt(changed, "HEAD")
		if err != nil {
			t.Fatal(err)
		}
		if got.SourceSHA256 == base.SourceSHA256 {
			t.Errorf("%s-only change did not change source identity", path)
		}
		if got.RecipeSHA256 != base.RecipeSHA256 {
			t.Errorf("%s-only change unexpectedly changed recipe identity", path)
		}
	}
}

func TestNativeIdentityDigestsAreSha256(t *testing.T) {
	directory := setupPreviousRefRestoreFixture(t)
	identity, err := staticNativeIdentityAt(directory, "HEAD")
	if err != nil {
		t.Fatal(err)
	}
	for name, digest := range map[string]string{"source": identity.SourceSHA256, "recipe": identity.RecipeSHA256} {
		raw, err := hex.DecodeString(digest)
		if err != nil || len(raw) != sha256.Size {
			t.Errorf("%s digest %q is not sha256: %v", name, digest, err)
		}
	}
}
