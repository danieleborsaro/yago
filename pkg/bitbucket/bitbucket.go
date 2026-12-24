package bitbucket

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"math"
	"math/rand/v2"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/danieleborsaro/yago/internal/utils/logging"
)

// overridden by the tests, which point it at a fake Bitbucket
var bitbucketAPIURL = "https://api.bitbucket.org/2.0"

const (
	maxLookupAttempts = 3
	// a lookup Bitbucket wants left longer than this fails instead
	maxRetryWait = 30 * time.Second
)

// the longest the first retry of a lookup waits, overridden by the tests that aren't about the wait
var retryDelay = time.Second

// the answers that can be different a moment later
var passingStatuses = []int{
	http.StatusRequestTimeout, http.StatusTooManyRequests,
	http.StatusInternalServerError, http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout,
}

var errNoAnswer = errors.New("bitbucket didn't give a whole answer")

// SSH to bitbucket.org, ssh.bitbucket.org which replaced it for SSH, or altssh.bitbucket.org with its port 443,
// either scp style or as an ssh URL, or HTTPS to bitbucket.org
var bitbucketURL = regexp.MustCompile(`^(?:git@(?:ssh\.|altssh\.)?bitbucket\.org:|ssh://git@(?:ssh\.|altssh\.)?bitbucket\.org(?::\d+)?/|https://(?:[^@/]+@)?bitbucket\.org/)([^/]+)/([^/]+?)(?:\.git)?/?$`)

func bitbucketRepo(gitURL string) (string, string, error) {
	match := bitbucketURL.FindStringSubmatch(strings.TrimSpace(gitURL))
	if match == nil {
		return "", "", fmt.Errorf("%s isn't a Bitbucket Cloud repository URL", gitURL)
	}
	return match[1], match[2], nil
}

// the same for every form Bitbucket gives a repository's URL in, and the URL itself for a repository anywhere else
func repositoryName(gitURL string) string {
	workspace, repo, err := bitbucketRepo(gitURL)
	if err != nil {
		return gitURL
	}
	return workspace + "/" + repo
}

// the token goes as a bearer token, which suits an access token or an OAuth token, not an Atlassian API token,
// that needs its email with it as basic auth
type bitbucketClient struct {
	baseURL string
	token   string
	http    *http.Client
}

func newBitbucketClient(token string) *bitbucketClient {
	return &bitbucketClient{baseURL: bitbucketAPIURL, token: token, http: &http.Client{Timeout: 30 * time.Second}}
}

type bitbucketRun struct {
	UUID        string `json:"uuid"`
	BuildNumber int    `json:"build_number"`
	State       struct {
		// PENDING, IN_PROGRESS or COMPLETED
		Name  string `json:"name"`
		Stage struct {
			// RUNNING, PAUSED at a manual step, or HALTED behind another run in the same environment
			Name string `json:"name"`
		} `json:"stage"`
		Result struct {
			// SUCCESSFUL, FAILED, ERROR, STOPPED or EXPIRED
			Name string `json:"name"`
		} `json:"result"`
	} `json:"state"`
}

func (c *bitbucketClient) commitOf(workspace, repo, refType, name string) (string, error) {
	var ref struct {
		Target struct {
			Hash string `json:"hash"`
		} `json:"target"`
	}
	path := fmt.Sprintf("/repositories/%s/%s/refs/%s/%s", url.PathEscape(workspace), url.PathEscape(repo), refType, url.PathEscape(name))
	if err := c.getWithRetry(path, &ref); err != nil {
		return "", err
	}
	if ref.Target.Hash == "" {
		return "", fmt.Errorf("bitbucket gave no commit for %s/%s %s %s", workspace, repo, refType, name)
	}
	return ref.Target.Hash, nil
}

// the YAML posted applies to this run only, and its variables reach the run's steps as environment variables
func (c *bitbucketClient) startRun(workspace, repo, commit, node string, pipeline []byte, variables map[string]string) (*bitbucketRun, error) {
	query := url.Values{}
	query.Set("target.type", "pipeline_commit_target")
	query.Set("target.commit.hash", commit)
	query.Set("target.selector.type", "custom")
	query.Set("target.selector.pattern", node)
	for i, key := range slices.Sorted(maps.Keys(variables)) {
		query.Set(fmt.Sprintf("variables[%d].key", i), key)
		query.Set(fmt.Sprintf("variables[%d].value", i), variables[key])
	}

	var run bitbucketRun
	path := fmt.Sprintf("/repositories/%s/%s/pipelines", url.PathEscape(workspace), url.PathEscape(repo))
	if err := c.do(http.MethodPost, path, query, "application/yaml", pipeline, &run); err != nil {
		return nil, err
	}
	return &run, nil
}

func (c *bitbucketClient) runState(workspace, repo, uuid string) (*bitbucketRun, error) {
	var run bitbucketRun
	path := fmt.Sprintf("/repositories/%s/%s/pipelines/%s", url.PathEscape(workspace), url.PathEscape(repo), url.PathEscape(uuid))
	if err := c.do(http.MethodGet, path, nil, "", nil, &run); err != nil {
		return nil, err
	}
	return &run, nil
}

// runs the manual step a run is waiting at, if it still is. Bitbucket refuses one that has started already, so asking
// again after no answer can't run it twice
func (c *bitbucketClient) runPausedStep(workspace, repo, uuid string) error {
	// a step has a uuid and a state like its run does
	var steps struct {
		Values []bitbucketRun `json:"values"`
	}
	path := fmt.Sprintf("/repositories/%s/%s/pipelines/%s/steps", url.PathEscape(workspace), url.PathEscape(repo), url.PathEscape(uuid))
	if err := c.do(http.MethodGet, path, nil, "", nil, &steps); err != nil {
		return err
	}
	for _, step := range steps.Values {
		if step.State.Stage.Name == "PAUSED" {
			return c.do(http.MethodPost, path+"/"+url.PathEscape(step.UUID)+"/start", nil, "", nil, nil)
		}
	}
	return nil
}

// only ever a GET. A request that got no answer may have gone through all the same, which is fine for a lookup but
// would be a second deploy for a start
func (c *bitbucketClient) getWithRetry(path string, out any) error {
	longest := retryDelay
	for attempt := 1; ; attempt++ {
		err := c.do(http.MethodGet, path, nil, "", nil, out)
		if err == nil || !isPassing(err) {
			return err
		}
		if attempt == maxLookupAttempts {
			return fmt.Errorf("gave up after %d attempts, %w", attempt, err)
		}
		// up to half comes off at random, so lookups that failed together don't all come back together
		wait := longest - rand.N(longest/2+1) //nolint:gosec // nobody gains anything by guessing it
		longest *= 2
		if answer, ok := errors.AsType[*statusError](err); ok {
			wait = max(wait, answer.retryAfter)
		}
		if wait > maxRetryWait {
			return fmt.Errorf("bitbucket asked to be left alone for %s, %w", wait, err)
		}
		logging.Warn("%v, trying again in %s", err, wait.Round(time.Millisecond))
		time.Sleep(wait)
	}
}

type statusError struct {
	status int
	method string
	path   string
	detail string
	// how long it asked to be left for, zero when it didn't
	retryAfter time.Duration
}

func (e *statusError) Error() string {
	return fmt.Sprintf("bitbucket answered %d to %s %s, %s", e.status, e.method, e.path, e.detail)
}

// a 429, a 5xx or no answer at all is Bitbucket having a bad moment, anything else won't change by asking again
func isRefused(err error) bool {
	refusal, ok := errors.AsType[*statusError](err)
	return ok && refusal.status < http.StatusInternalServerError && refusal.status != http.StatusTooManyRequests
}

func isPassing(err error) bool {
	if answer, ok := errors.AsType[*statusError](err); ok {
		return slices.Contains(passingStatuses, answer.status)
	}
	return errors.Is(err, errNoAnswer)
}

// Retry-After is a number of seconds or a date
func parseRetryAfter(header string) time.Duration {
	if seconds, err := strconv.Atoi(header); err == nil {
		// more seconds than this would overflow a duration and come out as no wait at all
		return time.Duration(min(seconds, math.MaxInt32)) * time.Second
	}
	if at, err := http.ParseTime(header); err == nil {
		return time.Until(at)
	}
	return 0
}

func (c *bitbucketClient) do(method, path string, query url.Values, contentType string, body []byte, out any) error {
	target := c.baseURL + path
	if len(query) > 0 {
		target += "?" + query.Encode()
	}
	request, err := http.NewRequest(method, target, bytes.NewReader(body)) //nolint:gosec // the host is always Bitbucket's API, only escaped path segments come from config
	if err != nil {
		return err
	}
	request.Header.Set("Authorization", "Bearer "+c.token)
	request.Header.Set("Accept", "application/json")
	if contentType != "" {
		request.Header.Set("Content-Type", contentType)
	}

	response, err := c.http.Do(request) //nolint:gosec // the same request, to Bitbucket's API
	if err != nil {
		return fmt.Errorf("%s %s failed, %w: %w", method, path, errNoAnswer, err)
	}
	defer func() { _ = response.Body.Close() }()

	answer, err := io.ReadAll(io.LimitReader(response.Body, 1<<20))
	// Status and retry headers still apply when an error response's body is truncated.
	if response.StatusCode < 200 || response.StatusCode > 299 {
		detail := strings.TrimSpace(string(answer))
		if len(detail) > 500 {
			detail = detail[:500] + "..."
		}
		return &statusError{status: response.StatusCode, method: method, path: path, detail: detail, retryAfter: parseRetryAfter(response.Header.Get("Retry-After"))}
	}
	if err != nil {
		return fmt.Errorf("%s %s failed, %w: %w", method, path, errNoAnswer, err)
	}
	if out == nil {
		return nil
	}
	if err := json.Unmarshal(answer, out); err != nil {
		return fmt.Errorf("bitbucket's answer to %s %s isn't the JSON expected: %w", method, path, err)
	}
	return nil
}
