package transport

import (
	"errors"
	"net/url"
	"regexp"
	"strings"
	"sync"
)

// trailingV1 matches a trailing /v1 path segment of a base address, compiled on first use.
var trailingV1 = sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(`/v1/?$`) })

// normalized strips whitespace, trailing slashes, and any trailing /v1 from a base URL.
func normalized(base string) string {
	return trailingV1().ReplaceAllString(strings.TrimRight(strings.TrimSpace(base), "/"), "")
}

// messagesAddress returns the address of the Messages API at base, whose path may end in /v1 already and whose query is kept. version is the
// api-version query for a base that names none, or empty. It fails for a base without a scheme and a host.
func messagesAddress(base, version string) (string, error) {
	target, err := url.Parse(normalized(base))
	if err != nil {
		return "", err
	}
	if target.Scheme == "" || target.Host == "" {
		return "", errors.New("the base URL has no scheme or no host")
	}
	target.Path = normalized(target.Path) + "/v1/messages"
	if query := target.Query(); version != "" && !query.Has("api-version") {
		query.Set("api-version", version)
		target.RawQuery = query.Encode()
	}
	return target.String(), nil
}
