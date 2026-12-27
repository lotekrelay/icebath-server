package preview

import (
	"net/url"
	"strings"
)

// Parts returns the non-empty path segments from an https link on one of hosts. It adds the scheme when a pasted link lacks it.
func Parts(link string, hosts ...string) ([]string, bool) {
	if !strings.Contains(link, "://") {
		link = "https://" + link
	}
	parsed, err := url.Parse(link)
	if err != nil || parsed.Scheme != "https" && parsed.Scheme != "http" {
		return nil, false
	}
	host := strings.ToLower(parsed.Hostname())
	known := false
	for _, want := range hosts {
		known = known || host == want
	}
	if !known {
		return nil, false
	}
	var parts []string
	for _, part := range strings.Split(parsed.Path, "/") {
		if part != "" {
			parts = append(parts, part)
		}
	}
	return parts, true
}

// Hosted reports whether link, written without a scheme, starts with one of hosts followed by a path, a query, a fragment or nothing.
func Hosted(link string, hosts []string) bool {
	lower := strings.ToLower(link)
	for _, host := range hosts {
		if rest, ok := strings.CutPrefix(lower, host); ok && (rest == "" || strings.ContainsRune("/?#:", rune(rest[0]))) {
			return true
		}
	}
	return false
}
