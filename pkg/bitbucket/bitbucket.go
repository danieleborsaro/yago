package bitbucket

import (
	"fmt"
	"regexp"
	"strings"
)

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
