package bitbucket

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/danieleborsaro/yago/pkg/pipeline"
)

const (
	// Bitbucket's own schema caps a concurrency group at 50 characters
	maxConcurrencyGroupLength = 50
	// each of a parallel group's steps counts towards it
	maxSteps = 100
)

var notGroupSafe = regexp.MustCompile(`[^a-z0-9]+`)

var errNothingToRun = errors.New("nothing to run, every step's if is false in each environment given")

func LoadTemplate(path string) ([]map[string]any, error) {
	data, err := os.ReadFile(filepath.Clean(path))
	if err != nil {
		return nil, fmt.Errorf("failed to read template %s: %w", path, err)
	}
	var items []any
	if err := yaml.Unmarshal(data, &items); err != nil {
		return nil, fmt.Errorf("template %s isn't a list of Bitbucket steps: %w", path, err)
	}
	if len(items) == 0 {
		return nil, fmt.Errorf("template %s has no steps", path)
	}

	steps := make([]map[string]any, 0, len(items))
	for i, item := range items {
		wrapped, ok := item.(map[string]any)
		step, isStep := wrapped["step"].(map[string]any)
		if !ok || !isStep || len(wrapped) != 1 {
			return nil, fmt.Errorf("template %s item %d isn't a step, a template is a list of steps and yago works out what runs side by side", path, i+1)
		}
		if _, ok := step["script"].([]any); !ok {
			return nil, fmt.Errorf("template %s step %d has no script", path, i+1)
		}
		steps = append(steps, step)
	}
	return steps, nil
}

func Render(name string, node pipeline.Node, templates [][]map[string]any, environments []string, values map[string]map[string]string) (map[string]any, error) {
	if len(templates) != len(node.Steps) {
		return nil, fmt.Errorf("node %s has %d steps but %d templates were given", name, len(node.Steps), len(templates))
	}
	var items []any
	var err error
	if node.DesiredState == "" {
		items = renderOnce(name, node, templates)
	} else if items, err = renderPerEnvironment(name, node, templates, environments, values); err != nil {
		return nil, err
	}

	if len(items) == 0 {
		return nil, fmt.Errorf("node %s: %w", name, errNothingToRun)
	}
	if first, ok := items[0].(map[string]any)["step"].(map[string]any); ok && first["trigger"] == "manual" {
		return nil, fmt.Errorf("node %s would start on a step that waits for someone, which Bitbucket can't do, so it needs a step that doesn't wait first", name)
	}
	if count := stepCount(items); count > maxSteps {
		return nil, fmt.Errorf("node %s would run %d steps, more than the %d Bitbucket allows in a pipeline", name, count, maxSteps)
	}
	// the custom pipeline takes the node's name, Bitbucket titles every run with its commit's message
	// so this is what shows which node a run is
	return map[string]any{"pipelines": map[string]any{"custom": map[string]any{name: items}}}, nil
}

func renderOnce(name string, node pipeline.Node, templates [][]map[string]any) []any {
	var items []any
	for _, template := range templates {
		for _, step := range template {
			items = append(items, map[string]any{"step": renderStep(step, name, "", node, nil)})
		}
	}
	return items
}

// an environment waiting for someone holds back everything after it, and that all goes after every step that
// doesn't wait, so no environment sits behind another one's approval
func renderPerEnvironment(name string, node pipeline.Node, templates [][]map[string]any, environments []string, values map[string]map[string]string) ([]any, error) {
	if len(environments) == 0 {
		return nil, fmt.Errorf("node %s has a desired state, so it needs at least one environment to run in", name)
	}
	if duplicate := firstDuplicate(environments); duplicate != "" {
		return nil, fmt.Errorf("environment %s is given twice", duplicate)
	}
	needed := slices.Concat(slices.Sorted(maps.Keys(node.Values)), node.ConditionPaths())
	for _, environment := range environments {
		for _, value := range needed {
			if _, ok := values[environment][value]; !ok {
				return nil, fmt.Errorf("node %s has no value %s for %s", name, value, environment)
			}
		}
	}
	for i, template := range templates {
		for j, step := range template {
			if _, ok := step["concurrency-group"]; ok {
				return nil, fmt.Errorf("node %s template %s step %d sets concurrency-group, yago sets that from the node's concurrency", name, node.Steps[i].Template, j+1)
			}
			// a step waiting for someone holds back the rest of its environment, which only an approval does
			if _, ok := step["trigger"]; ok {
				return nil, fmt.Errorf("node %s template %s step %d sets trigger, yago sets that from the step's approval", name, node.Steps[i].Template, j+1)
			}
		}
	}

	var items []any
	isHeld := map[string]bool{}
	held := map[string][]any{}
	for i, template := range templates {
		onlyIf, approval, err := node.Steps[i].Conditions()
		if err != nil {
			return nil, fmt.Errorf("node %s step %d: %w", name, i+1, err)
		}
		for j, step := range template {
			var automatic []map[string]any
			for _, environment := range environments {
				if onlyIf != nil && !onlyIf.Holds(values[environment]) {
					continue
				}
				rendered := renderStep(step, name, environment, node, values[environment])
				if j == 0 && approval != nil && approval.Holds(values[environment]) {
					rendered["trigger"] = "manual"
					isHeld[environment] = true
				}
				if isHeld[environment] {
					held[environment] = append(held[environment], map[string]any{"step": rendered})
					continue
				}
				automatic = append(automatic, rendered)
			}
			items = append(items, inGroups(automatic, max(node.StepConcurrency, 1))...)
		}
	}
	for _, environment := range environments {
		items = append(items, held[environment]...)
	}
	return items, nil
}

func renderStep(template map[string]any, name, environment string, node pipeline.Node, values map[string]string) map[string]any {
	// a shallow copy, so only ever set the step's own keys, anything nested is shared with every other copy
	step := maps.Clone(template)
	// Bitbucket fills no variables into any of these itself
	for _, key := range []string{"name", "deployment", "environment"} {
		if text, ok := step[key].(string); ok {
			expanded := os.Expand(text, func(variable string) string {
				switch variable {
				case pipeline.NodeVariable:
					return name
				case pipeline.EnvironmentVariable:
					return environment
				}
				return "$" + variable
			})
			step[key] = strings.Join(strings.Fields(expanded), " ")
		}
	}
	// Bitbucket runs after-script in a shell of its own, so what script exported is gone by then
	exportLine := exports(name, environment, node, values)
	for _, key := range []string{"script", "after-script"} {
		if commands, ok := step[key].([]any); ok {
			step[key] = append([]any{exportLine}, commands...)
		}
	}
	if node.DesiredState != "" {
		step["concurrency-group"] = concurrencyGroup(node.DesiredState, environment, node.Concurrency == pipeline.ConcurrencyPerDesiredState)
	}
	return step
}

func exports(name, environment string, node pipeline.Node, values map[string]string) string {
	exported := map[string]string{pipeline.NodeVariable: name}
	if node.DesiredState != "" {
		exported[pipeline.EnvironmentVariable] = environment
		exported[pipeline.DesiredStateVariable] = node.DesiredState
	}
	for key, value := range node.Inputs {
		exported[key] = pipeline.InputString(value)
	}
	for key := range node.Values {
		exported[key] = values[key]
	}
	if account, ok := values[pipeline.AccountIDVariable]; ok {
		exported[pipeline.AccountIDVariable] = account
	}

	pairs := make([]string, 0, len(exported))
	for _, key := range slices.Sorted(maps.Keys(exported)) {
		pairs = append(pairs, key+"="+shellQuote(exported[key]))
	}
	return "export " + strings.Join(pairs, " ")
}

func shellQuote(value string) string {
	return "'" + strings.ReplaceAll(value, "'", `'\''`) + "'"
}

// one run at a time per group, Bitbucket queues the rest first in first out
func concurrencyGroup(desiredState, environment string, isPerDesiredState bool) string {
	name := filepath.ToSlash(filepath.Dir(desiredState))
	// a desired state at the repository's root has no directory to be named after
	if name == "." {
		name = strings.TrimSuffix(filepath.Base(desiredState), filepath.Ext(desiredState))
	}
	if !isPerDesiredState {
		name += "/" + environment
	}
	name = strings.Trim(notGroupSafe.ReplaceAllString(strings.ToLower(name), "-"), "-")
	if len(name) <= maxConcurrencyGroupLength {
		return name
	}
	// a cut name keeps a hash of the whole one, so two long names with the same start don't share a lock
	sum := sha256.Sum256([]byte(name))
	return strings.TrimRight(name[:maxConcurrencyGroupLength-9], "-") + "-" + hex.EncodeToString(sum[:4])
}

func inGroups(steps []map[string]any, size int) []any {
	items := make([]any, 0, len(steps))
	for group := range slices.Chunk(steps, size) {
		if len(group) == 1 {
			items = append(items, map[string]any{"step": group[0]})
			continue
		}
		parallel := make([]any, 0, len(group))
		for _, step := range group {
			parallel = append(parallel, map[string]any{"step": step})
		}
		items = append(items, map[string]any{"parallel": parallel})
	}
	return items
}

func stepCount(items []any) int {
	count := 0
	for _, item := range items {
		if parallel, ok := item.(map[string]any)["parallel"].([]any); ok {
			count += len(parallel)
			continue
		}
		count++
	}
	return count
}

func firstDuplicate(values []string) string {
	seen := map[string]bool{}
	for _, value := range values {
		if seen[value] {
			return value
		}
		seen[value] = true
	}
	return ""
}
