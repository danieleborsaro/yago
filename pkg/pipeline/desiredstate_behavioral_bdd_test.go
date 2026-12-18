package pipeline

import (
	"bytes"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/danieleborsaro/yago/internal/utils/logging"
)

func desiredStateFixture(path, componentURL, tag string, environments ...string) string {
	var fixture strings.Builder
	fixture.WriteString("---\nschema: 2.0.0\nnamespace: yago\nkind: DesiredState\ndesiredstate:\n")
	fixture.WriteString("  meta:\n    repo:\n      git:\n        url: git@bitbucket.org:example/desiredstates.git\n        branch: main\n        tag: ''\n")
	fixture.WriteString("    parts:\n      self: " + path + "\n")
	if componentURL != "" {
		fixture.WriteString("  components:\n    terraform:\n      git:\n        url: " + componentURL + "\n        branch: ''\n        tag: !!str " + tag + "\n        path: .\n")
	}
	fixture.WriteString("  configuration:\n")
	for _, environment := range environments {
		fixture.WriteString("    " + environment + ":\n      terraform:\n        git:\n          url: git@bitbucket.org:example/configurations.git\n          branch: main\n          tag: ''\n")
		fixture.WriteString("          path: " + strings.TrimSuffix(path, "desiredstate.yaml") + "configuration.yaml\n")
	}
	return fixture.String()
}

func captureLogs(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buffer bytes.Buffer
	logging.SetOutput(&buffer)
	t.Cleanup(func() { logging.SetOutput(os.Stderr) })
	return &buffer
}

func TestDesiredState_SaysWhereANodeRuns_BehavioralBDD(t *testing.T) {
	contract := BehavioralContract{
		Behavior:        "A node's desired state gives the environments it can run in and the repository its run goes to",
		CurrentImpl:     "ReadDesiredState reads desiredstate.configuration for the environments and the schema's terraformSourceCodeRepo path for the component",
		ExpectedOutcome: "The environments, and the component's repository and tag when it has one",
		Rationale:       "The run has to land in the repository and at the commit the desired state pins, never somewhere guessed",
	}
	t.Logf("BEHAVIORAL CONTRACT: %s", contract.Behavior)

	t.Run("a desired state with a terraform component", func(t *testing.T) {
		// Given: a desired state pinning its component to a tag, in two environments
		root := t.TempDir()
		path := "example/app/deploy/desiredstate.yaml"
		writeFiles(t, root, map[string]string{path: desiredStateFixture(path, "git@bitbucket.org:example/terraform-app.git", "2026-12-01.1", "dev", "prod")})

		// When: it's read
		info, err := ReadDesiredState(filepath.Join(root, path))
		if err != nil {
			t.Fatal(err)
		}

		// Then: both environments and no other, the component's repository and its tag
		if !info.HasEnvironment("dev") || !info.HasEnvironment("prod") || info.HasEnvironment("staging") {
			t.Fatal("expected dev and prod and no staging")
		}
		if info.Terraform == nil || info.Terraform.URL != "git@bitbucket.org:example/terraform-app.git" || info.Terraform.Tag != "2026-12-01.1" {
			t.Fatalf("expected the component's repository at 2026-12-01.1, got %+v", info.Terraform)
		}
	})

	t.Run("a desired state pinning its root where yago tf also looks", func(t *testing.T) {
		// Given: a desired state with its root under components.yago, which yago tf deploys from too
		root := t.TempDir()
		path := "example/app/deploy/desiredstate.yaml"
		fixture := desiredStateFixture(path, "git@bitbucket.org:example/terraform-app.git", "2026-12-01.1", "dev")
		writeFiles(t, root, map[string]string{path: strings.Replace(fixture, "  components:\n    terraform:", "  components:\n    yago:", 1)})

		// When: it's read
		info, err := ReadDesiredState(filepath.Join(root, path))
		if err != nil {
			t.Fatal(err)
		}

		// Then: the run still goes to that repository
		if info.Terraform == nil || info.Terraform.URL != "git@bitbucket.org:example/terraform-app.git" {
			t.Fatalf("expected the root under components.yago, got %+v", info.Terraform)
		}
	})

	t.Run("a desired state without a component", func(t *testing.T) {
		// Given: a desired state with only configuration, as the secrets ones are
		root := t.TempDir()
		path := "example/app/secrets/create/desiredstate.yaml"
		writeFiles(t, root, map[string]string{path: desiredStateFixture(path, "", "", "dev")})

		// When: it's read
		info, err := ReadDesiredState(filepath.Join(root, path))
		if err != nil {
			t.Fatal(err)
		}

		// Then: it has its environment and no repository of its own
		if !info.HasEnvironment("dev") || info.Terraform != nil {
			t.Fatalf("expected dev and no component, got %+v", info.Terraform)
		}
	})

	t.Run("a schema 1.0.0 desired state, with its environments and root under content", func(t *testing.T) {
		// Given: a desired state in the 1.0.0 layout, its root under content.components.sourcecode and its one environment
		// under content.environments
		root := t.TempDir()
		path := "example/app/deploy/desiredstate.yaml"
		writeFiles(t, root, map[string]string{path: legacyDesiredStateFixture(path, "git@bitbucket.org:example/configurations.git", "dev")})

		// When: it's read
		info, err := ReadDesiredState(filepath.Join(root, path))
		if err != nil {
			t.Fatal(err)
		}

		// Then: it has dev and nothing else, and its root's repository and tag
		if !info.HasEnvironment("dev") || info.HasEnvironment("prod") {
			t.Fatal("expected dev and no prod")
		}
		if info.Terraform == nil || info.Terraform.URL != "git@bitbucket.org:example/terraform-legacy.git" || info.Terraform.Tag != "2026-12-01.1" {
			t.Fatalf("expected the root under content.components.sourcecode, got %+v", info.Terraform)
		}
	})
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

func TestValues_ComeFromEachEnvironmentsConfiguration_BehavioralBDD(t *testing.T) {
	contract := BehavioralContract{
		Behavior:        "A node's values and its account are read from each environment's configuration",
		CurrentImpl:     "ResolveValues assembles the terraform wrapper's configuration for each environment, reads every value's dot path from it and the account from project_properties_eco.aws_account_id when it's there",
		ExpectedOutcome: "Each value and the account as strings per environment, and an error for a missing path or one that isn't a single value",
		Rationale:       "What differs per account, like the role a run assumes, already lives in the configuration and shouldn't be copied into the pipeline",
	}
	t.Logf("BEHAVIORAL CONTRACT: %s", contract.Behavior)

	// Given: a desired state and the dev configuration it points at
	desiredStates := t.TempDir()
	configurations := t.TempDir()
	path := "example/app/service/deploy/desiredstate.yaml"
	writeFiles(t, desiredStates, map[string]string{path: desiredStateFixture(path, "", "", "dev", "prod")})
	writeFiles(t, configurations, map[string]string{
		"example/app/service/deploy/configuration.yaml": `---
schema: 2.0.0
namespace: yago
kind: Configuration
configuration:
  meta:
    parts:
      self: example/app/service/deploy/configuration.yaml
  wrappers:
    terraform:
      parts:
        terraform: example/app/service/deploy/terraform.yaml
`,
		"example/app/service/deploy/terraform.yaml": `---
project_properties_eco:
  aws_account_id: '123456789012'
deploy_role: arn:aws:iam::123456789012:role/deploy
tags:
  team: example
`,
	})
	desiredState := filepath.Join(desiredStates, path)
	configuration := filepath.Join(configurations, "example/app/service/deploy/configuration.yaml")

	t.Run("each value is read", func(t *testing.T) {
		captureLogs(t)
		paths := map[string]string{"DEPLOY_ROLE": "deploy_role"}

		// When: the values are resolved for dev
		values, err := ResolveValues(desiredState, configuration, []string{"dev"}, paths)
		if err != nil {
			t.Fatal(err)
		}

		// Then: dev's role, and its account, as strings
		want := map[string]map[string]string{"dev": {"AWS_ACCOUNT_ID": "123456789012", "DEPLOY_ROLE": "arn:aws:iam::123456789012:role/deploy"}}
		if !reflect.DeepEqual(values, want) {
			t.Fatalf("expected %v, got %v", want, values)
		}
	})

	t.Run("the account comes without being asked for", func(t *testing.T) {
		captureLogs(t)

		// When: a node that asks for no values is resolved for dev
		values, err := ResolveValues(desiredState, configuration, []string{"dev"}, nil)
		if err != nil {
			t.Fatal(err)
		}

		// Then: dev's account is there anyway
		want := map[string]map[string]string{"dev": {"AWS_ACCOUNT_ID": "123456789012"}}
		if !reflect.DeepEqual(values, want) {
			t.Fatalf("expected %v, got %v", want, values)
		}
	})

	for _, tc := range []struct {
		name         string
		path         string
		environments []string
		wantErr      string
	}{
		{name: "a path the configuration doesn't have", path: "missing_role", environments: []string{"dev"}, wantErr: "not found"},
		{name: "a path to more than one value", path: "tags", environments: []string{"dev"}, wantErr: "isn't a single value"},
		{name: "one configuration file for two environments", path: "deploy_role", environments: []string{"dev", "prod"}, wantErr: "exactly one environment"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			captureLogs(t)

			// When: the value is resolved
			_, err := ResolveValues(desiredState, configuration, tc.environments, map[string]string{"VALUE": tc.path})

			// Then: it fails naming the problem
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("expected an error containing %q, got %v", tc.wantErr, err)
			}
		})
	}
}
