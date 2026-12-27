// Package preview is shared by all link previewers. It has the card a preview answers with, the failures a lookup ends in, and the limits
// every lookup keeps. Answers are cached in memory (bounded, kept by state), concurrent lookups for one link share one upstream request,
// and a previewer spends only a small budget at its source, so the user's own quota stays for real work. A previewer puts the requesting
// profile in its cache and budget keys, so one profile's answer or failure never masks another profile's answer.
package preview

import (
	"regexp"
	"strings"
	"sync"
	"unicode/utf8"
)

// Stage is how far along an item is, for a client that shows items from every source alike.
type Stage int

const (
	// Unknown means the source did not say, or the item has no such stage.
	Unknown Stage = iota
	// Draft is an item its author still prepares, such as a draft pull request.
	Draft
	// Waiting is an item nobody started on, such as an issue in the backlog.
	Waiting
	// Active is an item in progress or in review, such as an open pull request.
	Active
	// Done is a finished item, such as a merged pull request or a completed issue.
	Done
	// Dropped is an item closed without being finished.
	Dropped
)

// Fact is one more thing a source says about an item, which not every kind of item has.
type Fact struct {
	// Name identifies the fact, such as "additions", and Title and Value say it to a person.
	Name, Title, Value string
	// Number is the number Value stands for, or nil when Value is not a number.
	Number *int64
}

// Label is one label on an item.
type Label struct {
	Name string
	// Color is the color people gave the label at its source, in the form Color returns, or empty when the source does not say.
	Color string
}

// Color returns value, a color as a source writes it, as # and six lower-case hexadecimal digits. It returns nothing for anything else.
func Color(value string) string {
	digits := strings.ToLower(strings.TrimPrefix(strings.TrimSpace(value), "#"))
	if !colorShape().MatchString(digits) {
		return ""
	}
	return "#" + digits
}

// colorShape matches a color's six hexadecimal digits.
var colorShape = Compiled(`^[0-9a-f]{6}$`)

// Card is the preview of an item a link points to.
type Card struct {
	// Kind identifies the kind of item, such as "pull_request", and KindTitle is its title, such as "Pull request".
	Kind, KindTitle string
	// Target is the item as written in the reference that attaches it, such as owner/repo#12. It is canonical: an item that moved answers
	// under its new name.
	Target string
	// Name is the short name people call the item by, such as ENG-12.
	Name  string
	Title string
	// State is the state in the source's words, such as "Merged" or "In Review".
	State string
	Stage Stage
	// Author made the item, and is empty when the source does not say.
	Author    string
	Assignees []string
	Labels    []Label
	Facts     []Fact
	Excerpt   string
	// Body is the description, at most BodyMost characters, for attaching to a message. A card shows Excerpt.
	Body string
	URL  string
	// Private marks an item only some people can open.
	Private bool
	// UpdatedAt is the time of the last update, from the source (RFC 3339).
	UpdatedAt string
	// Stale marks the last known card, answered while a rate limit keeps lookups from going out.
	Stale bool
}

// PullRequest is the typed preview of a pull request.
type PullRequest struct {
	// Owner and Repo are the canonical repository, which differ from the request when the repository moved.
	Owner, Repo string
	Number      int64
	Title       string
	// State is open, draft, merged or closed.
	State         string
	Draft, Merged bool
	// HeadRef is the branch the changes come from, and BaseRef the branch they merge into.
	HeadRef, BaseRef string
	Author           string
	Excerpt          string
	URL              string
	Private          bool
	// Counts are nil when the source did not report them.
	Additions, Deletions, ChangedFiles *int64
	UpdatedAt                          string
	// Stale marks the last known preview, answered while a rate limit keeps lookups from going out.
	Stale bool
}

// Issue is the typed preview of an issue.
type Issue struct {
	// Workspace and Identifier are canonical, so they differ from the request when the issue moved.
	Workspace, Identifier string
	Title                 string
	StateName             string
	// StateType is triage, backlog, unstarted, started, completed or canceled.
	StateType string
	// Priority is 0 when the issue has no priority, then 1 (urgent) to 4 (low).
	Priority      int
	PriorityLabel string
	Assignee      string
	TeamKey       string
	TeamName      string
	ProjectName   string
	// Labels has at most three labels. A card has all of them.
	Labels    []Label
	Excerpt   string
	URL       string
	UpdatedAt string
	// Stale marks the last known preview, answered while a rate limit keeps lookups from going out.
	Stale bool
}

// Kind names what a failed lookup stands for, so a caller can answer with the matching status.
type Kind int

const (
	// Invalid means the reference itself is malformed, or no previewer takes it.
	Invalid Kind = iota + 1
	// Missing means the item does not exist or the credentials cannot see it.
	Missing
	// Unlinked means the source is not set up for the profile, or rejected its credentials.
	Unlinked
	// Limited means the source's rate limit, or this preview budget, keeps the lookup from going out.
	Limited
	// Down means the source failed or could not be reached.
	Down
)

// Failure is a lookup failure with a complete sentence a person can read. It never carries a credential.
type Failure struct {
	Kind   Kind
	Detail string
}

func (f *Failure) Error() string { return f.Detail }

const (
	// excerptMost is the longest excerpt in characters.
	excerptMost = 280
	// BodyMost is the most characters of a description a previewer keeps and reads for its excerpt.
	BodyMost = 8192
)

// Patterns that strip markup from a description excerpt. RE2 runs in linear time, and the bounds keep a match from spanning a whole
// unclosed description.
var (
	imageMark    = Compiled(`!\[[^\]\n]{0,256}\]\([^)\s]{0,512}\)`)
	linkMark     = Compiled(`\[([^\]\n]{1,256})\]\([^)\s]{0,512}\)`)
	tagMark      = Compiled(`</?[A-Za-z][^>]{0,256}>`)
	headingMark  = Compiled(`(?m)^\s{0,3}#{1,6}(?:\s.*)?$`)
	emphasisMark = Compiled("(\\*\\*|__|`)")
)

// Compiled returns an accessor that compiles expr on first use and returns the same regexp on every call.
func Compiled(expr string) func() *regexp.Regexp {
	return sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(expr) })
}

// uncomment removes HTML comments in one pass, dropping a trailing unclosed opener and what follows it.
func uncomment(text string) string {
	var out strings.Builder
	for {
		start := strings.Index(text, "<!--")
		if start < 0 {
			out.WriteString(text)
			return out.String()
		}
		out.WriteString(text[:start])
		end := strings.Index(text[start+4:], "-->")
		if end < 0 {
			return out.String()
		}
		out.WriteByte(' ')
		text = text[start+4+end+3:]
	}
}

// Excerpt returns a short plain-text excerpt of a description: comments, images, link targets, tags, headings and emphasis removed,
// whitespace collapsed, cut on a word at 280 characters.
func Excerpt(body string) string {
	if strings.TrimSpace(body) == "" {
		return ""
	}
	text := uncomment(Head(body, BodyMost))
	text = imageMark().ReplaceAllString(text, " ")
	text = linkMark().ReplaceAllString(text, "$1")
	text = tagMark().ReplaceAllString(text, " ")
	text = headingMark().ReplaceAllString(text, "")
	text = emphasisMark().ReplaceAllString(text, "")
	text = strings.Join(strings.Fields(text), " ")
	if utf8.RuneCountInString(text) <= excerptMost {
		return text
	}
	// The three dots that mark the cut count toward the longest excerpt.
	const mark = "..."
	cut := Head(text, excerptMost-len(mark))
	if space := strings.LastIndexByte(cut, ' '); space > 0 {
		if trimmed := strings.TrimRight(cut[:space], " ,;:.-"); trimmed != "" {
			cut = trimmed
		}
	}
	return cut + mark
}

// Head returns the first n runes of s.
func Head(s string, n int) string {
	i := 0
	for ; n > 0 && i < len(s); n-- {
		_, size := utf8.DecodeRuneInString(s[i:])
		i += size
	}
	return s[:i]
}
