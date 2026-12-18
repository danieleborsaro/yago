package pipeline

import (
	"fmt"
	"maps"
	"path/filepath"
	"slices"
)

func (d *Document) unfoldIncludes(root string) error {
	if d.Pipeline.Nodes == nil {
		d.Pipeline.Nodes = map[string]Node{}
	}
	members := map[string][]string{}
	for _, name := range slices.Sorted(maps.Keys(d.Pipeline.Includes)) {
		if _, ok := d.Pipeline.Nodes[name]; ok {
			return fmt.Errorf("include %s has the same name as a node, so depends_on couldn't tell them apart", name)
		}
		unfolded, err := unfoldInclude(name, d.Pipeline.Includes[name], root)
		if err != nil {
			return err
		}
		for _, node := range slices.Sorted(maps.Keys(unfolded)) {
			unfoldedName := name + "_" + node
			if _, ok := d.Pipeline.Nodes[unfoldedName]; ok {
				return fmt.Errorf("include %s's %s becomes %s, which the pipeline already has", name, node, unfoldedName)
			}
			d.Pipeline.Nodes[unfoldedName] = unfolded[node]
			members[name] = append(members[name], unfoldedName)
		}
	}
	d.expandIncludeNames(members)
	d.Pipeline.Includes = nil
	return nil
}

// the nodes an include binds, keyed by their name in the included pipeline, with their dependencies renamed to match
func unfoldInclude(name string, include Include, root string) (map[string]Node, error) {
	included, err := readDocument(filepath.Join(root, include.Path))
	if err != nil {
		return nil, fmt.Errorf("include %s: %w", name, err)
	}
	if len(included.Pipeline.Includes) > 0 {
		return nil, fmt.Errorf("include %s's %s has includes of its own, an included pipeline can only have nodes", name, include.Path)
	}
	for _, node := range slices.Sorted(maps.Keys(included.Pipeline.Nodes)) {
		for _, dependency := range included.Pipeline.Nodes[node].DependsOn {
			if _, ok := included.Pipeline.Nodes[dependency]; !ok {
				return nil, fmt.Errorf("include %s: node %s depends on %s, which isn't a node in %s", name, node, dependency, include.Path)
			}
		}
	}
	if _, err := included.Layers(); err != nil {
		return nil, fmt.Errorf("include %s's %s: %w", name, include.Path, err)
	}
	for node := range include.DesiredStates {
		if _, ok := included.Pipeline.Nodes[node]; !ok {
			return nil, fmt.Errorf("include %s binds %s, which isn't a node in %s", name, node, include.Path)
		}
	}
	for node := range include.DependsOn {
		if _, ok := include.DesiredStates[node]; !ok {
			return nil, fmt.Errorf("include %s adds depends_on to %s, which it doesn't bind", name, node)
		}
	}

	// a node the include leaves out passes what it depends on to whatever depended on it
	var boundDependencies func(dependencies []string, seen map[string]bool) []string
	boundDependencies = func(dependencies []string, seen map[string]bool) []string {
		var resolved []string
		for _, dependency := range dependencies {
			if seen[dependency] {
				continue
			}
			seen[dependency] = true
			if _, ok := include.DesiredStates[dependency]; ok {
				resolved = append(resolved, name+"_"+dependency)
				continue
			}
			resolved = append(resolved, boundDependencies(included.Pipeline.Nodes[dependency].DependsOn, seen)...)
		}
		return resolved
	}

	unfolded := make(map[string]Node, len(include.DesiredStates))
	for node, desiredState := range include.DesiredStates {
		bound := included.Pipeline.Nodes[node]
		bound.DesiredState = desiredState
		bound.DependsOn = append(boundDependencies(bound.DependsOn, map[string]bool{}), include.DependsOn[node]...)
		bound.IncludedBy, bound.IncludedFrom = name, include.Path
		unfolded[node] = bound
	}
	return unfolded, nil
}

// a node waiting for an include by its name waits for every node the include brought in
func (d *Document) expandIncludeNames(members map[string][]string) {
	for name, node := range d.Pipeline.Nodes {
		var dependsOn []string
		for _, dependency := range node.DependsOn {
			expanded, isInclude := members[dependency]
			if !isInclude {
				expanded = []string{dependency}
			}
			for _, each := range expanded {
				if !slices.Contains(dependsOn, each) {
					dependsOn = append(dependsOn, each)
				}
			}
		}
		node.DependsOn = dependsOn
		d.Pipeline.Nodes[name] = node
	}
}
