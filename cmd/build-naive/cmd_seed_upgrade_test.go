package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func makeIdentitylessLegacyGoRef(t *testing.T, directory string) string {
	t.Helper()
	worktree := filepath.Join(t.TempDir(), "legacy-go")
	if err := runTestCommand(directory, "git", "worktree", "add", "--detach", worktree, "go"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = runTestCommand(directory, "git", "worktree", "remove", "--force", worktree) })
	for _, target := range controlledPublishTargets {
		path := filepath.Join(worktree, filepath.FromSlash(nativeIdentityRecordPath(target)))
		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
	}
	if err := runTestCommand(worktree, "git", "add", "-f", "-A"); err != nil {
		t.Fatal(err)
	}
	if err := runTestCommand(worktree, "git", "commit", "-m", "legacy go without identity records"); err != nil {
		t.Fatal(err)
	}
	return strings.TrimSpace(runCommandOutput(worktree, "git", "rev-parse", "HEAD"))
}

func setupSeedUpgradeFixture(t *testing.T) (directory, legacyRef, evidencePath string) {
	t.Helper()
	directory = setupPreviousRefRestoreFixture(t)
	head := strings.TrimSpace(runCommandOutput(directory, "git", "rev-parse", "HEAD"))
	evidencePath = writeNativeProducerEvidenceForFixture(t, directory, fixtureProducerRunID, head, fixtureProducerRunAttempt)
	writeNativeIdentityRecordsForFixture(t, directory, func(_ string, record *nativeIdentityRecord) {
		record.SeedUpgrade = true
	})
	legacyRef = makeIdentitylessLegacyGoRef(t, directory)
	return directory, legacyRef, evidencePath
}

func TestLegacySeedUpgradeAcceptsOnlyFreshRealIdentitylessSameBytes(t *testing.T) {
	directory, legacyRef, evidencePath := setupSeedUpgradeFixture(t)
	if err := validateLegacySeedUpgradeEvidence(directory, legacyRef, evidencePath, fixtureProducerRunID, fixtureProducerRunID); err != nil {
		t.Fatalf("valid fresh same-byte legacy upgrade rejected: %v", err)
	}
	// The ordinary native refresh rule remains intact for the same byte shape.
	if err := validateNativeRefreshEvidence(directory, legacyRef); err == nil || !strings.Contains(err.Error(), "metadata-only") {
		t.Fatalf("normal no-flag native refresh rule was relaxed: %v", err)
	}

	t.Run("one payload differs", func(t *testing.T) {
		directory, legacyRef, evidencePath := setupSeedUpgradeFixture(t)
		writeTestFile(t, filepath.Join(directory, "lib", "android_arm64", "libcronet.a"), "fresh but different bytes")
		if err := validateLegacySeedUpgradeEvidence(directory, legacyRef, evidencePath, fixtureProducerRunID, fixtureProducerRunID); err == nil || !strings.Contains(err.Error(), "byte-identical") {
			t.Fatalf("changed payload was accepted by identity-only upgrade: %v", err)
		}
	})
	t.Run("previous generation already has identity", func(t *testing.T) {
		directory, _, evidencePath := setupSeedUpgradeFixture(t)
		if err := validateLegacySeedUpgradeEvidence(directory, "go", evidencePath, fixtureProducerRunID, fixtureProducerRunID); err == nil || !strings.Contains(err.Error(), "already has") {
			t.Fatalf("repeat upgrade or already-identified prior generation was accepted: %v", err)
		}
	})
	t.Run("record was not produced by seed-upgrade dispatch", func(t *testing.T) {
		directory, legacyRef, evidencePath := setupSeedUpgradeFixture(t)
		writeNativeIdentityRecordsForFixture(t, directory, func(target string, record *nativeIdentityRecord) {
			record.SeedUpgrade = target != "windows_amd64"
		})
		if err := validateLegacySeedUpgradeEvidence(directory, legacyRef, evidencePath, fixtureProducerRunID, fixtureProducerRunID); err == nil || !strings.Contains(err.Error(), "explicit seed-upgrade") {
			t.Fatalf("ordinary/cached producer record was accepted for migration: %v", err)
		}
	})
	t.Run("build step did not actually complete", func(t *testing.T) {
		directory, legacyRef, evidencePath := setupSeedUpgradeFixture(t)
		evidence, err := loadNativeProducerEvidence(evidencePath)
		if err != nil {
			t.Fatal(err)
		}
		for index := range evidence.Jobs.Jobs {
			if evidence.Jobs.Jobs[index].Name == expectedProducerJobNames["android_arm64"] {
				evidence.Jobs.Jobs[index].Steps[0].Conclusion = "skipped"
			}
		}
		raw, err := json.Marshal(evidence)
		if err != nil {
			t.Fatal(err)
		}
		writeTestFile(t, evidencePath, string(raw))
		if err := validateLegacySeedUpgradeEvidence(directory, legacyRef, evidencePath, fixtureProducerRunID, fixtureProducerRunID); err == nil || !strings.Contains(err.Error(), "actual Build step") {
			t.Fatalf("cache-only/skipped Build evidence was accepted for migration: %v", err)
		}
	})
	t.Run("historical reuse run cannot seed upgrade", func(t *testing.T) {
		directory, legacyRef, evidencePath := setupSeedUpgradeFixture(t)
		if err := validateLegacySeedUpgradeEvidence(directory, legacyRef, evidencePath, fixtureProducerRunID, "999999"); err == nil || !strings.Contains(err.Error(), "current run") {
			t.Fatalf("historical/reused artifacts were accepted for seed-upgrade: %v", err)
		}
	})
	t.Run("forged wrong attempt cannot seed upgrade", func(t *testing.T) {
		directory, legacyRef, evidencePath := setupSeedUpgradeFixture(t)
		evidence, err := loadNativeProducerEvidence(evidencePath)
		if err != nil {
			t.Fatal(err)
		}
		evidence.Run.RunAttempt = fixtureProducerRunAttempt + 1
		raw, err := json.Marshal(evidence)
		if err != nil {
			t.Fatal(err)
		}
		writeTestFile(t, evidencePath, string(raw))
		if err := validateLegacySeedUpgradeEvidence(directory, legacyRef, evidencePath, fixtureProducerRunID, fixtureProducerRunID); err == nil || !strings.Contains(err.Error(), "attempt") {
			t.Fatalf("wrong-attempt evidence was accepted for migration: %v", err)
		}
	})
}
