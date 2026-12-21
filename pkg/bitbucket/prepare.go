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
	environments []string
	// where the node's entry was read, the pipeline file given or the one its desired state pins
	source string
	// why it runs, only trigger has one
	reason string
	// a failure only stops what shares its stack, which is everything under run
	stack    string
	pipeline []byte
	path     string
	// assemble never asks Bitbucket, so it has none
	target *runTarget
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
	checkouts, err := newGitCheckouts()
	if err != nil {
		return nil, nil, err
	}
	defer checkouts.remove()

	prepared := make([]*preparedNode, 0, len(names))
	for _, name := range names {
		node, ok := doc.Pipeline.Nodes[name]
		if !ok {
			return nil, nil, fmt.Errorf("pipeline %s has no node %s", options.pipelineFile, name)
		}
		result, err := prepareNode(options, checkouts, name, node)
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

func prepareNode(options *prepareOptions, checkouts *gitCheckouts, name string, node pipeline.Node) (*preparedNode, error) {
	result := &preparedNode{name: name, node: node, source: options.pipelineFile, path: filepath.Join(options.save, name+".yaml")}
	templatesDir := cmp.Or(options.pipelinesWorkdir, ".")
	var values map[string]map[string]string
	var err error
	if node.DesiredState != "" {
		if result.desiredState, err = pipeline.ReadDesiredState(filepath.Join(options.desiredStatesRoot, node.DesiredState)); err != nil {
			return nil, err
		}
		if pin := result.desiredState.Pipelines; options.pipelinesWorkdir == "" && pin != nil {
			if result.node, templatesDir, err = checkouts.entry(name, node.DesiredState, pin); err != nil {
				return nil, err
			}
			result.source = pin.String()
		}
		component := result.node.RunsIn()
		if result.node.Component != "" && result.desiredState.Component(component) == nil {
			return nil, fmt.Errorf("node %s runs in its desired state's %s repository, which %s doesn't pin", name, component, node.DesiredState)
		}
		for _, environment := range options.environments {
			if !result.desiredState.HasEnvironment(environment) {
				return nil, fmt.Errorf("node %s's desired state %s has no environment %s", name, node.DesiredState, environment)
			}
			if result.desiredState.Configuration(environment, component) == nil {
				return nil, fmt.Errorf("node %s's desired state %s has no %s configuration for %s", name, node.DesiredState, component, environment)
			}
		}
		result.environments = options.environments
		if values, err = checkouts.values(result.node, result.desiredState, options.configurationRoot, options.environments); err != nil {
			return nil, fmt.Errorf("node %s: %w", name, err)
		}
	}
	if result.pipeline, err = renderNode(name, result.node, templatesDir, options.environments, values); err != nil {
		return nil, err
	}
	return result, result.write()
}

func renderNode(name string, node pipeline.Node, templatesDir string, environments []string, values map[string]map[string]string) ([]byte, error) {
	templates := make([][]map[string]any, 0, len(node.Steps))
	for _, step := range node.Steps {
		template, err := LoadTemplate(filepath.Join(templatesDir, step.Template))
		if err != nil {
			return nil, err
		}
		templates = append(templates, template)
	}
	rendered, err := Render(name, node, templates, environments, values)
	if err != nil {
		return nil, err
	}
	content, err := parser.NewYAMLHandler("").ToString(rendered)
	return []byte(content), err
}

// the repository the node's run goes to, nil when it runs in the one yago runs from
func (n *preparedNode) component() *pipeline.GitComponent {
	if n.desiredState == nil {
		return nil
	}
	return n.desiredState.Component(n.node.RunsIn())
}

func (n *preparedNode) write() error {
	if err := os.MkdirAll(filepath.Dir(n.path), 0o750); err != nil {
		return fmt.Errorf("failed to create %s: %w", filepath.Dir(n.path), err)
	}
	if err := os.WriteFile(n.path, n.pipeline, 0o600); err != nil {
		return fmt.Errorf("failed to write %s: %w", n.path, err)
	}
	return nil
}

// one clone per repository and revision, all under a directory that goes once the nodes are prepared
type gitCheckouts struct {
	dir   string
	paths map[string]string
}

func newGitCheckouts() (*gitCheckouts, error) {
	dir, err := os.MkdirTemp("", "yago-pipelines-")
	if err != nil {
		return nil, fmt.Errorf("failed to make a directory to clone pinned pipelines in: %w", err)
	}
	return &gitCheckouts{dir: dir, paths: map[string]string{}}, nil
}

func (c *gitCheckouts) remove() {
	if err := os.RemoveAll(c.dir); err != nil {
		logging.Warn("Couldn't remove the clones in %s, %v", c.dir, err)
	}
}

// what the node reads from each environment's configuration, checked out here as yago's clone cache goes by repository
// alone and would read every environment at whichever tag it cloned first
func (c *gitCheckouts) values(node pipeline.Node, desiredState *pipeline.DesiredStateInfo, configuration string, environments []string) (map[string]map[string]string, error) {
	if configuration != "" && len(environments) != 1 {
		return nil, fmt.Errorf("a configuration file is one environment's configuration, so give exactly one environment with it")
	}
	// a condition's path is read like a value, under its own path, and never exported
	paths := map[string]string{}
	maps.Copy(paths, node.Values)
	for _, conditionPath := range node.ConditionPaths() {
		paths[conditionPath] = conditionPath
	}

	values := map[string]map[string]string{}
	for _, environment := range environments {
		file := configuration
		var err error
		if file == "" {
			if file, _, err = c.pinnedFile(environment+"'s configuration", desiredState.Configuration(environment, node.RunsIn())); err != nil {
				return nil, err
			}
		}
		if values[environment], err = pipeline.ResolveValues(desiredState.File, file, environment, node.RunsIn(), paths); err != nil {
			return nil, err
		}
	}
	return values, nil
}

// the entry's template path starts at the clone's root, the same as at a pipelines repo workdir
func (c *gitCheckouts) entry(name, desiredState string, pin *pipeline.GitComponent) (pipeline.Node, string, error) {
	file, root, err := c.pinnedFile("node "+name+"'s pipelines component", pin)
	if err != nil {
		return pipeline.Node{}, "", err
	}
	doc, err := pipeline.LoadDocument(file, root)
	if err != nil {
		ref, _ := pin.Ref()
		return pipeline.Node{}, "", fmt.Errorf("node %s's pinned pipeline at %s: %w", name, ref, err)
	}
	node, ok := doc.Pipeline.Nodes[name]
	if !ok {
		return pipeline.Node{}, "", fmt.Errorf("node %s isn't in %s", name, pin)
	}
	if node.DesiredState != desiredState {
		return pipeline.Node{}, "", fmt.Errorf("node %s runs desired state %s, but %s gives it %s", name, desiredState, pin, node.DesiredState)
	}
	logging.Info("Node '%s' comes from %s", name, pin)
	return node, root, nil
}

// the file a pin names, and the root of the clone it's in
func (c *gitCheckouts) pinnedFile(what string, pin *pipeline.GitComponent) (file, root string, err error) {
	if pin == nil {
		return "", "", fmt.Errorf("%s names no repository", what)
	}
	ref, isTag := pin.Ref()
	if ref == "" {
		return "", "", fmt.Errorf("%s has neither a tag nor a branch", what)
	}
	if pin.Path == "" || pin.Path == "." {
		return "", "", fmt.Errorf("%s needs a path, the file to read in its repository", what)
	}
	// git clone --branch takes a branch over a tag of the same name, so the whole repository is cloned and the exact
	// tag or branch checked out
	exact := "refs/remotes/origin/" + ref
	if isTag {
		exact = "refs/tags/" + ref
	}
	if root, err = c.checkout(pin.URL, exact); err != nil {
		return "", "", fmt.Errorf("failed to read %s from %s at %s: %w", what, pin.URL, ref, err)
	}
	return filepath.Join(root, pin.Path), root, nil
}

func (c *gitCheckouts) checkout(url, revision string) (string, error) {
	key := url + "#" + revision
	if path, ok := c.paths[key]; ok {
		return path, nil
	}
	// a clone is named after its repository, so each revision needs a directory of its own
	dir, err := os.MkdirTemp(c.dir, "")
	if err != nil {
		return "", err
	}
	// forced, as yago's clone cache would hand back a clone an earlier prepare has removed
	repository, err := uRepo.CloneBranch(url, dir, "", true, nil)
	if err != nil {
		return "", err
	}
	if err := repository.CheckoutRef(revision); err != nil {
		return "", err
	}
	c.paths[key] = repository.GetPath()
	return repository.GetPath(), nil
}
