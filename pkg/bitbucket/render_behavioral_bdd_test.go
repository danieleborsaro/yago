package bitbucket

import (
	"reflect"
	"testing"

	"github.com/danieleborsaro/yago/pkg/pipeline"
)

func TestRender_DeploysEachStepToItsOwnEnvironment_BehavioralBDD(t *testing.T) {
	contract := BehavioralContract{
		Behavior:        "A step's deployment takes the environment the step runs in",
		CurrentImpl:     "renderStep fills NODE and ENVIRONMENT into a step's deployment the same way it does its name",
		ExpectedOutcome: "Each environment's step deploys to that environment, and a deployment written out in full stays as it is",
		Rationale:       "Bitbucket doesn't fill variables into deployment, and a cloud role can trust a step by the deployment environment its token names",
	}
	t.Logf("BEHAVIORAL CONTRACT: %s", contract.Behavior)

	for _, tc := range []struct {
		deployment   string
		environments []string
		want         []any
	}{
		{deployment: "$ENVIRONMENT", environments: []string{"dev", "prod"}, want: []any{"dev", "prod"}},
		{deployment: "$NODE-$ENVIRONMENT", environments: []string{"dev"}, want: []any{"app-dev"}},
		{deployment: "dashboards", environments: []string{"dev"}, want: []any{"dashboards"}},
	} {
		t.Run(tc.deployment, func(t *testing.T) {
			// Given: a step that deploys there
			node := pipeline.Node{Steps: []pipeline.Step{{Template: "templates/deploy.yaml"}}, DesiredState: "example/app/deploy/desiredstate.yaml"}
			template := loadTestTemplate(t, "- step:\n    name: apply\n    deployment: "+tc.deployment+"\n    script:\n      - make deploy\n")

			// When: it's rendered
			rendered, err := Render("app", node, [][]map[string]any{template}, tc.environments, nil)
			if err != nil {
				t.Fatal(err)
			}

			// Then: each environment's step has the deployment it should
			var got []any
			for _, item := range rendered["pipelines"].(map[string]any)["custom"].(map[string]any)["app"].([]any) {
				got = append(got, item.(map[string]any)["step"].(map[string]any)["deployment"])
			}
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("expected deployments %v, got %v", tc.want, got)
			}
		})
	}
}
