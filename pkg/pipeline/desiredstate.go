package pipeline

import (
	"cmp"
	"fmt"
	"maps"
	"slices"

	"github.com/danieleborsaro/yago/internal/core"
	"github.com/danieleborsaro/yago/internal/parser"
	"github.com/danieleborsaro/yago/pkg/wrapper"
)

const (
	// where a node runs when it names nothing else, the root yago tf deploys, with the configuration yago tf and yago sm read
	DefaultComponent = "terraform"
	accountIDPath    = "project_properties_eco.aws_account_id"
)

type GitComponent struct {
	URL    string
	Tag    string
	Branch string
	Path   string
}

func (c *GitComponent) Ref() (ref string, isTag bool) {
	return cmp.Or(c.Tag, c.Branch), c.Tag != ""
}

func (c *GitComponent) String() string {
	ref, _ := c.Ref()
	return c.Path + " at " + ref
}

type DesiredStateInfo struct {
	File string
	// the root yago tf deploys, nil when the desired state has none
	Terraform *GitComponent
	// the pipeline file the node's entry and template come from, nil when the desired state pins none
	Pipelines *GitComponent

	content       map[string]any
	meta          map[string]any
	schemaVersion string
}

// an environment counts when yago would find its configuration for the root, or for another repository the desired
// state pins, in whichever layout its schema keeps it, so a misspelt name doesn't count
func (d *DesiredStateInfo) HasEnvironment(environment string) bool {
	return slices.ContainsFunc(d.configurationNames(environment), func(name string) bool {
		_, err := wrapper.UsableConfigRepoLocators(name, environment, d.content, d.meta, d.schemaVersion)
		return err == nil && (name == DefaultComponent || d.Component(name) != nil)
	})
}

// Configuration is the one the environment keeps under the component's name, nil when it names no repository
func (d *DesiredStateInfo) Configuration(environment, component string) *GitComponent {
	locators, err := wrapper.UsableConfigRepoLocators(component, environment, d.content, d.meta, d.schemaVersion)
	if err != nil {
		return nil
	}
	return gitComponent(d.content, locators)
}

// Component is the repository the desired state pins under name, in the 2.0.0 or the 1.0.0 layout, nil when it pins none
func (d *DesiredStateInfo) Component(name string) *GitComponent {
	if name == DefaultComponent {
		return d.Terraform
	}
	return gitComponent(d.content, []string{"desiredstate.components." + name + ".git", "desiredstate.content.components.sourcecode." + name})
}

// the 1.0.0 layout keeps an environment's configurations one level down
func (d *DesiredStateInfo) configurationNames(environment string) []string {
	settings, _ := d.configurations()[environment].(map[string]any)
	if legacy, ok := settings["configurations"].(map[string]any); ok {
		settings = legacy
	}
	return slices.Collect(maps.Keys(settings))
}

func ReadDesiredState(path string) (*DesiredStateInfo, error) {
	return loadDesiredState(core.NewGitOpsDocument(), path)
}

func loadDesiredState(doc *core.GitOpsDocument, path string) (*DesiredStateInfo, error) {
	if err := doc.LoadGitOpsFile(path, true, nil); err != nil {
		return nil, fmt.Errorf("failed to load desired state %s: %w", path, err)
	}
	content := map[string]any{}
	if doc.GetContent() != nil && doc.GetContent().Data != nil {
		content = doc.GetContent().Data
	}
	meta := map[string]any{}
	if doc.GetMeta() != nil && doc.GetMeta().Data != nil {
		meta = doc.GetMeta().Data
	}

	info := &DesiredStateInfo{File: path, content: content, meta: meta, schemaVersion: doc.GetSchemaVersion()}
	info.Terraform = gitComponent(content, append(schemaLocator(meta, doc.GetSchemaVersion(), "terraformSourceCodeRepo"),
		wrapper.TerraformSourceCodeRepoFallback, wrapper.TerraformYagoRepoFallback))
	// yago cci reads its pipelines from the same component, hence the concourse key
	info.Pipelines = gitComponent(content, schemaLocator(meta, doc.GetSchemaVersion(), "concoursePipelinesRepo"))
	return info, nil
}

func schemaLocator(meta map[string]any, schemaVersion, key string) []string {
	locator, err := wrapper.DiscoverPropertyPath(meta, schemaVersion, true, key)
	if err != nil || locator == "" {
		return nil
	}
	return []string{locator}
}

func gitComponent(content map[string]any, locators []string) *GitComponent {
	handler := parser.NewYAMLHandler("")
	for _, locator := range locators {
		component, err := handler.GetValue(content, locator)
		git, ok := component.(map[string]any)
		if err != nil || !ok || InputString(git["url"]) == "" {
			continue
		}
		return &GitComponent{
			URL:    InputString(git["url"]),
			Tag:    InputString(git["tag"]),
			Branch: InputString(git["branch"]),
			Path:   InputString(git["path"]),
		}
	}
	return nil
}

// the environment's account comes back with the values whether the node asks for it or not
func ResolveValues(desiredState, configuration, environment, component string, paths map[string]string) (map[string]string, error) {
	response, err := wrapper.NewBaseService(".", false).Assemble(wrapper.AssembleRequest{
		DesiredStateFile: desiredState,
		ConfigFile:       configuration,
		Environment:      environment,
		Wrapper:          component,
	})
	if err != nil {
		return nil, fmt.Errorf("failed to assemble %s's configuration for %s: %w", desiredState, environment, err)
	}
	content, _ := wrapper.NormalizeMapForJSON(response.AssembledConfigurationContent).(map[string]any)

	handler := parser.NewYAMLHandler("")
	values := map[string]string{}
	// a configuration that names no account is fine, not every desired state is in AWS
	if account, err := handler.GetValue(content, accountIDPath); err == nil && account != nil {
		values[AccountIDVariable] = InputString(account)
	}
	for _, name := range slices.Sorted(maps.Keys(paths)) {
		value, err := handler.GetValue(content, paths[name])
		if err != nil {
			return nil, fmt.Errorf("%s for %s: %w", name, environment, err)
		}
		switch value.(type) {
		case map[string]any, []any, nil:
			return nil, fmt.Errorf("%s for %s: %s isn't a single value", name, environment, paths[name])
		}
		values[name] = InputString(value)
	}
	return values, nil
}
