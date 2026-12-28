package references

import (
	"strconv"
	"strings"

	"github.com/lotekrelay/icebath-server/v2/internal/references/preview"
)

// hosts are the GitHub hosts a pasted link may name.
var hosts = []string{"github.com", "www.github.com"}

// pullLink reads a pull request reference from a pasted GitHub link (https://github.com/owner/repo/pull/12, with or without the scheme
// and with or without a trailing part such as /files or #issuecomment-1) or the short form owner/repo#12. It reports false for anything
// else.
func pullLink(link string) (owner, repo string, number int64, ok bool) {
	link = strings.TrimSpace(link)
	if short, n, cut := strings.Cut(link, "#"); cut && !strings.Contains(short, "://") && !preview.Hosted(short, hosts) {
		owner, repo, split := strings.Cut(short, "/")
		number, err := strconv.ParseInt(n, 10, 64)
		if !split || strings.Contains(repo, "/") || err != nil {
			return "", "", 0, false
		}
		return owner, repo, number, true
	}
	parts, ok := preview.Parts(link, hosts...)
	if !ok || len(parts) < 4 || parts[2] != "pull" {
		return "", "", 0, false
	}
	number, err := strconv.ParseInt(parts[3], 10, 64)
	if err != nil {
		return "", "", 0, false
	}
	return parts[0], parts[1], number, true
}

// target writes a pull request the way @pr takes it.
func target(owner, repo string, number int64) string {
	return owner + "/" + repo + "#" + strconv.FormatInt(number, 10)
}
