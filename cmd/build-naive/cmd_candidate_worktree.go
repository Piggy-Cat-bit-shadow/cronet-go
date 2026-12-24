package main

import (
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
)

// Candidate worktrees are deliberately retained after a successful dry-run or
// validate-only materialization so later workflow steps can link against them.
// GitHub's persistent runners can then delete RUNNER_TEMP while leaving Git's
// administrative worktree registration behind. The workflow gives each
// run/attempt a unique candidate path so an old registration cannot collide,
// and this helper can also reclaim a previous invocation at the same path when
// it can prove ownership.
//
// Every candidate created here carries a new ordinary marker file in its Git
// worktree admin directory binding the canonical path, detached HEAD, and
// GitHub run/attempt/job context. On a missing candidate path we may remove
// exactly that registration only when the marker, detached HEAD, current
// repository HEAD, and absence of a lock all agree. Cleanup of a present
// worktree additionally requires the live .git binding to match. If Git
// refuses removal, this process preserves the scene and never recursively
// deletes the directory. We never use `git worktree add -f`, unverified
// `remove -f`, or a repository-wide prune.
const (
	candidateWorktreeOwnerFileName = "cronet-go-candidate-owner"
	candidateWorktreeOwnerSchema   = "cronet-go-candidate-worktree-v2"
	candidateWorktreeMetadataLimit = 8192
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

func candidateWorktreeOwnerBytes(candidate, head string) []byte {
	return []byte(strings.Join([]string{
		candidateWorktreeOwnerSchema,
		candidateWorktreePathKey(candidate),
		head,
		os.Getenv("GITHUB_RUN_ID"),
		os.Getenv("GITHUB_RUN_ATTEMPT"),
		os.Getenv("GITHUB_JOB"),
	}, "\n") + "\n")
}

func validCandidateWorktreeOwnerHead(head string) bool {
	if len(head) != 40 {
		return false
	}
	for _, char := range head {
		if !((char >= '0' && char <= '9') || (char >= 'a' && char <= 'f')) {
			return false
		}
	}
	return true
}

func parseCandidateWorktreeOwnerMarker(raw []byte, candidate string) (string, bool) {
	lines := strings.Split(strings.TrimSuffix(string(raw), "\n"), "\n")
	if len(lines) != 6 {
		return "", false
	}
	if lines[0] != candidateWorktreeOwnerSchema || lines[1] != candidateWorktreePathKey(candidate) ||
		lines[3] != os.Getenv("GITHUB_RUN_ID") || lines[4] != os.Getenv("GITHUB_RUN_ATTEMPT") || lines[5] != os.Getenv("GITHUB_JOB") ||
		!validCandidateWorktreeOwnerHead(lines[2]) {
		return "", false
	}
	return lines[2], true
}

func writeCandidateWorktreeOwnerMarker(candidate, head string) error {
	rawGitDir, err := gitNativeIdentityOutput(candidate, "rev-parse", "--absolute-git-dir")
	if err != nil {
		return fmt.Errorf("locate candidate worktree administration: %w", err)
	}
	admin := filepath.FromSlash(strings.TrimSpace(string(rawGitDir)))
	file, err := os.OpenFile(filepath.Join(admin, candidateWorktreeOwnerFileName), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	if err != nil {
		return fmt.Errorf("create candidate worktree ownership marker as a new ordinary file: %w", err)
	}
	_, writeErr := file.Write(candidateWorktreeOwnerBytes(candidate, head))
	closeErr := file.Close()
	if writeErr != nil {
		return fmt.Errorf("write candidate worktree ownership marker: %w", writeErr)
	}
	if closeErr != nil {
		return fmt.Errorf("close candidate worktree ownership marker: %w", closeErr)
	}
	return nil
}

// readRegularCandidateWorktreeFile reads a metadata file only if it is an
// ordinary regular file. Lstat rejects a symlink before opening, and the
// opened descriptor's identity is compared with that Lstat result so a path
// replacement during the read cannot turn an external target into proof of
// ownership.
func readRegularCandidateWorktreeFile(path string) ([]byte, error) {
	before, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if !before.Mode().IsRegular() {
		return nil, fmt.Errorf("%s is not an ordinary regular file (mode %s)", path, before.Mode())
	}
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	opened, err := file.Stat()
	if err != nil {
		return nil, err
	}
	if !opened.Mode().IsRegular() || !os.SameFile(before, opened) {
		return nil, fmt.Errorf("%s changed or became a non-regular file while opening it", path)
	}
	raw, err := io.ReadAll(io.LimitReader(file, candidateWorktreeMetadataLimit+1))
	if err != nil {
		return nil, err
	}
	if len(raw) > candidateWorktreeMetadataLimit {
		return nil, fmt.Errorf("%s exceeds the %d-byte metadata limit", path, candidateWorktreeMetadataLimit)
	}
	return raw, nil
}

// candidateWorktreeOwnedHead returns the creation HEAD recorded by a valid
// ordinary-file ownership marker bound to candidate and this job context.
func candidateWorktreeOwnedHead(directory, candidate string) (string, bool, error) {
	admin, err := candidateWorktreeAdminDirectory(directory, candidate)
	if err != nil {
		return "", false, err
	}
	if admin == "" {
		return "", false, nil
	}
	raw, err := readRegularCandidateWorktreeFile(filepath.Join(admin, candidateWorktreeOwnerFileName))
	if os.IsNotExist(err) {
		return "", false, nil
	}
	if err != nil {
		return "", false, fmt.Errorf("read candidate worktree ownership marker: %w", err)
	}
	head, ok := parseCandidateWorktreeOwnerMarker(raw, candidate)
	return head, ok, nil
}

func candidateWorktreeHasOwnerMarker(directory, candidate, head string) (bool, error) {
	ownedHead, owned, err := candidateWorktreeOwnedHead(directory, candidate)
	return owned && ownedHead == head, err
}

// gitRemoveCandidateWorktree asks Git to remove one exact registered
// worktree. It never removes files itself: if Git refuses (for example because
// the worktree was locked, is dirty, or changed since verification), the
// caller preserves the scene for inspection instead of falling back to a
// recursive deletion.
func gitRemoveCandidateWorktree(directory, candidate string) error {
	if err := runPublishCommand(directory, "git", "worktree", "remove", "--force", candidate); err != nil {
		return fmt.Errorf("Git refused candidate worktree removal; directory and registration were preserved: %w", err)
	}
	if _, err := os.Lstat(candidate); err == nil {
		return fmt.Errorf("Git reported candidate worktree removal but %s still exists; refusing recursive deletion", candidate)
	} else if !os.IsNotExist(err) {
		return fmt.Errorf("inspect candidate path after Git removal: %w", err)
	}
	return nil
}

// verifyCandidateWorktreeBinding confirms that a still-present candidate
// directory is the Git worktree whose administrative directory we verified,
// not an ordinary directory that later reused the same path.
func verifyCandidateWorktreeBinding(candidate, admin string) error {
	info, err := os.Lstat(candidate)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("%s is no longer an ordinary candidate directory (mode %s)", candidate, info.Mode())
	}
	raw, err := readRegularCandidateWorktreeFile(filepath.Join(candidate, ".git"))
	if err != nil {
		return fmt.Errorf("candidate .git must remain an ordinary file: %w", err)
	}
	line := strings.TrimSpace(string(raw))
	const prefix = "gitdir: "
	if !strings.HasPrefix(line, prefix) {
		return fmt.Errorf("candidate .git does not name its administrative directory")
	}
	recorded := filepath.FromSlash(strings.TrimSpace(strings.TrimPrefix(line, prefix)))
	if !filepath.IsAbs(recorded) {
		recorded = filepath.Join(candidate, recorded)
	}
	if candidateWorktreePathKey(recorded) != candidateWorktreePathKey(admin) {
		return fmt.Errorf("candidate .git points to %s, not the verified ownership administration directory", recorded)
	}
	return nil
}

// removeCandidateWorktree removes only a worktree whose live registration,
// detached HEAD, ownership marker, and candidate/.git binding all still match.
// If any proof is missing or Git refuses removal, nothing is deleted by this
// process.
func removeCandidateWorktree(directory, candidate string) error {
	rawHead, err := gitNativeIdentityOutput(directory, "rev-parse", "HEAD")
	if err != nil {
		return fmt.Errorf("read current HEAD before candidate cleanup: %w", err)
	}
	head := strings.TrimSpace(string(rawHead))
	registrations, err := listGitWorktreeRegistrations(directory)
	if err != nil {
		return err
	}
	registration := findCandidateWorktreeRegistration(registrations, candidate)
	if registration == nil {
		return fmt.Errorf("refusing to remove %s: no registered Git worktree currently exists at that path (directory is preserved)", candidate)
	}
	if !registration.Detached || registration.Locked {
		return fmt.Errorf("refusing to remove candidate %s: registration is no longer an owned unlocked detached candidate (detached=%t HEAD=%s current=%s locked=%t)",
			candidate, registration.Detached, registration.Head, head, registration.Locked)
	}
	ownedHead, owned, err := candidateWorktreeOwnedHead(directory, candidate)
	if err != nil {
		return fmt.Errorf("refusing to remove candidate %s: %w", candidate, err)
	}
	if !owned {
		return fmt.Errorf("refusing to remove candidate %s: matching ordinary-file ownership marker is missing", candidate)
	}
	if ownedHead != head {
		return fmt.Errorf("refusing to remove candidate %s: ownership marker was created for HEAD %s, current repository HEAD is %s", candidate, ownedHead, head)
	}
	if registration.Head != ownedHead {
		isAncestor, err := gitCandidateHeadIsAncestor(directory, ownedHead, registration.Head)
		if err != nil {
			return fmt.Errorf("refusing to remove candidate %s: cannot verify later registration HEAD %s descends from owned creation HEAD %s: %w", candidate, registration.Head, ownedHead, err)
		}
		if !isAncestor {
			return fmt.Errorf("refusing to remove candidate %s: registration HEAD %s is not the owned creation HEAD %s or a descendant commit created by this invocation", candidate, registration.Head, ownedHead)
		}
	}
	admin, err := candidateWorktreeAdminDirectory(directory, candidate)
	if err != nil {
		return err
	}
	if admin == "" {
		return fmt.Errorf("refusing to remove candidate %s: ownership administration directory disappeared", candidate)
	}
	if err := verifyCandidateWorktreeBinding(candidate, admin); err != nil {
		return fmt.Errorf("refusing to remove candidate %s: %w", candidate, err)
	}
	return gitRemoveCandidateWorktree(directory, candidate)
}

func gitCandidateHeadIsAncestor(directory, ancestor, descendant string) (bool, error) {
	command := exec.Command("git", "merge-base", "--is-ancestor", ancestor, descendant)
	command.Dir = directory
	err := command.Run()
	if err == nil {
		return true, nil
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) && exitErr.ExitCode() == 1 {
		return false, nil
	}
	return false, fmt.Errorf("git merge-base --is-ancestor %s %s: %w", ancestor, descendant, err)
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
		if err := gitRemoveCandidateWorktree(directory, candidate); err != nil {
			return fmt.Errorf("remove stale owned candidate worktree registration %s: %w", candidate, err)
		}
		log.Printf("Removed stale owned candidate worktree registration %s (directory was already absent)", candidate)
	}
	if err := runPublishCommand(directory, "git", "worktree", "add", "--detach", candidate, "HEAD"); err != nil {
		return err
	}
	if err := writeCandidateWorktreeOwnerMarker(candidate, head); err != nil {
		// This exact worktree was created by this invocation immediately above.
		// Git may remove it even though the ownership marker write failed; there
		// is no recursive fallback if Git refuses.
		cleanupErr := gitRemoveCandidateWorktree(directory, candidate)
		if cleanupErr != nil {
			return fmt.Errorf("record candidate worktree ownership: %v; cleanup also failed: %v", err, cleanupErr)
		}
		return fmt.Errorf("record candidate worktree ownership: %w", err)
	}
	return nil
}
