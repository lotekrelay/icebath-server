package dialect

import (
	"sync"

	"github.com/lotekrelay/icebath-server/v2/internal/gateway/markup"
)

// HTML returns the dialect for a message's HTML part, which shows small lines in <small> tags.
var HTML = sync.OnceValue(func() markup.Dialect {
	d := markup.HTML
	d.Small = func(text string) string { return "<small>" + text + "</small>" }
	return d
})
