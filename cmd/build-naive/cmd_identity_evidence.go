package main

import (
	"encoding/json"
	"fmt"
	"os"
	"strconv"
	"strings"
)

type githubRunEvidence struct {
	ID         int64  `json:"id"`
	RunAttempt int    `json:"run_attempt"`
	HeadSHA    string `json:"head_sha"`
	Path       string `json:"path"`
	HeadBranch string `json:"head_branch"`
	Event      string `json:"event"`
	WorkflowID int64  `json:"workflow_id"`
	Status     string `json:"status"`
	Conclusion string `json:"conclusion"`
	Repository struct {
		FullName string `json:"full_name"`
	} `json:"repository"`
}

type githubWorkflowEvidence struct {
	ID    int64  `json:"id"`
	Path  string `json:"path"`
	Name  string `json:"name"`
	State string `json:"state"`
}

type githubStepEvidence struct {
	Name       string `json:"name"`
	Status     string `json:"status"`
	Conclusion string `json:"conclusion"`
}

type githubJobEvidence struct {
	ID         int64                `json:"id"`
	RunID      int64                `json:"run_id"`
	RunAttempt int                  `json:"run_attempt"`
	HeadSHA    string               `json:"head_sha"`
	Name       string               `json:"name"`
	Status     string               `json:"status"`
	Conclusion string               `json:"conclusion"`
	Steps      []githubStepEvidence `json:"steps"`
}

type githubJobsEvidence struct {
	TotalCount int                 `json:"total_count"`
	Jobs       []githubJobEvidence `json:"jobs"`
}

type nativeProducerEvidence struct {
	Run      githubRunEvidence      `json:"run"`
	Workflow githubWorkflowEvidence `json:"workflow"`
	Jobs     githubJobsEvidence     `json:"jobs"`
}

func loadNativeProducerEvidence(path string) (nativeProducerEvidence, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nativeProducerEvidence{}, fmt.Errorf("read selected producer run/job evidence: %w", err)
	}
	var evidence nativeProducerEvidence
	if err := json.Unmarshal(raw, &evidence); err != nil {
		return nativeProducerEvidence{}, fmt.Errorf("decode selected producer run/job evidence: %w", err)
	}
	return evidence, nil
}

func workflowPathFromRef(repository, workflowRef string) string {
	value := workflowRef
	if repository != "" {
		value = strings.TrimPrefix(value, repository+"/")
	}
	if at := strings.LastIndex(value, "@"); at >= 0 {
		value = value[:at]
	}
	return value
}

var expectedProducerJobNames = map[string]string{
	"android_arm64": "android (arm64,",
	"android_amd64": "android (amd64,",
	"windows_amd64": "windows (amd64)",
	"darwin_arm64":  "darwin (darwin/arm64, darwin-arm64)",
	"ios_arm64":     "darwin (ios/arm64, ios-arm64)",
}

var expectedProducerJobIDs = map[string]string{
	"android_arm64": "android",
	"android_amd64": "android",
	"windows_amd64": "windows",
	"darwin_arm64":  "darwin",
	"ios_arm64":     "darwin",
}

// validateProducerEvidenceShape checks invariants that apply to the complete
// read-only API snapshot before any target-specific record is accepted.
func validateProducerEvidenceShape(evidence nativeProducerEvidence) error {
	run := evidence.Run
	if run.ID <= 0 || run.RunAttempt <= 0 || run.WorkflowID <= 0 || !hex40(run.HeadSHA) {
		return fmt.Errorf("producer run evidence has incomplete id/attempt/commit/workflow identity")
	}
	if run.Status == "" || run.Path == "" || run.HeadBranch == "" || run.Event == "" || run.Repository.FullName == "" {
		return fmt.Errorf("producer run evidence has incomplete status/path/branch/event/repository")
	}
	if run.Status == "completed" && run.Conclusion == "" {
		return fmt.Errorf("completed producer run evidence has no conclusion")
	}
	if evidence.Workflow.ID <= 0 || evidence.Workflow.ID != run.WorkflowID {
		return fmt.Errorf("producer workflow id %d does not match run workflow id %d", evidence.Workflow.ID, run.WorkflowID)
	}
	if evidence.Workflow.Path != run.Path || evidence.Workflow.State != "active" {
		return fmt.Errorf("producer workflow evidence path/state (%q/%q) does not match active run path %q", evidence.Workflow.Path, evidence.Workflow.State, run.Path)
	}
	if evidence.Jobs.TotalCount <= 0 || evidence.Jobs.TotalCount != len(evidence.Jobs.Jobs) {
		return fmt.Errorf("producer jobs evidence is incomplete: total_count=%d returned=%d", evidence.Jobs.TotalCount, len(evidence.Jobs.Jobs))
	}
	seenIDs := make(map[int64]bool, len(evidence.Jobs.Jobs))
	for _, job := range evidence.Jobs.Jobs {
		if job.ID <= 0 || job.RunID != run.ID || job.RunAttempt != run.RunAttempt || job.HeadSHA != run.HeadSHA || job.Name == "" || job.Status == "" {
			return fmt.Errorf("producer job evidence %d is not a complete job from run %d attempt %d commit %s", job.ID, run.ID, run.RunAttempt, run.HeadSHA)
		}
		if seenIDs[job.ID] {
			return fmt.Errorf("producer jobs evidence contains duplicate job id %d", job.ID)
		}
		seenIDs[job.ID] = true
	}
	return nil
}

func validateRunCompletionForEvidence(run githubRunEvidence, expectedRunID, currentRunID string) error {
	if strings.TrimSpace(currentRunID) == "" {
		return fmt.Errorf("producer evidence has no trusted current GITHUB_RUN_ID")
	}
	if strconv.FormatInt(run.ID, 10) != expectedRunID {
		return fmt.Errorf("producer run evidence id %d does not match selected run %s", run.ID, expectedRunID)
	}
	if expectedRunID != currentRunID {
		// External historical seed: only a fully successful run is reusable.
		if run.Status != "completed" || run.Conclusion != "success" {
			return fmt.Errorf("historical seed run %s must be completed/success, got status=%q conclusion=%q", expectedRunID, run.Status, run.Conclusion)
		}
		return nil
	}
	// The artifact producer is a job in the still-running current workflow. It
	// cannot require its own run to have completed (that would be a cycle).
	if run.Status == "in_progress" {
		return nil
	}
	if run.Status == "completed" && run.Conclusion == "success" {
		return nil
	}
	return fmt.Errorf("current producer run %s is neither in_progress nor completed/success (status=%q conclusion=%q)", expectedRunID, run.Status, run.Conclusion)
}

func successfulProducerJob(evidence nativeProducerEvidence, target string) (githubJobEvidence, error) {
	wantedPrefix := expectedProducerJobNames[target]
	for _, job := range evidence.Jobs.Jobs {
		if !strings.HasPrefix(job.Name, wantedPrefix) {
			continue
		}
		if job.Status == "completed" && job.Conclusion == "success" &&
			job.HeadSHA == evidence.Run.HeadSHA && job.RunAttempt == evidence.Run.RunAttempt && job.RunID == evidence.Run.ID {
			return job, nil
		}
		return githubJobEvidence{}, fmt.Errorf("target %s producer job %q is not a successful completed attempt-%d job (status=%s conclusion=%s)", target, job.Name, evidence.Run.RunAttempt, job.Status, job.Conclusion)
	}
	return githubJobEvidence{}, fmt.Errorf("selected run %d attempt %d has no completed successful producer job for %s (%q)", evidence.Run.ID, evidence.Run.RunAttempt, target, wantedPrefix)
}

func jobHasSuccessfulBuildStep(job githubJobEvidence) bool {
	for _, step := range job.Steps {
		if step.Name == "Build" && step.Status == "completed" && step.Conclusion == "success" {
			return true
		}
	}
	return false
}

// validateProducerEvidence joins the artifact-embedded record to run metadata
// independently fetched from GitHub Actions. Run ID, attempt, producer commit,
// repository, workflow path and the target's completed successful job must all
// agree. The evidence file is supplied by the caller from the GitHub API; the
// artifact's own claims are never sufficient.
func validateProducerEvidence(record nativeIdentityRecord, target, expectedRunID, currentRunID string, evidence nativeProducerEvidence) error {
	run := evidence.Run
	if err := validateProducerEvidenceShape(evidence); err != nil {
		return err
	}
	if err := validateRunCompletionForEvidence(run, expectedRunID, currentRunID); err != nil {
		return err
	}
	if run.RunAttempt <= 0 || record.ProducerRunAttempt != run.RunAttempt {
		return fmt.Errorf("target %s producer attempt %d does not match run %d attempt %d", target, record.ProducerRunAttempt, run.ID, run.RunAttempt)
	}
	if !hex40(run.HeadSHA) || record.ProducerCommit != run.HeadSHA {
		return fmt.Errorf("target %s producer commit %q does not match selected run head %q", target, record.ProducerCommit, run.HeadSHA)
	}
	if run.Repository.FullName == "" || record.ProducerRepository != run.Repository.FullName {
		return fmt.Errorf("target %s producer repository %q does not match run repository %q", target, record.ProducerRepository, run.Repository.FullName)
	}
	if run.Path == "" || record.ProducerWorkflowPath != workflowPathFromRef(run.Repository.FullName, record.ProducerWorkflowRef) || record.ProducerWorkflowPath != run.Path {
		return fmt.Errorf("target %s producer workflow %q does not match run workflow %q", target, record.ProducerWorkflowPath, run.Path)
	}
	if run.Event == "" || record.ProducerEvent != run.Event {
		return fmt.Errorf("target %s producer event %q does not match run event %q", target, record.ProducerEvent, run.Event)
	}
	if run.HeadBranch == "" || record.ProducerHeadBranch != run.HeadBranch {
		return fmt.Errorf("target %s producer head branch %q does not match run branch %q", target, record.ProducerHeadBranch, run.HeadBranch)
	}
	if evidence.Workflow.ID != run.WorkflowID || evidence.Workflow.Path != run.Path {
		return fmt.Errorf("target %s producer workflow identity is incomplete", target)
	}
	if record.ProducerJob != expectedProducerJobIDs[target] {
		return fmt.Errorf("target %s producer job %q does not match expected %q", target, record.ProducerJob, expectedProducerJobIDs[target])
	}
	_, err := successfulProducerJob(evidence, target)
	return err
}

func hex40(value string) bool {
	if len(value) != 40 {
		return false
	}
	_, err := strconv.ParseUint(value[:16], 16, 64)
	if err != nil {
		return false
	}
	_, err = strconv.ParseUint(value[16:32], 16, 64)
	if err != nil {
		return false
	}
	_, err = strconv.ParseUint(value[32:], 16, 64)
	return err == nil
}
