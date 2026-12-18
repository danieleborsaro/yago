package pipeline

import (
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

const ecsDeployPipeline = `---
schema: 1.0.0
namespace: yago
kind: Pipeline
pipeline:
  nodes:
    cluster:
      steps:
        - template: templates/terraform.yaml
          approval: tier == "production"
    alb:
      depends_on: [cluster]
      steps:
        - template: templates/terraform.yaml
    waf:
      depends_on: [alb]
      steps:
        - template: templates/terraform.yaml
    service:
      depends_on: [waf]
      steps:
        - template: templates/terraform.yaml
        - template: templates/liveness.yaml
          if: tier == "production"
`

// the alb isn't bound, as if the app's cluster made its own
const appPipeline = `---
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
      depends_on:
        service: [database]
  nodes:
    database:
      desiredstate: example/app/database/deploy/desiredstate.yaml
      steps:
        - template: templates/terraform.yaml
    seed:
      desiredstate: example/app/seed/deploy/desiredstate.yaml
      depends_on: [ecs]
      steps:
        - template: templates/terraform.yaml
`

func TestPipelineDocument_IncludesAnotherPipelinesNodes_BehavioralBDD(t *testing.T) {
	contract := BehavioralContract{
		Behavior:        "A pipeline includes another pipeline's nodes, bound to its own desired states, as part of one graph",
		CurrentImpl:     "LoadDocument reads each include from the pipelines repository, brings in the nodes it binds under the include's name, passes a left out node's dependencies on to what depended on it, and adds the include's own depends_on",
		ExpectedOutcome: "One graph of the app's nodes and the bound ecs nodes, in the order both pipelines ask for, and an error for an include that doesn't fit",
		Rationale:       "A way of deploying something, like an ecs service, is written once and every service that deploys that way uses it with its own desired states",
	}
	t.Logf("BEHAVIORAL CONTRACT: %s", contract.Behavior)

	// Given: a reusable ecs pipeline in the pipelines repository
	root := t.TempDir()
	writeFiles(t, root, map[string]string{
		"pipelines/ecs-deploy.yaml": ecsDeployPipeline,
		"pipelines/nested.yaml":     strings.Replace(appPipeline, "  nodes:\n", "  nodes:\n    extra:\n      steps:\n        - template: t.yaml\n", 1),
		"pipelines/typo.yaml":       strings.Replace(ecsDeployPipeline, "depends_on: [cluster]", "depends_on: [clustr]", 1),
	})
	load := func(t *testing.T, content string) (*Document, error) {
		t.Helper()
		writeFiles(t, root, map[string]string{"example/app/pipeline.yaml": content})
		return LoadDocument(filepath.Join(root, "example/app/pipeline.yaml"), root)
	}

	t.Run("unfolds the included nodes into one graph", func(t *testing.T) {
		// When: the app's pipeline, which includes it without the alb, is loaded
		doc, err := load(t, appPipeline)
		if err != nil {
			t.Fatal(err)
		}

		// Then: the bound nodes come in under the include's name, the waf waits for the cluster in the alb's place,
		// and the service waits for the app's database as well as the waf
		layers, err := doc.Layers()
		if err != nil {
			t.Fatal(err)
		}
		if want := [][]string{{"database", "ecs_cluster"}, {"ecs_waf"}, {"ecs_service"}, {"seed"}}; !reflect.DeepEqual(layers, want) {
			t.Fatalf("expected start order %v, got %v", want, layers)
		}
		if got := doc.Pipeline.Nodes["ecs_service"].DependsOn; !reflect.DeepEqual(got, []string{"ecs_waf", "database"}) {
			t.Fatalf("expected the service to wait for the waf and the database, got %v", got)
		}
		service := doc.Pipeline.Nodes["ecs_service"]
		if service.DesiredState != "example/app/service/deploy/desiredstate.yaml" || len(service.Steps) != 2 || service.Steps[1].If != `tier == "production"` {
			t.Fatalf("expected the service to run the app's desired state with the ecs pipeline's steps, got %+v", service)
		}

		// and each bound node says which include brought it in and from which file, the app's own nodes nothing
		if service.IncludedBy != "ecs" || service.IncludedFrom != "pipelines/ecs-deploy.yaml" || doc.Pipeline.Nodes["seed"].IncludedBy != "" {
			t.Fatalf("expected the service to come from include ecs in pipelines/ecs-deploy.yaml and the seed from no include, got %q %q and %q",
				service.IncludedBy, service.IncludedFrom, doc.Pipeline.Nodes["seed"].IncludedBy)
		}

		// and the seed, which depends on the include by its name, waits for every node it brought in
		if got := doc.Pipeline.Nodes["seed"].DependsOn; !reflect.DeepEqual(got, []string{"ecs_cluster", "ecs_service", "ecs_waf"}) {
			t.Fatalf("expected the seed to wait for every ecs node, got %v", got)
		}
	})

	for _, tc := range []struct {
		name    string
		content string
		wantErr string
	}{
		{name: "binding a node the included pipeline doesn't have",
			content: strings.Replace(appPipeline, "        waf: example", "        queue: example", 1),
			wantErr: "include ecs binds queue, which isn't a node in pipelines/ecs-deploy.yaml"},
		{name: "adding to a node it doesn't bind",
			content: strings.Replace(appPipeline, "        service: [database]", "        alb: [database]", 1),
			wantErr: "include ecs adds depends_on to alb, which it doesn't bind"},
		{name: "a name the pipeline already has",
			content: strings.Replace(appPipeline, "    seed:", "    ecs_service:", 1),
			wantErr: "include ecs's service becomes ecs_service, which the pipeline already has"},
		{name: "an include named like a node",
			content: strings.Replace(appPipeline, "    seed:", "    ecs:", 1),
			wantErr: "include ecs has the same name as a node, so depends_on couldn't tell them apart"},
		{name: "an included pipeline that includes another",
			content: strings.Replace(appPipeline, "pipelines/ecs-deploy.yaml", "pipelines/nested.yaml", 1),
			wantErr: "pipelines/nested.yaml has includes of its own"},
		{name: "an included pipeline depending on a node it doesn't have",
			content: strings.Replace(appPipeline, "pipelines/ecs-deploy.yaml", "pipelines/typo.yaml", 1),
			wantErr: "node alb depends on clustr, which isn't a node in pipelines/typo.yaml"},
		{name: "an included pipeline that isn't there",
			content: strings.Replace(appPipeline, "pipelines/ecs-deploy.yaml", "pipelines/missing.yaml", 1),
			wantErr: "failed to load pipeline"},
	} {
		t.Run("refuses "+tc.name, func(t *testing.T) {
			// When: the app's pipeline is loaded with the problem
			_, err := load(t, tc.content)

			// Then: it fails naming the problem
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("expected an error containing %q, got %v", tc.wantErr, err)
			}
		})
	}
}
