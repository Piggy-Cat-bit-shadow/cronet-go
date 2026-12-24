package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestCandidateWorktreeRecoversOwnedStaleRegistrationAndLeavesOthersUntouched(t *testing.T) {
	directory := setupPreviousRefRestoreFixture(t)
	commitGoOnlyTestChange(t, directory, "naive_conn.go", "candidate worktree retry regression\n")
	head := strings.TrimSpace(runCommandOutput(directory, "git", "rev-parse", "HEAD"))
	root := t.TempDir()
	candidate := filepath.Join(root, "e07-candidate-51564487402-1")
	if err := addOwnedCandidateWorktree(directory, candidate); err != nil {
		t.Fatal(err)
	}
	other := filepath.Join(root, "another-users-stale-worktree")
	if err := runTestCommand(directory, "git", "worktree", "add", "--detach", other, "go"); err != nil {
		t.Fatal(err)
	}
	// Simulate the runner deleting its temp directory without telling Git. One
	// missing registration is ours (marked); the other belongs to another use.
	if err := os.RemoveAll(candidate); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(other); err != nil {
		t.Fatal(err)
	}
	before, err := listGitWorktreeRegistrations(directory)
	if err != nil {
		t.Fatal(err)
	}
	if findCandidateWorktreeRegistration(before, candidate) == nil || findCandidateWorktreeRegistration(before, other) == nil {
		t.Fatalf("fixture did not register both missing worktrees:\n%s", runCommandOutput(directory, "git", "worktree", "list", "--porcelain"))
	}

	got, cleanup, err := materializeValidatedGoOnlyCandidate(directory, "go", controlledPublishTargets, candidate)
	if err != nil {
		t.Fatalf("owned stale candidate worktree was not recoverable: %v", err)
	}
	defer cleanup()
	defer func() {
		if err := removeCandidateWorktree(directory, got); err != nil {
			t.Errorf("remove recovered candidate: %v", err)
		}
	}()
	if got != candidate {
		t.Fatalf("recovered candidate path = %q, want %q", got, candidate)
	}
	if gotHead := strings.TrimSpace(runCommandOutput(candidate, "git", "rev-parse", "HEAD")); gotHead != head {
		t.Fatalf("recovered candidate HEAD = %q, want %q", gotHead, head)
	}
	after, err := listGitWorktreeRegistrations(directory)
	if err != nil {
		t.Fatal(err)
	}
	if findCandidateWorktreeRegistration(after, candidate) == nil {
		t.Fatal("owned candidate was not re-registered after stale recovery")
	}
	if findCandidateWorktreeRegistration(after, other) == nil {
		t.Fatal("recovery pruned an unrelated missing worktree registration")
	}

	// A fresh materialization of the same commit/candidate must produce the same
	// staged tree OID and candidate identity. Reusing a path only changes the
	// worktree location, never the content bound by link reports.
	fresh := filepath.Join(root, "fresh-candidate")
	freshGot, freshCleanup, err := materializeValidatedGoOnlyCandidate(directory, "go", controlledPublishTargets, fresh)
	if err != nil {
		t.Fatal(err)
	}
	defer freshCleanup()
	defer func() {
		if err := removeCandidateWorktree(directory, freshGot); err != nil {
			t.Errorf("remove fresh candidate: %v", err)
		}
	}()
	recoveredTree := strings.TrimSpace(runCommandOutput(candidate, "git", "write-tree"))
	freshTree := strings.TrimSpace(runCommandOutput(fresh, "git", "write-tree"))
	if recoveredTree != freshTree {
		t.Fatalf("recovered candidate tree OID = %q, fresh tree OID = %q", recoveredTree, freshTree)
	}
}

func TestCandidateWorktreeRefusesUnownedStaleRegistrationWithoutRemovingIt(t *testing.T) {
	directory := setupPreviousRefRestoreFixture(t)
	head := strings.TrimSpace(runCommandOutput(directory, "git", "rev-parse", "HEAD"))
	candidate := filepath.Join(t.TempDir(), "e07-candidate-legacy-unowned")
	if err := runTestCommand(directory, "git", "worktree", "add", "--detach", candidate, "HEAD"); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(candidate); err != nil {
		t.Fatal(err)
	}

	_, _, err := materializeValidatedGoOnlyCandidate(directory, "go", controlledPublishTargets, candidate)
	if err == nil {
		t.Fatal("unowned missing worktree registration was unexpectedly accepted")
	}
	for _, want := range []string{"missing but already registered worktree", "without the matching cronet-go ownership marker", "refusing"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("unowned stale registration error %q lacks %q", err, want)
		}
	}
	after, listErr := listGitWorktreeRegistrations(directory)
	if listErr != nil {
		t.Fatal(listErr)
	}
	registration := findCandidateWorktreeRegistration(after, candidate)
	if registration == nil {
		t.Fatal("unowned stale registration was removed or overwritten")
	}
	if registration.Head != head {
		t.Fatalf("unowned registration HEAD changed to %q, want %q", registration.Head, head)
	}
	if _, statErr := os.Lstat(candidate); !os.IsNotExist(statErr) {
		t.Fatalf("unowned stale candidate path was unexpectedly created or left present: %v", statErr)
	}
}

func TestExplicitCandidateValidationFailureCleansItsOwnedWorktree(t *testing.T) {
	directory := setupPreviousRefRestoreFixture(t)
	candidate := filepath.Join(t.TempDir(), "e07-candidate-validation-failure")
	_, _, err := materializeValidatedGoOnlyCandidate(directory, "refs/does-not-exist", controlledPublishTargets, candidate)
	if err == nil {
		t.Fatal("materialization with a nonexistent previous ref unexpectedly succeeded")
	}
	if _, statErr := os.Lstat(candidate); !os.IsNotExist(statErr) {
		t.Fatalf("failed explicit candidate materialization left its directory behind: %v", statErr)
	}
	after, listErr := listGitWorktreeRegistrations(directory)
	if listErr != nil {
		t.Fatal(listErr)
	}
	if findCandidateWorktreeRegistration(after, candidate) != nil {
		t.Fatal("failed explicit candidate materialization left its Git worktree registration behind")
	}
}

func TestOwnedCandidateCreationRefusesExistingDirectoryWithoutOverwritingIt(t *testing.T) {
	directory := setupPreviousRefRestoreFixture(t)
	candidate := filepath.Join(t.TempDir(), "occupied-candidate")
	if err := os.Mkdir(candidate, 0o755); err != nil {
		t.Fatal(err)
	}
	sentinel := filepath.Join(candidate, "keep-me.txt")
	writeTestFile(t, sentinel, "unrelated existing directory\n")
	err := addOwnedCandidateWorktree(directory, candidate)
	if err == nil || !strings.Contains(err.Error(), "already exists") {
		t.Fatalf("existing candidate directory error = %v, want already exists", err)
	}
	raw, readErr := os.ReadFile(sentinel)
	if readErr != nil || string(raw) != "unrelated existing directory\n" {
		t.Fatalf("existing directory was modified: %q, %v", raw, readErr)
	}
	after, listErr := listGitWorktreeRegistrations(directory)
	if listErr != nil {
		t.Fatal(listErr)
	}
	if findCandidateWorktreeRegistration(after, candidate) != nil {
		t.Fatal("existing ordinary directory was registered as a worktree")
	}
}
