package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestProducerEvidenceBindsRunAttemptCommitAndSuccessfulTargetJob(t *testing.T) {
	directory := setupPreviousRefRestoreFixture(t)
	record, err := readNativeIdentityRecord(filepath.Join(directory, filepath.FromSlash(nativeIdentityRecordPath("darwin_arm64"))))
	if err != nil {
		t.Fatal(err)
	}
	evidencePath := writeNativeProducerEvidenceForFixture(t, directory, fixtureProducerRunID, record.ProducerCommit, fixtureProducerRunAttempt)
	evidence, err := loadNativeProducerEvidence(evidencePath)
	if err != nil {
		t.Fatal(err)
	}
	if err := validateProducerEvidence(record, "darwin_arm64", fixtureProducerRunID, evidence); err != nil {
		t.Fatalf("valid producer evidence rejected: %v", err)
	}
	badRun := evidence
	badRun.Run.RunAttempt++
	if err := validateProducerEvidence(record, "darwin_arm64", fixtureProducerRunID, badRun); err == nil || !strings.Contains(err.Error(), "attempt") {
		t.Errorf("wrong run attempt not rejected: %v", err)
	}
	badCommit := evidence
	badCommit.Run.HeadSHA = strings.Repeat("ab", 20)
	if err := validateProducerEvidence(record, "darwin_arm64", fixtureProducerRunID, badCommit); err == nil || !strings.Contains(err.Error(), "commit") {
		t.Errorf("wrong producer commit not rejected: %v", err)
	}
	badRepo := evidence
	badRepo.Run.Repository.FullName = "elsewhere/repo"
	if err := validateProducerEvidence(record, "darwin_arm64", fixtureProducerRunID, badRepo); err == nil || !strings.Contains(err.Error(), "repository") {
		t.Errorf("wrong repository not rejected: %v", err)
	}
	badWorkflow := evidence
	badWorkflow.Run.Path = ".github/workflows/other.yml"
	if err := validateProducerEvidence(record, "darwin_arm64", fixtureProducerRunID, badWorkflow); err == nil || !strings.Contains(err.Error(), "workflow") {
		t.Errorf("wrong workflow path not rejected: %v", err)
	}
	badEvent := evidence
	badEvent.Run.Event = "push"
	if err := validateProducerEvidence(record, "darwin_arm64", fixtureProducerRunID, badEvent); err == nil || !strings.Contains(err.Error(), "event") {
		t.Errorf("wrong event not rejected: %v", err)
	}

	for _, tc := range []struct {
		name   string
		mutate func(*githubJobEvidence)
	}{
		{name: "failed target job", mutate: func(job *githubJobEvidence) { job.Conclusion = "failure" }},
		{name: "incomplete target job", mutate: func(job *githubJobEvidence) { job.Status = "in_progress" }},
		{name: "job from another attempt", mutate: func(job *githubJobEvidence) { job.RunAttempt++ }},
		{name: "job from another commit", mutate: func(job *githubJobEvidence) { job.HeadSHA = strings.Repeat("cd", 20) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bad := evidence
			bad.Jobs.Jobs = append([]githubJobEvidence(nil), evidence.Jobs.Jobs...)
			for index := range bad.Jobs.Jobs {
				if bad.Jobs.Jobs[index].Name == expectedProducerJobNames["darwin_arm64"] {
					tc.mutate(&bad.Jobs.Jobs[index])
				}
			}
			if err := validateProducerEvidence(record, "darwin_arm64", fixtureProducerRunID, bad); err == nil {
				t.Fatalf("invalid producer job conclusion was accepted")
			}
		})
	}
	missing := evidence
	missing.Jobs.Jobs = nil
	if err := validateProducerEvidence(record, "darwin_arm64", fixtureProducerRunID, missing); err == nil || !strings.Contains(err.Error(), "no completed successful producer job") {
		t.Errorf("missing target producer job not rejected: %v", err)
	}
}

func TestProducerEvidenceFileIsRequiredAndCannotBeSelfAsserted(t *testing.T) {
	directory := setupPreviousRefRestoreFixture(t)
	record, err := readNativeIdentityRecord(filepath.Join(directory, filepath.FromSlash(nativeIdentityRecordPath("ios_arm64"))))
	if err != nil {
		t.Fatal(err)
	}
	evidencePath := writeNativeProducerEvidenceForFixture(t, directory, fixtureProducerRunID, record.ProducerCommit, fixtureProducerRunAttempt)
	if err := validateNativeIdentityEvidence(directory, fixtureProducerRunID, evidencePath); err != nil {
		t.Fatalf("valid evidence rejected: %v", err)
	}
	if err := validateNativeIdentityEvidence(directory, fixtureProducerRunID, ""); err == nil || !strings.Contains(err.Error(), "externally fetched") {
		t.Errorf("missing external evidence was not rejected: %v", err)
	}
	if err := validateNativeIdentityEvidence(directory, fixtureProducerRunID, filepath.Join(t.TempDir(), "absent.json")); err == nil || !strings.Contains(err.Error(), "read selected") {
		t.Errorf("missing evidence file was not rejected: %v", err)
	}

	evidence, err := loadNativeProducerEvidence(evidencePath)
	if err != nil {
		t.Fatal(err)
	}
	evidence.Run.RunAttempt = 2
	raw, err := json.Marshal(evidence)
	if err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, evidencePath, string(raw))
	if err := validateNativeIdentityEvidence(directory, fixtureProducerRunID, evidencePath); err == nil || !strings.Contains(err.Error(), "attempt") {
		t.Errorf("self-consistent record with mismatching API attempt was not rejected: %v", err)
	}
	if _, err := os.Stat(evidencePath); err != nil {
		t.Fatal(err)
	}
}
