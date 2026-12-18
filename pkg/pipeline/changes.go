package pipeline

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"

	"github.com/danieleborsaro/yago/internal/core"
	"github.com/danieleborsaro/yago/internal/parser"
	"github.com/danieleborsaro/yago/internal/utils/logging"
)

const (
	ReasonNew            = "it's new, or couldn't be read before"
	ReasonConfiguration  = "its configuration changed"
	ReasonShared         = "something its environments share changed"
	ReasonPipeline       = "its pipeline changed"
	ReasonNoEnvironments = "it has no environment yago can find a configuration for"
	ReasonBrokenBefore   = "it couldn't be read before this commit either"
)

// where the 2.0.0 and 1.0.0 schemas keep a desired state's environments
var environmentPaths = []string{"desiredstate.configuration", "desiredstate.content.environments"}

var desiredStateKey = regexp.MustCompile(`(?m)^["']?desiredstate["']?\s*:`)

type Change struct {
	DesiredState string
	// empty when it's about the whole desired state
	Environment string
	Reason      string
	// the desired state on each side of the commit, After is nil when there's nothing in it to deploy
	Before, After *DesiredStateInfo
	// why it can't be deployed any more, though it's still there
	Err error
}

func (c Change) String() string {
	if c.Environment == "" {
		return c.DesiredState
	}
	return c.DesiredState + " for " + c.Environment
}

// Changes compares a desired states repository checked out at two commits, and gives the environments that moved and
// the desired states and environments that are gone. What's still there but broken is a change with an error, as taking
// a typo for a deletion would let whatever depends on it go ahead
func Changes(before, after string) (changes []Change, gone []string, err error) {
	var was, is *desiredStates
	// every desired state logs a few lines as it loads, which would bury the ones that moved
	logging.Quietly(func() {
		if was, err = readDesiredStates(before); err == nil {
			is, err = readDesiredStates(after)
		}
	})
	if err != nil {
		return nil, nil, err
	}

	paths := slices.Collect(maps.Keys(was.loaded))
	paths = slices.AppendSeq(paths, maps.Keys(is.loaded))
	paths = slices.AppendSeq(paths, maps.Keys(is.rejected))
	slices.Sort(paths)
	for _, path := range slices.Compact(paths) {
		previous, current := was.loaded[path], is.loaded[path]
		if current != nil {
			moved, left := current.changesSince(previous, path)
			changes, gone = append(changes, moved...), append(gone, left...)
			continue
		}
		rejected, isThere := is.rejected[path]
		switch {
		case previous != nil && (!isThere || is.consumed[path] && !was.consumed[path]):
			// deleted, or turned into a part of another one
			gone = append(gone, path)
		case previous != nil:
			changes = append(changes, Change{DesiredState: path, Err: rejected.err})
		case !rejected.isMeantToBe || is.consumed[path] || was.consumed[path]:
			// somebody else's YAML, or what a desired state is or was made of
		case bytes.Equal(rejected.content, was.rejected[path].content):
			changes = append(changes, Change{DesiredState: path, Reason: ReasonBrokenBefore, Err: rejected.err})
		default:
			changes = append(changes, Change{DesiredState: path, Err: rejected.err})
		}
	}
	return changes, gone, nil
}

func (d *DesiredStateInfo) changesSince(previous *DesiredStateInfo, path string) (changes []Change, gone []string) {
	if previous == nil {
		previous = &DesiredStateInfo{}
	}
	environments := d.environments()
	if len(environments) == 0 && !reflect.DeepEqual(d.content, previous.content) {
		change := Change{DesiredState: path, Reason: ReasonNoEnvironments}
		if len(previous.environments()) > 0 {
			change.Err = errors.New("yago can't find a configuration for any of its environments any more")
		}
		return []Change{change}, nil
	}
	for _, environment := range environments {
		if reason := d.changedSince(previous, environment); reason != "" {
			changes = append(changes, Change{DesiredState: path, Environment: environment, Reason: reason, Before: previous, After: d})
		}
	}
	for _, environment := range previous.environments() {
		if d.HasEnvironment(environment) {
			continue
		}
		if _, isThere := d.configurations()[environment]; isThere {
			changes = append(changes, Change{DesiredState: path, Environment: environment, Before: previous, After: d, Err: errors.New("yago can't find its configuration any more")})
			continue
		}
		gone = append(gone, path+" in "+environment)
	}
	return changes, gone
}

type desiredStates struct {
	loaded map[string]*DesiredStateInfo
	// the YAML files yago's loader doesn't take for a desired state
	rejected map[string]rejection
	// the parts and includes the loaded ones are made of, which aren't expected to load on their own
	consumed map[string]bool
}

type rejection struct {
	content     []byte
	err         error
	isMeantToBe bool
}

// every YAML file goes through yago's own loader, which says what's a desired state and brings in its parts and
// includes, so whichever file a commit touched shows in the desired states made of it
func readDesiredStates(root string) (*desiredStates, error) {
	states := &desiredStates{loaded: map[string]*DesiredStateInfo{}, rejected: map[string]rejection{}, consumed: map[string]bool{}}
	err := filepath.WalkDir(root, func(file string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() && entry.Name() == ".git" {
			return filepath.SkipDir
		}
		if extension := filepath.Ext(file); !entry.Type().IsRegular() || extension != ".yaml" && extension != ".yml" {
			return nil
		}
		path, err := filepath.Rel(root, file)
		if err != nil {
			return err
		}
		content, err := os.ReadFile(file) //nolint:gosec // only ever files under root
		if err != nil {
			return err
		}

		// given the root, so an include is read from this checkout and not from wherever yago runs
		doc := core.NewGitOpsDocumentWithPath(root)
		info, err := loadDesiredState(doc, file)
		if err == nil && doc.IsDesiredState() {
			states.loaded[path] = info
			states.consume(root, file, doc)
			return nil
		}
		if err == nil {
			err = errors.New("yago doesn't read it as a desired state")
		}
		states.rejected[path] = rejection{content: content, err: err, isMeantToBe: doc.IsDesiredState() || desiredStateKey.Match(content)}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("failed to read the desired states in %s: %w", root, err)
	}
	return states, nil
}

// the document has just loaded, so none of its files can fail to load here
func (s *desiredStates) consume(root, file string, doc *core.GitOpsDocument) {
	handler := parser.NewYAMLHandler(doc.GetWorkdir())
	handler.SetInterpolation(false)
	_, _ = handler.LoadFile(file, nil)
	var files []string
	parts, _ := doc.GetAllPartFiles(doc.GetPropertyPartsToLoad())
	for _, part := range parts {
		for _, path := range part {
			files = append(files, filepath.Join(doc.GetWorkdir(), path))
			_, _ = handler.LoadFile(files[len(files)-1], nil)
		}
	}
	for _, file := range append(files, handler.IncludedFiles()...) {
		if path, err := filepath.Rel(root, file); err == nil {
			s.consumed[path] = true
		}
	}
}

func (d *DesiredStateInfo) changedSince(previous *DesiredStateInfo, environment string) string {
	switch {
	case !previous.HasEnvironment(environment):
		return ReasonNew
	case !reflect.DeepEqual(d.configurations()[environment], previous.configurations()[environment]):
		return ReasonConfiguration
	case !reflect.DeepEqual(d.shared(), previous.shared()):
		return ReasonShared
	case !reflect.DeepEqual(d.Pipelines, previous.Pipelines):
		return ReasonPipeline
	}
	return ""
}

func (d *DesiredStateInfo) environments() []string {
	names := slices.Sorted(maps.Keys(d.configurations()))
	return slices.DeleteFunc(names, func(name string) bool { return !d.HasEnvironment(name) })
}

func (d *DesiredStateInfo) configurations() map[string]any {
	handler := parser.NewYAMLHandler("")
	for _, path := range environmentPaths {
		value, err := handler.GetValue(d.content, path)
		if configurations, ok := value.(map[string]any); ok && err == nil {
			return configurations
		}
	}
	return nil
}

// what every environment has in common, apart from the pipeline, which is compared on its own, and meta, which deploys
// nothing
func (d *DesiredStateInfo) shared() map[string]any {
	shared := without(d.content, "desiredstate.meta")
	for _, path := range slices.Concat(environmentPaths, schemaLocator(d.meta, d.schemaVersion, "concoursePipelinesRepo")) {
		shared = without(shared, path)
	}
	return shared
}

// a copy without what's at path, or anything that leaves empty
func without(content map[string]any, path string) map[string]any {
	key, rest, isDeeper := strings.Cut(path, ".")
	content = maps.Clone(content)
	if !isDeeper {
		delete(content, key)
		return content
	}
	nested, ok := content[key].(map[string]any)
	if !ok {
		return content
	}
	if nested = without(nested, rest); len(nested) == 0 {
		delete(content, key)
		return content
	}
	content[key] = nested
	return content
}
