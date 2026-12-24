package bitbucket

import (
	"reflect"
	"testing"

	"github.com/danieleborsaro/yago/pkg/pipeline"
)

func TestRender_DeploysEachStepToItsOwnEnvironment_BehavioralBDD(t *testing.T) {
	contract := BehavioralContract{
		Behavior:        "A step's deployment or environment takes the environment the step runs in",
		CurrentImpl:     "renderStep fills NODE and ENVIRONMENT into a step's deployment and environment the same way it does its name",
		ExpectedOutcome: "Each environment's step names that environment, and one written out in full stays as it is",
		Rationale:       "Bitbucket doesn't fill variables into either, and a cloud role can trust a step by the environment its token names",
	}
	t.Logf("BEHAVIORAL CONTRACT: %s", contract.Behavior)

	for _, tc := range []struct {
		key          string
		value        string
		environments []string
		want         []any
	}{
		{key: "deployment", value: "$ENVIRONMENT", environments: []string{"dev", "prod"}, want: []any{"dev", "prod"}},
		{key: "deployment", value: "$NODE-$ENVIRONMENT", environments: []string{"dev"}, want: []any{"app-dev"}},
		{key: "deployment", value: "dashboards", environments: []string{"dev"}, want: []any{"dashboards"}},
		{key: "environment", value: "$ENVIRONMENT", environments: []string{"dev", "prod"}, want: []any{"dev", "prod"}},
	} {
		t.Run(tc.key+" "+tc.value, func(t *testing.T) {
			// Given: a step that names its environment there
			node := pipeline.Node{Steps: []pipeline.Step{{Template: "templates/deploy.yaml"}}, DesiredState: "example/app/deploy/desiredstate.yaml"}
			template := loadTestTemplate(t, "- step:\n    name: apply\n    "+tc.key+": "+tc.value+"\n    script:\n      - make deploy\n")

			// When: it's rendered
			rendered, err := Render("app", node, [][]map[string]any{template}, tc.environments, nil)
			if err != nil {
				t.Fatal(err)
			}

			// Then: each environment's step has the one it should
			var got []any
			for _, item := range rendered["pipelines"].(map[string]any)["custom"].(map[string]any)["app"].([]any) {
				got = append(got, item.(map[string]any)["step"].(map[string]any)[tc.key])
			}
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("expected %s %v, got %v", tc.key, tc.want, got)
			}
		})
	}
}
