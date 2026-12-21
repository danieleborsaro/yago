package pipeline

import (
	"reflect"
	"strings"
	"testing"
)

const (
	pipelinesPin   = "    pipelines:\n      git:\n        url: git@bitbucket.org:example/pipelines.git\n        branch: ''\n        tag: !!str 2026-12-01.1\n        path: pipelines/terraform.yaml\n"
	terraformPin   = "      git:\n        url: git@bitbucket.org:example/terraform-app.git\n        branch: ''\n        tag: !!str 2026-12-01.1\n        path: .\n"
	includesItsPin = "      git: !include shared/root.yaml\n"
)

func pinnedFixture(path, tag string, environments ...string) string {
	fixture := desiredStateFixture(path, "git@bitbucket.org:example/terraform-app.git", tag, environments...)
	return strings.Replace(fixture, "  configuration:\n", pipelinesPin+"  configuration:\n", 1)
}

// moves one environment's configuration to another file, the way a pin bump would
func withConfiguration(fixture, environment, path string) string {
	before, after, _ := strings.Cut(fixture, "    "+environment+":\n")
	start := strings.Index(after, "          path: ")
	end := start + strings.Index(after[start:], "\n")
	return before + "    " + environment + ":\n" + after[:start] + "          path: " + path + after[end:]
}

// what the includes above bring in
func includedPin(tag string) string {
	return "url: git@bitbucket.org:example/terraform-app.git\nbranch: ''\ntag: !!str " + tag + "\npath: .\n"
}

// the environments that moved, without the desired states themselves
func moved(changes []Change) []Change {
	var found []Change
	for _, change := range changes {
		if change.Err == nil {
			found = append(found, Change{DesiredState: change.DesiredState, Environment: change.Environment, Reason: change.Reason})
		}
	}
	return found
}

func TestChanges_FindTheEnvironmentsACommitMoved_BehavioralBDD(t *testing.T) {
	contract := BehavioralContract{
		Behavior:        "Two checkouts of a desired states repository give the environments that differ between them, and why",
		CurrentImpl:     "Changes loads every desired state on both sides the way yago tf does, parts and includes and all, and compares an environment's own configuration first, then what the environments share, then the pipeline pin",
		ExpectedOutcome: "Only the environments a commit really moved, whichever file moved them, with nothing for a comment or a change to meta, and what's gone reported apart",
		Rationale:       "A change in prod shouldn't run dev, and nobody should have to say what to run, whichever CI system asks",
	}
	t.Logf("BEHAVIORAL CONTRACT: %s", contract.Behavior)

	app := "example/app/deploy/desiredstate.yaml"
	bot := "example/bot/deploy/desiredstate.yaml"
	base := pinnedFixture(app, "2026-12-01.1", "dev", "prod")
	withPart := strings.Replace(base, "self: "+app+"\n", "self: "+app+"\n      shared: shared/part.yaml\n", 1)
	part := "desiredstate:\n  components:\n    terraform:\n"
	image := "example/image/build/desiredstate.yaml"
	imagePinned := func(tag string) string {
		return strings.ReplaceAll(pinnedFixture(image, tag, "billing"), " terraform:\n", " docker:\n")
	}
	bothShared := []Change{
		{DesiredState: app, Environment: "dev", Reason: ReasonShared},
		{DesiredState: app, Environment: "prod", Reason: ReasonShared},
	}

	for _, tc := range []struct {
		name          string
		before, after map[string]string
		want          []Change
		wantGone      []string
	}{
		{
			name:   "only prod's configuration moved",
			before: map[string]string{app: base},
			after:  map[string]string{app: withConfiguration(base, "prod", "example/app/prod.yaml")},
			want:   []Change{{DesiredState: app, Environment: "prod", Reason: ReasonConfiguration}},
		},
		{
			name:   "both environments' configuration moved",
			before: map[string]string{app: base},
			after:  map[string]string{app: withConfiguration(withConfiguration(base, "prod", "example/app/prod.yaml"), "dev", "example/app/dev.yaml")},
			want: []Change{
				{DesiredState: app, Environment: "dev", Reason: ReasonConfiguration},
				{DesiredState: app, Environment: "prod", Reason: ReasonConfiguration},
			},
		},
		{
			name:   "the root both environments share moved",
			before: map[string]string{app: base},
			after:  map[string]string{app: pinnedFixture(app, "2026-12-02.1", "dev", "prod")},
			want:   bothShared,
		},
		{
			name:   "an image's repository moved, with only a docker configuration",
			before: map[string]string{image: imagePinned("2026-12-01.1")},
			after:  map[string]string{image: imagePinned("2026-12-02.1")},
			want:   []Change{{DesiredState: image, Environment: "billing", Reason: ReasonShared}},
		},
		{
			name:   "a part moved",
			before: map[string]string{app: withPart, "shared/part.yaml": part + terraformPin},
			after:  map[string]string{app: withPart, "shared/part.yaml": part + strings.Replace(terraformPin, "2026-12-01.1", "2026-12-02.1", 1)},
			want:   bothShared,
		},
		{
			name:   "a file a part includes moved",
			before: map[string]string{app: withPart, "shared/part.yaml": part + includesItsPin, "shared/root.yaml": includedPin("2026-12-01.1")},
			after:  map[string]string{app: withPart, "shared/part.yaml": part + includesItsPin, "shared/root.yaml": includedPin("2026-12-02.1")},
			want:   bothShared,
		},
		{
			name:   "a whole part that's another file's moved",
			before: map[string]string{app: withPart, "shared/part.yaml": "!include shared/fragment.yaml\n", "shared/fragment.yaml": part + terraformPin},
			after:  map[string]string{app: withPart, "shared/part.yaml": "!include shared/fragment.yaml\n", "shared/fragment.yaml": part + strings.Replace(terraformPin, "2026-12-01.1", "2026-12-02.1", 1)},
			want:   bothShared,
		},
		{
			name:   "a repository that keeps them in a folder",
			before: map[string]string{"gitops/" + app: withPart, "gitops/shared/part.yaml": "!include shared/fragment.yaml\n", "gitops/shared/fragment.yaml": part + terraformPin},
			after:  map[string]string{"gitops/" + app: withPart, "gitops/shared/part.yaml": "!include shared/fragment.yaml\n", "gitops/shared/fragment.yaml": part + strings.Replace(terraformPin, "2026-12-01.1", "2026-12-02.1", 1)},
			want: []Change{
				{DesiredState: "gitops/" + app, Environment: "dev", Reason: ReasonShared},
				{DesiredState: "gitops/" + app, Environment: "prod", Reason: ReasonShared},
			},
		},
		{
			name:     "a desired state that's a part of another now",
			before:   map[string]string{app: base, bot: pinnedFixture(bot, "2026-12-01.1", "dev")},
			after:    map[string]string{app: part + strings.Replace(terraformPin, "2026-12-01.1", "2026-12-02.1", 1), bot: strings.Replace(pinnedFixture(bot, "2026-12-01.1", "dev"), "self: "+bot+"\n", "self: "+bot+"\n      shared: "+app+"\n", 1)},
			want:     []Change{{DesiredState: bot, Environment: "dev", Reason: ReasonShared}},
			wantGone: []string{app},
		},
		{
			name:   "a file it includes itself moved",
			before: map[string]string{app: strings.Replace(base, terraformPin, includesItsPin, 1), "shared/root.yaml": includedPin("2026-12-01.1")},
			after:  map[string]string{app: strings.Replace(base, terraformPin, includesItsPin, 1), "shared/root.yaml": includedPin("2026-12-02.1")},
			want:   bothShared,
		},
		{
			name:   "a kind in lowercase",
			before: map[string]string{app: strings.Replace(base, "kind: DesiredState", "kind: desiredstate", 1)},
			after:  map[string]string{app: strings.Replace(pinnedFixture(app, "2026-12-02.1", "dev", "prod"), "kind: DesiredState", "kind: desiredstate", 1)},
			want:   bothShared,
		},
		{
			name:   "no kind at all",
			before: map[string]string{app: strings.Replace(base, "kind: DesiredState\n", "", 1)},
			after:  map[string]string{app: strings.Replace(pinnedFixture(app, "2026-12-02.1", "dev", "prod"), "kind: DesiredState\n", "", 1)},
			want:   bothShared,
		},
		{
			name:   "only the pipeline pin moved",
			before: map[string]string{app: base},
			after:  map[string]string{app: strings.Replace(base, pipelinesPin, strings.Replace(pipelinesPin, "2026-12-01.1", "2026-12-02.1", 1), 1)},
			want: []Change{
				{DesiredState: app, Environment: "dev", Reason: ReasonPipeline},
				{DesiredState: app, Environment: "prod", Reason: ReasonPipeline},
			},
		},
		{
			name:   "a pipeline pinned for the first time",
			before: map[string]string{app: strings.Replace(base, pipelinesPin, "", 1)},
			after:  map[string]string{app: base},
			want: []Change{
				{DesiredState: app, Environment: "dev", Reason: ReasonPipeline},
				{DesiredState: app, Environment: "prod", Reason: ReasonPipeline},
			},
		},
		{
			name:   "one of two desired states moved",
			before: map[string]string{app: base, bot: pinnedFixture(bot, "2026-12-01.1", "dev")},
			after:  map[string]string{app: base, bot: pinnedFixture(bot, "2026-12-02.1", "dev")},
			want:   []Change{{DesiredState: bot, Environment: "dev", Reason: ReasonShared}},
		},
		{
			name:   "a new desired state and a new environment",
			before: map[string]string{app: pinnedFixture(app, "2026-12-01.1", "dev")},
			after:  map[string]string{app: base, bot: pinnedFixture(bot, "2026-12-01.1", "dev")},
			want: []Change{
				{DesiredState: app, Environment: "prod", Reason: ReasonNew},
				{DesiredState: bot, Environment: "dev", Reason: ReasonNew},
			},
		},
		{
			name:     "a desired state and an environment that are gone",
			before:   map[string]string{app: base, bot: pinnedFixture(bot, "2026-12-01.1", "dev")},
			after:    map[string]string{app: pinnedFixture(app, "2026-12-01.1", "dev")},
			wantGone: []string{app + " in prod", bot},
		},
		{
			name:   "comments, meta and files that aren't desired states",
			before: map[string]string{app: base, "README.md": "one", "values.yaml": "a: 1\n"},
			after: map[string]string{
				app:         "# a comment\n" + strings.Replace(base, "branch: main\n        tag: ''\n    parts", "branch: develop\n        tag: ''\n    parts", 1),
				"README.md": "two", "values.yaml": "a: 2\n", "shared/watch.yaml": "- shared\n", "bitbucket-pipelines.yml": "pipelines:\n  default: []\n",
				"configuration.yaml":           "schema: 2.0.0\nnamespace: yago\nkind: Configuration\nconfiguration:\n  meta:\n    parts:\n      self: configuration.yaml\n",
				"pipeline.yaml":                "schema: 1.0.0\nnamespace: yago\nkind: Pipeline\npipeline:\n  nodes:\n    app:\n      desiredstate: " + app + "\n",
				"chart/deployment.yaml":        "apiVersion: apps/v1\nkind: Deployment\n",
				"chart/templates/service.yaml": "name: {{ .Values.name }}\n{{- range .Values.ports }}\nport: {{ . }}\n{{- end }}\n",
			},
		},
		{
			name:   "the 1.0.0 layout",
			before: map[string]string{app: legacyDesiredStateFixture(app, "git@bitbucket.org:example/configurations.git", "dev", "prod")},
			after: map[string]string{app: strings.Replace(legacyDesiredStateFixture(app, "git@bitbucket.org:example/configurations.git", "dev", "prod"),
				"      prod:\n        configurations:\n          terraform:\n            url: git@bitbucket.org:example/configurations.git\n            branch: main\n",
				"      prod:\n        configurations:\n          terraform:\n            url: git@bitbucket.org:example/configurations.git\n            branch: release\n", 1)},
			want: []Change{{DesiredState: app, Environment: "prod", Reason: ReasonConfiguration}},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Given: the repository before and after a commit
			before, after := t.TempDir(), t.TempDir()
			writeFiles(t, before, tc.before)
			writeFiles(t, after, tc.after)

			// When: the two are compared
			got, gone, err := Changes(before, after)
			if err != nil {
				t.Fatal(err)
			}

			// Then: the environments that moved and why, and what's gone, with every file read
			if !reflect.DeepEqual(moved(got), tc.want) || len(got) != len(tc.want) {
				t.Fatalf("expected %+v, got %+v", tc.want, got)
			}
			if !reflect.DeepEqual(gone, tc.wantGone) {
				t.Fatalf("expected %v gone, got %v", tc.wantGone, gone)
			}
		})
	}
}

func TestChanges_NeverTakeABrokenDesiredStateForAGoneOne_BehavioralBDD(t *testing.T) {
	contract := BehavioralContract{
		Behavior:        "A desired state or environment that's still there but can't be deployed any more comes back as a change that says why",
		CurrentImpl:     "Changes only calls something gone once its file or its environment's key is, and puts the error on the change for anything else yago loaded before and can't now, or that looks like a new desired state",
		ExpectedOutcome: "One broken change for each kind of damage with nothing gone, next to the other desired state's own change every time",
		Rationale:       "A typo that looks like a deletion reports success, and lets whatever depends on it deploy without it",
	}
	t.Logf("BEHAVIORAL CONTRACT: %s", contract.Behavior)

	app := "example/app/deploy/desiredstate.yaml"
	bot := "example/bot/deploy/desiredstate.yaml"
	base := pinnedFixture(app, "2026-12-01.1", "dev", "prod")
	with := func(old, new string) map[string]string {
		return map[string]string{app: strings.Replace(base, old, new, 1)}
	}
	whole, broken := map[string]string{app: base}, map[string]string{app: base + "  broken: [\n"}
	includes := strings.Replace(base, terraformPin, includesItsPin, 1)
	umbrella := "example/umbrella/deploy/desiredstate.yaml"
	aroundApp := strings.Replace(pinnedFixture(umbrella, "2026-12-01.1", "dev"), "self: "+umbrella+"\n", "self: "+umbrella+"\n      app: "+app+"\n", 1)
	inParts := func(kind string) map[string]string {
		return map[string]string{
			app:                    strings.Replace(strings.Replace(base, "kind: DesiredState", "kind: "+kind, 1), "self: "+app+"\n", "self: "+app+"\n      shared: shared/part.yaml\n", 1),
			"shared/part.yaml":     "!include shared/fragment.yaml\n",
			"shared/fragment.yaml": "desiredstate:\n  components:\n    terraform:\n" + terraformPin,
		}
	}

	for _, tc := range []struct {
		name          string
		before, after map[string]string
		want          string
	}{
		{name: "its YAML breaks", before: whole, after: broken, want: app},
		{name: "its kind is misspelt", before: whole, after: with("kind: DesiredState", "kind: DesiredStat"), want: app},
		{name: "its kind is another one", before: whole, after: with("kind: DesiredState", "kind: Configuration"), want: app},
		{name: "its key is misspelt and it has no kind", before: whole, after: with("kind: DesiredState\ndesiredstate:\n", "desiredstat:\n"), want: app},
		{name: "it loses its schema version", before: whole, after: with("schema: 2.0.0\n", ""), want: app},
		{name: "it has the same key twice", before: whole, after: map[string]string{app: base + "  configuration: {}\n"}, want: app},
		{name: "it's emptied", before: whole, after: map[string]string{app: ""}, want: app},
		{name: "it's only a list now", before: whole, after: map[string]string{app: "- one\n"}, want: app},
		{name: "a file it includes goes", before: map[string]string{app: includes, "shared/root.yaml": includedPin("2026-12-01.1")}, after: map[string]string{app: includes}, want: app},
		{name: "it breaks and what it's made of doesn't", before: inParts("DesiredState"), after: inParts("DesiredStat"), want: app},
		{
			name:   "it breaks while it's a part of another as well",
			before: map[string]string{app: base, umbrella: aroundApp},
			after:  map[string]string{app: strings.Replace(base, "schema: 2.0.0\n", "", 1), umbrella: aroundApp},
			want:   app,
		},
		{name: "its environments can't be found", before: whole, after: with("  configuration:\n", "  configurations:\n"), want: app},
		{name: "one environment's configuration can't be found", before: whole, after: with("    prod:\n      terraform:\n", "    prod:\n      terrafrom:\n"), want: app + " for prod"},
		{name: "a new one's YAML is broken", after: broken, want: app},
		{name: "a new one's kind is misspelt", after: with("kind: DesiredState", "kind: DesiredStat"), want: app},
		{name: "a new one includes a file that isn't there", after: map[string]string{app: includes}, want: app},
		{name: "it's still broken after a change", before: broken, after: map[string]string{app: base + "  broken: {\n"}, want: app},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Given: a commit that damages one desired state and moves another
			before, after := t.TempDir(), t.TempDir()
			writeFiles(t, before, tc.before)
			writeFiles(t, after, tc.after)
			writeFiles(t, before, map[string]string{bot: pinnedFixture(bot, "2026-12-01.1", "dev")})
			writeFiles(t, after, map[string]string{bot: pinnedFixture(bot, "2026-12-02.1", "dev")})

			// When: the two are compared
			changes, gone, err := Changes(before, after)
			if err != nil {
				t.Fatal(err)
			}

			// Then: the damaged one is the only thing broken, and nothing is gone
			var got []string
			for _, change := range changes {
				if change.Err != nil {
					got = append(got, change.String())
				}
			}
			if !reflect.DeepEqual(got, []string{tc.want}) || len(gone) > 0 {
				t.Fatalf("expected only %s broken and nothing gone, got %v and %v", tc.want, got, gone)
			}

			// Then: the other one's change comes back with it
			if want := []Change{{DesiredState: bot, Environment: "dev", Reason: ReasonShared}}; !reflect.DeepEqual(moved(changes), want) {
				t.Fatalf("expected %+v, got %+v", want, moved(changes))
			}
		})
	}

	t.Run("one that was broken already", func(t *testing.T) {
		// Given: a desired state that's just as broken before the commit as after it
		before, after := t.TempDir(), t.TempDir()
		writeFiles(t, before, broken)
		writeFiles(t, after, broken)

		// When: the two are compared
		changes, _, err := Changes(before, after)

		// Then: it's still named, as whatever names it can't count on it, but not as this commit's doing
		if err != nil || len(changes) != 1 || changes[0].Err == nil || changes[0].Reason != ReasonBrokenBefore {
			t.Fatalf("expected it broken before, got %+v and %v", changes, err)
		}
	})

	t.Run("a new one with no environments", func(t *testing.T) {
		// Given: a new desired state whose environments yago tf wouldn't find
		before, after := t.TempDir(), t.TempDir()
		writeFiles(t, after, with("  configuration:\n", "  configurations:\n"))

		// When: the two are compared
		changes, _, err := Changes(before, after)

		// Then: it comes back with nothing to run, rather than not at all
		if err != nil || len(changes) != 1 || changes[0].Err != nil || changes[0].Reason != ReasonNoEnvironments {
			t.Fatalf("expected it with no environments, got %+v and %v", changes, err)
		}
	})
}

func TestPinnedPipeline_ABaselineTakesWhicheverDesiredStatePinsIt_BehavioralBDD(t *testing.T) {
	contract := BehavioralContract{
		Behavior:        "A pipeline whose nodes name no desired state can be pinned by any project, and its nodes run that project's",
		CurrentImpl:     "LoadPinned gives every node of such a file the desired state that pins it before the file is checked",
		ExpectedOutcome: "Its conditions work as they would with the desired state written in, and a file that names desired states is left as it is",
		Rationale:       "Most projects are one root and its configurations, so they should share one pipeline rather than each have a copy",
	}
	t.Logf("BEHAVIORAL CONTRACT: %s", contract.Behavior)

	const steps = "      steps:\n        - template: templates/apply.yaml\n          approval: project_properties_env.infra_environment == \"production\"\n"
	const header = "---\nschema: 1.0.0\nnamespace: yago\nkind: Pipeline\npipeline:\n  nodes:\n    terraform:\n"

	t.Run("a baseline", func(t *testing.T) {
		// Given: a pipeline with an approval and no desired state
		path := writePipeline(t, header+steps)

		// When: it's loaded for the desired state that pins it
		doc, isBaseline, err := LoadPinned(path, t.TempDir(), "example/app/deploy/desiredstate.yaml")

		// Then: its node runs that desired state
		if err != nil || !isBaseline || doc.Pipeline.Nodes["terraform"].DesiredState != "example/app/deploy/desiredstate.yaml" {
			t.Fatalf("expected a baseline bound to the desired state, got %+v, %v and %v", doc, isBaseline, err)
		}
	})

	t.Run("a pipeline of its own", func(t *testing.T) {
		// Given: a pipeline whose node names another desired state
		path := writePipeline(t, header+"      desiredstate: example/bot/deploy/desiredstate.yaml\n"+steps)

		// When: it's loaded for this one
		doc, isBaseline, err := LoadPinned(path, t.TempDir(), "example/app/deploy/desiredstate.yaml")

		// Then: the node keeps its own
		if err != nil || isBaseline || doc.Pipeline.Nodes["terraform"].DesiredState != "example/bot/deploy/desiredstate.yaml" {
			t.Fatalf("expected the node to keep its desired state, got %+v, %v and %v", doc, isBaseline, err)
		}
	})
}
