package bitbucket

import (
	"cmp"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/danieleborsaro/yago/internal/utils/logging"
	"github.com/danieleborsaro/yago/internal/utils/prompt"
	"github.com/danieleborsaro/yago/pkg/pipeline"
)

const (
	runSucceeded    = "SUCCESSFUL"
	runNotWaitedFor = "started, not waited for"
	runAtApproval   = "waiting for approval"
	// only Bitbucket refusing a state read counts towards this, a bad moment of its own is waited out
	maxStateFailures = 5
)

// overridden by the tests, so they don't wait between polls
var pollInterval = 15 * time.Second

type runFlags struct {
	prepareOptions
	startFlags
}

type startFlags struct {
	repo          string
	commit        string
	approval      string
	isDryRun      bool
	isAutoApprove bool
}

type runTarget struct {
	workspace string
	repo      string
	// the component's tag or branch, empty when the node runs in the repository yago runs from
	ref    string
	commit string
}

func newRunCommand() *cobra.Command {
	flags := &runFlags{}

	cmd := &cobra.Command{
		Use:   "run",
		Short: "Start each node's run in its own repository and wait for them all",
		Long: `Start each node as an on-demand Bitbucket run and wait for them all, failing if any of them fails.

A node with a terraform component runs in that component's repository, at the commit its tag or branch
points at. Any other node runs in the repository yago runs from, given with --repo and --commit, which
default to what Bitbucket sets in a pipeline. Every run gets --commit as the variable DESIREDSTATES_COMMIT,
for the runner to check the desired states out at. A node starts once every node it depends on has
succeeded. Once a node fails nothing else starts and the runs already going are waited for, unless the
node has soft_fail true, then what depends on it starts anyway and the result leaves it out. A node with
wait_for_returned_status false isn't waited for, it counts as succeeded once its run has started. One with
wait_for_approval false is waited for as far as its approval, and counts as succeeded once it gets there.

Every run is shown first, then started only once yes is typed, or straight away with --auto-approve.
The pipelines that are posted are written to the save directory too.

Environment variables:
  BITBUCKET_TOKEN   Access token that can read the nodes' repositories and run their pipelines`,
		RunE: func(cmd *cobra.Command, args []string) error {
			// cobra has checked the flags by now, so nothing failing from here is a usage mistake,
			// and yago's main prints the error so cobra needn't print it too
			cmd.SilenceUsage = true
			cmd.SilenceErrors = true
			return runPipeline(flags, cmd.InOrStdin(), cmd.ErrOrStderr())
		},
	}

	addNodeFlags(cmd, &flags.prepareOptions)
	addStartFlags(cmd, &flags.startFlags)

	return cmd
}

func addStartFlags(cmd *cobra.Command, flags *startFlags) {
	cmd.Flags().StringVar(&flags.repo, "repo", os.Getenv("BITBUCKET_REPO_FULL_NAME"), "Workspace and repository, as workspace/repository, the nodes without a component run in")
	cmd.Flags().StringVar(&flags.commit, "commit", os.Getenv("BITBUCKET_COMMIT"), "Commit yago runs from, the nodes without a component run on it and every run gets it as DESIREDSTATES_COMMIT")
	cmd.Flags().StringVar(&flags.approval, "approval", "", "Template of a pipeline to start in --repo once the runs are waiting, so one approval there covers them all, each waits for its own when left out")
	cmd.Flags().BoolVar(&flags.isDryRun, "dry-run", false, "Show the runs without starting them")
	cmd.Flags().BoolVarP(&flags.isAutoApprove, "auto-approve", "A", false, "Auto approve, do not ask for confirmation")
}

func runPipeline(flags *runFlags, input io.Reader, output io.Writer) error {
	client, err := flags.newClient()
	if err != nil {
		return err
	}
	logNodeFlags(&flags.prepareOptions)
	doc, prepared, err := prepare(&flags.prepareOptions)
	if err != nil {
		return err
	}
	for _, node := range prepared {
		if node.target, err = resolveTarget(client, node, flags.repo, flags.commit); err != nil {
			return err
		}
	}
	return flags.showAndStart("run", client, doc, prepared, input, output)
}

func clientFromEnvironment() (*bitbucketClient, error) {
	token := os.Getenv("BITBUCKET_TOKEN")
	if token == "" {
		return nil, fmt.Errorf("set BITBUCKET_TOKEN to an access token that can read the nodes' repositories and run their pipelines")
	}
	return newBitbucketClient(token), nil
}

func (flags *startFlags) newClient() (*bitbucketClient, error) {
	client, err := clientFromEnvironment()
	if err == nil && flags.commit == "" {
		return nil, fmt.Errorf("give the commit yago runs from as --commit, every run gets it as %s and Bitbucket sets it in a pipeline", pipeline.DesiredStatesCommitVariable)
	}
	return client, err
}

func (flags *startFlags) showAndStart(command string, client *bitbucketClient, doc *pipeline.Document, prepared []*preparedNode, input io.Reader, output io.Writer) error {
	approval, err := flags.loadApproval()
	if err != nil {
		return err
	}
	_, _ = fmt.Fprintf(output, "yago bb pipeline %s will start these, each with %s=%s\n", command, pipeline.DesiredStatesCommitVariable, flags.commit)
	runs := make([]*nodeRun, 0, len(prepared))
	for _, node := range prepared {
		_, _ = fmt.Fprintln(output, describeNode(node, node.target.String()))
		runs = append(runs, &nodeRun{preparedNode: node})
	}
	if approval != nil {
		_, _ = fmt.Fprintf(output, "Then one more in %s asks for one approval of everything they leave waiting\n", approval.target)
	}
	if err := logStartOrder(doc); err != nil {
		return err
	}
	if flags.isDryRun {
		_, _ = fmt.Fprintln(output, "This is a dry run, nothing was started")
		return nil
	}
	if !flags.isAutoApprove {
		if err := prompt.ConfirmTyped(input, output, "Type yes to go ahead: ", "yes"); err != nil {
			return fmt.Errorf("nothing was started, %w (use --auto-approve when there is nobody to ask)", err)
		}
	}
	s, err := startAndWait(client, runs, map[string]string{pipeline.DesiredStatesCommitVariable: flags.commit})
	if approval != nil {
		err = errors.Join(err, approval.ask(doc, s))
	}
	return err
}

func resolveTarget(client *bitbucketClient, node *preparedNode, homeRepo, homeCommit string) (*runTarget, error) {
	if node.desiredState == nil || node.desiredState.Terraform == nil {
		workspace, repo, ok := strings.Cut(homeRepo, "/")
		if !ok || workspace == "" || repo == "" || homeCommit == "" {
			return nil, fmt.Errorf("node %s runs in the repository yago runs from, give it as --repo workspace/repository and --commit, Bitbucket sets both in a pipeline", node.name)
		}
		return &runTarget{workspace: workspace, repo: repo, commit: homeCommit}, nil
	}

	component := node.desiredState.Terraform
	workspace, repo, err := bitbucketRepo(component.URL)
	if err != nil {
		return nil, fmt.Errorf("node %s: %w", node.name, err)
	}
	ref, isTag := component.Ref()
	if ref == "" {
		return nil, fmt.Errorf("node %s's component has neither a tag nor a branch to run", node.name)
	}
	refType := "branches"
	if isTag {
		refType = "tags"
	}
	commit, err := client.commitOf(workspace, repo, refType, ref)
	if err != nil {
		return nil, fmt.Errorf("node %s: %w", node.name, err)
	}
	return &runTarget{workspace: workspace, repo: repo, ref: ref, commit: commit}, nil
}

func (t *runTarget) String() string {
	if t.ref == "" {
		return fmt.Sprintf("%s/%s at %s", t.workspace, t.repo, shortCommit(t.commit))
	}
	return fmt.Sprintf("%s/%s at %s (%s)", t.workspace, t.repo, t.ref, shortCommit(t.commit))
}

func shortCommit(commit string) string {
	return commit[:min(len(commit), 12)]
}

func runLink(target *runTarget, buildNumber int) string {
	return fmt.Sprintf("https://bitbucket.org/%s/%s/pipelines/results/%d", target.workspace, target.repo, buildNumber)
}

// a node's run from its start to its outcome, SUCCESSFUL or why it didn't succeed
type nodeRun struct {
	*preparedNode
	// the run approve was given, started already and waiting at its approval
	waiting       *bitbucketRun
	run           *bitbucketRun
	link          string
	outcome       string
	isPauseLogged bool
	stateFailures int
}

func (r *nodeRun) succeeded() bool {
	return r.outcome == runSucceeded || r.outcome == runNotWaitedFor || r.outcome == runAtApproval
}

// a soft failing node holds nothing up, whatever its outcome
func (r *nodeRun) holdsUp() bool {
	return !r.succeeded() && !r.node.SoftFail
}

func (r *nodeRun) isWaitedOn() bool {
	return r.run != nil && r.outcome == ""
}

type scheduler struct {
	client    *bitbucketClient
	variables map[string]string
	runs      []*nodeRun
	byName    map[string]*nodeRun
	// each stack's first node to fail without soft_fail, after which nothing else in the stack starts
	failed map[string]string
}

func startAndWait(client *bitbucketClient, runs []*nodeRun, variables map[string]string) (*scheduler, error) {
	byName := make(map[string]*nodeRun, len(runs))
	for _, r := range runs {
		byName[r.name] = r
	}
	s := &scheduler{
		client:    client,
		variables: variables,
		runs:      slices.SortedFunc(maps.Values(byName), func(a, b *nodeRun) int { return strings.Compare(a.name, b.name) }),
		byName:    byName,
		failed:    map[string]string{},
	}

	for {
		s.startReady()
		waitedOn := slices.DeleteFunc(slices.Clone(s.runs), func(r *nodeRun) bool { return !r.isWaitedOn() })
		if len(waitedOn) == 0 {
			return s, s.summarise()
		}
		time.Sleep(pollEvery(len(waitedOn)))
		for _, r := range waitedOn {
			r.poll(s.client)
			s.noteFailure(r)
		}
	}
}

// Bitbucket allows as few as 1,000 calls an hour, so past three runs each one is read less often
func pollEvery(runs int) time.Duration {
	return pollInterval * time.Duration((runs+2)/3)
}

// settling a node, by its run failing to start, not being waited for or not starting at all, can start or settle
// what depends on it, so it goes round until a pass settles nothing
func (s *scheduler) startReady() {
	for {
		isSettled := false
		for _, r := range s.runs {
			if r.outcome != "" || r.run != nil {
				continue
			}
			isReady, blocker := r.dependenciesDone(s.byName)
			switch {
			case blocker != "":
				r.skip(blocker + " didn't succeed")
			case s.failed[r.stack] != "":
				r.skip(r.nothingElse() + " starts after " + s.failed[r.stack] + " failed")
			case isReady:
				r.start(s.client, s.variables)
				s.noteFailure(r)
			}
			isSettled = isSettled || r.outcome != ""
		}
		if !isSettled {
			return
		}
	}
}

// runs already going are left to finish, stopping one partway could leave an apply half done and its state locked
func (s *scheduler) noteFailure(r *nodeRun) {
	if s.failed[r.stack] == "" && r.outcome != "" && r.holdsUp() {
		s.failed[r.stack] = r.name
		logging.Warn("Node '%s' failed, so %s starts, and the runs already going are left to finish", r.name, r.nothingElse())
	}
}

func (r *nodeRun) nothingElse() string {
	if r.stack == "" {
		return "nothing else"
	}
	return "nothing else from " + r.stack
}

func (r *nodeRun) skip(reason string) {
	r.outcome = "not started, " + reason
	logging.Warn("Node '%s' %s", r.name, r.outcome)
}

// a dependency outside the nodes being run counts as done, so a node picked on its own can still start
func (r *nodeRun) dependenciesDone(byName map[string]*nodeRun) (isReady bool, blocker string) {
	isReady = true
	for _, dependency := range r.node.DependsOn {
		other, isRun := byName[dependency]
		switch {
		case !isRun:
		case other.outcome == "":
			isReady = false
		case other.holdsUp():
			return false, dependency
		}
	}
	return isReady, ""
}

func (r *nodeRun) start(client *bitbucketClient, variables map[string]string) {
	if r.waiting != nil {
		r.run = r.waiting
		r.poll(client)
		return
	}
	run, err := client.startRun(r.target.workspace, r.target.repo, r.target.commit, r.name, r.pipeline, variables)
	if err != nil {
		r.outcome = "not started, " + err.Error()
		logging.Error("Node '%s' %s", r.name, r.outcome)
		return
	}
	r.run, r.link = run, runLink(r.target, run.BuildNumber)
	if !r.node.WaitsForReturnedStatus() {
		r.outcome = runNotWaitedFor
		logging.Info("Node '%s' started, not waiting for its status, %s", r.name, r.link)
		return
	}
	logging.Info("Node '%s' started, %s", r.name, r.link)
}

func (r *nodeRun) poll(client *bitbucketClient) {
	state, err := client.runState(r.target.workspace, r.target.repo, r.run.UUID)
	isPaused := err == nil && state.State.Stage.Name == "PAUSED"
	if isPaused && r.waiting != nil {
		err = client.runPausedStep(r.target.workspace, r.target.repo, r.run.UUID)
	}
	if err != nil {
		logging.Warn("Couldn't follow node '%s's run, %v", r.name, err)
		if isRefused(err) {
			r.stateFailures++
			if r.stateFailures >= maxStateFailures {
				r.outcome = "unknown, its state couldn't be read"
				if isPaused {
					r.outcome = "still waiting, Bitbucket wouldn't run its manual step"
				}
			}
		}
		return
	}
	r.stateFailures = 0
	switch {
	case state.State.Name == "COMPLETED":
		r.outcome = cmp.Or(state.State.Result.Name, "completed with no result")
		logging.Info("Node '%s' finished, %s, %s", r.name, r.outcome, r.link)
	case isPaused && r.waiting != nil:
		logging.Info("Node '%s' goes ahead, %s", r.name, r.link)
	case isPaused && !r.node.WaitsForApproval():
		r.outcome = runAtApproval
		logging.Info("Node '%s' is %s, %s", r.name, r.outcome, r.link)
	case isPaused && !r.isPauseLogged:
		r.isPauseLogged = true
		logging.Info("Node '%s' is waiting for someone to run its manual step, %s", r.name, r.link)
	}
}

func (s *scheduler) summarise() error {
	logging.Spaces()
	var failed []string
	for _, r := range s.runs {
		outcome := cmp.Or(r.outcome, "not started")
		switch {
		case r.succeeded():
		case r.node.SoftFail:
			outcome += ", soft fail"
		default:
			failed = append(failed, r.name)
		}
		logging.Info("  %s: %s %s", r.name, outcome, r.link)
	}
	if len(failed) > 0 {
		return fmt.Errorf("%d node(s) didn't succeed, %s", len(failed), strings.Join(failed, ", "))
	}
	return nil
}
