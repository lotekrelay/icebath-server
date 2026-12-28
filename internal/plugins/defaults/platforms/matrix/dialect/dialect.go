package dialect

import (
	"fmt"
	"html"
	"strings"
	"sync"

	"github.com/lotekrelay/icebath-server/v2/internal/gateway/markup"
)

// HTML returns the Matrix HTML dialect, which preserves newlines inside <pre> blocks.
var HTML = sync.OnceValue(func() markup.Dialect {
	d := markup.HTML
	d.Heading = func(level int, text string) string {
		return fmt.Sprintf("<h%d>%s</h%d>", min(level, 6), text, min(level, 6))
	}
	d.Strike = func(inner string) string { return "<del>" + inner + "</del>" }
	d.Spoiler = func(inner string) string { return "<span data-mx-spoiler>" + inner + "</span>" }
	// Render small lines (such as reasoning summaries) as subscript text.
	d.Small = func(text string) string { return "<sub>" + text + "</sub>" }
	d.Pre = func(language, code string) string {
		// Encode newlines as &#10; before the global newline-to-<br> replacement a message goes through.
		code = strings.ReplaceAll(strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;").Replace(code), "\n", "&#10;")
		if language != "" {
			return `<pre><code class="language-` + html.EscapeString(language) + `">` + code + "</code></pre>"
		}
		return "<pre><code>" + code + "</code></pre>"
	}
	return d
})
