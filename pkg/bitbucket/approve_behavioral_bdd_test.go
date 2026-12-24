package bitbucket

import (
	"bytes"
	"encoding/json"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

const (
	heldTemplate     = "- step:\n    name: Plan\n    script:\n      - make plan\n- step:\n    name: Apply\n    trigger: manual\n    script:\n      - make apply\n"
	approvalTemplate = "- step:\n    name: Plans\n    script:\n      - yago bb pipeline approve --dry-run\n- step:\n    name: Apply\n    trigger: manual\n    script:\n      - yago bb pipeline approve -A\n"

	// the checks in the middle wait for nobody
	heldPipelineYAML = `---
schema: 1.0.0
namespace: yago
kind: Pipeline
pipeline:
  nodes:
    cluster:
      wait_for_approval: false
      steps:
        - template: templates/held.yaml
    checks:
      depends_on: [cluster]
      steps:
        - template: templates/checks.yaml
    service:
      depends_on: [checks]
      wait_for_approval: false
      steps:
        - template: templates/held.yaml
    unrelated:
      wait_for_approval: false
      steps:
        - template: templates/held.yaml
`
	heldStack = `---
schema: 1.0.0
namespace: yago
kind: Pipeline
pipeline:
  nodes:
    cluster:
      desiredstate: example/stack/cluster/deploy/desiredstate.yaml
      wait_for_approval: false
      steps: &held
        - template: templates/plan.yaml
        - template: templates/apply.yaml
          approval: project_properties_env.infra_environment == "production"
    waf:
      desiredstate: example/stack/waf/deploy/desiredstate.yaml
      depends_on: [cluster]
      wait_for_approval: false
      steps: *held
`
)

func runHeldPipeline(t *testing.T, approval string, args ...string) (*fakeBitbucket, *bytes.Buffer, error) {
	t.Helper()
	fake := newFakeBitbucket(t)
	fake.holdsManualSteps = true
	repo := t.TempDir()
	writeFiles(t, repo, map[string]string{
		"pipeline.yaml":         heldPipelineYAML,
		"templates/held.yaml":   heldTemplate,
		"templates/checks.yaml": "- step:\n    name: Checks\n    script:\n      - make check\n",
		"approval.yaml":         approval,
	})
	output, _, err := runCommand(t, "", append([]string{"-f", filepath.Join(repo, "pipeline.yaml"), "-p", repo, "-s", t.TempDir(),
		"--repo", "example/desiredstates", "--commit", "3333333333333333333333333333333333333333", "-A", "--approval", filepath.Join(repo, "approval.yaml")}, args...)...)
	return fake, output, err
}

func approveCommand(t *testing.T, waiting, input string, args ...string) (*bytes.Buffer, *bytes.Buffer, error) {
	t.Helper()
	t.Setenv("WAITING_RUNS", waiting)
	logs := captureLogs(t)
	var output bytes.Buffer
	cmd := newPipelineCommand()
	cmd.SetArgs(append([]string{"approve"}, args...))
	cmd.SetIn(strings.NewReader(input))
	cmd.SetErr(&output)
	cmd.SetOut(&output)
	return &output, logs, cmd.Execute()
}

// what the step that asks gets as WAITING_RUNS, read by a shell the way its script would, empty when nobody's asked
func waitingRuns(t *testing.T, fake *fakeBitbucket) (handedOver string, names []string) {
	t.Helper()
	asked := fake.started[len(fake.started)-1]
	if asked.query.Get("target.selector.pattern") != "approve" {
		return "", nil
	}
	var posted map[string]any
	if err := yaml.Unmarshal([]byte(asked.body), &posted); err != nil {
		t.Fatal(err)
	}
	steps := posted["pipelines"].(map[string]any)["custom"].(map[string]any)["approve"].([]any)
	step := steps[len(steps)-1].(map[string]any)["step"].(map[string]any)
	output, err := exec.Command("sh", "-c", step["script"].([]any)[0].(string)+"\n"+`printf %s "$WAITING_RUNS"`).Output()
	if err != nil {
		t.Fatal(err)
	}
	var waiting []waitingRun
	if err := json.Unmarshal(output, &waiting); err != nil {
		t.Fatalf("expected the list of runs that are waiting, got %v and\n%s", err, output)
	}
	for _, run := range waiting {
		names = append(names, run.Name)
	}
	return string(output), names
}

func TestApprove_RunsEveryApplyInOrder_BehavioralBDD(t *testing.T) {
	contract := BehavioralContract{
		Behavior:        "One approval runs every apply that's waiting, each once the ones before it have finished",
		CurrentImpl:     "ask posts the approval's pipeline with the waiting runs in WAITING_RUNS, and approve takes those runs on with run's own scheduler, running each one's manual step when it's ready",
		ExpectedOutcome: "The cluster's apply runs first and the service's after it, though what's between them waits for nobody, one that fails stops what's after it, and approving again carries on from there",
		Rationale:       "A deploy of several parts needs one yes, and its applies have to go in the order its plans did",
	}
	t.Logf("BEHAVIORAL CONTRACT: %s", contract.Behavior)

	for _, tc := range []struct {
		name         string
		failRun      string
		refusesSteps bool
		wantApproved []string
		wantErr      string
		wantLog      string
		wantAgain    []string
	}{
		{
			name:         "every apply works",
			wantApproved: []string{"cluster after 1", "unrelated after 1", "service after 3"},
			wantLog:      "service: SUCCESSFUL",
			wantAgain:    []string{"cluster after 1", "unrelated after 1", "service after 3"},
		},
		{
			name:         "the cluster's fails",
			failRun:      "cluster",
			wantApproved: []string{"cluster after 1", "unrelated after 1"},
			wantErr:      "2 node(s) didn't succeed, cluster, service",
			wantLog:      "service: not started, cluster didn't succeed",
			wantAgain:    []string{"cluster after 1", "unrelated after 1", "service after 3"},
		},
		{
			name:         "Bitbucket won't run them",
			refusesSteps: true,
			wantErr:      "3 node(s) didn't succeed, cluster, service, unrelated",
			wantLog:      "cluster: still waiting, Bitbucket wouldn't run its manual step",
			wantAgain:    []string{"cluster after 1", "unrelated after 1", "service after 3"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Given: a cluster and what's after it, each left at its approval, and one approval asked for
			fake, output, err := runHeldPipeline(t, approvalTemplate)
			if err != nil {
				t.Fatal(err)
			}
			if want := "Then one more in example/desiredstates at 333333333333 asks for one approval"; !strings.Contains(output.String(), want) {
				t.Fatalf("expected the plan to say %q, got\n%s", want, output.String())
			}
			waiting, names := waitingRuns(t, fake)
			if want := []string{"cluster", "service", "unrelated"}; !reflect.DeepEqual(names, want) {
				t.Fatalf("expected one approval for %v, got %v", want, names)
			}
			if asked := fake.started[len(fake.started)-1]; asked.repo != "example/desiredstates" || asked.query.Get("target.commit.hash") != "3333333333333333333333333333333333333333" {
				t.Fatalf("expected it to be asked for where yago runs from, got %s and %v", asked.repo, asked.query)
			}

			// When: it's approved
			fake.failRuns[tc.failRun], fake.refusesSteps = true, tc.refusesSteps
			_, logs, err := approveCommand(t, waiting, "", "-A")

			// Then: the applies ran in order, as far as the one that failed
			if !reflect.DeepEqual(fake.approved, tc.wantApproved) {
				t.Fatalf("expected %v, got %v", tc.wantApproved, fake.approved)
			}
			if tc.wantErr == "" && err != nil {
				t.Fatalf("expected no error, got %v", err)
			}
			if tc.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tc.wantErr)) {
				t.Fatalf("expected an error containing %q, got %v", tc.wantErr, err)
			}
			if !strings.Contains(logs.String(), tc.wantLog) {
				t.Fatalf("expected the summary to contain %q, got\n%s", tc.wantLog, logs.String())
			}

			// When: what failed is fixed, and it's approved again
			fake.failRuns[tc.failRun], fake.refusesSteps = false, false
			_, _, err = approveCommand(t, waiting, "", "-A")

			// Then: only what hadn't run yet does
			if err != nil || !reflect.DeepEqual(fake.approved, tc.wantAgain) {
				t.Fatalf("expected %v and no error, got %v and %v", tc.wantAgain, fake.approved, err)
			}
		})
	}
}

func TestTrigger_AsksForOneApproval_BehavioralBDD(t *testing.T) {
	contract := BehavioralContract{
		Behavior:        "trigger asks for one approval of everything a commit leaves waiting, apart from a stack where something failed",
		CurrentImpl:     "ask takes the runs at their approval, leaves out the ones whose stack has a failure and posts nothing when that leaves none",
		ExpectedOutcome: "Prod's app is asked about and dev's isn't, a stack whose waf fails keeps its cluster's own approval, and nobody's asked when nothing's waiting",
		Rationale:       "Nobody should approve part of a stack without knowing, and one stack's failure shouldn't hold back what has nothing to do with it",
	}
	t.Logf("BEHAVIORAL CONTRACT: %s", contract.Behavior)

	for _, tc := range []struct {
		name         string
		environments map[string]string
		failRun      string
		wantAsked    []string
		wantErr      string
	}{
		{
			name:         "everything's waiting",
			environments: map[string]string{"dev": "2026-12-01.1", "prod": "2026-12-01.1"},
			wantAsked:    []string{"example_app_deploy_prod", "example_stack_cluster_deploy_prod", "example_stack_waf_deploy_prod"},
		},
		{
			name:         "part of a stack fails",
			environments: map[string]string{"prod": "2026-12-01.1"},
			failRun:      "example_stack_waf_deploy_prod",
			wantAsked:    []string{"example_app_deploy_prod"},
			wantErr:      "1 node(s) didn't succeed, example_stack_waf_deploy_prod",
		},
		{
			name:         "nothing's waiting",
			environments: map[string]string{"dev": "2026-12-01.1"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Given: a commit adding a project and a stack, whose applies wait for approval in prod
			fake := newFakeBitbucket(t)
			fake.holdsManualSteps, fake.failRuns[tc.failRun] = true, true
			repos := newTriggerRepos(t)
			commitFiles(t, repos.pipelines, map[string]string{
				"pipelines/held.yaml":       strings.Replace(baselinePipeline, "    terraform:\n", "    terraform:\n      wait_for_approval: false\n", 1),
				"pipelines/held-stack.yaml": heldStack,
			}, "2026-12-03.1")
			approval := filepath.Join(t.TempDir(), "approval.yaml")
			writeFiles(t, filepath.Dir(approval), map[string]string{"approval.yaml": approvalTemplate})
			held := project{root: "terraform-app", rootTag: "2026-12-01.1", pipelineFile: "pipelines/held.yaml", pipelineTag: "2026-12-03.1", environments: tc.environments}
			stack := held
			stack.pipelineFile = "pipelines/held-stack.yaml"
			repos.commit(t, nil)
			repos.commit(t, map[string]project{
				appDesiredState: held,
				"example/stack/cluster/deploy/desiredstate.yaml": stack,
				"example/stack/waf/deploy/desiredstate.yaml":     stack,
			})

			// When: it's triggered
			output, _, err := triggerCommand(t, repos.desiredStates, "-A", "--approval", approval)

			// Then: one approval is asked for, of what's waiting in the stacks with no failure, or none at all
			handedOver, asked := waitingRuns(t, fake)
			if !reflect.DeepEqual(asked, tc.wantAsked) || (handedOver == "") != (tc.wantAsked == nil) {
				t.Fatalf("expected one approval for %v, got %q with\n%s", tc.wantAsked, handedOver, output.String())
			}
			if tc.wantErr == "" && err != nil {
				t.Fatalf("expected no error, got %v", err)
			}
			if tc.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tc.wantErr)) {
				t.Fatalf("expected an error containing %q, got %v", tc.wantErr, err)
			}
		})
	}
}

func TestRun_ChecksTheApprovalBeforeStarting_BehavioralBDD(t *testing.T) {
	contract := BehavioralContract{
		Behavior:        "An approval that couldn't be asked for is refused before anything starts",
		CurrentImpl:     "loadApproval reads the template, wants a step with trigger: manual that isn't the first, and showAndStart calls it before it shows anything",
		ExpectedOutcome: "An error saying what's wrong with the template, and no run started",
		Rationale:       "By the time the approval is needed everything is waiting for it",
	}
	t.Logf("BEHAVIORAL CONTRACT: %s", contract.Behavior)

	for _, tc := range []struct {
		name     string
		approval string
		wantErr  string
	}{
		{name: "nobody would be asked", approval: strings.Replace(approvalTemplate, "    trigger: manual\n", "", 1), wantErr: "has no step with trigger: manual, so nobody would be asked"},
		{name: "it starts on the step that asks", approval: "- step:\n    name: Apply\n    trigger: manual\n    script:\n      - yago bb pipeline approve -A\n", wantErr: "would start on a step that waits for someone"},
		{name: "it isn't a template", approval: "steps: []\n", wantErr: "isn't a list of Bitbucket steps"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Given: an approval template with something wrong with it
			// When: a pipeline is run with it
			fake, _, err := runHeldPipeline(t, tc.approval)

			// Then: it's refused, and nothing started
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) || len(fake.started) != 0 {
				t.Fatalf("expected an error containing %q and nothing started, got %v and %v", tc.wantErr, err, fake.started)
			}
		})
	}
}

func TestApprove_ApprovesNothingWithoutAYes_BehavioralBDD(t *testing.T) {
	contract := BehavioralContract{
		Behavior:        "approve shows every run that's waiting, and approves none unless yes is typed or auto approve is given",
		CurrentImpl:     "runApprove shows the runs, then returns before approving any for a dry run or when ConfirmTyped doesn't read yes",
		ExpectedOutcome: "Every run shown with what it waits for and its link, nothing approved, and an error for anything but yes",
		Rationale:       "Whoever approves has to be able to read the plans first",
	}
	t.Logf("BEHAVIORAL CONTRACT: %s", contract.Behavior)

	for _, tc := range []struct {
		name    string
		input   string
		args    []string
		wantErr string
	}{
		{name: "a dry run", args: []string{"--dry-run"}},
		{name: "anything but yes", input: "y\n", wantErr: "nothing was approved"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Given: runs left at their approval
			fake, _, err := runHeldPipeline(t, approvalTemplate)
			if err != nil {
				t.Fatal(err)
			}
			waiting, _ := waitingRuns(t, fake)

			// When: approve isn't told yes
			output, _, err := approveCommand(t, waiting, tc.input, tc.args...)

			// Then: the runs are shown, and none of them approved
			if want := "  - service, after cluster\n      https://bitbucket.org/example/desiredstates/pipelines/results/4\n"; !strings.Contains(output.String(), want) {
				t.Fatalf("expected the runs to be shown with %q, got\n%s", want, output.String())
			}
			if len(fake.approved) != 0 {
				t.Fatalf("expected nothing approved, got %v", fake.approved)
			}
			if tc.wantErr == "" && err != nil {
				t.Fatalf("expected no error, got %v", err)
			}
			if tc.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tc.wantErr)) {
				t.Fatalf("expected an error containing %q, got %v", tc.wantErr, err)
			}
		})
	}

	t.Run("no list of runs", func(t *testing.T) {
		// Given: a step yago didn't write, so there's no WAITING_RUNS
		newFakeBitbucket(t)

		// When: approve runs in it
		_, _, err := approveCommand(t, "", "", "-A")

		// Then: it says what's missing
		if err == nil || !strings.Contains(err.Error(), "WAITING_RUNS isn't the list of runs that are waiting") {
			t.Fatalf("expected an error about WAITING_RUNS, got %v", err)
		}
	})
}
