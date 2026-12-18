package bitbucket

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"time"
)

// overridden by the tests, which point it at a fake Bitbucket
var bitbucketAPIURL = "https://api.bitbucket.org/2.0"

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
			// RUNNING, or PAUSED at a manual step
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
	if err := c.do(http.MethodGet, path, nil, "", nil, &ref); err != nil {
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

type statusError struct {
	status int
	method string
	path   string
	detail string
}

func (e *statusError) Error() string {
	return fmt.Sprintf("bitbucket answered %d to %s %s, %s", e.status, e.method, e.path, e.detail)
}

// a 429, a 5xx or no answer at all is Bitbucket having a bad moment, anything else won't change by asking again
func isRefused(err error) bool {
	refusal, ok := errors.AsType[*statusError](err)
	return ok && refusal.status < http.StatusInternalServerError && refusal.status != http.StatusTooManyRequests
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
		return fmt.Errorf("%s %s failed: %w", method, path, err)
	}
	defer func() { _ = response.Body.Close() }()

	answer, err := io.ReadAll(io.LimitReader(response.Body, 1<<20))
	if err != nil {
		return fmt.Errorf("%s %s failed reading the answer: %w", method, path, err)
	}
	if response.StatusCode < 200 || response.StatusCode > 299 {
		detail := strings.TrimSpace(string(answer))
		if len(detail) > 500 {
			detail = detail[:500] + "..."
		}
		return &statusError{status: response.StatusCode, method: method, path: path, detail: detail}
	}
	if err := json.Unmarshal(answer, out); err != nil {
		return fmt.Errorf("bitbucket's answer to %s %s isn't the JSON expected: %w", method, path, err)
	}
	return nil
}
