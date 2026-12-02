package worktree

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// newOrigin builds a bare "remote" plus an initial commit on main, so the
// worktree lifecycle is tested against real git instead of mocks.
func newOrigin(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	bare := filepath.Join(root, "origin.git")
	seed := filepath.Join(root, "seed")
	run := func(dir string, args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@example.test",
			"GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@example.test",
			"GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_SYSTEM=/dev/null")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %s: %v\n%s", strings.Join(args, " "), err, out)
		}
	}
	if err := os.MkdirAll(seed, 0o755); err != nil {
		t.Fatal(err)
	}
	run(seed, "init", "-q", "-b", "main")
	if err := os.WriteFile(filepath.Join(seed, "README.md"), []byte("hello\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	run(seed, "add", "-A")
	run(seed, "commit", "-qm", "initial")
	run(root, "init", "-q", "--bare", bare)
	run(bare, "symbolic-ref", "HEAD", "refs/heads/main")
	run(seed, "remote", "add", "origin", bare)
	run(seed, "push", "-q", "origin", "main")
	return bare
}

func newManager(t *testing.T) (*Manager, string) {
	t.Helper()
	root := t.TempDir()
	bare := newOrigin(t)
	m := New(Options{
		CloneDir:   filepath.Join(root, "clone"),
		WorkRoot:   filepath.Join(root, "work"),
		BaseBranch: "main",
		CloneURL:   bare,
		// The suite commits through CommitAll, exactly as the runner does; the
		// identity has to come from the manager, not from the developer's ~/.gitconfig
		// (a CI runner has none, which is how this was found).
		Committer: "issuewright-test",
	})
	return m, bare
}

func TestEnsureCloneIsIdempotent(t *testing.T) {
	m, _ := newManager(t)
	ctx := context.Background()
	if err := m.EnsureClone(ctx, "acme/demo"); err != nil {
		t.Fatalf("first clone: %v", err)
	}
	if err := m.EnsureClone(ctx, "acme/demo"); err != nil {
		t.Fatalf("second clone: %v", err)
	}
	if _, err := os.Stat(filepath.Join(m.CloneDir(), "README.md")); err != nil {
		t.Fatalf("clone has no content: %v", err)
	}
}

func TestEnsureIssueCreatesThenResumes(t *testing.T) {
	m, _ := newManager(t)
	ctx := context.Background()
	if err := m.EnsureClone(ctx, "acme/demo"); err != nil {
		t.Fatal(err)
	}

	path, branch, resumed, err := m.EnsureIssue(ctx, 39)
	if err != nil {
		t.Fatalf("EnsureIssue: %v", err)
	}
	if resumed {
		t.Error("a fresh issue must not report resumed")
	}
	if branch != "agent/issue-39" {
		t.Errorf("branch = %q", branch)
	}
	if _, err := os.Stat(filepath.Join(path, "README.md")); err != nil {
		t.Errorf("worktree missing checkout: %v", err)
	}

	// A commit becomes the resume checkpoint.
	if err := os.WriteFile(filepath.Join(path, "new.txt"), []byte("x\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if ok, err := m.CommitAll(ctx, path, "agent: work in progress"); err != nil || !ok {
		t.Fatalf("CommitAll = %v %v", ok, err)
	}

	path2, _, resumed2, err := m.EnsureIssue(ctx, 39)
	if err != nil || !resumed2 || path2 != path {
		t.Fatalf("resume = %q %v %v", path2, resumed2, err)
	}

	// Nothing staged means nothing to commit.
	if ok, err := m.CommitAll(ctx, path, "again"); err != nil || ok {
		t.Fatalf("empty commit = %v %v", ok, err)
	}
}

func TestEnsureIssueResumesBranchWithNoWorktree(t *testing.T) {
	m, _ := newManager(t)
	ctx := context.Background()
	if err := m.EnsureClone(ctx, "acme/demo"); err != nil {
		t.Fatal(err)
	}
	path, _, _, err := m.EnsureIssue(ctx, 7)
	if err != nil {
		t.Fatal(err)
	}
	// Simulate a lost worktree (reboot, prune) with the branch intact.
	if _, err := m.git(ctx, m.CloneDir(), "worktree", "remove", "--force", path); err != nil {
		t.Fatal(err)
	}
	_, _, resumed, err := m.EnsureIssue(ctx, 7)
	if err != nil {
		t.Fatalf("EnsureIssue after prune: %v", err)
	}
	if !resumed {
		t.Error("an existing branch must report resumed")
	}
}

func TestChangedFilesAndSummary(t *testing.T) {
	m, _ := newManager(t)
	ctx := context.Background()
	if err := m.EnsureClone(ctx, "acme/demo"); err != nil {
		t.Fatal(err)
	}
	path, _, _, err := m.EnsureIssue(ctx, 12)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(path, "internal"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(path, "internal", "a.go"), []byte("package a\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if ok, err := m.CommitAll(ctx, path, "feat: add a"); err != nil || !ok {
		t.Fatalf("commit = %v %v", ok, err)
	}
	files, err := m.ChangedFiles(ctx, path)
	if err != nil {
		t.Fatalf("ChangedFiles: %v", err)
	}
	if len(files) != 1 || files[0] != "internal/a.go" {
		t.Errorf("changed = %v", files)
	}
	summary, err := m.CommitSummary(ctx, path, 5)
	if err != nil || !strings.Contains(summary, "feat: add a") {
		t.Errorf("summary = %q, %v", summary, err)
	}
	// A brand-new directory must be listed file by file, not as "dir/".
	if err := os.MkdirAll(filepath.Join(path, "packages", "openapi"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(path, "packages", "openapi", "swagger.yaml"), []byte("x\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	files, err = m.ChangedFiles(ctx, path)
	if err != nil {
		t.Fatalf("ChangedFiles with untracked dir: %v", err)
	}
	found := false
	for _, f := range files {
		if f == "packages/openapi/swagger.yaml" {
			found = true
		}
		if strings.HasSuffix(f, "/") {
			t.Errorf("directory reported as a path: %q", f)
		}
	}
	if !found {
		t.Errorf("untracked file not listed individually: %v", files)
	}

	behind, err := m.BehindBase(ctx, path)
	if err != nil || behind {
		t.Errorf("behind = %v, %v", behind, err)
	}
}

func TestEnsureReviewIsDetached(t *testing.T) {
	m, bare := newManager(t)
	ctx := context.Background()
	if err := m.EnsureClone(ctx, "acme/demo"); err != nil {
		t.Fatal(err)
	}
	// A PR head exists as branch agent/issue-3 on origin.
	path, branch, _, err := m.EnsureIssue(ctx, 3)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(path, "pr.txt"), []byte("x\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if ok, err := m.CommitAll(ctx, path, "feat: pr work"); err != nil || !ok {
		t.Fatal(err)
	}
	if _, err := m.git(ctx, path, "push", "-q", "origin", branch); err != nil {
		t.Fatal(err)
	}
	// gh's pull/<n>/head ref does not exist offline; emulate it on the remote.
	sha, err := m.git(ctx, path, "rev-parse", "HEAD")
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("git", "-C", bare, "update-ref", "refs/pull/3/head", strings.TrimSpace(sha))
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("update-ref: %v\n%s", err, out)
	}
	reviewPath, _, err := m.EnsureReview(ctx, 3)
	if err != nil {
		t.Fatalf("EnsureReview: %v", err)
	}
	out, err := m.git(ctx, reviewPath, "rev-parse", "--abbrev-ref", "HEAD")
	if err != nil {
		t.Fatal(err)
	}
	if strings.TrimSpace(out) != "HEAD" {
		t.Errorf("review worktree is not detached: %q", strings.TrimSpace(out))
	}
}

func TestCleanupRemovesOnlyMergedWorktrees(t *testing.T) {
	m, _ := newManager(t)
	ctx := context.Background()
	if err := m.EnsureClone(ctx, "acme/demo"); err != nil {
		t.Fatal(err)
	}
	keep, _, _, err := m.EnsureIssue(ctx, 1)
	if err != nil {
		t.Fatal(err)
	}
	drop, _, _, err := m.EnsureIssue(ctx, 2)
	if err != nil {
		t.Fatal(err)
	}
	// A merged PR implies a pushed branch: Cleanup refuses to remove the only copy.
	for _, br := range []string{"agent/issue-1", "agent/issue-2"} {
		runIn(t, m.CloneDir(), "push", "-q", "origin", br)
	}
	removed, err := m.Cleanup(ctx, func(c Candidate) bool {
		return c.Branch == "agent/issue-2"
	})
	if err != nil {
		t.Fatalf("Cleanup: %v", err)
	}
	if len(removed.Removed) != 1 || removed.Removed[0] != drop {
		t.Fatalf("removed = %v (want %s)", removed.Removed, drop)
	}
	if _, err := os.Stat(keep); err != nil {
		t.Errorf("unmerged worktree was removed: %v", err)
	}
	if _, err := os.Stat(drop); !os.IsNotExist(err) {
		t.Errorf("merged worktree still present: %v", err)
	}
}

// The incident that produced this test: an agent committed a fix in a detached
// review worktree, the push pushed nothing, and cleanup deleted the directory on
// the next tick, leaving the commit as an unreachable object.
func TestCleanupKeepsAReviewWorktreeWithLocalWork(t *testing.T) {
	m, _ := newManager(t)
	ctx := context.Background()
	if err := m.EnsureClone(ctx, "acme/demo"); err != nil {
		t.Fatal(err)
	}
	publishPullRef(t, m, 58)
	dir, _, err := m.EnsureReview(ctx, 58)
	if err != nil {
		t.Fatal(err)
	}
	// A commit made in the worktree, on a detached HEAD: no branch points at it.
	if err := os.WriteFile(filepath.Join(dir, "fix.txt"), []byte("x\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runIn(t, dir, "add", "-A")
	runIn(t, dir, "commit", "-qm", "fix: the thing")

	res, err := m.Cleanup(ctx, func(Candidate) bool { return true })
	if err != nil {
		t.Fatalf("Cleanup: %v", err)
	}
	if len(res.Removed) != 0 {
		t.Fatalf("a review worktree with a local commit was removed: %v", res.Removed)
	}
	if _, err := os.Stat(dir); err != nil {
		t.Fatalf("worktree gone: %v", err)
	}
	// The commit is still reachable, which is what makes it recoverable.
	head, _ := m.HeadSHA(ctx, dir)
	if exists, _ := m.IsCommit(ctx, dir, head); !exists {
		t.Error("the local commit should still exist")
	}
}

func TestCleanupRemovesACleanFinishedReview(t *testing.T) {
	m, _ := newManager(t)
	ctx := context.Background()
	if err := m.EnsureClone(ctx, "acme/demo"); err != nil {
		t.Fatal(err)
	}
	publishPullRef(t, m, 59)
	dir, _, err := m.EnsureReview(ctx, 59)
	if err != nil {
		t.Fatal(err)
	}
	head, _ := m.HeadSHA(ctx, dir)

	res, err := m.Cleanup(ctx, func(c Candidate) bool {
		return c.Name == "review-59" && c.Head == head
	})
	if err != nil {
		t.Fatalf("Cleanup: %v", err)
	}
	if len(res.Removed) != 1 || res.Removed[0] != dir {
		t.Fatalf("removed = %v, want the clean review worktree", res.Removed)
	}
}

func TestIsCommitRejectsInventedSHAs(t *testing.T) {
	m, _ := newManager(t)
	ctx := context.Background()
	if err := m.EnsureClone(ctx, "acme/demo"); err != nil {
		t.Fatal(err)
	}
	dir, _, _, err := m.EnsureIssue(ctx, 7)
	if err != nil {
		t.Fatal(err)
	}
	head, _ := m.HeadSHA(ctx, dir)
	if exists, inHistory := m.IsCommit(ctx, dir, head); !exists || !inHistory {
		t.Errorf("HEAD should resolve: exists=%v inHistory=%v", exists, inHistory)
	}
	if exists, _ := m.IsCommit(ctx, dir, "b9ba799"); exists {
		t.Error("an invented sha must not resolve")
	}
	if exists, inHistory := m.IsCommit(ctx, dir, head[:7]); !exists || !inHistory {
		t.Error("a short sha of a real commit should resolve")
	}
}

// The clone is how a profile edit on the base branch reaches the runner, so it
// has to advance. A real pilot missed exactly this: the profile said "advisory
// check" on origin/main while the clone sat on the old commit and blocked a run.
func TestEnsureCloneAdvancesToBaseBranch(t *testing.T) {
	m, bare := newManager(t)
	ctx := context.Background()
	if err := m.EnsureClone(ctx, "acme/demo"); err != nil {
		t.Fatal(err)
	}

	// Someone moves the base branch forward: add a commit in a temp clone.
	work := filepath.Join(t.TempDir(), "pusher")
	run := func(dir string, args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@example.test",
			"GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@example.test",
			"GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_SYSTEM=/dev/null")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	run(filepath.Dir(work), "clone", "-q", bare, work)
	run(work, "checkout", "-q", "main")
	if err := os.WriteFile(filepath.Join(work, "PROFILE"), []byte("v2\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	run(work, "add", "-A")
	run(work, "commit", "-qm", "profile v2")
	run(work, "push", "-q", "origin", "main")

	if err := m.EnsureClone(ctx, "acme/demo"); err != nil {
		t.Fatalf("second EnsureClone: %v", err)
	}
	raw, err := os.ReadFile(filepath.Join(m.CloneDir(), "PROFILE"))
	if err != nil || string(raw) != "v2\n" {
		t.Fatalf("clone did not advance to origin/main: %v %q", err, raw)
	}
}

// A dirty clone is the human's, not ours: refuse loudly instead of resetting.
func TestEnsureCloneRefusesToDestroyLocalChanges(t *testing.T) {
	m, _ := newManager(t)
	ctx := context.Background()
	if err := m.EnsureClone(ctx, "acme/demo"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(m.CloneDir(), "scratch.txt"), []byte("mine\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	err := m.EnsureClone(ctx, "acme/demo")
	if err == nil || !strings.Contains(err.Error(), "local changes") {
		t.Fatalf("dirty clone error = %v", err)
	}
	if _, statErr := os.Stat(filepath.Join(m.CloneDir(), "scratch.txt")); statErr != nil {
		t.Error("the dirty file was deleted")
	}
}

// A real deployment failed every tick with "Host key verification failed": the
// clone went through `gh repo clone`, which followed the account's SSH protocol
// on a machine that had never seen github.com. With a token it must use HTTPS.
func TestEnsureCloneUsesHTTPSWithAToken(t *testing.T) {
	root := t.TempDir()
	bare := newOrigin(t)
	log := filepath.Join(root, "git.log")

	// A fake `git` that records the clone invocation and does the clone itself.
	bin := filepath.Join(root, "bin")
	if err := os.MkdirAll(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	script := "#!/bin/sh\nprintf '%s|' \"$@\" >> " + log + "\nprintf '%s\\n' \"GH_TOKEN=${GH_TOKEN:-unset}\" >> " + log + "\nexec /usr/bin/git \"$@\"\n"
	if err := os.WriteFile(filepath.Join(bin, "git"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	m := New(Options{
		CloneDir:   filepath.Join(root, "clone"),
		WorkRoot:   filepath.Join(root, "work"),
		BaseBranch: "main",
		Token:      "ghs_testtoken",
		// A real URL would need the network; point at the local bare repo while
		// keeping the HTTPS shape the code chooses.
		CloneURL: "",
		GitBin:   filepath.Join(bin, "git"),
	})
	// The HTTPS url is built from the slug, so stand in a fake origin via insteadOf.
	_ = bare
	if err := m.EnsureClone(context.Background(), "acme/demo"); err == nil {
		t.Log("clone unexpectedly succeeded without network")
	}
	raw, err := os.ReadFile(log)
	if err != nil {
		t.Fatalf("the fake git was not used: %v", err)
	}
	got := string(raw)
	if !strings.Contains(got, "https://github.com/acme/demo.git") {
		t.Errorf("clone did not use https:\n%s", got)
	}
	if !strings.Contains(got, "auth git-credential") {
		t.Errorf("clone did not configure the gh credential helper:\n%s", got)
	}
	if !strings.Contains(got, "GH_TOKEN=ghs_testtoken") {
		t.Errorf("the token was not passed to git:\n%s", got)
	}
	if strings.Contains(got, "ssh") {
		t.Errorf("clone still mentions ssh:\n%s", got)
	}
}

// A live deployment fetched over HTTPS and failed: "could not read Username for
// 'https://github.com'". git does not read GH_TOKEN — it needs a credential
// helper. Every git call must carry it, not just the clone.
func TestGitCallsCarryTheCredentialHelper(t *testing.T) {
	root := t.TempDir()
	log := filepath.Join(root, "git.log")
	bin := filepath.Join(root, "bin")
	if err := os.MkdirAll(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	// Fake git: records args and env, and pretends every command succeeded.
	script := "#!/bin/sh\nprintf 'ARGS %s\\n' \"$*\" >> " + log + "\nprintf 'TOKEN %s\\n' \"${GH_TOKEN:-unset}\" >> " + log + "\nexit 0\n"
	if err := os.WriteFile(filepath.Join(bin, "git"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	m := New(Options{
		CloneDir:   filepath.Join(root, "clone"),
		WorkRoot:   filepath.Join(root, "work"),
		BaseBranch: "main",
		Token:      "ghs_live_token",
		GitBin:     filepath.Join(bin, "git"),
	})
	// Pretend the clone is already there so EnsureClone goes straight to fetch.
	if err := os.MkdirAll(filepath.Join(m.CloneDir(), ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := m.EnsureClone(context.Background(), "acme/demo"); err != nil {
		t.Fatalf("EnsureClone: %v", err)
	}
	raw, err := os.ReadFile(log)
	if err != nil {
		t.Fatalf("fake git unused: %v", err)
	}
	got := string(raw)
	if !strings.Contains(got, "auth git-credential") {
		t.Errorf("no credential helper was passed to git:\n%s", got)
	}
	if !strings.Contains(got, "TOKEN ghs_live_token") {
		t.Errorf("GH_TOKEN was not in git's environment:\n%s", got)
	}
	// The helper must be persisted in the clone so plain git works for a human.
	if !strings.Contains(got, "config credential.https://github.com.helper") {
		t.Errorf("the clone's local credential helper was not configured:\n%s", got)
	}
}

// Without a token the error must say so, instead of git's "could not read Username".
func TestFetchErrorWithoutTokenExplainsItself(t *testing.T) {
	root := t.TempDir()
	bin := filepath.Join(root, "bin")
	if err := os.MkdirAll(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	script := "#!/bin/sh\ncase \"$*\" in *fetch*) echo 'fatal: could not read Username' >&2; exit 128 ;; *) exit 0 ;; esac\n"
	if err := os.WriteFile(filepath.Join(bin, "git"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	m := New(Options{
		CloneDir: filepath.Join(root, "clone"), WorkRoot: filepath.Join(root, "work"),
		BaseBranch: "main", GitBin: filepath.Join(bin, "git"),
	})
	if err := os.MkdirAll(filepath.Join(m.CloneDir(), ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	err := m.EnsureClone(context.Background(), "acme/demo")
	if err == nil {
		t.Fatal("expected a failure")
	}
	if !strings.Contains(err.Error(), "no token configured") {
		t.Errorf("error should explain the missing token: %v", err)
	}
}

// Inline review comments are only accepted on lines the diff shows, so the hunks
// have to be known: this parses `git diff -U0` into new-side line ranges.
func TestDiffHunks(t *testing.T) {
	m, _ := newManager(t)
	ctx := context.Background()
	if err := m.EnsureClone(ctx, "acme/demo"); err != nil {
		t.Fatal(err)
	}
	path, _, _, err := m.EnsureIssue(ctx, 21)
	if err != nil {
		t.Fatal(err)
	}
	// README.md exists on main with one line; only line 1 can be commented on.
	edited := "hello, changed\n"
	if err := os.WriteFile(filepath.Join(path, "README.md"), []byte(edited), 0o644); err != nil {
		t.Fatal(err)
	}
	// A brand-new file: every one of its lines is part of the diff.
	if err := os.WriteFile(filepath.Join(path, "new.go"), []byte("a\nb\nc\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if ok, err := m.CommitAll(ctx, path, "feat: change readme, add file"); err != nil || !ok {
		t.Fatal(err)
	}

	hunks, err := m.DiffHunks(ctx, path)
	if err != nil {
		t.Fatalf("DiffHunks: %v", err)
	}
	has := func(file string, line int) bool {
		for _, r := range hunks[file] {
			if line >= r.Start && line <= r.End {
				return true
			}
		}
		return false
	}
	if !has("README.md", 1) {
		t.Errorf("the changed line is not commentable: %v", hunks["README.md"])
	}
	if has("README.md", 2) {
		t.Errorf("a line that is not in the diff must not be commentable: %v", hunks["README.md"])
	}
	for _, line := range []int{1, 2, 3} {
		if !has("new.go", line) {
			t.Errorf("new file line %d should be commentable: %v", line, hunks["new.go"])
		}
	}
	if _, ok := hunks["untouched.txt"]; ok {
		t.Error("unchanged files must not appear in the hunks")
	}
}

// publishPullRef makes pull/<n>/head fetchable in the test's bare remote, which is
// how GitHub exposes a pull request's tip.
func publishPullRef(t *testing.T, m *Manager, n int) {
	t.Helper()
	sha := gitOutput(t, m.CloneDir(), "rev-parse", "origin/main")
	// The bare remote is the clone's origin; update the ref there.
	remote := gitOutput(t, m.CloneDir(), "config", "--get", "remote.origin.url")
	runIn(t, remote, "update-ref", "refs/pull/"+strconv.Itoa(n)+"/head", sha)
}

// / gitOutput is runIn, returning the output.
func gitOutput(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	cmd.Env = append(os.Environ(),
		"GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@example.test",
		"GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@example.test",
		"GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_SYSTEM=/dev/null")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

// runErr is runIn with the error returned instead of failing, for the cases where a
// test wants to explain what went wrong itself.
func runErr(t *testing.T, dir string, args ...string) (string, error) {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	cmd.Env = append(os.Environ(),
		"GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@example.test",
		"GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@example.test",
		"GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_SYSTEM=/dev/null")
	out, err := cmd.CombinedOutput()
	return string(out), err
}

// runIn is the suite's git: a fixed identity and no global config, so a developer's
// own ~/.gitconfig cannot change what a test observes.
func runIn(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	cmd.Env = append(os.Environ(),
		"GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@example.test",
		"GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@example.test",
		"GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_SYSTEM=/dev/null")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
}

// A fresh box whose agent user has no ~/.gitconfig must still be able to commit: the
// runner says who it is, instead of inheriting whatever the machine user is called.
func TestCommitAllWorksWithoutAGitIdentity(t *testing.T) {
	m, _ := newManager(t)
	ctx := context.Background()
	if err := m.EnsureClone(ctx, "acme/demo"); err != nil {
		t.Fatal(err)
	}
	dir, _, _, err := m.EnsureIssue(ctx, 11)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "f.txt"), []byte("x\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	// No identity from the environment, and no global config to fall back on: the
	// combination a CI runner has.
	t.Setenv("GIT_AUTHOR_NAME", "")
	t.Setenv("GIT_AUTHOR_EMAIL", "")
	t.Setenv("GIT_COMMITTER_NAME", "")
	t.Setenv("GIT_COMMITTER_EMAIL", "")
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("GIT_CONFIG_SYSTEM", os.DevNull)

	if ok, err := m.CommitAll(ctx, dir, "chore: commit without an identity"); err != nil || !ok {
		t.Fatalf("CommitAll: ok=%v err=%v", ok, err)
	}
	author := strings.TrimSpace(mustGit(t, dir, "log", "-1", "--format=%an <%ae>"))
	if author != "issuewright-test <issuewright-test@users.noreply.github.com>" {
		t.Errorf("commit author = %q, want the configured committer", author)
	}
}

// mustGit is runIn for the cases that need the output.
func mustGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	return gitOutput(t, dir, args...)
}

// The live #51: a human pushed to the bot's branch while its worktree slept, and the
// run ended hours later with a raw non-fast-forward. Fetching on reuse finds it first.
func TestEnsureIssueSyncsWithABranchMovedOnTheRemote(t *testing.T) {
	m, bare := newManager(t)
	ctx := context.Background()
	if err := m.EnsureClone(ctx, "acme/demo"); err != nil {
		t.Fatal(err)
	}
	dir, branch, _, err := m.EnsureIssue(ctx, 51)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "ours.txt"), []byte("x\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runIn(t, dir, "add", "-A")
	runIn(t, dir, "commit", "-qm", "feat: our work")
	runIn(t, dir, "push", "-q", "origin", branch)

	// Someone else pushes on top, through another clone.
	other := filepath.Join(t.TempDir(), "human")
	runIn(t, filepath.Dir(other), "clone", "-q", bare, other)
	runIn(t, other, "checkout", "-q", branch)
	if err := os.WriteFile(filepath.Join(other, "theirs.txt"), []byte("y\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runIn(t, other, "add", "-A")
	runIn(t, other, "commit", "-qm", "human: changed the ci")
	runIn(t, other, "push", "-q", "origin", branch)

	// Reusing the worktree brings our work on top of theirs, before any agent runs.
	if _, _, _, err := m.EnsureIssue(ctx, 51); err != nil {
		t.Fatalf("EnsureIssue: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "theirs.txt")); err != nil {
		t.Errorf("the human's commit was not brought in: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "ours.txt")); err != nil {
		t.Errorf("our work was lost: %v", err)
	}
	log := gitOutput(t, dir, "log", "--oneline", "-2")
	if !strings.Contains(log, "human: changed the ci") {
		t.Errorf("history is not ours-on-top-of-theirs:\n%s", log)
	}
}

// A conflict is reported, not half-applied.
func TestRebaseOntoABrokenMergeIsAborted(t *testing.T) {
	m, bare := newManager(t)
	ctx := context.Background()
	if err := m.EnsureClone(ctx, "acme/demo"); err != nil {
		t.Fatal(err)
	}
	dir, branch, _, err := m.EnsureIssue(ctx, 61)
	if err != nil {
		t.Fatal(err)
	}
	// Our commit, not pushed yet.
	if err := os.WriteFile(filepath.Join(dir, "README.md"), []byte("ours\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runIn(t, dir, "add", "-A")
	runIn(t, dir, "commit", "-qm", "ours")

	// The human edits the same line from the same base and pushes: now the two sides
	// disagree about the same file, which is the case a rebase cannot settle.
	other := filepath.Join(t.TempDir(), "human")
	runIn(t, filepath.Dir(other), "clone", "-q", bare, other)
	runIn(t, other, "checkout", "-q", "-b", branch, "origin/main")
	if err := os.WriteFile(filepath.Join(other, "README.md"), []byte("theirs\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runIn(t, other, "add", "-A")
	runIn(t, other, "commit", "-qm", "theirs")
	runIn(t, other, "push", "-q", "origin", branch)

	err = m.SyncBranch(ctx, dir, branch)
	if err == nil {
		t.Fatal("a conflicting remote move should be reported")
	}
	if !strings.Contains(err.Error(), "README.md") {
		t.Errorf("the error should name the conflicting file: %v", err)
	}
	// The rebase must be undone: no half-applied state, our commit still on top.
	out := gitOutput(t, dir, "status", "--porcelain")
	if strings.Contains(out, "UU") || strings.Contains(out, "AA") {
		t.Errorf("conflicted index left behind: %q", out)
	}
	if got := gitOutput(t, dir, "log", "--oneline", "-1"); !strings.Contains(got, "ours") {
		t.Errorf("history was left rebased: %s", got)
	}
}

// A review worktree remembers what it checked out, so "the PR moved" is not mistaken
// for "someone left work here".
func TestEnsureReviewAdvancesPastItsOwnRecordedBase(t *testing.T) {
	m, _ := newManager(t)
	ctx := context.Background()
	if err := m.EnsureClone(ctx, "acme/demo"); err != nil {
		t.Fatal(err)
	}
	publishPullRef(t, m, 77)
	dir, kept, err := m.EnsureReview(ctx, 77)
	if err != nil {
		t.Fatal(err)
	}
	if kept != "" {
		t.Fatalf("a clean checkout kept something: %s", kept)
	}
	at := gitOutput(t, dir, "rev-parse", "HEAD")

	// The PR moves to a new commit; this worktree is still at the one we recorded.
	work := filepath.Join(t.TempDir(), "pusher")
	remote := gitOutput(t, m.CloneDir(), "config", "--get", "remote.origin.url")
	// Clone the remote itself, so the commit lands where the pull ref points.
	runIn(t, filepath.Dir(work), "clone", "-q", remote, work)
	if err := os.WriteFile(filepath.Join(work, "new.txt"), []byte("n\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runIn(t, work, "add", "-A")
	runIn(t, work, "commit", "-qm", "new head")
	head := gitOutput(t, work, "rev-parse", "HEAD")
	// The object has to exist on the remote before a pull ref can point at it.
	runIn(t, work, "push", "-q", "origin", "HEAD:refs/heads/pr77")
	if out, err := runErr(t, remote, "update-ref", "refs/pull/77/head", head); err != nil {
		t.Fatalf("update-ref on %s: %v\n%s", remote, err, out)
	}

	dir2, kept2, err := m.EnsureReview(ctx, 77)
	if err != nil {
		t.Fatalf("EnsureReview after a move: %v", err)
	}
	if kept2 != "" {
		t.Errorf("a superseded checkout should not be kept: %s", kept2)
	}
	if now := gitOutput(t, dir2, "rev-parse", "HEAD"); now != head {
		t.Errorf("worktree is at %s, want the new head %s (was %s)", now[:7], head[:7], at[:7])
	}
}

// Two live issues kept failing a check that had already been fixed on main, because a
// long-lived branch never merges the base.
func TestMergeBaseBringsInMain(t *testing.T) {
	m, bare := newManager(t)
	ctx := context.Background()
	if err := m.EnsureClone(ctx, "acme/demo"); err != nil {
		t.Fatal(err)
	}
	dir, branch, _, err := m.EnsureIssue(ctx, 90)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "ours.txt"), []byte("x\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runIn(t, dir, "add", "-A")
	runIn(t, dir, "commit", "-qm", "feat: ours")
	runIn(t, dir, "push", "-q", "origin", branch)

	// main moves: a fix lands on the base.
	other := filepath.Join(t.TempDir(), "base")
	runIn(t, filepath.Dir(other), "clone", "-q", bare, other)
	if err := os.WriteFile(filepath.Join(other, "fix.txt"), []byte("fixed\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runIn(t, other, "add", "-A")
	runIn(t, other, "commit", "-qm", "fix: on main")
	runIn(t, other, "push", "-q", "origin", "main")

	merged, conflicts, err := m.MergeBase(ctx, dir)
	if err != nil {
		t.Fatalf("MergeBase: %v", err)
	}
	if !merged || len(conflicts) != 0 {
		t.Fatalf("merged=%v conflicts=%v, want a clean merge", merged, conflicts)
	}
	if _, err := os.Stat(filepath.Join(dir, "fix.txt")); err != nil {
		t.Errorf("main's fix is not in the branch: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "ours.txt")); err != nil {
		t.Errorf("our work was lost: %v", err)
	}
}

func TestMergeBaseReportsConflictsAndUndoesTheMerge(t *testing.T) {
	m, bare := newManager(t)
	ctx := context.Background()
	if err := m.EnsureClone(ctx, "acme/demo"); err != nil {
		t.Fatal(err)
	}
	dir, branch, _, err := m.EnsureIssue(ctx, 91)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "README.md"), []byte("ours\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runIn(t, dir, "add", "-A")
	runIn(t, dir, "commit", "-qm", "ours")
	runIn(t, dir, "push", "-q", "origin", branch)

	other := filepath.Join(t.TempDir(), "base")
	runIn(t, filepath.Dir(other), "clone", "-q", bare, other)
	if err := os.WriteFile(filepath.Join(other, "README.md"), []byte("theirs\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runIn(t, other, "add", "-A")
	runIn(t, other, "commit", "-qm", "theirs")
	runIn(t, other, "push", "-q", "origin", "main")

	merged, conflicts, err := m.MergeBase(ctx, dir)
	if err != nil {
		t.Fatalf("MergeBase: %v", err)
	}
	if merged || len(conflicts) != 1 || conflicts[0] != "README.md" {
		t.Fatalf("merged=%v conflicts=%v, want the conflict reported", merged, conflicts)
	}
	// The merge is undone: the agent resolves conflicts, not the runner.
	if out := gitOutput(t, dir, "status", "--porcelain"); strings.Contains(out, "UU") || strings.Contains(out, "AA") {
		t.Errorf("a conflicted merge was left behind: %q", out)
	}
	if got := gitOutput(t, dir, "log", "--oneline", "-1"); !strings.Contains(got, "ours") {
		t.Errorf("history moved: %s", got)
	}
}
