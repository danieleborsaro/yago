package bitbucket

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/danieleborsaro/yago/internal/utils/logging"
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

func captureLogs(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buffer bytes.Buffer
	logging.SetOutput(&buffer)
	t.Cleanup(func() { logging.SetOutput(os.Stderr) })
	return &buffer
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

func TestPipelineCommands_IncludedNodesRunLikeTheirOwn_BehavioralBDD(t *testing.T) {
	contract := BehavioralContract{
		Behavior:        "A pipeline made of an include validates, every included node under the include's name",
		CurrentImpl:     "validate loads the pipeline with its includes read from the pipelines repo workdir",
		ExpectedOutcome: "The included nodes, in the order the included pipeline gives them",
		Rationale:       "A service deploying the shared ecs way should need nothing more than its desired states",
	}
	t.Logf("BEHAVIORAL CONTRACT: %s", contract.Behavior)

	// Given: a pipelines repository with a reusable ecs pipeline and the example app's pipeline including it
	repo := t.TempDir()
	writeFiles(t, repo, map[string]string{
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
}
