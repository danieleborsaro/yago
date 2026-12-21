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

func TestDesiredState_PinsWhateverItsPipelineRunsIn_BehavioralBDD(t *testing.T) {
	contract := BehavioralContract{
		Behavior:        "A desired state can pin any kind of repository for its pipeline to run in, not only a Terraform root",
		CurrentImpl:     "Component reads desiredstate.components.<name>.git, or content.components.sourcecode.<name> in the 1.0.0 layout, with terraform still read where yago tf looks, and an environment counts with a configuration under any name",
		ExpectedOutcome: "The repository and its tag or branch under the name asked for, nothing for a name it doesn't pin, and the environments its configurations give",
		Rationale:       "An image, a build of code or anything else we'll have a pipeline for should deploy the same way a root does",
	}
	t.Logf("BEHAVIORAL CONTRACT: %s", contract.Behavior)

	t.Run("a desired state pinning a docker repository, with a docker configuration", func(t *testing.T) {
		// Given: a desired state pinning its docker repository to a tag, with only a docker configuration, for billing
		root := t.TempDir()
		path := "example/image/build/desiredstate.yaml"
		fixture := desiredStateFixture(path, "git@bitbucket.org:example/docker-image.git", "2026-12-01.1", "billing")
		writeFiles(t, root, map[string]string{path: strings.ReplaceAll(fixture, " terraform:\n", " docker:\n")})

		// When: it's read
		info, err := ReadDesiredState(filepath.Join(root, path))
		if err != nil {
			t.Fatal(err)
		}

		// Then: billing is an environment, with a docker configuration and no terraform one
		if !info.HasEnvironment("billing") || info.Configuration("billing", "docker") == nil || info.Configuration("billing", "terraform") != nil {
			t.Fatal("expected billing, with a docker configuration and no terraform one")
		}
		// Then: the docker repository at its tag, no root, and nothing for a name it doesn't pin
		if docker := info.Component("docker"); docker == nil || docker.URL != "git@bitbucket.org:example/docker-image.git" || docker.Tag != "2026-12-01.1" {
			t.Fatalf("expected the docker repository at 2026-12-01.1, got %+v", docker)
		}
		if info.Component("terraform") != nil || info.Component("npm") != nil {
			t.Fatal("expected no root and nothing for npm")
		}
	})

	t.Run("a schema 1.0.0 desired state, with another repository next to its root", func(t *testing.T) {
		// Given: a 1.0.0 desired state pinning a docker repository to a branch, beside its root under content.components.sourcecode
		root := t.TempDir()
		path := "example/app/deploy/desiredstate.yaml"
		docker := "        docker:\n          url: git@bitbucket.org:example/docker-legacy.git\n          branch: main\n          tag: ''\n          path: .\n"
		fixture := legacyDesiredStateFixture(path, "git@bitbucket.org:example/configurations.git", "dev")
		writeFiles(t, root, map[string]string{path: strings.Replace(fixture, "      artifacts: {}\n", docker+"      artifacts: {}\n", 1)})

		// When: it's read
		info, err := ReadDesiredState(filepath.Join(root, path))
		if err != nil {
			t.Fatal(err)
		}

		// Then: the docker repository on its branch, and the root where it always was
		if docker := info.Component("docker"); docker == nil || docker.URL != "git@bitbucket.org:example/docker-legacy.git" || docker.Branch != "main" {
			t.Fatalf("expected the docker repository on main, got %+v", docker)
		}
		if terraform := info.Component("terraform"); terraform == nil || terraform.URL != "git@bitbucket.org:example/terraform-legacy.git" {
			t.Fatalf("expected the root under content.components.sourcecode, got %+v", terraform)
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
		CurrentImpl:     "ResolveValues assembles the terraform wrapper's configuration for an environment, reads every value's dot path from it and the account from project_properties_eco.aws_account_id when it's there",
		ExpectedOutcome: "Each value and the account as strings, and an error for a missing path or one that isn't a single value",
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
		values, err := ResolveValues(desiredState, configuration, "dev", DefaultComponent, paths)
		if err != nil {
			t.Fatal(err)
		}

		// Then: dev's role, and its account, as strings
		want := map[string]string{"AWS_ACCOUNT_ID": "123456789012", "DEPLOY_ROLE": "arn:aws:iam::123456789012:role/deploy"}
		if !reflect.DeepEqual(values, want) {
			t.Fatalf("expected %v, got %v", want, values)
		}
	})

	t.Run("the account comes without being asked for", func(t *testing.T) {
		captureLogs(t)

		// When: a node that asks for no values is resolved for dev
		values, err := ResolveValues(desiredState, configuration, "dev", DefaultComponent, nil)
		if err != nil {
			t.Fatal(err)
		}

		// Then: dev's account is there anyway
		want := map[string]string{"AWS_ACCOUNT_ID": "123456789012"}
		if !reflect.DeepEqual(values, want) {
			t.Fatalf("expected %v, got %v", want, values)
		}
	})

	for _, tc := range []struct {
		name    string
		path    string
		wantErr string
	}{
		{name: "a path the configuration doesn't have", path: "missing_role", wantErr: "not found"},
		{name: "a path to more than one value", path: "tags", wantErr: "isn't a single value"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			captureLogs(t)

			// When: the value is resolved
			_, err := ResolveValues(desiredState, configuration, "dev", DefaultComponent, map[string]string{"VALUE": tc.path})

			// Then: it fails naming the problem
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("expected an error containing %q, got %v", tc.wantErr, err)
			}
		})
	}
}
