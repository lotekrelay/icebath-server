//go:build !windows

package tools

import "github.com/lotekrelay/icebath-server/v2/pkg/strs"

// commandWords splits a command line the way a POSIX shell splits one.
func commandWords(text string) ([]string, error) {
	return strs.Shell(text)
}
