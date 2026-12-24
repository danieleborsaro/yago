package bitbucket

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"

	"github.com/spf13/cobra"

	"github.com/danieleborsaro/yago/internal/parser"
	"github.com/danieleborsaro/yago/internal/utils/logging"
	"github.com/danieleborsaro/yago/internal/utils/prompt"
	"github.com/danieleborsaro/yago/pkg/pipeline"
)

const (
	approvalName        = "approve"
	waitingRunsVariable = "WAITING_RUNS"
)

// a run left at its approval, as the approval's pipeline hands it to approve
type waitingRun struct {
	Name        string   `json:"name"`
	Workspace   string   `json:"workspace"`
	Repo        string   `json:"repo"`
	UUID        string   `json:"uuid"`
	BuildNumber int      `json:"build_number"`
	Stack       string   `json:"stack,omitempty"`
	DependsOn   []string `json:"depends_on,omitempty"`
	SoftFail    bool     `json:"soft_fail,omitempty"`
}

// the pipeline that asks for one approval, in the repository yago runs from
type approval struct {
	steps  []map[string]any
	target *runTarget
}

func newApproveCommand() *cobra.Command {
	var isDryRun, isAutoApprove bool

	cmd := &cobra.Command{
		Use:   "approve",
		Short: "Approve every run waiting for the same approval, in order",
		Long: `Run the manual step of every run that run or trigger left waiting for approval, each once the runs it depends on
have finished, and wait for them all, failing if any of them fails.

The pipeline that --approval starts runs this once someone approves it. A run that was approved on its own is
only waited for, so after a failure is fixed and its step rerun, approving again carries on from there.

Every run is shown first, then approved only once yes is typed, or straight away with --auto-approve.

Environment variables:
  BITBUCKET_TOKEN   Access token that can run the pipelines that are waiting
  WAITING_RUNS      The runs that are waiting, which yago sets on the steps of the pipeline --approval starts`,
		RunE: func(cmd *cobra.Command, args []string) error {
			cmd.SilenceUsage = true
			cmd.SilenceErrors = true
			return runApprove(isDryRun, isAutoApprove, cmd.InOrStdin(), cmd.ErrOrStderr())
		},
	}

	cmd.Flags().BoolVar(&isDryRun, "dry-run", false, "Show the runs without approving them")
	cmd.Flags().BoolVarP(&isAutoApprove, "auto-approve", "A", false, "Auto approve, do not ask for confirmation")

	return cmd
}

func runApprove(isDryRun, isAutoApprove bool, input io.Reader, output io.Writer) error {
	client, err := clientFromEnvironment()
	if err != nil {
		return err
	}
	var waiting []waitingRun
	if err := json.Unmarshal([]byte(os.Getenv(waitingRunsVariable)), &waiting); err != nil {
		return fmt.Errorf("%s isn't the list of runs that are waiting, yago sets it on the steps of the pipeline --approval starts: %w", waitingRunsVariable, err)
	}

	_, _ = fmt.Fprintln(output, "yago bb pipeline approve will run what's waiting for approval in these")
	runs := make([]*nodeRun, 0, len(waiting))
	for _, w := range waiting {
		target := &runTarget{workspace: w.Workspace, repo: w.Repo}
		r := &nodeRun{
			preparedNode: &preparedNode{name: w.Name, node: pipeline.Node{DependsOn: w.DependsOn, SoftFail: w.SoftFail}, stack: w.Stack, target: target},
			waiting:      &bitbucketRun{UUID: w.UUID, BuildNumber: w.BuildNumber},
			link:         runLink(target, w.BuildNumber),
		}
		runs = append(runs, r)
		header := r.name
		if len(w.DependsOn) > 0 {
			header += ", after " + strings.Join(w.DependsOn, ", ")
		}
		_, _ = fmt.Fprintf(output, "  - %s\n      %s\n", header, r.link)
	}
	if isDryRun {
		_, _ = fmt.Fprintln(output, "This is a dry run, nothing was approved")
		return nil
	}
	if !isAutoApprove {
		if err := prompt.ConfirmTyped(input, output, "Type yes to go ahead: ", "yes"); err != nil {
			return fmt.Errorf("nothing was approved, %w (use --auto-approve when there is nobody to ask)", err)
		}
	}
	_, err = startAndWait(client, runs, nil)
	return err
}

// nil without --approval. Checked before anything starts, as by the time it's needed everything is waiting for it
func (flags *startFlags) loadApproval() (*approval, error) {
	if flags.approval == "" {
		return nil, nil
	}
	steps, err := LoadTemplate(flags.approval)
	if err != nil {
		return nil, err
	}
	if !slices.ContainsFunc(steps, func(step map[string]any) bool { return step["trigger"] == "manual" }) {
		return nil, fmt.Errorf("template %s has no step with trigger: manual, so nobody would be asked", flags.approval)
	}
	target, err := resolveTarget(nil, &preparedNode{name: approvalName}, flags.repo, flags.commit)
	if err != nil {
		return nil, err
	}
	a := &approval{steps: steps, target: target}
	_, err = a.render(nil)
	return a, err
}

func (a *approval) render(waiting []waitingRun) ([]byte, error) {
	runs, err := json.Marshal(waiting)
	if err != nil {
		return nil, err
	}
	node := pipeline.Node{Steps: make([]pipeline.Step, 1), Inputs: map[string]any{waitingRunsVariable: string(runs)}}
	rendered, err := Render(approvalName, node, [][]map[string]any{a.steps}, nil, nil)
	if err != nil {
		return nil, err
	}
	content, err := parser.NewYAMLHandler("").ToString(rendered)
	return []byte(content), err
}

// what's waiting in a stack where something failed is left to an approval of its own, as the stack isn't whole
func (a *approval) ask(doc *pipeline.Document, s *scheduler) error {
	isWaiting := func(name string) bool { return s.byName[name] != nil && s.byName[name].outcome == runAtApproval }
	var waiting []waitingRun
	for _, r := range s.runs {
		if !isWaiting(r.name) {
			continue
		}
		if s.failed[r.stack] != "" {
			logging.Warn("Node '%s' isn't part of the approval, as %s failed, %s", r.name, s.failed[r.stack], r.link)
			continue
		}
		waiting = append(waiting, waitingRun{
			Name: r.name, Workspace: r.target.workspace, Repo: r.target.repo, UUID: r.run.UUID, BuildNumber: r.run.BuildNumber,
			Stack: r.stack, DependsOn: doc.KeptDependencies(r.name, isWaiting), SoftFail: r.node.SoftFail,
		})
	}
	if len(waiting) == 0 {
		return nil
	}
	content, err := a.render(waiting)
	if err != nil {
		return err
	}
	run, err := s.client.startRun(a.target.workspace, a.target.repo, a.target.commit, approvalName, content, s.variables)
	if err != nil {
		return fmt.Errorf("couldn't ask for one approval, so each run waits for its own: %w", err)
	}
	logging.Info("%d run(s) wait for one approval, %s", len(waiting), runLink(a.target, run.BuildNumber))
	return nil
}
