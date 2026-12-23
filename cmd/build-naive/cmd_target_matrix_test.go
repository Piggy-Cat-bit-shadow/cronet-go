package main

import (
	"encoding/json"
	"path/filepath"
	"sort"
	"testing"
)

func sortedTargetNames(t *testing.T, matrix map[string][]string) []string {
	t.Helper()
	seen := make(map[string]bool)
	for _, targets := range matrix {
		for _, target := range targets {
			seen[target] = true
		}
	}
	names := make([]string, 0, len(seen))
	for name := range seen {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

func TestNativeRecordGenerationCoversAllActualBuildMatrices(t *testing.T) {
	// Snapshots of plan outputs in naive-build.yml. If a profile adds/removes
	// targets, this matrix must change with it; record validation itself is
	// derived from allTargets + Linux musl, not from these test literals.
	profiles := map[string][]string{
		"main": {
			"linux_amd64", "windows_amd64", "android_arm64", "darwin_arm64", "ios_arm64",
		},
		"jiejiebox": {
			"android_arm64", "android_amd64", "windows_amd64", "darwin_arm64", "ios_arm64",
		},
		"full": {
			"linux_amd64", "linux_arm64", "linux_386", "linux_arm", "linux_loong64", "linux_mipsle", "linux_mips64le", "linux_riscv64",
			"linux_amd64_musl", "linux_arm64_musl", "linux_386_musl", "linux_arm_musl", "linux_loong64_musl", "linux_mipsle_musl", "linux_riscv64_musl",
			"windows_amd64", "windows_arm64",
			"android_arm64", "android_amd64", "android_arm", "android_386",
			"darwin_amd64", "darwin_arm64", "ios_arm64", "ios_arm64_simulator", "ios_amd64_simulator",
			"tvos_arm64", "tvos_arm64_simulator", "tvos_amd64_simulator",
		},
	}
	for profile, targets := range profiles {
		for _, target := range targets {
			if _, ok := targetForLibraryDirectoryName(target); !ok {
				t.Errorf("%s profile target %s is not in the authoritative target definitions", profile, target)
			}
		}
	}
	if got := len(profiles["main"]); got != 5 {
		t.Fatalf("main matrix has %d targets", got)
	}
	if got := len(sortedTargetNames(t, profiles)); got != 29 {
		t.Fatalf("union of actual profile targets = %d, want 29", got)
	}
	if len(controlledPublishTargets) != 5 {
		t.Fatalf("publish target contract changed to %d entries", len(controlledPublishTargets))
	}
	publishSet := make(map[string]bool, len(controlledPublishTargets))
	for _, target := range controlledPublishTargets {
		publishSet[target] = true
	}
	for _, target := range []string{"linux_amd64", "linux_386_musl", "ios_amd64_simulator", "tvos_arm64"} {
		if publishSet[target] {
			t.Errorf("non-controlled build target %s leaked into publication set", target)
		}
	}

	directory := setupPreviousRefRestoreFixture(t)
	t.Setenv("GITHUB_RUN_ID", fixtureProducerRunID)
	t.Setenv("GITHUB_RUN_ATTEMPT", "1")
	t.Setenv("GITHUB_JOB", "matrix-record-test")
	t.Setenv("GITHUB_REPOSITORY", fixtureProducerRepo)
	t.Setenv("GITHUB_WORKFLOW_REF", fixtureProducerRepo+"/"+nativeIdentityWorkflow+"@refs/heads/main")
	t.Setenv("GITHUB_REF", "refs/heads/main")
	t.Setenv("GITHUB_REF_NAME", "main")
	t.Setenv("GITHUB_EVENT_NAME", "workflow_dispatch")

	for _, targetName := range sortedTargetNames(t, profiles) {
		target, ok := targetForLibraryDirectoryName(targetName)
		if !ok {
			t.Fatalf("real matrix target %s has no authoritative definition", targetName)
		}
		outputDirectory := getOutputDirectory(target)
		identity := fixtureNativeToolchain(targetName)
		raw, err := json.MarshalIndent(identity, "", "  ")
		if err != nil {
			t.Fatal(err)
		}
		toolchainPath := filepath.Join(directory, "naiveproxy", "src", filepath.FromSlash(outputDirectory), nativeToolchainFileName)
		writeTestFile(t, toolchainPath, string(raw))
		recordPath := nativeIdentityRecordPath(targetName)
		if err := writeNativeIdentityRecord(directory, target, recordPath, "", false); err != nil {
			t.Errorf("record generation failed for actual %s output %s: %v", targetName, outputDirectory, err)
			continue
		}
		record, err := readNativeIdentityRecord(filepath.Join(directory, filepath.FromSlash(recordPath)))
		if err != nil {
			t.Fatal(err)
		}
		if err := validateNativeIdentityRecord(record, targetName); err != nil {
			t.Errorf("generated record failed validation for %s: %v", targetName, err)
		}
		if record.Toolchain.OutputDirectory != outputDirectory {
			t.Errorf("generated record for %s carries output directory %q", targetName, record.Toolchain.OutputDirectory)
		}
	}
}

func TestUnknownNativeRecordTargetStillRejected(t *testing.T) {
	directory := setupPreviousRefRestoreFixture(t)
	record, err := readNativeIdentityRecord(filepath.Join(directory, filepath.FromSlash(nativeIdentityRecordPath("android_arm64"))))
	if err != nil {
		t.Fatal(err)
	}
	for _, target := range []string{"linux_amd64_unknown", "not_a_target", ""} {
		if _, ok := targetForLibraryDirectoryName(target); ok {
			t.Errorf("unknown target %q unexpectedly has an authoritative definition", target)
		}
		if _, ok := expectedOutputDirectoryForTarget(target); ok {
			t.Errorf("unknown target %q unexpectedly has an output directory", target)
		}
		unknownRecord := record
		unknownRecord.Target = target
		if err := validateNativeIdentityRecord(unknownRecord, target); err == nil {
			t.Errorf("record validation accepted unknown target %q", target)
		}
	}
}

func TestAuthoritativeTargetVariantsIncludeMainFullAndMusl(t *testing.T) {
	variants := identityTargetVariants()
	seen := make(map[string]bool, len(variants))
	for _, target := range variants {
		name := getLibraryDirectoryName(target)
		if seen[name] {
			t.Fatalf("duplicate target directory definition %s", name)
		}
		seen[name] = true
		output, ok := expectedOutputDirectoryForTarget(name)
		if !ok || output != getOutputDirectory(target) {
			t.Errorf("dynamic output lookup for %s = %q/%t, want %q", name, output, ok, getOutputDirectory(target))
		}
		host, ok := expectedBuildHostOSForTarget(name)
		if !ok || host == "" {
			t.Errorf("dynamic host lookup missing for %s", name)
		}
	}
	for _, required := range []string{
		"linux_amd64", "linux_386_musl", "linux_mips64le_musl", "darwin_amd64", "windows_arm64",
		"ios_arm64_simulator", "ios_amd64_simulator", "tvos_arm64", "tvos_arm64_simulator", "tvos_amd64_simulator",
	} {
		if !seen[required] {
			t.Errorf("authoritative target variants are missing %s", required)
		}
	}
}
