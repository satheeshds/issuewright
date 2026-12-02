package engine

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/satheeshds/issuewright/internal/brain"
	"github.com/satheeshds/issuewright/internal/config"
	"github.com/satheeshds/issuewright/internal/github"
	"github.com/satheeshds/issuewright/internal/state"
	"github.com/satheeshds/issuewright/internal/workflow"
	"github.com/satheeshds/issuewright/internal/worktree"
	"github.com/satheeshds/issuewright/prompts"

	_ "github.com/satheeshds/issuewright/internal/brain/stub"
	_ "github.com/satheeshds/issuewright/internal/workflow/implement"
	_ "github.com/satheeshds/issuewright/internal/workflow/respond"
	_ "github.com/satheeshds/issuewright/internal/workflow/review"
)

// harness is a repo wired to a fake remote and a fake GitHub.
type harness struct {
	t        *testing.T
	repo     config.Repo
	agent    config.AgentConfig
	gh       *github.Fake
	profile  *config.Profile
	bare     string
	cloneDir string
	logBuf   *bytes.Buffer
}

func gitRun(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	cmd.Env = append(os.Environ(),
		"GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@example.test",
		"GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@example.test",
		"GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_SYSTEM=/dev/null",
		"GIT_TERMINAL_PROMPT=0")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func newHarness(t *testing.T) *harness {
	t.Helper()
	root := t.TempDir()
	bare := filepath.Join(root, "origin.git")
	seed := filepath.Join(root, "seed")
	clone := filepath.Join(root, "agent-clone")

	if err := os.MkdirAll(seed, 0o755); err != nil {
		t.Fatal(err)
	}
	gitRun(t, seed, "init", "-q", "-b", "main")
	if err := os.WriteFile(filepath.Join(seed, "README.md"), []byte("hello\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	// The profile preamble is a committed file in a real repo; committing it here
	// keeps the clone clean, which EnsureClone requires before it advances.
	if err := os.WriteFile(filepath.Join(seed, "AGENT_RULES.md"), []byte("repo rules: be careful\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitRun(t, seed, "add", "-A")
	gitRun(t, seed, "commit", "-qm", "initial")
	gitRun(t, root, "init", "-q", "--bare", bare)
	gitRun(t, bare, "symbolic-ref", "HEAD", "refs/heads/main")
	gitRun(t, seed, "remote", "add", "origin", bare)
	gitRun(t, seed, "push", "-q", "origin", "main")
	gitRun(t, root, "clone", "-q", bare, clone)

	prof := config.Defaults()
	prof.Checks = []config.Check{{Name: "all", Paths: []string{"**"}, Run: []string{"true"}}}
	prof.Protect.WriteDenylist = []string{"db/*.go"}
	prof.Protect.NeverRun = []string{"make db-reset"}
	prof.Protect.SecretPaths = []string{".env", ".env.*"}
	prof.Prompt.PreambleFile = "AGENT_RULES.md"

	h := &harness{
		t: t, bare: bare, cloneDir: clone, gh: github.NewFake(), profile: prof,
		logBuf: &bytes.Buffer{},
		repo: config.Repo{
			Name: "demo", Path: clone, Slug: "acme/demo", Bot: "demo-bot[bot]",
		},
		agent: config.AgentConfig{
			Workroot: filepath.Join(root, "work"), Logdir: filepath.Join(root, "logs"),
			Brain: "stub", Thinking: "high", MaxRunMinutes: 5,
		},
	}
	return h
}

func (h *harness) engine(t *testing.T, drv brain.Driver, opts ...func(*Options)) (*Engine, *bytes.Buffer) {
	t.Helper()
	logBuf := &bytes.Buffer{}
	o := Options{
		Agent: h.agent, Repo: h.repo, GitHub: h.gh, Log: logBuf,
		Driver: drv, Profile: h.profile,
		Now: func() time.Time { return time.Date(2026, 11, 16, 21, 20, 0, 0, time.UTC) },
	}
	for _, f := range opts {
		f(&o)
	}
	e, err := New(o)
	if err != nil {
		t.Fatalf("engine.New: %v", err)
	}
	return e, logBuf
}

func (h *harness) addIssue(number int, title, body string, labels ...string) {
	h.gh.Issues = append(h.gh.Issues, github.Issue{
		Number: number, Title: title, Body: body,
		Labels: labels, Assignees: []string{h.repo.Bot},
	})
}

func TestTickImplementsAnIssueEndToEnd(t *testing.T) {
	h := newHarness(t)
	h.addIssue(12, "Add metrics", "instrument the API")
	e, logs := h.engine(t, &stubDriver{file: prompts.SummaryFile, content: "## What changed\n- added metrics\n"})

	results, err := e.Tick(context.Background())
	if err != nil {
		t.Fatalf("Tick: %v\n%s", err, logs)
	}
	if len(results) != 1 || results[0].State != StateDone {
		t.Fatalf("results = %+v\n%s", results, logs)
	}
	if !strings.Contains(results[0].Detail, "example.test/pr/") {
		t.Errorf("detail should carry the PR URL: %q", results[0].Detail)
	}

	// A branch was pushed and a draft PR opened.
	if len(h.gh.Pushed) != 1 || h.gh.Pushed[0] != "agent/issue-12" {
		t.Fatalf("pushed = %v", h.gh.Pushed)
	}
	if len(h.gh.PRs) != 1 || !h.gh.PRs[0].Draft {
		t.Fatalf("PRs = %+v", h.gh.PRs)
	}
	if !strings.Contains(h.gh.PRs[0].Body, "Closes #12") {
		t.Errorf("PR body must close the issue: %q", h.gh.PRs[0].Body)
	}
	if !strings.Contains(h.gh.PRs[0].Body, "added metrics") {
		t.Errorf("PR body must carry the agent summary: %q", h.gh.PRs[0].Body)
	}
	if !strings.Contains(h.gh.PRs[0].Body, "✅ `all`") {
		t.Errorf("PR body must carry check results: %q", h.gh.PRs[0].Body)
	}

	// Labels and comments tell the human what happened.
	labels := strings.Join(h.gh.Labels[12], ",")
	if !strings.Contains(labels, "agent:done") {
		t.Errorf("labels = %q", labels)
	}
	if len(h.gh.Comments[12]) < 2 {
		t.Errorf("expected a claim comment and a summary: %v", h.gh.Comments[12])
	}

	// The agent's report is never committed.
	files := gitRun(t, h.cloneDir, "ls-tree", "--name-only", "agent/issue-12")
	if strings.Contains(files, prompts.SummaryFile) {
		t.Errorf("SUMMARY.md was committed: %s", files)
	}
	if !strings.Contains(files, "issuewright-stub.txt") {
		t.Errorf("the agent's change is missing from the branch: %s", files)
	}

	// The run log exists and starts with a header.
	logsFiles, err := filepath.Glob(filepath.Join(h.agent.Logdir, "demo", "*.jsonl"))
	if err != nil || len(logsFiles) != 1 {
		t.Fatalf("run logs = %v (%v)", logsFiles, err)
	}
	raw, _ := os.ReadFile(logsFiles[0])
	if !strings.Contains(string(raw), "brain=stub") {
		t.Errorf("run log header = %q", firstLineOf(string(raw)))
	}
}

func TestTickIsIdempotentWhenAlreadyDone(t *testing.T) {
	h := newHarness(t)
	h.addIssue(5, "done already", "body", "agent:done")
	e, logs := h.engine(t, &stubDriver{file: prompts.SummaryFile})

	results, err := e.Tick(context.Background())
	if err != nil {
		t.Fatalf("Tick: %v\n%s", err, logs)
	}
	if len(results) != 1 || results[0].State != StateSkipped {
		t.Fatalf("results = %+v", results)
	}
	if len(h.gh.Pushed) != 0 {
		t.Error("nothing should be pushed for a done issue")
	}
}

func TestBlockedRunLabelsCommentsUnassignsAndDoesNotRetry(t *testing.T) {
	h := newHarness(t)
	h.addIssue(7, "will fail", "body")
	e, logs := h.engine(t, &stubDriver{fail: true})

	results, err := e.Tick(context.Background())
	if err != nil {
		t.Fatalf("Tick: %v\n%s", err, logs)
	}
	if len(results) != 1 || results[0].State != StateBlocked {
		t.Fatalf("results = %+v\n%s", results, logs)
	}
	if !strings.Contains(strings.Join(h.gh.Labels[7], ","), "agent:blocked") {
		t.Errorf("labels = %v", h.gh.Labels[7])
	}
	if len(h.gh.Comments[7]) == 0 {
		t.Error("a blocked run must say why")
	}
	if len(h.gh.Assignees[7]) != 0 {
		t.Errorf("the bot should be unassigned so it is not retried: %v", h.gh.Assignees[7])
	}
	if len(h.gh.Pushed) != 0 {
		t.Errorf("a failed run pushed something: %v", h.gh.Pushed)
	}

	// Second tick: the blocked label keeps it quiet (discovery reads the issue's
	// labels, not the fake's record of label actions).
	h.gh.Issues[0].Labels = []string{"agent:blocked"}
	h.gh.Labels[7] = append(h.gh.Labels[7], "agent:blocked")
	h.gh.Issues[0].Assignees = []string{h.repo.Bot}
	results, err = e.Tick(context.Background())
	if err != nil {
		t.Fatalf("second Tick: %v", err)
	}
	for _, r := range results {
		if r.State == StateBlocked && r.Number == 7 {
			t.Error("a blocked job was retried without human action")
		}
	}
}

func TestDenylistedWriteBlocks(t *testing.T) {
	h := newHarness(t)
	h.addIssue(11, "touch generated", "body")
	e, logs := h.engine(t, &stubDriver{file: "db/gen.go", content: "hand written\n"})

	results, err := e.Tick(context.Background())
	if err != nil {
		t.Fatalf("Tick: %v\n%s", err, logs)
	}
	if results[0].State != StateBlocked || !strings.Contains(results[0].Detail, "forbids") {
		t.Fatalf("results = %+v", results)
	}
	if len(h.gh.Pushed) != 1 {
		// The work is preserved on the branch, but no PR is opened and the issue
		// is labelled blocked.
		t.Logf("pushed = %v (work preservation)", h.gh.Pushed)
	}
	if len(h.gh.PRs) != 0 {
		t.Errorf("a forbidden change must not open a PR: %+v", h.gh.PRs)
	}
}

func TestForbiddenCommandInRunLogBlocks(t *testing.T) {
	h := newHarness(t)
	h.addIssue(12, "runs migrate", "body")
	e, logs := h.engine(t, &toolCallDriver{command: "make db-reset && echo done"})

	results, err := e.Tick(context.Background())
	if err != nil {
		t.Fatalf("Tick: %v\n%s", err, logs)
	}
	if results[0].State != StateBlocked || !strings.Contains(results[0].Detail, "make db-reset") {
		t.Fatalf("results = %+v", results)
	}
	if len(h.gh.PRs) != 0 {
		t.Error("no PR should be opened for a never_run violation")
	}
}

func TestReviewWorkflowCannotWrite(t *testing.T) {
	h := newHarness(t)
	h.gh.PRs = []github.PR{{Number: 7, Title: "Add metrics", HeadRef: "agent/issue-7", BaseRef: "main"}}

	// Give the review worktree something to check out.
	dir := filepath.Join(h.agent.Workroot, "demo", "issue-7")
	gitRun(t, h.cloneDir, "worktree", "add", "-q", "-b", "agent/issue-7", dir, "origin/main")
	if err := os.WriteFile(filepath.Join(dir, "pr.txt"), []byte("x\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitRun(t, dir, "add", "-A")
	gitRun(t, dir, "commit", "-qm", "feat: pr work")
	gitRun(t, dir, "push", "-q", "origin", "agent/issue-7")
	sha := gitRun(t, dir, "rev-parse", "HEAD")
	gitRun(t, h.bare, "update-ref", "refs/pull/7/head", sha)

	h.gh.ReviewRequests = []int{7}
	e, logs := h.engine(t, &stubDriver{file: prompts.ReviewFile, content: "## Summary\nlooks fine\n"})
	results, err := e.Tick(context.Background())
	if err != nil {
		t.Fatalf("Tick: %v\n%s", err, logs)
	}
	if len(results) != 1 || results[0].Workflow != "review" || results[0].State != StateDone {
		t.Fatalf("results = %+v\n%s", results, logs)
	}
	if len(h.gh.Pushed) != 0 {
		t.Fatalf("a reviewer pushed: %v", h.gh.Pushed)
	}
	if len(h.gh.PRs) != 1 {
		t.Errorf("a reviewer created a PR: %+v", h.gh.PRs)
	}
	body := strings.Join(h.gh.Reviews[7], "\n")
	if !strings.Contains(body, "looks fine") {
		t.Errorf("review body = %q", body)
	}
	if !strings.Contains(body, "✅ `all`") {
		t.Errorf("review must report the read-only checks it ran: %q", body)
	}
	// The lifecycle labels move, and nothing else: no agent:done on a PR, no push.
	labels := strings.Join(h.gh.Labels[7], ",")
	if !strings.Contains(labels, "review:done") {
		t.Errorf("review should mark itself done: %q", labels)
	}
	if strings.Contains(labels, "review:in-progress") {
		t.Errorf("the in-progress label was left behind: %q", labels)
	}
	if strings.Contains(labels, "agent:done") {
		t.Errorf("a review must not mark an issue done: %q", labels)
	}
}

func TestDryRunChangesNothing(t *testing.T) {
	h := newHarness(t)
	h.addIssue(21, "dry", "body")
	e, logs := h.engine(t, &stubDriver{}, func(o *Options) {
		o.DryRun = true
		o.Verbose = true
	})

	results, err := e.Tick(context.Background())
	if err != nil {
		t.Fatalf("Tick: %v\n%s", err, logs)
	}
	if len(results) != 1 || results[0].State != StatePlanned {
		t.Fatalf("results = %+v", results)
	}
	// Only discovery: no labels, comments, pushes or PRs.
	for _, call := range h.gh.Calls {
		for _, write := range []string{"add-label", "remove-label", "comment", "push", "create-pr", "ensure-label", "review "} {
			if strings.HasPrefix(call, write) {
				t.Errorf("dry run wrote to GitHub: %v", h.gh.Calls)
			}
		}
	}
	if len(h.gh.Pushed) != 0 || len(h.gh.PRs) != 0 {
		t.Error("dry run published something")
	}
	if !strings.Contains(logs.String(), "repo rules: be careful") {
		t.Error("--verbose should print the resolved prompt")
	}
	if !strings.Contains(results[0].Detail, "brain=stub") {
		t.Errorf("dry run detail = %q", results[0].Detail)
	}
}

func TestResumeUsesContinueOnSecondRun(t *testing.T) {
	h := newHarness(t)
	h.addIssue(30, "half done", "body")

	// First run: fails, leaving work committed on the branch.
	e, _ := h.engine(t, &stubDriver{fail: true})
	if results, err := e.Tick(context.Background()); err != nil || results[0].State != StateBlocked {
		t.Fatalf("first tick = %+v %v", results, err)
	}
	// A human re-assigns; the claim is stale, so clear it and drop the label.
	if err := state.New(filepath.Join(filepath.Dir(h.agent.Workroot), "state")).DeleteClaim("demo", "implement", 30); err != nil {
		t.Fatal(err)
	}
	h.gh.Labels[30] = nil
	h.gh.Issues[0].Assignees = []string{h.repo.Bot}
	h.gh.Assignees[30] = nil

	drv := &stubDriver{file: prompts.SummaryFile, content: "## What changed\n- finished\n"}
	e2, logs := h.engine(t, drv)
	results, err := e2.Tick(context.Background())
	if err != nil {
		t.Fatalf("second tick: %v\n%s", err, logs)
	}
	if results[0].State != StateDone {
		t.Fatalf("results = %+v\n%s", results, logs)
	}
	if !drv.sawContinue {
		t.Error("the second run should have continued the previous session (-c)")
	}
	if !strings.Contains(drv.sawPrompt, "Continue and finish") {
		t.Errorf("resume prompt = %q", firstLineOf(drv.sawPrompt))
	}
}

func TestStatusReportsPendingAndClaims(t *testing.T) {
	h := newHarness(t)
	h.addIssue(41, "pending work", "body")
	e, _ := h.engine(t, &stubDriver{})

	rows, err := e.Status(context.Background())
	if err != nil {
		t.Fatalf("Status: %v", err)
	}
	if len(rows) != 1 || rows[0].State != "pending" || rows[0].Number != 41 {
		t.Fatalf("rows = %+v", rows)
	}
	if rows[0].Detail != "pending work" {
		t.Errorf("detail should show the title: %q", rows[0].Detail)
	}
}

func TestLockPreventsOverlappingTicks(t *testing.T) {
	h := newHarness(t)
	h.addIssue(50, "first", "body")
	e, _ := h.engine(t, &stubDriver{})

	store := state.New(filepath.Join(filepath.Dir(h.agent.Workroot), "state"))
	held, err := store.TryLock("demo")
	if err != nil {
		t.Fatal(err)
	}
	defer held.Release()

	results, err := e.Tick(context.Background())
	if err != nil {
		t.Fatalf("Tick: %v", err)
	}
	if len(results) != 0 {
		t.Errorf("a locked repo must not dispatch: %+v", results)
	}
}

// --- test drivers ---------------------------------------------------------

// stubDriver writes one artifact file (like the stub brain) and records the spec.
type stubDriver struct {
	file        string
	content     string
	fail        bool
	sawContinue bool
	sawPrompt   string
	sawWorkdir  string
	sawModel    string
	sawModels   []string
	sawThinking string
	brainText   string
	editFile    string
	editContent string
	// script runs inside the worktree before anything else, for tests that need a
	// generated file (or a commit) to exist as the agent would have left it.
	script string
	// afterRun runs after the agent's work, to simulate the world changing under it
	// (a push to the same branch, a label moved by a human).
	afterRun func()
}

func (d *stubDriver) Name() string { return "stub" }
func (d *stubDriver) Caps() brain.Caps {
	return brain.Caps{Resume: true, Model: true, Thinking: true}
}

func (d *stubDriver) Run(ctx context.Context, spec brain.Spec, log io.Writer) (brain.Result, error) {
	d.sawContinue, d.sawPrompt, d.sawWorkdir = spec.Continue, spec.Prompt, spec.Workdir
	d.sawModel, d.sawThinking = spec.Model, spec.Thinking
	d.sawModels = append(d.sawModels, spec.Model)
	if d.content != "" || d.file != "" {
		target := filepath.Join(spec.Workdir, d.file)
		if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
			return brain.Result{Driver: "stub"}, err
		}
		if err := os.WriteFile(target, []byte(d.content), 0o644); err != nil {
			return brain.Result{Driver: "stub"}, err
		}
	}
	if d.script != "" {
		cmd := exec.Command("sh", "-c", d.script)
		cmd.Dir = spec.Workdir
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@example.test",
			"GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@example.test",
			"GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_SYSTEM=/dev/null")
		if out, err := cmd.CombinedOutput(); err != nil {
			return brain.Result{Driver: "stub"}, fmt.Errorf("script: %v: %s", err, out)
		}
	}
	if d.editFile != "" {
		if err := os.WriteFile(filepath.Join(spec.Workdir, d.editFile), []byte(d.editContent), 0o644); err != nil {
			return brain.Result{Driver: "stub"}, err
		}
	}
	// Always a source change, so the branch differs from the base and checks have
	// something to select; the artifact above is the agent's report.
	if d.file != "issuewright-stub.txt" {
		if err := os.WriteFile(filepath.Join(spec.Workdir, "issuewright-stub.txt"), []byte("work\n"), 0o644); err != nil {
			return brain.Result{Driver: "stub"}, err
		}
	}
	if d.afterRun != nil {
		d.afterRun()
	}
	text := d.brainText
	if text == "" {
		text = "stub done"
	}
	io.WriteString(log, `{"type":"message_end","message":{"content":[{"type":"text","text":"`+text+`"}]}}`+"\n")
	if d.fail {
		return brain.Result{Driver: "stub", ExitCode: 1}, os.ErrDeadlineExceeded
	}
	return brain.Result{Driver: "stub", Summary: text}, nil
}

// toolCallDriver emits a JSONL event claiming the agent ran a command.
type toolCallDriver struct {
	command string
}

func (d *toolCallDriver) Name() string     { return "stub" }
func (d *toolCallDriver) Caps() brain.Caps { return brain.Caps{Resume: true} }
func (d *toolCallDriver) Run(ctx context.Context, spec brain.Spec, log io.Writer) (brain.Result, error) {
	raw, _ := json.Marshal(map[string]any{
		"type":     "tool_execution_start",
		"toolName": "bash",
		"args":     map[string]string{"command": d.command},
	})
	log.Write(append(raw, '\n'))
	if err := os.WriteFile(filepath.Join(spec.Workdir, "issuewright-stub.txt"), []byte("work\n"), 0o644); err != nil {
		return brain.Result{}, err
	}
	if err := os.WriteFile(filepath.Join(spec.Workdir, prompts.SummaryFile), []byte("## What changed\n- x\n"), 0o644); err != nil {
		return brain.Result{}, err
	}
	return brain.Result{Driver: "stub"}, nil
}

var _ = worktree.New
var _ = workflow.Names

func firstLineOf(s string) string {
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		return s[:i]
	}
	return s
}

// The check runner writes to the same log as the brain. Closing that file before
// the checks run SIGPIPEs them (real failure seen on the box: `go test` exit 141),
// so the log must survive the whole job.
func TestChecksDoNotSIGPIPEOnTheRunLog(t *testing.T) {
	h := newHarness(t)
	h.addIssue(60, "checks must run after the brain", "body")
	h.profile.Checks = []config.Check{{Name: "noisy", Paths: []string{"**"},
		Run: []string{`for i in $(seq 1 200); do echo "line $i of output"; done`}}}

	e, logs := h.engine(t, &stubDriver{file: prompts.SummaryFile, content: "## What changed\n- x\n"})
	results, err := e.Tick(context.Background())
	if err != nil {
		t.Fatalf("Tick: %v\n%s", err, logs)
	}
	if results[0].State != StateDone {
		t.Fatalf("a noisy check must still pass: %+v\n%s", results, logs)
	}
	if !strings.Contains(h.gh.PRs[0].Body, "✅ `noisy`") {
		t.Errorf("check result missing from the PR body: %q", h.gh.PRs[0].Body)
	}
}

// A resumed run often writes no SUMMARY.md. The PR body must then use the
// brain's own final message — never a canned template, and never a stray issue
// reference (a real pilot produced a body starting with "Closes #0").
func TestPRBodyWithoutSummaryUsesBrainText(t *testing.T) {
	h := newHarness(t)
	h.addIssue(70, "no summary", "body")
	drv := &stubDriver{brainText: "Implemented the tests and committed them."}

	e, logs := h.engine(t, drv)
	if _, err := e.Tick(context.Background()); err != nil {
		t.Fatalf("Tick: %v\n%s", err, logs)
	}
	body := h.gh.PRs[0].Body
	if strings.Contains(body, "Closes #0") {
		t.Errorf("PR body contains a placeholder issue reference:\n%s", body)
	}
	if !strings.Contains(body, "Implemented the tests and committed them.") {
		t.Errorf("PR body should carry the brain's final message:\n%s", body)
	}
	if !strings.Contains(body, "Closes #70") {
		t.Errorf("PR body must close the real issue:\n%s", body)
	}
	if n := strings.Count(body, "Closes #70"); n != 1 {
		t.Errorf("Closes appears %d times:\n%s", n, body)
	}
}

// A real pilot ran with the previous profile: the clone had been advanced to the
// merged profile, but the engine had loaded the profile before the sync. The
// profile must be re-read after the clone moves.
func TestProfileIsReloadedAfterTheCloneAdvances(t *testing.T) {
	h := newHarness(t)
	h.addIssue(80, "profile moved under us", "body")

	// No injected profile: the engine must read .agent/agent.yaml from the clone.
	profilePath := filepath.Join(h.cloneDir, config.ProfileDir, config.ProfileFile)
	if err := os.MkdirAll(filepath.Dir(profilePath), 0o755); err != nil {
		t.Fatal(err)
	}
	writeProfile := func(name string, run string, advisory bool) {
		body := "version: 1\nchecks:\n  - name: " + name + "\n    paths: [\"**\"]\n    run: [\"" + run + "\"]\n"
		if advisory {
			body += "    advisory: true\n"
		}
		if err := os.WriteFile(profilePath, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	writeProfile("old-check", "true", false)
	// The clone must not look dirty, or EnsureClone refuses to advance it.
	gitRun(t, h.cloneDir, "add", "-A")
	gitRun(t, h.cloneDir, "commit", "-qm", "profile: old check")
	gitRun(t, h.cloneDir, "push", "-q", "origin", "HEAD:main")

	o := Options{Agent: h.agent, Repo: h.repo, GitHub: h.gh, Log: io.Discard,
		Driver: &stubDriver{file: prompts.SummaryFile, content: "## What changed\n- x\n"}}
	e, err := New(o)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if got := e.Profile().Checks[0].Name; got != "old-check" {
		t.Fatalf("initial profile = %q", got)
	}

	// The base branch moves on: the new check is advisory and named differently.
	writeProfile("new-check", "echo newer", true)
	gitRun(t, h.cloneDir, "add", "-A")
	gitRun(t, h.cloneDir, "commit", "-qm", "profile: new check")
	gitRun(t, h.cloneDir, "push", "-q", "origin", "HEAD:main")

	if _, err := e.Tick(context.Background()); err != nil {
		t.Fatalf("Tick: %v", err)
	}
	if got := e.Profile().Checks[0].Name; got != "new-check" {
		t.Fatalf("profile was not reloaded: %q", got)
	}
	if len(h.gh.PRs) != 1 {
		t.Fatalf("no PR: %+v", h.gh.Calls)
	}
	if !strings.Contains(h.gh.PRs[0].Body, "`new-check`") {
		t.Errorf("the new check did not run:\n%s", h.gh.PRs[0].Body)
	}
}

// Label mode must not require assignment: on a real repo the App bot could not be
// assigned ("Bot does not have access to the repository"), and the label is the
// only workable trigger.
func TestLabelPickupWorksWithoutAnAssignee(t *testing.T) {
	h := newHarness(t)
	h.profile.Issue.Pickup = "label"
	h.profile.Issue.ForceLabel = "agent:go"
	// The issue is labelled but assigned to nobody.
	h.gh.Issues = append(h.gh.Issues, github.Issue{
		Number: 90, Title: "labelled work", Body: "body", Labels: []string{"agent:go"},
	})

	e, logs := h.engine(t, &stubDriver{file: prompts.SummaryFile, content: "## What changed\n- x\n"})
	results, err := e.Tick(context.Background())
	if err != nil {
		t.Fatalf("Tick: %v\n%s", err, logs)
	}
	if len(results) != 1 || results[0].Number != 90 || results[0].State != StateDone {
		t.Fatalf("results = %+v\n%s", results, logs)
	}
	if len(h.gh.CallsMatching("list-labeled acme/demo agent:go")) != 1 {
		t.Errorf("label pickup should query by label: %v", h.gh.Calls)
	}
	if len(h.gh.CallsMatching("list-assigned")) != 0 {
		t.Errorf("label pickup must not depend on assignees: %v", h.gh.Calls)
	}
}

// In assignee mode an unlabelled, assigned issue still works.
func TestAssigneePickupStillWorks(t *testing.T) {
	h := newHarness(t)
	h.addIssue(91, "assigned work", "body")
	e, logs := h.engine(t, &stubDriver{file: prompts.SummaryFile, content: "## What changed\n- x\n"})
	results, err := e.Tick(context.Background())
	if err != nil {
		t.Fatalf("Tick: %v\n%s", err, logs)
	}
	if len(results) != 1 || results[0].State != StateDone {
		t.Fatalf("results = %+v\n%s", results, logs)
	}
	if len(h.gh.CallsMatching("list-assigned")) != 1 {
		t.Errorf("assignee mode should query by assignee: %v", h.gh.Calls)
	}
}

// A label on one issue can pick the model for that run, without changing the
// repo's default for everything else.
func TestLabelsChooseTheModelForOneRun(t *testing.T) {
	h := newHarness(t)
	h.agent.Model = "provider/default"
	h.addIssue(100, "needs a stronger model", "body", "model:provider/strong")
	drv := &stubDriver{file: prompts.SummaryFile, content: "## What changed\n- x\n"}

	e, logs := h.engine(t, drv)
	if _, err := e.Tick(context.Background()); err != nil {
		t.Fatalf("Tick: %v\n%s", err, logs)
	}
	if drv.sawModel != "provider/strong" {
		t.Errorf("model = %q, want the label's", drv.sawModel)
	}
	if !strings.Contains(h.gh.PRs[0].Body, "provider/strong") {
		t.Errorf("the PR body should name the model used? (brain attribution)\n%s", h.gh.PRs[0].Body)
	}
}

func TestLabelsChooseThinkingAndFallBackWhenInvalid(t *testing.T) {
	h := newHarness(t)
	h.agent.Thinking = "high"
	h.addIssue(101, "low effort", "body", "thinking:low")
	drv := &stubDriver{file: prompts.SummaryFile, content: "## What changed\n- x\n"}
	e, logs := h.engine(t, drv)
	if _, err := e.Tick(context.Background()); err != nil {
		t.Fatalf("Tick: %v\n%s", err, logs)
	}
	if drv.sawThinking != "low" {
		t.Errorf("thinking = %q, want low", drv.sawThinking)
	}

	// An unknown level must not stop the run: it is ignored and reported.
	h2 := newHarness(t)
	h2.agent.Thinking = "high"
	h2.addIssue(102, "typo in a label", "body", "thinking:ultra")
	drv2 := &stubDriver{file: prompts.SummaryFile, content: "## What changed\n- x\n"}
	e2, logs2 := h2.engine(t, drv2)
	if _, err := e2.Tick(context.Background()); err != nil {
		t.Fatalf("Tick: %v\n%s", err, logs2)
	}
	if drv2.sawThinking != "high" {
		t.Errorf("thinking = %q, want the configured fallback", drv2.sawThinking)
	}
	if !strings.Contains(logs2.String(), "ignoring thinking label") {
		t.Errorf("the ignored label should be reported:\n%s", logs2.String())
	}
}

func TestCommandLineFlagBeatsTheLabel(t *testing.T) {
	h := newHarness(t)
	h.agent.Model = "provider/default"
	h.addIssue(103, "flag wins", "body", "model:provider/from-label")
	drv := &stubDriver{file: prompts.SummaryFile, content: "## What changed\n- x\n"}
	e, logs := h.engine(t, drv, func(o *Options) {
		o.Override = config.Overrides{Model: "provider/from-flag"}
	})
	if _, err := e.Tick(context.Background()); err != nil {
		t.Fatalf("Tick: %v\n%s", err, logs)
	}
	if drv.sawModel != "provider/from-flag" {
		t.Errorf("model = %q, want the flag", drv.sawModel)
	}
}

func TestUnknownBrainLabelIsIgnored(t *testing.T) {
	h := newHarness(t)
	h.addIssue(104, "bad brain label", "body", "brain:nope")
	drv := &stubDriver{file: prompts.SummaryFile, content: "## What changed\n- x\n"}
	e, logs := h.engine(t, drv)
	if _, err := e.Tick(context.Background()); err != nil {
		t.Fatalf("Tick: %v\n%s", err, logs)
	}
	if !strings.Contains(logs.String(), "ignoring brain label") {
		t.Errorf("an unknown brain should be reported:\n%s", logs.String())
	}
	if len(h.gh.PRs) != 1 {
		t.Error("the run should still have published")
	}
}

// On a repo where GitHub refuses to request review from the App bot ("Could not
// resolve user with login"), the label is the only automatable trigger.
func TestReviewStartsFromALabelOnThePR(t *testing.T) {
	h := newHarness(t)
	h.gh.PRs = []github.PR{{
		Number: 8, Title: "some work", HeadRef: "agent/issue-8", BaseRef: "main",
		HeadRefOID: "sha1111", Labels: []string{"review:go"},
	}}
	dir := filepath.Join(h.agent.Workroot, "demo", "issue-8")
	gitRun(t, h.cloneDir, "worktree", "add", "-q", "-b", "agent/issue-8", dir, "origin/main")
	if err := os.WriteFile(filepath.Join(dir, "f.txt"), []byte("x\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitRun(t, dir, "add", "-A")
	gitRun(t, dir, "commit", "-qm", "feat: work")
	gitRun(t, dir, "push", "-q", "origin", "agent/issue-8")
	sha := gitRun(t, dir, "rev-parse", "HEAD")
	gitRun(t, h.bare, "update-ref", "refs/pull/8/head", sha)

	e, logs := h.engine(t, &stubDriver{file: prompts.ReviewFile, content: "## Summary\nfine\n"})
	results, err := e.Tick(context.Background())
	if err != nil {
		t.Fatalf("Tick: %v\n%s", err, logs)
	}
	if len(results) != 1 || results[0].Workflow != "review" || results[0].State != StateDone {
		t.Fatalf("results = %+v\n%s", results, logs)
	}
	if len(h.gh.Reviews[8]) != 1 {
		t.Errorf("no review posted: %v", h.gh.Calls)
	}
	if len(h.gh.Pushed) != 0 {
		t.Errorf("a reviewer pushed: %v", h.gh.Pushed)
	}
}

// The label stays on the PR, so the next tick must not review the same commit
// again — and a new commit must be reviewed.
func TestReviewSkipsTheSameRevisionAndRepeatsOnNewOnes(t *testing.T) {
	h := newHarness(t)
	h.gh.PRs = []github.PR{{
		Number: 9, Title: "work", HeadRef: "agent/issue-9", BaseRef: "main",
		HeadRefOID: "sha2222",
	}}
	h.gh.ReviewRequests = []int{9}
	dir := filepath.Join(h.agent.Workroot, "demo", "issue-9")
	gitRun(t, h.cloneDir, "worktree", "add", "-q", "-b", "agent/issue-9", dir, "origin/main")
	os.WriteFile(filepath.Join(dir, "f.txt"), []byte("x\n"), 0o644)
	gitRun(t, dir, "add", "-A")
	gitRun(t, dir, "commit", "-qm", "feat: work")
	gitRun(t, dir, "push", "-q", "origin", "agent/issue-9")
	sha := gitRun(t, dir, "rev-parse", "HEAD")
	gitRun(t, h.bare, "update-ref", "refs/pull/9/head", sha)
	h.gh.PRs[0].HeadRefOID = sha

	drv := &stubDriver{file: prompts.ReviewFile, content: "## Summary\nfine\n"}
	e, logs := h.engine(t, drv)
	if _, err := e.Tick(context.Background()); err != nil {
		t.Fatalf("first Tick: %v\n%s", err, logs)
	}
	if len(h.gh.Reviews[9]) != 1 {
		t.Fatalf("first review missing: %v", h.gh.Calls)
	}

	// Same head commit, another tick.
	results, err := e.Tick(context.Background())
	if err != nil {
		t.Fatalf("second Tick: %v", err)
	}
	if len(h.gh.Reviews[9]) != 1 {
		t.Errorf("the same revision was reviewed twice: %v", h.gh.Calls)
	}
	if len(results) != 1 || results[0].State != StateSkipped {
		t.Errorf("results = %+v", results)
	}

	// A new commit on the PR must be reviewed.
	h.gh.PRs[0].HeadRefOID = "sha3333"
	if _, err := e.Tick(context.Background()); err != nil {
		t.Fatalf("third Tick: %v", err)
	}
	if len(h.gh.Reviews[9]) != 2 {
		t.Errorf("a new revision was not reviewed: %v", h.gh.Calls)
	}
}

// The reviewer and the author are allowed to be different models.
func TestReviewCanUseADifferentModelThanImplement(t *testing.T) {
	h := newHarness(t)
	h.agent.Model = "provider/author"
	h.profile.Workflows["review"] = config.WorkflowSettings{
		Brain: config.BrainSettings{Model: "provider/reviewer"},
	}
	h.addIssue(110, "author work", "body")
	h.gh.PRs = []github.PR{{
		Number: 11, Title: "work", HeadRef: "agent/issue-11", BaseRef: "main",
		HeadRefOID: "sha11", Labels: []string{"review:go"},
	}}
	dir := filepath.Join(h.agent.Workroot, "demo", "issue-11")
	gitRun(t, h.cloneDir, "worktree", "add", "-q", "-b", "agent/issue-11", dir, "origin/main")
	os.WriteFile(filepath.Join(dir, "f.txt"), []byte("x\n"), 0o644)
	gitRun(t, dir, "add", "-A")
	gitRun(t, dir, "commit", "-qm", "feat: work")
	gitRun(t, dir, "push", "-q", "origin", "agent/issue-11")
	sha := gitRun(t, dir, "rev-parse", "HEAD")
	gitRun(t, h.bare, "update-ref", "refs/pull/11/head", sha)
	h.gh.PRs[0].HeadRefOID = sha

	drv := &stubDriver{file: prompts.SummaryFile, content: "## What changed\n- x\n"}
	e, logs := h.engine(t, drv)
	if _, err := e.Tick(context.Background()); err != nil {
		t.Fatalf("Tick: %v\n%s", err, logs)
	}
	// Two runs: the implement job, then the review job.
	if len(h.gh.Reviews[11]) != 1 {
		t.Fatalf("no review: %v", h.gh.Calls)
	}
	// Review is scheduled before implement, so the reviewer's model comes first.
	if len(drv.sawModels) != 2 {
		t.Fatalf("expected two runs (review, implement), got %v", drv.sawModels)
	}
	if drv.sawModels[0] != "provider/reviewer" {
		t.Errorf("the review used %q, want the review model", drv.sawModels[0])
	}
	if drv.sawModels[1] != "provider/author" {
		t.Errorf("the implement run used %q, want the repo model", drv.sawModels[1])
	}
	if !strings.Contains(logs.String(), "provider/reviewer") {
		t.Errorf("the review model should be visible in the log:\n%s", logs.String())
	}
}

// Regression: a PR listed by label whose JSON omits labels (the client used to
// drop them) must still trigger the review, because discovery already proved the
// label is there.
func TestReviewTriggersEvenIfTheClientOmitsLabels(t *testing.T) {
	h := newHarness(t)
	h.gh.PRs = []github.PR{{
		Number: 12, Title: "work", HeadRef: "agent/issue-12", BaseRef: "main",
		HeadRefOID: "sha12", Labels: []string{"review:go"},
	}}
	dir := filepath.Join(h.agent.Workroot, "demo", "issue-12")
	gitRun(t, h.cloneDir, "worktree", "add", "-q", "-b", "agent/issue-12", dir, "origin/main")
	os.WriteFile(filepath.Join(dir, "f.txt"), []byte("x\n"), 0o644)
	gitRun(t, dir, "add", "-A")
	gitRun(t, dir, "commit", "-qm", "feat: work")
	gitRun(t, dir, "push", "-q", "origin", "agent/issue-12")
	sha := gitRun(t, dir, "rev-parse", "HEAD")
	gitRun(t, h.bare, "update-ref", "refs/pull/12/head", sha)
	h.gh.PRs[0].HeadRefOID = sha

	e, logs := h.engine(t, &stubDriver{file: prompts.ReviewFile, content: "## Summary\nfine\n"})
	if _, err := e.Tick(context.Background()); err != nil {
		t.Fatalf("Tick: %v\n%s", err, logs)
	}
	if len(h.gh.Reviews[12]) != 1 {
		t.Errorf("no review posted: %v", h.gh.Calls)
	}
}

// Review comments land on the lines they name, not in one summary — and a finding
// that cannot be placed still reaches the human, in the body.
func TestReviewPostsInlineComments(t *testing.T) {
	h := newHarness(t)
	h.gh.PRs = []github.PR{{
		Number: 13, Title: "work", HeadRef: "agent/issue-13", BaseRef: "main",
		HeadRefOID: "sha13", Labels: []string{"review:go"},
	}}
	dir := filepath.Join(h.agent.Workroot, "demo", "issue-13")
	gitRun(t, h.cloneDir, "worktree", "add", "-q", "-b", "agent/issue-13", dir, "origin/main")
	// README.md already exists on main: only the line we change is commentable.
	if err := os.WriteFile(filepath.Join(dir, "README.md"), []byte("changed line\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitRun(t, dir, "add", "-A")
	gitRun(t, dir, "commit", "-qm", "docs: change the readme")
	gitRun(t, dir, "push", "-q", "origin", "agent/issue-13")
	sha := gitRun(t, dir, "rev-parse", "HEAD")
	gitRun(t, h.bare, "update-ref", "refs/pull/13/head", sha)
	h.gh.PRs[0].HeadRefOID = sha

	review := `---
title: one-line readme change
findings:
  - severity: blocking
    path: README.md
    line: 1
    message: this loses the greeting
  - severity: non-blocking
    path: README.md
    line: 99
    message: a line that is not in the diff
  - severity: question
    path: untouched.go
    line: 3
    message: about a file this PR does not touch
---
## Summary
Small, but the greeting matters.
`
	e, logs := h.engine(t, &stubDriver{file: prompts.ReviewFile, content: review})
	if _, err := e.Tick(context.Background()); err != nil {
		t.Fatalf("Tick: %v\n%s", err, logs)
	}

	inline := h.gh.InlineComments[13]
	if len(inline) != 2 {
		t.Fatalf("inline comments = %+v", inline)
	}
	if inline[0].Path != "README.md" || inline[0].Line != 1 {
		t.Errorf("first inline comment = %+v", inline[0])
	}
	if !strings.Contains(inline[0].Body, "[blocking]") || !strings.Contains(inline[0].Body, "loses the greeting") {
		t.Errorf("inline body = %q", inline[0].Body)
	}
	// Line 99 is in the diff's file but not on a changed line: file-level comment.
	if inline[1].Path != "README.md" || inline[1].Line != 0 {
		t.Errorf("off-diff line should attach to the file: %+v", inline[1])
	}

	body := strings.Join(h.gh.Reviews[13], "\n")
	if !strings.Contains(body, "1 blocking, 1 non-blocking, 1 question") {
		t.Errorf("body should lead with the counts:\n%s", body)
	}
	if !strings.Contains(body, "untouched.go") || !strings.Contains(body, "does not touch") {
		t.Errorf("a finding for an untouched file must reach the body:\n%s", body)
	}
	if !strings.Contains(body, "Small, but the greeting matters.") {
		t.Errorf("the prose body was lost:\n%s", body)
	}
}

// A reviewer that ignores the format must still produce a review.
func TestReviewWithoutFrontMatterStillPosts(t *testing.T) {
	h := newHarness(t)
	h.gh.PRs = []github.PR{{
		Number: 14, Title: "work", HeadRef: "agent/issue-14", BaseRef: "main",
		HeadRefOID: "sha14", Labels: []string{"review:go"},
	}}
	dir := filepath.Join(h.agent.Workroot, "demo", "issue-14")
	gitRun(t, h.cloneDir, "worktree", "add", "-q", "-b", "agent/issue-14", dir, "origin/main")
	os.WriteFile(filepath.Join(dir, "f.txt"), []byte("x\n"), 0o644)
	gitRun(t, dir, "add", "-A")
	gitRun(t, dir, "commit", "-qm", "feat: x")
	gitRun(t, dir, "push", "-q", "origin", "agent/issue-14")
	sha := gitRun(t, dir, "rev-parse", "HEAD")
	gitRun(t, h.bare, "update-ref", "refs/pull/14/head", sha)
	h.gh.PRs[0].HeadRefOID = sha

	e, logs := h.engine(t, &stubDriver{file: prompts.ReviewFile,
		content: "## Summary\nplain markdown review\n"})
	if _, err := e.Tick(context.Background()); err != nil {
		t.Fatalf("Tick: %v\n%s", err, logs)
	}
	if len(h.gh.Reviews[14]) != 1 {
		t.Fatalf("review not posted: %v", h.gh.Calls)
	}
	if len(h.gh.InlineComments[14]) != 0 {
		t.Errorf("prose review should not invent inline comments: %+v", h.gh.InlineComments[14])
	}
}

// There was no supported way to say "review this commit again": the once-per-
// revision claim had to be deleted by hand. --force is that way.
func TestForceReRunsASettledJobAndAReviewedCommit(t *testing.T) {
	h := newHarness(t)
	h.gh.PRs = []github.PR{{
		Number: 15, Title: "work", HeadRef: "agent/issue-15", BaseRef: "main",
		HeadRefOID: "sha15",
	}}
	// The review-request trigger has no label to reset, so that is where the
	// once-per-revision guard (and --force) still matter.
	h.gh.ReviewRequests = []int{15}
	dir := filepath.Join(h.agent.Workroot, "demo", "issue-15")
	gitRun(t, h.cloneDir, "worktree", "add", "-q", "-b", "agent/issue-15", dir, "origin/main")
	os.WriteFile(filepath.Join(dir, "f.txt"), []byte("x\n"), 0o644)
	gitRun(t, dir, "add", "-A")
	gitRun(t, dir, "commit", "-qm", "feat: x")
	gitRun(t, dir, "push", "-q", "origin", "agent/issue-15")
	sha := gitRun(t, dir, "rev-parse", "HEAD")
	gitRun(t, h.bare, "update-ref", "refs/pull/15/head", sha)
	h.gh.PRs[0].HeadRefOID = sha

	e, logs := h.engine(t, &stubDriver{file: prompts.ReviewFile, content: "## Summary\nfine\n"})
	if _, err := e.Tick(context.Background()); err != nil {
		t.Fatalf("first Tick: %v\n%s", err, logs)
	}
	if len(h.gh.Reviews[15]) != 1 {
		t.Fatalf("first review missing: %v", h.gh.Calls)
	}

	// Same commit again: skipped.
	if _, err := e.Tick(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(h.gh.Reviews[15]) != 1 {
		t.Fatalf("same revision reviewed twice: %v", h.gh.Calls)
	}

	// Forced: reviewed again, without touching state files.
	e.SetForce(true)
	if _, err := e.Tick(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(h.gh.Reviews[15]) != 2 {
		t.Errorf("--force did not re-review: %v", h.gh.Calls)
	}
}

// The PR's labels are the review's state machine: the trigger is consumed, the
// in-progress label appears, and the outcome label replaces it. That is also what
// stops a review from running twice without any hidden state.
func TestReviewLabelLifecycle(t *testing.T) {
	h := newHarness(t)
	h.gh.PRs = []github.PR{{
		Number: 16, Title: "work", HeadRef: "agent/issue-16", BaseRef: "main",
		HeadRefOID: "sha16", Labels: []string{"review:go"},
	}}
	dir := filepath.Join(h.agent.Workroot, "demo", "issue-16")
	gitRun(t, h.cloneDir, "worktree", "add", "-q", "-b", "agent/issue-16", dir, "origin/main")
	os.WriteFile(filepath.Join(dir, "f.txt"), []byte("x\n"), 0o644)
	gitRun(t, dir, "add", "-A")
	gitRun(t, dir, "commit", "-qm", "feat: x")
	gitRun(t, dir, "push", "-q", "origin", "agent/issue-16")
	sha := gitRun(t, dir, "rev-parse", "HEAD")
	gitRun(t, h.bare, "update-ref", "refs/pull/16/head", sha)
	h.gh.PRs[0].HeadRefOID = sha

	e, logs := h.engine(t, &stubDriver{file: prompts.ReviewFile, content: "## Summary\nfine\n"})
	if _, err := e.Tick(context.Background()); err != nil {
		t.Fatalf("Tick: %v\n%s", err, logs)
	}

	// The trigger was consumed and the outcome recorded, in that order.
	var order []string
	for _, call := range h.gh.Calls {
		switch {
		case strings.HasPrefix(call, "remove-label 16 review:go"):
			order = append(order, "go-removed")
		case strings.HasPrefix(call, "add-label 16 review:in-progress"):
			order = append(order, "in-progress")
		case strings.HasPrefix(call, "add-label 16 review:done"):
			order = append(order, "done")
		}
	}
	want := []string{"go-removed", "in-progress", "done"}
	if strings.Join(order, ",") != strings.Join(want, ",") {
		t.Fatalf("label order = %v, want %v", order, want)
	}

	// The trigger is gone, so the next tick has nothing to pick up even though the
	// same commit is still there.
	h.gh.PRs[0].Labels = []string{"review:done"}
	results, err := e.Tick(context.Background())
	if err != nil {
		t.Fatalf("second Tick: %v", err)
	}
	if len(results) != 0 {
		t.Errorf("a done review was picked up again: %+v", results)
	}

	// Re-adding the trigger asks for another review of the same commit: no hidden
	// state, no --force needed.
	h.gh.PRs[0].Labels = []string{"review:go"}
	if _, err := e.Tick(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(h.gh.Reviews[16]) != 2 {
		t.Errorf("re-adding review:go did not trigger a re-review: %v", h.gh.Calls)
	}
}

// A failed review must not sit on review:in-progress forever.
func TestBlockedReviewIsLabelled(t *testing.T) {
	h := newHarness(t)
	h.gh.PRs = []github.PR{{
		Number: 17, Title: "work", HeadRef: "agent/issue-17", BaseRef: "main",
		HeadRefOID: "sha17", Labels: []string{"review:go"},
	}}
	dir := filepath.Join(h.agent.Workroot, "demo", "issue-17")
	gitRun(t, h.cloneDir, "worktree", "add", "-q", "-b", "agent/issue-17", dir, "origin/main")
	os.WriteFile(filepath.Join(dir, "f.txt"), []byte("x\n"), 0o644)
	gitRun(t, dir, "add", "-A")
	gitRun(t, dir, "commit", "-qm", "feat: x")
	gitRun(t, dir, "push", "-q", "origin", "agent/issue-17")
	sha := gitRun(t, dir, "rev-parse", "HEAD")
	gitRun(t, h.bare, "update-ref", "refs/pull/17/head", sha)
	h.gh.PRs[0].HeadRefOID = sha

	e, logs := h.engine(t, &stubDriver{fail: true})
	if _, err := e.Tick(context.Background()); err != nil {
		t.Fatalf("Tick: %v\n%s", err, logs)
	}
	labels := strings.Join(h.gh.Labels[17], ",")
	if !strings.Contains(labels, "review:blocked") {
		t.Errorf("failed review not labelled: %q", labels)
	}
	if strings.Contains(labels, "review:in-progress") {
		t.Errorf("in-progress left behind on failure: %q", labels)
	}
}

// The block comment tells a human to "remove agent:blocked to try again", and the
// runner skipped on a claim record instead — so removing the label did nothing.
// The blocked claim is only authoritative while the label is there.
func TestRemovingTheBlockedLabelRetriesTheIssue(t *testing.T) {
	h := newHarness(t)
	h.addIssue(120, "will fail once", "body")
	e, _ := h.engine(t, &stubDriver{fail: true})
	if results, err := e.Tick(context.Background()); err != nil || results[0].State != StateBlocked {
		t.Fatalf("first tick = %+v %v", results, err)
	}
	claimPath := filepath.Join(filepath.Dir(h.agent.Workroot), "state", "demo", "implement-120.json")
	if _, err := os.Stat(claimPath); err != nil {
		t.Fatalf("no blocked claim: %v", err)
	}

	// The human removes the label and re-assigns: this must retry, not skip.
	h.gh.Issues[0].Labels = []string{"agent:go"}
	h.gh.Issues[0].Assignees = []string{h.repo.Bot}
	h.gh.Labels[120] = nil
	e2, logs := h.engine(t, &stubDriver{file: prompts.SummaryFile, content: "## What changed\n- x\n"})
	results, err := e2.Tick(context.Background())
	if err != nil {
		t.Fatalf("second tick: %v\n%s", err, logs)
	}
	if len(results) == 0 || results[0].State != StateDone {
		t.Fatalf("results = %+v\n%s", results, logs)
	}
	if !strings.Contains(logs.String(), "blocked label removed, retrying") {
		t.Errorf("the retry should be explained:\n%s", logs.String())
	}
	if _, err := os.Stat(claimPath); err != nil {
		// The run finished, so the claim now says done — it must not still say blocked.
		t.Logf("claim after retry: %v", err)
	}
}

// A blocked claim keeps the branch it was working on, so a retry resumes there
// instead of starting over.
func TestBlockedClaimKeepsBranchAndAttempt(t *testing.T) {
	h := newHarness(t)
	h.addIssue(121, "fails after preparing", "body")
	e, _ := h.engine(t, &stubDriver{fail: true, file: prompts.SummaryFile})
	if _, err := e.Tick(context.Background()); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(filepath.Join(filepath.Dir(h.agent.Workroot), "state", "demo", "implement-121.json"))
	if err != nil {
		t.Fatalf("claim: %v", err)
	}
	var claim struct {
		Branch  string `json:"branch"`
		Attempt int    `json:"attempt"`
		State   string `json:"state"`
	}
	if err := json.Unmarshal(raw, &claim); err != nil {
		t.Fatal(err)
	}
	if claim.State != StateBlocked {
		t.Errorf("state = %q", claim.State)
	}
	if claim.Branch != "agent/issue-121" {
		t.Errorf("branch = %q, want the worktree's branch (a retry resumes from it)", claim.Branch)
	}
	if claim.Attempt < 1 {
		t.Errorf("attempt = %d, want at least 1", claim.Attempt)
	}
}

// A claim outliving its issue is how the status page nags about finished work. A
// blocked claim for a merged PR must disappear on the next tick.
func TestMergedPRAreClaimsDropped(t *testing.T) {
	h := newHarness(t)
	// The PR exists and is merged: GetPR knows it, the open list does not.
	h.gh.PRs = []github.PR{{
		Number: 61, Title: "merged work", HeadRef: "agent/issue-61", BaseRef: "main",
		State: "MERGED", HeadRefOID: "sha61", Labels: []string{"review:blocked"},
	}}
	claimDir := filepath.Join(filepath.Dir(h.agent.Workroot), "state", "demo")
	if err := os.MkdirAll(claimDir, 0o755); err != nil {
		t.Fatal(err)
	}
	claimPath := filepath.Join(claimDir, "review-61.json")
	if err := os.WriteFile(claimPath, []byte(
		`{"repo":"demo","workflow":"review","number":61,"kind":"pr_label","state":"blocked","detail":"push rejected"}`), 0o644); err != nil {
		t.Fatal(err)
	}

	e, logs := h.engine(t, &stubDriver{})
	if _, err := e.Tick(context.Background()); err != nil {
		t.Fatalf("Tick: %v\n%s", err, logs)
	}
	if _, err := os.Stat(claimPath); !os.IsNotExist(err) {
		t.Fatalf("the claim for a merged PR survived: %v", err)
	}
	if !strings.Contains(logs.String(), "closed or merged") {
		t.Errorf("the drop should be explained:\n%s", logs.String())
	}
}

// A blocked issue is still open — its claim must stay, or the page would hide work
// that genuinely needs a human.
func TestOpenIssueClaimsSurvive(t *testing.T) {
	h := newHarness(t)
	// Open, but no agent:go label, so discovery does not list it: exactly the case
	// where a naive "not in the open list" rule would delete a live claim.
	h.gh.Issues = []github.Issue{{Number: 62, Title: "still open", State: "OPEN"}}
	claimDir := filepath.Join(filepath.Dir(h.agent.Workroot), "state", "demo")
	if err := os.MkdirAll(claimDir, 0o755); err != nil {
		t.Fatal(err)
	}
	claimPath := filepath.Join(claimDir, "implement-62.json")
	if err := os.WriteFile(claimPath, []byte(
		`{"repo":"demo","workflow":"implement","number":62,"kind":"issue_label","state":"blocked","detail":"checks failed"}`), 0o644); err != nil {
		t.Fatal(err)
	}

	e, _ := h.engine(t, &stubDriver{})
	if _, err := e.Tick(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(claimPath); err != nil {
		t.Fatalf("a claim for an open issue was dropped: %v", err)
	}
}

// A closed issue's claim goes away, so the page stops showing it.
func TestClosedIssueClaimsAreDropped(t *testing.T) {
	h := newHarness(t)
	h.gh.Issues = []github.Issue{{Number: 63, Title: "done by hand", State: "CLOSED"}}
	claimDir := filepath.Join(filepath.Dir(h.agent.Workroot), "state", "demo")
	if err := os.MkdirAll(claimDir, 0o755); err != nil {
		t.Fatal(err)
	}
	claimPath := filepath.Join(claimDir, "implement-63.json")
	if err := os.WriteFile(claimPath, []byte(
		`{"repo":"demo","workflow":"implement","number":63,"kind":"issue_assigned","state":"blocked","detail":"x"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	e, _ := h.engine(t, &stubDriver{})
	if _, err := e.Tick(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(claimPath); !os.IsNotExist(err) {
		t.Fatalf("the claim for a closed issue survived: %v", err)
	}
}

// A run that edits `.env.example` is doing documentation, not leaking a secret.
func TestEnvExampleIsNotASecret(t *testing.T) {
	h := newHarness(t)
	h.addIssue(130, "document a new variable", "body")
	e, logs := h.engine(t, &stubDriver{file: ".env.example", content: "NEW_VAR=\n"})
	results, err := e.Tick(context.Background())
	if err != nil {
		t.Fatalf("Tick: %v\n%s", err, logs)
	}
	if results[0].State == StateBlocked {
		t.Fatalf(".env.example was treated as a secret: %s", results[0].Detail)
	}

	// The real thing still blocks.
	h2 := newHarness(t)
	h2.addIssue(131, "leak a secret", "body")
	e2, logs2 := h2.engine(t, &stubDriver{file: ".env", content: "TOKEN=abc\n"})
	results2, err := e2.Tick(context.Background())
	if err != nil {
		t.Fatalf("Tick: %v\n%s", err, logs2)
	}
	if results2[0].State != StateBlocked || !strings.Contains(results2[0].Detail, "secret") {
		t.Fatalf("a real .env must still block: %+v", results2[0])
	}
}

// The documented workflow is "edit the handler, regenerate the client". Treating
// every denylisted path as a hand edit blocked exactly that, on a live issue:
//
//	the agent edited files the profile forbids: - packages/openapi/docs.go …
//
// A path a *successful* drift check covers was regenerated, not edited.
func TestRegeneratedFilesAreAllowedDespiteTheDenylist(t *testing.T) {
	h := newHarness(t)
	h.profile.Protect.WriteDenylist = []string{"generated/**"}
	h.profile.Checks = []config.Check{{
		Name:  "codegen",
		Paths: []string{"**"},
		Run:   []string{"printf 'generated\\n' > generated/client.go"},
		Drift: []string{"generated/**"},
	}}
	h.addIssue(140, "add an endpoint", "body")

	// The agent runs the generator (the check does) and commits the output, so the
	// committed content matches a regeneration.
	drv := &stubDriver{file: prompts.SummaryFile, content: "## What changed\n- endpoint\n",
		script: "mkdir -p generated && printf 'generated\\n' > generated/client.go && git add -A && git commit -qm 'chore: regenerate'"}
	e, logs := h.engine(t, drv)
	results, err := e.Tick(context.Background())
	if err != nil {
		t.Fatalf("Tick: %v\n%s", err, logs)
	}
	if results[0].State == StateBlocked {
		t.Fatalf("regenerated output was treated as a hand edit: %s", results[0].Detail)
	}
	if len(h.gh.PRs) != 1 {
		t.Errorf("no PR: %v", h.gh.Calls)
	}
}

// A hand edit to a denylisted path is still refused: the generator runs, the file
// changes, and the drift gate catches it.
func TestHandEditedGeneratedFileIsStillRefused(t *testing.T) {
	h := newHarness(t)
	h.profile.Protect.WriteDenylist = []string{"generated/**"}
	h.profile.Checks = []config.Check{{
		Name:  "codegen",
		Paths: []string{"**"},
		Run:   []string{"printf 'generated\\n' > generated/client.go"},
		Drift: []string{"generated/**"},
	}}
	h.addIssue(141, "tweak the client by hand", "body")

	drv := &stubDriver{file: prompts.SummaryFile, content: "## What changed\n- hand edit\n",
		script: "mkdir -p generated && printf 'hand written\\n' > generated/client.go && git add -A && git commit -qm 'chore: hand edit'"}
	e, logs := h.engine(t, drv)
	results, err := e.Tick(context.Background())
	if err != nil {
		t.Fatalf("Tick: %v\n%s", err, logs)
	}
	if results[0].State != StateBlocked {
		t.Fatalf("a hand-edited generated file published: %+v", results[0])
	}
	if !strings.Contains(results[0].Detail, "still differ") && !strings.Contains(results[0].Detail, "forbids") {
		t.Errorf("the reason should name the drift or the denylist: %s", results[0].Detail)
	}
}

// With no codegen check selected there is no proof the files were regenerated, so
// the denylist stands.
func TestDenylistAppliesWhenNoGeneratorRan(t *testing.T) {
	h := newHarness(t)
	h.profile.Protect.WriteDenylist = []string{"generated/**"}
	h.profile.Checks = nil // nothing to run, so nothing proven
	h.addIssue(142, "edit generated without a generator", "body")

	drv := &stubDriver{file: prompts.SummaryFile, content: "## What changed\n- x\n",
		script: "mkdir -p generated && printf 'x\\n' > generated/client.go"}
	e, logs := h.engine(t, drv)
	results, err := e.Tick(context.Background())
	if err != nil {
		t.Fatalf("Tick: %v\n%s", err, logs)
	}
	if results[0].State != StateBlocked || !strings.Contains(results[0].Detail, "forbids") {
		t.Fatalf("denylist ignored without a generator: %+v", results[0])
	}
}

// The bot cannot push .github/workflows/** (GitHub requires the `workflows`
// permission), but the issue asked for a CI change. propose_only keeps the work:
// the patch goes into the PR body and the branch stays pushable.
func TestProposeOnlyPathsBecomeAPatchInThePR(t *testing.T) {
	h := newHarness(t)
	h.profile.Protect.ProposeOnly = []string{".github/workflows/**"}
	h.addIssue(150, "bump the CI version", "body")

	drv := &stubDriver{file: prompts.SummaryFile, content: "## What changed\n- version bump\n",
		script: "mkdir -p .github/workflows && printf 'flutter-version: 3.50.1\\n' > .github/workflows/mobile-ci.yml"}
	e, logs := h.engine(t, drv)
	results, err := e.Tick(context.Background())
	if err != nil {
		t.Fatalf("Tick: %v\n%s", err, logs)
	}
	if results[0].State == StateBlocked {
		t.Fatalf("a propose_only path blocked the run: %s", results[0].Detail)
	}

	// The branch must not carry the workflow change.
	committed := gitRun(t, h.cloneDir, "ls-tree", "-r", "--name-only", "agent/issue-150")
	if strings.Contains(committed, ".github/workflows/mobile-ci.yml") {
		t.Errorf("the propose_only path was committed:\n%s", committed)
	}

	// The patch is in the PR body, ready for `git apply`.
	body := h.gh.PRs[0].Body
	if !strings.Contains(body, "Prepared but not pushed") {
		t.Fatalf("no proposal section in the PR body:\n%s", body)
	}
	if !strings.Contains(body, "flutter-version: 3.50.1") || !strings.Contains(body, "```diff") {
		t.Errorf("the patch is missing from the PR body:\n%s", body)
	}
}

// A propose_only path is not a denylist violation, and it is not a secret either:
// the two lists must not fight over the same file.
func TestProposeOnlyIsNotADenylistViolation(t *testing.T) {
	h := newHarness(t)
	h.profile.Protect.WriteDenylist = []string{".github/workflows/**", "generated/**"}
	h.profile.Protect.ProposeOnly = []string{".github/workflows/**"}
	h.addIssue(151, "CI edit with both lists set", "body")

	drv := &stubDriver{file: prompts.SummaryFile, content: "## What changed\n- x\n",
		script: "mkdir -p .github/workflows && printf 'name: ci\\n' > .github/workflows/mobile-apk.yml"}
	e, logs := h.engine(t, drv)
	results, err := e.Tick(context.Background())
	if err != nil {
		t.Fatalf("Tick: %v\n%s", err, logs)
	}
	if results[0].State == StateBlocked {
		t.Fatalf("propose_only and write_denylist fought: %s", results[0].Detail)
	}
}

// An existing workflow file is reverted to its committed content, not deleted.
func TestProposeOnlyRevertsATrackedFile(t *testing.T) {
	h := newHarness(t)
	h.profile.Protect.ProposeOnly = []string{".github/workflows/**"}
	// The file exists on main, with a version to bump.
	if err := os.MkdirAll(filepath.Join(h.cloneDir, ".github", "workflows"), 0o755); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(h.cloneDir, ".github", "workflows", "mobile-ci.yml")
	if err := os.WriteFile(path, []byte("flutter-version: 3.47.2\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitRun(t, h.cloneDir, "add", "-A")
	gitRun(t, h.cloneDir, "commit", "-qm", "ci: pin flutter")
	gitRun(t, h.cloneDir, "push", "-q", "origin", "HEAD:main")

	h.addIssue(152, "bump it again", "body")
	drv := &stubDriver{file: prompts.SummaryFile, content: "## What changed\n- bump\n",
		script: "printf 'flutter-version: 3.50.1\\n' > .github/workflows/mobile-ci.yml"}
	e, logs := h.engine(t, drv)
	if _, err := e.Tick(context.Background()); err != nil {
		t.Fatalf("Tick: %v\n%s", err, logs)
	}
	worktree := filepath.Join(h.agent.Workroot, "demo", "issue-152")
	got, err := os.ReadFile(filepath.Join(worktree, ".github", "workflows", "mobile-ci.yml"))
	if err != nil {
		t.Fatalf("the tracked workflow file was deleted: %v", err)
	}
	if string(got) != "flutter-version: 3.47.2\n" {
		t.Errorf("the file was not reverted: %q", got)
	}
	if !strings.Contains(h.gh.PRs[0].Body, "3.50.1") {
		t.Error("the proposed change is missing from the PR body")
	}
}

// The blocked message on a live issue said "the agent edited files the profile
// forbids" for files it had *regenerated* — the truth was that `make openapi-dart`
// died with `dart: not found`, so nothing was regenerated. Say that instead.
func TestDenylistMessageNamesTheFailedGenerator(t *testing.T) {
	h := newHarness(t)
	h.profile.Protect.WriteDenylist = []string{"generated/**"}
	h.profile.Checks = []config.Check{{
		Name:  "codegen",
		Paths: []string{"**"},
		Run:   []string{"echo 'dart: not found'; exit 127"},
		Drift: []string{"generated/**"},
	}}
	h.addIssue(160, "add an endpoint", "body")

	drv := &stubDriver{file: prompts.SummaryFile, content: "## What changed\n- endpoint\n",
		script: "mkdir -p generated && printf 'x\\n' > generated/client.go"}
	e, logs := h.engine(t, drv)
	results, err := e.Tick(context.Background())
	if err != nil {
		t.Fatalf("Tick: %v\n%s", err, logs)
	}
	if results[0].State != StateBlocked {
		t.Fatalf("expected a block: %+v", results[0])
	}
	detail := results[0].Detail
	if !strings.Contains(detail, "the generator that owns them failed") {
		t.Errorf("the message should name the real cause:\n%s", detail)
	}
	if !strings.Contains(detail, "codegen") || !strings.Contains(detail, "dart: not found") {
		t.Errorf("the failing check and its output should be quoted:\n%s", detail)
	}
}

// The live case: the workflow change was already *committed* on the branch by an
// earlier run, so reverting to HEAD did nothing and the push was rejected with
// "refusing to allow a GitHub App to create or update workflow". The branch must end
// up identical to the base in those paths, because the push is judged on the net
// tree change.
func TestProposeOnlyRevertsAlreadyCommittedWorkflow(t *testing.T) {
	h := newHarness(t)
	h.profile.Protect.ProposeOnly = []string{".github/workflows/**"}
	h.addIssue(170, "bump the pin", "body")

	// A run that commits the workflow change, exactly as an earlier attempt did.
	drv := &stubDriver{file: prompts.SummaryFile, content: "## What changed\n- bump\n",
		script: "mkdir -p .github/workflows && printf 'flutter-version: 3.50.1\\n' > .github/workflows/mobile-apk.yml && " +
			"git add -A && git commit -qm 'chore: pin flutter'"}
	e, logs := h.engine(t, drv)
	if _, err := e.Tick(context.Background()); err != nil {
		t.Fatalf("Tick: %v\n%s", err, logs)
	}

	// Net change against main must be empty for the proposed path…
	diff := gitRun(t, h.cloneDir, "diff", "--name-only", "origin/main...agent/issue-170", "--", ".github/workflows")
	if diff != "" {
		t.Errorf("the branch still changes a workflow file: %q", diff)
	}
	// …and the proposal still reaches the human.
	if body := h.gh.PRs[0].Body; !strings.Contains(body, "3.50.1") {
		t.Errorf("the patch is missing from the PR body:\n%s", body)
	}
	if len(h.gh.Pushed) != 1 {
		t.Errorf("push = %v", h.gh.Pushed)
	}
}

// A workflow file that the branch *created* is removed entirely, not left as a
// deletion in the diff (which would also count as touching it).
func TestProposeOnlyDropsANewWorkflowFile(t *testing.T) {
	h := newHarness(t)
	h.profile.Protect.ProposeOnly = []string{".github/workflows/**"}
	h.addIssue(171, "add a workflow", "body")
	drv := &stubDriver{file: prompts.SummaryFile, content: "## What changed\n- new workflow\n",
		script: "mkdir -p .github/workflows && printf 'name: ci\\n' > .github/workflows/new.yml && " +
			"git add -A && git commit -qm 'ci: add a workflow'"}
	e, logs := h.engine(t, drv)
	if _, err := e.Tick(context.Background()); err != nil {
		t.Fatalf("Tick: %v\n%s", err, logs)
	}
	files := gitRun(t, h.cloneDir, "ls-tree", "-r", "--name-only", "agent/issue-171")
	if strings.Contains(files, ".github/workflows/new.yml") {
		t.Errorf("the new workflow file is still on the branch:\n%s", files)
	}
	if diff := gitRun(t, h.cloneDir, "diff", "--name-only", "origin/main...agent/issue-171", "--", ".github/workflows"); diff != "" {
		t.Errorf("the branch still differs in workflows: %q", diff)
	}
}

// GitHub rejected a live review with a bare 422 and the whole review was lost. Three
// things could cause it, and each now has a defined answer.
func TestReviewPostsAgainstTheReviewedCommit(t *testing.T) {
	h := newHarness(t)
	prWithHead(t, h, 70, "feature/thing")
	h.gh.ReviewRequests = []int{70}
	sha := h.gh.PRs[0].HeadRefOID

	drv := &stubDriver{file: prompts.ReviewFile, content: "## Summary\nfine\n"}
	e, logs := h.engine(t, drv)
	if _, err := e.Tick(context.Background()); err != nil {
		t.Fatalf("Tick: %v\n%s", err, logs)
	}
	want := "review-inline 70 0-comments " + sha[:7]
	if len(h.gh.CallsMatching(want)) != 1 {
		t.Errorf("the review was not pinned to the reviewed commit: %v", h.gh.CallsMatching("review-inline"))
	}
}

func TestReviewWithNothingToSayBlocksInsteadOfPostingAnEmptyReview(t *testing.T) {
	h := newHarness(t)
	prWithHead(t, h, 71, "feature/thing")
	h.gh.ReviewRequests = []int{71}

	// Nothing in REVIEW.md and nothing in the final message: the reviewer said nothing.
	drv := &stubDriver{file: prompts.ReviewFile, content: "", brainText: " "}
	e, logs := h.engine(t, drv)
	results, err := e.Tick(context.Background())
	if err != nil {
		t.Fatalf("Tick: %v\n%s", err, logs)
	}
	if len(h.gh.Reviews[71]) != 0 || len(h.gh.CallsMatching("review-inline")) != 0 {
		t.Errorf("an empty review was posted: %v", h.gh.Calls)
	}
	var blocked string
	for _, r := range results {
		if r.State == StateBlocked {
			blocked = r.Detail
		}
	}
	if !strings.Contains(blocked, "nothing to post") {
		t.Errorf("the block should say the reviewer produced nothing: %q\n%s", blocked, logs)
	}
}

func TestReviewFallsBackToABodyWhenInlineCommentsAreRejected(t *testing.T) {
	h := newHarness(t)
	prWithHead(t, h, 72, "feature/thing")
	h.gh.ReviewRequests = []int{72}
	review := "---\ntitle: needs work\nfindings:\n  - severity: blocking\n    path: f.txt\n    line: 1\n    message: this is off by one\n---\n## Summary\nneeds a fix\n"

	drv := &stubDriver{file: prompts.ReviewFile, content: review}
	e, logs := h.engine(t, drv)
	// GitHub rejects any review that carries inline comments.
	h.gh.FailOn = "review-inline 72 1-comments"
	results, err := e.Tick(context.Background())
	h.gh.FailOn = ""
	if err != nil {
		t.Fatalf("Tick: %v\n%s", err, logs)
	}
	if len(h.gh.Reviews[72]) != 1 {
		t.Fatalf("the review was lost when the inline list was rejected: %v", h.gh.Calls)
	}
	body := h.gh.Reviews[72][0]
	if !strings.Contains(body, "off by one") || !strings.Contains(body, "### Findings") {
		t.Errorf("the retry should carry the finding in the body:\n%s", body)
	}
	for _, r := range results {
		if r.State == StateBlocked {
			t.Fatalf("a recoverable rejection blocked the review: %+v", results)
		}
	}
}

func TestStaleReviewIsSkippedWhenTheHeadMoves(t *testing.T) {
	h := newHarness(t)
	prWithHead(t, h, 73, "feature/thing")
	h.gh.ReviewRequests = []int{73}
	reviewed := h.gh.PRs[0].HeadRefOID

	drv := &stubDriver{file: prompts.ReviewFile, content: "## Summary\nfine\n",
		// A push lands while the reviewer is still reading the old diff.
		script: "true"}
	drv.afterRun = func() {
		moved := strings.Repeat("b", 40)
		h.gh.PRs[0].HeadRefOID = moved
	}
	e, logs := h.engine(t, drv)
	results, err := e.Tick(context.Background())
	if err != nil {
		t.Fatalf("Tick: %v\n%s", err, logs)
	}
	if len(h.gh.CallsMatching("review-inline")) != 0 {
		t.Errorf("a review of a superseded commit was posted: %v", h.gh.Calls)
	}
	var skipped string
	for _, r := range results {
		if r.State == StateSkipped {
			skipped = r.Detail
		}
	}
	if !strings.Contains(skipped, "a new commit landed") {
		t.Errorf("results = %+v, want a skip that says the head moved\n%s", results, logs)
	}
	if !strings.HasPrefix(skipped, "a new commit landed while reviewing ("+reviewed[:7]) {
		t.Errorf("the skip should name the commit that was read: %q", skipped)
	}
}

// The live #51: a human pushed to the bot's branch while the run was in flight, so the
// push was rejected and the run ended with a raw non-fast-forward after all the work was
// done. A rejection is now a rebase and one more try.
func TestPushRejectedByAMovedBranchIsRebasedAndRetried(t *testing.T) {
	h := newHarness(t)
	h.addIssue(80, "Add metrics", "instrument the API")
	dir := filepath.Join(h.agent.Workroot, "demo", "issue-80")

	drv := &stubDriver{file: prompts.SummaryFile, content: "## What changed\n- first\n"}
	drv.afterRun = func() {
		// Our branch reaches the remote, then a human commits on top of it while the
		// agent is still finishing — the exact race that blocked #51.
		gitRun(t, dir, "push", "-q", "origin", "agent/issue-80")
		work := filepath.Join(t.TempDir(), "human")
		gitRun(t, filepath.Dir(work), "clone", "-q", h.bare, work)
		gitRun(t, work, "checkout", "-q", "-b", "agent/issue-80", "origin/agent/issue-80")
		if err := os.WriteFile(filepath.Join(work, "theirs.txt"), []byte("y\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		gitRun(t, work, "add", "-A")
		gitRun(t, work, "commit", "-qm", "human: changed the ci")
		gitRun(t, work, "push", "-q", "origin", "agent/issue-80")
	}
	h.gh.FailOnce = "push agent/issue-80"

	e, logs := h.engine(t, drv)
	results, err := e.Tick(context.Background())
	if err != nil {
		t.Fatalf("Tick: %v\n%s", err, logs)
	}
	var blocked string
	for _, r := range results {
		if r.State == StateBlocked {
			blocked = r.Detail
		}
	}
	if blocked != "" {
		t.Fatalf("a moved branch blocked the run: %s\n%s", blocked, logs)
	}
	if got := len(h.gh.CallsMatching("push agent/issue-80")); got != 2 {
		t.Errorf("the push was attempted %d time(s), want a retry: %v", got, h.gh.CallsMatching("push agent/issue-80"))
	}
	// The human's commit is in the branch, with our work on top of it.
	if _, err := os.Stat(filepath.Join(dir, "theirs.txt")); err != nil {
		t.Errorf("the human's commit was not brought in: %v", err)
	}
	log := gitRun(t, dir, "log", "--oneline", "-3")
	if !strings.Contains(log, "human: changed the ci") {
		t.Errorf("history does not contain the human's commit:\n%s", log)
	}
	if !strings.Contains(log, "leftover work for #80") {
		t.Errorf("our commit is not on top:\n%s", log)
	}
}

// Reviewing a branch its own implement run has not finished is a race by
// construction: the reviewer reads one revision, the author pushes another.
func TestReviewWaitsForTheAuthorToFinish(t *testing.T) {
	h := newHarness(t)
	h.addIssue(81, "Add metrics", "instrument it", "agent:in-progress")
	prWithHead(t, h, 81, "agent/issue-81")
	h.gh.PRs[len(h.gh.PRs)-1].Labels = []string{"review:go"}

	drv := newConversationDriver(summaryStep("reviewed"))
	e, logs := h.engine(t, drv)
	if err := e.store.SaveConversation(state.Conversation{
		Repo: h.repo.Name, Workflow: "implement", Number: 81,
		SessionID: state.SessionIDFor(h.repo.Name, "implement", 81, 0),
		Branch:    "agent/issue-81", State: state.ConversationWorking, Turns: 1,
	}); err != nil {
		t.Fatal(err)
	}
	tick := h.ticker(t, e, logs)
	results := tick()

	if len(drv.calls) != 0 {
		t.Errorf("the review ran while the author was working: %d runs", len(drv.calls))
	}
	var skipped string
	for _, r := range results {
		if r.Workflow == "review" {
			skipped = r.Detail
		}
	}
	if !strings.Contains(skipped, "author is mid-run") {
		t.Errorf("results = %+v, want a skip that names the author\n%s", results, logs)
	}
}

// The 77 comments on daily-fish#60: a blocked review was re-dispatched every tick,
// failed in the same place, and posted the same "could not finish this" again. The
// pull request kept being discovered because the bot was still a requested reviewer.
func TestBlockedReviewDoesNotRepeatEveryTick(t *testing.T) {
	h := newHarness(t)
	h.gh.PRs = []github.PR{{
		Number: 60, Title: "work", HeadRef: "agent/issue-51", BaseRef: "main",
		HeadRefOID: "sha60", Labels: []string{"review:go"},
	}}
	h.gh.ReviewRequests = []int{60} // keeps the pull request discovered every tick
	drv := &stubDriver{file: prompts.ReviewFile, content: "## Summary\nfine\n"}
	e, logs := h.engine(t, drv)
	tick := h.ticker(t, e, logs)

	tick()
	if got := len(h.gh.Comments[60]); got != 1 {
		t.Fatalf("comments = %d, want one block comment\n%s", got, logs)
	}
	for i := 0; i < 5; i++ {
		tick()
	}
	if got := len(h.gh.Comments[60]); got != 1 {
		t.Errorf("the block comment was repeated: %d comments\n%v", got, h.gh.Comments[60])
	}
	if !hasLabel(h.gh.Labels[60], "review:blocked") {
		t.Errorf("the pull request should carry review:blocked: %v", h.gh.Labels[60])
	}

	// A human asking again is a request, not a duplicate: re-adding review:go retries,
	// and that retry gets one answer — "still failing the same way" — not silence.
	h.gh.Labels[60] = append(h.gh.Labels[60], "review:go")
	h.syncLabels()
	before := len(h.gh.Calls)
	tick()
	if got := len(h.gh.Comments[60]); got != 2 {
		t.Errorf("a requested retry should answer once: %d comments", got)
	}
	var retried bool
	for _, c := range h.gh.Calls[before:] {
		if strings.HasPrefix(c, "remove-label 60 review:go") {
			retried = true
		}
	}
	if !retried {
		t.Errorf("re-adding review:go did not retry the review: %v", h.gh.Calls[before:])
	}
	// And the loop stays closed: nobody asked again, so nothing more is said.
	for i := 0; i < 3; i++ {
		tick()
	}
	if got := len(h.gh.Comments[60]); got != 2 {
		t.Errorf("the loop reopened after a requested retry: %d comments", got)
	}
}

// The same failure twice must not post the same comment twice, for issues either.
func TestIdenticalBlockIsNotCommentedTwice(t *testing.T) {
	h := newHarness(t)
	h.addIssue(12, "Add metrics", "instrument the API")
	drv := &stubDriver{file: prompts.SummaryFile, content: "## What changed\n- x\n", fail: true}
	e, logs := h.engine(t, drv)
	ctx := context.Background()

	if _, err := e.Tick(ctx); err != nil {
		t.Fatalf("first Tick: %v\n%s", err, logs)
	}
	first := len(h.gh.Comments[12])
	if first == 0 {
		t.Fatalf("the failure was not reported at all\n%s", logs)
	}
	// Force another attempt at the same failure (a human removed the blocked label).
	h.gh.Labels[12] = nil
	h.gh.Issues[0].Labels = nil
	e.SetForce(true)
	if _, err := e.Tick(ctx); err != nil {
		t.Fatalf("second Tick: %v", err)
	}
	if got := len(h.gh.Comments[12]); got != first {
		t.Errorf("the identical failure was commented again: %d → %d\n%v", first, got, h.gh.Comments[12])
	}
}

// The page showed three runs "running" at once, which the per-repo lock makes
// impossible: two of them were claims left behind by processes that had been killed.
// Their in-progress labels then suppressed them for ever.
func TestAnInterruptedRunIsSettledAtTheNextTick(t *testing.T) {
	h := newHarness(t)
	h.addIssue(12, "Add metrics", "instrument the API", "agent:in-progress")
	drv := &stubDriver{file: prompts.SummaryFile, content: "## What changed\n- x\n"}
	e, logs := h.engine(t, drv)
	// A run that started and never came back.
	if err := e.store.SaveClaim(state.Claim{
		Repo: h.repo.Name, Workflow: "implement", Number: 12, Kind: "issue_assigned",
		Branch: "agent/issue-12", Attempt: 1, State: StateRunning, Started: time.Now().Add(-40 * time.Minute),
	}); err != nil {
		t.Fatal(err)
	}

	results, err := e.Tick(context.Background())
	if err != nil {
		t.Fatalf("Tick: %v\n%s", err, logs)
	}
	for _, r := range results {
		if r.State == StateRunning {
			t.Errorf("a dead run was still reported as running: %+v", r)
		}
	}
	claim, ok, _ := e.store.LoadClaim(h.repo.Name, "implement", 12)
	if !ok || claim.State != StateBlocked {
		t.Fatalf("claim = %+v, want it settled as blocked", claim)
	}
	if !strings.Contains(claim.Detail, "interrupted") {
		t.Errorf("the claim should say what happened: %q", claim.Detail)
	}
	if !hasLabel(h.gh.Labels[12], "agent:blocked") {
		t.Errorf("labels = %v, want agent:blocked so a human can retry", h.gh.Labels[12])
	}
	// The in-progress label has to be gone, or suppression skips this target for ever.
	if hasLabel(h.gh.Labels[12], "agent:in-progress") {
		t.Errorf("agent:in-progress was left behind: %v", h.gh.Labels[12])
	}
	if len(h.gh.Comments[12]) != 1 || !strings.Contains(h.gh.Comments[12][0], "interrupted") {
		t.Errorf("comments = %v, want one that explains the interruption", h.gh.Comments[12])
	}

	// And once settled it stays quiet.
	if _, err := e.Tick(context.Background()); err != nil {
		t.Fatalf("second Tick: %v", err)
	}
	if got := len(h.gh.Comments[12]); got != 1 {
		t.Errorf("the interruption was commented again: %d", got)
	}
}

// A run interrupted while waiting for an answer is not a failure: the question is
// still unanswered, so the claim keeps saying so instead of becoming blocked.
func TestAnInterruptedWaitingRunKeepsWaiting(t *testing.T) {
	h := newHarness(t)
	h.addIssue(12, "Add metrics", "instrument the API", "agent:question")
	drv := &stubDriver{file: prompts.SummaryFile, content: "## What changed\n- x\n"}
	e, logs := h.engine(t, drv)
	if err := e.store.SaveConversation(state.Conversation{
		Repo: h.repo.Name, Workflow: "implement", Number: 12,
		SessionID: state.SessionIDFor(h.repo.Name, "implement", 12, 0),
		State:     state.ConversationAsking, Turns: 2, LastQuestion: "postgres or sqlite?",
	}); err != nil {
		t.Fatal(err)
	}
	if err := e.store.SaveClaim(state.Claim{
		Repo: h.repo.Name, Workflow: "implement", Number: 12, State: StateRunning,
		Started: time.Now().Add(-10 * time.Minute),
	}); err != nil {
		t.Fatal(err)
	}

	if _, err := e.Tick(context.Background()); err != nil {
		t.Fatalf("Tick: %v\n%s", err, logs)
	}
	claim, _, _ := e.store.LoadClaim(h.repo.Name, "implement", 12)
	if claim.State != StateAsking {
		t.Errorf("claim state = %q, want asking", claim.State)
	}
	if !strings.Contains(claim.Detail, "postgres or sqlite") {
		t.Errorf("the claim should quote the open question: %q", claim.Detail)
	}
	if hasLabel(h.gh.Labels[12], "agent:blocked") {
		t.Errorf("waiting for an answer is not blocked: %v", h.gh.Labels[12])
	}
}

// A check that fails on the base branch too must not block: two live issues spent
// three attempts each on a broken apps/admin that had nothing to do with them.
func TestCheckThatFailsOnTheBaseDoesNotBlock(t *testing.T) {
	h := newHarness(t)
	// A check that fails everywhere — on main and on the branch alike.
	h.profile.Checks = []config.Check{{
		Name: "admin", Paths: []string{"**"},
		Run: []string{"sh -c 'echo boom; exit 1'"},
	}}
	h.addIssue(12, "Add metrics", "instrument the API")
	drv := &stubDriver{file: prompts.SummaryFile, content: "## What changed\n- x\n"}
	e, logs := h.engine(t, drv)

	results, err := e.Tick(context.Background())
	if err != nil {
		t.Fatalf("Tick: %v\n%s", err, logs)
	}
	var blocked string
	for _, r := range results {
		if r.State == StateBlocked {
			blocked = r.Detail
		}
	}
	if blocked != "" {
		t.Fatalf("a base-broken check blocked the run: %s\n%s", blocked, logs)
	}
	if !strings.Contains(logs.String(), "fails on main too") {
		t.Errorf("the log should say the check fails on the base:\n%s", logs.String())
	}
	// The PR body says so, rather than claiming a green tree.
	var body string
	for _, pr := range h.gh.PRs {
		body = pr.Body
	}
	if !strings.Contains(body, "fails on the base branch too") {
		t.Errorf("the PR body should mark the check pre-existing:\n%s", body)
	}
}

// GitHub rejecting the runner's credential is not the job's fault. One review sat on
// "Bad credentials" for ten hours while the same token was writing again.
func TestCredentialFailureRetriesBeforeItBlocks(t *testing.T) {
	h := newHarness(t)
	prWithHead(t, h, 65, "agent/issue-65")
	h.gh.ReviewRequests = []int{65}
	drv := &stubDriver{file: prompts.ReviewFile, content: "## Summary\nfine\n"}
	e, logs := h.engine(t, drv)
	tick := h.ticker(t, e, logs)

	// Every publish is rejected the way an expired token is.
	h.gh.FailOn = "review-inline 65"
	h.gh.FailMessage = "gh: Bad credentials (HTTP 401)"

	var retries int
	var blocked string
	for i := 0; i < credentialRetries+3; i++ {
		results := tick()
		var state string
		for _, r := range results {
			if r.Workflow == "review" {
				state = r.State
			}
			if r.Workflow == "review" && r.State == StateBlocked {
				blocked = r.Detail
			}
		}
		switch state {
		case StateRetrying:
			retries++
			for _, c := range h.gh.Comments[65] {
				if strings.Contains(c, "could not finish") {
					t.Errorf("a credential retry posted a block comment: %q", c)
				}
			}
			if !hasLabel(h.gh.Labels[65], "review:go") {
				t.Errorf("the retry must not consume the trigger label: %v", h.gh.Labels[65])
			}
		case StateBlocked:
			i = credentialRetries + 3
		}
	}
	if retries == 0 {
		t.Fatalf("a credential failure blocked immediately instead of retrying\n%s", logs)
	}
	if !strings.Contains(blocked, "credential is invalid") {
		t.Fatalf("after the retries the block should name the credential, got %q\n%s", blocked, logs)
	}
}

// The base branch is merged in before the agent runs, so a long-lived branch is not
// checked against a tree that main has already fixed.
func TestTheBaseIsMergedBeforeTheRun(t *testing.T) {
	h := newHarness(t)
	h.addIssue(93, "Add metrics", "instrument the API")
	drv := &stubDriver{file: prompts.SummaryFile, content: "## What changed\n- x\n"}
	e, logs := h.engine(t, drv)
	ctx := context.Background()
	if _, err := e.Tick(ctx); err != nil {
		t.Fatalf("first Tick: %v\n%s", err, logs)
	}

	// main moves while the branch exists.
	other := filepath.Join(t.TempDir(), "base")
	gitRun(t, filepath.Dir(other), "clone", "-q", h.bare, other)
	if err := os.WriteFile(filepath.Join(other, "fix.txt"), []byte("fixed\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitRun(t, other, "add", "-A")
	gitRun(t, other, "commit", "-qm", "fix: on main")
	gitRun(t, other, "push", "-q", "origin", "main")

	h.gh.IssueComments[93] = []github.Comment{{ID: 9300, Author: "human", Body: "@demo-bot add a test"}}
	if _, err := e.Tick(ctx); err != nil {
		t.Fatalf("second Tick: %v\n%s", err, logs)
	}
	dir := filepath.Join(h.agent.Workroot, "demo", "issue-93")
	if _, err := os.Stat(filepath.Join(dir, "fix.txt")); err != nil {
		t.Errorf("main was not merged into the branch before the run: %v", err)
	}
	if !strings.Contains(logs.String(), "merged main into the branch") {
		t.Errorf("the log should record the merge:\n%s", logs.String())
	}
}
