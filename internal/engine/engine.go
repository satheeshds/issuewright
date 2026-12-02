// Package engine is the tick loop: discover events, plan work, run it, verify it,
// publish it — and refuse everything the workflow's Perms did not claim.
package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/satheeshds/issuewright/internal/brain"
	"github.com/satheeshds/issuewright/internal/checks"
	"github.com/satheeshds/issuewright/internal/config"
	"github.com/satheeshds/issuewright/internal/findings"
	"github.com/satheeshds/issuewright/internal/github"
	"github.com/satheeshds/issuewright/internal/state"
	"github.com/satheeshds/issuewright/internal/workflow"
	"github.com/satheeshds/issuewright/internal/worktree"
	"github.com/satheeshds/issuewright/prompts"
)

// Job states reported by the engine.
const (
	StatePlanned = "planned" // dry run: resolved, not executed
	StateRunning = "running"
	StateDone    = "done"
	StateBlocked = "blocked"
	StateSkipped = "skipped"
	// StateAsking is a run that ended with a question on GitHub. It is not a
	// failure: the branch, the draft pull request and the session are all kept,
	// and the next human comment continues the same agent.
	StateAsking = "asking"
	// StateRetrying is a run that failed for a reason that is not the job's fault — a
	// rejected credential — and will be tried again without a human.
	StateRetrying = "retrying"
)

// Options configure an Engine.
type Options struct {
	Agent    config.AgentConfig
	Repo     config.Repo
	DryRun   bool
	Override config.Overrides
	GitHub   github.Client
	Log      io.Writer
	Verbose  bool
	// Now is injectable for tests.
	Now func() time.Time
	// Driver overrides brain registry lookup (tests, and --brain when the driver
	// needs construction arguments).
	Driver brain.Driver
	// Profile overrides loading .agent/agent.yaml (tests).
	Profile *config.Profile
	// Force ignores previous claims: a job already marked done (or blocked), and
	// a review of the same commit, are run again. This is the supported way to say
	// "do it again", instead of deleting state files by hand.
	Force bool
}

// Result is what one job did.
type Result struct {
	Repo     string
	Kind     string
	Workflow string
	Number   int
	State    string
	Detail   string
}

// StatusRow is one line of `issuewright status`.
type StatusRow struct {
	Repo     string `json:"repo"`
	Kind     string `json:"kind"`
	Number   int    `json:"number"`
	Workflow string `json:"workflow"`
	State    string `json:"state"`
	Detail   string `json:"detail"`
	// Turns and CostUSD come from the conversation, so a long-running agent is
	// visible as more than "a job".
	Turns   int     `json:"turns,omitempty"`
	CostUSD float64 `json:"cost_usd,omitempty"`
	Session string  `json:"session,omitempty"`
}

// Engine runs workflows for one repo.
type Engine struct {
	opt   Options
	prof  *config.Profile
	store *state.Store
	wts   *worktree.Manager
	now   func() time.Time
}

// New builds an Engine for one repo.
func New(opt Options) (*Engine, error) {
	if opt.GitHub == nil {
		return nil, errors.New("engine: a github.Client is required")
	}
	if opt.Log == nil {
		opt.Log = io.Discard
	}
	if opt.Now == nil {
		opt.Now = time.Now
	}
	if opt.Repo.Name == "" || opt.Repo.Slug == "" {
		return nil, fmt.Errorf("engine: repo name and slug are required (got %q/%q)", opt.Repo.Name, opt.Repo.Slug)
	}

	prof := opt.Profile
	if prof == nil {
		var err error
		prof, err = config.LoadProfile(opt.Repo.Path)
		if err != nil {
			return nil, err
		}
	}
	if err := prof.Validate(); err != nil {
		return nil, err
	}
	for _, name := range workflow.Names() {
		if msg := prof.PickupConflict(name); msg != "" && opt.Verbose {
			fmt.Fprintf(opt.Log, "[%s] warning: %s\n", opt.Repo.Name, msg)
		}
	}

	choice := config.ResolveBrain(opt.Agent, opt.Repo, prof, opt.Override)
	if !brain.ValidThinking(choice.Thinking) {
		return nil, fmt.Errorf("engine: thinking level %q is not one of %v", choice.Thinking, brain.ThinkingLevels)
	}
	if opt.Driver == nil {
		if _, err := brain.Get(choice.Name); err != nil {
			return nil, err
		}
	}

	if cli, ok := opt.GitHub.(*github.CLI); ok && cli.Token == "" {
		cli.Token = tokenFor(opt.Repo)
	}
	stateDir := filepath.Join(filepath.Dir(opt.Agent.Workroot), "state")
	return &Engine{
		opt:   opt,
		prof:  prof,
		store: state.New(stateDir),
		wts: worktree.New(worktree.Options{
			CloneDir:     opt.Repo.Path,
			WorkRoot:     filepath.Join(opt.Agent.Workroot, opt.Repo.Name),
			BaseBranch:   prof.BaseBranch,
			BranchPrefix: prof.BranchPrefix,
			Token:        tokenFor(opt.Repo),
			GhBin:        opt.Agent.GhBin,
			Committer:    opt.Repo.Bot,
			KeptDir:      filepath.Join(stateDir, opt.Repo.Name),
		}),
		now: opt.Now,
	}, nil
}

// SetForce makes the next runs ignore previous claims (see Options.Force).
func (e *Engine) SetForce(v bool) { e.opt.Force = v }

// Profile exposes the loaded profile (used by --dry-run reporting and tests).
func (e *Engine) Profile() *config.Profile { return e.prof }

// reloadProfile re-reads the profile after the clone has advanced. An injected
// profile (tests, --dry-run) is left alone.
func (e *Engine) reloadProfile() error {
	if e.opt.Profile != nil {
		return nil
	}
	prof, err := config.LoadProfile(e.opt.Repo.Path)
	if err != nil {
		return fmt.Errorf("reload profile: %w", err)
	}
	if err := prof.Validate(); err != nil {
		return err
	}
	e.prof = prof
	return nil
}

// BrainChoice is the resolved brain for this repo.
func (e *Engine) BrainChoice() config.BrainChoice {
	return config.ResolveBrain(e.opt.Agent, e.opt.Repo, e.prof, e.opt.Override)
}

func (e *Engine) logf(format string, args ...any) {
	fmt.Fprintf(e.opt.Log, "[%s] "+format+"\n", append([]any{e.opt.Repo.Name}, args...)...)
}

// discover turns GitHub state into candidate events.
func (e *Engine) discover(ctx context.Context) ([]workflow.Event, []github.Issue, []github.PR, error) {
	var events []workflow.Event

	forceLabel := e.prof.Issue.ForceLabel
	byLabel := e.prof.PickupMode("implement") == "label"

	// Assignment and labelling are independent triggers. In label mode the label
	// alone is enough, which matters when assigning an App bot is not possible.
	var issues []github.Issue
	if byLabel && forceLabel != "" {
		labeled, err := e.opt.GitHub.ListIssuesWithLabel(ctx, e.opt.Repo.Slug, forceLabel)
		if err != nil {
			return nil, nil, nil, fmt.Errorf("list issues labelled %s: %w", forceLabel, err)
		}
		issues = labeled
		for _, is := range issues {
			events = append(events, workflow.Event{
				Kind: workflow.IssueLabel, Number: is.Number, Title: is.Title, Labels: is.Labels,
			})
		}
	} else {
		assigned, err := e.opt.GitHub.ListAssignedIssues(ctx, e.opt.Repo.Slug, e.opt.Repo.Bot)
		if err != nil {
			return nil, nil, nil, fmt.Errorf("list assigned issues: %w", err)
		}
		issues = assigned
		for _, is := range issues {
			events = append(events, workflow.Event{
				Kind: workflow.IssueAssigned, Number: is.Number, Title: is.Title, Labels: is.Labels,
			})
			if hasLabel(is.Labels, forceLabel) {
				events = append(events, workflow.Event{
					Kind: workflow.IssueLabel, Number: is.Number, Title: is.Title, Labels: is.Labels,
				})
			}
		}
	}

	prs, err := e.opt.GitHub.ListReviewRequestedPRs(ctx, e.opt.Repo.Slug, e.opt.Repo.Bot)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("list review requests: %w", err)
	}
	seenPR := map[int]bool{}
	for _, pr := range prs {
		seenPR[pr.Number] = true
		events = append(events, workflow.Event{
			Kind: workflow.PROpened, Number: pr.Number, Title: pr.Title, Labels: pr.Labels,
		})
	}
	// A label on the PR, for repos where GitHub refuses to request review from a
	// bot ("Could not resolve user with login …").
	if label := e.prof.Issue.ReviewLabel; label != "" && e.prof.Workflow("review").EnabledOr(true) {
		labelled, err := e.opt.GitHub.ListPRsWithLabel(ctx, e.opt.Repo.Slug, label)
		if err != nil {
			return nil, nil, nil, fmt.Errorf("list prs labelled %s: %w", label, err)
		}
		for _, pr := range labelled {
			if seenPR[pr.Number] {
				continue
			}
			seenPR[pr.Number] = true
			prs = append(prs, pr)
			// The label that matched is guaranteed on the event, whatever the
			// client reported: discovery has already proven it is there.
			labels := pr.Labels
			if !hasLabel(labels, label) {
				labels = append(append([]string{}, labels...), label)
			}
			events = append(events, workflow.Event{
				Kind: workflow.PRLabel, Number: pr.Number, Title: pr.Title, Labels: labels,
			})
		}
	}
	return events, issues, prs, nil
}

// labelDefaults names the label each trigger means in this repo.
func (e *Engine) labelDefaults() workflow.LabelDefaults {
	return workflow.LabelDefaults{
		Issue: e.prof.Issue.ForceLabel,
		PR:    e.prof.Issue.ReviewLabel,
	}
}

func (e *Engine) enabled() func(workflow.Workflow) bool {
	return func(w workflow.Workflow) bool {
		return e.prof.Workflow(w.Name()).EnabledOr(true)
	}
}

// Tick runs one pass: every pending event that a workflow accepts, one at a time.
func (e *Engine) Tick(ctx context.Context) ([]Result, error) {
	lock, err := e.store.TryLock(e.opt.Repo.Name)
	if err != nil {
		if errors.Is(err, state.ErrLocked) {
			e.logf("another tick holds the lock; skipping this pass")
			return nil, nil
		}
		return nil, err
	}
	defer lock.Release()

	// Anything still marked "running" cannot be: a run happens inside a tick, and this
	// tick holds the repo's lock. Such a claim belongs to a process that is gone.
	e.reapInterruptedClaims(ctx)

	if err := e.wts.EnsureClone(ctx, e.opt.Repo.Slug); err != nil {
		return nil, err
	}
	// The clone may have just advanced: re-read the profile so a change on the
	// base branch is honoured by this tick, not the next one.
	if err := e.reloadProfile(); err != nil {
		return nil, err
	}

	events, issues, prs, err := e.discover(ctx)
	if err != nil {
		return nil, err
	}
	byIssue := map[int]github.Issue{}
	for _, is := range issues {
		byIssue[is.Number] = is
	}
	byPR := map[int]github.PR{}
	for _, pr := range prs {
		byPR[pr.Number] = pr
	}

	var results []Result
	for _, sel := range workflow.Plan(events, e.enabled(), e.labelDefaults()) {
		if r, ok := e.suppressed(sel); ok {
			results = append(results, r)
			continue
		}
		res := e.dispatch(ctx, sel, byIssue[sel.Event.Number], byPR[sel.Event.Number], nil)
		results = append(results, res)
		if res.State == StateBlocked && !e.opt.DryRun {
			// One block per tick is enough: a storm of blocks buries the issue.
			e.logf("stopping this pass after a blocked %s#%d", sel.Workflow.Name(), res.Number)
			break
		}
	}

	// Turns come after the trigger-driven work: an issue that was just picked up
	// is not stuck behind a chat follow-up, and a follow-up is not stuck behind a
	// ninety-minute build.
	results = append(results, e.turnLoop(ctx)...)
	results = append(results, e.respondLoop(ctx)...)
	// A claim outliving its issue is how the status page ends up nagging about work
	// that was merged or closed, so drop those before anything else looks at them.
	e.pruneClosedClaims(ctx, issues, prs)
	// A conversation whose target is done is history: archive it, so the audit
	// trail keeps the turns and the cost and the live set keeps only what is real.
	e.archiveClosedConversations(ctx, issues, prs)
	e.cleanupMerged(ctx)
	return results, nil
}

// reapInterruptedClaims settles claims that cannot possibly be running.
//
// The per-repo lock is the proof: a run happens inside a tick, and a tick holds the
// lock. So a claim that still says "running" while we hold it belongs to a process
// that is gone — killed by a restart, a deploy, or the OOM killer. Left alone, the
// claim keeps the target's in-progress label, and suppression then skips that target
// for ever: the page shows "running" for hours and nothing ever retries.
//
// The conversation decides what it becomes. If it was waiting for an answer, the
// question is still unanswered and the claim says so; otherwise the run is blocked,
// with a comment that says what happened and how to retry.
func (e *Engine) reapInterruptedClaims(ctx context.Context) {
	if e.opt.DryRun {
		return
	}
	claims, err := e.store.Claims(e.opt.Repo.Name)
	if err != nil {
		e.logf("warning: could not read claims: %v", err)
		return
	}
	for _, c := range claims {
		if c.State != StateRunning {
			continue
		}
		if conv, ok, _ := e.store.LoadConversation(e.opt.Repo.Name, c.Workflow, c.Number); ok &&
			conv.State == state.ConversationAsking {
			c.State = StateAsking
			c.Detail = "waiting for an answer: " + firstLine(conv.LastQuestion)
			if err := e.store.SaveClaim(c); err != nil {
				e.logf("warning: could not save the claim: %v", err)
			}
			e.logf("%s#%d: the run was interrupted while waiting for an answer; still waiting", c.Workflow, c.Number)
			continue
		}
		c.State = StateBlocked
		c.Detail = "the run was interrupted before it finished: the process that owned it is gone (a restart or a kill). " +
			"The branch keeps whatever it had"
		if err := e.store.SaveClaim(c); err != nil {
			e.logf("warning: could not save the claim: %v", err)
		}
		e.logf("%s#%d: the run was interrupted; marked blocked so it can be retried", c.Workflow, c.Number)
		e.blockedLabels(ctx, c.Workflow, c.Number)
		label := e.prof.Issue.BlockedLabel
		if c.Workflow == "review" {
			label = e.prof.Issue.ReviewLabel
		}
		_ = e.opt.GitHub.Comment(ctx, e.opt.Repo.Slug, c.Number, fmt.Sprintf(
			"⚠️ **%s** was interrupted before it finished: the process running it is gone (a restart or a kill). "+
				"Nothing is lost — the branch keeps whatever it had. Add `%s` to try again.",
			e.opt.Repo.Bot, label))
	}
}

// suppressed skips work that is already in flight, finished, or blocked by a
// human. This is what makes the tick idempotent.
func (e *Engine) suppressed(sel workflow.Selection) (Result, bool) {
	base := Result{Repo: e.opt.Repo.Name, Kind: string(sel.Event.Kind),
		Workflow: sel.Workflow.Name(), Number: sel.Event.Number}

	labels := sel.Event.Labels
	life := e.lifecycleLabels(sel.Workflow.Name(), labels)
	if hasLabel(labels, life.inProgress) {
		base.State, base.Detail = StateSkipped, "already in progress"
		return base, true
	}
	if hasLabel(labels, life.blocked) && !life.retryRequested {
		base.State, base.Detail = StateSkipped, "blocked; "+life.retry
		return base, true
	}
	if hasLabel(labels, life.done) && !life.retryRequested {
		base.State, base.Detail = StateSkipped, "already done"
		return base, true
	}
	// A question is not a failure: the agent is waiting for a human on the issue
	// thread, and the next human comment is what wakes it. Re-dispatching it here
	// would ask the same question again on every tick.
	if hasLabel(labels, e.prof.Issue.QuestionLabel) {
		base.State, base.Detail = StateSkipped, "waiting for an answer on the issue"
		return base, true
	}
	if e.opt.Force {
		return Result{}, false
	}
	// A blocked claim is only authoritative while the blocked label is present.
	// The label was checked above, so reaching here with a blocked claim means a
	// human removed the label and wants another attempt — which is exactly what the
	// block comment promises.
	// Labels mirror the conversation; where they disagree the label wins, because
	// removing it is how a human says "carry on". A conversation still marked
	// asking whose label is gone becomes workable again.
	if conv, found := e.store.FindConversation(e.opt.Repo.Name, sel.Workflow.Name(), sel.Event.Number); found &&
		conv.State == state.ConversationAsking {
		e.logf("%s#%d: question label removed, continuing", sel.Workflow.Name(), sel.Event.Number)
		conv.State = state.ConversationWorking
		if err := e.store.SaveConversation(conv); err != nil {
			e.logf("warning: could not save the conversation: %v", err)
		}
	}

	claim, ok, err := e.store.LoadClaim(e.opt.Repo.Name, sel.Workflow.Name(), sel.Event.Number)
	if err == nil && ok && claim.State == StateBlocked {
		e.logf("%s#%d: blocked label removed, retrying (previous failure: %s)",
			sel.Workflow.Name(), sel.Event.Number, firstLines(claim.Detail, 1))
		if err := e.store.DeleteClaim(e.opt.Repo.Name, sel.Workflow.Name(), sel.Event.Number); err != nil {
			e.logf("warning: could not clear the blocked claim: %v", err)
		}
	}
	return Result{}, false
}

// lifecycle is the label set that means "this job is in flight / finished" for one
// workflow, and how a human asks for another attempt.
//
// It exists because suppression used to look only at the issue labels. A blocked
// review carries review:blocked, which nothing checked, so every tick re-dispatched
// it, the worktree preparation failed again, and the same "could not finish this"
// comment was posted again — seventy-seven times on one pull request before anyone
// noticed.
type lifecycle struct {
	inProgress, blocked, done string
	// retryRequested is set when the event itself is the human asking again, which for
	// a review is re-adding the trigger label.
	retryRequested bool
	retry          string
}

func (e *Engine) lifecycleLabels(workflowName string, labels []string) lifecycle {
	if workflowName == "review" {
		return lifecycle{
			inProgress: e.prof.Issue.ReviewInProgressLabel,
			blocked:    e.prof.Issue.ReviewBlockedLabel,
			// No "done": a reviewed pull request is not a finished one. The
			// reviewed:<sha> guard is what stops a second review of the same revision,
			// and a new push must be reviewable without removing a label.
			// "Add review:go back" is the documented retry. The label is consumed when
			// the review is claimed, so its presence means a human asked and has not
			// been served yet — whatever event discovered the pull request.
			retryRequested: hasLabel(labels, e.prof.Issue.ReviewLabel),
			retry:          "add " + e.prof.Issue.ReviewLabel + " to review again",
		}
	}
	return lifecycle{
		inProgress: e.prof.Issue.InProgressLabel,
		blocked:    e.prof.Issue.BlockedLabel,
		done:       e.prof.Issue.DoneLabel,
		retry:      "re-assign to retry",
	}
}

// dispatch runs one workflow for one event.
//
// pending holds the human comments this run answers: empty for a fresh trigger,
// non-empty for a turn on an existing conversation. Either way the run continues
// the target's conversation, so the same agent keeps its history.
func (e *Engine) dispatch(ctx context.Context, sel workflow.Selection, issue github.Issue, pr github.PR, pending []github.Comment) Result {
	wf := sel.Workflow
	perms := wf.Perms()
	res := Result{Repo: e.opt.Repo.Name, Kind: string(sel.Event.Kind), Workflow: wf.Name(), Number: sel.Event.Number}

	// Build the job description.
	title, body, labels := sel.Event.Title, "", sel.Event.Labels
	branch := e.wts.IssueBranch(sel.Event.Number)
	workdir := e.wts.IssuePath(sel.Event.Number)
	var resume bool

	if wf.Name() == "implement" {
		if issue.Number != 0 {
			title, body, labels = issue.Title, issue.Body, issue.Labels
		}
		// Prepare the worktree before the prompt so resume state is known. A dry
		// run must not touch the filesystem beyond the clone.
		if e.opt.DryRun {
			resume = dirExists(workdir)
		} else {
			if err := e.wts.EnsureClone(ctx, e.opt.Repo.Slug); err != nil {
				return e.blocked(res, perms, fmt.Errorf("clone: %w", err))
			}
			path, br, resumed, err := e.wts.EnsureIssue(ctx, sel.Event.Number)
			if err != nil {
				return e.blocked(res, perms, fmt.Errorf("prepare worktree: %w", err))
			}
			workdir, branch, resume = path, br, resumed
		}
	} else {
		if pr.Number != 0 {
			title, body, labels = pr.Title, pr.Body, pr.Labels
			if pr.HeadRef != "" {
				branch = pr.HeadRef
			}
		}
		if !e.opt.DryRun {
			path, kept, err := e.wts.EnsureReview(ctx, sel.Event.Number)
			if err != nil {
				return e.blocked(res, perms, fmt.Errorf("prepare review worktree: %w", err))
			}
			if kept != "" {
				e.logf("review#%d: kept work that was on no remote in %s", res.Number, kept)
				_ = e.opt.GitHub.Comment(ctx, e.opt.Repo.Slug, sel.Event.Number, fmt.Sprintf(
					"The review worktree held a commit that was on no remote, so I kept it rather than "+
						"throwing it away: `%s`. The review below is of the current head.", kept))
			}
			workdir = path
		} else {
			workdir = e.wts.ReviewPath(sel.Event.Number)
		}
	}

	// Bring the base branch in before the agent looks at the tree. A long-lived branch
	// silently rots against main, and then fails checks that main has already fixed.
	baseNote := ""
	if wf.Name() == "implement" && !e.opt.DryRun {
		merged, conflicts, mErr := e.wts.MergeBase(ctx, workdir)
		switch {
		case mErr != nil:
			e.logf("warning: could not merge %s: %v", e.prof.BaseBranch, mErr)
		case len(conflicts) > 0:
			baseNote = fmt.Sprintf("`%s` has moved and merging it conflicts in: %s. Resolve that first, or your "+
				"checks will be run against a tree that cannot build.", e.prof.BaseBranch, strings.Join(conflicts, ", "))
			e.logf("%s#%d: merging %s conflicts in %s; telling the agent", wf.Name(), res.Number,
				e.prof.BaseBranch, strings.Join(conflicts, ", "))
		case merged:
			baseNote = "`" + e.prof.BaseBranch + "` was merged into this branch before you started, so you are on a " +
				"current tree."
			e.logf("%s#%d: merged %s into the branch", wf.Name(), res.Number, e.prof.BaseBranch)
		}
	}

	rules, err := e.rulesFor(wf.Name())
	if err != nil {
		return e.blocked(res, perms, err)
	}

	// Reviewing a branch that its own implement run has not finished is a race by
	// construction: the reviewer reads one revision, the author pushes another, and
	// the review comes back as a 422 or as stale findings. Wait for the author.
	if wf.Name() == "review" && branch != "" &&
		e.prof.Workflow("implement").EnabledOr(true) {
		if conv, ok := e.store.ConversationByBranch(e.opt.Repo.Name, branch); ok &&
			(conv.State == state.ConversationWorking || conv.State == state.ConversationAsking) {
			res.State = StateSkipped
			res.Detail = fmt.Sprintf("the author is mid-run on %s (turn %d); reviewing it now would review a "+
				"moving branch", branch, conv.Turns)
			e.logf("skipping review#%d: %s", res.Number, res.Detail)
			return res
		}
	}

	// The conversation is the identity of "this agent on this target". It is
	// loaded first because the prompt needs to know which turn this is, and it is
	// saved at the end (or on the way out) because the next tick reads it.
	conv, convOK, err := e.store.LoadConversation(e.opt.Repo.Name, wf.Name(), sel.Event.Number)
	if err != nil {
		e.logf("warning: could not read the conversation for %s#%d: %v", wf.Name(), sel.Event.Number, err)
	}
	if !convOK {
		conv = state.Conversation{
			Repo: e.opt.Repo.Name, Workflow: wf.Name(), Number: sel.Event.Number,
			SessionID: state.SessionIDFor(e.opt.Repo.Name, wf.Name(), sel.Event.Number, 0),
			OpenedAt:  e.now(), State: state.ConversationWorking,
		}
	}
	conv.Cwd, conv.Branch = workdir, branch
	turn := conv.Turns + 1

	job := workflow.Job{
		Kind:       sel.Event.Kind,
		Repo:       e.opt.Repo.Slug,
		Number:     sel.Event.Number,
		Title:      title,
		Body:       body,
		Labels:     labels,
		Branch:     branch,
		BaseBranch: e.prof.BaseBranch,
		Workdir:    workdir,
		Rules:      rules,
		Protect: workflow.Protect{
			WriteDenylist: e.prof.Protect.WriteDenylist,
			NeverRun:      e.prof.Protect.NeverRun,
			SecretPaths:   e.prof.Protect.SecretPaths,
		},
		Notes:        e.prof.Prompt.Notes,
		DryRun:       e.opt.DryRun,
		Turn:         turn,
		Conversation: conv.SessionID,
		Comments:     turnComments(pending),
		LastQuestion: conv.LastQuestion,
		LastReview:   conv.LastReview,
		BaseNote:     baseNote,
	}

	// A review is per revision: the same head commit must not be reviewed on every
	// tick, and a new push must be.
	// With label-driven reviews the PR's labels are the state machine, so the same
	// commit can be reviewed again by re-adding the trigger label. The claim-based
	// guard stays for the other triggers (a requested review, a mention), which
	// have no label to reset.
	alreadyReviewed := convOK && conv.ReviewedSHA != "" && conv.ReviewedSHA == pr.HeadRefOID
	if claim, ok, _ := e.store.LoadClaim(e.opt.Repo.Name, wf.Name(), sel.Event.Number); ok &&
		claim.Detail == "reviewed:"+pr.HeadRefOID && claim.State == StateDone {
		alreadyReviewed = true
	}
	if wf.Name() == "review" && sel.Event.Kind != workflow.PRLabel &&
		pr.HeadRefOID != "" && !e.opt.Force && len(pending) == 0 && alreadyReviewed {
		res.State = StateSkipped
		res.Detail = "already reviewed " + pr.HeadRefOID[:7]
		e.logf("skipping review#%d: already reviewed %s (session %s)", res.Number, pr.HeadRefOID[:7], conv.SessionID)
		return res
	}

	choice := e.choiceFor(labels, wf.Name())
	driver, err := e.driverFor(choice)
	if err != nil {
		return e.blocked(res, perms, err)
	}
	caps := driver.Caps()
	// A driver that can name a conversation gets the identity and resumes from
	// there, with no "continue the latest session here" guesswork and no
	// commit-summary stand-in. A driver that cannot keeps today's behaviour.
	job.Resume = resume && !caps.Conversation
	spec, err := wf.Prompt(job)
	if err != nil {
		return e.blocked(res, perms, err)
	}
	spec.Model, spec.Thinking = choice.Model, choice.Thinking
	if !caps.Model {
		spec.Model = ""
	}
	if !caps.Thinking {
		spec.Thinking = ""
	}
	spec.Workdir = workdir
	spec.Timeout = time.Duration(e.opt.Agent.MaxRunMinutes) * time.Minute
	if caps.Conversation {
		spec.Conversation = conv.SessionID
	} else {
		spec.Continue = resume && caps.Resume
		if resume && !caps.Resume {
			if summary, serr := e.wts.CommitSummary(ctx, workdir, 10); serr == nil {
				spec.Prompt += "\n\nWork already on this branch:\n" + summary + "\n"
			}
		}
	}

	if e.opt.DryRun {
		res.State = StatePlanned
		res.Detail = fmt.Sprintf("brain=%s model=%q thinking=%q branch=%s turn=%d session=%s checks=%d prompt=%dB",
			choice.Name, spec.Model, spec.Thinking, branch, turn, conv.SessionID,
			len(checks.Select(e.prof, dryChanged(e.prof))), len(spec.Prompt))
		e.logf("dry run %s#%d (%s): %s", wf.Name(), res.Number, sel.Event.Kind, res.Detail)
		if e.opt.Verbose {
			fmt.Fprintf(e.opt.Log, "----- prompt -----\n%s\n------------------\n", spec.Prompt)
		}
		return res
	}

	// Claim it visibly, then run.
	if perms.Label {
		if err := e.claimLabels(ctx, wf.Name(), sel.Event.Number); err != nil {
			return e.blocked(res, perms, err)
		}
	}
	attempt := e.store.NextAttempt(e.opt.Repo.Name, wf.Name(), sel.Event.Number)
	// Announce only the first attempt: a retry that says "picked this up" again is how a
	// transient failure turns into noise.
	if perms.Comment && turn == 1 && len(pending) == 0 && attempt == 1 {
		_ = e.opt.GitHub.Comment(ctx, e.opt.Repo.Slug, sel.Event.Number, fmt.Sprintf(
			"🤖 **%s** picked this up on `%s`.\n\nI'll report back here; the details go to the run log.", e.opt.Repo.Bot, branch))
	}
	claim := state.Claim{Repo: e.opt.Repo.Name, Workflow: wf.Name(), Number: sel.Event.Number,
		Kind: string(sel.Event.Kind), Branch: branch, Attempt: attempt, Started: e.now(), State: StateRunning}
	// Keep the previous failure's text: if this run fails the same way, the block is a
	// repetition and must not be commented again.
	if prev, ok, _ := e.store.LoadClaim(e.opt.Repo.Name, wf.Name(), sel.Event.Number); ok {
		claim.Detail = prev.Detail
	}
	if err := e.store.SaveClaim(claim); err != nil {
		e.logf("warning: could not save claim: %v", err)
	}

	logPath, err := e.store.LogPath(e.opt.Agent.Logdir, e.opt.Repo.Name, wf.Name(), sel.Event.Number, e.now())
	if err != nil {
		return e.blocked(res, perms, fmt.Errorf("run log: %w", err))
	}
	logFile, err := os.Create(logPath)
	if err != nil {
		return e.blocked(res, perms, fmt.Errorf("run log: %w", err))
	}
	defer logFile.Close()
	runLog := io.MultiWriter(bestEffort{logFile}, bestEffort{e.opt.Log})
	fmt.Fprintf(runLog, "# issuewright %d#%d workflow=%s attempt=%d brain=%s workdir=%s\n",
		sel.Event.Number, res.Number, wf.Name(), attempt, choice.Name, workdir)

	e.logf("running %s#%d with %s%s%s (branch %s, log %s)", wf.Name(), res.Number, choice.Name,
		optSuffix(" model=", choice.Model), optSuffix(" thinking=", choice.Thinking), branch, logPath)
	runRes, runErr := driver.Run(ctx, spec, runLog)

	// Flush for the enforcement scan, but keep the handle open: the checks write
	// to the same log, and a closed file would SIGPIPE the check commands.
	_ = logFile.Sync()

	fail := func(reason string) Result {
		out := e.blocked(res, perms, errors.New(reason))
		// The comments are marked answered even though the run failed: otherwise
		// the same comment would start a failing turn on every tick. A human reply
		// takes the next turn, which is the retry.
		e.saveConversation(&conv, state.ConversationBlocked, pending, 0)
		return out
	}

	if runErr != nil {
		e.preserveWork(ctx, workdir, perms)
		return fail(fmt.Sprintf("%s failed: %v", choice.Name, runErr))
	}
	e.logf("finished %s#%d in %s (exit %d, cost %.4f)", wf.Name(), res.Number, runRes.Duration.Round(time.Second), runRes.ExitCode, runRes.CostUSD)

	// Hard rules, enforced rather than trusted.
	if blocked, err := e.readBlocked(workdir); err != nil {
		return fail(err.Error())
	} else if blocked != "" {
		return fail("the agent stopped to ask:\n\n" + blocked)
	}
	if violations, err := e.forbiddenCalls(logPath); err != nil {
		e.logf("warning: could not scan the run log: %v", err)
	} else if len(violations) > 0 {
		return fail("the agent ran commands the profile forbids:\n\n- " + strings.Join(violations, "\n- "))
	}

	var changed []string
	var proposedPatch string
	if perms.Checks {
		changed, err = e.wts.ChangedFiles(ctx, workdir)
		if err != nil {
			return fail(fmt.Sprintf("list changed files: %v", err))
		}
		if e.opt.Verbose {
			e.logf("changed files: %v", changed)
		}
		// Paths the profile says are "prepare, don't push": keep the diff, put the
		// worktree back, and hand the patch to the human in the PR body. This is the
		// only way a bot can propose a CI change when it may not push workflows.
		if proposed := checks.Filter(e.prof.Protect.ProposeOnly, changed); len(proposed) > 0 {
			patch, perr := e.wts.DiffPaths(ctx, workdir, "origin/"+e.prof.BaseBranch, proposed)
			if perr != nil {
				return fail(fmt.Sprintf("read the proposed patch: %v", perr))
			}
			// Restore them to the *base*, not to HEAD: an earlier run may have
			// committed them already, and the push is judged on the net change.
			if err := e.wts.RevertPaths(ctx, workdir, "origin/"+e.prof.BaseBranch, proposed); err != nil {
				return fail(fmt.Sprintf("put back propose-only paths: %v", err))
			}
			if err := e.wts.CommitPaths(ctx, workdir,
				"chore: propose CI changes in the pull request body", proposed); err != nil {
				return fail(fmt.Sprintf("commit the propose-only revert: %v", err))
			}
			proposedPatch = patch
			e.logf("propose-only: %d path(s) kept as a patch, not pushed: %v", len(proposed), proposed)
			// The worktree no longer differs there, so re-read what actually changed.
			if changed, err = e.wts.ChangedFiles(ctx, workdir); err != nil {
				return fail(fmt.Sprintf("list changed files: %v", err))
			}
		}
		if secrets := checks.SecretFilesExcept(e.prof.Protect.SecretPaths, e.prof.Protect.SecretExcept, changed); len(secrets) > 0 {
			return fail("the change touches secret files:\n\n- " + strings.Join(secrets, "\n- "))
		}
	}

	summary, err := e.readSummary(workdir)
	if err != nil {
		return fail(err.Error())
	}
	reviewBody, err := e.readReview(workdir)
	if err != nil {
		return fail(err.Error())
	}
	question, err := e.readQuestion(workdir)
	if err != nil {
		return fail(err.Error())
	}
	// A report is a claim, and "Fixed in <sha>" is a claim a human will act on. Check
	// it before it becomes the pull request body.
	if wf.Name() != "review" {
		if err := e.verifyClaims(ctx, workdir, summary); err != nil {
			return fail(err.Error())
		}
	}
	// Forget the artifacts once they are read. The worktree outlives the run, so a
	// QUESTION.md left behind would be re-read by the next turn as if it were new —
	// the same question again, every tick.
	e.clearArtifacts(workdir)

	var checkResults []checks.Result
	selected := checks.Select(e.prof, changed)
	if perms.Checks && len(changed) > 0 {
		runner := checks.New(checks.Options{Dir: workdir, Log: runLog})
		checkResults = runner.RunAll(ctx, selected)
		checkResults = e.markPreexisting(ctx, selected, checkResults, runLog)
	}

	// Denylisted paths are checked *after* the generators ran: a file the profile
	// forbids editing by hand is allowed when a drift check regenerated it, which is
	// how `make openapi` legitimately rewrites packages/openapi/**. Without this, the
	// documented workflow (edit handler → regenerate) blocked itself.
	if perms.Checks {
		denied, broken := e.handEdits(changed, selected, checkResults)
		if len(denied) > 0 {
			msg := "the agent edited files the profile forbids:\n\n- " + strings.Join(denied, "\n- ")
			if len(broken) > 0 {
				// The usual cause is not a hand edit: the generator that owns those
				// paths never ran, so the files could not be regenerated. Say so, or
				// the message sends people looking for a problem that is not there.
				msg += "\n\nthe generator that owns them failed, so they could not be regenerated:\n- " +
					strings.Join(broken, "\n- ")
			} else {
				msg += "\n\n(regenerated output is allowed when a drift check produced it)"
			}
			return fail(msg)
		}
	}

	// Publish.
	detail := ""
	switch {
	case wf.Name() == "review":
		if perms.Write {
			return fail("a review workflow must not claim Write")
		}
		if question != "" {
			// Asking is not reviewing: a half-review with a question buried in it
			// reads as a verdict, and a review cannot be edited. The question is
			// posted by ask(), as a comment.
			break
		}
		// The head may have moved while the reviewer was reading: the model had an
		// older diff, its line numbers are stale, and GitHub would reject the inline
		// comments (the 422 that lost a whole review). Skip instead, and let the next
		// tick review the new revision in the same conversation.
		reviewed, _ := e.wts.HeadSHA(ctx, workdir)
		if latest, gerr := e.opt.GitHub.GetPR(ctx, e.opt.Repo.Slug, res.Number); gerr == nil &&
			looksLikeSHA(latest.HeadRefOID) && looksLikeSHA(reviewed) && latest.HeadRefOID != reviewed {
			res.State = StateSkipped
			res.Detail = fmt.Sprintf("a new commit landed while reviewing (%s → %s); the next tick reviews it",
				shortSHA(reviewed), shortSHA(latest.HeadRefOID))
			e.logf("skipping review#%d: head moved from %s to %s during the run", res.Number,
				shortSHA(reviewed), shortSHA(latest.HeadRefOID))
			return res
		}
		if err := e.postReview(ctx, res.Number, reviewBody, runRes.Summary, workdir, reviewed, checkResults); err != nil {
			return fail(err.Error())
		}
		detail = "review posted"
		conv.ReviewedSHA = pr.HeadRefOID
		conv.LastReview = clip(reviewBody, lastReviewLimit)
		if pr.HeadRefOID != "" {
			detail = "reviewed:" + pr.HeadRefOID
		}
	default:
		if !perms.Write {
			return fail(wf.Name() + " cannot publish without Write permission")
		}
		prURL, err := e.publish(ctx, res.Number, branch, title, summary, runRes.Summary, proposedPatch, choice, checkResults)
		if err != nil {
			return fail(err.Error())
		}
		detail = prURL
		if perms.Comment {
			_ = e.opt.GitHub.Comment(ctx, e.opt.Repo.Slug, res.Number, fmt.Sprintf(
				"Draft pull request: %s\n\n**Checks**\n\n%s", prURL, checks.Summary(checkResults)))
		}
	}

	// A failed check beats a question: a red branch with an open question reads as
	// answerable, and the answer would arrive to a failing tree. One message says
	// both, so the human sees why the run stopped and what it wanted to know.
	if checks.Failed(checkResults) && wf.Name() != "review" {
		msg := "checks failed (the PR records why):\n\n" + checks.Summary(checkResults)
		if question != "" {
			msg = "the agent stopped to ask:\n\n" + question + "\n\n" + msg
		}
		out := e.blockedWithDetail(res, perms, msg)
		e.saveConversation(&conv, state.ConversationBlocked, pending, 0)
		return out
	}

	if question != "" {
		conv.LastQuestion = question
		out := e.ask(ctx, res, perms, question, detail)
		e.saveConversation(&conv, state.ConversationAsking, pending, runRes.CostUSD)
		return out
	}
	// The question was answered by this run: it is no longer an open thread.
	conv.LastQuestion = ""

	// Answer the comments this turn was started by, in their own threads. This is what
	// makes the author agent a conversation rather than a silent PR edit — and it runs
	// after the publish, because a reply saying "done" must arrive to a branch that is
	// actually done.
	if len(pending) > 0 && perms.Comment {
		body := turnReplyBody(runRes.Summary, summary)
		if err := e.verifyClaims(ctx, workdir, body); err != nil {
			return fail(err.Error())
		}
		for _, c := range turnReplyTargets(pending) {
			n := res.Number
			if c.IsReview && pr.Number != 0 {
				n = pr.Number // an inline comment is answered on the pull request
			}
			if err := e.opt.GitHub.ReplyToComment(ctx, e.opt.Repo.Slug, n, c, body); err != nil {
				e.logf("warning: could not reply to comment %d: %v", c.ID, err)
			}
		}
	}

	if perms.Label {
		e.finishLabels(ctx, wf.Name(), res.Number)
	}
	claim.State, claim.Detail = StateDone, detail
	_ = e.store.SaveClaim(claim)
	e.saveConversation(&conv, state.ConversationDone, pending, runRes.CostUSD)

	res.State, res.Detail = StateDone, detail
	return res
}

// pushBranch pushes, and on a rejection rebases onto the remote and tries once more.
//
// "Someone else pushed to your branch" is normal — a human amended it, another run
// pushed it, a propose_only revert landed — and it used to end the run with a raw
// non-fast-forward error after the work was already done. Now it is a rebase and a
// second attempt; only a real conflict blocks, and then it says which files.
func (e *Engine) pushBranch(ctx context.Context, dir, branch string) error {
	if err := e.opt.GitHub.PushBranch(ctx, dir, branch); err == nil {
		return nil
	} else {
		e.logf("push of %s rejected (%v); fetching and rebasing onto origin/%s", branch, firstLine(err.Error()), branch)
	}
	if err := e.wts.SyncBranch(ctx, dir, branch); err != nil {
		return fmt.Errorf("someone else pushed to %s and the rebase did not apply: %w "+
			"(your work is preserved on the branch; resolve it by hand and remove the blocked label)", branch, err)
	}
	if err := e.opt.GitHub.PushBranch(ctx, dir, branch); err != nil {
		return fmt.Errorf("push after rebase onto origin/%s: %w", branch, err)
	}
	e.logf("pushed %s after rebasing onto the remote", branch)
	return nil
}

// publish commits leftovers, pushes the branch, and opens or updates the PR.
func (e *Engine) publish(ctx context.Context, number int, branch, title, summary, brainSummary, proposedPatch string, choice config.BrainChoice, results []checks.Result) (string, error) {
	dir := e.wts.IssuePath(number)
	if branch == e.prof.BaseBranch {
		return "", fmt.Errorf("refusing to publish to the base branch %q", branch)
	}
	if !strings.HasPrefix(branch, e.prof.BranchPrefix) {
		return "", fmt.Errorf("refusing to publish branch %q: it does not start with %q", branch, e.prof.BranchPrefix)
	}

	// The agent's report is never committed, but always read first.
	body := e.prBody(number, summary, brainSummary, proposedPatch, choice, results)
	_ = os.Remove(filepath.Join(dir, prompts.SummaryFile))
	_ = os.Remove(filepath.Join(dir, prompts.BlockedFile))
	_ = os.Remove(filepath.Join(dir, prompts.ReviewFile))

	if ok, err := e.wts.CommitAll(ctx, dir, fmt.Sprintf("chore(agent): leftover work for #%d", number)); err != nil {
		return "", fmt.Errorf("commit leftovers: %w", err)
	} else if ok {
		e.logf("committed leftover changes for #%d", number)
	}

	if err := e.pushBranch(ctx, dir, branch); err != nil {
		return "", fmt.Errorf("push: %w", err)
	}

	pr, found, err := e.opt.GitHub.FindPRByHead(ctx, e.opt.Repo.Slug, branch)
	if err != nil {
		return "", fmt.Errorf("look up pull request: %w", err)
	}
	if found {
		if err := e.opt.GitHub.UpdatePRBody(ctx, e.opt.Repo.Slug, pr.Number, body); err != nil {
			return "", fmt.Errorf("update pull request: %w", err)
		}
		if e.prof.Workflow("implement").EnabledOr(true) {
			_ = e.opt.GitHub.Comment(ctx, e.opt.Repo.Slug, number, fmt.Sprintf("Updated #%d (%s).", pr.Number, pr.URL))
		}
		return pr.URL, nil
	}

	created, err := e.opt.GitHub.CreateDraftPR(ctx, e.opt.Repo.Slug, branch, e.prof.BaseBranch, prTitle(number, title), body)
	if err != nil {
		return "", fmt.Errorf("create pull request: %w", err)
	}
	return created.URL, nil
}

func (e *Engine) prBody(number int, summary, brainSummary, proposedPatch string, choice config.BrainChoice, results []checks.Result) string {
	body := strings.TrimSpace(summary)
	if body == "" {
		// No SUMMARY.md (a resumed run often just says "done"): use the brain's
		// final message rather than a canned template that would claim nothing.
		if brainSummary = strings.TrimSpace(brainSummary); brainSummary != "" {
			body = "> " + strings.ReplaceAll(brainSummary, "\n", "\n> ")
		}
	}
	if body == "" {
		body = prompts.Summary()
	}
	var b strings.Builder
	b.WriteString(body)
	b.WriteString("\n\n---\n\n## Checks\n\n")
	b.WriteString(checks.Summary(results))
	if proposedPatch != "" {
		b.WriteString("\n## Prepared but not pushed\n\n")
		b.WriteString("These paths are `propose_only` in `.agent/agent.yaml`: the bot may not push\n")
		b.WriteString("them (GitHub requires the `workflows` permission for CI files). The change is\n")
		b.WriteString("below — apply it with `git apply`, or make it by hand.\n\n```diff\n")
		b.WriteString(strings.TrimRight(proposedPatch, "\n"))
		b.WriteString("\n```\n")
	}
	if len(e.prof.Prompt.Notes) > 0 {
		b.WriteString("\n## Before merge\n\n")
		for _, n := range e.prof.Prompt.Notes {
			b.WriteString("- " + n + "\n")
		}
	}
	// Name the brain, model and thinking level: the PR is the audit trail, and a
	// label can change which model produced the work.
	attribution := fmt.Sprintf("Built by issuewright with the `%s` brain", choice.Name)
	var settings []string
	if choice.Model != "" {
		settings = append(settings, "model `"+choice.Model+"`")
	}
	if choice.Thinking != "" {
		settings = append(settings, "thinking `"+choice.Thinking+"`")
	}
	if len(settings) > 0 {
		attribution += " (" + strings.Join(settings, ", ") + ")"
	}
	fmt.Fprintf(&b, "\n<sub>%s.</sub>\n", attribution)
	if !strings.Contains(body, fmt.Sprintf("Closes #%d", number)) {
		fmt.Fprintf(&b, "\nCloses #%d\n", number)
	}
	return b.String()
}

func (e *Engine) withChecks(body string, results []checks.Result) string {
	if len(results) == 0 {
		return body
	}
	return body + "\n\n---\n\n**Read-only checks run by issuewright:**\n\n" + checks.Summary(results)
}

// postReview turns the reviewer's output into a review with inline comments on
// the lines it names, falling back to a single body for anything unstructured.
func (e *Engine) postReview(ctx context.Context, number int, raw, fallback, workdir, commit string, results []checks.Result) error {
	text := raw
	if strings.TrimSpace(text) == "" {
		text = fallback
	}
	if strings.TrimSpace(text) == "" {
		// An empty review is not a review, and GitHub rejects the POST with a 422 that
		// says nothing useful. Refuse it here, where the message can say why.
		return fmt.Errorf("the reviewer produced nothing to post: %s is empty and the run left no summary", prompts.ReviewFile)
	}

	rev, err := findings.Parse(text)
	if err != nil {
		// A malformed front matter must not lose the review: post it verbatim.
		e.logf("warning: %v — posting the review without inline comments", err)
		body := e.withChecks(text, results)
		if err := e.opt.GitHub.ReviewPR(ctx, e.opt.Repo.Slug, number, body); err != nil {
			return fmt.Errorf("post review: %w", err)
		}
		return nil
	}

	comments, unplaced := e.placeFindings(ctx, workdir, rev.Findings)
	body := rev.Body
	if len(rev.Findings) > 0 {
		body = fmt.Sprintf("**%s**%s\n\n%s", findings.SummaryLine(rev.Findings), titleSuffix(rev.Title), body)
	}
	body = findingsInBody(body, unplaced, "Findings that are not on a changed line")
	body = e.withChecks(body, results)

	if err := e.opt.GitHub.CreateReview(ctx, e.opt.Repo.Slug, number, commit, body, comments); err != nil {
		if len(comments) == 0 {
			return fmt.Errorf("post review: %w", err)
		}
		// GitHub refused the inline list — a stale line, usually because the branch
		// moved while the reviewer was reading it. Posting the whole review as one
		// comment is worth more than posting nothing: the findings are the point.
		e.logf("warning: inline review rejected (%v); posting it as one comment", err)
		full := findingsInBody(body, rev.Findings, "Findings")
		if rerr := e.opt.GitHub.CreateReview(ctx, e.opt.Repo.Slug, number, commit, full, nil); rerr != nil {
			return fmt.Errorf("post review: %v (retried without inline comments: %w)", err, rerr)
		}
		e.logf("review posted without inline comments: %d finding(s) in the body", len(rev.Findings))
		return nil
	}
	e.logf("review posted: %d inline comment(s), %d in the body", len(comments), len(unplaced))
	return nil
}

// findingsInBody renders findings as markdown bullets under a heading, for the ones
// GitHub will not take as inline comments.
func findingsInBody(body string, fs []findings.Finding, heading string) string {
	if len(fs) == 0 {
		return body
	}
	var b strings.Builder
	b.WriteString(body)
	b.WriteString("\n\n---\n\n### " + heading + "\n")
	for _, f := range fs {
		fmt.Fprintf(&b, "\n- **%s** `%s`%s — %s\n", f.Severity, f.Path, lineSuffix(f.Line), f.Message)
	}
	return b.String()
}

// handEdits returns denylisted paths that no successful drift check regenerated.
//
// `drift` is the profile's way of saying "tooling owns these paths": if such a check
// ran and passed, the paths it covers match what the generator produces, so they were
// regenerated rather than hand-written. Anything else on the denylist is a real edit.
func (e *Engine) handEdits(changed []string, selected []config.Check, results []checks.Result) (denied []string, brokenGenerators []string) {
	denied = checks.DeniedWrites(e.prof.Protect.WriteDenylist, changed)
	if len(denied) == 0 {
		return nil, nil
	}
	regenerated := map[string]bool{}
	for i, c := range selected {
		if len(c.Drift) == 0 {
			continue
		}
		owns := false
		for _, path := range denied {
			if checks.MatchAny(c.Drift, path) {
				owns = true
				break
			}
		}
		if !owns {
			continue
		}
		if i >= len(results) || !results[i].OK {
			reason := "did not run"
			if i < len(results) && len(results[i].Failures) > 0 {
				reason = firstLine(results[i].Failures[0])
			}
			brokenGenerators = append(brokenGenerators, fmt.Sprintf("`%s` — %s", c.Name, reason))
			continue
		}
		for _, path := range denied {
			if checks.MatchAny(c.Drift, path) {
				regenerated[path] = true
			}
		}
	}
	var out []string
	for _, path := range denied {
		if !regenerated[path] {
			out = append(out, path)
		}
	}
	return out, brokenGenerators
}

// placeFindings decides which findings can be attached to a line. GitHub rejects
// a review whose comment is not on a changed line, so a finding that is merely
// adjacent is attached to its file, and one for a file the PR does not touch goes
// into the body. Nothing is silently dropped.
func (e *Engine) placeFindings(ctx context.Context, workdir string, fs []findings.Finding) ([]github.ReviewComment, []findings.Finding) {
	hunks, err := e.wts.DiffHunks(ctx, workdir)
	if err != nil {
		e.logf("warning: could not read the diff (%v); posting findings in the body", err)
		return nil, fs
	}
	const maxInline = 25
	var inline []github.ReviewComment
	var rest []findings.Finding
	for _, f := range fs {
		ranges, ok := hunks[f.Path]
		if !ok {
			rest = append(rest, f)
			continue
		}
		if f.Line <= 0 || !inRanges(ranges, f.Line) {
			// The file is in the diff but the line is not: attach to the file.
			if len(inline) < maxInline {
				inline = append(inline, github.ReviewComment{Path: f.Path, Body: f.CommentBody()})
				continue
			}
			f.Line = 0
			rest = append(rest, f)
			continue
		}
		if len(inline) >= maxInline {
			rest = append(rest, f)
			continue
		}
		inline = append(inline, github.ReviewComment{Path: f.Path, Line: f.Line, Body: f.CommentBody()})
	}
	return inline, rest
}

func inRanges(ranges []worktree.LineRange, line int) bool {
	for _, r := range ranges {
		if line >= r.Start && line <= r.End {
			return true
		}
	}
	return false
}

func lineSuffix(line int) string {
	if line <= 0 {
		return ""
	}
	return fmt.Sprintf(":%d", line)
}

func titleSuffix(title string) string {
	if strings.TrimSpace(title) == "" {
		return ""
	}
	return " — " + title
}

func (e *Engine) rulesFor(name string) (string, error) {
	path := e.prof.Prompt.PreambleFile
	if custom := e.prof.Workflow(name).Prompt; custom != "" {
		path = custom
	}
	if path == "" {
		return "", nil
	}
	if !filepath.IsAbs(path) {
		path = filepath.Join(e.opt.Repo.Path, path)
	}
	raw, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("read rules %s: %w", path, err)
	}
	return string(raw), nil
}

// choiceFor resolves the brain for one job: labels from the issue are more
// specific than the profile, which is more specific than the fleet default.
func (e *Engine) choiceFor(labels []string, workflowName string) config.BrainChoice {
	labelOv, warnings := e.prof.LabelOverrides(labels)
	for _, w := range warnings {
		e.logf("warning: %s", w)
	}
	if labelOv.Brain != "" {
		if _, err := brain.Get(labelOv.Brain); err != nil {
			e.logf("warning: ignoring brain label: %v", err)
			labelOv.Brain = ""
		}
	}
	if labelOv.Thinking != "" && !brain.ValidThinking(labelOv.Thinking) {
		e.logf("warning: ignoring thinking label %q: not one of %v", labelOv.Thinking, brain.ThinkingLevels)
		labelOv.Thinking = ""
	}
	ov := config.MergeOverrides(e.opt.Override, labelOv)
	if ov != e.opt.Override {
		e.logf("label overrides for this issue: brain=%q model=%q thinking=%q", ov.Brain, ov.Model, ov.Thinking)
	}
	return config.ResolveBrainFor(e.opt.Agent, e.opt.Repo, e.prof, workflowName, ov)
}

func (e *Engine) driver() (brain.Driver, error) { return e.driverFor(e.BrainChoice()) }

func (e *Engine) driverFor(choice config.BrainChoice) (brain.Driver, error) {
	if e.opt.Driver != nil {
		return e.opt.Driver, nil
	}
	return brain.Get(choice.Name)
}

func (e *Engine) readSummary(dir string) (string, error) {
	return readArtifact(filepath.Join(dir, prompts.SummaryFile))
}

func (e *Engine) readReview(dir string) (string, error) {
	return readArtifact(filepath.Join(dir, prompts.ReviewFile))
}

// readQuestion is the agent asking, rather than failing: the run is over and the
// conversation stays open, waiting for a human.
func (e *Engine) readQuestion(dir string) (string, error) {
	return readArtifact(filepath.Join(dir, prompts.QuestionFile))
}

func (e *Engine) readBlocked(dir string) (string, error) {
	return readArtifact(filepath.Join(dir, prompts.BlockedFile))
}

// clearArtifacts removes the run's channel back to the runner: everything here
// was already read into memory, and the next turn must start from what it writes,
// not from what an earlier turn left.
func (e *Engine) clearArtifacts(dir string) {
	for _, name := range []string{
		prompts.SummaryFile, prompts.ReviewFile, prompts.BlockedFile, prompts.QuestionFile,
	} {
		_ = os.Remove(filepath.Join(dir, name))
	}
}

func readArtifact(path string) (string, error) {
	raw, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("read %s: %w", filepath.Base(path), err)
	}
	return strings.TrimSpace(string(raw)), nil
}

func (e *Engine) forbiddenCalls(logPath string) ([]string, error) {
	if len(e.prof.Protect.NeverRun) == 0 {
		return nil, nil
	}
	calls, err := checks.ScanToolCalls(logPath)
	if err != nil {
		return nil, err
	}
	return checks.ForbiddenCalls(calls, e.prof.Protect.NeverRun), nil
}

// claimLabels marks a job as running. For a review the trigger label is consumed:
// removing it is what stops the next tick from starting the same review again,
// and the in-progress label is what tells a human it is happening.
func (e *Engine) claimLabels(ctx context.Context, workflowName string, number int) error {
	inProgress := e.prof.Issue.InProgressLabel
	if workflowName == "review" {
		inProgress = e.prof.Issue.ReviewInProgressLabel
		_ = e.opt.GitHub.EnsureLabel(ctx, e.opt.Repo.Slug, e.prof.Issue.ReviewLabel)
		_ = e.opt.GitHub.RemoveLabel(ctx, e.opt.Repo.Slug, number, e.prof.Issue.ReviewLabel)
	}
	_ = e.opt.GitHub.EnsureLabel(ctx, e.opt.Repo.Slug, inProgress)
	if err := e.opt.GitHub.AddLabel(ctx, e.opt.Repo.Slug, number, inProgress); err != nil {
		return fmt.Errorf("claim label: %w", err)
	}
	return nil
}

// finishLabels retires the in-progress label and records the outcome.
func (e *Engine) finishLabels(ctx context.Context, workflowName string, number int) {
	if workflowName == "review" {
		_ = e.opt.GitHub.RemoveLabel(ctx, e.opt.Repo.Slug, number, e.prof.Issue.ReviewInProgressLabel)
		_ = e.opt.GitHub.EnsureLabel(ctx, e.opt.Repo.Slug, e.prof.Issue.ReviewDoneLabel)
		_ = e.opt.GitHub.AddLabel(ctx, e.opt.Repo.Slug, number, e.prof.Issue.ReviewDoneLabel)
		return
	}
	_ = e.opt.GitHub.RemoveLabel(ctx, e.opt.Repo.Slug, number, e.prof.Issue.InProgressLabel)
	_ = e.opt.GitHub.EnsureLabel(ctx, e.opt.Repo.Slug, e.prof.Issue.DoneLabel)
	_ = e.opt.GitHub.AddLabel(ctx, e.opt.Repo.Slug, number, e.prof.Issue.DoneLabel)
}

// blockedLabels records a failure without leaving the in-progress label behind.
func (e *Engine) blockedLabels(ctx context.Context, workflowName string, number int) {
	if workflowName == "review" {
		// Consume the trigger as well. Leaving review:go on a blocked pull request is
		// what let the same failure re-fire on every tick.
		_ = e.opt.GitHub.RemoveLabel(ctx, e.opt.Repo.Slug, number, e.prof.Issue.ReviewLabel)
		_ = e.opt.GitHub.RemoveLabel(ctx, e.opt.Repo.Slug, number, e.prof.Issue.ReviewInProgressLabel)
		_ = e.opt.GitHub.EnsureLabel(ctx, e.opt.Repo.Slug, e.prof.Issue.ReviewBlockedLabel)
		_ = e.opt.GitHub.AddLabel(ctx, e.opt.Repo.Slug, number, e.prof.Issue.ReviewBlockedLabel)
		return
	}
	_ = e.opt.GitHub.RemoveLabel(ctx, e.opt.Repo.Slug, number, e.prof.Issue.InProgressLabel)
	_ = e.opt.GitHub.EnsureLabel(ctx, e.opt.Repo.Slug, e.prof.Issue.BlockedLabel)
	_ = e.opt.GitHub.AddLabel(ctx, e.opt.Repo.Slug, number, e.prof.Issue.BlockedLabel)
}

// preserveWork keeps partially finished work by committing it on the branch, so a
// blocked run leaves something to continue from instead of a dirty tree.
func (e *Engine) preserveWork(ctx context.Context, dir string, perms workflow.Perms) {
	if !perms.Write {
		return
	}
	ok, err := e.wts.CommitAll(ctx, dir, "chore(agent): work in progress (run did not finish)")
	if err != nil {
		e.logf("warning: could not preserve work: %v", err)
		return
	}
	if ok {
		e.logf("preserved in-progress work on the branch")
	}
}

// blocked records the failure once, labels it, unassigns the bot, and stops the
// retry loop.
func (e *Engine) blocked(res Result, perms workflow.Perms, err error) Result {
	return e.blockedWithDetail(res, perms, err.Error())
}

func (e *Engine) blockedWithDetail(res Result, perms workflow.Perms, detail string) Result {
	res.State, res.Detail = StateBlocked, firstLines(detail, 12)
	e.logf("blocked %s#%d: %s", res.Workflow, res.Number, res.Detail)

	// A credential the runner cannot use is not the job's fault, and blocking on it
	// leaves the job stopped until a human notices: one review sat on "Bad credentials"
	// for ten hours while the same token was writing successfully again. Retry it a few
	// times first, quietly, without consuming the trigger.
	if isCredentialFailure(res.Detail) {
		attempt := e.store.NextAttempt(e.opt.Repo.Name, res.Workflow, res.Number)
		if attempt <= credentialRetries {
			claim := state.Claim{Repo: e.opt.Repo.Name, Workflow: res.Workflow, Number: res.Number,
				Kind: res.Kind, State: StateRetrying, Attempt: attempt, Started: e.now(),
				Detail: fmt.Sprintf("GitHub rejected the runner's credential; retrying (attempt %d of %d)", attempt, credentialRetries)}
			if prev, ok, err := e.store.LoadClaim(e.opt.Repo.Name, res.Workflow, res.Number); err == nil && ok {
				claim.Branch = prev.Branch
			}
			_ = e.store.SaveClaim(claim)
			if perms.Label {
				// Clear the in-progress label and put the trigger back, so the next tick
				// finds the job again: a credential failure must not consume the request.
				_ = e.opt.GitHub.RemoveLabel(context.Background(), e.opt.Repo.Slug, res.Number, e.prof.Issue.InProgressLabel)
				if res.Workflow == "review" {
					_ = e.opt.GitHub.RemoveLabel(context.Background(), e.opt.Repo.Slug, res.Number, e.prof.Issue.ReviewInProgressLabel)
					_ = e.opt.GitHub.EnsureLabel(context.Background(), e.opt.Repo.Slug, e.prof.Issue.ReviewLabel)
					_ = e.opt.GitHub.AddLabel(context.Background(), e.opt.Repo.Slug, res.Number, e.prof.Issue.ReviewLabel)
				}
			}
			e.logf("%s#%d: %s", res.Workflow, res.Number, claim.Detail)
			res.State = StateRetrying
			return res
		}
		res.Detail += "\n\nthe runner's GitHub credential is invalid: check GH_TOKEN, or that the token timer is " +
			"minting one (journalctl -u issuewright-token)"
	}

	// The same failure twice in a row is not news: it is a loop. The comment says what
	// went wrong and what unblocks it, and saying it again every tick buries the
	// conversation it is supposed to serve.
	prev, hadPrev, _ := e.store.LoadClaim(e.opt.Repo.Name, res.Workflow, res.Number)
	repeated := hadPrev && res.Detail != "" && prev.Detail == res.Detail
	if repeated {
		e.logf("%s#%d: same failure as last time; not commenting again", res.Workflow, res.Number)
	}
	if !e.opt.DryRun && perms.Comment && !repeated {
		body := fmt.Sprintf("⚠️ **%s** could not finish this.\n\n```\n%s\n```\n\nRe-assign me (or remove `%s`) to try again.",
			e.opt.Repo.Bot, res.Detail, e.prof.Issue.BlockedLabel)
		_ = e.opt.GitHub.Comment(context.Background(), e.opt.Repo.Slug, res.Number, body)
	}
	if !e.opt.DryRun && perms.Label {
		e.blockedLabels(context.Background(), res.Workflow, res.Number)
		// The storm brake: an unassigned bot is not picked up again by accident.
		_ = e.opt.GitHub.Unassign(context.Background(), e.opt.Repo.Slug, res.Number, e.opt.Repo.Bot)
	}
	// Keep what the claim already knew: the branch is the checkpoint a retry
	// resumes from, and the attempt count is how a storm shows up in the log.
	claim := state.Claim{
		Repo: e.opt.Repo.Name, Workflow: res.Workflow, Number: res.Number,
		Kind: res.Kind, State: StateBlocked, Detail: res.Detail, Started: e.now(),
	}
	if prev, ok, err := e.store.LoadClaim(e.opt.Repo.Name, res.Workflow, res.Number); err == nil && ok {
		claim.Branch = prev.Branch
		claim.Attempt = prev.Attempt
		claim.Started = prev.Started
	}
	if claim.Attempt == 0 {
		claim.Attempt = 1
	}
	_ = e.store.SaveClaim(claim)
	return res
}

// credentialRetries is how many ticks a credential failure retries itself before it
// becomes a block. Three ticks is ten to fifteen minutes: long enough for a token mint
// to land, short enough that a genuinely dead credential is still reported.
const credentialRetries = 3

// isCredentialFailure reports whether an error means GitHub rejected the runner's
// credential, rather than the job.
func isCredentialFailure(detail string) bool {
	d := strings.ToLower(detail)
	for _, s := range []string{"bad credentials", "http 401", "401 unauthenticated", "requires authentication"} {
		if strings.Contains(d, s) {
			return true
		}
	}
	return false
}

// pruneClosedClaims deletes claims whose issue or pull request is closed or merged.
//
// Discovery only lists *open* objects, so a claim missing from those sets is
// suspect — but a missing label looks the same, hence the confirm-by-API step. Only
// suspects cost a call, and a claim that is still open is kept.
func (e *Engine) pruneClosedClaims(ctx context.Context, openIssues []github.Issue, openPRs []github.PR) {
	claims, err := e.store.Claims(e.opt.Repo.Name)
	if err != nil {
		e.logf("warning: could not read claims: %v", err)
		return
	}
	open := map[string]bool{}
	for _, is := range openIssues {
		open["issue:"+strconv.Itoa(is.Number)] = true
	}
	for _, pr := range openPRs {
		open["pr:"+strconv.Itoa(pr.Number)] = true
	}
	for _, c := range claims {
		if c.State == StateRunning {
			continue
		}
		isPR := strings.HasPrefix(c.Kind, "pr_") || c.Kind == string(workflow.ReviewComment)
		key := "issue:" + strconv.Itoa(c.Number)
		if isPR {
			key = "pr:" + strconv.Itoa(c.Number)
		}
		if open[key] {
			continue // still listed as open: nothing to prune
		}

		closed := false
		if isPR {
			if pr, err := e.opt.GitHub.GetPR(ctx, e.opt.Repo.Slug, c.Number); err == nil {
				closed = strings.EqualFold(pr.State, "MERGED") || strings.EqualFold(pr.State, "CLOSED")
			}
		} else {
			if is, err := e.opt.GitHub.GetIssue(ctx, e.opt.Repo.Slug, c.Number); err == nil {
				closed = strings.EqualFold(is.State, "CLOSED")
			}
		}
		if !closed {
			continue
		}
		if err := e.store.DeleteClaim(e.opt.Repo.Name, c.Workflow, c.Number); err != nil {
			e.logf("warning: could not drop claim %s#%d: %v", c.Workflow, c.Number, err)
			continue
		}
		e.logf("dropped %s#%d: the %s is closed or merged", c.Workflow, c.Number, map[bool]string{true: "pull request", false: "issue"}[isPR])
	}
}

// archiveClosedConversations retires the conversations of merged or closed
// targets. Discovery only lists open objects, so a conversation missing from those
// sets is suspect — and a missing label looks the same — so only suspects cost the
// confirming API call.
func (e *Engine) archiveClosedConversations(ctx context.Context, openIssues []github.Issue, openPRs []github.PR) {
	convs, err := e.store.Conversations(e.opt.Repo.Name)
	if err != nil {
		e.logf("warning: could not read conversations: %v", err)
		return
	}
	if len(convs) == 0 {
		return
	}
	open := map[string]bool{}
	for _, is := range openIssues {
		open["issue:"+strconv.Itoa(is.Number)] = true
	}
	for _, pr := range openPRs {
		open["pr:"+strconv.Itoa(pr.Number)] = true
	}
	for _, c := range convs {
		closed, prNumber := e.targetClosed(ctx, c, open)
		if !closed {
			continue
		}
		if err := e.store.ArchiveConversation(e.opt.Repo.Name, c.Workflow, c.Number); err != nil {
			e.logf("warning: could not archive %s#%d: %v", c.Workflow, c.Number, err)
			continue
		}
		e.logf("archived %s#%d: the %s is %s", c.Workflow, c.Number,
			map[bool]string{true: "pull request", false: "issue"}[prNumber > 0],
			map[bool]string{true: "merged or closed", false: "closed"}[prNumber > 0])
	}
}

// targetClosed decides whether a conversation's target is finished: the pull
// request for a review, the issue for an implementation — and, for an
// implementation, the pull request its branch produced, which is how "merged"
// reaches an issue that a human has not closed yet.
func (e *Engine) targetClosed(ctx context.Context, c state.Conversation, open map[string]bool) (bool, int) {
	if c.Workflow == "review" {
		if open["pr:"+strconv.Itoa(c.Number)] {
			return false, 0
		}
		pr, err := e.opt.GitHub.GetPR(ctx, e.opt.Repo.Slug, c.Number)
		if err != nil {
			return false, 0
		}
		return strings.EqualFold(pr.State, "MERGED") || strings.EqualFold(pr.State, "CLOSED"), c.Number
	}

	if !open["issue:"+strconv.Itoa(c.Number)] {
		if is, err := e.opt.GitHub.GetIssue(ctx, e.opt.Repo.Slug, c.Number); err == nil &&
			strings.EqualFold(is.State, "CLOSED") {
			return true, 0
		}
	}
	if c.Branch == "" {
		return false, 0
	}
	pr, found, err := e.opt.GitHub.FindPRByHead(ctx, e.opt.Repo.Slug, c.Branch)
	if err != nil || !found {
		return false, 0
	}
	merged := strings.EqualFold(pr.State, "MERGED") || strings.EqualFold(pr.State, "CLOSED")
	return merged, pr.Number
}

// markPreexisting asks the base branch whether it fails the same way.
//
// A red base is not this change's fault, and blocking on it means an unrelated issue
// can never finish: two of them spent three attempts each learning that main's
// apps/admin could not install. The probe runs the same command in a standing worktree
// at origin/<base>, and the answer is cached per base sha so a broken base costs one
// run, not one per tick.
func (e *Engine) markPreexisting(ctx context.Context, selected []config.Check, results []checks.Result, log io.Writer) []checks.Result {
	const maxProbes = 2
	probes := 0
	for i := range results {
		if results[i].OK || results[i].Advisory || i >= len(selected) {
			continue
		}
		if probes >= maxProbes {
			break
		}
		probes++
		fails, err := e.baseFails(ctx, selected[i], log)
		if err != nil {
			e.logf("warning: could not check whether `%s` fails on %s: %v", selected[i].Name, e.prof.BaseBranch, err)
			continue
		}
		if fails {
			results[i].Preexisting = true
			e.logf("check `%s` fails on %s too; not blocking on it", selected[i].Name, e.prof.BaseBranch)
		}
	}
	return results
}

// baseFails reports whether a check fails on origin/<base>, with a cache keyed by the
// base commit and the check's name.
func (e *Engine) baseFails(ctx context.Context, c config.Check, log io.Writer) (bool, error) {
	dir, err := e.wts.EnsureBase(ctx)
	if err != nil {
		return false, err
	}
	sha, err := e.wts.HeadSHA(ctx, dir)
	if err != nil {
		return false, err
	}
	cacheDir := filepath.Join(filepath.Dir(e.opt.Agent.Workroot), "state", e.opt.Repo.Name, "base-checks")
	cachePath := filepath.Join(cacheDir, fmt.Sprintf("%s-%s.json", shortSHA(sha), sanitizeFileName(c.Name)))
	if raw, err := os.ReadFile(cachePath); err == nil {
		var cached struct{ Fails bool }
		if json.Unmarshal(raw, &cached) == nil {
			return cached.Fails, nil
		}
	}
	fmt.Fprintf(log, "\n# probing whether `%s` fails on %s (%s)\n", c.Name, e.prof.BaseBranch, shortSHA(sha))
	runner := checks.New(checks.Options{Dir: dir, Log: log})
	res := runner.RunAll(ctx, []config.Check{c})
	fails := len(res) > 0 && !res[0].OK
	if err := os.MkdirAll(cacheDir, 0o755); err == nil {
		raw, _ := json.Marshal(map[string]any{"check": c.Name, "base": sha, "fails": fails})
		_ = os.WriteFile(cachePath, raw, 0o644)
	}
	return fails, nil
}

// sanitizeFileName keeps a check name usable as a file name.
func sanitizeFileName(s string) string {
	var b strings.Builder
	for _, r := range s {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '-', r == '_':
			b.WriteRune(r)
		default:
			b.WriteRune('-')
		}
	}
	return b.String()
}

// cleanupMerged removes worktrees whose PR is merged.
//
// Removal is the caller's decision, and it is deliberately strict: a review
// worktree is detached, so it has no branch to look up, and the worktree's HEAD
// must be exactly the merged head — anything else is work that would be destroyed.
func (e *Engine) cleanupMerged(ctx context.Context) {
	res, err := e.wts.Cleanup(ctx, func(c worktree.Candidate) bool {
		if n, ok := reviewWorktree(c.Name); ok {
			pr, err := e.opt.GitHub.GetPR(ctx, e.opt.Repo.Slug, n)
			if err != nil {
				return false
			}
			if !strings.EqualFold(pr.State, "MERGED") && !strings.EqualFold(pr.State, "CLOSED") {
				return false
			}
			// A commit made in a review worktree (an agent that fixes a comment) is
			// not on the branch, so a differing head is unpublished work.
			return pr.HeadRefOID == "" || pr.HeadRefOID == c.Head
		}
		if c.Branch == "" {
			return false // an unknown detached worktree: never guess
		}
		pr, found, err := e.opt.GitHub.FindPRByHead(ctx, e.opt.Repo.Slug, c.Branch)
		if err != nil || !found {
			return false
		}
		if !strings.EqualFold(pr.State, "MERGED") && !strings.EqualFold(pr.State, "CLOSED") {
			return false
		}
		return pr.HeadRefOID == "" || pr.HeadRefOID == c.Head
	})
	if err != nil {
		e.logf("warning: cleanup: %v", err)
		return
	}
	for _, path := range res.Removed {
		e.logf("removed finished worktree %s", path)
	}
	for _, kept := range res.Kept {
		// Worth saying: a worktree that is kept forever is a leak, and one kept with
		// work in it is something a human should look at.
		if kept.Reason != "not finished" {
			e.logf("kept worktree %s: %s", kept.Path, kept.Reason)
		}
	}
}

// reviewWorktree reads the pull request number out of a `review-<n>` directory.
func reviewWorktree(name string) (int, bool) {
	rest, ok := strings.CutPrefix(name, "review-")
	if !ok {
		return 0, false
	}
	n, err := strconv.Atoi(rest)
	if err != nil || n <= 0 {
		return 0, false
	}
	return n, true
}

// Status reports what is pending, in flight, and blocked.
func (e *Engine) Status(ctx context.Context) ([]StatusRow, error) {
	events, issues, prs, err := e.discover(ctx)
	if err != nil {
		return nil, err
	}
	byIssue := map[int]github.Issue{}
	for _, is := range issues {
		byIssue[is.Number] = is
	}
	_ = prs

	convs, err := e.store.Conversations(e.opt.Repo.Name)
	if err != nil {
		e.logf("warning: could not read conversations: %v", err)
	}
	byTarget := map[string]state.Conversation{}
	for _, c := range convs {
		byTarget[statusKey(c.Workflow, c.Number)] = c
	}

	var rows []StatusRow
	for _, sel := range workflow.Plan(events, e.enabled(), e.labelDefaults()) {
		row := StatusRow{Repo: e.opt.Repo.Name, Kind: string(sel.Event.Kind),
			Number: sel.Event.Number, Workflow: sel.Workflow.Name(), State: "pending",
			Detail: byIssue[sel.Event.Number].Title}
		if r, ok := e.suppressed(sel); ok {
			row.State, row.Detail = r.State, r.Detail
		}
		if conv, ok := byTarget[statusKey(row.Workflow, row.Number)]; ok {
			row.Turns, row.CostUSD, row.Session = conv.Turns, conv.CostUSD, conv.SessionID
			if conv.State == state.ConversationAsking {
				// "Skipped" is the tick's view; the conversation is the truthful one.
				row.State, row.Detail = StateAsking, conversationDetail(conv)
			}
		}
		rows = append(rows, row)
	}
	claims, err := e.store.Claims(e.opt.Repo.Name)
	if err != nil {
		return nil, err
	}
	for _, c := range claims {
		if coveredStatus(rows, c.Workflow, c.Number) {
			continue
		}
		row := StatusRow{Repo: e.opt.Repo.Name, Kind: c.Kind, Number: c.Number,
			Workflow: c.Workflow, State: c.State, Detail: c.Detail}
		if conv, ok := byTarget[statusKey(c.Workflow, c.Number)]; ok {
			row.Turns, row.CostUSD, row.Session = conv.Turns, conv.CostUSD, conv.SessionID
		}
		rows = append(rows, row)
	}
	// A conversation with no claim and no pending event is still a thing a human
	// wants to see: an agent waiting on an answer, or one that finished a turn.
	for _, c := range convs {
		if coveredStatus(rows, c.Workflow, c.Number) {
			continue
		}
		rows = append(rows, StatusRow{Repo: e.opt.Repo.Name, Kind: string(turnKind(c)),
			Number: c.Number, Workflow: c.Workflow, State: c.State,
			Detail: conversationDetail(c), Turns: c.Turns, CostUSD: c.CostUSD, Session: c.SessionID})
	}
	return rows, nil
}

func statusKey(workflow string, number int) string {
	return workflow + "#" + strconv.Itoa(number)
}

func coveredStatus(rows []StatusRow, workflow string, number int) bool {
	for _, row := range rows {
		if row.Number == number && row.Workflow == workflow {
			return true
		}
	}
	return false
}

// conversationDetail is the one-line summary of a conversation for `status` and
// for a row that has no claim behind it.
func conversationDetail(c state.Conversation) string {
	detail := fmt.Sprintf("turn %d", c.Turns)
	if c.CostUSD > 0 {
		detail += fmt.Sprintf(", $%.2f", c.CostUSD)
	}
	if c.LastQuestion != "" && c.State == state.ConversationAsking {
		detail += " — asked: " + firstLine(c.LastQuestion)
	}
	return detail
}

// RunIssue runs one workflow for one issue, by hand.
func (e *Engine) RunIssue(ctx context.Context, number int, name string) (Result, error) {
	return e.runOne(ctx, number, name, workflow.IssueAssigned, func(n int, wfName string) (workflow.Selection, github.Issue, github.PR, error) {
		is, err := e.opt.GitHub.GetIssue(ctx, e.opt.Repo.Slug, n)
		if err != nil {
			return workflow.Selection{}, github.Issue{}, github.PR{}, err
		}
		wf, err := e.pickWorkflow(wfName, "implement")
		if err != nil {
			return workflow.Selection{}, github.Issue{}, github.PR{}, err
		}
		return workflow.Selection{Workflow: wf, Event: workflow.Event{Kind: workflow.IssueAssigned,
			Number: n, Title: is.Title, Labels: is.Labels}}, is, github.PR{}, nil
	})
}

// RunPR runs one workflow for one pull request, by hand.
func (e *Engine) RunPR(ctx context.Context, number int, name string) (Result, error) {
	return e.runOne(ctx, number, name, workflow.PROpened, func(n int, wfName string) (workflow.Selection, github.Issue, github.PR, error) {
		pr, err := e.opt.GitHub.GetPR(ctx, e.opt.Repo.Slug, n)
		if err != nil {
			return workflow.Selection{}, github.Issue{}, github.PR{}, err
		}
		wf, err := e.pickWorkflow(wfName, "review")
		if err != nil {
			return workflow.Selection{}, github.Issue{}, github.PR{}, err
		}
		return workflow.Selection{Workflow: wf, Event: workflow.Event{Kind: workflow.PROpened,
			Number: n, Title: pr.Title, Labels: pr.Labels}}, github.Issue{}, pr, nil
	})
}

func (e *Engine) runOne(ctx context.Context, number int, name string, _ workflow.Kind,
	load func(int, string) (workflow.Selection, github.Issue, github.PR, error)) (Result, error) {
	lock, err := e.store.TryLock(e.opt.Repo.Name)
	if err != nil {
		return Result{}, err
	}
	defer lock.Release()

	e.reapInterruptedClaims(ctx)
	if err := e.wts.EnsureClone(ctx, e.opt.Repo.Slug); err != nil {
		return Result{}, err
	}
	if err := e.reloadProfile(); err != nil {
		return Result{}, err
	}
	sel, issue, pr, err := load(number, name)
	if err != nil {
		return Result{}, err
	}
	return e.dispatch(ctx, sel, issue, pr, nil), nil
}

func (e *Engine) pickWorkflow(name, fallback string) (workflow.Workflow, error) {
	if name == "" {
		name = fallback
	}
	wf, err := workflow.Get(name)
	if err != nil {
		return nil, err
	}
	if !e.prof.Workflow(name).EnabledOr(true) {
		return nil, fmt.Errorf("workflow %q is disabled in %s", name, config.ProfilePath(e.opt.Repo.Path))
	}
	return wf, nil
}

// bestEffort swallows write errors: a broken or full log must never kill the
// command whose output it is recording.
type bestEffort struct{ w io.Writer }

func (b bestEffort) Write(p []byte) (int, error) {
	if b.w == nil {
		return len(p), nil
	}
	n, err := b.w.Write(p)
	if err != nil {
		return len(p), nil
	}
	return n, nil
}

// tokenFor resolves the bot credential for a repo from its configured env var.
func tokenFor(repo config.Repo) string {
	name := repo.TokenEnv
	if name == "" {
		name = "GH_TOKEN"
	}
	return os.Getenv(name)
}

// firstLine keeps a check failure to one line, for a message that quotes it.
func firstLine(s string) string {
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		s = s[:i]
	}
	if len(s) > 200 {
		s = s[:200] + "…"
	}
	return strings.TrimSpace(s)
}

func optSuffix(prefix, value string) string {
	if value == "" {
		return ""
	}
	return prefix + value
}

func dirExists(path string) bool {
	st, err := os.Stat(path)
	return err == nil && st.IsDir()
}

func hasLabel(labels []string, want string) bool {
	if want == "" {
		return false
	}
	for _, l := range labels {
		if strings.EqualFold(l, want) {
			return true
		}
	}
	return false
}

func prTitle(number int, title string) string {
	if strings.TrimSpace(title) == "" {
		return fmt.Sprintf("Agent work for #%d", number)
	}
	return title
}

func firstLines(s string, n int) string {
	lines := strings.Split(strings.TrimSpace(s), "\n")
	if len(lines) > n {
		lines = lines[:n]
		lines = append(lines, "…")
	}
	return strings.Join(lines, "\n")
}

// dryChanged is the file set a dry run pretends changed: every check is selected
// so the report shows the full verification plan for the repo.
func dryChanged(prof *config.Profile) []string {
	var out []string
	for _, c := range prof.Checks {
		out = append(out, c.Paths...)
	}
	return out
}
