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

func TestCandidateWorktreeRemovalRefusesLockedWorktreeAndPreservesFiles(t *testing.T) {
	directory := setupPreviousRefRestoreFixture(t)
	candidate := filepath.Join(t.TempDir(), "e07-candidate-locked")
	if err := addOwnedCandidateWorktree(directory, candidate); err != nil {
		t.Fatal(err)
	}
	sentinel := filepath.Join(candidate, "locked-must-survive.txt")
	writeTestFile(t, sentinel, "uncommitted locked worktree data\n")
	if err := runTestCommand(directory, "git", "worktree", "lock", "--reason", "held by another owner", candidate); err != nil {
		t.Fatal(err)
	}

	// Exercise the low-level Git refusal too: even if Git itself returns 128,
	// removal must fail without any recursive os.RemoveAll fallback.
	if err := gitRemoveCandidateWorktree(directory, candidate); err == nil || !strings.Contains(err.Error(), "Git refused candidate worktree removal") {
		t.Fatalf("Git refusal was not preserved as an error: %v", err)
	}
	if raw, err := os.ReadFile(sentinel); err != nil || string(raw) != "uncommitted locked worktree data\n" {
		t.Fatalf("Git refusal deleted or changed locked worktree data: %q, %v", raw, err)
	}
	if err := removeCandidateWorktree(directory, candidate); err == nil || !strings.Contains(err.Error(), "locked=true") {
		t.Fatalf("ownership-checked cleanup did not refuse locked registration: %v", err)
	}
	if raw, err := os.ReadFile(sentinel); err != nil || string(raw) != "uncommitted locked worktree data\n" {
		t.Fatalf("ownership refusal deleted or changed locked worktree data: %q, %v", raw, err)
	}
	after, err := listGitWorktreeRegistrations(directory)
	if err != nil {
		t.Fatal(err)
	}
	if registration := findCandidateWorktreeRegistration(after, candidate); registration == nil || !registration.Locked {
		t.Fatalf("locked registration was not preserved: %+v", registration)
	}

	// Cleanup is allowed again only after the external lock is explicitly lifted.
	if err := runTestCommand(directory, "git", "worktree", "unlock", candidate); err != nil {
		t.Fatal(err)
	}
	if err := removeCandidateWorktree(directory, candidate); err != nil {
		t.Fatalf("owned unlocked candidate was not removable after the lock was lifted: %v", err)
	}
}

func TestCandidateWorktreeCleanupRefusesReoccupiedOrdinaryDirectory(t *testing.T) {
	directory := setupPreviousRefRestoreFixture(t)
	candidate := filepath.Join(t.TempDir(), "e07-candidate-reoccupied")
	if err := addOwnedCandidateWorktree(directory, candidate); err != nil {
		t.Fatal(err)
	}
	// Remove the registration while dropping the original directory, then let
	// unrelated ordinary data occupy the same unique path before cleanup runs.
	if err := os.RemoveAll(candidate); err != nil {
		t.Fatal(err)
	}
	if err := runTestCommand(directory, "git", "worktree", "remove", "--force", candidate); err != nil {
		t.Fatal(err)
	}
	sentinel := filepath.Join(candidate, "new-owner.txt")
	writeTestFile(t, sentinel, "ordinary replacement data\n")

	err := removeCandidateWorktree(directory, candidate)
	if err == nil || !strings.Contains(err.Error(), "no registered Git worktree") {
		t.Fatalf("reoccupied ordinary directory was not refused: %v", err)
	}
	if raw, readErr := os.ReadFile(sentinel); readErr != nil || string(raw) != "ordinary replacement data\n" {
		t.Fatalf("reoccupied ordinary file was deleted or changed: %q, %v", raw, readErr)
	}
}

func TestCandidateWorktreeCleanupRefusesDirectoryNoLongerBoundToVerifiedWorktree(t *testing.T) {
	directory := setupPreviousRefRestoreFixture(t)
	candidate := filepath.Join(t.TempDir(), "e07-candidate-replaced-binding")
	if err := addOwnedCandidateWorktree(directory, candidate); err != nil {
		t.Fatal(err)
	}
	// Keep Git's registration and our marker intact, but replace the working
	// directory contents with ordinary files lacking the worktree .git binding.
	if err := os.RemoveAll(filepath.Join(candidate, ".git")); err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, filepath.Join(candidate, ".git"), "not a Git worktree pointer\n")
	sentinel := filepath.Join(candidate, "ordinary-data.txt")
	writeTestFile(t, sentinel, "must not be recursively deleted\n")
	err := removeCandidateWorktree(directory, candidate)
	if err == nil || !strings.Contains(err.Error(), "candidate .git does not name its administrative directory") {
		t.Fatalf("replaced worktree directory was not refused: %v", err)
	}
	if raw, readErr := os.ReadFile(sentinel); readErr != nil || string(raw) != "must not be recursively deleted\n" {
		t.Fatalf("replaced worktree directory data was deleted or changed: %q, %v", raw, readErr)
	}
}

func TestCandidateWorktreeOwnershipRejectsSymlinkMarkerToMatchingExternalFile(t *testing.T) {
	directory := setupPreviousRefRestoreFixture(t)
	candidate := filepath.Join(t.TempDir(), "e07-candidate-symlink-marker")
	if err := addOwnedCandidateWorktree(directory, candidate); err != nil {
		t.Fatal(err)
	}
	head := strings.TrimSpace(runCommandOutput(directory, "git", "rev-parse", "HEAD"))
	admin, err := candidateWorktreeAdminDirectory(directory, candidate)
	if err != nil || admin == "" {
		t.Fatalf("find candidate administration: %q, %v", admin, err)
	}
	marker := filepath.Join(admin, candidateWorktreeOwnerFileName)
	external := filepath.Join(t.TempDir(), "external-matching-owner-marker")
	writeTestFile(t, external, string(candidateWorktreeOwnerBytes(candidate, head)))
	if err := os.Remove(marker); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(external, marker); err != nil {
		t.Skipf("symlink creation is unavailable on this host: %v", err)
	}
	if owned, err := candidateWorktreeHasOwnerMarker(directory, candidate, head); err == nil || owned {
		t.Fatalf("symlink to external matching content was accepted as ownership: owned=%v err=%v", owned, err)
	} else if !strings.Contains(err.Error(), "not an ordinary regular file") {
		t.Fatalf("symlink ownership error did not identify non-regular marker: %v", err)
	}
	sentinel := filepath.Join(candidate, "symlink-marker-must-survive.txt")
	writeTestFile(t, sentinel, "data protected by ordinary-file marker rule\n")
	err = removeCandidateWorktree(directory, candidate)
	if err == nil || !strings.Contains(err.Error(), "not an ordinary regular file") {
		t.Fatalf("symlink marker did not block cleanup: %v", err)
	}
	if raw, readErr := os.ReadFile(sentinel); readErr != nil || string(raw) != "data protected by ordinary-file marker rule\n" {
		t.Fatalf("symlink-marker cleanup deleted or changed worktree data: %q, %v", raw, readErr)
	}
	after, err := listGitWorktreeRegistrations(directory)
	if err != nil {
		t.Fatal(err)
	}
	if findCandidateWorktreeRegistration(after, candidate) == nil {
		t.Fatal("symlink-marker cleanup removed the registration")
	}
}

func TestCandidateWorktreeOwnershipBindsGitHubRunAttemptAndJob(t *testing.T) {
	directory := setupPreviousRefRestoreFixture(t)
	t.Setenv("GITHUB_RUN_ID", "51564487402")
	t.Setenv("GITHUB_RUN_ATTEMPT", "1")
	t.Setenv("GITHUB_JOB", "validate-go-only-apple")
	candidate := filepath.Join(t.TempDir(), "e07-candidate-job-binding")
	if err := addOwnedCandidateWorktree(directory, candidate); err != nil {
		t.Fatal(err)
	}
	sentinel := filepath.Join(candidate, "job-binding-must-survive.txt")
	writeTestFile(t, sentinel, "belongs to attempt 1 of the Apple validation job\n")
	// Same path and HEAD, but a different job/attempt context cannot claim the
	// marker written by the original materialization.
	t.Setenv("GITHUB_RUN_ATTEMPT", "2")
	err := removeCandidateWorktree(directory, candidate)
	if err == nil || !strings.Contains(err.Error(), "ownership marker is missing") {
		t.Fatalf("cross-attempt cleanup was not refused: %v", err)
	}
	if raw, readErr := os.ReadFile(sentinel); readErr != nil || string(raw) != "belongs to attempt 1 of the Apple validation job\n" {
		t.Fatalf("cross-attempt cleanup changed worktree data: %q, %v", raw, readErr)
	}
	after, listErr := listGitWorktreeRegistrations(directory)
	if listErr != nil {
		t.Fatal(listErr)
	}
	if findCandidateWorktreeRegistration(after, candidate) == nil {
		t.Fatal("cross-attempt cleanup removed the registration")
	}
}

func TestCandidateWorktreeCleanupAllowsOwnedDescendantsButRefusesUnrelatedDetachedHead(t *testing.T) {
	directory := setupPreviousRefRestoreFixture(t)
	head := strings.TrimSpace(runCommandOutput(directory, "git", "rev-parse", "HEAD"))
	candidate := filepath.Join(t.TempDir(), "e07-candidate-publish-commits")
	if err := addOwnedCandidateWorktree(directory, candidate); err != nil {
		t.Fatal(err)
	}
	if err := runTestCommand(candidate, "git", "commit", "--allow-empty", "-m", "publication staging commit in owned candidate"); err != nil {
		t.Fatal(err)
	}
	advanced := strings.TrimSpace(runCommandOutput(candidate, "git", "rev-parse", "HEAD"))
	if advanced == head {
		t.Fatal("candidate staging commit did not advance HEAD")
	}
	if ancestor, err := gitCandidateHeadIsAncestor(directory, head, advanced); err != nil || !ancestor {
		t.Fatalf("owned candidate commit is not a descendant of creation HEAD: ancestor=%t err=%v", ancestor, err)
	}
	if err := removeCandidateWorktree(directory, candidate); err != nil {
		t.Fatalf("cleanup refused a candidate whose HEAD advanced only through its own publish commits: %v", err)
	}

	unrelated := filepath.Join(t.TempDir(), "e07-candidate-unrelated-detached")
	if err := addOwnedCandidateWorktree(directory, unrelated); err != nil {
		t.Fatal(err)
	}
	if err := runTestCommand(unrelated, "git", "checkout", "--detach", "HEAD^"); err != nil {
		t.Fatal(err)
	}
	sentinel := filepath.Join(unrelated, "foreign-detached-head.txt")
	writeTestFile(t, sentinel, "candidate was moved to an unrelated commit\n")
	err := removeCandidateWorktree(directory, unrelated)
	if err == nil || !strings.Contains(err.Error(), "not the owned creation HEAD") {
		t.Fatalf("unrelated detached HEAD was not refused: %v", err)
	}
	if raw, readErr := os.ReadFile(sentinel); readErr != nil || string(raw) != "candidate was moved to an unrelated commit\n" {
		t.Fatalf("unrelated detached candidate data was changed: %q, %v", raw, readErr)
	}
}
