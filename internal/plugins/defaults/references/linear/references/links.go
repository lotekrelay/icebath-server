package references

import (
	"strings"

	"github.com/lotekrelay/icebath-server/v2/internal/references/preview"
)

// hosts are the Linear hosts a pasted link may name.
var hosts = []string{"linear.app", "www.linear.app"}

// issueLink reads an issue reference from a pasted Linear link (https://linear.app/acme/issue/ENG-12/title, with or without the scheme)
// or the short form acme/ENG-12, and whether it was a link. It reports false for anything else.
func issueLink(link string) (workspace, identifier string, pasted, ok bool) {
	link = strings.TrimSpace(link)
	if !strings.Contains(link, "://") && !preview.Hosted(link, hosts) {
		workspace, identifier, split := strings.Cut(link, "/")
		if !split || strings.Contains(identifier, "/") {
			return "", "", false, false
		}
		return workspace, identifier, false, true
	}
	parts, ok := preview.Parts(link, hosts...)
	if !ok || len(parts) < 3 || parts[1] != "issue" {
		return "", "", false, false
	}
	return parts[0], parts[2], true, true
}

// target writes an issue the way @linear takes it.
func target(workspace, identifier string) string {
	return workspace + "/" + identifier
}
