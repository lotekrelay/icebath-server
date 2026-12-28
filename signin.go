package icebath

import (
	"cmp"
	"context"
	"crypto/tls"
	"encoding/base64"
	"errors"
	"fmt"
	"html"
	"io"
	"io/fs"
	"log"
	"maps"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"connectrpc.com/connect/v2"

	"github.com/lotekrelay/icebath-server/v2/internal/credentials"
	"github.com/lotekrelay/icebath-server/v2/pkg/browser"
	signinv1 "github.com/lotekrelay/icebath-server/v2/pkg/gen/icebath/signin/v1"
	"github.com/lotekrelay/icebath-server/v2/pkg/gen/icebath/signin/v1/signinv1connect"
	slashv1 "github.com/lotekrelay/icebath-server/v2/pkg/gen/icebath/slash/v1"
	"github.com/lotekrelay/icebath-server/v2/pkg/httpx"
	"github.com/lotekrelay/icebath-server/v2/pkg/safetext"
)

// The client action that opens a link, and the client feature a window declares to be asked for it (ClientOptions.Features). A slash
// command that runs on the server asks for the action in its answer (OpenAction).
const (
	// ActionOpen is the client action that opens the link in its argument in a browser on the client's computer, such as the page that
	// signs the user in to a service.
	ActionOpen = "open"
	// FeatureOpen is the client feature that says a window performs ActionOpen. A window that does not declare it gets the link only in
	// the command's text.
	FeatureOpen = "action.open"
)

// The bounds of what a sign-in does on this computer, which SignInOptions sets otherwise.
const (
	// SignInListenWait is the longest this client listens at a loopback address for the browser's return. It is longer than every wait a
	// sign-in sets itself, so the sign-in ends first.
	SignInListenWait = 15 * time.Minute
	// SignInCancelWait is how long a sign-in whose context ended waits for the server to say it cancelled the sign-in.
	SignInCancelWait = 10 * time.Second
	// SignInFileMost is the largest file, in bytes, a sign-in reads for a question that asks for a file.
	SignInFileMost = 1 << 20
)

const (
	// signInHeaderWait bounds how long the listener of a sign-in waits for the headers of a request, as the listener of a sign-in on the
	// server does.
	signInHeaderWait = 10 * time.Second
	// signInCloseWait bounds how long a listener that stops waits for the requests it is answering.
	signInCloseWait = time.Second
	// signInAnswerWait bounds how long a sign-in that ended still waits for the server's page for a return it passed on. It is shorter than
	// signInCloseWait, so the browser gets that page before the listener closes its connection.
	signInAnswerWait = signInCloseWait / 2
)

var (
	// ErrUnsafeLink is why a link a server sent was not opened: it is not an absolute http or https address.
	ErrUnsafeLink = errors.New("The link is not an http or https address, so it was not opened.")
	// ErrSignInCut is why a sign-in ended when the server closed it before its last step. The sign-in may have worked all the same, which
	// SignInService.List shows.
	ErrSignInCut = errors.New("The server closed the sign-in before it said how the sign-in ended. Look whether you are signed in, " +
		"and sign in again if you are not.")
	// errUnasked is why a sign-in ended that asked a question this program gives the user no way to answer.
	errUnasked = errors.New("The sign-in asks a question, and this program gives you no way to answer it.")
)

// SignInBrowser says where the user's web browser runs during a sign-in, which decides what this client does on its own computer.
type SignInBrowser int

const (
	// BrowserFound is found from this process and the server the client reaches: BrowserAway while this process runs in a remote session
	// with no browser of its own, such as one reached over SSH, BrowserOnClient while the server runs on another computer, and
	// BrowserOnServer otherwise.
	BrowserFound SignInBrowser = iota
	// BrowserOnServer is a browser on the server's computer, where this client runs too: links open here, and the browser comes back to
	// the server directly.
	BrowserOnServer
	// BrowserOnClient is a browser on this client's computer, which is another computer than the server's: links open here, and this
	// client catches the browser's return and passes it to the server.
	BrowserOnClient
	// BrowserAway is a browser on another computer than this client's and the server's: links are shown for the user to open there, and
	// the user pastes the address the browser ended on, or answers with the code the sign-in asks for.
	BrowserAway
)

// The kinds of what a sign-in signs in to (SignInSubject.Kind). SignInService.List lists what a server signs in to, with other kinds a
// later server may have.
const (
	// SignInProvider is a configured model provider, or one of its accounts.
	SignInProvider = "provider"
	// SignInProviderKind is a kind of model provider. The sign-in adds a provider with that kind.
	SignInProviderKind = "provider_kind"
	// SignInMCP is an MCP server.
	SignInMCP = "mcp"
	// SignInExtension is an OAuth client an extension declares, named "<extension>:<client>".
	SignInExtension = "extension"
	// SignInTool is the account a tool uses, such as "spotify".
	SignInTool = "tool"
	// SignInProgram is the account for a program the server runs, such as "codex".
	SignInProgram = "program"
)

// SignInSubject identifies what a sign-in signs in to.
type SignInSubject struct {
	// Kind is the kind of the subject, such as SignInProvider
	Kind string
	// Name is the name of the subject within its kind
	Name string
	// Account is the account to sign in to again, for a subject that holds several accounts. Empty signs in to the subject itself: a new
	// account, or again the account that the signed-in identity has
	Account string
}

// SignInOptions say what a sign-in signs in to, where the user's browser runs, and how the program takes part. Every callback is for
// something the user sees or decides. Say, Show and Progress are called one at a time, in the order things happen, and return quickly.
// Ask, File, Paste and Catch wait for the user or the program, may be called while another of them waits, and must return once their
// ctx ends, which happens when the sign-in no longer needs what they wait for.
type SignInOptions struct {
	// Profile is the profile that signs in, the window's profile when empty
	Profile string
	// Subject is what to sign in to
	Subject SignInSubject
	// Method is the way to sign in, by the name, type or title SignInService.List lists it with. Empty takes the subject's browser
	// sign-in, or its first way
	Method string
	// Title is the title of a new account. When it is empty, the title is the identity the account signs in as. Method.needs_name says when
	// a title is needed
	Title string
	// Into is the subject that keeps what is signed in, for a method that saves to another subject than Subject (Method.through). Empty
	// takes the first configured one, or adds one
	Into string
	// Draft is the subject's settings to sign in with instead of its saved settings, as a JSON object, for a subject that is not saved yet
	// (SignIn.drafts). They are not saved
	Draft string
	// Settings are settings and options for the flow by name, such as base_url for a model provider the sign-in adds
	Settings map[string]string
	// Browser says where the user's web browser runs
	Browser SignInBrowser
	// Wait is how long each wait of the sign-in on the server lasts, such as its wait for the browser or for a code. Zero keeps the waits
	// the sign-in sets itself
	Wait time.Duration
	// ListenWait is the longest this client listens at a loopback address for the browser's return. Zero takes SignInListenWait, or
	// Wait when that is longer
	ListenWait time.Duration
	// CancelWait is how long a sign-in whose ctx ended waits for the server to say it cancelled the sign-in. Zero takes SignInCancelWait
	CancelWait time.Duration
	// Certificates is a folder that keeps the certificate this client answers a browser with over https, so a browser told to trust it
	// once trusts it again. Empty makes a new certificate for each sign-in and keeps it in memory
	Certificates string
	// Say shows a line the sign-in says. Nil shows none
	Say func(line string)
	// Show shows a link for the user to open and the code to enter there, either of which may be empty. It is called again whenever
	// either changes. Nil shows none
	Show func(link, code string)
	// Open opens link in the user's browser in place of this computer's browser, such as to show the link instead, or to open it in a
	// view of the program's own. It is called once for each link the sign-in asks to open, and only with an http or https link as the
	// server sent it. An error says the link did not open, and it stays shown. Nil opens it in this computer's browser (pkg/browser)
	Open func(ctx context.Context, link string) error
	// Ask asks the user a question and returns the answer. A question that asks for a file comes here when File is nil or picks no
	// file, and its answer is the file's contents or a path on the server's computer. An error ends the sign-in: it is cancelled on the
	// server, and SignIn returns that error
	Ask func(ctx context.Context, question SignInQuestion) (string, error)
	// File lets the user pick a file on this computer for a question that asks for one and returns its path. The sign-in reads it, up
	// to SignInFileMost bytes, and sends its contents, which are never shown. An empty path leaves the question to Ask. An error ends
	// the sign-in, as for Ask
	File func(ctx context.Context, question SignInQuestion) (string, error)
	// Paste asks the user for the address the browser ended on after a browser sign-in whose return this client does not catch, even
	// when that address did not load, and returns it. It is asked again, with the reason, while the sign-in refuses what was pasted, and
	// an empty answer stops it. An error ends the sign-in, as for Ask. Nil offers no paste
	Paste func(ctx context.Context, paste SignInPaste) (string, error)
	// Catch catches the browser's return at redirect itself, in place of the listener this client opens there, such as in a browser view
	// of the program's own that sees the browser go to that address. It passes each return to relay, which says what to answer the
	// browser with, and returns once ctx ends. An error says it cannot catch the return, and the user pastes the address instead. Nil
	// listens at redirect on this computer
	Catch func(ctx context.Context, redirect string, relay func(ctx context.Context, returned string) (SignInReturn, error)) error
	// Progress tells what this client does on its own computer for the sign-in. Nil tells nothing
	Progress func(progress SignInProgress)
}

// SignInQuestion is a question a sign-in asks the user.
type SignInQuestion struct {
	// Text is the question, a line to show
	Text string
	// Secret says the answer is secret, such as a key or a password, so it is masked and never shown
	Secret bool
	// File says the question asks for a file: a file the user picks, or the contents of one, or a path on the server's computer
	File bool
	// Choices are the answers to pick from, each with its answer in Value, and are empty when the question takes a typed answer. Other says
	// a typed answer is taken besides them
	Choices []SignInChoice
	Other   bool
	// Confirm says the question asks the user to do something, such as signing in in a window the server opened, and to say when it is
	// done. Any answer without an error means it is done
	Confirm bool
}

// SignInChoice is one answer to pick for a question.
type SignInChoice struct {
	// Value is the answer the choice stands for
	Value string
	// Title is what to show, and About a short description
	Title, About string
}

// SignInPaste asks for the address the user's browser ended on, which a sign-in takes when the browser's return does not reach it.
type SignInPaste struct {
	// Redirect is the loopback address the browser comes back to at the end of the sign-in
	Redirect string
	// Needed says the browser's return cannot reach the sign-in directly, so pasting the address is how it finishes. When it is not set,
	// the user's browser shares the server's computer, and the paste is offered in case that address does not load all the same
	Needed bool
	// Refused says why the sign-in did not take the address pasted last, and is empty the first time
	Refused string
}

// SignInReturn is how a sign-in took one return of the browser, for the program that caught it itself (SignInOptions.Catch).
type SignInReturn struct {
	// Page is the HTML page to answer the browser with
	Page string
	// Accepted says the sign-in took this return as its answer
	Accepted bool
}

// SignInStage says what a SignInProgress reports.
type SignInStage string

// What this client does on its own computer for a sign-in.
const (
	// SignInStarted says the server started the sign-in. Flow is its ID, which SignInService.Answer and Cancel take.
	SignInStarted SignInStage = "started"
	// SignInOpened says Link opened in the user's browser.
	SignInOpened SignInStage = "opened"
	// SignInOpenFailed says Link did not open, and Err says why. The link stays shown for the user to open.
	SignInOpenFailed SignInStage = "open_failed"
	// SignInListening says this client listens at Redirect for the browser's return.
	SignInListening SignInStage = "listening"
	// SignInListenFailed says this client cannot catch the browser's return at Redirect, and Err says why. The user pastes the address the
	// browser ended on instead.
	SignInListenFailed SignInStage = "listen_failed"
	// SignInListenEnded says this client stopped listening at Redirect once it listened ListenWait. The user pastes the address the
	// browser ended on instead.
	SignInListenEnded SignInStage = "listen_ended"
	// SignInReturned says the browser came back to Redirect and this client passed its return to the sign-in. Accepted says whether the
	// sign-in took it, and Err says why it could not be passed on.
	SignInReturned SignInStage = "returned"
	// SignInPasted says the sign-in took the address the user pasted.
	SignInPasted SignInStage = "pasted"
)

// SignInProgress is one thing this client does on its own computer for a sign-in.
type SignInProgress struct {
	// Stage says what it is
	Stage SignInStage
	// Flow is the ID of the sign-in on the server, on SignInStarted
	Flow string
	// Link is the link the sign-in asked to open, on SignInOpened and SignInOpenFailed
	Link string
	// Redirect is the loopback address the browser comes back to, on the stages of listening, returning and pasting
	Redirect string
	// Accepted says the sign-in took the browser's return, on SignInReturned
	Accepted bool
	// Err says why something failed
	Err error
}

// SignedIn is what a sign-in came to.
type SignedIn struct {
	// SignIn is what was signed in to, in its state after the sign-in. Its subject identifies the account the sign-in saved, when the
	// subject holds several accounts
	SignIn *signinv1.SignIn
	// Identity is the identity the sign-in signed in as, such as an email address, and empty when it learned none
	Identity string
	// Added says the sign-in added the subject, which was not configured before
	Added bool
	// Again says the subject, or its account, was signed in to before and was signed in to again
	Again bool
	// Tools are the tools the subject offers now, for a subject that offers tools, and ToolsError is why they could not be listed although
	// the sign-in worked
	Tools      []*signinv1.Tool
	ToolsError string
}

// SignInError is a sign-in that ended without signing in, with the reason and advice from the server.
type SignInError struct {
	// Failure says why the sign-in did not sign in
	Failure signinv1.Failure
	// Reason is the reason in one sentence
	Reason string
	// Advice is what to tell the user about it and what to do next, one line each
	Advice []string
	// cause is why this client stopped the sign-in, nil when the sign-in ended on its own
	cause error
}

// Error returns what to tell the user: the advice the server gave, or its reason when it gave no advice.
func (e *SignInError) Error() string {
	switch {
	case len(e.Advice) > 0:
		return strings.Join(e.Advice, " ")
	case e.Reason != "":
		return e.Reason
	}
	return "The sign-in ended before it finished."
}

// Unwrap returns why this client stopped the sign-in, such as the cause of its context, and nil when the sign-in ended on its own.
func (e *SignInError) Unwrap() error {
	return e.cause
}

// SignIn signs the user in to whatever opts names: a model provider, an MCP server, an extension's OAuth client, or the account for a tool
// or a program. It returns what was signed in to, in its state after the sign-in. The sign-in runs on the server (SignInService.Start),
// which says what to show and what to ask, and SignIn does the steps that need the user's own computer when the server asks for them, with
// the callbacks of opts for whatever the user sees or decides: it opens the links the server asks to open, catches the browser's return at
// a loopback address on this computer and passes it to the server, reads the file the user picks for a question that asks for one, and lets
// the user paste the address the browser ended on when its return reaches nothing. It does nothing on this computer the server does not ask
// for, and nothing the server does itself.
//
// A sign-in that ended without signing in returns *SignInError, with the server's reason and what to tell the user. When ctx ends,
// SignIn cancels the sign-in on the server, waits up to CancelWait for the server to say so, and returns ctx's cause, inside a
// *SignInError once the server said it. A sign-in that had its credential already keeps it all the same, and SignIn then returns
// it as signed in. A sign-in lives on one server: when a client made with Connect moves to another server, it ends with the
// stream's error (ErrMoved), and the program starts it again. When SignIn returns, nothing it started runs or listens any more.
func (c *Client) SignIn(ctx context.Context, opts SignInOptions) (*SignedIn, error) {
	if ctx.Err() != nil {
		return nil, context.Cause(ctx)
	}
	s := c.signing(ctx, opts)
	request := &signinv1.StartRequest{Profile: s.profile, Subject: &signinv1.Subject{Kind: opts.Subject.Kind, Name: opts.Subject.Name,
		Account: opts.Subject.Account}, Method: opts.Method, Settings: maps.Clone(opts.Settings), Title: opts.Title, Into: opts.Into,
		Draft: opts.Draft, TimeoutSeconds: max(opts.Wait, 0).Seconds()}
	switch s.browser {
	case BrowserOnServer:
		request.Here, request.Relay = true, true
	case BrowserOnClient:
		request.Remote, request.Relay = true, true
	default:
		// A browser this client cannot place gets what a browser away gets, which does nothing on this computer.
		s.browser, request.Remote = BrowserAway, true
	}
	return s.run(ctx, request)
}

// FollowSignIn does this client's part of a sign-in other work began, such as the one McpService.Add asks for before it saves a server:
// it shows and opens the link in step, and catches the browser's return or lets the user paste the address the browser ended on. It uses
// the same callbacks as SignIn. It does not read opts.Subject or the other options that say what to sign in to. The caller ends ctx when
// that work says how the sign-in went, and FollowSignIn then returns nil. It leaves the sign-in itself unchanged, and SignInService.Cancel
// ends it. When a callback fails, FollowSignIn cancels the sign-in on the server and returns that error.
func (c *Client) FollowSignIn(ctx context.Context, step *signinv1.Step, opts SignInOptions) error {
	s := c.signing(ctx, opts)
	defer s.end()
	s.take(step)
	select {
	case err := <-s.failed:
		s.halt()
		return err
	case <-ctx.Done():
		return nil
	}
}

// signing returns a sign-in this client is about to take part in with opts.
func (c *Client) signing(ctx context.Context, opts SignInOptions) *signing {
	where := opts.Browser
	if where == BrowserFound {
		where = c.browserOf(ctx)
	}
	s := &signing{service: signinv1connect.NewSignInServiceClient(c.conn), opts: opts, browser: where,
		profile: cmp.Or(opts.Profile, c.Profile(), c.Reach().Profile), failed: make(chan error, 1)}
	s.life, s.stop = context.WithCancel(context.WithoutCancel(ctx))
	return s
}

// browserOf finds where the user's browser runs for a sign-in that leaves it to the client (BrowserFound).
func (c *Client) browserOf(ctx context.Context) SignInBrowser {
	switch {
	case RemoteShell():
		return BrowserAway
	case c.BrowserElsewhere(ctx):
		return BrowserOnClient
	}
	return BrowserOnServer
}

// RemoteShell reports whether this process runs in a remote shell without a local browser, such as over SSH or in a cloud workspace.
// SignIn takes the user's browser as one on another computer then (BrowserAway).
func RemoteShell() bool {
	return credentials.Remote()
}

// OpenAction does what the answer of a slash command that ran on the server asks of this client, when its action is ActionOpen
// (AgentService.CommandResponse.ui_action, SendResponse.ui_action): it opens the link in the action, as the server sent it, with open,
// or in this computer's browser (pkg/browser) when open is nil. It reports whether the action was ActionOpen, and opens only an
// absolute http or https link: it refuses any other with ErrUnsafeLink. A server asks ActionOpen only of a window that declared
// FeatureOpen, and the command's text has the link either way.
func OpenAction(ctx context.Context, action *slashv1.UiAction, open func(ctx context.Context, link string) error) (bool, error) {
	if action.GetKind() != slashv1.UiActionKind_UI_ACTION_KIND_CLIENT_ACTION || action.GetTarget() != ActionOpen {
		return false, nil
	}
	return true, openLink(ctx, action.GetArgument(), open)
}

// openLink opens link, an absolute http or https link as the server sent it, with open, or in this computer's browser when open is nil.
// It refuses any other link with ErrUnsafeLink.
func openLink(ctx context.Context, link string, open func(ctx context.Context, link string) error) error {
	if !browser.Openable(link) {
		return ErrUnsafeLink
	}
	if open == nil {
		open = browser.Open
	}
	return open(ctx, link)
}

// signing is one sign-in a client drives: the flow on the server, and what the client runs for it on its own computer.
type signing struct {
	service signinv1connect.SignInServiceClient
	opts    SignInOptions
	browser SignInBrowser
	profile string
	// life lasts until SignIn returns. The stream, the answers, the callbacks and the listener run under it, so a sign-in whose ctx ended
	// is still cancelled on the server
	life context.Context
	stop context.CancelFunc
	work sync.WaitGroup
	// failed takes the first error of an answer, a paste or a callback, which ends the sign-in
	failed chan error

	// told is locked while Say, Show or Progress runs, so they run one at a time, and over is set once the sign-in ends, after which
	// none runs. link and code are what Show showed last
	told       sync.Mutex
	over       bool
	link, code string

	// mu guards the fields below
	mu sync.Mutex
	// ending is set once the sign-in ends, after which no work starts
	ending bool
	// flow is the ID the first step carries
	flow string
	// redirect is the loopback address the sign-in waits at for the browser now, and leaving stops what this client runs for it: the
	// listener, the program's catch and the paste offered
	redirect string
	leaving  []func()
	// question withdraws the question that is open, nil while none is
	question context.CancelFunc
}

// signInRead is one read of a sign-in's stream: a step, or the error that ended the stream.
type signInRead struct {
	step *signinv1.Step
	err  error
}

// run starts the sign-in with request and drives it to its last step, until ctx ends, or until something this client does for it fails.
func (s *signing) run(ctx context.Context, request *signinv1.StartRequest) (*SignedIn, error) {
	defer s.end()
	stream, err := s.service.Start(s.life, request)
	if err != nil {
		return nil, err
	}
	defer stream.Close()
	// The stream is read apart from the questions the sign-in asks, so a sign-in that ends while a question is open, such as one a newer
	// sign-in replaced, ends here at once with what its last step says.
	reads := make(chan signInRead)
	s.spawn(func() {
		for {
			step, err := stream.Receive()
			select {
			case reads <- signInRead{step: step, err: err}:
			case <-s.life.Done():
				return
			}
			if err != nil {
				return
			}
		}
	})
	for {
		var read signInRead
		select {
		case read = <-reads:
		case err := <-s.failed:
			s.halt()
			return nil, err
		case <-ctx.Done():
			return s.cancelled(ctx, reads)
		}
		switch {
		case errors.Is(read.err, io.EOF):
			return nil, ErrSignInCut
		case read.err != nil:
			return nil, read.err
		}
		s.take(read.step)
		if read.step.GetDone() {
			return s.ended(read.step, nil)
		}
	}
}

// take does what step asks of this client: it shows what the sign-in says and its link, catches the browser's return at the address it
// names or offers the paste of the address the browser ended on, opens the link it asks to open, and asks its question.
func (s *signing) take(step *signinv1.Step) {
	if id := step.GetId(); id != "" {
		s.started(id)
	}
	for _, line := range step.GetSay() {
		s.say(line)
	}
	if step.GetDone() {
		return
	}
	// The browser's return is caught before the link that sends the browser away opens, so the return finds the listener open.
	if redirect := strings.TrimSpace(step.GetRedirect()); redirect != "" {
		s.redirected(redirect, step.GetRelay(), step.GetCode() != "")
	}
	if link, code := step.GetLink(), step.GetCode(); link != "" || code != "" {
		s.show(link, code)
		if step.GetOpen() && link != "" {
			s.open(link)
		}
	}
	if step.GetAsk() != "" {
		s.ask(step)
	}
}

// started keeps id as the sign-in's ID the first time a step carries one, and tells the program.
func (s *signing) started(id string) {
	s.mu.Lock()
	first := s.flow == ""
	if first {
		s.flow = id
	}
	s.mu.Unlock()
	if first {
		s.progress(SignInProgress{Stage: SignInStarted, Flow: id})
	}
}

// id returns the sign-in's ID, empty before its first step.
func (s *signing) id() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.flow
}

// tell runs told, a call of Say, Show or Progress, one at a time and only while the sign-in runs.
func (s *signing) tell(told func()) {
	s.told.Lock()
	defer s.told.Unlock()
	if !s.over {
		told()
	}
}

// say shows a line the sign-in says, without the escape sequences and hidden characters a line from the server could carry, and with
// the indent it has.
func (s *signing) say(line string) {
	line = strings.TrimRight(safetext.StripTags(safetext.SanitizeDisplay(line)), " \t\r\n")
	if strings.TrimSpace(line) == "" || s.opts.Say == nil {
		return
	}
	s.tell(func() { s.opts.Say(line) })
}

// show shows link and code, keeping the link shown before when a step brings a code alone, and calls Show when what it shows changed.
func (s *signing) show(link, code string) {
	link, code = plain(link), plain(code)
	s.told.Lock()
	defer s.told.Unlock()
	if link == "" {
		link = s.link
	}
	if s.over || s.opts.Show == nil || link == s.link && code == s.code {
		return
	}
	s.link, s.code = link, code
	s.opts.Show(link, code)
}

// progress tells the program what this client does for the sign-in.
func (s *signing) progress(progress SignInProgress) {
	if s.opts.Progress == nil {
		return
	}
	progress.Link, progress.Redirect = plain(progress.Link), plain(progress.Redirect)
	s.tell(func() { s.opts.Progress(progress) })
}

// open opens link in the user's browser when that browser runs on this computer, apart from the sign-in, which takes its next steps
// while the browser starts. A browser away from this computer gets the link shown and nothing more.
func (s *signing) open(link string) {
	if s.browser == BrowserAway {
		return
	}
	s.spawn(func() {
		if err := openLink(s.life, link, s.opts.Open); err != nil {
			s.progress(SignInProgress{Stage: SignInOpenFailed, Link: link, Err: err})
			return
		}
		s.progress(SignInProgress{Stage: SignInOpened, Link: link})
	})
}

// redirected takes redirect as the loopback address the sign-in waits at for the browser, and stops what this client ran for the one
// before. With relay, this client catches the browser's return there and passes it to the sign-in, unless the browser runs away from
// this computer. Otherwise it offers the paste of the address the browser ended on, which a sign-in with a code does without.
func (s *signing) redirected(redirect string, relay, coded bool) {
	s.mu.Lock()
	if redirect == s.redirect || s.ending {
		s.mu.Unlock()
		return
	}
	left := s.leaving
	s.redirect, s.leaving = redirect, nil
	s.mu.Unlock()
	for _, leave := range left {
		leave()
	}
	switch {
	case relay && s.browser != BrowserAway:
		if err := s.catch(redirect); err != nil {
			s.progress(SignInProgress{Stage: SignInListenFailed, Redirect: redirect, Err: err})
			s.offer(redirect, true)
		}
	case !coded:
		s.offer(redirect, s.browser != BrowserOnServer)
	}
}

// keep keeps leave as what stops the work this client runs for redirect, and reports whether the sign-in still waits at redirect. When
// it does not, leave runs at once.
func (s *signing) keep(redirect string, leave func()) bool {
	s.mu.Lock()
	if s.ending || s.redirect != redirect {
		s.mu.Unlock()
		leave()
		return false
	}
	s.leaving = append(s.leaving, leave)
	s.mu.Unlock()
	return true
}

// catch catches the browser's return at redirect, with the program's Catch or with a listener of this computer, and passes every return
// to the sign-in.
func (s *signing) catch(redirect string) error {
	back := &signInReturns{s: s, redirect: redirect}
	if s.opts.Catch == nil {
		caught, err := s.listen(redirect, back)
		if err != nil {
			return err
		}
		if s.keep(redirect, func() { s.leave(caught) }) {
			s.progress(SignInProgress{Stage: SignInListening, Redirect: redirect})
		}
		return nil
	}
	ctx, stop := context.WithCancel(s.life)
	if !s.keep(redirect, stop) {
		return nil
	}
	s.spawn(func() {
		defer stop()
		if err := s.opts.Catch(ctx, redirect, back.relay); err != nil && ctx.Err() == nil {
			s.progress(SignInProgress{Stage: SignInListenFailed, Redirect: redirect, Err: err})
			s.offer(redirect, true)
		}
	})
	return nil
}

// signInReturns passes the browser's returns to one address to the sign-in, one at a time, until the sign-in took one. A return that
// comes after that gets the page the taken one got, and goes no further.
type signInReturns struct {
	s        *signing
	redirect string
	mu       sync.Mutex
	taken    bool
	page     string
}

// relay passes returned, the address the browser asked for, whole or as its path and query, to the sign-in (AnswerRequest.relayed), and
// says what to answer the browser with and whether the sign-in took the return.
func (r *signInReturns) relay(ctx context.Context, returned string) (SignInReturn, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.taken {
		return SignInReturn{Page: r.page}, nil
	}
	answered, err := r.s.service.Answer(ctx, &signinv1.AnswerRequest{Profile: r.s.profile, Id: r.s.id(), Relayed: returned})
	if err != nil {
		r.s.progress(SignInProgress{Stage: SignInReturned, Redirect: r.redirect, Err: err})
		return SignInReturn{}, err
	}
	r.taken, r.page = answered.GetAccepted(), answered.GetPage()
	r.s.progress(SignInProgress{Stage: SignInReturned, Redirect: r.redirect, Accepted: r.taken})
	return SignInReturn{Page: r.page, Accepted: r.taken}, nil
}

// take passes returned, the path and query the browser asked for, to the sign-in and returns the page the sign-in answers it with. The return
// is what ends the sign-in, so the sign-in's last step may arrive before that page. The page then still has signInAnswerWait to arrive.
func (r *signInReturns) take(_, returned string) (string, error) {
	ctx, cancel := context.WithCancel(context.WithoutCancel(r.s.life))
	defer cancel()
	stop := context.AfterFunc(r.s.life, func() { time.AfterFunc(signInAnswerWait, cancel) })
	defer stop()
	took, err := r.relay(ctx, returned)
	if err != nil {
		return loopbackPage("This address could not reach the sign-in. Return to your icebath client for details."), err
	}
	return took.Page, nil
}

// LoopbackCatch listens at a loopback address on this computer for the browser's return to a sign-in, for a client connected to a server
// on another computer. It passes the address the browser asked for back to the sign-in. SignIn and FollowSignIn catch the return with one
// themselves, unless SignInOptions.Catch does.
type LoopbackCatch struct {
	address string
	bound   []net.Listener
	servers []*http.Server
	serving sync.WaitGroup
	// done is closed once the catch stops listening
	done chan struct{}
	once sync.Once
}

// Address returns the full loopback callback URL where this listener waits for the browser redirect.
func (c *LoopbackCatch) Address() string {
	if c == nil {
		return ""
	}
	return c.address
}

// Close stops the loopback listener. Its port is free once Close returns. A return the browser is still being answered gets up to a second
// to finish, so call Close after hear returned and not inside it. Close is safe to call more than once.
func (c *LoopbackCatch) Close() error {
	if c == nil || c.done == nil {
		return nil
	}
	err := c.halt()
	c.drain()
	return err
}

// halt stops listening at once, and leaves the requests being answered to drain.
func (c *LoopbackCatch) halt() error {
	var failed error
	c.once.Do(func() {
		close(c.done)
		for _, bound := range c.bound {
			// The HTTP server may have closed its listener already, such as after an accept that failed.
			if err := bound.Close(); err != nil && !errors.Is(err, net.ErrClosed) {
				failed = errors.Join(failed, err)
			}
		}
	})
	return failed
}

// drain ends the requests being answered within signInCloseWait, and returns once nothing serves any more.
func (c *LoopbackCatch) drain() {
	ctx, cancel := context.WithTimeout(context.Background(), signInCloseWait)
	defer cancel()
	for _, server := range c.servers {
		server.Shutdown(ctx)
		server.Close()
	}
	c.serving.Wait()
}

// ListenLoopback starts a loopback HTTP listener for the redirect URL, binding a free port when the URL specifies port 0 or omits the
// port. A URL with a name of this computer, such as localhost, is served at both loopback addresses, and at the IPv4 one alone when the
// IPv6 one is not available. When the browser returns, hear receives the full callback URL and page formats the confirmation text shown
// in the browser tab. Both may be nil. A program that uses SignIn does not need it, since SignIn listens the same way.
func ListenLoopback(redirect string, hear func(returned string) error, page func(err error) string) (*LoopbackCatch, error) {
	at, err := url.Parse(redirect)
	if err != nil || !strings.EqualFold(at.Scheme, "http") || at.Hostname() != "" && !httpx.Loopback(at.Hostname()) {
		return nil, errors.New("The address is not a loopback http address.")
	}
	return openCatch(at, cmp.Or(at.Path, "/callback"), nil, func(base, returned string) (string, error) {
		var err error
		if hear != nil {
			err = hear(base + returned)
		}
		text := "You may close this tab and return to icebath."
		if err != nil {
			text = "Sign-in failed. Return to icebath for details."
		}
		if page != nil {
			text = page(err)
		}
		return loopbackPage(text), err
	})
}

// loopbackPage returns text as the HTML page a browser that came back is answered with.
func loopbackPage(text string) string {
	return "<!doctype html><meta charset=\"utf-8\"><title>icebath</title><p>" + html.EscapeString(text) + "</p>"
}

// openCatch listens at the host and port in at on this computer, over TLS when secure is set. It binds a free port when at has none or
// port 0, and for a name such as localhost it listens at both loopback addresses, of which the IPv4 one must be free. A GET of path goes to
// take as the scheme with the host, and the path with the query the browser asked for. The browser gets the page take returns, with status
// 502 when take fails. Every other request gets Not Found.
func openCatch(at *url.URL, path string, secure *tls.Config, take func(base, returned string) (page string, err error)) (*LoopbackCatch,
	error) {
	host, port := cmp.Or(at.Hostname(), "127.0.0.1"), cmp.Or(at.Port(), "0")
	hosts := []string{host}
	if _, err := netip.ParseAddr(host); err != nil {
		// A name of this computer reaches both loopback addresses, and the browser may try either one first.
		hosts = []string{"127.0.0.1", "::1"}
	}
	c := &LoopbackCatch{done: make(chan struct{})}
	for i, address := range hosts {
		bound, err := net.Listen("tcp", net.JoinHostPort(address, port))
		if err != nil {
			if i > 0 {
				// The second address of a name helps a browser that tries it first, and the first address is enough.
				continue
			}
			return nil, err
		}
		port = strconv.Itoa(bound.Addr().(*net.TCPAddr).Port)
		c.bound = append(c.bound, bound)
	}
	base := strings.ToLower(at.Scheme) + "://" + net.JoinHostPort(host, port)
	c.address = base + path
	handler := http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
		if request.Method != http.MethodGet || request.URL.Path != path {
			http.Error(w, "Not found.", http.StatusNotFound)
			return
		}
		page, err := take(base, request.URL.RequestURI())
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		if err != nil {
			w.WriteHeader(http.StatusBadGateway)
		}
		io.WriteString(w, page)
	})
	for _, bound := range c.bound {
		served := bound
		if secure != nil {
			served = tls.NewListener(bound, secure)
		}
		// A browser that refuses the certificate at first leaves failed handshakes, which are nothing to tell the program's logs.
		server := &http.Server{Handler: handler, ReadHeaderTimeout: signInHeaderWait, ErrorLog: log.New(io.Discard, "", 0)}
		c.servers = append(c.servers, server)
		c.serving.Go(func() { server.Serve(served) })
	}
	return c, nil
}

// listen listens at redirect on this computer for the browser's return, which back passes to the sign-in, over TLS when redirect uses
// https. It listens only at a loopback address, at the port redirect names: for a name of this computer, such as localhost, at both
// loopback addresses, of which the IPv4 one must be free. It stops listening once it listened ListenWait.
func (s *signing) listen(redirect string, back *signInReturns) (*LoopbackCatch, error) {
	at, err := url.Parse(redirect)
	if err != nil {
		return nil, fmt.Errorf("The address %s the browser comes back to cannot be read.", redirect)
	}
	scheme, host := strings.ToLower(at.Scheme), at.Hostname()
	port, err := strconv.Atoi(at.Port())
	switch {
	case scheme != "http" && scheme != "https":
		return nil, fmt.Errorf("The address %s the browser comes back to is not an http or https address.", redirect)
	case !httpx.Loopback(host):
		return nil, fmt.Errorf("The address %s the browser comes back to is not a loopback address, so this client does not listen there.",
			redirect)
	case err != nil || port <= 0 || port > 65535:
		return nil, fmt.Errorf("The address %s the browser comes back to has no port.", redirect)
	}
	var secure *tls.Config
	if scheme == "https" {
		certificate, err := s.certificate()
		if err != nil {
			return nil, fmt.Errorf("This client cannot make the certificate the browser's return over https needs: %s.",
				strings.TrimSuffix(err.Error(), "."))
		}
		secure = &tls.Config{Certificates: []tls.Certificate{certificate}, MinVersion: tls.VersionTLS12}
	}
	caught, err := openCatch(at, cmp.Or(at.Path, "/"), secure, back.take)
	if err != nil {
		return nil, fmt.Errorf("This client cannot listen at port %d of this computer, which another program may use: %s.", port,
			strings.TrimSuffix(err.Error(), "."))
	}
	limit := cmp.Or(max(s.opts.ListenWait, 0), max(SignInListenWait, s.opts.Wait))
	if !s.spawn(func() {
		timer := time.NewTimer(limit)
		defer timer.Stop()
		select {
		case <-timer.C:
			s.expired(redirect, caught)
		case <-caught.done:
		}
	}) {
		caught.Close()
		return nil, context.Canceled
	}
	return caught, nil
}

// leave stops caught: nothing listens from then on, and the requests it is answering end apart from the sign-in.
func (s *signing) leave(caught *LoopbackCatch) {
	caught.halt()
	if !s.spawn(caught.drain) {
		caught.drain()
	}
}

// expired stops caught, the listener at redirect, once it listened ListenWait, and offers the paste when the sign-in still waits there.
func (s *signing) expired(redirect string, caught *LoopbackCatch) {
	s.leave(caught)
	s.mu.Lock()
	waits := s.redirect == redirect && !s.ending
	s.mu.Unlock()
	if !waits {
		return
	}
	s.progress(SignInProgress{Stage: SignInListenEnded, Redirect: redirect})
	s.offer(redirect, true)
}

// certificate returns the certificate this client answers a browser with over https: the one kept in SignInOptions.Certificates, or a
// new one kept in memory.
func (s *signing) certificate() (tls.Certificate, error) {
	if s.opts.Certificates != "" {
		return credentials.Certificate(s.opts.Certificates)
	}
	certificate, key, err := credentials.Loopback()
	if err != nil {
		return tls.Certificate{}, err
	}
	return tls.X509KeyPair(certificate, key)
}

// offer asks the user for the address the browser ended on after it came back to redirect, apart from the sign-in, until the sign-in
// took a pasted address, the user stops pasting, or the sign-in no longer waits at redirect. needed says pasting is how the sign-in
// finishes.
func (s *signing) offer(redirect string, needed bool) {
	if s.opts.Paste == nil {
		return
	}
	ctx, withdraw := context.WithCancel(s.life)
	if !s.keep(redirect, withdraw) {
		return
	}
	s.spawn(func() {
		defer withdraw()
		refused := ""
		for {
			text, err := s.opts.Paste(ctx, SignInPaste{Redirect: plain(redirect), Needed: needed, Refused: refused})
			switch {
			case ctx.Err() != nil:
				return
			case err != nil:
				s.fail(err)
				return
			}
			if text = strings.TrimSpace(text); text == "" {
				return
			}
			_, err = s.service.Answer(ctx, &signinv1.AnswerRequest{Profile: s.profile, Id: s.id(), Pasted: text})
			switch code := connect.CodeOf(err); {
			case err == nil:
				s.progress(SignInProgress{Stage: SignInPasted, Redirect: redirect})
				return
			case ctx.Err() != nil, code == connect.CodeNotFound:
				// The sign-in went on or ended meanwhile, and its stream says how.
				return
			case code == connect.CodeInvalidArgument, code == connect.CodeFailedPrecondition:
				refused = plain(signInReason(err))
			default:
				s.fail(err)
				return
			}
		}
	})
}

// ask asks the user the question step opens, apart from the sign-in, which takes its next steps while the user answers. The question
// open before closes, since a question closes when the next one opens.
func (s *signing) ask(step *signinv1.Step) {
	question := SignInQuestion{Text: plain(step.GetAsk()), Secret: step.GetSecret(), File: step.GetFile(), Other: step.GetOther(),
		Confirm: step.GetConfirm()}
	for _, choice := range step.GetChoices() {
		question.Choices = append(question.Choices, SignInChoice{Value: choice.GetValue(), Title: plain(choice.GetTitle()),
			About: plain(choice.GetAbout())})
	}
	number := step.GetQuestion()
	ctx, withdraw := context.WithCancel(s.life)
	s.mu.Lock()
	before := s.question
	s.question = withdraw
	s.mu.Unlock()
	if before != nil {
		before()
	}
	s.spawn(func() {
		defer withdraw()
		text, err := s.reply(ctx, question)
		switch {
		case ctx.Err() != nil:
			// The question closed meanwhile, and the sign-in went on without its answer.
			return
		case err != nil:
			s.fail(err)
			return
		}
		_, err = s.service.Answer(ctx, &signinv1.AnswerRequest{Profile: s.profile, Id: s.id(), Text: text, Question: number})
		// NotFound says the sign-in ended as it was answered, and the last step on its stream says how.
		if err != nil && ctx.Err() == nil && connect.CodeOf(err) != connect.CodeNotFound {
			s.fail(err)
		}
	})
}

// reply returns the user's answer to question: the contents of the file the user picked for a question that asks for one, or what the
// user answers.
func (s *signing) reply(ctx context.Context, question SignInQuestion) (string, error) {
	if question.File && s.opts.File != nil {
		path, err := s.opts.File(ctx, question)
		switch {
		case err != nil:
			return "", err
		case path != "":
			return pickedFile(path, SignInFileMost)
		}
	}
	if s.opts.Ask == nil {
		return "", errUnasked
	}
	return s.opts.Ask(ctx, question)
}

// pickedFile reads the file at path the user picked for a question that asks for one, up to most bytes, and returns what the sign-in is
// sent: the contents as they are when they are text, and in standard base64 otherwise, since the answer to a question is text.
func pickedFile(path string, most int64) (string, error) {
	file, err := os.Open(path)
	if err != nil {
		return "", unpicked(path, err)
	}
	defer file.Close()
	info, err := file.Stat()
	switch {
	case err != nil:
		return "", unpicked(path, err)
	case !info.Mode().IsRegular():
		return "", fmt.Errorf("%s is not a file. Pick the file the question asks for.", path)
	case info.Size() > most:
		return "", fmt.Errorf("The file %s is %d bytes long, more than the %d a sign-in takes.", path, info.Size(), most)
	}
	contents, err := io.ReadAll(io.LimitReader(file, most+1))
	switch {
	case err != nil:
		return "", unpicked(path, err)
	case int64(len(contents)) > most:
		return "", fmt.Errorf("The file %s is longer than the %d bytes a sign-in takes.", path, most)
	case utf8.Valid(contents):
		return string(contents), nil
	}
	return base64.StdEncoding.EncodeToString(contents), nil
}

// unpicked says why the file at path the user picked cannot be read.
func unpicked(path string, err error) error {
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return fmt.Errorf("The file %s does not exist. Pick the file the question asks for.", path)
	case errors.Is(err, fs.ErrPermission):
		return fmt.Errorf("This program may not read the file %s.", path)
	}
	if failed, ok := errors.AsType[*fs.PathError](err); ok {
		err = failed.Err
	}
	return fmt.Errorf("The file %s cannot be read: %s.", path, strings.TrimSuffix(err.Error(), "."))
}

// signInReason returns the message of a Connect error without its code, or the text of any other error.
func signInReason(err error) string {
	if failed, ok := errors.AsType[*connect.Error](err); ok {
		return failed.Message()
	}
	return err.Error()
}

// fail ends the sign-in with err, the error of an answer, a paste or a callback, unless another error ended it first.
func (s *signing) fail(err error) {
	select {
	case s.failed <- err:
	default:
	}
}

// cancelWait returns how long a sign-in this client stops waits for the server to say it cancelled the sign-in.
func (s *signing) cancelWait() time.Duration {
	return cmp.Or(max(s.opts.CancelWait, 0), SignInCancelWait)
}

// cancel cancels the sign-in on the server (SignInService.Cancel) within ctx. A sign-in that has not sent a step ends when its stream
// closes.
func (s *signing) cancel(ctx context.Context) {
	if id := s.id(); id != "" {
		_, _ = s.service.Cancel(ctx, &signinv1.CancelRequest{Profile: s.profile, Id: id})
	}
}

// halt stops what this client runs for the sign-in and cancels it on the server, within CancelWait.
func (s *signing) halt() {
	s.quiet()
	bounded, done := context.WithTimeout(s.life, s.cancelWait())
	defer done()
	s.cancel(bounded)
}

// cancelled ends a sign-in whose ctx ended: it stops what this client runs for it, cancels it on the server and reads its stream on to
// its last step, within CancelWait. It returns ctx's cause, inside a *SignInError when the server said it cancelled the sign-in, and what
// it signed in to when the sign-in had its credential already and kept it.
func (s *signing) cancelled(ctx context.Context, reads <-chan signInRead) (*SignedIn, error) {
	cause := context.Cause(ctx)
	s.quiet()
	if s.id() == "" {
		return nil, cause
	}
	bounded, done := context.WithTimeout(s.life, s.cancelWait())
	defer done()
	s.cancel(bounded)
	for {
		select {
		case read := <-reads:
			switch {
			case read.err != nil:
				return nil, cause
			case read.step.GetDone():
				return s.ended(read.step, cause)
			}
		case <-bounded.Done():
			return nil, cause
		}
	}
}

// ended returns what the sign-in's last step says: what it signed in to, or a *SignInError that says why it did not. The error wraps cause,
// the reason this client stopped the sign-in.
func (s *signing) ended(step *signinv1.Step, cause error) (*SignedIn, error) {
	if step.GetSignIn() != nil {
		return &SignedIn{SignIn: step.GetSignIn(), Identity: plain(step.GetIdentity()), Added: step.GetAdded(), Again: step.GetAgain(),
			Tools: step.GetTools(), ToolsError: plain(step.GetToolsError())}, nil
	}
	failed := &SignInError{Failure: step.GetFailure(), Reason: plain(step.GetError()), cause: cause}
	for _, line := range step.GetAdvice() {
		if line = plain(line); line != "" {
			failed.Advice = append(failed.Advice, line)
		}
	}
	return nil, failed
}

// quiet stops everything this client runs on its own computer for the sign-in: the open question, the listener, the program's catch and
// the paste offered. Nothing starts again for the address the sign-in waited at, since the sign-in is over for this client.
func (s *signing) quiet() {
	s.mu.Lock()
	left, question := s.leaving, s.question
	s.leaving, s.question, s.redirect = nil, nil, ""
	s.mu.Unlock()
	if question != nil {
		question()
	}
	for _, leave := range left {
		leave()
	}
}

// spawn runs work apart until it returns, unless the sign-in ended, and reports whether it runs. end waits for it.
func (s *signing) spawn(work func()) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.ending {
		return false
	}
	s.work.Go(work)
	return true
}

// end stops the sign-in on this computer: no callback runs from then on, the question and the paste close, nothing listens, and every
// goroutine the sign-in started is gone once it returns.
func (s *signing) end() {
	s.mu.Lock()
	s.ending = true
	s.mu.Unlock()
	s.told.Lock()
	s.over = true
	s.told.Unlock()
	s.stop()
	s.quiet()
	s.work.Wait()
}
