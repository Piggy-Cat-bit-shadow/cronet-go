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
	Repository struct {
		FullName string `json:"full_name"`
	} `json:"repository"`
}

type githubJobEvidence struct {
	ID         int64  `json:"id"`
	RunID      int64  `json:"run_id"`
	RunAttempt int    `json:"run_attempt"`
	HeadSHA    string `json:"head_sha"`
	Name       string `json:"name"`
	Status     string `json:"status"`
	Conclusion string `json:"conclusion"`
}

type githubJobsEvidence struct {
	TotalCount int                 `json:"total_count"`
	Jobs       []githubJobEvidence `json:"jobs"`
}

type nativeProducerEvidence struct {
	Run  githubRunEvidence  `json:"run"`
	Jobs githubJobsEvidence `json:"jobs"`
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

// validateProducerEvidence joins the artifact-embedded record to run metadata
// independently fetched from GitHub Actions. Run ID, attempt, producer commit,
// repository, workflow path and the target's completed successful job must all
// agree. The evidence file is supplied by the caller from the GitHub API; the
// artifact's own claims are never sufficient.
func validateProducerEvidence(record nativeIdentityRecord, target, expectedRunID string, evidence nativeProducerEvidence) error {
	run := evidence.Run
	if run.ID <= 0 || strconv.FormatInt(run.ID, 10) != expectedRunID {
		return fmt.Errorf("producer run evidence id %d does not match selected run %s", run.ID, expectedRunID)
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
	if record.ProducerJob != expectedProducerJobIDs[target] {
		return fmt.Errorf("target %s producer job %q does not match expected %q", target, record.ProducerJob, expectedProducerJobIDs[target])
	}
	wantedPrefix := expectedProducerJobNames[target]
	for _, job := range evidence.Jobs.Jobs {
		if !strings.HasPrefix(job.Name, wantedPrefix) {
			continue
		}
		if job.HeadSHA == run.HeadSHA && job.RunAttempt == run.RunAttempt && job.RunID == run.ID &&
			job.Status == "completed" && job.Conclusion == "success" {
			return nil
		}
		return fmt.Errorf("target %s producer job %q is not a successful completed attempt-%d job for %s (status=%s conclusion=%s)", target, job.Name, run.RunAttempt, run.HeadSHA, job.Status, job.Conclusion)
	}
	return fmt.Errorf("selected run %s attempt %d has no completed successful producer job for %s (%q)", expectedRunID, run.RunAttempt, target, wantedPrefix)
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
