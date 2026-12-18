package bitbucket

import (
	"cmp"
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
		Short:   "Check pipelines",
	}

	cmd.AddCommand(newValidateCommand())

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
