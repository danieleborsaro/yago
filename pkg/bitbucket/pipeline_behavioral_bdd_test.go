package bitbucket

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"

	"github.com/danieleborsaro/yago/internal/utils/logging"
	"github.com/danieleborsaro/yago/pkg/pipeline"
)

type BehavioralContract struct {
	Behavior        string
	CurrentImpl     string
	ExpectedOutcome string
	Rationale       string
}

const terraformTemplate = `
- step:
    name: plan $NODE $ENVIRONMENT
    oidc: true
    script:
      - yago tf plan -d "$DESIREDSTATE" -e "$ENVIRONMENT"
- step:
    name: apply $NODE $ENVIRONMENT
    oidc: true
    script:
      - yago tf provision -d "$DESIREDSTATE" -e "$ENVIRONMENT"
`

const deployTemplate = `
- step:
    name: deploy $ENVIRONMENT
    script:
      - yago tf provision -d "$DESIREDSTATE" -e "$ENVIRONMENT"
`

const smokeTestTemplate = `
- step:
    name: Smoke test
    script:
      - curl -fsS "$URL"
`

const examplePipeline = `---
schema: 1.0.0
namespace: yago
kind: Pipeline
pipeline:
  nodes:
    cluster:
      desiredstate: example/app/cluster/deploy/desiredstate.yaml
      steps:
        - template: templates/terraform.yaml
    waf:
      desiredstate: example/app/waf/deploy/desiredstate.yaml
      depends_on: [cluster]
      steps:
        - template: templates/terraform.yaml
    service:
      desiredstate: example/app/service/deploy/desiredstate.yaml
      depends_on: [cluster]
      steps:
        - template: templates/terraform.yaml
        - template: templates/liveness.yaml
          if: project_properties_env.infra_environment == "production"
    smoke_test:
      depends_on: [service, waf]
      inputs:
        URL: https://app.example.com/health
      steps:
        - template: templates/smoke-test.yaml
`

func manyEnvironments(count int) []string {
	environments := make([]string, 0, count)
	for i := range count {
		environments = append(environments, fmt.Sprintf("env%d", i+1))
	}
	return environments
}

func stepTemplate(name string) string {
	return "- step:\n    name: " + name + " $NODE $ENVIRONMENT\n    script:\n      - echo " + name + "\n"
}

func writeFiles(t *testing.T, root string, files map[string]string) {
	t.Helper()
	for path, content := range files {
		fullPath := filepath.Join(root, path)
		if err := os.MkdirAll(filepath.Dir(fullPath), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(fullPath, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

func loadTestTemplate(t *testing.T, content string) []map[string]any {
	t.Helper()
	dir := t.TempDir()
	writeFiles(t, dir, map[string]string{"template.yaml": content})
	template, err := LoadTemplate(filepath.Join(dir, "template.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	return template
}

func captureLogs(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buffer bytes.Buffer
	logging.SetOutput(&buffer)
	t.Cleanup(func() { logging.SetOutput(os.Stderr) })
	return &buffer
}

func runGit(t *testing.T, dir string, args ...string) {
	t.Helper()
	settings := []string{
		"-c", "user.name=yago", "-c", "user.email=yago@example.com", "-c", "init.defaultBranch=main",
		"-c", "commit.gpgSign=false", "-c", "tag.gpgSign=false",
	}
	cmd := exec.Command("git", append(settings, args...)...)
	cmd.Dir = dir
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, output)
	}
}

func readRendered(t *testing.T, path string) map[string]any {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var rendered map[string]any
	if err := yaml.Unmarshal(data, &rendered); err != nil {
		t.Fatal(err)
	}
	return rendered
}

// both sides go through YAML so the comparison doesn't trip over Go types
func requireYAML(t *testing.T, got map[string]any, want string) {
	t.Helper()
	gotData, err := yaml.Marshal(got)
	if err != nil {
		t.Fatal(err)
	}
	var gotValue, wantValue any
	if err := yaml.Unmarshal(gotData, &gotValue); err != nil {
		t.Fatal(err)
	}
	if err := yaml.Unmarshal([]byte(want), &wantValue); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(gotValue, wantValue) {
		t.Fatalf("rendered pipeline doesn't match\ngot:\n%s\nwant:\n%s", gotData, want)
	}
}

// one line per item of a rendered pipeline, so a test reads the shape at a glance
func layout(t *testing.T, rendered map[string]any, name string) []string {
	t.Helper()
	items := rendered["pipelines"].(map[string]any)["custom"].(map[string]any)[name].([]any)
	lines := make([]string, 0, len(items))
	for _, item := range items {
		entry := item.(map[string]any)
		if parallel, ok := entry["parallel"].([]any); ok {
			names := make([]string, 0, len(parallel))
			for _, nested := range parallel {
				names = append(names, nested.(map[string]any)["step"].(map[string]any)["name"].(string))
			}
			lines = append(lines, "parallel: "+strings.Join(names, ", "))
			continue
		}
		step := entry["step"].(map[string]any)
		prefix := "step: "
		if step["trigger"] == "manual" {
			prefix = "manual: "
		}
		lines = append(lines, prefix+step["name"].(string))
	}
	return lines
}

func writeConfigurationRepo(t *testing.T, desiredStates ...string) string {
	t.Helper()
	// what yago clones lands in the test's own temp directory
	t.Setenv("TMPDIR", t.TempDir())
	repo := t.TempDir()
	files := map[string]string{}
	for _, path := range desiredStates {
		dir := strings.TrimSuffix(path, "desiredstate.yaml")
		files[dir+"configuration.yaml"] = "---\nschema: 2.0.0\nnamespace: yago\nkind: Configuration\nconfiguration:\n  meta:\n    parts:\n      self: " +
			dir + "configuration.yaml\n  wrappers:\n    terraform:\n      parts:\n        terraform: " + dir + "terraform.yaml\n"
		files[dir+"terraform.yaml"] = "---\nproject_properties_eco:\n  aws_account_id: '123456789012'\nproject_properties_env:\n  infra_environment: development\n"
	}
	writeFiles(t, repo, files)
	runGit(t, repo, "init", "--quiet")
	runGit(t, repo, "add", ".")
	runGit(t, repo, "commit", "--quiet", "-m", "configurations")
	return repo
}

func desiredStateFixture(path, componentURL, tag, configurations string, environments ...string) string {
	var fixture strings.Builder
	fixture.WriteString("---\nschema: 2.0.0\nnamespace: yago\nkind: DesiredState\ndesiredstate:\n")
	fixture.WriteString("  meta:\n    repo:\n      git:\n        url: git@bitbucket.org:example/desiredstates.git\n        branch: main\n        tag: ''\n")
	fixture.WriteString("    parts:\n      self: " + path + "\n")
	if componentURL != "" {
		fixture.WriteString("  components:\n    terraform:\n      git:\n        url: " + componentURL + "\n        branch: ''\n        tag: !!str " + tag + "\n        path: .\n")
	}
	fixture.WriteString("  configuration:\n")
	for _, environment := range environments {
		fixture.WriteString("    " + environment + ":\n      terraform:\n        git:\n          url: " + configurations + "\n          branch: main\n          tag: ''\n")
		fixture.WriteString("          path: " + strings.TrimSuffix(path, "desiredstate.yaml") + "configuration.yaml\n")
	}
	return fixture.String()
}

// the 1.0.0 layout, environments under content with each wrapper's configuration as the repository itself
func legacyDesiredStateFixture(path, configurations string, environments ...string) string {
	var fixture strings.Builder
	fixture.WriteString("---\nschema: 1.0.0\nnamespace: yago\nkind: DesiredState\ndesiredstate:\n")
	fixture.WriteString("  meta:\n    repo:\n      url: git@bitbucket.org:example/desiredstates.git\n      branch: main\n      tag: ''\n")
	fixture.WriteString("    parts:\n      self: " + path + "\n")
	fixture.WriteString("  content:\n    components:\n      sourcecode:\n        terraform:\n          url: git@bitbucket.org:example/terraform-legacy.git\n")
	fixture.WriteString("          branch: ''\n          tag: !!str 2026-12-01.1\n          path: .\n      artifacts: {}\n      tools: {}\n")
	fixture.WriteString("    environments:\n")
	for _, environment := range environments {
		fixture.WriteString("      " + environment + ":\n        configurations:\n          terraform:\n            url: " + configurations + "\n")
		fixture.WriteString("            branch: main\n            tag: ''\n            path: " + strings.TrimSuffix(path, "desiredstate.yaml") + "configuration.yaml\n")
	}
	return fixture.String()
}

func writeLegacyConfigurationRepo(t *testing.T, desiredState string) string {
	t.Helper()
	t.Setenv("TMPDIR", t.TempDir())
	repo := t.TempDir()
	dir := strings.TrimSuffix(desiredState, "desiredstate.yaml")
	writeFiles(t, repo, map[string]string{
		dir + "configuration.yaml": "---\nschema: 1.0.0\nnamespace: yago\nkind: Configuration\nconfiguration:\n  meta:\n    parts:\n      self: " +
			dir + "configuration.yaml\n  content:\n    wrappers:\n      terraform:\n        parts:\n          self: " + dir + "terraform.yaml\n",
		dir + "terraform.yaml": "---\nproject_properties_eco:\n  aws_account_id: '210987654321'\n",
	})
	runGit(t, repo, "init", "--quiet")
	runGit(t, repo, "add", ".")
	runGit(t, repo, "commit", "--quiet", "-m", "configurations")
	return repo
}

// a configuration with only a docker wrapper, naming the image, as an image's build would have
func writeDockerConfigurationRepo(t *testing.T, desiredState string) string {
	t.Helper()
	t.Setenv("TMPDIR", t.TempDir())
	repo := t.TempDir()
	dir := strings.TrimSuffix(desiredState, "desiredstate.yaml")
	writeFiles(t, repo, map[string]string{
		dir + "configuration.yaml": "---\nschema: 2.0.0\nnamespace: yago\nkind: Configuration\nconfiguration:\n  meta:\n    parts:\n      self: " +
			dir + "configuration.yaml\n  wrappers:\n    docker:\n      parts:\n        docker: " + dir + "docker.yaml\n",
		dir + "docker.yaml": "---\nimage_name: example-image\n",
	})
	runGit(t, repo, "init", "--quiet")
	runGit(t, repo, "add", ".")
	runGit(t, repo, "commit", "--quiet", "-m", "configurations")
	return repo
}

// an image's desired state pinning its docker repository, with a docker configuration for billing, and a pipeline
// whose one node builds the image in whichever of the desired state's repositories component names
func writeImageFixture(t *testing.T, component string) (string, string) {
	t.Helper()
	path := "example/image/build/desiredstate.yaml"
	configurations := writeDockerConfigurationRepo(t, path)
	desiredStates := t.TempDir()
	fixture := desiredStateFixture(path, "git@bitbucket.org:example/docker-image.git", "2026-12-01.1", configurations, "billing")
	writeFiles(t, desiredStates, map[string]string{path: strings.ReplaceAll(fixture, " terraform:\n", " docker:\n")})
	node := "    image:\n      desiredstate: " + path + "\n"
	if component != "" {
		node += "      component: " + component + "\n"
	}
	pipelines := t.TempDir()
	writeFiles(t, pipelines, map[string]string{
		"pipeline.yaml":        "---\nschema: 1.0.0\nnamespace: yago\nkind: Pipeline\npipeline:\n  nodes:\n" + node + "      values:\n        IMAGE: image_name\n      steps:\n        - template: templates/build.yaml\n",
		"templates/build.yaml": stepTemplate("build"),
	})
	return pipelines, desiredStates
}

func writeExampleDesiredStates(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	nodes := []string{"cluster", "waf", "service"}
	paths := make([]string, 0, len(nodes))
	for _, node := range nodes {
		paths = append(paths, "example/app/"+node+"/deploy/desiredstate.yaml")
	}
	configurations := writeConfigurationRepo(t, paths...)
	files := map[string]string{}
	for i, node := range nodes {
		files[paths[i]] = desiredStateFixture(paths[i], "git@bitbucket.org:example/terraform-"+node+".git", "2026-12-01.1", configurations, "dev", "prod")
	}
	writeFiles(t, root, files)
	return root
}

func TestRender_RunsEachTemplateStepOncePerEnvironment_BehavioralBDD(t *testing.T) {
	contract := BehavioralContract{
		Behavior:        "A node with a desired state runs every step of its template once per environment",
		CurrentImpl:     "Render copies each template step per environment, fills in the name, exports the node's values at the top of the script and locks the desired state in that environment",
		ExpectedOutcome: "The template's steps in order, each environment's copy carrying its own exports and concurrency group",
		Rationale:       "Templates stay plain Bitbucket steps that someone can read, the only thing yago adds is what changes per environment",
	}
	t.Logf("BEHAVIORAL CONTRACT: %s", contract.Behavior)

	// Given: the cluster node, its plan and apply template, and two environments
	node := pipeline.Node{Steps: []pipeline.Step{{Template: "templates/terraform.yaml"}}, DesiredState: "example/app/cluster/deploy/desiredstate.yaml"}
	template := loadTestTemplate(t, terraformTemplate)

	// When: it's rendered for dev and prod
	rendered, err := Render("cluster", node, [][]map[string]any{template}, []string{"dev", "prod"}, nil)
	if err != nil {
		t.Fatal(err)
	}

	// Then: the custom pipeline takes the node's name, and every environment plans before any of them applies,
	// one at a time as nothing asked for more
	requireYAML(t, rendered, `
pipelines:
  custom:
    cluster:
      - step:
          name: plan cluster dev
          oidc: true
          concurrency-group: example-app-cluster-deploy-dev
          script:
            - export DESIREDSTATE='example/app/cluster/deploy/desiredstate.yaml' ENVIRONMENT='dev' NODE='cluster'
            - yago tf plan -d "$DESIREDSTATE" -e "$ENVIRONMENT"
      - step:
          name: plan cluster prod
          oidc: true
          concurrency-group: example-app-cluster-deploy-prod
          script:
            - export DESIREDSTATE='example/app/cluster/deploy/desiredstate.yaml' ENVIRONMENT='prod' NODE='cluster'
            - yago tf plan -d "$DESIREDSTATE" -e "$ENVIRONMENT"
      - step:
          name: apply cluster dev
          oidc: true
          concurrency-group: example-app-cluster-deploy-dev
          script:
            - export DESIREDSTATE='example/app/cluster/deploy/desiredstate.yaml' ENVIRONMENT='dev' NODE='cluster'
            - yago tf provision -d "$DESIREDSTATE" -e "$ENVIRONMENT"
      - step:
          name: apply cluster prod
          oidc: true
          concurrency-group: example-app-cluster-deploy-prod
          script:
            - export DESIREDSTATE='example/app/cluster/deploy/desiredstate.yaml' ENVIRONMENT='prod' NODE='cluster'
            - yago tf provision -d "$DESIREDSTATE" -e "$ENVIRONMENT"
`)

	// Then: the template itself is left as it was, ready for the next node
	if script := template[0]["script"].([]any); len(script) != 1 {
		t.Fatalf("expected the template's script untouched, got %v", script)
	}
}

func TestRender_StepConcurrencyRunsEnvironmentsSideBySide_BehavioralBDD(t *testing.T) {
	contract := BehavioralContract{
		Behavior:        "step_concurrency sets how many environments run each step side by side",
		CurrentImpl:     "Render cuts each step's environment copies into parallel groups of step_concurrency, a group of one is a plain step",
		ExpectedOutcome: "Five environments at two at a time give two parallel groups and then a step on its own",
		Rationale:       "A desired state with many accounts shouldn't take one account at a time, nor hit every account at once",
	}
	t.Logf("BEHAVIORAL CONTRACT: %s", contract.Behavior)

	// Given: a node with five environments that can run two at a time
	node := pipeline.Node{Steps: []pipeline.Step{{Template: "templates/deploy.yaml"}}, DesiredState: "example/app/deploy/desiredstate.yaml", StepConcurrency: 2}
	template := loadTestTemplate(t, deployTemplate)

	// When: it's rendered
	rendered, err := Render("app", node, [][]map[string]any{template}, []string{"one", "two", "three", "four", "five"}, nil)
	if err != nil {
		t.Fatal(err)
	}

	// Then: the environments go in pairs, in the order they were given
	want := []string{
		"parallel: deploy one, deploy two",
		"parallel: deploy three, deploy four",
		"step: deploy five",
	}
	if got := layout(t, rendered, "app"); !reflect.DeepEqual(got, want) {
		t.Fatalf("expected %v, got %v", want, got)
	}
}

func TestRender_ApprovalHoldsACallBack_BehavioralBDD(t *testing.T) {
	contract := BehavioralContract{
		Behavior:        "A call whose approval holds in an environment waits for someone before its first step there",
		CurrentImpl:     "Render makes the call's first step manual where its approval condition holds against that environment's configuration, and puts it after everything that doesn't wait",
		ExpectedOutcome: "Every environment plans, the others apply, and prod's apply waits for someone to run it",
		Rationale:       "Whoever approves should have seen the plan first, and the environments that don't need anyone shouldn't wait for them",
	}
	t.Logf("BEHAVIORAL CONTRACT: %s", contract.Behavior)

	// Given: a node whose apply needs approval in production, and prod the only production environment
	node := pipeline.Node{
		Steps: []pipeline.Step{
			{Template: "templates/plan.yaml"},
			{Template: "templates/apply.yaml", Approval: `tier == "production"`},
		},
		DesiredState:    "example/app/service/deploy/desiredstate.yaml",
		StepConcurrency: 3,
	}
	templates := [][]map[string]any{loadTestTemplate(t, stepTemplate("plan")), loadTestTemplate(t, stepTemplate("apply"))}
	values := map[string]map[string]string{"dev": {"tier": "development"}, "uat": {"tier": "development"}, "prod": {"tier": "production"}}

	// When: it's rendered for dev, uat and prod
	rendered, err := Render("service", node, templates, []string{"dev", "uat", "prod"}, values)
	if err != nil {
		t.Fatal(err)
	}

	// Then: prod plans with the others, and only its apply is manual, after the rest
	want := []string{
		"parallel: plan service dev, plan service uat, plan service prod",
		"parallel: apply service dev, apply service uat",
		"manual: apply service prod",
	}
	if got := layout(t, rendered, "service"); !reflect.DeepEqual(got, want) {
		t.Fatalf("expected %v, got %v", want, got)
	}
}

func TestRender_IfLeavesACallOutWhereItIsFalse_BehavioralBDD(t *testing.T) {
	contract := BehavioralContract{
		Behavior:        "A call with an if runs only in the environments whose configuration makes it true",
		CurrentImpl:     "Render checks each call's if against every environment's values, leaves the call out where it's false, and moves everything after an environment's approval behind every step that doesn't wait",
		ExpectedOutcome: "dev plans, applies and smoke tests, and prod does the same after its approval and then runs its liveness test",
		Rationale:       "Production can do more than dev without a second pipeline, and dev never waits behind prod's approval",
	}
	t.Logf("BEHAVIORAL CONTRACT: %s", contract.Behavior)

	// Given: plan, apply waiting for approval in production, a smoke test everywhere and a liveness test only in production
	node := pipeline.Node{
		Steps: []pipeline.Step{
			{Template: "templates/plan.yaml"},
			{Template: "templates/apply.yaml", Approval: `tier == "production"`},
			{Template: "templates/smoke.yaml"},
			{Template: "templates/liveness.yaml", If: `tier == "production" || region == "us-east-1" && tier == "preproduction"`},
		},
		DesiredState: "example/app/service/deploy/desiredstate.yaml",
	}
	templates := make([][]map[string]any, 0, len(node.Steps))
	for _, name := range []string{"plan", "apply", "smoke", "liveness"} {
		templates = append(templates, loadTestTemplate(t, stepTemplate(name)))
	}
	values := map[string]map[string]string{
		"dev":  {"tier": "development", "region": "us-east-1"},
		"prod": {"tier": "production", "region": "eu-west-1"},
	}

	t.Run("each environment gets what applies to it", func(t *testing.T) {
		// When: it's rendered for dev and prod
		rendered, err := Render("service", node, templates, []string{"dev", "prod"}, values)
		if err != nil {
			t.Fatal(err)
		}

		// Then: dev finishes before prod's approval, and only prod runs the liveness test
		want := []string{
			"step: plan service dev",
			"step: plan service prod",
			"step: apply service dev",
			"step: smoke service dev",
			"manual: apply service prod",
			"step: smoke service prod",
			"step: liveness service prod",
		}
		if got := layout(t, rendered, "service"); !reflect.DeepEqual(got, want) {
			t.Fatalf("expected %v, got %v", want, got)
		}

		// and what a condition reads isn't exported
		if data, _ := yaml.Marshal(rendered); strings.Contains(string(data), "tier=") || strings.Contains(string(data), "region=") {
			t.Fatalf("expected the condition's values to stay out of the steps, got\n%s", data)
		}
	})

	t.Run("refuses a condition it has no value for", func(t *testing.T) {
		// When: it's rendered without prod's region
		_, err := Render("service", node, templates, []string{"prod"}, map[string]map[string]string{"prod": {"tier": "production"}})

		// Then: it fails naming the value
		if err == nil || !strings.Contains(err.Error(), "has no value region for prod") {
			t.Fatalf("expected an error naming the missing value, got %v", err)
		}
	})

	t.Run("refuses a node left with nothing to run", func(t *testing.T) {
		// Given: a node whose only call is the liveness test
		onlyLiveness := node
		onlyLiveness.Steps = node.Steps[3:]

		// When: it's rendered for dev, where the liveness test doesn't apply
		_, err := Render("service", onlyLiveness, templates[3:], []string{"dev"}, values)

		// Then: it says so, rather than posting an empty pipeline
		if !errors.Is(err, errNothingToRun) {
			t.Fatalf("expected the error saying there's nothing to run, got %v", err)
		}
	})
}

func TestRender_FillsInOnlyTheNamesItSets_BehavioralBDD(t *testing.T) {
	contract := BehavioralContract{
		Behavior:        "A step's name gets the node and the environment filled in, and nothing that only starts the same way",
		CurrentImpl:     "renderStep expands NODE and ENVIRONMENT with os.Expand and leaves every other name as it's written",
		ExpectedOutcome: "$NODE_NAME and $ENVIRONMENTS stay as they are",
		Rationale:       "A step name can mention other variables, and a half replaced one reads as nonsense in Bitbucket",
	}
	t.Logf("BEHAVIORAL CONTRACT: %s", contract.Behavior)

	// Given: a step named with yago's names next to longer ones that start the same way
	node := pipeline.Node{Steps: []pipeline.Step{{Template: "templates/deploy.yaml"}}, DesiredState: "example/app/deploy/desiredstate.yaml"}
	template := loadTestTemplate(t, "- step:\n    name: ${NODE} $NODE_NAME in $ENVIRONMENT for $ENVIRONMENTS\n    script:\n      - make deploy\n")

	// When: it's rendered for dev
	rendered, err := Render("app", node, [][]map[string]any{template}, []string{"dev"}, nil)
	if err != nil {
		t.Fatal(err)
	}

	// Then: only yago's own names are filled in
	if got, want := layout(t, rendered, "app"), []string{"step: app $NODE_NAME in dev for $ENVIRONMENTS"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("expected %v, got %v", want, got)
	}
}

func TestRender_RefusesToStartOnAManualStep_BehavioralBDD(t *testing.T) {
	contract := BehavioralContract{
		Behavior:        "A pipeline that would start on a step waiting for someone is refused",
		CurrentImpl:     "Render checks that the first thing it writes isn't a manual step",
		ExpectedOutcome: "An error naming the node, rather than a run Bitbucket fails as soon as it's posted",
		Rationale:       "Bitbucket can't start a pipeline on a manual step, and the failed run wouldn't say why",
	}
	t.Logf("BEHAVIORAL CONTRACT: %s", contract.Behavior)

	// Given: a node whose only call needs approval in production
	node := pipeline.Node{
		Steps:        []pipeline.Step{{Template: "templates/apply.yaml", Approval: `tier == "production"`}},
		DesiredState: "example/app/service/deploy/desiredstate.yaml",
	}
	templates := [][]map[string]any{loadTestTemplate(t, stepTemplate("apply"))}

	// When: it's rendered for prod alone
	_, err := Render("service", node, templates, []string{"prod"}, map[string]map[string]string{"prod": {"tier": "production"}})

	// Then: it's refused, as Bitbucket would refuse it
	if err == nil || !strings.Contains(err.Error(), "would start on a step that waits for someone") {
		t.Fatalf("expected an error about starting on a manual step, got %v", err)
	}
}

func TestRender_ExportsReachTheAfterScript_BehavioralBDD(t *testing.T) {
	contract := BehavioralContract{
		Behavior:        "A step's after-script gets the same export line as its script",
		CurrentImpl:     "renderStep puts the export line at the top of after-script too when the step has one",
		ExpectedOutcome: "The after-script sees NODE, ENVIRONMENT and the rest",
		Rationale:       "Bitbucket runs after-script in a shell of its own, so what the script exported is gone by then",
	}
	t.Logf("BEHAVIORAL CONTRACT: %s", contract.Behavior)

	// Given: a step with an after-script
	node := pipeline.Node{Steps: []pipeline.Step{{Template: "templates/deploy.yaml"}}, DesiredState: "example/app/deploy/desiredstate.yaml"}
	template := loadTestTemplate(t, "- step:\n    name: deploy\n    script:\n      - make deploy\n    after-script:\n      - ./notify.sh\n")

	// When: it's rendered for dev
	rendered, err := Render("app", node, [][]map[string]any{template}, []string{"dev"}, nil)
	if err != nil {
		t.Fatal(err)
	}

	// Then: the after-script starts with the script's export line
	step := rendered["pipelines"].(map[string]any)["custom"].(map[string]any)["app"].([]any)[0].(map[string]any)["step"].(map[string]any)
	script, afterScript := step["script"].([]any), step["after-script"].([]any)
	if len(afterScript) != 2 || afterScript[0] != script[0] || afterScript[1] != "./notify.sh" {
		t.Fatalf("expected the after-script to start with %v, got %v", script[0], afterScript)
	}
}

func TestRender_ConcurrencyGroupsLockTheDesiredState_BehavioralBDD(t *testing.T) {
	contract := BehavioralContract{
		Behavior:        "Every step locks its desired state, in its environment by default or in every environment",
		CurrentImpl:     "concurrencyGroup names the group after the desired state's directory, adds the environment unless concurrency is per_desiredstate, and cuts long names to Bitbucket's 50 characters with a hash",
		ExpectedOutcome: "Groups apart per environment by default, one group for per_desiredstate, and long names that fit without colliding",
		Rationale:       "Two runs must never touch the same state at once, and a single state like a VPN endpoint can only take one run whatever the environment",
	}
	t.Logf("BEHAVIORAL CONTRACT: %s", contract.Behavior)

	t.Run("by default each environment is its own lock", func(t *testing.T) {
		// Given: a desired state in two environments
		// When: their groups are named
		dev := concurrencyGroup("example/app/deploy/desiredstate.yaml", "dev", false)
		prod := concurrencyGroup("example/app/deploy/desiredstate.yaml", "prod", false)

		// Then: they're apart, so the environments run side by side
		if dev != "example-app-deploy-dev" || prod != "example-app-deploy-prod" {
			t.Fatalf("expected example-app-deploy-dev and example-app-deploy-prod, got %s and %s", dev, prod)
		}
	})

	t.Run("per_desiredstate is one lock for every environment", func(t *testing.T) {
		// Given: a node locked across environments
		node := pipeline.Node{Steps: []pipeline.Step{{Template: "templates/deploy.yaml"}}, DesiredState: "example/vpn/deploy/desiredstate.yaml", Concurrency: "per_desiredstate"}

		// When: it's rendered for two environments
		rendered, err := Render("vpn", node, [][]map[string]any{loadTestTemplate(t, deployTemplate)}, []string{"dev", "prod"}, nil)
		if err != nil {
			t.Fatal(err)
		}

		// Then: both steps share the one group
		items := rendered["pipelines"].(map[string]any)["custom"].(map[string]any)["vpn"].([]any)
		for _, item := range items {
			group := item.(map[string]any)["step"].(map[string]any)["concurrency-group"]
			if group != "example-vpn-deploy" {
				t.Fatalf("expected every step in example-vpn-deploy, got %v", group)
			}
		}
	})

	t.Run("a desired state at the repository's root still gets a lock", func(t *testing.T) {
		// Given: a desired state with no directory of its own, locked across environments
		// When: its group is named
		group := concurrencyGroup("desiredstate.yaml", "dev", true)

		// Then: it's named after the file rather than left empty
		if group != "desiredstate" {
			t.Fatalf("expected desiredstate, got %q", group)
		}
	})

	t.Run("a long name is cut to fit and keeps a hash of the whole", func(t *testing.T) {
		// Given: a desired state deep enough to overflow Bitbucket's limit
		desiredState := "example/a-rather-long-project-name/with-a-long-component/deploy/desiredstate.yaml"

		// When: its groups are named for two environments
		first := concurrencyGroup(desiredState, "development", false)
		second := concurrencyGroup(desiredState, "preproduction", false)

		// Then: both fit, end in a hash and still differ
		hashed := regexp.MustCompile(`^[a-z0-9-]+-[0-9a-f]{8}$`)
		for _, group := range []string{first, second} {
			if len(group) > maxConcurrencyGroupLength || !hashed.MatchString(group) {
				t.Fatalf("expected a hashed group of at most %d characters, got %s (%d)", maxConcurrencyGroupLength, group, len(group))
			}
		}
		if first == second {
			t.Fatalf("expected two environments to keep two locks, both got %s", first)
		}
	})
}

func TestRender_NodeWithoutDesiredStateRunsOnce_BehavioralBDD(t *testing.T) {
	contract := BehavioralContract{
		Behavior:        "A node without a desired state runs its template once with its inputs",
		CurrentImpl:     "Render copies the template as it is and exports NODE and the node's inputs, shell quoted, at the top of each script",
		ExpectedOutcome: "One step, no environment and no lock, with every input exported",
		Rationale:       "Steps like a smoke test belong to the stack rather than an environment, and an input with a quote in it mustn't break the script",
	}
	t.Logf("BEHAVIORAL CONTRACT: %s", contract.Behavior)

	// Given: a smoke test node with inputs, one with a quote in it
	node := pipeline.Node{
		Steps:  []pipeline.Step{{Template: "templates/smoke-test.yaml"}},
		Inputs: map[string]any{"URL": "https://app.example.com/it's-up", "RETRIES": float64(3)},
	}

	// When: it's rendered, with environments that don't apply to it
	rendered, err := Render("smoke_test", node, [][]map[string]any{loadTestTemplate(t, smokeTestTemplate)}, []string{"dev"}, nil)
	if err != nil {
		t.Fatal(err)
	}

	// Then: it runs once, its inputs exported and the quote kept safe
	requireYAML(t, rendered, `
pipelines:
  custom:
    smoke_test:
      - step:
          name: Smoke test
          script:
            - export NODE='smoke_test' RETRIES='3' URL='https://app.example.com/it'\''s-up'
            - curl -fsS "$URL"
`)
}

func TestRender_RefusesWhatItCantRenderSafely_BehavioralBDD(t *testing.T) {
	contract := BehavioralContract{
		Behavior:        "Rendering stops on templates and inputs it can't turn into a sound pipeline",
		CurrentImpl:     "LoadTemplate takes only a list of steps with scripts, Render needs environments for a desired state node, each given once, and owns the concurrency group",
		ExpectedOutcome: "An error naming the problem, and nothing rendered",
		Rationale:       "A half right pipeline would deploy the wrong things or skip a lock, so it's better not to write one",
	}
	t.Logf("BEHAVIORAL CONTRACT: %s", contract.Behavior)

	desiredStateNode := pipeline.Node{Steps: []pipeline.Step{{Template: "templates/deploy.yaml"}}, DesiredState: "example/app/deploy/desiredstate.yaml"}
	for _, tc := range []struct {
		name         string
		template     string
		environments []string
		wantErr      string
	}{
		{name: "a desired state node with no environments", template: deployTemplate,
			wantErr: "needs at least one environment"},
		{name: "an environment given twice", template: deployTemplate, environments: []string{"dev", "dev"},
			wantErr: "environment dev is given twice"},
		{name: "a template that sets its own lock", environments: []string{"dev"},
			template: "- step:\n    concurrency-group: mine\n    script:\n      - make deploy\n",
			wantErr:  "sets concurrency-group, yago sets that"},
		{name: "a template that sets its own trigger", environments: []string{"dev", "prod"},
			template: "- step:\n    trigger: manual\n    script:\n      - make deploy\n",
			wantErr:  "sets trigger, yago sets that from the step's approval"},
		{name: "a parallel group in a template", environments: []string{"dev"},
			template: "- parallel:\n    - step:\n        script:\n          - make deploy\n",
			wantErr:  "isn't a step"},
		{name: "a step with no script", environments: []string{"dev"},
			template: "- step:\n    name: deploy\n",
			wantErr:  "has no script"},
		{name: "an empty template", environments: []string{"dev"}, template: "[]\n",
			wantErr: "has no steps"},
		{name: "more steps than Bitbucket allows", template: deployTemplate, environments: manyEnvironments(101),
			wantErr: "would run 101 steps, more than the 100 Bitbucket allows in a pipeline"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Given: the template and environments
			dir := t.TempDir()
			writeFiles(t, dir, map[string]string{"template.yaml": tc.template})

			// When: it's loaded and rendered
			template, err := LoadTemplate(filepath.Join(dir, "template.yaml"))
			if err == nil {
				_, err = Render("app", desiredStateNode, [][]map[string]any{template}, tc.environments, nil)
			}

			// Then: it fails naming the problem
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("expected an error containing %q, got %v", tc.wantErr, err)
			}
		})
	}
}

func TestRender_ExportsEachEnvironmentsValues_BehavioralBDD(t *testing.T) {
	contract := BehavioralContract{
		Behavior:        "A node's values and its account are exported on each environment's steps, next to what yago sets",
		CurrentImpl:     "Render hands each environment's copy of a step that environment's values, and exports puts them and the account in the line at the top of the script",
		ExpectedOutcome: "Each environment's steps carry its own account and role, the account without the node asking for it",
		Rationale:       "What differs per account, like the role a run assumes, has to reach the step that runs in that account and no other",
	}
	t.Logf("BEHAVIORAL CONTRACT: %s", contract.Behavior)

	// Given: a node with a role read per environment, and the account yago reads for each environment itself
	node := pipeline.Node{
		Steps:        []pipeline.Step{{Template: "templates/deploy.yaml"}},
		DesiredState: "example/app/service/deploy/desiredstate.yaml",
		Values:       map[string]string{"DEPLOY_ROLE": "deploy_role"},
	}
	values := map[string]map[string]string{
		"dev":  {"AWS_ACCOUNT_ID": "123456789012", "DEPLOY_ROLE": "arn:aws:iam::123456789012:role/deploy"},
		"prod": {"AWS_ACCOUNT_ID": "210987654321", "DEPLOY_ROLE": "arn:aws:iam::210987654321:role/deploy"},
	}

	// When: it's rendered for dev and prod
	rendered, err := Render("service", node, [][]map[string]any{loadTestTemplate(t, deployTemplate)}, []string{"dev", "prod"}, values)
	if err != nil {
		t.Fatal(err)
	}

	// Then: each environment's step exports its own account and role
	requireYAML(t, rendered, `
pipelines:
  custom:
    service:
      - step:
          name: deploy dev
          concurrency-group: example-app-service-deploy-dev
          script:
            - export AWS_ACCOUNT_ID='123456789012' DEPLOY_ROLE='arn:aws:iam::123456789012:role/deploy' DESIREDSTATE='example/app/service/deploy/desiredstate.yaml' ENVIRONMENT='dev' NODE='service'
            - yago tf provision -d "$DESIREDSTATE" -e "$ENVIRONMENT"
      - step:
          name: deploy prod
          concurrency-group: example-app-service-deploy-prod
          script:
            - export AWS_ACCOUNT_ID='210987654321' DEPLOY_ROLE='arn:aws:iam::210987654321:role/deploy' DESIREDSTATE='example/app/service/deploy/desiredstate.yaml' ENVIRONMENT='prod' NODE='service'
            - yago tf provision -d "$DESIREDSTATE" -e "$ENVIRONMENT"
`)
}

func TestPipelineCommands_Validate_BehavioralBDD(t *testing.T) {
	contract := BehavioralContract{
		Behavior:        "validate checks a pipeline and shows the order its nodes would start in",
		CurrentImpl:     "validate loads the pipeline with pipeline.LoadDocument and logs its layers",
		ExpectedOutcome: "The log says the pipeline is valid and lists each layer of nodes in order",
		Rationale:       "A pipeline should be checked, and its order seen, before anything runs it",
	}
	t.Logf("BEHAVIORAL CONTRACT: %s", contract.Behavior)

	// Given: the example pipeline, where the waf and the service wait for the cluster, and the smoke test for both
	dir := t.TempDir()
	writeFiles(t, dir, map[string]string{"pipeline.yaml": examplePipeline})
	logs := captureLogs(t)

	// When: it's validated
	cmd := newPipelineCommand()
	cmd.SetArgs([]string{"validate", "-f", filepath.Join(dir, "pipeline.yaml")})
	if err := cmd.Execute(); err != nil {
		t.Fatal(err)
	}

	// Then: the log says it's valid and how it would start
	for _, want := range []string{"is valid, 4 node(s)", "1. cluster", "2. service, waf", "3. smoke_test"} {
		if !strings.Contains(logs.String(), want) {
			t.Fatalf("expected the log to contain %q, got\n%s", want, logs.String())
		}
	}
}

func TestPipelineCommands_Assemble_BehavioralBDD(t *testing.T) {
	contract := BehavioralContract{
		Behavior:        "assemble writes the run each node would start, without running anything",
		CurrentImpl:     "assemble loads the pipeline, renders each node's template from the pipelines repository and writes one file per node, then logs the start order",
		ExpectedOutcome: "One Bitbucket pipeline per node in the save directory and the start order in the log",
		Rationale:       "What yago would post to each repository should be seen and checked before anything posts it",
	}
	t.Logf("BEHAVIORAL CONTRACT: %s", contract.Behavior)

	// Given: a pipelines repository with the example pipeline and its templates, and the nodes' desired states
	repo := t.TempDir()
	writeFiles(t, repo, map[string]string{
		"example/app/pipeline.yaml": examplePipeline,
		"templates/terraform.yaml":  terraformTemplate,
		"templates/smoke-test.yaml": smokeTestTemplate,
		"templates/liveness.yaml":   stepTemplate("liveness"),
	})
	pipelineFile := filepath.Join(repo, "example/app/pipeline.yaml")
	desiredStates := writeExampleDesiredStates(t)

	t.Run("writes one file per node", func(t *testing.T) {
		captureLogs(t)
		save := filepath.Join(t.TempDir(), "out")

		// When: every node is assembled for dev
		cmd := newPipelineCommand()
		cmd.SetArgs([]string{"assemble", "-f", pipelineFile, "-p", repo, "-D", desiredStates, "-e", "dev", "-s", save})
		if err := cmd.Execute(); err != nil {
			t.Fatal(err)
		}

		// Then: each node has its own pipeline, the service's carrying its dev steps and the account its
		// configuration names
		for _, name := range []string{"cluster", "waf", "service", "smoke_test"} {
			if _, err := os.Stat(filepath.Join(save, name+".yaml")); err != nil {
				t.Fatalf("expected %s.yaml to be written: %v", name, err)
			}
		}
		data, err := os.ReadFile(filepath.Join(save, "service.yaml"))
		if err != nil {
			t.Fatal(err)
		}
		var rendered map[string]any
		if err := yaml.Unmarshal(data, &rendered); err != nil {
			t.Fatal(err)
		}
		want := []string{"step: plan service dev", "step: apply service dev"}
		if got := layout(t, rendered, "service"); !reflect.DeepEqual(got, want) {
			t.Fatalf("expected %v, got %v", want, got)
		}
		if !strings.Contains(string(data), "AWS_ACCOUNT_ID='123456789012'") {
			t.Fatalf("expected the service's steps to export its account, got\n%s", data)
		}
	})

	t.Run("refuses a node the pipeline doesn't have", func(t *testing.T) {
		captureLogs(t)

		// When: a missing node is asked for
		cmd := newPipelineCommand()
		cmd.SetArgs([]string{"assemble", "-f", pipelineFile, "-p", repo, "-D", desiredStates, "-n", "missing", "-e", "dev", "-s", t.TempDir()})
		err := cmd.Execute()

		// Then: it fails naming the node
		if err == nil || !strings.Contains(err.Error(), "has no node missing") {
			t.Fatalf("expected an error naming the missing node, got %v", err)
		}
	})

	t.Run("refuses an environment a desired state doesn't have", func(t *testing.T) {
		captureLogs(t)

		// When: the nodes are asked to run in staging, which none of their desired states has
		cmd := newPipelineCommand()
		cmd.SetArgs([]string{"assemble", "-f", pipelineFile, "-p", repo, "-D", desiredStates, "-e", "staging", "-s", t.TempDir()})
		err := cmd.Execute()

		// Then: it fails naming the environment
		if err == nil || !strings.Contains(err.Error(), "has no environment staging") {
			t.Fatalf("expected an error naming the missing environment, got %v", err)
		}
	})

	t.Run("runs a node whose desired state is in the 1.0.0 layout", func(t *testing.T) {
		logs := captureLogs(t)
		save := t.TempDir()

		// Given: a node whose desired state keeps its environments and root under content, as schema 1.0.0 does,
		// with a 1.0.0 configuration for dev
		legacy := "example/legacy/deploy/desiredstate.yaml"
		configurations := writeLegacyConfigurationRepo(t, legacy)
		legacyStates := t.TempDir()
		writeFiles(t, legacyStates, map[string]string{legacy: legacyDesiredStateFixture(legacy, configurations, "dev")})
		writeFiles(t, repo, map[string]string{"example/legacy/pipeline.yaml": "---\nschema: 1.0.0\nnamespace: yago\nkind: Pipeline\npipeline:\n  nodes:\n" +
			"    legacy:\n      desiredstate: " + legacy + "\n      steps:\n        - template: templates/terraform.yaml\n"})

		// When: it's assembled for dev
		cmd := newPipelineCommand()
		cmd.SetArgs([]string{"assemble", "-f", filepath.Join(repo, "example/legacy/pipeline.yaml"), "-p", repo, "-D", legacyStates, "-e", "dev", "-s", save})
		if err := cmd.Execute(); err != nil {
			t.Fatal(err)
		}

		// Then: it runs in dev with dev's account, and in the root under content
		written, err := os.ReadFile(filepath.Join(save, "legacy.yaml"))
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(written), "AWS_ACCOUNT_ID='210987654321'") {
			t.Fatalf("expected dev's account exported, got\n%s", written)
		}
		if !strings.Contains(logs.String(), "runs in example/terraform-legacy at 2026-12-01.1 for dev") {
			t.Fatalf("expected the node to run in the root under content, got\n%s", logs.String())
		}
	})

	t.Run("runs a node in the repository it names, with that repository's configuration", func(t *testing.T) {
		logs := captureLogs(t)
		save := t.TempDir()

		// Given: an image's desired state, and a node that builds it in the desired state's docker repository
		pipelines, imageStates := writeImageFixture(t, "docker")

		// When: it's assembled for billing
		cmd := newPipelineCommand()
		cmd.SetArgs([]string{"assemble", "-f", filepath.Join(pipelines, "pipeline.yaml"), "-p", pipelines, "-D", imageStates, "-e", "billing", "-s", save})
		if err := cmd.Execute(); err != nil {
			t.Fatal(err)
		}

		// Then: it runs in the docker repository at its tag, with the image billing's docker configuration names
		if !strings.Contains(logs.String(), "runs in example/docker-image at 2026-12-01.1 for billing") {
			t.Fatalf("expected the node to run in the docker repository, got\n%s", logs.String())
		}
		written, err := os.ReadFile(filepath.Join(save, "image.yaml"))
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(written), "IMAGE='example-image'") {
			t.Fatalf("expected the image's name exported, got\n%s", written)
		}
	})

	for _, tc := range []struct {
		name      string
		component string
		wantErr   string
	}{
		{
			name:      "refuses a node naming a repository its desired state doesn't pin",
			component: "npm",
			wantErr:   "runs in its desired state's npm repository, which example/image/build/desiredstate.yaml doesn't pin",
		},
		{
			name:    "refuses an environment with no configuration for the repository the node runs in",
			wantErr: "has no terraform configuration for billing",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			captureLogs(t)

			// Given: the image's desired state, and a node that runs somewhere it has nothing for
			pipelines, imageStates := writeImageFixture(t, tc.component)

			// When: it's assembled for billing
			cmd := newPipelineCommand()
			cmd.SetArgs([]string{"assemble", "-f", filepath.Join(pipelines, "pipeline.yaml"), "-p", pipelines, "-D", imageStates, "-e", "billing", "-s", t.TempDir()})
			err := cmd.Execute()

			// Then: it fails saying what's missing
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("expected an error containing %q, got %v", tc.wantErr, err)
			}
		})
	}

	t.Run("leaves out a node with nothing to run in the environments given", func(t *testing.T) {
		logs := captureLogs(t)
		save := t.TempDir()

		// Given: the example pipeline with a node that only runs in production
		writeFiles(t, repo, map[string]string{"example/app/prod-only.yaml": examplePipeline +
			"    prod_check:\n      desiredstate: example/app/cluster/deploy/desiredstate.yaml\n      steps:\n" +
			"        - template: templates/liveness.yaml\n          if: project_properties_env.infra_environment == \"production\"\n"})

		// When: it's assembled for dev
		cmd := newPipelineCommand()
		cmd.SetArgs([]string{"assemble", "-f", filepath.Join(repo, "example/app/prod-only.yaml"), "-p", repo, "-D", desiredStates, "-e", "dev", "-s", save})
		if err := cmd.Execute(); err != nil {
			t.Fatal(err)
		}

		// Then: the production node is left out and the log says so, while the rest are written
		if _, err := os.Stat(filepath.Join(save, "prod_check.yaml")); !os.IsNotExist(err) {
			t.Fatalf("expected no pipeline for prod_check, got %v", err)
		}
		if _, err := os.Stat(filepath.Join(save, "service.yaml")); err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(logs.String(), "Node 'prod_check' has nothing to run in dev, so it's left out") {
			t.Fatalf("expected the log to say prod_check is left out, got\n%s", logs.String())
		}
	})

	t.Run("refuses one configuration file for two environments", func(t *testing.T) {
		captureLogs(t)

		// When: a node is assembled for dev and prod with a configuration file given
		cmd := newPipelineCommand()
		cmd.SetArgs([]string{"assemble", "-f", filepath.Join(repo, "example/app/pipeline.yaml"), "-p", repo, "-D", desiredStates, "-e", "dev", "-e", "prod", "-n", "cluster", "-c", "configuration.yaml", "-s", t.TempDir()})
		err := cmd.Execute()

		// Then: it fails, as the file is only one environment's
		if err == nil || !strings.Contains(err.Error(), "give exactly one environment with it") {
			t.Fatalf("expected an error about the configuration file, got %v", err)
		}
	})
}

func TestPipelineCommands_IncludedNodesRunLikeTheirOwn_BehavioralBDD(t *testing.T) {
	contract := BehavioralContract{
		Behavior:        "A pipeline made of an include validates and assembles, every included node rendered under the include's name",
		CurrentImpl:     "validate and assemble load the pipeline with its includes read from the pipelines repo workdir, then render the unfolded nodes like any other",
		ExpectedOutcome: "One pipeline per included node, in the order the included pipeline gives them",
		Rationale:       "A service deploying the shared ecs way should need nothing more than its desired states",
	}
	t.Logf("BEHAVIORAL CONTRACT: %s", contract.Behavior)

	// Given: a pipelines repository with a reusable ecs pipeline and the example app's pipeline including it
	repo := t.TempDir()
	writeFiles(t, repo, map[string]string{
		"templates/terraform.yaml": terraformTemplate,
		"pipelines/ecs-deploy.yaml": `---
schema: 1.0.0
namespace: yago
kind: Pipeline
pipeline:
  nodes:
    cluster:
      steps:
        - template: templates/terraform.yaml
    waf:
      depends_on: [cluster]
      steps:
        - template: templates/terraform.yaml
    service:
      depends_on: [waf]
      steps:
        - template: templates/terraform.yaml
`,
		"example/app/pipeline.yaml": `---
schema: 1.0.0
namespace: yago
kind: Pipeline
pipeline:
  includes:
    ecs:
      path: pipelines/ecs-deploy.yaml
      desiredstates:
        cluster: example/app/cluster/deploy/desiredstate.yaml
        waf: example/app/waf/deploy/desiredstate.yaml
        service: example/app/service/deploy/desiredstate.yaml
`,
	})
	pipelineFile := filepath.Join(repo, "example/app/pipeline.yaml")
	desiredStates := writeExampleDesiredStates(t)

	t.Run("validates", func(t *testing.T) {
		logs := captureLogs(t)

		// When: it's validated with the pipelines repository
		cmd := newPipelineCommand()
		cmd.SetArgs([]string{"validate", "-f", pipelineFile, "-p", repo})
		if err := cmd.Execute(); err != nil {
			t.Fatal(err)
		}

		// Then: it has the three included nodes, in the included pipeline's order
		for _, want := range []string{"is valid, 3 node(s)", "1. ecs_cluster", "2. ecs_waf", "3. ecs_service"} {
			if !strings.Contains(logs.String(), want) {
				t.Fatalf("expected the log to contain %q, got\n%s", want, logs.String())
			}
		}
	})

	t.Run("assembles a pipeline per included node", func(t *testing.T) {
		logs := captureLogs(t)
		save := t.TempDir()

		// When: it's assembled for dev
		cmd := newPipelineCommand()
		cmd.SetArgs([]string{"assemble", "-f", pipelineFile, "-p", repo, "-D", desiredStates, "-e", "dev", "-s", save})
		if err := cmd.Execute(); err != nil {
			t.Fatal(err)
		}

		// Then: the service runs its plan and apply under its new name
		want := []string{"step: plan ecs_service dev", "step: apply ecs_service dev"}
		if got := layout(t, readRendered(t, filepath.Join(save, "ecs_service.yaml")), "ecs_service"); !reflect.DeepEqual(got, want) {
			t.Fatalf("expected %v, got %v", want, got)
		}

		// Then: the log shows what the service waits for once unfolded, where it runs and the include it came from
		for _, want := range []string{
			"  - ecs_service, after ecs_waf",
			"      runs in example/terraform-service at 2026-12-01.1 for dev",
			"      entry from include ecs (pipelines/ecs-deploy.yaml) in " + pipelineFile,
		} {
			if !strings.Contains(logs.String(), want) {
				t.Fatalf("expected the log to contain %q, got\n%s", want, logs.String())
			}
		}
	})
}

func TestPinnedPipelines_TakeTheExactTagOrBranch_BehavioralBDD(t *testing.T) {
	contract := BehavioralContract{
		Behavior:        "A pin to a tag reads the tag and a pin to a branch reads the branch, even when the two share a name",
		CurrentImpl:     "gitCheckouts clones the whole pipelines repository and checks out refs/tags/<tag> or the remote branch, one clone for each",
		ExpectedOutcome: "The tag's entry for the tag pin and the branch's entry for the branch pin, both from one prepare",
		Rationale:       "git clone --branch takes a branch over a tag of the same name, so a tag pin could quietly run steps and approvals the tag never had",
	}
	t.Logf("BEHAVIORAL CONTRACT: %s", contract.Behavior)

	// Given: a pipelines repository where a tag and a branch are both called release, each giving the node its own template
	t.Setenv("TMPDIR", t.TempDir())
	repo := t.TempDir()
	entry := "---\nschema: 1.0.0\nnamespace: yago\nkind: Pipeline\npipeline:\n  nodes:\n    app:\n      desiredstate: app/desiredstate.yaml\n      steps:\n        - template: "
	runGit(t, repo, "init", "--quiet")
	writeFiles(t, repo, map[string]string{"pipeline.yaml": entry + "tag.yaml\n"})
	runGit(t, repo, "add", ".")
	runGit(t, repo, "commit", "--quiet", "-m", "tagged")
	runGit(t, repo, "tag", "release")
	runGit(t, repo, "checkout", "--quiet", "-b", "release")
	writeFiles(t, repo, map[string]string{"pipeline.yaml": entry + "branch.yaml\n"})
	runGit(t, repo, "commit", "--quiet", "-am", "branched")

	pins, err := newGitCheckouts()
	if err != nil {
		t.Fatal(err)
	}
	defer pins.remove()

	for _, tc := range []struct {
		name string
		pin  pipeline.GitComponent
		want string
	}{
		{name: "the tag", pin: pipeline.GitComponent{URL: repo, Tag: "release", Path: "pipeline.yaml"}, want: "tag.yaml"},
		{name: "the branch", pin: pipeline.GitComponent{URL: repo, Branch: "release", Path: "pipeline.yaml"}, want: "branch.yaml"},
	} {
		t.Run("a pin to "+tc.name, func(t *testing.T) {
			// When: the node's entry is read through the pin
			node, _, err := pins.entry("app", "app/desiredstate.yaml", &tc.pin)
			if err != nil {
				t.Fatal(err)
			}

			// Then: it's the entry at exactly that ref
			if node.Steps[0].Template != tc.want {
				t.Fatalf("expected %s, got %s", tc.want, node.Steps[0].Template)
			}
		})
	}
}

const pinnedPipeline = `---
schema: 1.0.0
namespace: yago
kind: Pipeline
pipeline:
  nodes:
    cluster:
      desiredstate: example/app/cluster/deploy/desiredstate.yaml
      steps:
        - template: templates/deploy.yaml
    service:
      desiredstate: example/app/service/deploy/desiredstate.yaml
      steps:
        - template: templates/deploy.yaml
`

func TestPipelineCommands_NodesComeFromThePipelineTheirDesiredStatePins_BehavioralBDD(t *testing.T) {
	contract := BehavioralContract{
		Behavior:        "A node's entry and template come from the pipeline file its desired state pins, at the pin's tag",
		CurrentImpl:     "prepare clones the desired state's pipelines component at its tag or branch when no pipelines repo workdir is given, takes the node's entry from the pipeline file the pin names and its template from that clone",
		ExpectedOutcome: "The node runs as its pinned tag says rather than as main or the pipeline file given say, a pipelines repo workdir that's given still wins, and a node without a pin keeps its entry and reads its template from the current directory",
		Rationale:       "One desired states commit should say exactly how each node runs, the same way it pins the root and the configuration, and each node can be on its own version",
	}
	t.Logf("BEHAVIORAL CONTRACT: %s", contract.Behavior)

	// Given: a pipelines repository whose tag has the service waiting for the cluster, planning and then waiting for
	// approval in dev, which main and the pipeline file given both leave out, each with its own deploy template
	t.Setenv("TMPDIR", t.TempDir())
	pipelinesRepo := t.TempDir()
	runGit(t, pipelinesRepo, "init", "--quiet")
	writeFiles(t, pipelinesRepo, map[string]string{
		"pipeline.yaml": strings.Replace(pinnedPipeline,
			"      desiredstate: example/app/service/deploy/desiredstate.yaml\n      steps:\n        - template: templates/deploy.yaml\n",
			"      desiredstate: example/app/service/deploy/desiredstate.yaml\n      depends_on: [cluster]\n      steps:\n"+
				"        - template: templates/plan.yaml\n        - template: templates/deploy.yaml\n"+
				"          approval: project_properties_env.infra_environment == \"development\"\n", 1),
		"templates/plan.yaml":   "- step:\n    name: tagged plan $ENVIRONMENT\n    script:\n      - echo plan\n",
		"templates/deploy.yaml": strings.Replace(deployTemplate, "deploy", "tagged deploy", 1),
	})
	runGit(t, pipelinesRepo, "add", ".")
	runGit(t, pipelinesRepo, "commit", "--quiet", "-m", "tagged pipeline")
	runGit(t, pipelinesRepo, "tag", "2026-12-01.1")
	writeFiles(t, pipelinesRepo, map[string]string{
		"pipeline.yaml":         pinnedPipeline,
		"templates/deploy.yaml": strings.Replace(deployTemplate, "deploy", "untagged deploy", 1),
	})
	runGit(t, pipelinesRepo, "commit", "--quiet", "-am", "pipeline on main")
	pipelineFile := filepath.Join(t.TempDir(), "pipeline.yaml")
	writeFiles(t, filepath.Dir(pipelineFile), map[string]string{"pipeline.yaml": pinnedPipeline})

	// and the service's desired state pinning that pipeline file at the tag, the cluster's pinning nothing
	cluster := "example/app/cluster/deploy/desiredstate.yaml"
	service := "example/app/service/deploy/desiredstate.yaml"
	pin := "    pipelines:\n      git:\n        url: " + pipelinesRepo + "\n        branch: ''\n        tag: !!str 2026-12-01.1\n        path: pipeline.yaml\n"
	configurations := writeConfigurationRepo(t, cluster, service)
	desiredStates := t.TempDir()
	writeFiles(t, desiredStates, map[string]string{
		cluster: desiredStateFixture(cluster, "git@bitbucket.org:example/terraform-cluster.git", "2026-12-01.1", configurations, "dev"),
		service: strings.Replace(desiredStateFixture(service, "git@bitbucket.org:example/terraform-service.git", "2026-12-01.1", configurations, "dev"), "  configuration:\n", pin+"  configuration:\n", 1),
	})

	// and a current directory with a template of its own
	current := t.TempDir()
	writeFiles(t, current, map[string]string{"templates/deploy.yaml": strings.Replace(deployTemplate, "deploy", "current deploy", 1)})
	t.Chdir(current)

	assemble := func(t *testing.T, file string, args ...string) (string, *bytes.Buffer, error) {
		t.Helper()
		logs := captureLogs(t)
		save := t.TempDir()
		cmd := newPipelineCommand()
		cmd.SetArgs(append([]string{"assemble", "-f", file, "-D", desiredStates, "-e", "dev", "-s", save}, args...))
		return save, logs, cmd.Execute()
	}

	t.Run("runs a pinned node as its tag says", func(t *testing.T) {
		// When: both nodes are assembled without a pipelines repo workdir
		save, logs, err := assemble(t, pipelineFile)
		if err != nil {
			t.Fatal(err)
		}

		// Then: the service runs the tag's templates after the cluster, its deploy in dev waiting for someone, and the
		// cluster keeps its entry and runs the current directory's template
		if got, want := layout(t, readRendered(t, filepath.Join(save, "service.yaml")), "service"), []string{"step: tagged plan dev", "manual: tagged deploy dev"}; !reflect.DeepEqual(got, want) {
			t.Fatalf("expected the service %v, got %v", want, got)
		}
		if got, want := layout(t, readRendered(t, filepath.Join(save, "cluster.yaml")), "cluster"), []string{"step: current deploy dev"}; !reflect.DeepEqual(got, want) {
			t.Fatalf("expected the cluster %v, got %v", want, got)
		}
		for _, want := range []string{"1. cluster", "2. service"} {
			if !strings.Contains(logs.String(), want) {
				t.Fatalf("expected the start order to contain %q, got\n%s", want, logs.String())
			}
		}

		// and the log shows the service's entry and dependency from the tag, the cluster's from the file given
		for _, want := range []string{
			"  - service, after cluster",
			"      entry from pipeline.yaml at 2026-12-01.1",
			"      entry from " + pipelineFile,
		} {
			if !strings.Contains(logs.String(), want) {
				t.Fatalf("expected the log to contain %q, got\n%s", want, logs.String())
			}
		}

		// and the clone it read the pin from is gone again
		if leftovers, _ := filepath.Glob(filepath.Join(os.TempDir(), "yago-pipelines-*")); len(leftovers) > 0 {
			t.Fatalf("expected the pinned clone to be removed, found %v", leftovers)
		}
	})

	t.Run("a pipelines repo workdir that's given still wins", func(t *testing.T) {
		// Given: a local pipelines repository with a template that isn't tagged anywhere
		local := t.TempDir()
		writeFiles(t, local, map[string]string{"templates/deploy.yaml": strings.Replace(deployTemplate, "deploy", "local deploy", 1)})

		// When: both nodes are assembled with it
		save, logs, err := assemble(t, pipelineFile, "-p", local)
		if err != nil {
			t.Fatal(err)
		}

		// Then: the service runs as the pipeline file given says, with the local template
		if got, want := layout(t, readRendered(t, filepath.Join(save, "service.yaml")), "service"), []string{"step: local deploy dev"}; !reflect.DeepEqual(got, want) {
			t.Fatalf("expected %v, got %v", want, got)
		}
		if !strings.Contains(logs.String(), "1. cluster, service") {
			t.Fatalf("expected both nodes to start together, got\n%s", logs.String())
		}
	})

	t.Run("refuses a node its pinned pipeline file doesn't have", func(t *testing.T) {
		// Given: a pipeline file that calls the service api, which the pinned one doesn't have
		renamed := filepath.Join(t.TempDir(), "pipeline.yaml")
		writeFiles(t, filepath.Dir(renamed), map[string]string{"pipeline.yaml": strings.Replace(pinnedPipeline, "    service:", "    api:", 1)})

		// When: the api is assembled
		_, _, err := assemble(t, renamed, "-n", "api")

		// Then: it fails naming the node and the pin
		if err == nil || !strings.Contains(err.Error(), "node api isn't in pipeline.yaml at 2026-12-01.1") {
			t.Fatalf("expected an error naming the node and the pin, got %v", err)
		}
	})
}
