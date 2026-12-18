package pipeline

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

type BehavioralContract struct {
	Behavior        string
	CurrentImpl     string
	ExpectedOutcome string
	Rationale       string
}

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

func writePipeline(t *testing.T, content string) string {
	t.Helper()
	dir := t.TempDir()
	writeFiles(t, dir, map[string]string{"pipeline.yaml": content})
	return filepath.Join(dir, "pipeline.yaml")
}

func TestPipelineDocument_KeepsEveryDigitOfANumberInput_BehavioralBDD(t *testing.T) {
	contract := BehavioralContract{
		Behavior:        "A numeric input reaches the step with every digit it was written with",
		CurrentImpl:     "readDocument decodes the pipeline with json.Decoder.UseNumber, so a number stays the text it was written as until InputString gives it back",
		ExpectedOutcome: "9007199254740993 stays 9007199254740993 and a decimal stays the decimal written",
		Rationale:       "A float64 can't hold every integer past 2^53, so a build or account number would reach its step one off without anyone noticing",
	}
	t.Logf("BEHAVIORAL CONTRACT: %s", contract.Behavior)

	// Given: a node with an input past what a float64 holds exactly, and a decimal one
	path := writePipeline(t, "---\nschema: 1.0.0\nnamespace: yago\nkind: Pipeline\npipeline:\n  nodes:\n    app:\n      inputs:\n"+
		"        BUILD_ID: 9007199254740993\n        RATE: 1.5\n      steps:\n        - template: t.yaml\n")

	// When: it's loaded
	doc, err := LoadDocument(path, filepath.Dir(path))
	if err != nil {
		t.Fatal(err)
	}

	// Then: both come back exactly as they were written
	inputs := doc.Pipeline.Nodes["app"].Inputs
	if got := InputString(inputs["BUILD_ID"]); got != "9007199254740993" {
		t.Fatalf("expected BUILD_ID 9007199254740993, got %s", got)
	}
	if got := InputString(inputs["RATE"]); got != "1.5" {
		t.Fatalf("expected RATE 1.5, got %s", got)
	}
}

func TestPipelineDocument_ChecksItsSchemaAndGraph_BehavioralBDD(t *testing.T) {
	contract := BehavioralContract{
		Behavior:        "A pipeline loads only when it matches its schema and every node can start",
		CurrentImpl:     "LoadDocument validates against the Pipeline schema with gojsonschema, then checks node rules and sorts the nodes into layers",
		ExpectedOutcome: "A valid pipeline gives its start order, anything else fails naming the problem",
		Rationale:       "A pipeline that can't run all the way through should fail when it's checked, not halfway through a deploy",
	}
	t.Logf("BEHAVIORAL CONTRACT: %s", contract.Behavior)

	t.Run("a valid pipeline gives its start order", func(t *testing.T) {
		// Given: a pipeline where the waf and the service wait for the cluster, and the smoke test waits for both
		path := writePipeline(t, examplePipeline)

		// When: it's loaded
		doc, err := LoadDocument(path, filepath.Dir(path))
		if err != nil {
			t.Fatal(err)
		}
		layers, err := doc.Layers()
		if err != nil {
			t.Fatal(err)
		}

		// Then: the cluster starts first, the service and the waf side by side, then the smoke test
		want := [][]string{{"cluster"}, {"service", "waf"}, {"smoke_test"}}
		if !reflect.DeepEqual(layers, want) {
			t.Fatalf("expected start order %v, got %v", want, layers)
		}
	})

	header := "---\nschema: 1.0.0\nnamespace: yago\nkind: Pipeline\npipeline:\n  nodes:\n"
	call := "      steps:\n        - template: t.yaml\n"
	withDesiredState := "      desiredstate: example/app/deploy/desiredstate.yaml\n"
	for _, tc := range []struct {
		name    string
		content string
		wantErr string
	}{
		{name: "a dependency that isn't a node",
			content: header + "    app:\n      depends_on: [missing]\n" + call,
			wantErr: "depends on missing, which isn't a node"},
		{name: "a node that depends on itself",
			content: header + "    app:\n      depends_on: [app]\n" + call,
			wantErr: "depends on itself"},
		{name: "two nodes waiting on each other",
			content: header + "    one:\n      depends_on: [two]\n" + call + "    two:\n      depends_on: [one]\n" + call,
			wantErr: "dependency loop, these nodes could never start, one, two"},
		{name: "a node without a desired state has no configuration for a condition",
			content: header + "    app:\n" + call + "          approval: tier == \"production\"\n",
			wantErr: "has no desiredstate"},
		{name: "a desired state outside the desired states repository",
			content: header + "    app:\n      desiredstate: ../elsewhere/deploy/desiredstate.yaml\n" + call,
			wantErr: "has to be a path inside the desired states repository"},
		{name: "an input yago sets itself",
			content: header + "    app:\n" + withDesiredState + "      inputs:\n        ENVIRONMENT: prod\n" + call,
			wantErr: "sets the input ENVIRONMENT"},
		{name: "the commit every run gets",
			content: header + "    app:\n      inputs:\n        DESIREDSTATES_COMMIT: main\n" + call,
			wantErr: "sets the input DESIREDSTATES_COMMIT"},
		{name: "the account yago reads itself",
			content: header + "    app:\n" + withDesiredState + "      values:\n        AWS_ACCOUNT_ID: project_properties_eco.aws_account_id\n" + call,
			wantErr: "sets the value AWS_ACCOUNT_ID"},
		{name: "a condition that isn't one",
			content: header + "    app:\n" + withDesiredState + call + "          if: production\n",
			wantErr: "isn't a condition"},
		{name: "a condition left hanging",
			content: header + "    app:\n" + withDesiredState + call + "          if: tier == \"production\" &&\n",
			wantErr: "isn't a condition"},
		{name: "a condition reading a value's name",
			content: header + "    app:\n" + withDesiredState + "      values:\n        TIER: tier\n" + call + "          if: TIER == \"production\"\n",
			wantErr: "reads TIER in a condition"},
		{name: "a key the schema doesn't know",
			content: header + "    app:\n      golden_path: terraform\n" + call,
			wantErr: "doesn't match the pipeline schema"},
		{name: "a node without steps",
			content: header + "    app:\n" + withDesiredState,
			wantErr: "steps is required"},
		{name: "a step without a template",
			content: header + "    app:\n" + withDesiredState + "      steps:\n        - if: tier == \"production\"\n",
			wantErr: "template is required"},
		{name: "another kind",
			content: "---\nschema: 1.0.0\nnamespace: yago\nkind: DesiredState\npipeline:\n  nodes:\n    app:\n" + call,
			wantErr: "doesn't match the pipeline schema"},
		{name: "no schema version",
			content: "---\nnamespace: yago\nkind: Pipeline\npipeline:\n  nodes:\n    app:\n" + call,
			wantErr: "has no schema version"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Given: a pipeline with the problem
			path := writePipeline(t, tc.content)

			// When: it's loaded
			_, err := LoadDocument(path, filepath.Dir(path))

			// Then: it fails naming the problem
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("expected an error containing %q, got %v", tc.wantErr, err)
			}
		})
	}
}
