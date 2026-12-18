package bitbucket

import (
	"bytes"
	"cmp"
	"errors"
	"fmt"
	"io"
	"maps"
	"path/filepath"
	"slices"
	"strings"

	"github.com/spf13/cobra"

	"github.com/danieleborsaro/yago/internal/utils/logging"
	uRepo "github.com/danieleborsaro/yago/internal/utils/repo"
	"github.com/danieleborsaro/yago/pkg/pipeline"
)

type triggerFlags struct {
	startFlags
	desiredStatesRoot string
	since             string
	save              string
}

func newTriggerCommand() *cobra.Command {
	flags := &triggerFlags{}

	cmd := &cobra.Command{
		Use:   "trigger",
		Short: "Start the pipeline of every desired state a commit changed",
		Long: `Work out which desired states a commit changed and in which environments, start the pipeline each of them
pins and wait for them all, failing if any of them fails.

Every environment gets a run of its own, from its first step to its last. An environment runs when its own
configuration changed, or when something all of the desired state's environments share did, such as its root's
tag. When only the pipeline's pin moved, it runs if its steps came out different. A desired state that pins no
pipeline is left alone, and one that's gone is never destroyed.

A pipeline whose nodes name no desired state is a baseline, so any desired state can pin it and all its nodes
run that desired state. Otherwise the nodes that name the desired state run, waiting for the other nodes the
same commit runs in that environment. One that fails, or can't run at all, stops the rest of its own pipeline in
its own environment and nothing else.

Every run is shown first, with everything that changed but doesn't run, then started only once yes is typed, or
straight away with --auto-approve. The pipelines that are posted are written to the save directory too.

Environment variables:
  BITBUCKET_TOKEN   Access token that can read the nodes' repositories and run their pipelines`,
		RunE: func(cmd *cobra.Command, args []string) error {
			cmd.SilenceUsage = true
			cmd.SilenceErrors = true
			return runTrigger(flags, cmd.InOrStdin(), cmd.ErrOrStderr())
		},
	}

	cmd.Flags().StringVarP(&flags.desiredStatesRoot, "desiredstates-root", "D", ".", "Desired states repository working directory, only what's committed is read")
	cmd.Flags().StringVar(&flags.since, "since", "", "Commit to compare with, for a push of several commits or to start what was held back before, the one before --commit when left out, which for a merge is the branch as it was")
	cmd.Flags().StringVarP(&flags.save, "save", "s", filepath.Join(".gitops", "pipelines"), "Directory the rendered pipelines are written to")
	addStartFlags(cmd, &flags.startFlags)

	return cmd
}

func runTrigger(flags *triggerFlags, input io.Reader, output io.Writer) error {
	client, err := flags.newClient()
	if err != nil {
		return err
	}
	checkouts, err := newGitCheckouts()
	if err != nil {
		return err
	}
	defer checkouts.remove()

	since, before, err := checkouts.desiredStates(flags.desiredStatesRoot, cmp.Or(flags.since, flags.commit+"~1"))
	if err != nil {
		return err
	}
	commit, after, err := checkouts.desiredStates(flags.desiredStatesRoot, flags.commit)
	if err != nil {
		return err
	}
	// the runs get the full hash, as a branch could have moved by the time they check it out
	flags.commit = commit
	logging.Info("Comparing the desired states at %s with %s", shortCommit(since), shortCommit(commit))
	changes, gone, err := pipeline.Changes(before, after)
	if err != nil {
		return err
	}

	t := &trigger{flags: flags, client: client, checkouts: checkouts, unreadable: map[string]bool{}, stackOf: map[string]string{}, brokenStacks: map[string]error{}}
	for _, path := range gone {
		t.leaveOut("%s, it's gone, and a trigger never destroys anything", path)
	}
	for _, change := range changes {
		t.add(change)
	}
	doc, prepared := t.connect()

	if len(t.leftOut) > 0 {
		_, _ = fmt.Fprintf(output, "yago bb pipeline trigger won't start anything for these\n  - %s\n", strings.Join(t.leftOut, "\n  - "))
	}
	if len(prepared) == 0 {
		_, _ = fmt.Fprintf(output, "Nothing to start between %s and %s\n", shortCommit(since), shortCommit(commit))
	} else {
		err = flags.showAndStart("trigger", client, doc, prepared, input, output)
	}
	return errors.Join(append(t.refused, err)...)
}

// the desired states as they are in a commit, whatever the working tree looks like
func (c *gitCheckouts) desiredStates(root, ref string) (commit, path string, err error) {
	if root, err = filepath.Abs(root); err != nil {
		return "", "", err
	}
	if commit, err = uRepo.CommitOf(root, ref); err != nil {
		return "", "", fmt.Errorf("couldn't find the desired states commit %s in %s, a shallow clone may not go back that far: %w", ref, root, err)
	}
	if path, err = c.checkout(root, commit); err != nil {
		return "", "", fmt.Errorf("failed to check the desired states out at %s: %w", ref, err)
	}
	return commit, path, nil
}

type trigger struct {
	flags     *triggerFlags
	client    *bitbucketClient
	checkouts *gitCheckouts
	runs      []*triggeredRun
	// what changed but doesn't run, with why
	leftOut []string
	// the ones left out that should have run
	refused    []error
	unreadable map[string]bool
	// where each change with something to deploy runs, empty when that's nowhere
	stackOf map[string]string
	// why nothing in a stack can start
	brokenStacks map[string]error
}

type triggeredRun struct {
	*preparedNode
	change pipeline.Change
	pinned *pinnedDocument
	// the node's name in the pinned pipeline, the run's own name says which desired state and environment it's for
	entry string
}

func (t *trigger) leaveOut(format string, args ...any) {
	if line := fmt.Sprintf(format, args...); !slices.Contains(t.leftOut, line) {
		t.leftOut = append(t.leftOut, line)
	}
}

func (t *trigger) refuse(format string, args ...any) {
	refusal := fmt.Errorf(format, args...)
	t.refused = append(t.refused, refusal)
	t.leaveOut("%v", refusal)
}

// a change that can't run takes the rest of its stack with it, as that could be waiting for it, but never anything else
func (t *trigger) add(change pipeline.Change) {
	stack, runs, err := t.prepare(change)
	if stack == "" || len(runs) > 0 || err != nil {
		t.stackOf[change.String()] = stack
	}
	if err != nil {
		t.breakStack(stack)
		t.refuse("%s, %w", change, err)
		return
	}
	t.runs = append(t.runs, runs...)
}

func (t *trigger) breakStack(stack string) {
	t.brokenStacks[stack] = fmt.Errorf("something else in %s can't run", stack)
}

func (t *trigger) prepare(change pipeline.Change) (stack string, runs []*triggeredRun, err error) {
	switch {
	case change.After == nil && change.Err == nil:
		t.leaveOut("%s, %s", change, change.Reason)
		return "", nil, nil
	case change.After == nil:
		t.unreadable[change.DesiredState] = true
		if change.Reason == pipeline.ReasonBrokenBefore {
			t.leaveOut("%s, %s, %v", change, change.Reason, change.Err)
			return "", nil, nil
		}
		return "", nil, change.Err
	case change.After.Pipelines == nil:
		t.leaveOut("%s, it pins no pipeline", change.DesiredState)
		return "", nil, nil
	}
	// projects pinning the same pipeline file are one stack in each environment, whichever version each of them is on
	pin := change.After.Pipelines
	stack = fmt.Sprintf("%s in %s for %s", filepath.Clean(pin.Path), repositoryName(pin.URL), change.Environment)
	if change.Err != nil {
		return stack, nil, change.Err
	}
	pinned, err := t.checkouts.pinnedDocument(change.DesiredState, pin)
	if err != nil {
		return stack, nil, err
	}
	if pinned.isBaseline {
		// sharing a baseline says nothing about two projects depending on each other
		stack = change.DesiredState + " for " + change.Environment
	}
	entries := pinned.entriesFor(change.DesiredState)
	if len(entries) == 0 {
		return stack, nil, fmt.Errorf("no node in %s runs it", pin)
	}
	for _, entry := range pinned.entriesFor("") {
		t.leaveOut("%s in %s, it has no desired state, so only yago bb pipeline run starts it", entry, pin)
	}

	for _, entry := range entries {
		name := runName(change, entry, len(entries) == 1)
		run := &triggeredRun{change: change, pinned: pinned, entry: entry, preparedNode: &preparedNode{
			name:         name,
			node:         pinned.Pipeline.Nodes[entry],
			desiredState: change.After,
			environments: []string{change.Environment},
			source:       pin.String(),
			reason:       change.Reason,
			stack:        stack,
			path:         filepath.Join(t.flags.save, name+".yaml"),
		}}
		run.pipeline, err = t.render(run, pinned)
		if errors.Is(err, errNothingToRun) {
			t.leaveOut("%s, every step's if is false", name)
			continue
		}
		if err != nil {
			return stack, nil, err
		}
		if t.ranTheSame(run) {
			t.leaveOut("%s, its pipeline changed but not what it runs", name)
			continue
		}
		if run.target, err = resolveTarget(t.client, run.preparedNode, t.flags.repo, t.flags.commit); err != nil {
			return stack, nil, err
		}
		if err := run.write(); err != nil {
			return stack, nil, err
		}
		runs = append(runs, run)
	}
	return stack, runs, nil
}

func (t *trigger) render(run *triggeredRun, pinned *pinnedDocument) ([]byte, error) {
	node := pinned.Pipeline.Nodes[run.entry]
	values, err := t.checkouts.values(node, run.desiredState, "", run.environments)
	if err != nil {
		return nil, err
	}
	return renderNode(run.name, node, pinned.root, run.environments, values)
}

// only the pipeline's pin moved and this environment's steps come out as they did before, steps that can't be worked
// out from the old pin any more count as different
func (t *trigger) ranTheSame(run *triggeredRun) bool {
	if run.change.Reason != pipeline.ReasonPipeline || run.change.Before.Pipelines == nil {
		return false
	}
	pinned, err := t.checkouts.pinnedDocument(run.change.DesiredState, run.change.Before.Pipelines)
	if err != nil {
		logging.Warn("Couldn't compare '%s' with the pipeline pinned before, so it runs, %v", run.name, err)
		return false
	}
	rendered, err := t.render(run, pinned)
	return err == nil && bytes.Equal(rendered, run.pipeline)
}

// the runs that can start, in one document with each waiting for the ones it depends on
func (t *trigger) connect() (*pipeline.Document, []*preparedNode) {
	t.orderStacks()
	t.breakClashingStacks()
	doc := newDocument()
	var prepared []*preparedNode
	for _, run := range t.runs {
		if err := t.brokenStacks[run.stack]; err != nil {
			t.refuse("%s, %w", run.name, err)
			continue
		}
		doc.Pipeline.Nodes[run.name] = run.node
		prepared = append(prepared, run.preparedNode)
	}
	return doc, prepared
}

// a run waits for the runs of the nodes its entry depends on, the ones in its own stack. One that depends on a change
// deployed elsewhere, or not at all, has nothing to wait for, so its stack can't start
func (t *trigger) orderStacks() {
	type node struct{ stack, entry string }
	names := map[node]string{}
	for _, run := range t.runs {
		names[node{run.stack, run.entry}] = run.name
	}
	stacks := map[string]*pipeline.Document{}
	for _, run := range t.runs {
		changeOf := func(entry string) string {
			return pipeline.Change{DesiredState: filepath.Clean(run.pinned.Pipeline.Nodes[entry].DesiredState), Environment: run.change.Environment}.String()
		}
		isRun := func(entry string) bool { return names[node{run.stack, entry}] != "" }
		isElsewhere := func(entry string) bool {
			stack, hasChanged := t.stackOf[changeOf(entry)]
			return hasChanged && stack != run.stack
		}
		run.node.DependsOn = nil
		for _, entry := range run.pinned.KeptDependencies(run.entry, func(entry string) bool { return isRun(entry) || isElsewhere(entry) }) {
			if !isRun(entry) {
				t.brokenStacks[run.stack] = fmt.Errorf("it's behind %s, which changed too but doesn't run in the same pipeline", changeOf(entry))
				continue
			}
			run.node.DependsOn = append(run.node.DependsOn, names[node{run.stack, entry}])
		}
		if stacks[run.stack] == nil {
			stacks[run.stack] = newDocument()
		}
		stacks[run.stack].Pipeline.Nodes[run.name] = run.node
	}
	// two versions of a pipeline that are fine on their own can still wait for each other
	for stack, doc := range stacks {
		if _, err := doc.Layers(); err != nil {
			t.brokenStacks[stack] = err
		}
	}
}

// a stack can't start when a desired state it names can't be read, as it could be waiting for that one, or when one of
// its runs would have the same name as another
func (t *trigger) breakClashingStacks() {
	byName := map[string]*triggeredRun{}
	for _, run := range t.runs {
		for _, node := range run.pinned.Pipeline.Nodes {
			if t.unreadable[filepath.Clean(node.DesiredState)] {
				t.breakStack(run.stack)
			}
		}
		if other := byName[run.name]; other != nil {
			err := fmt.Errorf("%s and %s would both run as %s", other.change.DesiredState, run.change.DesiredState, run.name)
			t.brokenStacks[other.stack], t.brokenStacks[run.stack] = err, err
		}
		byName[run.name] = run
	}
}

func newDocument() *pipeline.Document {
	return &pipeline.Document{Pipeline: pipeline.Pipeline{Nodes: map[string]pipeline.Node{}}}
}

// the desired state's directory and the environment, with the node between them when the desired state has several
func runName(change pipeline.Change, entry string, isOnlyEntry bool) string {
	path := filepath.ToSlash(strings.TrimSuffix(change.DesiredState, filepath.Ext(change.DesiredState)))
	parts := strings.Split(strings.TrimSuffix(path, "/desiredstate"), "/")
	if !isOnlyEntry {
		parts = append(parts, entry)
	}
	return strings.Join(append(parts, change.Environment), "_")
}

type pinnedDocument struct {
	*pipeline.Document
	root       string
	isBaseline bool
}

func (c *gitCheckouts) pinnedDocument(desiredState string, pin *pipeline.GitComponent) (*pinnedDocument, error) {
	file, root, err := c.pinnedFile("its pipelines component", pin)
	if err != nil {
		return nil, err
	}
	doc, isBaseline, err := pipeline.LoadPinned(file, root, desiredState)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", pin, err)
	}
	return &pinnedDocument{Document: doc, root: root, isBaseline: isBaseline}, nil
}

func (p *pinnedDocument) entriesFor(desiredState string) []string {
	names := slices.Sorted(maps.Keys(p.Pipeline.Nodes))
	return slices.DeleteFunc(names, func(name string) bool {
		return filepath.Clean(p.Pipeline.Nodes[name].DesiredState) != filepath.Clean(desiredState)
	})
}
