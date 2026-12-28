package signin

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"net/url"
	"slices"
	"strings"

	"connectrpc.com/connect/v2"

	"github.com/lotekrelay/icebath-server/v2/internal/config"
	"github.com/lotekrelay/icebath-server/v2/internal/credentials"
	"github.com/lotekrelay/icebath-server/v2/internal/mcp"
	mcptools "github.com/lotekrelay/icebath-server/v2/internal/plugins/defaults/tools/mcp/tools"
	"github.com/lotekrelay/icebath-server/v2/internal/signin"
	signinv1 "github.com/lotekrelay/icebath-server/v2/pkg/gen/icebath/signin/v1"
	"github.com/lotekrelay/icebath-server/v2/pkg/httpx"
	"github.com/lotekrelay/icebath-server/v2/pkg/strs"
)

// Kind is the kind of subject an MCP server is.
const Kind = "mcp"

// The methods a server is signed in to with, by the name of the flow each runs.
const (
	browser = "browser"
	device  = "device"
)

// servers offers OAuth sign-ins for the profiles' MCP servers.
type servers struct {
	manager *mcptools.Servers
}

func Register(registry *signin.Registry, manager *mcptools.Servers) {
	registry.Register(servers{manager: manager})
}

func (servers) Kinds() []string { return []string{Kind} }

// Subject returns the MCP server name as something to sign in to.
func Subject(name string) signin.Subject {
	return signin.Subject{Kind: Kind, Name: name}
}

// SignIns lists the servers that sign in with OAuth. A server asked for by name is listed when it has an address, since any such server
// can adopt a sign-in.
func (s servers) SignIns(_ context.Context, cfg *config.Config, asked signin.Asked) ([]*signinv1.SignIn, error) {
	_, statuses := s.manager.Listing(cfg)
	var out []*signinv1.SignIn
	for _, status := range statuses {
		if !asked.Of(Subject(status.Name)) || asked.Name == "" && !status.OAuth && !status.NeedsAuth {
			continue
		}
		out = append(out, s.stands(cfg, status))
	}
	if asked.Name != "" && len(out) == 0 {
		return nil, &signin.Unknown{Text: "MCP server " + asked.Name + " was not found. Send /mcp to list this profile's servers."}
	}
	return out, nil
}

// Returns the sign-in entry for the server that status describes.
func (s servers) stands(cfg *config.Config, status mcptools.Status) *signinv1.SignIn {
	out := &signinv1.SignIn{Subject: Subject(status.Name).Message(), Title: status.Name, About: "MCP server",
		State: signinv1.State_STATE_SIGNED_OUT, SignsOut: status.SignedIn, Drafts: true}
	switch {
	case status.NeedsAuth:
		out.State, out.Detail = signinv1.State_STATE_REVOKED, status.Error
	case status.SignedIn:
		out.State = signinv1.State_STATE_SIGNED_IN
	}
	flow, err := s.manager.Signable(cfg, status.Name, nil, "")
	if err != nil {
		out.Unready = err.Error()
	}
	out.Methods = methods(flow)
	if under, ok := s.manager.Signing(cfg.Profile(), status.Name); ok {
		out.Flow = under.ID
	}
	return out
}

// methods returns a server's sign-in methods. flow is the server's own flow, and its method comes first.
func methods(flow string) []*signinv1.Method {
	out := []*signinv1.Method{
		{Name: browser, Title: "Browser", About: "Sign in with your browser", Type: browser, Kind: signinv1.MethodKind_METHOD_KIND_SIGN_IN,
			Loopback: true},
		{Name: device, Title: "Code", About: "Open a page on any computer and enter a code there", Type: device,
			Kind: signinv1.MethodKind_METHOD_KIND_SIGN_IN},
	}
	if flow == device {
		slices.Reverse(out)
	}
	return out
}

// Plan checks that the server can be signed in to, with its unsaved settings when the request carries some.
func (s servers) Plan(_ context.Context, cfg *config.Config, request signin.Request) (signin.Plan, error) {
	name, flow := request.Subject.Name, strings.ToLower(request.Method)
	if err := request.Takes(browser, device); err != nil {
		return signin.Plan{}, err
	}
	var settings map[string]any
	if request.Draft != "" {
		if err := json.Unmarshal([]byte(request.Draft), &settings); err != nil {
			return signin.Plan{}, connect.NewError(connect.CodeInvalidArgument, "Invalid server settings JSON: "+err.Error()+".")
		}
	}
	if settings == nil && s.manager.Settings(cfg, name) == nil {
		return signin.Plan{}, &signin.Unknown{Text: "No MCP server named " + name + " exists. Send /mcp to list this profile's servers."}
	}
	flow, err := s.manager.Signable(cfg, name, settings, flow)
	if err != nil {
		return signin.Plan{}, err
	}
	return signin.Plan{Title: name, Run: func(p *credentials.Prompter) (signin.Result, error) {
		return s.run(p, cfg, name, settings, flow)
	}}, nil
}

// run signs in to the server name, showing its link or code through p, and returns the tools it offers once signed in.
func (s servers) run(p *credentials.Prompter, cfg *config.Config, name string, settings map[string]any, flow string) (signin.Result, error) {
	how := mcptools.Browsing{Flow: flow, Relayed: p.Relayed, Wait: p.Timeout}
	again := s.manager.SignedIn(cfg, name)
	var attempt *mcptools.Signin
	var err error
	if settings != nil {
		attempt, err = s.manager.LoginWith(cfg, name, settings, how)
	} else {
		attempt, err = s.manager.Login(cfg, name, how)
	}
	if err != nil {
		return signin.Result{}, err
	}
	stop := context.AfterFunc(p.Ctx, func() { attempt.Cancel(errors.New("Sign-in canceled.")) })
	defer stop()
	if p.Returning != nil {
		p.Returning(attempt.Login)
	}
	// The link may never come, or the sign-in may end without it. Either way the sign-in says why once it is done.
	if link, code, err := attempt.Prepared(p.Ctx); err == nil && link != "" {
		redirect := caught(attempt, code)
		if redirect != "" && p.Listening != nil {
			p.Listening(redirect)
		}
		explain(p, attempt, redirect)
		p.Instructions(link, code)
	}
	<-attempt.Done
	switch {
	case attempt.Err == nil:
	case p.Ctx.Err() != nil:
		return signin.Result{}, errors.Join(credentials.ErrCancelled, p.Ctx.Err())
	case errors.Is(attempt.Err, mcp.ErrSkipped):
		return signin.Result{}, credentials.ErrCancelled
	case attempt.NoToken:
		return signin.Result{}, &signin.Empty{Err: errors.New(attempt.Reason())}
	default:
		return signin.Result{}, errors.New(attempt.Reason())
	}
	result := signin.Result{Again: again, Tools: Tools(attempt.Listed), ToolsError: attempt.Discovery}
	if _, err := s.SignIns(p.Ctx, cfg, signin.Asked{Subject: Subject(name)}); err != nil {
		// The server is not saved yet, so its state comes from the sign-in itself.
		result.SignIn = &signinv1.SignIn{Subject: Subject(name).Message(), Title: name, State: signinv1.State_STATE_SIGNED_IN, SignsOut: true,
			Drafts: true, Methods: methods(flow)}
	}
	return result, nil
}

// caught returns the loopback address the browser comes back to at the end of attempt. It returns an empty string when the sign-in uses a
// code, and when the return goes to an address on the internet that forwards it here.
func caught(attempt *mcptools.Signin, code string) string {
	redirect := attempt.Login.Redirect()
	address, err := url.Parse(redirect)
	if code != "" || err != nil || !httpx.Loopback(address.Hostname()) {
		return ""
	}
	return redirect
}

// explain says through p how the browser's return reaches attempt when it does not arrive automatically: to redirect, or to an address that
// forwards it.
func explain(p *credentials.Prompter, attempt *mcptools.Signin, redirect string) {
	if note := attempt.Login.Note(); note != "" {
		p.Say("%s", note)
	} else if redirect != "" {
		p.Tunnel(redirect)
	}
}

// Step returns the step that shows attempt to a client. Other work for that client began the sign-in. elsewhere says the user's browser is
// on another computer than the server, and relayed that the client there catches its return.
func Step(ctx context.Context, attempt *mcptools.Signin, elsewhere, relayed bool) *signinv1.Step {
	step := &signinv1.Step{Id: attempt.ID}
	link, code, err := attempt.Prepared(ctx)
	if err != nil || link == "" {
		return step
	}
	step.Link, step.Code, step.Open, step.Redirect = link, code, true, caught(attempt, code)
	step.Relay = relayed && step.GetRedirect() != ""
	var said bytes.Buffer
	explain(&credentials.Prompter{Ctx: ctx, Out: &said, Remote: elsewhere && !relayed}, attempt, step.GetRedirect())
	for line := range strings.Lines(said.String()) {
		step.Say = append(step.Say, strings.TrimRight(line, "\n"))
	}
	return step
}

// Tools converts listed, the tools a server offers, to the form a sign-in reports.
func Tools(listed []mcptools.Summary) []*signinv1.Tool {
	var out []*signinv1.Tool
	for _, tool := range listed {
		told := &signinv1.Tool{Name: tool.Name, Description: tool.Description, Enabled: tool.On}
		if h := tool.Hints; h != nil {
			told.ReadOnly, told.Destructive, told.Idempotent, told.OpenWorld = h.ReadOnlyHint, h.DestructiveHint, h.IdempotentHint, h.OpenWorldHint
		}
		out = append(out, told)
	}
	return out
}

// Carried returns the sign-in with id in profile, which began with an add or the agent's connection prompt.
func (s servers) Carried(profile, id string) (signin.Carried, bool) {
	attempt, ok := s.manager.Signin(profile, id)
	if !ok {
		return signin.Carried{}, false
	}
	return signin.Carried{Subject: Subject(attempt.Server), Back: attempt.Login, Cancel: func() {
		attempt.Cancel(errors.New("Sign-in canceled by user."))
	}}, true
}

// SignOut clears the saved sign-in for the server subject identifies, or for every server when subject has an empty name, and keeps their
// settings.
func (s servers) SignOut(_ context.Context, cfg *config.Config, subject signin.Subject, _ bool) (signin.SignedOut, error) {
	names, err := s.manager.Logout(cfg, subject.Name, subject.Name == "")
	if err != nil && len(names) == 0 {
		return signin.SignedOut{}, err
	}
	var out signin.SignedOut
	for _, name := range names {
		out.Cleared = append(out.Cleared, Subject(name))
	}
	switch {
	case len(names) > 0:
		out.Said = "Signed out of " + strs.And(names) + ". Sign in again with /mcp sign-in " + cmp.Or(subject.Name, "<server>") +
			" when you need it."
		if err != nil {
			out.Said += " " + strs.Full(err.Error())
		}
	case subject.Name == "":
		out.Said = "No MCP server has a saved sign-in."
	default:
		out.Said = subject.Name + " has no saved sign-in."
	}
	return out, nil
}
