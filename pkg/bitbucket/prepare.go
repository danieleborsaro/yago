package bitbucket

import (
	"cmp"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/danieleborsaro/yago/internal/parser"
	"github.com/danieleborsaro/yago/internal/utils/logging"
	"github.com/danieleborsaro/yago/pkg/pipeline"
)

type prepareOptions struct {
	pipelineFile      string
	pipelinesWorkdir  string
	desiredStatesRoot string
	configurationRoot string
	nodes             []string
	environments      []string
	save              string
}

type preparedNode struct {
	name         string
	node         pipeline.Node
	desiredState *pipeline.DesiredStateInfo
	// where the node's entry was read
	source   string
	pipeline []byte
	path     string
}

func prepare(options *prepareOptions) (*pipeline.Document, []*preparedNode, error) {
	doc, err := pipeline.LoadDocument(options.pipelineFile, cmp.Or(options.pipelinesWorkdir, "."))
	if err != nil {
		return nil, nil, err
	}
	names := options.nodes
	if len(names) == 0 {
		names = slices.Sorted(maps.Keys(doc.Pipeline.Nodes))
	}
	if options.configurationRoot != "" && len(names) != 1 {
		return nil, nil, fmt.Errorf("a configuration file is one node's configuration, so name exactly one node with it")
	}
	if err := os.MkdirAll(options.save, 0o750); err != nil {
		return nil, nil, fmt.Errorf("failed to create %s: %w", options.save, err)
	}

	prepared := make([]*preparedNode, 0, len(names))
	for _, name := range names {
		node, ok := doc.Pipeline.Nodes[name]
		if !ok {
			return nil, nil, fmt.Errorf("pipeline %s has no node %s", options.pipelineFile, name)
		}
		result, err := prepareNode(options, name, node)
		if errors.Is(err, errNothingToRun) {
			logging.Info("Node '%s' has nothing to run in %s, so it's left out", name, strings.Join(options.environments, ", "))
			continue
		}
		if err != nil {
			return nil, nil, err
		}
		prepared = append(prepared, result)
	}
	return doc, prepared, nil
}

func prepareNode(options *prepareOptions, name string, node pipeline.Node) (*preparedNode, error) {
	result := &preparedNode{name: name, node: node, source: options.pipelineFile, path: filepath.Join(options.save, name+".yaml")}
	templatesDir := cmp.Or(options.pipelinesWorkdir, ".")
	var values map[string]map[string]string
	if node.DesiredState != "" {
		path := filepath.Join(options.desiredStatesRoot, node.DesiredState)
		var err error
		if result.desiredState, err = pipeline.ReadDesiredState(path); err != nil {
			return nil, err
		}
		for _, environment := range options.environments {
			if !result.desiredState.HasEnvironment(environment) {
				return nil, fmt.Errorf("node %s's desired state %s has no environment %s", name, node.DesiredState, environment)
			}
		}
		// a condition's path is read like a value, under its own path, and never exported
		paths := map[string]string{}
		maps.Copy(paths, result.node.Values)
		for _, conditionPath := range result.node.ConditionPaths() {
			paths[conditionPath] = conditionPath
		}
		if values, err = pipeline.ResolveValues(path, options.configurationRoot, options.environments, paths); err != nil {
			return nil, fmt.Errorf("node %s: %w", name, err)
		}
	}
	if result.node.IncludedBy != "" {
		result.source = fmt.Sprintf("include %s (%s) in %s", result.node.IncludedBy, result.node.IncludedFrom, result.source)
	}

	templates := make([][]map[string]any, 0, len(result.node.Steps))
	for _, step := range result.node.Steps {
		template, err := LoadTemplate(filepath.Join(templatesDir, step.Template))
		if err != nil {
			return nil, err
		}
		templates = append(templates, template)
	}
	rendered, err := Render(name, result.node, templates, options.environments, values)
	if err != nil {
		return nil, err
	}
	content, err := parser.NewYAMLHandler("").ToString(rendered)
	if err != nil {
		return nil, err
	}
	result.pipeline = []byte(content)
	if err := os.WriteFile(result.path, result.pipeline, 0o600); err != nil {
		return nil, fmt.Errorf("failed to write %s: %w", result.path, err)
	}
	return result, nil
}
