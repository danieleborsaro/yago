package bitbucket

import (
	"strings"
	"testing"
)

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
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("expected an error containing %q, got %v", tc.wantErr, err)
				}
				return
			}
			if err != nil || workspace != tc.wantWorkspace || repo != tc.wantRepo {
				t.Fatalf("expected %s/%s, got %s/%s and %v", tc.wantWorkspace, tc.wantRepo, workspace, repo, err)
			}
		})
	}
}
