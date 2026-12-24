package pipeline

import (
	"bytes"
	"cmp"
	"encoding/json"
	"fmt"
	"maps"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/xeipuuv/gojsonschema"

	"github.com/danieleborsaro/yago/internal/parser"
	"github.com/danieleborsaro/yago/internal/schema"
	"github.com/danieleborsaro/yago/pkg/wrapper"
)

const (
	ConcurrencyPerDesiredState = "per_desiredstate"

	NodeVariable                = "NODE"
	EnvironmentVariable         = "ENVIRONMENT"
	DesiredStateVariable        = "DESIREDSTATE"
	DesiredStatesCommitVariable = "DESIREDSTATES_COMMIT"
	AccountIDVariable           = "AWS_ACCOUNT_ID"
)

// yago sets these on every step itself, so a node can't set them as inputs or values
var reservedInputs = []string{NodeVariable, EnvironmentVariable, DesiredStateVariable, DesiredStatesCommitVariable, AccountIDVariable}

// a number keeps every digit, so an account id doesn't turn into 1.23456789012e+11
func InputString(value any) string {
	switch v := value.(type) {
	case nil:
		return ""
	case string:
		return v
	case json.Number:
		return v.String()
	case float64:
		return strconv.FormatFloat(v, 'f', -1, 64)
	default:
		return fmt.Sprint(v)
	}
}

type Document struct {
	Schema    string   `json:"schema"`
	Namespace string   `json:"namespace"`
	Kind      string   `json:"kind"`
	Pipeline  Pipeline `json:"pipeline"`
}

type Pipeline struct {
	Nodes    map[string]Node    `json:"nodes"`
	Includes map[string]Include `json:"includes"`
}

type Include struct {
	Path          string              `json:"path"`
	DesiredStates map[string]string   `json:"desiredstates"`
	DependsOn     map[string][]string `json:"depends_on"`
}

type Node struct {
	Steps                 []Step            `json:"steps"`
	DesiredState          string            `json:"desiredstate"`
	DependsOn             []string          `json:"depends_on"`
	Inputs                map[string]any    `json:"inputs"`
	Values                map[string]string `json:"values"`
	Concurrency           string            `json:"concurrency"`
	StepConcurrency       int               `json:"step_concurrency"`
	WaitForReturnedStatus *bool             `json:"wait_for_returned_status"`
	WaitForApproval       *bool             `json:"wait_for_approval"`
	SoftFail              bool              `json:"soft_fail"`
	// the include that brought the node in and the file it read the node from, empty for a pipeline's own nodes
	IncludedBy   string `json:"-"`
	IncludedFrom string `json:"-"`
}

type Step struct {
	Template string `json:"template"`
	If       string `json:"if"`
	Approval string `json:"approval"`
}

func (n *Node) WaitsForReturnedStatus() bool {
	return n.WaitForReturnedStatus == nil || *n.WaitForReturnedStatus
}

func (n *Node) WaitsForApproval() bool {
	return n.WaitForApproval == nil || *n.WaitForApproval
}

// an include's path starts at root, the pipelines repository, the same as a template's does
func LoadDocument(path, root string) (*Document, error) {
	doc, err := readDocument(path)
	if err != nil {
		return nil, err
	}
	return doc, doc.resolve(path, root)
}

// LoadPinned loads the pipeline file a desired state pins. One whose nodes name no desired state is a baseline any
// project can pin, so its nodes all take the desired state that pins it
func LoadPinned(path, root, desiredState string) (doc *Document, isBaseline bool, err error) {
	if doc, err = readDocument(path); err != nil {
		return nil, false, err
	}
	isBaseline = len(doc.Pipeline.Includes) == 0
	for _, node := range doc.Pipeline.Nodes {
		isBaseline = isBaseline && node.DesiredState == ""
	}
	if isBaseline {
		for name, node := range doc.Pipeline.Nodes {
			node.DesiredState = desiredState
			doc.Pipeline.Nodes[name] = node
		}
	}
	return doc, isBaseline, doc.resolve(path, root)
}

func (d *Document) resolve(path, root string) error {
	if err := d.unfoldIncludes(root); err != nil {
		return fmt.Errorf("pipeline %s: %w", path, err)
	}
	if err := d.Validate(); err != nil {
		return fmt.Errorf("pipeline %s: %w", path, err)
	}
	return nil
}

// KeptDependencies are what a node depends on among the nodes kept. One that's left out passes what it depends on to
// whatever depended on it
func (d *Document) KeptDependencies(node string, isKept func(string) bool) []string {
	var kept []string
	seen := map[string]bool{}
	var follow func(node string)
	follow = func(node string) {
		for _, dependency := range d.Pipeline.Nodes[node].DependsOn {
			if seen[dependency] {
				continue
			}
			seen[dependency] = true
			if isKept(dependency) {
				kept = append(kept, dependency)
				continue
			}
			follow(dependency)
		}
	}
	follow(node)
	return kept
}

// checked against the schema only, an included pipeline's nodes have no desired state until they're bound
func readDocument(path string) (*Document, error) {
	absolute, err := filepath.Abs(path)
	if err != nil {
		return nil, err
	}
	content, err := parser.NewYAMLHandler(filepath.Dir(absolute)).LoadFile(absolute, nil)
	if err != nil {
		return nil, fmt.Errorf("failed to load pipeline %s: %w", path, err)
	}
	if err := validateAgainstSchema(content); err != nil {
		return nil, fmt.Errorf("pipeline %s: %w", path, err)
	}

	data, err := json.Marshal(wrapper.NormalizeMapForJSON(content))
	if err != nil {
		return nil, fmt.Errorf("failed to read pipeline %s: %w", path, err)
	}
	var doc Document
	decoder := json.NewDecoder(bytes.NewReader(data))
	// a number stays the text it was written as, as a float64 loses digits past 2^53
	decoder.UseNumber()
	if err := decoder.Decode(&doc); err != nil {
		return nil, fmt.Errorf("failed to read pipeline %s: %w", path, err)
	}
	return &doc, nil
}

func validateAgainstSchema(content map[string]any) error {
	version, _ := content["schema"].(string)
	if version == "" {
		return fmt.Errorf("has no schema version, it needs one like schema: 1.0.0")
	}
	namespace := cmp.Or(schema.GetNamespaceOverride(), wrapper.NamespaceFromMeta(content))

	manager, err := schema.GetOrCreateSchemaManagerAuto()
	if err != nil {
		return fmt.Errorf("couldn't be checked: %w", err)
	}
	definition, err := manager.GetSchemaContent(namespace, schema.SchemaVersion(version), schema.SchemaTypePipeline)
	if err != nil {
		return fmt.Errorf("has no pipeline schema for namespace %s version %s: %w", namespace, version, err)
	}

	result, err := gojsonschema.Validate(gojsonschema.NewGoLoader(definition), gojsonschema.NewGoLoader(wrapper.NormalizeMapForJSON(content)))
	if err != nil {
		return fmt.Errorf("couldn't be checked: %w", err)
	}
	if result.Valid() {
		return nil
	}
	problems := make([]string, 0, len(result.Errors()))
	for _, problem := range result.Errors() {
		problems = append(problems, problem.String())
	}
	slices.Sort(problems)
	return fmt.Errorf("doesn't match the pipeline schema, %s", strings.Join(problems, ", "))
}

func (d *Document) Validate() error {
	for _, name := range slices.Sorted(maps.Keys(d.Pipeline.Nodes)) {
		node := d.Pipeline.Nodes[name]
		for i, step := range node.Steps {
			if _, _, err := step.Conditions(); err != nil {
				return fmt.Errorf("node %s step %d: %w", name, i+1, err)
			}
		}
		conditionPaths := node.ConditionPaths()
		if node.DesiredState == "" && (len(node.Values) > 0 || len(conditionPaths) > 0 || node.Concurrency != "" || node.StepConcurrency > 0) {
			return fmt.Errorf("node %s has no desiredstate, so it runs once and values, conditions, concurrency and step_concurrency don't apply to it", name)
		}
		// a condition's value sits next to the node's values, so the two can't share a name
		for _, path := range conditionPaths {
			if _, ok := node.Values[path]; ok || slices.Contains(reservedInputs, path) {
				return fmt.Errorf("node %s reads %s in a condition, a name a value or yago already uses", name, path)
			}
		}
		if node.DesiredState != "" && !filepath.IsLocal(node.DesiredState) {
			return fmt.Errorf("node %s's desiredstate %s has to be a path inside the desired states repository, its runs read it from there", name, node.DesiredState)
		}
		for _, input := range reservedInputs {
			if _, ok := node.Inputs[input]; ok {
				return fmt.Errorf("node %s sets the input %s, which yago sets itself", name, input)
			}
			if _, ok := node.Values[input]; ok {
				return fmt.Errorf("node %s sets the value %s, which yago sets itself", name, input)
			}
		}
		for value := range node.Values {
			if _, ok := node.Inputs[value]; ok {
				return fmt.Errorf("node %s sets %s as both an input and a value", name, value)
			}
		}
		for _, dependency := range node.DependsOn {
			if dependency == name {
				return fmt.Errorf("node %s depends on itself", name)
			}
			if _, ok := d.Pipeline.Nodes[dependency]; !ok {
				return fmt.Errorf("node %s depends on %s, which isn't a node in this pipeline", name, dependency)
			}
		}
	}
	_, err := d.Layers()
	return err
}

func (d *Document) Layers() ([][]string, error) {
	waitingOn := make(map[string]int, len(d.Pipeline.Nodes))
	dependents := map[string][]string{}
	var ready []string
	for name, node := range d.Pipeline.Nodes {
		waitingOn[name] = len(node.DependsOn)
		if len(node.DependsOn) == 0 {
			ready = append(ready, name)
		}
		for _, dependency := range node.DependsOn {
			dependents[dependency] = append(dependents[dependency], name)
		}
	}

	var layers [][]string
	placed := 0
	for len(ready) > 0 {
		slices.Sort(ready)
		layers = append(layers, ready)
		placed += len(ready)
		var next []string
		for _, name := range ready {
			for _, dependent := range dependents[name] {
				waitingOn[dependent]--
				if waitingOn[dependent] == 0 {
					next = append(next, dependent)
				}
			}
		}
		ready = next
	}

	if placed < len(waitingOn) {
		var stuck []string
		for name, count := range waitingOn {
			if count > 0 {
				stuck = append(stuck, name)
			}
		}
		slices.Sort(stuck)
		return nil, fmt.Errorf("there's a dependency loop, these nodes could never start, %s", strings.Join(stuck, ", "))
	}
	return layers, nil
}
