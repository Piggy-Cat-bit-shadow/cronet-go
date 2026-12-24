package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func remoteReachableCommitPrefixes(t *testing.T, directory, remote string) map[string]bool {
	t.Helper()
	raw := runCommandOutput(directory, "git", "--git-dir", remote, "rev-list", "--all")
	reachable := make(map[string]bool)
	for _, line := range strings.Fields(raw) {
		if len(line) == 40 {
			reachable[line[:12]] = true
		}
	}
	return reachable
}

func referencedCronetPseudoVersionCommits(t *testing.T, allGoMod string) map[string]bool {
	t.Helper()
	const modulePath = "github.com/sagernet/cronet-go"
	referenced := make(map[string]bool)
	for _, line := range strings.Split(allGoMod, "\n") {
		fields := strings.Fields(line)
		if len(fields) != 2 || (fields[0] != modulePath && !strings.HasPrefix(fields[0], modulePath+"/lib/")) {
			continue
		}
		version := fields[1]
		lastDash := strings.LastIndex(version, "-")
		if lastDash < 0 || len(version[lastDash+1:]) != 12 {
			t.Fatalf("unexpected module pseudo-version %q", version)
		}
		referenced[version[lastDash+1:]] = true
	}
	return referenced
}

func TestGoOnlyPublicationArchiveTagKeepsReferencedPseudoVersionCommitsReachable(t *testing.T) {
	remote := filepath.Join(t.TempDir(), "remote.git")
	if err := runTestCommand(t.TempDir(), "git", "init", "--bare", remote); err != nil {
		t.Fatal(err)
	}
	work := gitRepository(t, remote)
	for _, args := range [][]string{
		{"git", "config", "user.name", "go-only-reachability-test"},
		{"git", "config", "user.email", "go-only-reachability-test@example.invalid"},
	} {
		if err := runTestCommand(work, args...); err != nil {
			t.Fatal(err)
		}
	}
	commit := func(message string) string {
		t.Helper()
		if err := runTestCommand(work, "git", "add", "-f", "-A"); err != nil {
			t.Fatal(err)
		}
		if err := runTestCommand(work, "git", "commit", "-m", message); err != nil {
			t.Fatal(err)
		}
		return strings.TrimSpace(runCommandOutput(work, "git", "rev-parse", "HEAD"))
	}

	writeTestFile(t, filepath.Join(work, "README.md"), "root\n")
	m0 := commit("main base")

	// A carried-over lib generation whose commit is already protected by an
	// independently existing archive tag (like the real older 24 lib versions).
	if err := runTestCommand(work, "git", "checkout", "-b", "old-lib-generation", m0); err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, filepath.Join(work, "old-generation.txt"), "older referenced commit\n")
	older := commit("older carried-over lib generation")
	olderTag := "archive/pin-" + older[:12]
	if err := runTestCommand(work, "git", "tag", olderTag, older); err != nil {
		t.Fatal(err)
	}
	if err := runTestCommand(work, "git", "push", "origin", "refs/tags/"+olderTag+":refs/tags/"+olderTag); err != nil {
		t.Fatal(err)
	}

	// Previous published go tip H1 contains first-generation commit C1 as its
	// parent. H1's generated all/go.mod refers to both C1 and the older tag.
	if err := runTestCommand(work, "git", "checkout", "-b", "previous-go", m0); err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, filepath.Join(work, "native-generation.txt"), "first generation\n")
	c1 := commit("first generation candidate commit")
	firstAllMod := fmt.Sprintf(`module github.com/sagernet/cronet-go/all

go 1.25.0

require (
	github.com/sagernet/cronet-go v0.0.1-143.0.7499.109-2.0.20261224152329-%s
	github.com/sagernet/cronet-go/lib/darwin_arm64 v0.0.0-20261224152329-%s
	github.com/sagernet/cronet-go/lib/android_amd64 v0.0.0-20261210181843-%s
)
`, c1[:12], c1[:12], older[:12])
	writeTestFile(t, filepath.Join(work, "all", "go.mod"), firstAllMod)
	previousTip := commit("Generate all package for first published generation")
	if err := runTestCommand(work, "git", "push", "origin", "HEAD:refs/heads/go"); err != nil {
		t.Fatal(err)
	}

	// New main M1 is descended from M0/main, not from the old go tip H1. The
	// go-only first commit C2 and generated final commit H2 therefore start a
	// new history from main.
	if err := runTestCommand(work, "git", "checkout", "-b", "updated-main", m0); err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, filepath.Join(work, "doc.go"), "package cronet\n")
	m1 := commit("root-only main update")
	writeTestFile(t, filepath.Join(work, "go-only-change.txt"), "new root generation first commit\n")
	c2 := commit("Build from " + m1[:8])
	stagingRef := "publish-staging-" + c2[:12]
	if err := runTestCommand(work, "git", "push", "--force", "origin", "HEAD:refs/heads/"+stagingRef); err != nil {
		t.Fatal(err)
	}
	secondAllMod := fmt.Sprintf(`module github.com/sagernet/cronet-go/all

go 1.25.0

require (
	github.com/sagernet/cronet-go v0.0.1-143.0.7499.109-2.0.20261224172335-%s
	github.com/sagernet/cronet-go/lib/darwin_arm64 v0.0.0-20261224152329-%s
	github.com/sagernet/cronet-go/lib/android_amd64 v0.0.0-20261210181843-%s
)
`, c2[:12], c1[:12], older[:12])
	writeTestFile(t, filepath.Join(work, "all", "go.mod"), secondAllMod)
	finalTip := commit("Generate all package for second go-only generation")

	archiveTag, err := resolveArchivePreviousTag(work, "go", previousTip)
	if err != nil {
		t.Fatal(err)
	}
	wantTag := "archive/go-previous-" + previousTip[:12]
	if archiveTag != wantTag {
		t.Fatalf("archive tag = %q, want intended scheme %q", archiveTag, wantTag)
	}
	if err := pushPublishedTreeWithArchiveAfterValidation(work, "go", previousTip, archiveTag, nil); err != nil {
		t.Fatalf("go-only-style atomic publication failed: %v", err)
	}
	// The writer always deletes its staging ref. H2 remains reachable from go;
	// previous H1/C1 must survive solely through the atomic archive tag.
	if err := runTestCommand(work, "git", "push", "origin", ":refs/heads/"+stagingRef); err != nil {
		t.Fatal(err)
	}
	if got, err := remoteBranchTip(work, "go"); err != nil || got != finalTip {
		t.Fatalf("go tip = %q, err=%v, want %q", got, err, finalTip)
	}
	if got, err := remoteTagTip(work, archiveTag); err != nil || got != previousTip {
		t.Fatalf("archive tag %s = %q, err=%v, want previous tip %s", archiveTag, got, err, previousTip)
	}

	allModAtPublishedTip := runCommandOutput(work, "git", "--git-dir", remote, "show", "go:all/go.mod")
	referenced := referencedCronetPseudoVersionCommits(t, allModAtPublishedTip)
	for _, commitSHA := range []string{c1, c2, older} {
		if !referenced[commitSHA[:12]] {
			t.Errorf("fixture all/go.mod does not reference expected pseudo-version commit %s", commitSHA[:12])
		}
	}
	reachable := remoteReachableCommitPrefixes(t, work, remote)
	for prefix := range referenced {
		if !reachable[prefix] {
			t.Errorf("published go tree references pseudo-version commit %s that is unreachable from remote refs/tags", prefix)
		}
	}

	// Prove the new archive tag is load-bearing for the carried-over C1 commit:
	// removing it makes C1 unreachable via the new go history while the older
	// already-tagged generation and current first commit remain reachable.
	if err := runTestCommand(work, "git", "push", "origin", ":refs/tags/"+archiveTag); err != nil {
		t.Fatal(err)
	}
	reachableWithoutArchive := remoteReachableCommitPrefixes(t, work, remote)
	if reachableWithoutArchive[c1[:12]] {
		t.Fatal("fixture did not model loss of previously referenced C1 commit without the archive tag")
	}
	if !reachableWithoutArchive[c2[:12]] || !reachableWithoutArchive[older[:12]] {
		t.Fatal("new go history or independently tagged old generation unexpectedly became unreachable")
	}
}

func TestResolveArchivePreviousTagReusesCorrectTagAndRejectsConflict(t *testing.T) {
	t.Run("already correct tag needs no new ref", func(t *testing.T) {
		work, oldTip, _ := setupAtomicPublishRemote(t)
		tag := archivePreviousTagName("go", oldTip)
		got, err := resolveArchivePreviousTag(work, "go", oldTip)
		if err != nil || got != tag {
			t.Fatalf("missing archive selection = %q, %v; want %q", got, err, tag)
		}
		if err := runTestCommand(work, "git", "push", "origin", oldTip+":refs/tags/"+tag); err != nil {
			t.Fatal(err)
		}
		got, err = resolveArchivePreviousTag(work, "go", oldTip)
		if err != nil || got != "" {
			t.Fatalf("already-correct archive selection = %q, %v; want empty no-op", got, err)
		}
		if gotTip, err := remoteTagTip(work, tag); err != nil || gotTip != oldTip {
			t.Fatalf("existing archive tag = %q, err=%v, want %s", gotTip, err, oldTip)
		}
	})
	t.Run("conflicting tag fails closed before staging", func(t *testing.T) {
		work, oldTip, finalTip := setupAtomicPublishRemote(t)
		tag := archivePreviousTagName("go", oldTip)
		if err := runTestCommand(work, "git", "push", "origin", finalTip+":refs/tags/"+tag); err != nil {
			t.Fatal(err)
		}
		got, err := resolveArchivePreviousTag(work, "go", oldTip)
		if err == nil || got != "" || !strings.Contains(err.Error(), "already points to") {
			t.Fatalf("conflicting archive tag was not refused: %q, %v", got, err)
		}
		if gotTip, tagErr := remoteBranchTip(work, "go"); tagErr != nil || gotTip != oldTip {
			t.Fatalf("go moved despite conflict: %q, %v", gotTip, tagErr)
		}
	})
}

func TestPublishSelectsPreviousTipArchiveTagForEveryPublication(t *testing.T) {
	raw, err := os.ReadFile("cmd_publish.go")
	if err != nil {
		t.Fatal(err)
	}
	source := string(raw)
	if strings.Contains(source, "!publishGoOnly && expectedPreviousTip") {
		t.Fatal("go-only publication must not skip archiving the previous published tip")
	}
	if !strings.Contains(source, "archiveTag, err := resolveArchivePreviousTag(projectRoot, publishBranch, expectedPreviousTip)") {
		t.Fatal("publish does not unconditionally resolve the previous-tip archive tag")
	}
}
