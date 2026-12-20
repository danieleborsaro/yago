package bitbucket

import (
	"bytes"
	"cmp"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"
)

const (
	appDesiredState = "example/app/deploy/desiredstate.yaml"
	botDesiredState = "example/bot/deploy/desiredstate.yaml"

	baselinePipeline = `---
schema: 1.0.0
namespace: yago
kind: Pipeline
pipeline:
  nodes:
    terraform:
      values:
        CLUSTER_NAME: cluster_name
      steps:
        - template: templates/plan.yaml
        - template: templates/apply.yaml
          approval: project_properties_env.infra_environment == "production"
`
	productionCheck = `        - template: templates/check.yaml
          if: project_properties_env.infra_environment == "production"
`
	stackPipeline = `---
schema: 1.0.0
namespace: yago
kind: Pipeline
pipeline:
  nodes:
    cluster:
      desiredstate: example/stack/cluster/deploy/desiredstate.yaml
      steps:
        - template: templates/plan.yaml
    waf:
      desiredstate: example/stack/waf/deploy/desiredstate.yaml
      depends_on: [cluster]
      steps:
        - template: templates/plan.yaml
    service:
      desiredstate: example/stack/service/deploy/desiredstate.yaml
      depends_on: [waf]
      steps:
        - template: templates/plan.yaml
    smoke_test:
      depends_on: [service]
      steps:
        - template: templates/check.yaml
`
	twoNodeBaseline = `---
schema: 1.0.0
namespace: yago
kind: Pipeline
pipeline:
  nodes:
    checks:
      steps:
        - template: templates/check.yaml
    terraform:
      depends_on: [checks]
      steps:
        - template: templates/plan.yaml
`
)

// a project as its desired state pins it, each environment to its own configuration tag
type project struct {
	root, rootTag             string
	pipelineFile, pipelineTag string
	environments              map[string]string
	// what's wrong with it, if anything is
	kind, wrapper string
	isBroken      bool
}

// the repositories a desired states commit leads to
type triggerRepos struct {
	desiredStates, pipelines, configurations string
}

func newTriggerRepos(t *testing.T) *triggerRepos {
	t.Helper()
	t.Setenv("TMPDIR", t.TempDir())
	repos := &triggerRepos{desiredStates: t.TempDir(), pipelines: t.TempDir(), configurations: t.TempDir()}

	for _, tag := range []string{"2026-12-01.1", "2026-12-01.2"} {
		configurations := map[string]string{}
		for environment, infraEnvironment := range map[string]string{"dev": "development", "prod": "production"} {
			configurations[environment+".yaml"] = "---\nschema: 2.0.0\nnamespace: yago\nkind: Configuration\nconfiguration:\n  meta:\n    parts:\n      self: " +
				environment + ".yaml\n  wrappers:\n    terraform:\n      parts:\n        terraform: " + environment + "-terraform.yaml\n"
			configurations[environment+"-terraform.yaml"] = "---\ncluster_name: cluster-" + tag + "\nproject_properties_eco:\n  aws_account_id: '123456789012'\nproject_properties_env:\n  infra_environment: " + infraEnvironment + "\n"
		}
		commitFiles(t, repos.configurations, configurations, tag)
	}

	templates := map[string]string{
		"pipelines/terraform.yaml": baselinePipeline,
		"pipelines/stack.yaml":     stackPipeline,
		"pipelines/two-nodes.yaml": twoNodeBaseline,
		"templates/plan.yaml":      "- step:\n    name: plan $ENVIRONMENT\n    script:\n      - yago tf plan\n",
		"templates/apply.yaml":     "- step:\n    name: apply $ENVIRONMENT\n    deployment: $ENVIRONMENT\n    script:\n      - yago tf provision\n",
		"templates/check.yaml":     "- step:\n    name: check $ENVIRONMENT\n    script:\n      - make check\n",
	}
	commitFiles(t, repos.pipelines, templates, "2026-12-01.1")
	commitFiles(t, repos.pipelines, map[string]string{"pipelines/terraform.yaml": baselinePipeline + productionCheck}, "2026-12-01.2")
	commitFiles(t, repos.pipelines, map[string]string{"templates/plan.yaml": "- step:\n    name: plan $ENVIRONMENT\n    script:\n      - yago tf plan -N\n"}, "2026-12-01.3")
	// the cluster waits for the service here, and the service for the cluster in the versions before
	reversed := strings.Replace(stackPipeline, "stack/cluster/deploy/desiredstate.yaml\n", "stack/cluster/deploy/desiredstate.yaml\n      depends_on: [service]\n", 1)
	commitFiles(t, repos.pipelines, map[string]string{"pipelines/stack.yaml": strings.Replace(reversed, "      depends_on: [waf]\n", "", 1)}, "2026-12-02.1")
	return repos
}

func commitFiles(t *testing.T, repo string, files map[string]string, tags ...string) {
	t.Helper()
	runGit(t, repo, "init", "--quiet")
	writeFiles(t, repo, files)
	runGit(t, repo, "add", "--all")
	runGit(t, repo, "commit", "--quiet", "--allow-empty", "-m", "example")
	for _, tag := range tags {
		runGit(t, repo, "tag", tag)
	}
}

func (r *triggerRepos) fixture(path string, p project) string {
	var fixture strings.Builder
	fixture.WriteString("---\nschema: 2.0.0\nnamespace: yago\nkind: " + cmp.Or(p.kind, "DesiredState") + "\ndesiredstate:\n")
	fixture.WriteString("  meta:\n    repo:\n      git:\n        url: git@bitbucket.org:example/desiredstates.git\n        branch: main\n        tag: ''\n    parts:\n      self: " + path + "\n")
	fixture.WriteString("  components:\n    terraform:\n      git:\n        url: git@bitbucket.org:example/" + p.root + ".git\n        branch: ''\n        tag: !!str " + p.rootTag + "\n        path: .\n")
	if p.pipelineTag != "" {
		fixture.WriteString("    pipelines:\n      git:\n        url: " + r.pipelines + "\n        branch: ''\n        tag: !!str " + p.pipelineTag + "\n        path: " + p.pipelineFile + "\n")
	}
	fixture.WriteString("  configuration:\n")
	for _, environment := range slices.Sorted(maps.Keys(p.environments)) {
		fixture.WriteString("    " + environment + ":\n      " + cmp.Or(p.wrapper, "terraform") + ":\n        git:\n          url: " + r.configurations + "\n          branch: ''\n          tag: !!str " +
			p.environments[environment] + "\n          path: " + environment + ".yaml\n")
	}
	if p.isBroken {
		fixture.WriteString("  broken: [\n")
	}
	return fixture.String()
}

func (r *triggerRepos) commit(t *testing.T, projects map[string]project) {
	t.Helper()
	files := map[string]string{}
	for path, p := range projects {
		files[path] = r.fixture(path, p)
	}
	commitFiles(t, r.desiredStates, files)
}

func triggerCommand(t *testing.T, desiredStates string, args ...string) (*bytes.Buffer, string, error) {
	t.Helper()
	captureLogs(t)
	save := filepath.Join(t.TempDir(), "out")
	var output bytes.Buffer
	cmd := newPipelineCommand()
	cmd.SetArgs(append([]string{"trigger", "-D", desiredStates, "--commit", "HEAD", "--repo", "example/desiredstates", "-s", save}, args...))
	cmd.SetErr(&output)
	cmd.SetOut(&output)
	return &output, save, cmd.Execute()
}

func startedNames(fake *fakeBitbucket) []string {
	names := []string{}
	for _, run := range fake.started {
		names = append(names, run.query.Get("target.selector.pattern"))
	}
	slices.Sort(names)
	return names
}

func TestTrigger_RunsWhatACommitChanged_BehavioralBDD(t *testing.T) {
	contract := BehavioralContract{
		Behavior:        "A desired states commit starts the pipeline each project it changed pins, a run of its own for every environment it changed",
		CurrentImpl:     "runTrigger checks the desired states out at the commit and the one before it, takes what differs from pipeline.Changes and starts each environment's run with run's own scheduler",
		ExpectedOutcome: "Dev and prod each run end to end on their own, a change to one leaves the other alone, and what isn't run is shown with why",
		Rationale:       "Nobody should have to say what to deploy after a merge, and changing prod shouldn't deploy dev",
	}
	t.Logf("BEHAVIORAL CONTRACT: %s", contract.Behavior)

	app := project{root: "terraform-app", rootTag: "2026-12-01.1", pipelineFile: "pipelines/terraform.yaml", pipelineTag: "2026-12-01.1", environments: map[string]string{"dev": "2026-12-01.1", "prod": "2026-12-01.1"}}
	bot := project{root: "terraform-bot", rootTag: "2026-12-01.1", pipelineFile: "pipelines/terraform.yaml", pipelineTag: "2026-12-01.1", environments: map[string]string{"dev": "2026-12-01.1"}}
	with := func(p project, change func(p *project)) project {
		p.environments = maps.Clone(p.environments)
		change(&p)
		return p
	}

	for _, tc := range []struct {
		name          string
		before, after map[string]project
		want          []string
		wantShown     []string
	}{
		{
			name:   "dev and prod both changed",
			before: map[string]project{appDesiredState: app},
			after: map[string]project{appDesiredState: with(app, func(p *project) {
				p.environments["dev"], p.environments["prod"] = "2026-12-01.2", "2026-12-01.2"
			})},
			want:      []string{"example_app_deploy_dev", "example_app_deploy_prod"},
			wantShown: []string{"runs in example/terraform-app at 2026-12-01.1 (444444444444) for dev\n      because its configuration changed"},
		},
		{
			name:   "only prod changed",
			before: map[string]project{appDesiredState: app, botDesiredState: bot},
			after:  map[string]project{appDesiredState: with(app, func(p *project) { p.environments["prod"] = "2026-12-01.2" })},
			want:   []string{"example_app_deploy_prod"},
		},
		{
			name:   "one of two projects changed",
			before: map[string]project{appDesiredState: app, botDesiredState: bot},
			after:  map[string]project{botDesiredState: with(bot, func(p *project) { p.environments["dev"] = "2026-12-01.2" })},
			want:   []string{"example_bot_deploy_dev"},
		},
		{
			name:   "the root both environments share, and another project",
			before: map[string]project{appDesiredState: app, botDesiredState: bot},
			after: map[string]project{
				appDesiredState: with(app, func(p *project) { p.rootTag = "2026-12-01.2" }),
				botDesiredState: with(bot, func(p *project) { p.environments["dev"] = "2026-12-01.2" }),
			},
			want: []string{"example_app_deploy_dev", "example_app_deploy_prod", "example_bot_deploy_dev"},
		},
		{
			name:      "a pipeline change that only adds a step in prod",
			before:    map[string]project{appDesiredState: app},
			after:     map[string]project{appDesiredState: with(app, func(p *project) { p.pipelineTag = "2026-12-01.2" })},
			want:      []string{"example_app_deploy_prod"},
			wantShown: []string{"  - example_app_deploy_dev, its pipeline changed but not what it runs"},
		},
		{
			name:   "a pipeline change to every environment's steps",
			before: map[string]project{appDesiredState: with(app, func(p *project) { p.pipelineTag = "2026-12-01.2" })},
			after:  map[string]project{appDesiredState: with(app, func(p *project) { p.pipelineTag = "2026-12-01.3" })},
			want:   []string{"example_app_deploy_dev", "example_app_deploy_prod"},
		},
		{
			name:   "a pipeline pinned for the first time",
			before: map[string]project{botDesiredState: with(bot, func(p *project) { p.pipelineTag = "" })},
			after:  map[string]project{botDesiredState: bot},
			want:   []string{"example_bot_deploy_dev"},
		},
		{
			name:   "a pipeline change from a tag that isn't there any more",
			before: map[string]project{botDesiredState: with(bot, func(p *project) { p.pipelineTag = "2026-11-01.1" })},
			after:  map[string]project{botDesiredState: bot},
			want:   []string{"example_bot_deploy_dev"},
		},
		{
			name:      "a baseline with two nodes",
			before:    map[string]project{botDesiredState: with(bot, func(p *project) { p.pipelineFile = "pipelines/two-nodes.yaml" })},
			after:     map[string]project{botDesiredState: with(bot, func(p *project) { p.pipelineFile, p.rootTag = "pipelines/two-nodes.yaml", "2026-12-01.2" })},
			want:      []string{"example_bot_deploy_checks_dev", "example_bot_deploy_terraform_dev"},
			wantShown: []string{"  - example_bot_deploy_terraform_dev, after example_bot_deploy_checks_dev\n"},
		},
		{
			name:      "a project that pins no pipeline",
			before:    map[string]project{botDesiredState: with(bot, func(p *project) { p.pipelineTag = "" })},
			after:     map[string]project{botDesiredState: with(bot, func(p *project) { p.pipelineTag, p.rootTag = "", "2026-12-01.2" })},
			want:      []string{},
			wantShown: []string{"Nothing to start", "  - " + botDesiredState + ", it pins no pipeline"},
		},
		{
			name:      "an environment that's gone",
			before:    map[string]project{appDesiredState: app},
			after:     map[string]project{appDesiredState: with(app, func(p *project) { delete(p.environments, "prod") })},
			want:      []string{},
			wantShown: []string{"  - " + appDesiredState + " in prod, it's gone, and a trigger never destroys anything"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Given: two desired states commits, and a change nobody has committed
			fake := newFakeBitbucket(t)
			repos := newTriggerRepos(t)
			repos.commit(t, tc.before)
			repos.commit(t, tc.after)
			writeFiles(t, repos.desiredStates, map[string]string{"example/uncommitted/desiredstate.yaml": repos.fixture("example/uncommitted/desiredstate.yaml", bot)})

			// When: the second one triggers
			output, _, err := triggerCommand(t, repos.desiredStates, "-A")
			if err != nil {
				t.Fatal(err)
			}

			// Then: each environment the commit changed has a run of its own, and nothing else does
			if got := startedNames(fake); !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("expected runs %v, got %v\n%s", tc.want, got, output.String())
			}
			for _, want := range tc.wantShown {
				if !strings.Contains(output.String(), want) {
					t.Fatalf("expected %q to be shown, got\n%s", want, output.String())
				}
			}
		})
	}

	t.Run("everything since an older commit", func(t *testing.T) {
		// Given: a commit for each environment, on top of a tagged one
		fake := newFakeBitbucket(t)
		repos := newTriggerRepos(t)
		repos.commit(t, map[string]project{appDesiredState: app})
		runGit(t, repos.desiredStates, "tag", "2026-12-01.1")
		for _, environment := range []string{"dev", "prod"} {
			app = with(app, func(p *project) { p.environments[environment] = "2026-12-01.2" })
			repos.commit(t, map[string]project{appDesiredState: app})
		}

		// When: it triggers since the tag
		if _, _, err := triggerCommand(t, repos.desiredStates, "-A", "--since", "2026-12-01.1"); err != nil {
			t.Fatal(err)
		}

		// Then: both run, with the commit's whole hash to check the desired states out at
		if got, want := startedNames(fake), []string{"example_app_deploy_dev", "example_app_deploy_prod"}; !reflect.DeepEqual(got, want) {
			t.Fatalf("expected runs %v, got %v", want, got)
		}
		if commit := fake.started[0].query.Get("variables[0].value"); len(commit) != 40 {
			t.Fatalf("expected DESIREDSTATES_COMMIT to be a whole hash, got %s", commit)
		}
	})

	t.Run("each environment runs end to end, prod waiting for its approval", func(t *testing.T) {
		// Given: a commit that changes dev and prod
		fake := newFakeBitbucket(t)
		repos := newTriggerRepos(t)
		repos.commit(t, map[string]project{appDesiredState: app})
		repos.commit(t, map[string]project{appDesiredState: with(app, func(p *project) { p.rootTag = "2026-12-01.2" })})

		// When: it triggers as a dry run
		output, save, err := triggerCommand(t, repos.desiredStates, "--dry-run")
		if err != nil {
			t.Fatal(err)
		}

		// Then: dev's run is dev's plan and apply, and prod's is prod's with its apply waiting for someone
		for name, want := range map[string][]string{
			"example_app_deploy_dev":  {"step: plan dev", "step: apply dev"},
			"example_app_deploy_prod": {"step: plan prod", "manual: apply prod"},
		} {
			if got := layout(t, readRendered(t, filepath.Join(save, name+".yaml")), name); !reflect.DeepEqual(got, want) {
				t.Fatalf("expected %s to run %v, got %v", name, want, got)
			}
		}
		if !strings.Contains(output.String(), "This is a dry run, nothing was started") || len(fake.started) > 0 {
			t.Fatalf("expected a dry run to start nothing and say so, got %v and\n%s", startedNames(fake), output.String())
		}
	})

	t.Run("a commit with nothing before it", func(t *testing.T) {
		// Given: a repository with one commit
		newFakeBitbucket(t)
		repos := newTriggerRepos(t)
		repos.commit(t, map[string]project{appDesiredState: app})

		// When: it triggers
		_, _, err := triggerCommand(t, repos.desiredStates, "-A")

		// Then: it says what it couldn't reach rather than running everything
		if err == nil || !strings.Contains(err.Error(), "HEAD~1") {
			t.Fatalf("expected an error about the commit before, got %v", err)
		}
	})
}

func TestPipelineCommands_EnvironmentsReadTheirOwnConfigurationTag_BehavioralBDD(t *testing.T) {
	contract := BehavioralContract{
		Behavior:        "Each environment's values and conditions come from the configuration at the tag that environment pins",
		CurrentImpl:     "gitCheckouts clones the configuration for every tag pinned, as yago's clone cache goes by repository alone",
		ExpectedOutcome: "Dev's values from the older tag and prod's from the newer one, whichever command reads them both",
		Rationale:       "Prod's approval read at the tag dev is still on could be one prod no longer has, or be missing one it now needs",
	}
	t.Logf("BEHAVIORAL CONTRACT: %s", contract.Behavior)

	// Given: a change to a project with dev still on an older configuration tag than prod
	newFakeBitbucket(t)
	repos := newTriggerRepos(t)
	app := project{root: "terraform-app", rootTag: "2026-12-01.1", pipelineFile: "pipelines/terraform.yaml", pipelineTag: "2026-12-01.1", environments: map[string]string{"dev": "2026-12-01.1", "prod": "2026-12-01.2"}}
	repos.commit(t, map[string]project{appDesiredState: app})
	app.rootTag = "2026-12-01.2"
	repos.commit(t, map[string]project{appDesiredState: app})
	dev, prod := "CLUSTER_NAME='cluster-2026-12-01.1' DESIREDSTATE='"+appDesiredState+"' ENVIRONMENT='dev'", "CLUSTER_NAME='cluster-2026-12-01.2' DESIREDSTATE='"+appDesiredState+"' ENVIRONMENT='prod'"

	for _, tc := range []struct {
		name string
		want map[string][]string
		run  func(t *testing.T) (string, error)
	}{
		{
			name: "trigger",
			want: map[string][]string{"example_app_deploy_dev.yaml": {dev}, "example_app_deploy_prod.yaml": {prod}},
			run: func(t *testing.T) (string, error) {
				_, save, err := triggerCommand(t, repos.desiredStates, "--dry-run")
				return save, err
			},
		},
		{
			name: "assemble",
			want: map[string][]string{"app.yaml": {dev, prod}},
			run: func(t *testing.T) (string, error) {
				captureLogs(t)
				dir := t.TempDir()
				writeFiles(t, dir, map[string]string{"pipeline.yaml": strings.Replace(baselinePipeline, "    terraform:\n", "    app:\n      desiredstate: "+appDesiredState+"\n", 1)})
				cmd := newPipelineCommand()
				cmd.SetArgs([]string{"assemble", "-f", filepath.Join(dir, "pipeline.yaml"), "-p", repos.pipelines, "-D", repos.desiredStates, "-e", "dev", "-e", "prod", "-s", dir})
				return dir, cmd.Execute()
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// When: both environments are read by one command
			save, err := tc.run(t)
			if err != nil {
				t.Fatal(err)
			}

			// Then: each one's steps export its own tag's value
			for file, wants := range tc.want {
				content, err := os.ReadFile(filepath.Join(save, file))
				if err != nil {
					t.Fatal(err)
				}
				for _, want := range wants {
					if !strings.Contains(string(content), want) {
						t.Fatalf("expected %s to export %s, got\n%s", file, want, content)
					}
				}
			}
		})
	}
}

func TestTrigger_KeepsAStacksOrderAndItsFailuresToItself_BehavioralBDD(t *testing.T) {
	contract := BehavioralContract{
		Behavior:        "Projects that pin the same stack wait for each other in each environment, and a failure there holds nothing else back",
		CurrentImpl:     "trigger renames depends_on to the runs of the same pipeline file and environment, and the scheduler keeps what failed by stack",
		ExpectedOutcome: "The service waits for the cluster through the unchanged waf, dev's failed cluster stops dev's service only, and prod and the other project finish",
		Rationale:       "A commit can touch unrelated projects, and one of them failing is no reason to leave the others half deployed",
	}
	t.Logf("BEHAVIORAL CONTRACT: %s", contract.Behavior)

	// Given: a stack of three and a project of its own, with dev's cluster about to fail
	fake := newFakeBitbucket(t)
	fake.failRuns["example_stack_cluster_deploy_dev"] = true
	repos := newTriggerRepos(t)
	stack := func(root, tag string) project {
		return project{root: root, rootTag: tag, pipelineFile: "pipelines/stack.yaml", pipelineTag: "2026-12-01.1", environments: map[string]string{"dev": "2026-12-01.1", "prod": "2026-12-01.1"}}
	}
	bot := project{root: "terraform-bot", rootTag: "2026-12-01.1", pipelineFile: "pipelines/terraform.yaml", pipelineTag: "2026-12-01.1", environments: map[string]string{"dev": "2026-12-01.1"}}
	cluster, waf, service := "example/stack/cluster/deploy/desiredstate.yaml", "example/stack/waf/deploy/desiredstate.yaml", "example/stack/service/deploy/desiredstate.yaml"
	repos.commit(t, map[string]project{cluster: stack("terraform-app", "2026-12-01.1"), waf: stack("terraform-app", "2026-12-01.1"), service: stack("terraform-app", "2026-12-01.1"), botDesiredState: bot})

	// When: a commit changes the cluster, the service and the other project, but not the waf between the two
	bot.rootTag = "2026-12-01.2"
	repos.commit(t, map[string]project{cluster: stack("terraform-app", "2026-12-01.2"), service: stack("terraform-app", "2026-12-01.2"), botDesiredState: bot})
	output, _, err := triggerCommand(t, repos.desiredStates, "-A")

	// Then: each service waits for its own environment's cluster, and the node no desired state changes is named
	for _, want := range []string{
		"  - example_stack_service_deploy_dev, after example_stack_cluster_deploy_dev\n",
		"  - example_stack_service_deploy_prod, after example_stack_cluster_deploy_prod\n",
		"  - smoke_test in pipelines/stack.yaml at 2026-12-01.1, it has no desired state, so only yago bb pipeline run starts it\n",
	} {
		if !strings.Contains(output.String(), want) {
			t.Fatalf("expected %q to be shown, got\n%s", want, output.String())
		}
	}

	// Then: only dev's service is held back, with the command failing for dev
	want := []string{"example_bot_deploy_dev", "example_stack_cluster_deploy_dev", "example_stack_cluster_deploy_prod", "example_stack_service_deploy_prod"}
	if got := startedNames(fake); !reflect.DeepEqual(got, want) {
		t.Fatalf("expected runs %v, got %v", want, got)
	}
	if err == nil || !strings.Contains(err.Error(), "2 node(s) didn't succeed, example_stack_cluster_deploy_dev, example_stack_service_deploy_dev") {
		t.Fatalf("expected dev's cluster and service to fail it, got %v", err)
	}
}

func TestTrigger_KeepsProjectsOnTheSameBaselineApart_BehavioralBDD(t *testing.T) {
	contract := BehavioralContract{
		Behavior:        "Two projects that pin the same baseline have nothing to do with each other",
		CurrentImpl:     "trigger gives each desired state on a baseline a stack of its own in each environment",
		ExpectedOutcome: "Each project's second node waits for its own first one, and one project's failure leaves the other to finish",
		Rationale:       "Most projects are one root on the same baseline, so sharing the file says nothing about them depending on each other",
	}
	t.Logf("BEHAVIORAL CONTRACT: %s", contract.Behavior)

	// Given: two projects on a baseline with two nodes, the first one's checks about to fail
	fake := newFakeBitbucket(t)
	fake.failRuns["example_app_deploy_checks_dev"] = true
	repos := newTriggerRepos(t)
	projects := func(rootTag string) map[string]project {
		on := func(root string) project {
			return project{root: root, rootTag: rootTag, pipelineFile: "pipelines/two-nodes.yaml", pipelineTag: "2026-12-01.1", environments: map[string]string{"dev": "2026-12-01.1"}}
		}
		return map[string]project{appDesiredState: on("terraform-app"), botDesiredState: on("terraform-bot")}
	}
	repos.commit(t, projects("2026-12-01.1"))

	// When: a commit changes both
	repos.commit(t, projects("2026-12-01.2"))
	_, _, err := triggerCommand(t, repos.desiredStates, "-A")

	// Then: only the first project stops
	want := []string{"example_app_deploy_checks_dev", "example_bot_deploy_checks_dev", "example_bot_deploy_terraform_dev"}
	if got := startedNames(fake); !reflect.DeepEqual(got, want) {
		t.Fatalf("expected runs %v, got %v", want, got)
	}
	if err == nil || !strings.Contains(err.Error(), "2 node(s) didn't succeed, example_app_deploy_checks_dev, example_app_deploy_terraform_dev") {
		t.Fatalf("expected only the first project to fail it, got %v", err)
	}
}

func TestPollEvery_StaysUnderBitbucketsHourlyLimit_BehavioralBDD(t *testing.T) {
	contract := BehavioralContract{
		Behavior:        "However many runs are going, reading how they're doing stays under Bitbucket's hourly limit",
		CurrentImpl:     "pollEvery waits another pollInterval for every three runs past the first three",
		ExpectedOutcome: "A few runs are read every 15 seconds, and 60 of them never take more than 1,000 reads an hour",
		Rationale:       "A commit can start dozens of runs, and Bitbucket refusing reads would lose track of deploys that are still going",
	}
	t.Logf("BEHAVIORAL CONTRACT: %s", contract.Behavior)

	if got := pollEvery(3); got != pollInterval {
		t.Fatalf("expected three runs to be read every %s, got %s", pollInterval, got)
	}
	for runs := 1; runs <= 60; runs++ {
		// Given: that many runs going
		// When: they're read for an hour
		reads := runs * int(time.Hour/pollEvery(runs))

		// Then: Bitbucket still answers
		if reads >= 1000 {
			t.Fatalf("expected %d runs to stay under 1,000 reads an hour, got %d", runs, reads)
		}
	}
}

func TestTrigger_NeverStartsAheadOfAChangeItDependsOn_BehavioralBDD(t *testing.T) {
	contract := BehavioralContract{
		Behavior:        "A project never starts ahead of a change it depends on, whatever keeps that change from running with it",
		CurrentImpl:     "trigger stops a stack that names a desired state it can't read, or that depends on a change deployed elsewhere or not at all",
		ExpectedOutcome: "The service is held back and fails the trigger each way the cluster's change can't go first, and the unrelated project runs",
		Rationale:       "A service deployed onto a cluster whose own change is stuck could break production while the trigger looks fine",
	}
	t.Logf("BEHAVIORAL CONTRACT: %s", contract.Behavior)

	// the service waits for the cluster through a waf that never changes
	cluster, service := "example/stack/cluster/deploy/desiredstate.yaml", "example/stack/service/deploy/desiredstate.yaml"
	on := func(root, rootTag, pipelineFile string) project {
		return project{root: root, rootTag: rootTag, pipelineFile: pipelineFile, pipelineTag: "2026-12-01.1", environments: map[string]string{"dev": "2026-12-01.1"}}
	}
	with := func(p project, change func(p *project)) project {
		change(&p)
		return p
	}
	before, after := on("terraform-app", "2026-12-01.1", "pipelines/stack.yaml"), on("terraform-app", "2026-12-01.2", "pipelines/stack.yaml")
	broken := func(p *project) { p.isBroken = true }

	for _, tc := range []struct {
		name          string
		before, after project
		want          string
		isRun         bool
	}{
		{name: "its YAML is broken", before: before, after: with(after, broken), want: cluster + ", failed to load desired state"},
		{name: "its kind is misspelt", before: before, after: with(after, func(p *project) { p.kind = "DesiredStat" }), want: cluster + ", failed to load desired state"},
		{name: "its environment's configuration is misspelt", before: before, after: with(after, func(p *project) { p.wrapper = "terrafrom" }), want: cluster + ", yago can't find a configuration"},
		{name: "it was broken before this commit", before: with(before, broken), after: with(before, broken), want: cluster + ", it couldn't be read before this commit either"},
		{name: "its root's tag isn't there", before: before, after: with(after, func(p *project) { p.rootTag = "2026-12-31.1" }), want: cluster + " for dev, node example_stack_cluster_deploy_dev"},
		{name: "it pins no pipeline", before: with(before, func(p *project) { p.pipelineTag = "" }), after: with(after, func(p *project) { p.pipelineTag = "" }), want: cluster + ", it pins no pipeline"},
		{name: "it pins another pipeline", before: on("terraform-app", "2026-12-01.1", "pipelines/terraform.yaml"), after: on("terraform-app", "2026-12-01.2", "pipelines/terraform.yaml"), want: "it's behind " + cluster + " for dev", isRun: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Given: a commit that changes the cluster, the service and a project of its own
			fake := newFakeBitbucket(t)
			repos := newTriggerRepos(t)
			repos.commit(t, map[string]project{cluster: tc.before, service: before, botDesiredState: on("terraform-bot", "2026-12-01.1", "pipelines/terraform.yaml")})
			repos.commit(t, map[string]project{cluster: tc.after, service: after, botDesiredState: on("terraform-bot", "2026-12-01.2", "pipelines/terraform.yaml")})

			// When: it triggers
			output, _, err := triggerCommand(t, repos.desiredStates, "-A")

			// Then: the service doesn't start, and only what it has nothing to do with does
			want := []string{"example_bot_deploy_dev"}
			if tc.isRun {
				want = append(want, "example_stack_cluster_deploy_dev")
			}
			if got := startedNames(fake); !reflect.DeepEqual(got, want) {
				t.Fatalf("expected runs %v, got %v\n%s", want, got, output.String())
			}

			// Then: it fails naming the service, and what's wrong with the cluster was shown
			if err == nil || !strings.Contains(err.Error(), "example_stack_service_deploy_dev, ") || !strings.Contains(output.String(), tc.want) {
				t.Fatalf("expected the service to fail it and %q to be shown, got %v and\n%s", tc.want, err, output.String())
			}
		})
	}
}

func TestTrigger_RunsTheRestWhenOneProjectCant_BehavioralBDD(t *testing.T) {
	contract := BehavioralContract{
		Behavior:        "A project that can't run fails the trigger without keeping any other project from running",
		CurrentImpl:     "trigger refuses the change and the rest of its stack, starts everything else and returns the refusals at the end",
		ExpectedOutcome: "The other project runs, and the error names the project and what's wrong with it",
		Rationale:       "The next commit is only compared with this one, so a project held back by someone else's typo would never be deployed",
	}
	t.Logf("BEHAVIORAL CONTRACT: %s", contract.Behavior)

	cluster, service := "example/stack/cluster/deploy/desiredstate.yaml", "example/stack/service/deploy/desiredstate.yaml"
	on := func(root, rootTag, pipelineFile, pipelineTag string) project {
		return project{root: root, rootTag: rootTag, pipelineFile: pipelineFile, pipelineTag: pipelineTag, environments: map[string]string{"dev": "2026-12-01.1"}}
	}
	for _, tc := range []struct {
		name          string
		before, after map[string]project
		wantErrs      []string
	}{
		{
			name:     "its pipeline was made for others",
			before:   map[string]project{appDesiredState: on("terraform-app", "2026-12-01.1", "pipelines/stack.yaml", "2026-12-01.1")},
			after:    map[string]project{appDesiredState: on("terraform-app", "2026-12-01.2", "pipelines/stack.yaml", "2026-12-01.1")},
			wantErrs: []string{appDesiredState + " for dev, no node in pipelines/stack.yaml at 2026-12-01.1 runs it"},
		},
		{
			name:     "its pipeline's tag isn't there",
			before:   map[string]project{appDesiredState: on("terraform-app", "2026-12-01.1", "pipelines/terraform.yaml", "2026-12-01.1")},
			after:    map[string]project{appDesiredState: on("terraform-app", "2026-12-01.1", "pipelines/terraform.yaml", "2026-12-31.1")},
			wantErrs: []string{appDesiredState + " for dev, failed to read its pipelines component from ", " at 2026-12-31.1"},
		},
		{
			name: "its root's tag isn't there, and another in its stack could be waiting for it",
			before: map[string]project{
				cluster: on("terraform-app", "2026-12-01.1", "pipelines/stack.yaml", "2026-12-01.1"),
				service: on("terraform-app", "2026-12-01.1", "pipelines/stack.yaml", "2026-12-01.1"),
			},
			after: map[string]project{
				cluster: on("terraform-app", "2026-12-31.1", "pipelines/stack.yaml", "2026-12-01.1"),
				service: on("terraform-app", "2026-12-01.2", "pipelines/stack.yaml", "2026-12-01.1"),
			},
			wantErrs: []string{cluster + " for dev, node example_stack_cluster_deploy_dev", "example_stack_service_deploy_dev, something else in pipelines/stack.yaml"},
		},
		{
			name:     "its desired state can't be read",
			before:   map[string]project{appDesiredState: on("terraform-app", "2026-12-01.1", "pipelines/terraform.yaml", "2026-12-01.1")},
			after:    map[string]project{appDesiredState: {root: "terraform-app", rootTag: "2026-12-01.2", isBroken: true}},
			wantErrs: []string{appDesiredState + ", failed to load desired state"},
		},
		{
			name: "two versions of its stack wait for each other",
			before: map[string]project{
				cluster: on("terraform-app", "2026-12-01.1", "pipelines/stack.yaml", "2026-12-02.1"),
				service: on("terraform-app", "2026-12-01.1", "pipelines/stack.yaml", "2026-12-01.1"),
			},
			after: map[string]project{
				cluster: on("terraform-app", "2026-12-01.2", "pipelines/stack.yaml", "2026-12-02.1"),
				service: on("terraform-app", "2026-12-01.2", "pipelines/stack.yaml", "2026-12-01.1"),
			},
			wantErrs: []string{"example_stack_cluster_deploy_dev, there's a dependency loop", "example_stack_service_deploy_dev, there's a dependency loop"},
		},
		{
			name: "another project's run would have its name",
			before: map[string]project{
				appDesiredState:                        on("terraform-app", "2026-12-01.1", "pipelines/terraform.yaml", "2026-12-01.1"),
				"example/app_deploy/desiredstate.yaml": on("terraform-app", "2026-12-01.1", "pipelines/terraform.yaml", "2026-12-01.1"),
			},
			after: map[string]project{
				appDesiredState:                        on("terraform-app", "2026-12-01.2", "pipelines/terraform.yaml", "2026-12-01.1"),
				"example/app_deploy/desiredstate.yaml": on("terraform-app", "2026-12-01.2", "pipelines/terraform.yaml", "2026-12-01.1"),
			},
			wantErrs: []string{appDesiredState + " and example/app_deploy/desiredstate.yaml would both run as example_app_deploy_dev"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Given: a commit that changes a project that can't run and one that can
			fake := newFakeBitbucket(t)
			repos := newTriggerRepos(t)
			tc.before[botDesiredState] = on("terraform-bot", "2026-12-01.1", "pipelines/terraform.yaml", "2026-12-01.1")
			tc.after[botDesiredState] = on("terraform-bot", "2026-12-01.2", "pipelines/terraform.yaml", "2026-12-01.1")
			repos.commit(t, tc.before)
			repos.commit(t, tc.after)

			// When: it triggers
			output, _, err := triggerCommand(t, repos.desiredStates, "-A")

			// Then: the one that can run does, and nothing else starts
			if got, want := startedNames(fake), []string{"example_bot_deploy_dev"}; !reflect.DeepEqual(got, want) {
				t.Fatalf("expected runs %v, got %v", want, got)
			}

			// Then: what's wrong was shown before anything started, and fails the command
			for _, want := range tc.wantErrs {
				if err == nil || !strings.Contains(err.Error(), want) || !strings.Contains(output.String(), want) {
					t.Fatalf("expected %q to be shown and fail it, got %v and\n%s", want, err, output.String())
				}
			}
		})
	}
}
