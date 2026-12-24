package bitbucket

import (
	"cmp"
	"fmt"
	"path/filepath"
	"strings"

	"github.com/spf13/cobra"

	"github.com/danieleborsaro/yago/internal/utils/logging"
	"github.com/danieleborsaro/yago/pkg/pipeline"
)

func NewBitbucketCommand() *cobra.Command {
	cmd := &cobra.Command{
		Use:     "bb",
		Aliases: []string{"bitbucket"},
		Short:   "Wrap Bitbucket",
	}

	cmd.AddCommand(newPipelineCommand())

	return cmd
}

func newPipelineCommand() *cobra.Command {
	cmd := &cobra.Command{
		Use:     "pipeline",
		Aliases: []string{"pl"},
		Short:   "Check pipelines, write the Bitbucket runs their nodes start and start them",
	}

	cmd.AddCommand(newValidateCommand())
	cmd.AddCommand(newAssembleCommand())
	cmd.AddCommand(newRunCommand())
	cmd.AddCommand(newTriggerCommand())
	cmd.AddCommand(newApproveCommand())

	return cmd
}

func newValidateCommand() *cobra.Command {
	var pipelineFile, pipelinesWorkdir string

	cmd := &cobra.Command{
		Use:     "validate",
		Aliases: []string{"v"},
		Short:   "Check a pipeline against its schema and its dependency graph",
		RunE: func(cmd *cobra.Command, args []string) error {
			doc, err := pipeline.LoadDocument(pipelineFile, cmp.Or(pipelinesWorkdir, "."))
			if err != nil {
				return err
			}
			logging.Info("Pipeline '%s' is valid, %d node(s)", pipelineFile, len(doc.Pipeline.Nodes))
			return logStartOrder(doc)
		},
	}

	cmd.Flags().StringVarP(&pipelineFile, "pipeline", "f", "", "Pipeline file")
	cmd.Flags().StringVarP(&pipelinesWorkdir, "pipelines-repo-workdir", "p", "", "Pipelines repository working directory, the included pipelines' paths are relative to it, the current directory if not provided")
	_ = cmd.MarkFlagRequired("pipeline")

	return cmd
}

func addNodeFlags(cmd *cobra.Command, options *prepareOptions) {
	cmd.Flags().StringVarP(&options.pipelineFile, "pipeline", "f", "", "Pipeline file")
	cmd.Flags().StringVarP(&options.pipelinesWorkdir, "pipelines-repo-workdir", "p", "", "Pipelines repository working directory, the templates' paths are relative to it, if not provided each node's entry and template come from the pipeline its desiredstate pins, or the current directory when it pins none")
	cmd.Flags().StringVarP(&options.desiredStatesRoot, "desiredstates-root", "D", ".", "Desired states repository working directory, the nodes' desired states are relative to it")
	cmd.Flags().StringVarP(&options.configurationRoot, "configuration-root", "c", "", "Configuration file for one node in one environment, if not provided it will be cloned as per desiredstate")
	cmd.Flags().StringSliceVarP(&options.nodes, "node", "n", nil, "Node to use, repeat for more, every node when left out")
	cmd.Flags().StringSliceVarP(&options.environments, "environment", "e", nil, "Environment the nodes with a desired state run in, repeat for more")
	cmd.Flags().StringVarP(&options.save, "save", "s", filepath.Join(".gitops", "pipelines"), "Directory the rendered pipelines are written to")
	_ = cmd.MarkFlagRequired("pipeline")
}

func logNodeFlags(options *prepareOptions) {
	logging.Info("Pipeline:       '%s'", options.pipelineFile)
	logging.Info("Pipelines repo: '%s'", options.pipelinesWorkdir)
	logging.Info("Desired states: '%s'", options.desiredStatesRoot)
	logging.Info("Config:         '%s'", options.configurationRoot)
	logging.Info("Nodes:          '%s'", strings.Join(options.nodes, ", "))
	logging.Info("Environments:   '%s'", strings.Join(options.environments, ", "))
	logging.Info("Save:           '%s'", options.save)
	logging.Spaces()
}

func newAssembleCommand() *cobra.Command {
	options := &prepareOptions{}

	cmd := &cobra.Command{
		Use:     "assemble",
		Aliases: []string{"A"},
		Short:   "Write the Bitbucket pipeline each node would run, without running anything",
		Long: `Write the Bitbucket pipeline each node would run in its own repository, one file per node,
and log the order the nodes would start in. Nothing is sent to Bitbucket.

A node with a desired state runs each step of its template once per environment given with -e,
with its values read from that environment's configuration. A node without one runs its template once.`,
		RunE: func(cmd *cobra.Command, args []string) error {
			logNodeFlags(options)
			doc, prepared, err := prepare(options)
			if err != nil {
				return err
			}
			for _, node := range prepared {
				for line := range strings.SplitSeq(describeNode(node, componentRepo(node)), "\n") {
					logging.Info("%s", line)
				}
			}
			logging.Spaces()
			return logStartOrder(doc)
		},
	}

	addNodeFlags(cmd, options)
	return cmd
}

// a block per node, so what pins and includes made of it can be seen before anything runs
func describeNode(node *preparedNode, runsIn string) string {
	header := "  - " + node.name
	if len(node.node.DependsOn) > 0 {
		header += ", after " + strings.Join(node.node.DependsOn, ", ")
	}
	where := "      runs in " + runsIn
	if len(node.environments) > 0 {
		where += " for " + strings.Join(node.environments, ", ")
	}
	if node.reason != "" {
		where += "\n      because " + node.reason
	}
	source := node.source
	if node.node.IncludedBy != "" {
		source = fmt.Sprintf("include %s (%s) in %s", node.node.IncludedBy, node.node.IncludedFrom, source)
	}
	written := "      pipeline written to " + node.path
	switch {
	case !node.node.WaitsForReturnedStatus():
		written += ", not waited for"
	case !node.node.WaitsForApproval():
		written += ", waited for as far as its approval"
	}
	if node.node.SoftFail {
		written += ", soft fail"
	}
	return strings.Join([]string{header, where, "      entry from " + source, written}, "\n")
}

// assemble doesn't ask Bitbucket for the commit, so this is as far as it can tell
func componentRepo(node *preparedNode) string {
	if node.desiredState == nil || node.desiredState.Terraform == nil {
		return "the repository yago runs from"
	}
	ref, _ := node.desiredState.Terraform.Ref()
	return repositoryName(node.desiredState.Terraform.URL) + " at " + ref
}

func logStartOrder(doc *pipeline.Document) error {
	layers, err := doc.Layers()
	if err != nil {
		return err
	}
	logging.Info("Start order, each node starting once the nodes it depends on have finished:")
	for i, layer := range layers {
		logging.Info("  %d. %s", i+1, strings.Join(layer, ", "))
	}
	return nil
}
