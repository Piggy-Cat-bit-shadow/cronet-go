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
	if err := validateProducerEvidence(record, "darwin_arm64", fixtureProducerRunID, fixtureProducerRunID, evidence); err != nil {
		t.Fatalf("valid producer evidence rejected: %v", err)
	}
	badRun := evidence
	badRun.Run.RunAttempt++
	if err := validateProducerEvidence(record, "darwin_arm64", fixtureProducerRunID, fixtureProducerRunID, badRun); err == nil || !strings.Contains(err.Error(), "attempt") {
		t.Errorf("wrong run attempt not rejected: %v", err)
	}
	badCommit := evidence
	badCommit.Run.HeadSHA = strings.Repeat("ab", 20)
	if err := validateProducerEvidence(record, "darwin_arm64", fixtureProducerRunID, fixtureProducerRunID, badCommit); err == nil || !strings.Contains(err.Error(), "commit") {
		t.Errorf("wrong producer commit not rejected: %v", err)
	}
	badRepo := evidence
	badRepo.Run.Repository.FullName = "elsewhere/repo"
	if err := validateProducerEvidence(record, "darwin_arm64", fixtureProducerRunID, fixtureProducerRunID, badRepo); err == nil || !strings.Contains(err.Error(), "repository") {
		t.Errorf("wrong repository not rejected: %v", err)
	}
	badWorkflow := evidence
	badWorkflow.Run.Path = ".github/workflows/other.yml"
	if err := validateProducerEvidence(record, "darwin_arm64", fixtureProducerRunID, fixtureProducerRunID, badWorkflow); err == nil || !strings.Contains(err.Error(), "workflow") {
		t.Errorf("wrong workflow path not rejected: %v", err)
	}
	badEvent := evidence
	badEvent.Run.Event = "push"
	if err := validateProducerEvidence(record, "darwin_arm64", fixtureProducerRunID, fixtureProducerRunID, badEvent); err == nil || !strings.Contains(err.Error(), "event") {
		t.Errorf("wrong event not rejected: %v", err)
	}
	badBranch := evidence
	badBranch.Run.HeadBranch = "feature/wrong"
	if err := validateProducerEvidence(record, "darwin_arm64", fixtureProducerRunID, fixtureProducerRunID, badBranch); err == nil || !strings.Contains(err.Error(), "branch") {
		t.Errorf("wrong head branch not rejected: %v", err)
	}
	badWorkflowID := evidence
	badWorkflowID.Run.WorkflowID++
	if err := validateProducerEvidence(record, "darwin_arm64", fixtureProducerRunID, fixtureProducerRunID, badWorkflowID); err == nil || !strings.Contains(err.Error(), "workflow id") {
		t.Errorf("wrong workflow id not rejected: %v", err)
	}
	badWorkflowEvidence := evidence
	badWorkflowEvidence.Workflow.Path = ".github/workflows/other.yml"
	if err := validateProducerEvidence(record, "darwin_arm64", fixtureProducerRunID, fixtureProducerRunID, badWorkflowEvidence); err == nil || !strings.Contains(err.Error(), "workflow") {
		t.Errorf("wrong workflow evidence path not rejected: %v", err)
	}
	truncated := evidence
	truncated.Jobs.TotalCount++
	if err := validateProducerEvidence(record, "darwin_arm64", fixtureProducerRunID, fixtureProducerRunID, truncated); err == nil || !strings.Contains(err.Error(), "incomplete") {
		t.Errorf("truncated job page (total_count mismatch) not rejected: %v", err)
	}
	shortPage := evidence
	shortPage.Jobs.Jobs = nil
	for _, job := range evidence.Jobs.Jobs {
		if job.Name != expectedProducerJobNames["darwin_arm64"] {
			shortPage.Jobs.Jobs = append(shortPage.Jobs.Jobs, job)
		}
	}
	shortPage.Jobs.TotalCount = len(shortPage.Jobs.Jobs)
	if err := validateProducerEvidence(record, "darwin_arm64", fixtureProducerRunID, fixtureProducerRunID, shortPage); err == nil || !strings.Contains(err.Error(), "no completed successful producer job") {
		t.Errorf("truncated job page missing target job not rejected: %v", err)
	}
	duplicate := evidence
	duplicate.Jobs.Jobs = append([]githubJobEvidence(nil), evidence.Jobs.Jobs...)
	duplicate.Jobs.Jobs[1].ID = duplicate.Jobs.Jobs[0].ID
	if err := validateProducerEvidence(record, "darwin_arm64", fixtureProducerRunID, fixtureProducerRunID, duplicate); err == nil || !strings.Contains(err.Error(), "duplicate") {
		t.Errorf("duplicate job page not rejected: %v", err)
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
			if err := validateProducerEvidence(record, "darwin_arm64", fixtureProducerRunID, fixtureProducerRunID, bad); err == nil {
				t.Fatalf("invalid producer job conclusion was accepted")
			}
		})
	}
	missing := evidence
	missing.Jobs.Jobs = nil
	if err := validateProducerEvidence(record, "darwin_arm64", fixtureProducerRunID, fixtureProducerRunID, missing); err == nil || !strings.Contains(err.Error(), "jobs evidence is incomplete") {
		t.Errorf("missing target producer job not rejected: %v", err)
	}
}

func TestProducerEvidenceDistinguishesCurrentRunFromHistoricalSeed(t *testing.T) {
	directory := setupPreviousRefRestoreFixture(t)
	record, err := readNativeIdentityRecord(filepath.Join(directory, filepath.FromSlash(nativeIdentityRecordPath("windows_amd64"))))
	if err != nil {
		t.Fatal(err)
	}
	evidencePath := writeNativeProducerEvidenceForFixture(t, directory, fixtureProducerRunID, record.ProducerCommit, fixtureProducerRunAttempt)
	evidence, err := loadNativeProducerEvidence(evidencePath)
	if err != nil {
		t.Fatal(err)
	}
	if evidence.Run.Status != "in_progress" {
		t.Fatalf("fixture is not an in-progress current run: %+v", evidence.Run)
	}
	if err := validateProducerEvidence(record, "windows_amd64", fixtureProducerRunID, fixtureProducerRunID, evidence); err != nil {
		t.Fatalf("current in-progress producer must not require its own workflow to have completed: %v", err)
	}
	if err := validateProducerEvidence(record, "windows_amd64", fixtureProducerRunID, "999999", evidence); err == nil || !strings.Contains(err.Error(), "historical seed run") {
		t.Fatalf("historical in-progress seed was not rejected: %v", err)
	}
	completed := evidence
	completed.Run.Status = "completed"
	completed.Run.Conclusion = "success"
	if err := validateProducerEvidence(record, "windows_amd64", fixtureProducerRunID, "999999", completed); err != nil {
		t.Fatalf("completed successful historical seed rejected: %v", err)
	}
	failed := completed
	failed.Run.Conclusion = "failure"
	if err := validateProducerEvidence(record, "windows_amd64", fixtureProducerRunID, "999999", failed); err == nil || !strings.Contains(err.Error(), "completed/success") {
		t.Fatalf("failed historical seed was not rejected: %v", err)
	}
	if err := validateProducerEvidence(record, "windows_amd64", fixtureProducerRunID, "", evidence); err == nil || !strings.Contains(err.Error(), "GITHUB_RUN_ID") {
		t.Fatalf("missing trusted current run id was not rejected: %v", err)
	}
}

func TestProducerEvidenceFileIsRequiredAndCannotBeSelfAsserted(t *testing.T) {
	directory := setupPreviousRefRestoreFixture(t)
	record, err := readNativeIdentityRecord(filepath.Join(directory, filepath.FromSlash(nativeIdentityRecordPath("ios_arm64"))))
	if err != nil {
		t.Fatal(err)
	}
	evidencePath := writeNativeProducerEvidenceForFixture(t, directory, fixtureProducerRunID, record.ProducerCommit, fixtureProducerRunAttempt)
	if err := validateNativeIdentityEvidence(directory, fixtureProducerRunID, fixtureProducerRunID, evidencePath); err != nil {
		t.Fatalf("valid evidence rejected: %v", err)
	}
	if err := validateNativeIdentityEvidence(directory, fixtureProducerRunID, fixtureProducerRunID, ""); err == nil || !strings.Contains(err.Error(), "externally fetched") {
		t.Errorf("missing external evidence was not rejected: %v", err)
	}
	if err := validateNativeIdentityEvidence(directory, fixtureProducerRunID, fixtureProducerRunID, filepath.Join(t.TempDir(), "absent.json")); err == nil || !strings.Contains(err.Error(), "read selected") {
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
	if err := validateNativeIdentityEvidence(directory, fixtureProducerRunID, fixtureProducerRunID, evidencePath); err == nil || !strings.Contains(err.Error(), "attempt") {
		t.Errorf("self-consistent record with mismatching API attempt was not rejected: %v", err)
	}
	if _, err := os.Stat(evidencePath); err != nil {
		t.Fatal(err)
	}
}
