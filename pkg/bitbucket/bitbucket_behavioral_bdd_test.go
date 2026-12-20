package bitbucket

import (
	"errors"
	"io"
	"net"
	"net/http"
	"path/filepath"
	"reflect"
	"strings"
	"syscall"
	"testing"
	"testing/iotest"
	"testing/synctest"
	"time"
)

type answer func(request *http.Request) (*http.Response, error)

// gives each request the next of its answers, and the last one to any after that
type scriptedBitbucket struct {
	answers []answer
	methods []string
}

func (s *scriptedBitbucket) RoundTrip(request *http.Request) (*http.Response, error) {
	s.methods = append(s.methods, request.Method)
	return s.answers[min(len(s.methods), len(s.answers))-1](request)
}

func (s *scriptedBitbucket) client() *bitbucketClient {
	client := newBitbucketClient("example-access-token")
	client.http.Transport = s
	return client
}

func answering(status int, body, retryAfter string) answer {
	return func(*http.Request) (*http.Response, error) {
		header := http.Header{}
		if retryAfter != "" {
			header.Set("Retry-After", retryAfter)
		}
		return &http.Response{StatusCode: status, Header: header, Body: io.NopCloser(strings.NewReader(body))}, nil
	}
}

func resettingTheConnection(*http.Request) (*http.Response, error) {
	return nil, &net.OpError{Op: "read", Net: "tcp", Err: syscall.ECONNRESET}
}

func neverAnswering(request *http.Request) (*http.Response, error) {
	<-request.Context().Done()
	return nil, request.Context().Err()
}

func breakingOffHalfway(*http.Request) (*http.Response, error) {
	body := io.MultiReader(strings.NewReader(`{"target": {"ha`), iotest.ErrReader(syscall.ECONNRESET))
	return &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: io.NopCloser(body)}, nil
}

const exampleCommit = `{"target": {"hash": "4444444444444444444444444444444444444444"}}`

func TestCommitOf_AsksAgainThroughABadMoment_BehavioralBDD(t *testing.T) {
	contract := BehavioralContract{
		Behavior:        "Looking up the commit of a tag or branch survives a dropped connection, a timeout or Bitbucket being briefly unwell",
		CurrentImpl:     "commitOf reads through getWithRetry, which waits up to a second before its second attempt, at least half of that",
		ExpectedOutcome: "The commit from the second attempt, after a short wait, whatever went wrong with the first",
		Rationale:       "One dropped connection would otherwise leave an environment undeployed until someone noticed and ran it again",
	}
	t.Logf("BEHAVIORAL CONTRACT: %s", contract.Behavior)

	for _, tc := range []struct {
		name  string
		first answer
		// how long the first attempt itself takes
		takes time.Duration
	}{
		{name: "the connection is reset", first: resettingTheConnection},
		{name: "it never answers", first: neverAnswering, takes: 30 * time.Second},
		{name: "the connection goes halfway through the answer", first: breakingOffHalfway},
		{name: "408", first: answering(http.StatusRequestTimeout, "", "")},
		{name: "429", first: answering(http.StatusTooManyRequests, "", "")},
		{name: "500", first: answering(http.StatusInternalServerError, "", "")},
		{name: "502", first: answering(http.StatusBadGateway, "", "")},
		{name: "503", first: answering(http.StatusServiceUnavailable, "", "")},
		{name: "504", first: answering(http.StatusGatewayTimeout, "", "")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			captureLogs(t)
			synctest.Test(t, func(t *testing.T) {
				// Given: a Bitbucket that fails once and is fine after that
				bitbucket := &scriptedBitbucket{answers: []answer{tc.first, answering(http.StatusOK, exampleCommit, "")}}
				start := time.Now()

				// When: a tag's commit is looked up
				commit, err := bitbucket.client().commitOf("example", "terraform-app", "tags", "2026-12-01.1")

				// Then: the second attempt gets it, after the wait
				if err != nil || commit != "4444444444444444444444444444444444444444" || len(bitbucket.methods) != 2 {
					t.Fatalf("expected the commit from the second attempt, got %q and %v after %d", commit, err, len(bitbucket.methods))
				}
				if waited := time.Since(start) - tc.takes; waited < time.Second/2 || waited > time.Second {
					t.Fatalf("expected to wait between half a second and a second, waited %s", waited)
				}
			})
		})
	}
}

func TestCommitOf_GivesUpAfterThreeAttempts_BehavioralBDD(t *testing.T) {
	contract := BehavioralContract{
		Behavior:        "A lookup that keeps failing gives up rather than holding everything else up",
		CurrentImpl:     "getWithRetry makes three attempts at most, waiting up to twice as long before each one",
		ExpectedOutcome: "Three attempts, a longer wait before the third than the second can have, and an error with the last answer in it",
		Rationale:       "A Bitbucket that's really down should fail the one environment and say so, not hang the pipeline",
	}
	t.Logf("BEHAVIORAL CONTRACT: %s", contract.Behavior)
	captureLogs(t)

	synctest.Test(t, func(t *testing.T) {
		// Given: a Bitbucket that only ever answers 503
		bitbucket := &scriptedBitbucket{answers: []answer{answering(http.StatusServiceUnavailable, "down for maintenance", "")}}
		start := time.Now()

		// When: a branch's commit is looked up
		_, err := bitbucket.client().commitOf("example", "terraform-app", "branches", "main")

		// Then: it stops after the third, having waited for each retry
		if err == nil || !strings.Contains(err.Error(), "gave up after 3 attempts") || !strings.Contains(err.Error(), "down for maintenance") || len(bitbucket.methods) != 3 {
			t.Fatalf("expected it to give up after three attempts with the last answer, got %v after %d", err, len(bitbucket.methods))
		}
		if waited := time.Since(start); waited < 1500*time.Millisecond || waited > 3*time.Second {
			t.Fatalf("expected to wait between 1.5 and 3 seconds in all, waited %s", waited)
		}
	})
}

func TestCommitOf_TakesNoForAnAnswer_BehavioralBDD(t *testing.T) {
	contract := BehavioralContract{
		Behavior:        "A lookup Bitbucket refuses, or answers with something that isn't a commit, fails straight away",
		CurrentImpl:     "getWithRetry only asks again when there was no whole answer, or it was a 408, a 429 or one of the 5xx that pass",
		ExpectedOutcome: "One attempt, no wait and the refusal as the error",
		Rationale:       "A missing tag or a token without access won't change by asking again, so waiting only delays finding out",
	}
	t.Logf("BEHAVIORAL CONTRACT: %s", contract.Behavior)

	for _, tc := range []struct {
		name string
		only answer
		want string
	}{
		{name: "400", only: answering(http.StatusBadRequest, "", ""), want: "answered 400"},
		{name: "401", only: answering(http.StatusUnauthorized, "", ""), want: "answered 401"},
		{name: "403", only: answering(http.StatusForbidden, "", ""), want: "answered 403"},
		{name: "404", only: answering(http.StatusNotFound, "no such tag", ""), want: "no such tag"},
		{name: "404 that asks to wait", only: answering(http.StatusNotFound, "no such tag", "1"), want: "no such tag"},
		{name: "501", only: answering(http.StatusNotImplemented, "", ""), want: "answered 501"},
		{name: "not JSON", only: answering(http.StatusOK, "<html>", ""), want: "isn't the JSON expected"},
		{name: "no commit", only: answering(http.StatusOK, "{}", ""), want: "gave no commit"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				// Given: a Bitbucket that won't give the commit
				bitbucket := &scriptedBitbucket{answers: []answer{tc.only}}
				start := time.Now()

				// When: it's looked up
				_, err := bitbucket.client().commitOf("example", "terraform-app", "tags", "2026-12-01.1")

				// Then: that's the answer
				if err == nil || !strings.Contains(err.Error(), tc.want) || len(bitbucket.methods) != 1 || time.Since(start) > 0 {
					t.Fatalf("expected %q from one attempt, got %v after %d and %s", tc.want, err, len(bitbucket.methods), time.Since(start))
				}
			})
		})
	}
}

func TestCommitOf_WaitsAsLongAsBitbucketAsks_BehavioralBDD(t *testing.T) {
	contract := BehavioralContract{
		Behavior:        "A lookup never comes back sooner than Bitbucket asked, and doesn't sit out a wait longer than 30 seconds",
		CurrentImpl:     "getWithRetry waits for the longer of its own wait and Retry-After, in seconds or as a date, and gives up when that's over maxRetryWait",
		ExpectedOutcome: "The wait asked for when it's a short one, yago's own when there's nothing to go by, and an immediate error naming a long one",
		Rationale:       "Coming back early keeps a rate limit going, and an hour's wait would be spent paying for a pipeline that does nothing",
	}
	t.Logf("BEHAVIORAL CONTRACT: %s", contract.Behavior)

	for _, tc := range []struct {
		name       string
		retryAfter func(now time.Time) string
		least      time.Duration
		most       time.Duration
		wantErr    string
	}{
		{name: "in seconds", retryAfter: func(time.Time) string { return "7" }, least: 7 * time.Second, most: 7 * time.Second},
		{name: "as a date", retryAfter: func(now time.Time) string { return now.Add(7 * time.Second).UTC().Format(http.TimeFormat) }, least: 7 * time.Second, most: 7 * time.Second},
		{name: "the longest it waits", retryAfter: func(time.Time) string { return "30" }, least: 30 * time.Second, most: 30 * time.Second},
		{name: "none at all", retryAfter: func(time.Time) string { return "0" }, least: time.Second / 2, most: time.Second},
		{name: "a date that's past", retryAfter: func(now time.Time) string { return now.Add(-time.Hour).UTC().Format(http.TimeFormat) }, least: time.Second / 2, most: time.Second},
		{name: "neither", retryAfter: func(time.Time) string { return "soon" }, least: time.Second / 2, most: time.Second},
		{name: "an hour", retryAfter: func(time.Time) string { return "3600" }, wantErr: "asked to be left alone for 1h0m0s"},
		{name: "longer than a duration holds", retryAfter: func(time.Time) string { return "99999999999" }, wantErr: "asked to be left alone for"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			captureLogs(t)
			synctest.Test(t, func(t *testing.T) {
				// Given: a Bitbucket that says when to come back, and is fine by then
				start := time.Now()
				bitbucket := &scriptedBitbucket{answers: []answer{answering(http.StatusTooManyRequests, "", tc.retryAfter(start)), answering(http.StatusOK, exampleCommit, "")}}

				// When: a tag's commit is looked up
				_, err := bitbucket.client().commitOf("example", "terraform-app", "tags", "2026-12-01.1")
				waited := time.Since(start)

				// Then: it waits that long, or says why it won't
				if tc.wantErr != "" {
					if err == nil || !strings.Contains(err.Error(), tc.wantErr) || len(bitbucket.methods) != 1 || waited > 0 {
						t.Fatalf("expected %q straight away, got %v after %s", tc.wantErr, err, waited)
					}
					return
				}
				if err != nil || waited < tc.least || waited > tc.most {
					t.Fatalf("expected to wait between %s and %s, waited %s with %v", tc.least, tc.most, waited, err)
				}
			})
		})
	}
}

func TestCommitOf_KeepsStatusWhenBodyBreaks_BehavioralBDD(t *testing.T) {
	contract := BehavioralContract{
		Behavior:        "An error response keeps its status and Retry-After even when its body breaks off",
		CurrentImpl:     "do classifies an error response before handling a body read failure",
		ExpectedOutcome: "A truncated 429 honours Retry-After, a long wait is refused, and a truncated 403 is not retried",
		Rationale:       "Headers already received still say whether and when another lookup is allowed",
	}
	t.Logf("BEHAVIORAL CONTRACT: %s", contract.Behavior)
	captureLogs(t)

	for _, tc := range []struct {
		name       string
		status     int
		retryAfter string
		attempts   int
		wait       time.Duration
		wantErr    string
	}{
		{name: "429 waits", status: http.StatusTooManyRequests, retryAfter: "7", attempts: 2, wait: 7 * time.Second},
		{name: "429 refuses a long wait", status: http.StatusTooManyRequests, retryAfter: "31", attempts: 1, wantErr: "asked to be left alone for 31s"},
		{name: "403 fails immediately", status: http.StatusForbidden, attempts: 1, wantErr: "answered 403"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				// Given: status and headers arrived, but the connection drops during the body
				first := func(request *http.Request) (*http.Response, error) {
					response, err := answering(tc.status, "", tc.retryAfter)(request)
					response.Body = io.NopCloser(io.MultiReader(strings.NewReader("partial error page"), iotest.ErrReader(io.ErrUnexpectedEOF)))
					return response, err
				}
				bitbucket := &scriptedBitbucket{answers: []answer{first, answering(http.StatusOK, exampleCommit, "")}}
				start := time.Now()

				// When: the tag is looked up
				commit, err := bitbucket.client().commitOf("example", "terraform-app", "tags", "2026-12-01.1")

				// Then: the received status and headers decide whether and when it tries again
				if tc.wantErr != "" {
					if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
						t.Fatalf("expected %q, got %v", tc.wantErr, err)
					}
				} else if err != nil || commit != "4444444444444444444444444444444444444444" {
					t.Fatalf("expected the commit after retrying, got %q and %v", commit, err)
				}
				if waited := time.Since(start); len(bitbucket.methods) != tc.attempts || waited != tc.wait {
					t.Fatalf("expected %d attempts and %s waiting, got %d and %s", tc.attempts, tc.wait, len(bitbucket.methods), waited)
				}
			})
		})
	}
}

func TestStartRun_IsNeverTriedAgain_BehavioralBDD(t *testing.T) {
	contract := BehavioralContract{
		Behavior:        "Starting a run is asked for once, however it fails",
		CurrentImpl:     "startRun posts through do, and getWithRetry can only read",
		ExpectedOutcome: "One POST and its error, for every failure a lookup would try again after",
		Rationale:       "A start that got no answer may have started the deploy all the same, and a second one would deploy twice",
	}
	t.Logf("BEHAVIORAL CONTRACT: %s", contract.Behavior)

	for _, tc := range []struct {
		name string
		only answer
	}{
		{name: "the connection is reset", only: resettingTheConnection},
		{name: "it never answers", only: neverAnswering},
		{name: "the connection goes halfway through the answer", only: breakingOffHalfway},
		{name: "429 that asks to wait", only: answering(http.StatusTooManyRequests, "", "1")},
		{name: "500", only: answering(http.StatusInternalServerError, "", "")},
		{name: "503", only: answering(http.StatusServiceUnavailable, "", "")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				// Given: a Bitbucket that fails that way, and would take a second request
				bitbucket := &scriptedBitbucket{answers: []answer{tc.only, answering(http.StatusCreated, `{"uuid": "{run-1}"}`, "")}}

				// When: a run is started
				_, err := bitbucket.client().startRun("example", "terraform-app", "4444444444444444444444444444444444444444", "app", []byte("pipelines: {}\n"), nil)

				// Then: it was posted once, and failed
				if want := []string{http.MethodPost}; err == nil || !reflect.DeepEqual(bitbucket.methods, want) {
					t.Fatalf("expected %v and an error, got %v and %v", want, bitbucket.methods, err)
				}
			})
		})
	}
}

func TestPipelineCommands_OutliveADroppedLookup_BehavioralBDD(t *testing.T) {
	contract := BehavioralContract{
		Behavior:        "Both commands that start runs get past a lookup that fails for a moment, and start each run once",
		CurrentImpl:     "run and trigger both find a root's commit with resolveTarget, which goes through commitOf",
		ExpectedOutcome: "The run starts once and the command succeeds, with the two failed lookups in the log",
		Rationale:       "It only takes one bad answer among the dozens a large merge asks for",
	}
	t.Logf("BEHAVIORAL CONTRACT: %s", contract.Behavior)

	for _, tc := range []struct {
		name string
		run  func(t *testing.T) (string, error)
	}{
		{
			name: "run",
			run: func(t *testing.T) (string, error) {
				repo, pipelineFile, desiredStates := runFixture(t)
				_, logs, err := runCommand(t, "", "-f", pipelineFile, "-p", repo, "-D", desiredStates, "-e", "dev", "-n", "cluster", "-s", t.TempDir(),
					"--repo", "example/desiredstates", "--commit", "3333333333333333333333333333333333333333", "-A")
				return logs.String(), err
			},
		},
		{
			name: "trigger",
			run: func(t *testing.T) (string, error) {
				repos := newTriggerRepos(t)
				bot := project{root: "terraform-bot", rootTag: "2026-12-01.1", pipelineFile: "pipelines/terraform.yaml", pipelineTag: "2026-12-01.1", environments: map[string]string{"dev": "2026-12-01.1"}}
				repos.commit(t, map[string]project{botDesiredState: bot})
				bot.rootTag = "2026-12-01.2"
				repos.commit(t, map[string]project{botDesiredState: bot})
				logs := captureLogs(t)
				cmd := newPipelineCommand()
				cmd.SetArgs([]string{"trigger", "-D", repos.desiredStates, "--commit", "HEAD", "--repo", "example/desiredstates", "-s", filepath.Join(t.TempDir(), "out"), "-A"})
				cmd.SetErr(io.Discard)
				err := cmd.Execute()
				return logs.String(), err
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Given: a Bitbucket that's unwell for the first two lookups
			fake := newFakeBitbucket(t)
			fake.lookupOutage = 2

			// When: the command runs
			logs, err := tc.run(t)

			// Then: it got there in the end, with one run to show for it
			if err != nil || len(fake.started) != 1 {
				t.Fatalf("expected one run and no error, got %d and %v", len(fake.started), err)
			}
			if count := strings.Count(logs, "trying again in"); count != 2 {
				t.Fatalf("expected the two failed lookups in the log, got %d in\n%s", count, logs)
			}
		})
	}
}

func TestIsRefused_CountsOnlyAnswersThatWontChange_BehavioralBDD(t *testing.T) {
	contract := BehavioralContract{
		Behavior:        "A run that's going is only given up on when Bitbucket keeps refusing to say how it is",
		CurrentImpl:     "isRefused takes any 4xx but a 429 as a refusal, and no answer or a 5xx as a bad moment",
		ExpectedOutcome: "The same as before lookups were tried again, as the two decide different things",
		Rationale:       "A lookup stops after three attempts, but a deploy that's still going is worth waiting for through a longer outage",
	}
	t.Logf("BEHAVIORAL CONTRACT: %s", contract.Behavior)

	for _, tc := range []struct {
		name string
		err  error
		want bool
	}{
		{name: "404", err: &statusError{status: http.StatusNotFound}, want: true},
		{name: "429", err: &statusError{status: http.StatusTooManyRequests}},
		{name: "503", err: &statusError{status: http.StatusServiceUnavailable}},
		{name: "no answer", err: errors.New("connection reset")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Given: a failed state read
			// When: it's judged
			// Then: only a refusal counts
			if got := isRefused(tc.err); got != tc.want {
				t.Fatalf("expected %v, got %v", tc.want, got)
			}
		})
	}
}
