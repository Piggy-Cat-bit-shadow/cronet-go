package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestCandidateLifecycleHasNoDestructiveCleanup(t *testing.T) {
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".go") || strings.HasSuffix(entry.Name(), "_test.go") {
			continue
		}
		raw, err := os.ReadFile(entry.Name())
		if err != nil {
			t.Fatal(err)
		}
		source := string(raw)
		for _, forbidden := range []string{
			`"worktree", "remove"`,
			`"worktree", "prune"`,
			`"worktree", "add", "-f"`,
			`"worktree", "add", "--force"`,
		} {
			if strings.Contains(source, forbidden) {
				t.Errorf("%s contains forbidden destructive worktree operation %q", entry.Name(), forbidden)
			}
		}
		if entry.Name() == "cmd_publish.go" && strings.Contains(source, "os.RemoveAll") {
			t.Error("cmd_publish.go contains forbidden recursive candidate cleanup (os.RemoveAll)")
		}
	}
	if _, err := os.Stat("cmd_candidate_worktree.go"); !os.IsNotExist(err) {
		t.Fatalf("ownership/recovery helper must remain removed: stat error = %v", err)
	}
}

func TestCandidateMaterializationLeavesWorktreesForTempDisposal(t *testing.T) {
	directory := setupPreviousRefRestoreFixture(t)
	candidate := filepath.Join(t.TempDir(), "e07-candidate-left-for-runner-temp")
	got, cleanup, err := materializeValidatedGoOnlyCandidate(directory, "go", controlledPublishTargets, candidate)
	if err != nil {
		t.Fatal(err)
	}
	if got != candidate {
		t.Fatalf("candidate path = %q, want %q", got, candidate)
	}
	cleanup()
	if _, err := os.Stat(filepath.Join(candidate, ".git")); err != nil {
		t.Fatalf("returned cleanup must be a no-op, candidate worktree was removed: %v", err)
	}
	if inside := strings.TrimSpace(runCommandOutput(candidate, "git", "rev-parse", "--is-inside-work-tree")); inside != "true" {
		t.Fatalf("retained candidate is no longer a usable Git worktree: %q", inside)
	}

	failed := filepath.Join(t.TempDir(), "e07-candidate-failed-left-for-runner-temp")
	_, _, err = materializeValidatedGoOnlyCandidate(directory, "refs/does-not-exist", controlledPublishTargets, failed)
	if err == nil {
		t.Fatal("materialization with a nonexistent previous ref unexpectedly succeeded")
	}
	if _, statErr := os.Stat(filepath.Join(failed, ".git")); statErr != nil {
		t.Fatalf("failed candidate worktree was explicitly cleaned instead of left for temp disposal: %v", statErr)
	}
	if inside := strings.TrimSpace(runCommandOutput(failed, "git", "rev-parse", "--is-inside-work-tree")); inside != "true" {
		t.Fatalf("failed candidate is no longer a usable Git worktree: %q", inside)
	}
}
