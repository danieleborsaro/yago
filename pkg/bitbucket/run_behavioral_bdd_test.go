package bitbucket

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
)

const runPipelineYAML = `---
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
      depends_on: [cluster]
      steps:
        - template: templates/deploy.yaml
    smoke_test:
      depends_on: [service]
      inputs:
        URL: https://app.example.com/health
      steps:
        - template: templates/smoke-test.yaml
`

func TestBitbucketRepo_SplitsAComponentURL_BehavioralBDD(t *testing.T) {
	contract := BehavioralContract{
		Behavior:        "A component's git URL gives the Bitbucket workspace and repository its run goes to",
		CurrentImpl:     "bitbucketRepo matches SSH to bitbucket.org, ssh.bitbucket.org or altssh.bitbucket.org, scp style or as an ssh URL with an optional port, and HTTPS to bitbucket.org",
		ExpectedOutcome: "The workspace and repository for every form Bitbucket Cloud hands out, and a clear error for any other host",
		Rationale:       "Bitbucket moved SSH to ssh.bitbucket.org, so desired states hold both hosts, and a run must never land somewhere guessed",
	}
	t.Logf("BEHAVIORAL CONTRACT: %s", contract.Behavior)

	for _, tc := range []struct {
		url           string
		wantWorkspace string
		wantRepo      string
		wantErr       string
	}{
		{url: "git@bitbucket.org:example/terraform-app.git", wantWorkspace: "example", wantRepo: "terraform-app"},
		{url: "git@ssh.bitbucket.org:example/terraform-app.git", wantWorkspace: "example", wantRepo: "terraform-app"},
		{url: "ssh://git@bitbucket.org/example/terraform-app.git", wantWorkspace: "example", wantRepo: "terraform-app"},
		{url: "ssh://git@ssh.bitbucket.org/example/terraform-app.git", wantWorkspace: "example", wantRepo: "terraform-app"},
		{url: "ssh://git@altssh.bitbucket.org:443/example/terraform-app.git", wantWorkspace: "example", wantRepo: "terraform-app"},
		{url: "https://bitbucket.org/example/terraform-app", wantWorkspace: "example", wantRepo: "terraform-app"},
		{url: "https://someone@bitbucket.org/example/terraform-app.git", wantWorkspace: "example", wantRepo: "terraform-app"},
		{url: "git@github.com:example/terraform-app.git", wantErr: "isn't a Bitbucket Cloud repository URL"},
		{url: "git@ssh.bitbucket.org.example.com:example/terraform-app.git", wantErr: "isn't a Bitbucket Cloud repository URL"},
	} {
		t.Run("component URL "+tc.url, func(t *testing.T) {
			// Given: a component's git URL
			// When: it's split
			workspace, repo, err := bitbucketRepo(tc.url)

			// Then: the workspace and repository, or an error naming the URL
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) || repositoryName(tc.url) != tc.url {
					t.Fatalf("expected an error containing %q and the URL as its name, got %v and %s", tc.wantErr, err, repositoryName(tc.url))
				}
				return
			}
			if err != nil || workspace != tc.wantWorkspace || repo != tc.wantRepo || repositoryName(tc.url) != workspace+"/"+repo {
				t.Fatalf("expected %s/%s, got %s/%s, %s and %v", tc.wantWorkspace, tc.wantRepo, workspace, repo, repositoryName(tc.url), err)
			}
		})
	}
}

// every run the fake starts goes on for one poll before it finishes, or longer in a slow repository
type fakeBitbucket struct {
	mu        sync.Mutex
	commits   map[string]string
	failRepos map[string]bool
	// by the name of the pipeline the run starts
	failRuns map[string]bool
	// how many more polls a repository's runs go on for
	slowRepos map[string]int
	// how many polls a repository's runs sit at their approval before they finish
	pausedRepos map[string]int
	// a run with a manual step waits at it until it's run, unless it's one that fails before then
	holdsManualSteps bool
	isHeld           map[string]bool
	// which held runs had their step run, each with how many runs had finished by then
	approved     []string
	refusesSteps bool
	started      []startedRun
	repoOf       map[string]string
	nameOf       map[string]string
	polls        map[string]int
	completed    int
	auth         map[string]bool
	// how many state reads still get a 503, as when Bitbucket has a bad few minutes
	outage int
	// the same for tag lookups
	lookupOutage int
}

type startedRun struct {
	repo  string
	query url.Values
	body  string
	// how many runs had finished when this one was started
	finishedBefore int
}

func newFakeBitbucket(t *testing.T, failRepos ...string) *fakeBitbucket {
	t.Helper()
	fake := &fakeBitbucket{
		commits: map[string]string{
			"example/terraform-cluster@2026-12-01.1": "1111111111111111111111111111111111111111",
			"example/terraform-service@2026-12-01.1": "2222222222222222222222222222222222222222",
			"example/terraform-app@2026-12-01.1":     "4444444444444444444444444444444444444444",
			"example/terraform-app@2026-12-01.2":     "5555555555555555555555555555555555555555",
			"example/terraform-bot@2026-12-01.1":     "6666666666666666666666666666666666666666",
			"example/terraform-bot@2026-12-01.2":     "7777777777777777777777777777777777777777",
		},
		failRepos:   map[string]bool{},
		failRuns:    map[string]bool{},
		slowRepos:   map[string]int{},
		pausedRepos: map[string]int{},
		isHeld:      map[string]bool{},
		repoOf:      map[string]string{},
		nameOf:      map[string]string{},
		polls:       map[string]int{},
		auth:        map[string]bool{},
	}
	for _, repo := range failRepos {
		fake.failRepos[repo] = true
	}

	mux := http.NewServeMux()
	mux.HandleFunc("GET /repositories/{workspace}/{repo}/refs/tags/{tag}", func(w http.ResponseWriter, r *http.Request) {
		fake.mu.Lock()
		defer fake.mu.Unlock()
		fake.auth[r.Header.Get("Authorization")] = true
		if fake.lookupOutage > 0 {
			fake.lookupOutage--
			http.Error(w, `{"error": {"message": "service unavailable"}}`, http.StatusServiceUnavailable)
			return
		}
		hash, ok := fake.commits[r.PathValue("workspace")+"/"+r.PathValue("repo")+"@"+r.PathValue("tag")]
		if !ok {
			http.Error(w, `{"error": {"message": "no such tag"}}`, http.StatusNotFound)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"target": map[string]string{"hash": hash}})
	})
	mux.HandleFunc("POST /repositories/{workspace}/{repo}/pipelines", func(w http.ResponseWriter, r *http.Request) {
		fake.mu.Lock()
		defer fake.mu.Unlock()
		fake.auth[r.Header.Get("Authorization")] = true
		body, _ := io.ReadAll(r.Body)
		repo := r.PathValue("workspace") + "/" + r.PathValue("repo")
		fake.started = append(fake.started, startedRun{repo: repo, query: r.URL.Query(), body: string(body), finishedBefore: fake.completed})
		number := len(fake.started)
		uuid := fmt.Sprintf("{run-%d}", number)
		fake.repoOf[uuid], fake.nameOf[uuid] = repo, r.URL.Query().Get("target.selector.pattern")
		fake.isHeld[uuid] = fake.holdsManualSteps && strings.Contains(string(body), "trigger: manual") && !fake.failRuns[fake.nameOf[uuid]]
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(map[string]any{"uuid": uuid, "build_number": number, "state": map[string]string{"name": "PENDING"}})
	})
	mux.HandleFunc("GET /repositories/{workspace}/{repo}/pipelines/{uuid}", func(w http.ResponseWriter, r *http.Request) {
		fake.mu.Lock()
		defer fake.mu.Unlock()
		if fake.outage > 0 {
			fake.outage--
			http.Error(w, `{"error": {"message": "service unavailable"}}`, http.StatusServiceUnavailable)
			return
		}
		uuid := r.PathValue("uuid")
		fake.polls[uuid]++
		pausesAt := 2 + fake.slowRepos[fake.repoOf[uuid]]
		finishesAt := pausesAt + fake.pausedRepos[fake.repoOf[uuid]]
		stage := "RUNNING"
		if fake.polls[uuid] >= pausesAt {
			stage = "PAUSED"
		}
		state := map[string]any{"name": "IN_PROGRESS", "stage": map[string]string{"name": stage}}
		if fake.polls[uuid] >= finishesAt && !fake.isHeld[uuid] {
			result := "SUCCESSFUL"
			if fake.failRepos[fake.repoOf[uuid]] || fake.failRuns[fake.nameOf[uuid]] {
				result = "FAILED"
			}
			state = map[string]any{"name": "COMPLETED", "result": map[string]string{"name": result}}
			if fake.polls[uuid] == finishesAt {
				fake.completed++
			}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"uuid": uuid, "state": state})
	})
	mux.HandleFunc("GET /repositories/{workspace}/{repo}/pipelines/{uuid}/steps", func(w http.ResponseWriter, r *http.Request) {
		fake.mu.Lock()
		defer fake.mu.Unlock()
		state := map[string]any{"name": "COMPLETED"}
		if fake.isHeld[r.PathValue("uuid")] {
			state = map[string]any{"name": "PENDING", "stage": map[string]string{"name": "PAUSED"}}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"values": []any{
			map[string]any{"uuid": "{plan}", "state": map[string]any{"name": "COMPLETED"}},
			map[string]any{"uuid": "{apply}", "state": state},
		}})
	})
	mux.HandleFunc("POST /repositories/{workspace}/{repo}/pipelines/{uuid}/steps/{step}/start", func(w http.ResponseWriter, r *http.Request) {
		fake.mu.Lock()
		defer fake.mu.Unlock()
		uuid := r.PathValue("uuid")
		if fake.refusesSteps || !fake.isHeld[uuid] || r.PathValue("step") != "{apply}" {
			http.Error(w, `{"error": {"message": "can not resume"}}`, http.StatusConflict)
			return
		}
		// it runs from here on, the same as one with no manual step does from its start
		fake.isHeld[uuid], fake.polls[uuid] = false, 0
		fake.approved = append(fake.approved, fmt.Sprintf("%s after %d", fake.nameOf[uuid], fake.completed))
		w.WriteHeader(http.StatusAccepted)
	})

	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)
	originalURL, originalInterval, originalDelay := bitbucketAPIURL, pollInterval, retryDelay
	bitbucketAPIURL, pollInterval, retryDelay = server.URL, 0, 0
	t.Cleanup(func() { bitbucketAPIURL, pollInterval, retryDelay = originalURL, originalInterval, originalDelay })
	t.Setenv("BITBUCKET_TOKEN", "example-access-token")
	return fake
}

func runFixture(t *testing.T) (string, string, string) {
	t.Helper()
	repo := t.TempDir()
	writeFiles(t, repo, map[string]string{
		"example/app/pipeline.yaml": runPipelineYAML,
		"templates/deploy.yaml":     deployTemplate,
		"templates/smoke-test.yaml": smokeTestTemplate,
	})
	return repo, filepath.Join(repo, "example/app/pipeline.yaml"), writeExampleDesiredStates(t)
}

// each node's block in run's plan, by the node's name
func planBlocks(plan string) map[string]string {
	blocks := map[string]string{}
	var name string
	for line := range strings.SplitSeq(plan, "\n") {
		if rest, ok := strings.CutPrefix(line, "  - "); ok {
			name, _, _ = strings.Cut(rest, ",")
		}
		if name != "" && strings.HasPrefix(line, "  ") {
			blocks[name] += line + "\n"
		}
	}
	return blocks
}

func runCommand(t *testing.T, input string, args ...string) (*bytes.Buffer, *bytes.Buffer, error) {
	t.Helper()
	logs := captureLogs(t)
	var prompt bytes.Buffer
	cmd := newPipelineCommand()
	cmd.SetArgs(append([]string{"run"}, args...))
	cmd.SetIn(strings.NewReader(input))
	cmd.SetErr(&prompt)
	// cobra prints the usage to out, so it's kept with the rest for a test to check
	cmd.SetOut(&prompt)
	return &prompt, logs, cmd.Execute()
}

func TestRun_StartsEachNodeOnceItsDependenciesSucceed_BehavioralBDD(t *testing.T) {
	contract := BehavioralContract{
		Behavior:        "run starts every node's run in its own repository once the nodes it depends on have succeeded, and waits for them all",
		CurrentImpl:     "runPipeline shows each run, asks for yes, then startAndWait posts each rendered pipeline as an on-demand run on the commit the component's tag points at and polls them",
		ExpectedOutcome: "The cluster runs first, the service once the cluster has succeeded, the smoke test last in the repository yago runs from",
		Rationale:       "A node deployed before what it depends on would fail or deploy against stale infrastructure, and nothing should start unseen",
	}
	t.Logf("BEHAVIORAL CONTRACT: %s", contract.Behavior)

	// Given: a fake Bitbucket, and a pipeline where the service waits for the cluster and the smoke test for the service
	fake := newFakeBitbucket(t)
	repo, pipelineFile, desiredStates := runFixture(t)
	save := filepath.Join(t.TempDir(), "out")

	// When: it's run for dev and yes is typed
	prompt, _, err := runCommand(t, "yes\n", "-f", pipelineFile, "-p", repo, "-D", desiredStates, "-e", "dev", "-s", save,
		"--repo", "example/desiredstates", "--commit", "3333333333333333333333333333333333333333")
	if err != nil {
		t.Fatal(err)
	}

	// Then: every run was shown before anything started, with what it waits for, where it runs and where its entry is from
	for _, want := range []string{
		"each with DESIREDSTATES_COMMIT=3333333333333333333333333333333333333333",
		"  - cluster\n      runs in example/terraform-cluster at 2026-12-01.1 (111111111111) for dev\n      entry from " + pipelineFile + "\n",
		"  - service, after cluster\n      runs in example/terraform-service at 2026-12-01.1 (222222222222) for dev\n",
		"  - smoke_test, after service\n      runs in example/desiredstates at 333333333333\n",
		"      pipeline written to " + filepath.Join(save, "smoke_test.yaml") + "\n",
	} {
		if !strings.Contains(prompt.String(), want) {
			t.Fatalf("expected the plan to show %q, got\n%s", want, prompt.String())
		}
	}

	// Then: the runs started in dependency order, each after the one before it had finished
	var order []string
	for _, run := range fake.started {
		order = append(order, fmt.Sprintf("%s after %d", run.repo, run.finishedBefore))
	}
	want := []string{"example/terraform-cluster after 0", "example/terraform-service after 1", "example/desiredstates after 2"}
	if !reflect.DeepEqual(order, want) {
		t.Fatalf("expected %v, got %v", want, order)
	}

	// Then: each run went to its commit as the custom pipeline named after its node, carrying the pipeline written for it
	cluster := fake.started[0]
	for key, value := range map[string]string{
		"target.type":             "pipeline_commit_target",
		"target.commit.hash":      "1111111111111111111111111111111111111111",
		"target.selector.type":    "custom",
		"target.selector.pattern": "cluster",
	} {
		if cluster.query.Get(key) != value {
			t.Fatalf("expected %s=%s on the cluster's run, got %v", key, value, cluster.query)
		}
	}
	written, err := os.ReadFile(filepath.Join(save, "cluster.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	if cluster.body != string(written) {
		t.Fatalf("expected the cluster's run to carry its written pipeline\nposted:\n%s\nwritten:\n%s", cluster.body, written)
	}
	if smoke := fake.started[2]; smoke.query.Get("target.commit.hash") != "3333333333333333333333333333333333333333" {
		t.Fatalf("expected the smoke test on the commit yago runs from, got %v", smoke.query)
	}

	// Then: every run got the commit yago runs from as a variable, for its runner to check the desired states out at
	for _, run := range fake.started {
		if run.query.Get("variables[0].key") != "DESIREDSTATES_COMMIT" || run.query.Get("variables[0].value") != "3333333333333333333333333333333333333333" {
			t.Fatalf("expected %s's run to get DESIREDSTATES_COMMIT, got %v", run.repo, run.query)
		}
	}

	// Then: every call carried the token
	if !reflect.DeepEqual(fake.auth, map[string]bool{"Bearer example-access-token": true}) {
		t.Fatalf("expected every call to carry the bearer token, got %v", fake.auth)
	}
}

func TestRun_KeepsWaitingThroughABitbucketOutage_BehavioralBDD(t *testing.T) {
	contract := BehavioralContract{
		Behavior:        "A run keeps being waited for while Bitbucket answers its state reads with 429 or 5xx",
		CurrentImpl:     "startAndWait only counts a failed state read towards giving up when Bitbucket refused it for good",
		ExpectedOutcome: "Every node still succeeds after more failed reads than yago gives up after",
		Rationale:       "A few bad minutes at Bitbucket shouldn't mark a deploy unknown and stop everything after it while the run carries on",
	}
	t.Logf("BEHAVIORAL CONTRACT: %s", contract.Behavior)

	// Given: a fake Bitbucket answering more state reads with 503 than yago gives up after
	fake := newFakeBitbucket(t)
	fake.outage = maxStateFailures + 2
	repo, pipelineFile, desiredStates := runFixture(t)

	// When: it's run with auto approve
	_, logs, err := runCommand(t, "", "-f", pipelineFile, "-p", repo, "-D", desiredStates, "-e", "dev", "-s", t.TempDir(),
		"--repo", "example/desiredstates", "--commit", "3333333333333333333333333333333333333333", "-A")

	// Then: every node succeeded once Bitbucket answered again
	if err != nil {
		t.Fatalf("expected every node to succeed after the outage, got %v", err)
	}
	for _, want := range []string{"cluster: SUCCESSFUL", "service: SUCCESSFUL", "smoke_test: SUCCESSFUL"} {
		if !strings.Contains(logs.String(), want) {
			t.Fatalf("expected the summary to contain %q, got\n%s", want, logs.String())
		}
	}
}

func TestRun_StopsWhatDependsOnAFailure_BehavioralBDD(t *testing.T) {
	contract := BehavioralContract{
		Behavior:        "A node whose dependency fails is never started, and run fails naming every node that didn't succeed",
		CurrentImpl:     "startAndWait only starts a node once all its dependencies are SUCCESSFUL and marks the rest as not started",
		ExpectedOutcome: "Only the cluster's run is started, and the error names the cluster, the service and the smoke test once, without the usage",
		Rationale:       "Deploying on top of a failed dependency spreads the failure, and the main pipeline has to go red so someone looks",
	}
	t.Logf("BEHAVIORAL CONTRACT: %s", contract.Behavior)

	// Given: a fake Bitbucket where the cluster's run fails
	fake := newFakeBitbucket(t, "example/terraform-cluster")
	repo, pipelineFile, desiredStates := runFixture(t)

	// When: it's run with auto approve
	prompt, _, err := runCommand(t, "", "-f", pipelineFile, "-p", repo, "-D", desiredStates, "-e", "dev", "-s", t.TempDir(),
		"--repo", "example/desiredstates", "--commit", "3333333333333333333333333333333333333333", "-A")

	// Then: only the cluster started, and all three nodes are named as not succeeding
	if len(fake.started) != 1 || fake.started[0].repo != "example/terraform-cluster" {
		t.Fatalf("expected only the cluster to start, got %v", fake.started)
	}
	if err == nil || !strings.Contains(err.Error(), "3 node(s) didn't succeed, cluster, service, smoke_test") {
		t.Fatalf("expected an error naming the three nodes, got %v", err)
	}

	// Then: cobra prints neither the usage, as nothing was wrong with the flags, nor the error, which yago's main prints
	if strings.Contains(prompt.String(), "Usage:") || strings.Contains(prompt.String(), "Error:") {
		t.Fatalf("expected cobra to print neither the usage nor the error after a node failed, got\n%s", prompt.String())
	}
}

func TestRun_StartsNothingNewOnceANodeFails_BehavioralBDD(t *testing.T) {
	contract := BehavioralContract{
		Behavior:        "Once a node fails nothing new starts, whether it depends on that node or not, and the runs already going are waited for",
		CurrentImpl:     "startAndWait notes the first node to fail without soft_fail, marks every node not yet started as not started, and keeps polling the runs already going until they finish",
		ExpectedOutcome: "The service, started alongside the failing cluster, is polled until it succeeds, the smoke test waiting on it never starts, and run fails naming the cluster and the smoke test",
		Rationale:       "Starting more deploys after one has failed spreads the damage, and stopping a run partway can leave an apply half done and its state locked",
	}
	t.Logf("BEHAVIORAL CONTRACT: %s", contract.Behavior)

	// Given: a fake Bitbucket where the cluster's run fails while the service's, which no longer depends on it, is still going
	fake := newFakeBitbucket(t, "example/terraform-cluster")
	fake.slowRepos["example/terraform-service"] = 2
	repo, pipelineFile, desiredStates := runFixture(t)
	writeFiles(t, repo, map[string]string{"example/app/pipeline.yaml": strings.Replace(runPipelineYAML, "      depends_on: [cluster]\n", "", 1)})

	// When: it's run with auto approve
	_, logs, err := runCommand(t, "", "-f", pipelineFile, "-p", repo, "-D", desiredStates, "-e", "dev", "-s", t.TempDir(),
		"--repo", "example/desiredstates", "--commit", "3333333333333333333333333333333333333333", "-A")

	// Then: only the cluster and the service started, and the service was waited for until it succeeded
	var started []string
	for _, run := range fake.started {
		started = append(started, run.repo)
	}
	if want := []string{"example/terraform-cluster", "example/terraform-service"}; !reflect.DeepEqual(started, want) {
		t.Fatalf("expected only %v to start, got %v", want, started)
	}
	for _, want := range []string{
		"Node 'cluster' failed, so nothing else starts",
		"Node 'smoke_test' not started, nothing else starts after cluster failed",
		"service: SUCCESSFUL",
	} {
		if !strings.Contains(logs.String(), want) {
			t.Fatalf("expected the log to contain %q, got\n%s", want, logs.String())
		}
	}

	// Then: run fails naming the cluster and the smoke test, not the service
	if err == nil || !strings.Contains(err.Error(), "2 node(s) didn't succeed, cluster, smoke_test") {
		t.Fatalf("expected an error naming the cluster and the smoke test, got %v", err)
	}
}

func TestRun_ASoftFailingNodeHoldsNothingUp_BehavioralBDD(t *testing.T) {
	contract := BehavioralContract{
		Behavior:        "A node with soft_fail true can fail without stopping anything, what depends on it starts anyway and run's result leaves it out",
		CurrentImpl:     "startAndWait counts a soft failing node as done for what depends on it and never stops new starts for it, and the summary leaves it out of the failures",
		ExpectedOutcome: "The cluster's run fails, the service and the smoke test still start in order, and run succeeds, showing the cluster as soft fail in the plan and the summary",
		Rationale:       "A check whose failure shouldn't hold a deploy up, like a flaky smoke test, still needs to run and be seen",
	}
	t.Logf("BEHAVIORAL CONTRACT: %s", contract.Behavior)

	// Given: a fake Bitbucket where the cluster's run fails, and the cluster set to soft fail
	fake := newFakeBitbucket(t, "example/terraform-cluster")
	repo, pipelineFile, desiredStates := runFixture(t)
	writeFiles(t, repo, map[string]string{"example/app/pipeline.yaml": strings.Replace(runPipelineYAML,
		"desiredstate: example/app/cluster/deploy/desiredstate.yaml\n",
		"desiredstate: example/app/cluster/deploy/desiredstate.yaml\n      soft_fail: true\n", 1)})

	// When: it's run with auto approve
	prompt, logs, err := runCommand(t, "", "-f", pipelineFile, "-p", repo, "-D", desiredStates, "-e", "dev", "-s", t.TempDir(),
		"--repo", "example/desiredstates", "--commit", "3333333333333333333333333333333333333333", "-A")

	// Then: run succeeds, every node having started once what it depends on finished
	if err != nil {
		t.Fatalf("expected run to succeed with only a soft failure, got %v", err)
	}
	var order []string
	for _, run := range fake.started {
		order = append(order, fmt.Sprintf("%s after %d", run.repo, run.finishedBefore))
	}
	if want := []string{"example/terraform-cluster after 0", "example/terraform-service after 1", "example/desiredstates after 2"}; !reflect.DeepEqual(order, want) {
		t.Fatalf("expected %v, got %v", want, order)
	}

	// Then: the plan and the summary show the cluster as soft fail
	blocks := planBlocks(prompt.String())
	for _, name := range []string{"cluster", "service", "smoke_test"} {
		if strings.Contains(blocks[name], ", soft fail") != (name == "cluster") {
			t.Fatalf("expected only the cluster's run to be shown as soft fail, got\n%s", prompt.String())
		}
	}
	if !strings.Contains(logs.String(), "cluster: FAILED, soft fail") {
		t.Fatalf("expected the summary to show the cluster as FAILED, soft fail, got\n%s", logs.String())
	}
}

func TestRun_DoesNotWaitForANodeThatSaysNotTo_BehavioralBDD(t *testing.T) {
	contract := BehavioralContract{
		Behavior:        "A node with wait_for_returned_status false is started and not waited for, it counts as succeeded once its run has started",
		CurrentImpl:     "startAndWait records such a node as started, not waited for, once its run is posted and never polls it, and its dependants and the exit code treat that as success",
		ExpectedOutcome: "The cluster's run is never polled, the service starts before any run has finished, the smoke test once the service has, and run succeeds saying the cluster isn't waited for in the plan and the summary",
		Rationale:       "A run waiting on a person, such as an approval, would otherwise keep yago's own step running and billing until someone runs it",
	}
	t.Logf("BEHAVIORAL CONTRACT: %s", contract.Behavior)

	// Given: a fake Bitbucket, and the pipeline with the cluster not waited for and the service saying it is
	fake := newFakeBitbucket(t)
	repo, pipelineFile, desiredStates := runFixture(t)
	notWaited := strings.Replace(runPipelineYAML,
		"desiredstate: example/app/cluster/deploy/desiredstate.yaml\n",
		"desiredstate: example/app/cluster/deploy/desiredstate.yaml\n      wait_for_returned_status: false\n", 1)
	writeFiles(t, repo, map[string]string{
		"example/app/pipeline.yaml": strings.Replace(notWaited,
			"desiredstate: example/app/service/deploy/desiredstate.yaml\n",
			"desiredstate: example/app/service/deploy/desiredstate.yaml\n      wait_for_returned_status: true\n", 1),
	})

	// When: it's run with auto approve
	prompt, logs, err := runCommand(t, "", "-f", pipelineFile, "-p", repo, "-D", desiredStates, "-e", "dev", "-s", t.TempDir(),
		"--repo", "example/desiredstates", "--commit", "3333333333333333333333333333333333333333", "-A")
	if err != nil {
		t.Fatal(err)
	}

	// Then: the plan showed only the cluster as not waited for, before anything started
	for name, block := range planBlocks(prompt.String()) {
		if strings.Contains(block, ", not waited for") != (name == "cluster") {
			t.Fatalf("expected only the cluster's run to be shown as not waited for, got\n%s", prompt.String())
		}
	}

	// Then: the cluster's run was never polled, the service started before any run had finished, and the smoke test,
	// which doesn't set it so is waited for, started once the service had finished
	if fake.polls["{run-1}"] != 0 {
		t.Fatalf("expected the cluster's run never to be polled, got %d polls", fake.polls["{run-1}"])
	}
	var order []string
	for _, run := range fake.started {
		order = append(order, fmt.Sprintf("%s after %d", run.repo, run.finishedBefore))
	}
	want := []string{"example/terraform-cluster after 0", "example/terraform-service after 0", "example/desiredstates after 1"}
	if !reflect.DeepEqual(order, want) {
		t.Fatalf("expected %v, got %v", want, order)
	}

	// Then: the summary says the cluster was started and not waited for
	if !strings.Contains(logs.String(), "cluster: started, not waited for") {
		t.Fatalf("expected the summary to show the cluster as started, not waited for, got\n%s", logs.String())
	}
}

func TestRun_LeavesAnApprovalToSomeone_BehavioralBDD(t *testing.T) {
	contract := BehavioralContract{
		Behavior:        "A node with wait_for_approval false is waited for as far as its approval, then it counts as succeeded",
		CurrentImpl:     "poll settles such a node once its run is paused, and its dependants and the exit code treat that as success, while a run failing before then fails like any other",
		ExpectedOutcome: "The service starts while the cluster waits for approval and run succeeds, a cluster failing before that fails run, and without the setting the service waits for the cluster to finish",
		Rationale:       "A plan that fails has to fail the deploy, but waiting for somebody to run the apply would keep yago's own step running and billing until they do",
	}
	t.Logf("BEHAVIORAL CONTRACT: %s", contract.Behavior)

	const notWaitedForApproval = "      wait_for_approval: false\n"
	for _, tc := range []struct {
		name      string
		setting   string
		pausedFor int
		failRepos []string
		wantOrder []string
		wantLog   string
		wantErr   string
	}{
		{
			name:      "at its approval",
			setting:   notWaitedForApproval,
			pausedFor: 3,
			wantOrder: []string{"example/terraform-cluster after 0", "example/terraform-service after 0", "example/desiredstates after 1"},
			wantLog:   "cluster: waiting for approval",
		},
		{
			name:      "failing before its approval",
			setting:   notWaitedForApproval,
			failRepos: []string{"example/terraform-cluster"},
			wantOrder: []string{"example/terraform-cluster after 0"},
			wantLog:   "cluster: FAILED",
			wantErr:   "3 node(s) didn't succeed, cluster, service, smoke_test",
		},
		{
			name:      "waited for all the way without the setting",
			pausedFor: 3,
			wantOrder: []string{"example/terraform-cluster after 0", "example/terraform-service after 1", "example/desiredstates after 2"},
			wantLog:   "cluster: SUCCESSFUL",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Given: a fake Bitbucket where the cluster's run stops at its approval or fails, and the cluster with or without the setting
			fake := newFakeBitbucket(t, tc.failRepos...)
			fake.pausedRepos["example/terraform-cluster"] = tc.pausedFor
			repo, pipelineFile, desiredStates := runFixture(t)
			writeFiles(t, repo, map[string]string{"example/app/pipeline.yaml": strings.Replace(runPipelineYAML,
				"desiredstate: example/app/cluster/deploy/desiredstate.yaml\n",
				"desiredstate: example/app/cluster/deploy/desiredstate.yaml\n"+tc.setting, 1)})

			// When: it's run with auto approve
			prompt, logs, err := runCommand(t, "", "-f", pipelineFile, "-p", repo, "-D", desiredStates, "-e", "dev", "-s", t.TempDir(),
				"--repo", "example/desiredstates", "--commit", "3333333333333333333333333333333333333333", "-A")

			// Then: run only fails when the cluster failed before its approval
			if tc.wantErr == "" && err != nil {
				t.Fatalf("expected no error, got %v", err)
			}
			if tc.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tc.wantErr)) {
				t.Fatalf("expected an error containing %q, got %v", tc.wantErr, err)
			}

			// Then: the service started while the cluster was at its approval, or not until it had finished
			var order []string
			for _, run := range fake.started {
				order = append(order, fmt.Sprintf("%s after %d", run.repo, run.finishedBefore))
			}
			if !reflect.DeepEqual(order, tc.wantOrder) {
				t.Fatalf("expected %v, got %v", tc.wantOrder, order)
			}

			// Then: the plan says so for the cluster only, and the summary says how it was left
			for name, block := range planBlocks(prompt.String()) {
				if strings.Contains(block, ", waited for as far as its approval") != (name == "cluster" && tc.setting != "") {
					t.Fatalf("expected only a cluster with the setting to be shown as waited for as far as its approval, got\n%s", prompt.String())
				}
			}
			if !strings.Contains(logs.String(), tc.wantLog) {
				t.Fatalf("expected the summary to contain %q, got\n%s", tc.wantLog, logs.String())
			}
		})
	}
}

func TestRun_StartsNothingWithoutAYes_BehavioralBDD(t *testing.T) {
	contract := BehavioralContract{
		Behavior:        "Nothing is started unless yes is typed, auto approve is given, and a dry run never starts anything",
		CurrentImpl:     "runPipeline shows the runs, then returns before starting any unless confirmTyped reads yes or auto approve is set, and dry run returns after showing them",
		ExpectedOutcome: "No run started and an error for anything but yes, no run started and no error for a dry run",
		Rationale:       "Starting deploys in other repositories is a change nobody should make without having seen it",
	}
	t.Logf("BEHAVIORAL CONTRACT: %s", contract.Behavior)

	for _, tc := range []struct {
		name    string
		input   string
		extra   []string
		wantErr string
	}{
		{name: "anything but yes", input: "y\n", wantErr: "nothing was started"},
		{name: "no answer at all", input: "", wantErr: "nothing was started"},
		{name: "a dry run", input: "", extra: []string{"--dry-run"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Given: a fake Bitbucket and the run pipeline
			fake := newFakeBitbucket(t)
			repo, pipelineFile, desiredStates := runFixture(t)

			// When: it's run
			args := append([]string{"-f", pipelineFile, "-p", repo, "-D", desiredStates, "-e", "dev", "-s", t.TempDir(),
				"--repo", "example/desiredstates", "--commit", "3333333333333333333333333333333333333333"}, tc.extra...)
			_, _, err := runCommand(t, tc.input, args...)

			// Then: nothing started
			if len(fake.started) != 0 {
				t.Fatalf("expected no run to start, got %v", fake.started)
			}
			if tc.wantErr == "" && err != nil {
				t.Fatalf("expected no error, got %v", err)
			}
			if tc.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tc.wantErr)) {
				t.Fatalf("expected an error containing %q, got %v", tc.wantErr, err)
			}
		})
	}

	t.Run("no token", func(t *testing.T) {
		// Given: no BITBUCKET_TOKEN
		fake := newFakeBitbucket(t)
		t.Setenv("BITBUCKET_TOKEN", "")
		repo, pipelineFile, desiredStates := runFixture(t)

		// When: it's run
		_, _, err := runCommand(t, "yes\n", "-f", pipelineFile, "-p", repo, "-D", desiredStates, "-e", "dev", "-s", t.TempDir(), "-A")

		// Then: it says what's missing and starts nothing
		if err == nil || !strings.Contains(err.Error(), "BITBUCKET_TOKEN") || len(fake.started) != 0 {
			t.Fatalf("expected an error about BITBUCKET_TOKEN and nothing started, got %v and %v", err, fake.started)
		}
	})

	t.Run("no commit", func(t *testing.T) {
		// Given: no --commit, outside a Bitbucket pipeline
		fake := newFakeBitbucket(t)
		t.Setenv("BITBUCKET_COMMIT", "")
		repo, pipelineFile, desiredStates := runFixture(t)

		// When: it's run
		_, _, err := runCommand(t, "yes\n", "-f", pipelineFile, "-p", repo, "-D", desiredStates, "-e", "dev", "-s", t.TempDir(),
			"--repo", "example/desiredstates", "-A")

		// Then: it asks for the commit every run gets and starts nothing
		if err == nil || !strings.Contains(err.Error(), "give the commit yago runs from as --commit") || len(fake.started) != 0 {
			t.Fatalf("expected an error asking for --commit and nothing started, got %v and %v", err, fake.started)
		}
	})
}
