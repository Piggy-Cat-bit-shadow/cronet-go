package main

import (
	"fmt"
	"log"
	"os"
	"path/filepath"
	"runtime"
	"strings"
)

// Candidate worktrees are deliberately retained after a successful dry-run or
// validate-only materialization so later workflow steps can link against them.
// GitHub's persistent runners can then delete RUNNER_TEMP while leaving Git's
// administrative worktree registration behind. Without a way to distinguish
// that stale registration from someone else's worktree, retrying the same
// command at the same fixed path fails before links run.
//
// Every candidate created here carries a private marker in its Git worktree
// admin directory. The marker binds the candidate path (implicitly, through its
// gitdir entry) to the detached HEAD from which it was created. On a missing
// candidate path we may remove exactly that registration, only when the
// marker, detached HEAD, current repository HEAD, and absence of a lock all
// agree. We never use `git worktree add -f`, `remove -f` on an unowned
// worktree, or a repository-wide prune.
const (
	candidateWorktreeOwnerFileName = "cronet-go-candidate-owner"
	candidateWorktreeOwnerSchema   = "cronet-go-candidate-worktree-v1"
)

type gitWorktreeRegistration struct {
	Path       string
	Head       string
	Branch     string
	Detached   bool
	Locked     bool
	LockReason string
	Prunable   bool
}

func listGitWorktreeRegistrations(directory string) ([]gitWorktreeRegistration, error) {
	raw, err := gitNativeIdentityOutput(directory, "worktree", "list", "--porcelain")
	if err != nil {
		return nil, fmt.Errorf("list Git worktrees: %w", err)
	}
	normalized := strings.ReplaceAll(string(raw), "\r\n", "\n")
	var registrations []gitWorktreeRegistration
	for _, block := range strings.Split(strings.TrimSpace(normalized), "\n\n") {
		block = strings.TrimSpace(block)
		if block == "" {
			continue
		}
		var registration gitWorktreeRegistration
		for _, line := range strings.Split(block, "\n") {
			switch {
			case strings.HasPrefix(line, "worktree "):
				registration.Path = strings.TrimPrefix(line, "worktree ")
			case strings.HasPrefix(line, "HEAD "):
				registration.Head = strings.TrimPrefix(line, "HEAD ")
			case strings.HasPrefix(line, "branch "):
				registration.Branch = strings.TrimPrefix(line, "branch ")
			case line == "detached":
				registration.Detached = true
			case line == "locked":
				registration.Locked = true
			case strings.HasPrefix(line, "locked "):
				registration.Locked = true
				registration.LockReason = strings.TrimPrefix(line, "locked ")
			case line == "prunable":
				registration.Prunable = true
			case strings.HasPrefix(line, "prunable "):
				registration.Prunable = true
			}
		}
		if registration.Path == "" {
			return nil, fmt.Errorf("Git worktree listing has a record without a path: %q", block)
		}
		registrations = append(registrations, registration)
	}
	return registrations, nil
}

// candidateWorktreePathKey compares paths in the form Git reports them
// (slash-separated, sometimes with a symlinked temp parent). The candidate
// directory itself is expected to be absent during recovery, so resolve its
// existing parent rather than the complete path.
func candidateWorktreePathKey(path string) string {
	path = filepath.FromSlash(strings.TrimSpace(path))
	if absolute, err := filepath.Abs(path); err == nil {
		path = absolute
	}
	path = filepath.Clean(path)
	if parent, err := filepath.EvalSymlinks(filepath.Dir(path)); err == nil {
		path = filepath.Join(parent, filepath.Base(path))
	}
	if runtime.GOOS == "windows" {
		path = strings.ToLower(path)
	}
	return path
}

func findCandidateWorktreeRegistration(registrations []gitWorktreeRegistration, candidate string) *gitWorktreeRegistration {
	wanted := candidateWorktreePathKey(candidate)
	for index := range registrations {
		if candidateWorktreePathKey(registrations[index].Path) == wanted {
			return &registrations[index]
		}
	}
	return nil
}

// candidateWorktreeAdminDirectory finds the per-worktree administrative
// directory registered by Git for candidate. It does not require candidate's
// directory to still exist.
func candidateWorktreeAdminDirectory(directory, candidate string) (string, error) {
	rawCommon, err := gitNativeIdentityOutput(directory, "rev-parse", "--git-common-dir")
	if err != nil {
		return "", fmt.Errorf("read Git common directory: %w", err)
	}
	common := filepath.FromSlash(strings.TrimSpace(string(rawCommon)))
	if !filepath.IsAbs(common) {
		common = filepath.Join(directory, common)
	}
	entries, err := os.ReadDir(filepath.Join(common, "worktrees"))
	if os.IsNotExist(err) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("read Git worktree administrative directory: %w", err)
	}
	wanted := candidateWorktreePathKey(candidate)
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		admin := filepath.Join(common, "worktrees", entry.Name())
		rawGitdir, err := os.ReadFile(filepath.Join(admin, "gitdir"))
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return "", fmt.Errorf("read Git worktree gitdir record %s: %w", admin, err)
		}
		gitdirFile := filepath.FromSlash(strings.TrimSpace(string(rawGitdir)))
		if !filepath.IsAbs(gitdirFile) {
			gitdirFile = filepath.Join(admin, gitdirFile)
		}
		if candidateWorktreePathKey(filepath.Dir(gitdirFile)) == wanted {
			return admin, nil
		}
	}
	return "", nil
}

func candidateWorktreeOwnerBytes(head string) []byte {
	return []byte(candidateWorktreeOwnerSchema + "\n" + head + "\n")
}

func writeCandidateWorktreeOwnerMarker(candidate, head string) error {
	rawGitDir, err := gitNativeIdentityOutput(candidate, "rev-parse", "--absolute-git-dir")
	if err != nil {
		return fmt.Errorf("locate candidate worktree administration: %w", err)
	}
	admin := filepath.FromSlash(strings.TrimSpace(string(rawGitDir)))
	if err := os.WriteFile(filepath.Join(admin, candidateWorktreeOwnerFileName), candidateWorktreeOwnerBytes(head), 0o644); err != nil {
		return fmt.Errorf("write candidate worktree ownership marker: %w", err)
	}
	return nil
}

func candidateWorktreeHasOwnerMarker(directory, candidate, head string) (bool, error) {
	admin, err := candidateWorktreeAdminDirectory(directory, candidate)
	if err != nil {
		return false, err
	}
	if admin == "" {
		return false, nil
	}
	raw, err := os.ReadFile(filepath.Join(admin, candidateWorktreeOwnerFileName))
	if os.IsNotExist(err) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("read candidate worktree ownership marker: %w", err)
	}
	return string(raw) == string(candidateWorktreeOwnerBytes(head)), nil
}

// removeCandidateWorktree removes a worktree that the current invocation
// created (or just reclaimed through the ownership proof above). Callers must
// not invoke it for an existing path whose registration they do not own.
func removeCandidateWorktree(directory, candidate string) error {
	if err := runPublishCommand(directory, "git", "worktree", "remove", "--force", candidate); err != nil {
		if removeErr := os.RemoveAll(candidate); removeErr != nil {
			return fmt.Errorf("%v; remove candidate directory: %v", err, removeErr)
		}
		return err
	}
	if err := os.RemoveAll(candidate); err != nil {
		return fmt.Errorf("remove candidate directory: %w", err)
	}
	return nil
}

// addOwnedCandidateWorktree creates a detached worktree at candidate, records
// its ownership marker, and recovers only a previously-created candidate
// registration whose directory vanished (for example after runner temp
// cleanup). Any other pre-existing registration is refused unchanged.
func addOwnedCandidateWorktree(directory, candidate string) error {
	if _, err := os.Lstat(candidate); err == nil {
		return fmt.Errorf("candidate directory %s already exists", candidate)
	} else if !os.IsNotExist(err) {
		return fmt.Errorf("stat candidate directory %s: %w", candidate, err)
	}
	rawHead, err := gitNativeIdentityOutput(directory, "rev-parse", "HEAD")
	if err != nil {
		return fmt.Errorf("read candidate source HEAD: %w", err)
	}
	head := strings.TrimSpace(string(rawHead))
	registrations, err := listGitWorktreeRegistrations(directory)
	if err != nil {
		return err
	}
	if stale := findCandidateWorktreeRegistration(registrations, candidate); stale != nil {
		if stale.Locked || !stale.Detached || stale.Head != head {
			return fmt.Errorf("candidate directory %s is a missing but registered worktree that is not an owned candidate (detached=%t HEAD=%s current=%s locked=%t); refusing to overwrite or remove it",
				candidate, stale.Detached, stale.Head, head, stale.Locked)
		}
		owned, err := candidateWorktreeHasOwnerMarker(directory, candidate, head)
		if err != nil {
			return err
		}
		if !owned {
			return fmt.Errorf("candidate directory %s is a missing but already registered worktree without the matching cronet-go ownership marker; refusing to overwrite or remove an unrelated worktree", candidate)
		}
		if _, err := os.Lstat(candidate); err == nil {
			return fmt.Errorf("candidate directory %s reappeared while checking its stale registration; refusing to remove it", candidate)
		} else if !os.IsNotExist(err) {
			return fmt.Errorf("restat candidate directory %s: %w", candidate, err)
		}
		if err := runPublishCommand(directory, "git", "worktree", "remove", "--force", candidate); err != nil {
			return fmt.Errorf("remove stale owned candidate worktree registration %s: %w", candidate, err)
		}
		log.Printf("Removed stale owned candidate worktree registration %s (directory was already absent)", candidate)
	}
	if err := runPublishCommand(directory, "git", "worktree", "add", "--detach", candidate, "HEAD"); err != nil {
		return err
	}
	if err := writeCandidateWorktreeOwnerMarker(candidate, head); err != nil {
		cleanupErr := removeCandidateWorktree(directory, candidate)
		if cleanupErr != nil {
			return fmt.Errorf("record candidate worktree ownership: %v; cleanup also failed: %v", err, cleanupErr)
		}
		return fmt.Errorf("record candidate worktree ownership: %w", err)
	}
	return nil
}
