// Package signin runs every sign-in in icebath: the sign-ins to model providers, MCP servers and extensions' OAuth clients, and to the
// accounts for tools and programs. The owner of each sign-in offers it through Registrant. The sign-in runs here as a flow and sends its
// steps to whoever started it: a client over SignInService, or a slash command.
package signin

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"time"

	"connectrpc.com/connect/v2"

	"github.com/lotekrelay/icebath-server/v2/internal/config"
	"github.com/lotekrelay/icebath-server/v2/internal/credentials"
	"github.com/lotekrelay/icebath-server/v2/internal/server"
	signinv1 "github.com/lotekrelay/icebath-server/v2/pkg/gen/icebath/signin/v1"
	"github.com/lotekrelay/icebath-server/v2/pkg/strs"
)

// Kinds of subjects. A registrant that has its own kind defines that kind itself.
const (
	// Provider is a configured model provider, or one of its accounts.
	Provider = "provider"
	// ProviderKind is a kind of model provider. A sign-in to it adds a provider that has this kind.
	ProviderKind = "provider_kind"
	// Extension is an OAuth client an extension declares, named "<extension>:<client>".
	Extension = "extension"
	// Tool is the account a tool uses.
	Tool = "tool"
	// Program is the account for a program that icebath runs.
	Program = "program"
)

// Subject identifies what to sign in to.
type Subject struct {
	Kind, Name string
	// Account is one account at a subject that has several. It is empty when the subject itself is meant.
	Account string
}

// SubjectOf returns the subject message names.
func SubjectOf(message *signinv1.Subject) Subject {
	return Subject{Kind: strings.ToLower(strings.TrimSpace(message.GetKind())), Name: strings.TrimSpace(message.GetName()),
		Account: strings.TrimSpace(message.GetAccount())}
}

// Message returns s as clients get it.
func (s Subject) Message() *signinv1.Subject {
	return &signinv1.Subject{Kind: s.Kind, Name: s.Name, Account: s.Account}
}

// Asked selects the sign-ins to list. An empty Asked selects all of them. A kind selects that kind's sign-ins, and a kind with a name
// selects the sign-in to one subject.
type Asked struct {
	Subject
	// Look also reads the state of a sign-in only another program knows, which starts that program.
	Look bool
}

// Reports whether a selects subject.
func (a Asked) Of(subject Subject) bool {
	return (a.Kind == "" || a.Kind == subject.Kind) && (a.Name == "" || a.Name == subject.Name)
}

// Request is a sign-in to run.
type Request struct {
	Subject Subject
	// Method is the name, type or title that the subject lists for a method. When it is empty, the subject chooses the method itself.
	Method string
	// Settings are the flow's settings and options by name.
	Settings map[string]string
	// Title is the title of a new account. When it is empty, the signed-in identity is the title.
	Title string
	// Into identifies the subject where a method saves the sign-in, when it saves to another subject than Subject.
	Into string
	// Draft is a JSON object with settings for the subject to use instead of its saved settings, or empty.
	Draft string
	// Elsewhere is true when the user's browser is on another computer than the server. Relays is true when the client there catches the
	// browser's return and sends it to the server.
	Elsewhere, Relays bool
	// Timeout is how long each wait in the flow lasts. When it is zero, the flow sets its own waits.
	Timeout time.Duration
}

// Takes refuses a request for a method other than the ones names says, with NotFound. An empty method is any of them.
func (r Request) Takes(names ...string) error {
	if r.Method == "" || slices.ContainsFunc(names, func(name string) bool { return strings.EqualFold(name, r.Method) }) {
		return nil
	}
	return connect.NewError(connect.CodeNotFound, "No sign-in method named "+r.Method+" is available for "+r.Subject.Name+
		". Sign in with "+strings.Join(names, " or ")+".")
}

// Plan is a sign-in its owner resolved for a request, ready to run.
type Plan struct {
	// Title is what the sign-in's failure messages call the subject.
	Title string
	// Key identifies what the sign-in fills within the profile. A newer sign-in with the same key replaces this one. When it is empty, the
	// subject is the key.
	Key string
	// Claims are things on this computer that only this sign-in may use while it runs, such as a fixed loopback address. A newer sign-in in
	// any profile that claims one of them replaces this sign-in.
	Claims []string
	// Options and Settings are what the flow is run with (credentials.Prompter).
	Options, Settings map[string]string
	// Local is true when the flow signs in with something on the computer that runs icebath. The flow says this to a user at another
	// computer.
	Local bool
	// Apart is true when another program on the computer icebath runs on listens for the browser's return itself, so that a client neither
	// catches that return nor offers to paste it.
	Apart bool
	// Advice words a failure for the user, one line each. Nil words it in general.
	Advice func(err error) []string
	// Run drives the flow through p and keeps what it obtains, even when p.Ctx ended meanwhile. It returns *Unsaved for anything it could
	// not keep.
	Run func(p *credentials.Prompter) (Result, error)
}

// Result describes a successful sign-in.
type Result struct {
	// Subject is what was signed in to, with the saved account when the subject has several. An empty Subject means the subject in the
	// request.
	Subject Subject
	// SignIn describes the subject after the sign-in. When it is nil, the host lists the subject itself.
	SignIn *signinv1.SignIn
	// Identity is who signed in, or empty when the flow learned none.
	Identity string
	// Added is true when the sign-in added the subject, and Again when the subject or its account was signed in to before.
	Added, Again bool
	// Tools are what the subject offers once signed in to, and ToolsError is why they could not be listed.
	Tools      []*signinv1.Tool
	ToolsError string
}

// Unsaved is the error for a sign-in that worked but could not be saved.
type Unsaved struct{ Err error }

func (e *Unsaved) Error() string { return e.Err.Error() }

func (e *Unsaved) Unwrap() error { return e.Err }

// Empty is the error for a sign-in that finished without getting anything to sign in with.
type Empty struct{ Err error }

func (e *Empty) Error() string { return e.Err.Error() }

func (e *Empty) Unwrap() error { return e.Err }

// Unknown is the error for a subject a registrant does not have.
type Unknown struct{ Text string }

func (e *Unknown) Error() string { return e.Text }

// Registrant offers things to sign in to.
type Registrant interface {
	// Kinds returns the kinds of the subjects the registrant signs in to. Several registrants may share a kind.
	Kinds() []string
	// SignIns returns the subjects in cfg's profile that asked selects, each with its current state and its methods. It returns *Unknown
	// for a name it does not have in one of its kinds.
	SignIns(ctx context.Context, cfg *config.Config, asked Asked) ([]*signinv1.SignIn, error)
	// Plan resolves request for the profile of cfg, or refuses it: *Unknown for a subject it does not have, and any other error for a
	// sign-in that cannot start.
	Plan(ctx context.Context, cfg *config.Config, request Request) (Plan, error)
}

// Renewer is implemented by registrants that can renew or check a saved sign-in without the user. Renew returns a sentence that describes
// the result.
type Renewer interface {
	Renew(ctx context.Context, cfg *config.Config, subject Subject) (string, error)
}

// SignedOut is what signing out did.
type SignedOut struct {
	// Cleared are the subjects that had something saved.
	Cleared []Subject
	// Said is a sentence that describes the result.
	Said string
}

// SignerOut is implemented by registrants that can remove a saved sign-in. With all it signs out of all accounts at subject, or out of all
// subjects in its kind when subject has no name.
type SignerOut interface {
	SignOut(ctx context.Context, cfg *config.Config, subject Subject, all bool) (SignedOut, error)
}

// Action is something done to a sign-in besides starting and answering it.
type Action string

const (
	Cancelling Action = "cancel"
	Renewing   Action = "renew"
	SigningOut Action = "sign_out"
)

// Holder is implemented by registrants that hold an action on a sign-in to the user's own standing (server.CanLower), as starting and
// answering one always is.
type Holder interface {
	Holds(subject Subject, action Action) bool
}

// Carried is a sign-in its owner began itself, as part of other work such as adding an MCP server.
type Carried struct {
	Subject Subject
	// Back takes the browser's return.
	Back credentials.Return
	// Cancel ends the sign-in.
	Cancel func()
}

// Carrier is implemented by registrants that begin their own sign-ins. Clients answer and cancel those sign-ins by ID like any other.
type Carrier interface {
	Carried(profile, id string) (Carried, bool)
}

type Registry struct {
	registrants []Registrant
	// Host the registry is nested in, nil for the host's own
	host *SignIns
}

func (r *Registry) Register(registrant Registrant) {
	r.registrants = append(r.registrants, registrant)
}

// Host returns the host that runs the sign-ins.
func (r *Registry) Host() *SignIns {
	return r.host
}

// SignIns runs the sign-ins for every profile.
type SignIns struct {
	Registry
	config *config.Config
	// ctx lasts until Close, and every sign-in a slash command began runs under it.
	ctx  context.Context
	stop context.CancelFunc

	mu sync.Mutex
	// Running sign-ins, by ID
	flows map[string]*Flow
}

func New(cfg *config.Config) *SignIns {
	h := &SignIns{config: cfg, flows: map[string]*Flow{}}
	h.ctx, h.stop = context.WithCancel(context.Background())
	h.host = h
	return h
}

// Close cancels every running sign-in.
func (h *SignIns) Close() error {
	h.stop()
	for _, f := range h.matching(func(*Flow) bool { return true }) {
		f.cancel()
	}
	return nil
}

// Delete ends the sign-ins in a profile that is being deleted.
func (h *SignIns) Delete(profile string) error {
	return h.Stop(profile)
}

// Stop ends the sign-ins in profile before its folder is moved or deleted, and waits for them to free what they use.
func (h *SignIns) Stop(profile string) error {
	h.halt(h.matching(func(f *Flow) bool { return f.profile == profile }))
	return nil
}

// halt cancels flows and waits for them to end, for replaceWait at most.
func (h *SignIns) halt(flows []*Flow) {
	for _, f := range flows {
		f.cancel()
	}
	let := time.NewTimer(replaceWait)
	defer let.Stop()
	for _, f := range flows {
		select {
		case <-f.done:
		case <-let.C:
			return
		}
	}
}

// matching returns the running sign-ins that match accepts.
func (h *SignIns) matching(match func(*Flow) bool) []*Flow {
	h.mu.Lock()
	defer h.mu.Unlock()
	var out []*Flow
	for _, f := range h.flows {
		if match(f) {
			out = append(out, f)
		}
	}
	return out
}

// Elsewhere reports whether the user's browser is on another computer than the server. A request with remote says that it is. Otherwise a
// client with here says that it shares the server's computer. Without both, Elsewhere is true when the request came from another computer,
// or when an in-process client runs in a remote session without its own browser.
func Elsewhere(ctx context.Context, remote, here bool) bool {
	switch {
	case remote:
		return true
	case here:
		return false
	}
	return server.Elsewhere(ctx) || server.Own(ctx) && credentials.Remote()
}

// owned calls do with each registrant that signs in to the kind of subject until one has the subject. It fails with NotFound when none
// has it.
func (h *SignIns) owned(subject Subject, do func(Registrant) error) error {
	if subject.Kind == "" {
		return connect.NewError(connect.CodeInvalidArgument, "Give the kind and the name of what to sign in to.")
	}
	var missing error
	for _, registrant := range h.registrants {
		if !slices.Contains(registrant.Kinds(), subject.Kind) {
			continue
		}
		err := do(registrant)
		if _, unknown := errors.AsType[*Unknown](err); !unknown {
			return refused(err)
		}
		missing = err
	}
	if missing != nil {
		return connect.NewError(connect.CodeNotFound, strs.Filled(missing.Error(), "This profile has nothing named "+subject.Name+
			" to sign in to."))
	}
	return connect.NewError(connect.CodeNotFound, "icebath has no sign-ins for the kind "+subject.Kind+".")
}

// refused returns err as a Connect error. An error that already has a code keeps it, and any other error gets FailedPrecondition.
func refused(err error) error {
	if err == nil {
		return nil
	}
	if _, coded := errors.AsType[*connect.Error](err); coded {
		return err
	}
	return server.Refuse(connect.CodeFailedPrecondition, err)
}

// List returns what the profile of cfg signs in to among what asked names, in the order the registrants offer it.
func (h *SignIns) List(ctx context.Context, cfg *config.Config, asked Asked) ([]*signinv1.SignIn, error) {
	var out []*signinv1.SignIn
	switch {
	case asked.Kind == "" && asked.Name != "":
		return nil, connect.NewError(connect.CodeInvalidArgument, "Give the kind as well as the name of what to list.")
	case asked.Name != "":
		if err := h.owned(asked.Subject, func(registrant Registrant) error {
			listed, err := registrant.SignIns(ctx, cfg, asked)
			out = listed
			return err
		}); err != nil {
			return nil, err
		}
	default:
		for _, registrant := range h.registrants {
			if asked.Kind != "" && !slices.Contains(registrant.Kinds(), asked.Kind) {
				continue
			}
			listed, err := registrant.SignIns(ctx, cfg, asked)
			if err != nil {
				return nil, refused(err)
			}
			out = append(out, listed...)
		}
	}
	for _, signIn := range out {
		if f, ok := h.Under(cfg.Profile(), SubjectOf(signIn.GetSubject())); ok {
			signIn.Flow = f.id
		}
	}
	return out, nil
}

// Returns the current sign-in for subject, or only its name when it cannot be listed.
func (h *SignIns) stands(ctx context.Context, cfg *config.Config, subject Subject) *signinv1.SignIn {
	listed, err := h.List(ctx, cfg, Asked{Subject: subject})
	if err != nil || len(listed) == 0 {
		return &signinv1.SignIn{Subject: subject.Message()}
	}
	return listed[0]
}

// Holds reports whether action on subject is held to the user's own standing.
func (h *SignIns) Holds(subject Subject, action Action) bool {
	return slices.ContainsFunc(h.registrants, func(registrant Registrant) bool {
		holder, ok := registrant.(Holder)
		return ok && slices.Contains(registrant.Kinds(), subject.Kind) && holder.Holds(subject, action)
	})
}

// Renew renews or checks the saved sign-in to subject. It returns the sign-in's state after that and a sentence that describes the result.
func (h *SignIns) Renew(ctx context.Context, cfg *config.Config, subject Subject) (*signinv1.RenewResponse, error) {
	if subject.Name == "" {
		return nil, connect.NewError(connect.CodeInvalidArgument, "Say which sign-in to renew.")
	}
	said := ""
	if err := h.owned(subject, func(registrant Registrant) error {
		renewer, ok := registrant.(Renewer)
		if !ok {
			return connect.NewError(connect.CodeUnimplemented, "icebath cannot renew this sign-in. Sign in again when it runs out.")
		}
		var err error
		said, err = renewer.Renew(ctx, cfg, subject)
		return err
	}); err != nil {
		return nil, err
	}
	return &signinv1.RenewResponse{SignIn: h.stands(ctx, cfg, subject), Said: said}, nil
}

// SignOut cancels the running sign-ins to subject and removes the saved sign-in. With all it signs out of all accounts at subject, or out
// of all subjects in its kind when subject has no name.
func (h *SignIns) SignOut(ctx context.Context, cfg *config.Config, subject Subject, all bool) (*signinv1.SignOutResponse, error) {
	if subject.Name == "" && !all {
		return nil, connect.NewError(connect.CodeInvalidArgument, "Say what to sign out of, or ask to sign out of everything with this kind.")
	}
	response := &signinv1.SignOutResponse{}
	var said []string
	out := func(registrant Registrant) error {
		signer, ok := registrant.(SignerOut)
		if !ok {
			return connect.NewError(connect.CodeUnimplemented, "This sign-in cannot be removed from here.")
		}
		signed, err := signer.SignOut(ctx, cfg, subject, all)
		for _, cleared := range signed.Cleared {
			response.Cleared = append(response.Cleared, cleared.Message())
		}
		if signed.Said != "" {
			said = append(said, signed.Said)
		}
		return err
	}
	// Running sign-ins end first, so none of them can save what is about to be removed.
	h.halt(h.matching(func(f *Flow) bool {
		return f.profile == cfg.Profile() && f.subject.Kind == subject.Kind && (subject.Name == "" || f.subject.Name == subject.Name) &&
			(subject.Account == "" || f.subject.Account == subject.Account)
	}))
	if subject.Name != "" {
		if err := h.owned(subject, out); err != nil {
			return nil, err
		}
		response.SignIn, response.Said = h.stands(ctx, cfg, subject), strings.Join(said, " ")
		return response, nil
	}
	known := false
	for _, registrant := range h.registrants {
		if !slices.Contains(registrant.Kinds(), subject.Kind) {
			continue
		}
		known = true
		if err := out(registrant); err != nil {
			return nil, refused(err)
		}
	}
	if !known {
		return nil, connect.NewError(connect.CodeNotFound, "icebath has no sign-ins for the kind "+subject.Kind+".")
	}
	response.Said = strings.Join(said, " ")
	return response, nil
}
