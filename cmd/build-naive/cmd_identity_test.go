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
	directory := setupPreviousRefRestoreFixture(t)
	required := []string{
		"naiveproxy",
		"go.mod",
		"go.sum",
		"cmd/build-naive/cmd.go",
		"cmd/build-naive/cmd_build.go",
		"cmd/build-naive/cmd_env.go",
		"cmd/build-naive/cmd_package.go",
		"cmd/build-naive/cmd_download_toolchain.go",
		"cmd/build-naive/cmd_publish.go",
		"cmd/build-naive/cmd_identity.go",
		"cmd/build-naive/cmd_identity_evidence.go",
		"cmd/build-naive/cmd_identity_links.go",
		"cmd/build-naive/cmd_ios_source_patch.go",
		"cmd/build-naive/cmd_candidate_worktree.go",
	}
	paths, err := nativeSourcePathsAt(directory, "HEAD")
	if err != nil {
		t.Fatal(err)
	}
	seen := make(map[string]bool)
	for _, path := range paths {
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
	for path := range seen {
		if strings.HasSuffix(path, "_test.go") {
			t.Errorf("test-only file %q must not be part of the builder identity", path)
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
		{`echo 'windows={"arch":["amd64","arm64"]}' >> "$GITHUB_OUTPUT"`, `echo 'windows={"arch":["amd64"]}' >> "$GITHUB_OUTPUT"`},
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
		wantGo     bool
	}{
		{name: "unchanged push", event: "push", wantBuild: false, wantReason: "native-inputs-unchanged"},
		{name: "go source only", event: "push", mutate: func(t *testing.T, d string) {
			commitGoOnlyTestChange(t, d, "naive_conn.go", "go-only\n")
		}, wantBuild: false, wantReason: "native-inputs-unchanged", wantGo: true},
		{name: "cmd env only", event: "push", mutate: func(t *testing.T, d string) {
			commitGoOnlyTestChange(t, d, "cmd/build-naive/cmd_env.go", "sysroot change\n")
		}, wantBuild: true, wantReason: "native-source-changed", wantGo: true},
		{name: "cmd package only", event: "pull_request", mutate: func(t *testing.T, d string) {
			commitGoOnlyTestChange(t, d, "cmd/build-naive/cmd_package.go", "header generation change\n")
		}, wantBuild: true, wantReason: "native-source-changed", wantGo: true},
		{name: "real native source change", event: "push", mutate: func(t *testing.T, d string) {
			commitGoOnlyTestChange(t, d, "naiveproxy", "native patch change\n")
		}, wantBuild: true, wantReason: "native-source-changed"},
		{name: "builder Go module change", event: "push", mutate: func(t *testing.T, d string) {
			commitGoOnlyTestChange(t, d, "go.mod", "// builder dependency update\n")
		}, wantBuild: true, wantReason: "native-source-changed", wantGo: true},
		{name: "builder go.sum change", event: "push", mutate: func(t *testing.T, d string) {
			commitGoOnlyTestChange(t, d, "go.sum", "// builder checksum update\n")
		}, wantBuild: true, wantReason: "native-source-changed", wantGo: true},
		{name: "new go workspace input", event: "push", mutate: func(t *testing.T, d string) {
			commitNativeIdentityFixtureFile(t, d, "go.work", "go 1.25.0\nuse .\n")
		}, wantBuild: true, wantReason: "native-source-changed", wantGo: true},
		{name: "new builder implementation file", event: "push", mutate: func(t *testing.T, d string) {
			commitNativeIdentityFixtureFile(t, d, "cmd/build-naive/future_builder.go", "package main\n\nvar futureBuilderInput = 1\n")
		}, wantBuild: true, wantReason: "native-source-changed", wantGo: true},
		{name: "plan matrix change", event: "push", mutate: func(t *testing.T, d string) {
			path := filepath.Join(d, filepath.FromSlash(nativeIdentityWorkflow))
			raw, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			change := strings.Replace(string(raw), `echo 'windows={"arch":["amd64","arm64"]}' >> "$GITHUB_OUTPUT"`, `echo 'windows={"arch":["amd64"]}' >> "$GITHUB_OUTPUT"`, 1)
			if change == string(raw) {
				t.Fatal("workflow fixture has no plan matrix control")
			}
			commitNativeIdentityFixtureFile(t, d, nativeIdentityWorkflow, change)
		}, wantBuild: true, wantReason: "native-recipe-changed"},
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
		{name: "unknown base", event: "push", base: strings.Repeat("a", 40), wantBuild: true, wantReason: "unknown-base", wantGo: true},
		{name: "zero base", event: "pull_request", base: strings.Repeat("0", 40), wantBuild: true, wantReason: "unknown-base", wantGo: true},
		{name: "manual dispatch", event: "workflow_dispatch", wantBuild: true, wantReason: "manual-dispatch", wantGo: true},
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
			if decision.BuildNative != tc.wantBuild || decision.Reason != tc.wantReason || decision.GoChanged != tc.wantGo {
				t.Fatalf("classification = build=%t go=%t reason=%s, want build=%t go=%t reason=%s", decision.BuildNative, decision.GoChanged, decision.Reason, tc.wantBuild, tc.wantGo, tc.wantReason)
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
		Probes: []nativeProbe{
			{Name: "chromium clang --version", Status: "ok", Output: "clang version fixture"},
			{Name: "chromium gn --version", Status: "ok", Output: "gn version fixture"},
		},
	}
	raw, err := json.MarshalIndent(toolchain, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, toolchainPath, string(raw))
	t.Setenv("GITHUB_RUN_ID", fixtureProducerRunID)
	t.Setenv("GITHUB_RUN_ATTEMPT", "1")
	t.Setenv("GITHUB_JOB", "android")
	t.Setenv("GITHUB_REPOSITORY", fixtureProducerRepo)
	t.Setenv("GITHUB_WORKFLOW_REF", fixtureProducerRepo+"/"+nativeIdentityWorkflow+"@refs/heads/main")
	t.Setenv("GITHUB_REF", "refs/heads/main")
	t.Setenv("GITHUB_REF_NAME", "main")
	t.Setenv("GITHUB_EVENT_NAME", "workflow_dispatch")
	output := filepath.Join(directory, filepath.FromSlash(nativeIdentityRecordPath("android_arm64")))
	if err := writeNativeIdentityRecord(directory, target, output, "", false); err != nil {
		t.Fatal(err)
	}
	record, err := readNativeIdentityRecord(output)
	if err != nil {
		t.Fatal(err)
	}
	if record.RuntimeSHA256 != observedRuntime {
		t.Fatalf("recorded runtime = %s, want observed toolchain runtime %s", record.RuntimeSHA256, observedRuntime)
	}
	if len(record.Toolchain.Probes) != 2 || record.Toolchain.Probes[0].Output != "clang version fixture" ||
		record.Toolchain.Probes[1].Output != "gn version fixture" ||
		len(record.Toolchain.Runtime.Probes) == 0 || record.Toolchain.Runtime.Probes[0].Output != "go version go1.25.5 linux/amd64" {
		t.Fatalf("artifact record does not carry the full inspectable toolchain/runtime values: %+v", record.Toolchain)
	}
	if record.ProducerRunAttempt != fixtureProducerRunAttempt || record.ProducerRepository != fixtureProducerRepo ||
		record.ProducerWorkflowPath != nativeIdentityWorkflow || record.ProducerEvent != "workflow_dispatch" ||
		record.ProducerRef != "refs/heads/main" || record.ProducerJob != "android" {
		t.Fatalf("record did not capture complete producer identity: %+v", record)
	}
	if err := os.Remove(toolchainPath); err != nil {
		t.Fatal(err)
	}
	if err := writeNativeIdentityRecord(directory, target, output, "", false); err == nil || !strings.Contains(err.Error(), "observed native toolchain") {
		t.Fatalf("missing observed toolchain must fail closed, got %v", err)
	}
}

func TestChromiumNativeToolchainProbePathsPerHostOS(t *testing.T) {
	root := filepath.Join("fixture", "naiveproxy", "src")
	for _, tc := range []struct {
		host      string
		wantClang string
		wantGN    string
	}{
		{host: "windows", wantClang: "third_party/llvm-build/Release+Asserts/bin/clang-cl.exe", wantGN: "gn/out/gn.exe"},
		{host: "linux", wantClang: "third_party/llvm-build/Release+Asserts/bin/clang", wantGN: "gn/out/gn"},
		{host: "darwin", wantClang: "third_party/llvm-build/Release+Asserts/bin/clang", wantGN: "gn/out/gn"},
	} {
		t.Run(tc.host, func(t *testing.T) {
			clang, gn, err := chromiumNativeToolchainProbePaths(root, tc.host)
			if err != nil {
				t.Fatal(err)
			}
			if got := filepath.ToSlash(clang); !strings.HasSuffix(got, "/"+tc.wantClang) {
				t.Errorf("clang probe path = %q, want suffix %q", got, tc.wantClang)
			}
			if got := filepath.ToSlash(gn); !strings.HasSuffix(got, "/"+tc.wantGN) {
				t.Errorf("gn probe path = %q, want suffix %q", got, tc.wantGN)
			}
			if tc.host == "windows" && filepath.Base(clang) != "clang-cl.exe" {
				t.Errorf("Windows probe used %q, but Chromium's Win bundle ships clang-cl.exe", filepath.Base(clang))
			}
		})
	}
	if _, _, err := chromiumNativeToolchainProbePaths(root, "plan9"); err == nil {
		t.Error("unknown host OS must not silently select a toolchain probe")
	}
}

func TestChromiumNativeToolchainProbePathsKeepLinuxAndDarwinNames(t *testing.T) {
	root := t.TempDir()
	for _, host := range []string{"linux", "darwin"} {
		clang, gn, err := chromiumNativeToolchainProbePaths(root, host)
		if err != nil {
			t.Fatal(err)
		}
		if filepath.Base(clang) != "clang" || filepath.Base(gn) != "gn" {
			t.Errorf("%s probes = %q / %q, want Unix clang/gn names", host, clang, gn)
		}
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
	evidencePath := writeNativeProducerEvidenceForFixture(t, directory, fixtureProducerRunID, record.ProducerCommit, fixtureProducerRunAttempt)
	if err := validateNativeIdentityEvidence(directory, fixtureProducerRunID, fixtureProducerRunID, evidencePath); err != nil {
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
		{name: "missing producer attempt", mutate: func(r *nativeIdentityRecord) { r.ProducerRunAttempt = 0 }, want: "attempt"},
		{name: "missing producer repository", mutate: func(r *nativeIdentityRecord) { r.ProducerRepository = "" }, want: "repository"},
		{name: "missing producer workflow", mutate: func(r *nativeIdentityRecord) { r.ProducerWorkflowPath = "" }, want: "workflow"},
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
	if err := validateNativeIdentityEvidence(directory, "another-run", fixtureProducerRunID, evidencePath); err == nil || !strings.Contains(err.Error(), "producer run") {
		t.Fatalf("wrong producer run must be rejected, got %v", err)
	}
	path := filepath.Join(directory, filepath.FromSlash(nativeIdentityRecordPath("android_arm64")))
	bad, err := readNativeIdentityRecord(path)
	if err != nil {
		t.Fatal(err)
	}
	bad.SourceSHA256 = strings.Repeat("33", 32)
	raw, err := json.MarshalIndent(bad, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, path, string(append(raw, '\n')))
	if err := validateNativeIdentityEvidence(directory, fixtureProducerRunID, fixtureProducerRunID, evidencePath); err == nil || !strings.Contains(err.Error(), "source identity") {
		t.Fatalf("self-asserted source identity must be compared with the git tree, got %v", err)
	}

	missing := setupPreviousRefRestoreFixture(t)
	missingRecord, err := readNativeIdentityRecord(filepath.Join(missing, filepath.FromSlash(nativeIdentityRecordPath("android_amd64"))))
	if err != nil {
		t.Fatal(err)
	}
	missingEvidence := writeNativeProducerEvidenceForFixture(t, missing, fixtureProducerRunID, missingRecord.ProducerCommit, fixtureProducerRunAttempt)
	if err := os.Remove(filepath.Join(missing, filepath.FromSlash(nativeIdentityRecordPath("windows_amd64")))); err != nil {
		t.Fatal(err)
	}
	if err := validateNativeIdentityEvidence(missing, fixtureProducerRunID, fixtureProducerRunID, missingEvidence); err == nil || !strings.Contains(err.Error(), "windows_amd64") {
		t.Fatalf("missing target identity must fail closed, got %v", err)
	}
}

func TestNativeIdentityRecordRequiresInspectableToolchainObservations(t *testing.T) {
	directory := setupPreviousRefRestoreFixture(t)
	path := filepath.Join(directory, filepath.FromSlash(nativeIdentityRecordPath("android_arm64")))
	for _, tc := range []struct {
		name   string
		mutate func(*nativeIdentityRecord)
		want   string
	}{
		{name: "no embedded toolchain", mutate: func(r *nativeIdentityRecord) { r.Toolchain = nativeToolchainIdentity{} }, want: "toolchain"},
		{name: "missing runtime probes", mutate: func(r *nativeIdentityRecord) {
			rt := r.Toolchain.Runtime
			rt.Probes = nil
			r.Toolchain.Runtime = rt
		}, want: "runtime digest cannot be reproduced"},
		{name: "tampered runtime output", mutate: func(r *nativeIdentityRecord) {
			rt := r.Toolchain.Runtime
			rt.Probes = append([]nativeProbe(nil), rt.Probes...)
			rt.Probes[0].Output += " tampered"
			r.Toolchain.Runtime = rt
		}, want: "runtime digest cannot be reproduced"},
		{name: "tampered clang observation", mutate: func(r *nativeIdentityRecord) {
			r.Toolchain.Probes = append([]nativeProbe(nil), r.Toolchain.Probes...)
			r.Toolchain.Probes[0].Output += " tampered"
		}, want: "toolchain digest cannot be reproduced"},
		{name: "missing gn observation", mutate: func(r *nativeIdentityRecord) {
			r.Toolchain.Probes = append([]nativeProbe(nil), r.Toolchain.Probes[:1]...)
		}, want: "missing complete successful clang/gn/runtime observations"},
		{name: "wrong observed target output directory", mutate: func(r *nativeIdentityRecord) {
			r.Toolchain.OutputDirectory = "out/cronet-win-x64"
		}, want: "does not match expected"},
		{name: "wrong observed host OS", mutate: func(r *nativeIdentityRecord) { r.Toolchain.GOOS = "windows" }, want: "host os"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			record, err := readNativeIdentityRecord(path)
			if err != nil {
				t.Fatal(err)
			}
			tc.mutate(&record)
			if err := validateNativeIdentityRecord(record, "android_arm64"); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("tampered evidence error = %v, want %q", err, tc.want)
			}
		})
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
