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
	uRepo "github.com/danieleborsaro/yago/internal/utils/repo"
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
	// where the node's entry was read, the pipeline file given or the one its desired state pins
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
	pins, err := newPinnedPipelines()
	if err != nil {
		return nil, nil, err
	}
	defer pins.remove()

	prepared := make([]*preparedNode, 0, len(names))
	for _, name := range names {
		node, ok := doc.Pipeline.Nodes[name]
		if !ok {
			return nil, nil, fmt.Errorf("pipeline %s has no node %s", options.pipelineFile, name)
		}
		result, err := prepareNode(options, pins, name, node)
		if errors.Is(err, errNothingToRun) {
			logging.Info("Node '%s' has nothing to run in %s, so it's left out", name, strings.Join(options.environments, ", "))
			continue
		}
		if err != nil {
			return nil, nil, err
		}
		doc.Pipeline.Nodes[name] = result.node
		prepared = append(prepared, result)
	}
	// a pinned entry can depend on other nodes than the pipeline file says, so they're checked again together
	if err := doc.Validate(); err != nil {
		return nil, nil, fmt.Errorf("pipeline %s with its nodes' pinned entries: %w", options.pipelineFile, err)
	}
	return doc, prepared, nil
}

func prepareNode(options *prepareOptions, pins *pinnedPipelines, name string, node pipeline.Node) (*preparedNode, error) {
	result := &preparedNode{name: name, node: node, source: options.pipelineFile, path: filepath.Join(options.save, name+".yaml")}
	templatesDir := cmp.Or(options.pipelinesWorkdir, ".")
	var values map[string]map[string]string
	if node.DesiredState != "" {
		path := filepath.Join(options.desiredStatesRoot, node.DesiredState)
		var err error
		if result.desiredState, err = pipeline.ReadDesiredState(path); err != nil {
			return nil, err
		}
		if pin := result.desiredState.Pipelines; options.pipelinesWorkdir == "" && pin != nil {
			if result.node, templatesDir, err = pins.entry(name, node.DesiredState, pin); err != nil {
				return nil, err
			}
			ref, _ := pin.Ref()
			result.source = pin.Path + " at " + ref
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

// one clone per repository and ref, all under a directory that goes once the nodes are prepared
type pinnedPipelines struct {
	dir    string
	clones map[string]string
}

func newPinnedPipelines() (*pinnedPipelines, error) {
	dir, err := os.MkdirTemp("", "yago-pipelines-")
	if err != nil {
		return nil, fmt.Errorf("failed to make a directory to clone pinned pipelines in: %w", err)
	}
	return &pinnedPipelines{dir: dir, clones: map[string]string{}}, nil
}

func (p *pinnedPipelines) remove() {
	if err := os.RemoveAll(p.dir); err != nil {
		logging.Warn("Couldn't remove the pinned pipelines' clones in %s, %v", p.dir, err)
	}
}

// the entry's template path starts at the clone's root, the same as at a pipelines repo workdir
func (p *pinnedPipelines) entry(name, desiredState string, pin *pipeline.GitComponent) (pipeline.Node, string, error) {
	ref, isTag := pin.Ref()
	if ref == "" {
		return pipeline.Node{}, "", fmt.Errorf("node %s's pipelines component has neither a tag nor a branch", name)
	}
	if pin.Path == "" || pin.Path == "." {
		return pipeline.Node{}, "", fmt.Errorf("node %s's pipelines component needs a path, the pipeline file the node's entry is in", name)
	}
	clone, err := p.clone(pin.URL, ref, isTag)
	if err != nil {
		return pipeline.Node{}, "", fmt.Errorf("failed to clone node %s's pipelines repository %s at %s: %w", name, pin.URL, ref, err)
	}
	doc, err := pipeline.LoadDocument(filepath.Join(clone, pin.Path), clone)
	if err != nil {
		return pipeline.Node{}, "", fmt.Errorf("node %s's pinned pipeline at %s: %w", name, ref, err)
	}
	node, ok := doc.Pipeline.Nodes[name]
	if !ok {
		return pipeline.Node{}, "", fmt.Errorf("node %s isn't in %s at %s", name, pin.Path, ref)
	}
	if node.DesiredState != desiredState {
		return pipeline.Node{}, "", fmt.Errorf("node %s runs desired state %s, but %s at %s gives it %s", name, desiredState, pin.Path, ref, node.DesiredState)
	}
	logging.Info("Node '%s' comes from %s at %s", name, pin.Path, ref)
	return node, clone, nil
}

// git clone --branch takes a branch over a tag of the same name, so the whole repository is cloned and the exact
// tag or branch checked out
func (p *pinnedPipelines) clone(url, ref string, isTag bool) (string, error) {
	exact := "refs/remotes/origin/" + ref
	if isTag {
		exact = "refs/tags/" + ref
	}
	key := url + "#" + exact
	if path, ok := p.clones[key]; ok {
		return path, nil
	}
	// a clone is named after its repository, so each ref needs a directory of its own
	dir, err := os.MkdirTemp(p.dir, "")
	if err != nil {
		return "", err
	}
	// forced, as yago's clone cache would hand back a clone an earlier prepare has removed
	repository, err := uRepo.CloneBranch(url, dir, "", true, nil)
	if err != nil {
		return "", err
	}
	if err := repository.CheckoutRef(exact); err != nil {
		return "", err
	}
	p.clones[key] = repository.GetPath()
	return repository.GetPath(), nil
}
