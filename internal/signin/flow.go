package signin

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"connectrpc.com/connect/v2"

	"github.com/lotekrelay/icebath-server/v2/internal/config"
	"github.com/lotekrelay/icebath-server/v2/internal/credentials"
	signinv1 "github.com/lotekrelay/icebath-server/v2/pkg/gen/icebath/signin/v1"
	"github.com/lotekrelay/icebath-server/v2/pkg/httpx"
	"github.com/lotekrelay/icebath-server/v2/pkg/strs"
)

const (
	// replaceWait bounds how long a new sign-in waits for the one it replaces to end, which a client that stopped reading can hold up.
	replaceWait = 10 * time.Second
	// aliveEvery is how often a sign-in that waits tells its client that the server is still there.
	aliveEvery = 10 * time.Second
	// standsWait limits how long a successful sign-in waits to list its subject before it sends the last step.
	standsWait = 30 * time.Second
)

// Planned is a sign-in resolved for a profile, ready for Run.
type Planned struct {
	Plan
	request Request
	keys    []string
}

// Scope returns the key for what the sign-in fills. A service keeps its request IDs under that key.
func (p *Planned) Scope() string {
	return p.keys[0]
}

// Flow is a running sign-in.
type Flow struct {
	id      string
	profile string
	// subject is what the request signs in to.
	subject Subject
	// keys identify what the sign-in fills and claims. A newer sign-in that shares a key replaces this one.
	keys   []string
	apart  bool
	cancel context.CancelFunc
	// leave removes the flow from the running sign-ins.
	leave   func()
	sink    func(*signinv1.Step) error
	answers chan string
	// done is closed once the flow has ended and the callback port it listened on is free again. By then last is the last step, or nil when
	// the client left before the end.
	done chan struct{}
	last *signinv1.Step

	// sendMu serializes the steps. A step waits for the client to read it, so nothing that answers the client waits on this lock.
	sendMu sync.Mutex
	closed bool
	err    error

	// mu guards the fields below. Answer reads them while a step may still be on its way to the client.
	mu       sync.Mutex
	question int32
	asking   bool
	// redirect is the loopback address where the flow awaits the browser. listening is the address the flow reported itself, for a link
	// that leaves it out.
	redirect, listening string
	// back takes the browser's return. It is the value the flow reported last (credentials.Prompter.Opened and Returning), and nil before
	// the flow reported any. A pasted address goes only to back, never to a listener found by the address the flow gives. Another sign-in
	// can listen at that address before this flow listens, after its listener closed, or when the flow gives an address it never listens at
	// itself.
	back credentials.Return
	// replaced is true once a newer sign-in took this one's place.
	replaced bool
	// relays is true when the user's computer is not the server's computer and the client there catches the browser's return and sends it
	// to the server. Every step with a redirect then tells the client to relay that return.
	relays bool
}

// ID returns the ID Answer takes.
func (f *Flow) ID() string {
	return f.id
}

// Wait waits for the sign-in to end and returns its last step.
func (f *Flow) Wait(ctx context.Context) (*signinv1.Step, error) {
	select {
	case <-f.done:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	if f.last == nil {
		return nil, credentials.ErrCancelled
	}
	return f.last, nil
}

// send gives the client one step and cancels the flow if the client cannot be reached.
func (f *Flow) send(step *signinv1.Step) error {
	f.sendMu.Lock()
	defer f.sendMu.Unlock()
	if f.closed {
		return f.err
	}
	step.Id = f.id
	if err := f.sink(step); err != nil {
		f.closed = true
		f.err = err
		f.cancel()
		return err
	}
	return nil
}

// finish gives the client the last step. The flow has left the running sign-ins by then, so whoever has that step finds the flow gone.
func (f *Flow) finish(step *signinv1.Step) error {
	f.leave()
	err := f.send(step)
	step.Id = f.id
	return err
}

// close ends the steps. Anything the flow started and left running can no longer send a step after it.
func (f *Flow) close() {
	f.sendMu.Lock()
	defer f.sendMu.Unlock()
	f.closed = true
}

// beginAsk advances the number of the question and marks the flow as awaiting an answer. An answer that reached the flow after the
// question it was for had been answered is dropped here, under the lock answer takes, so it can never answer this question instead.
func (f *Flow) beginAsk() int32 {
	f.mu.Lock()
	defer f.mu.Unlock()
	select {
	case <-f.answers:
	default:
	}
	f.question++
	f.asking = true
	return f.question
}

// answer passes text to the question the flow is asking when q is that question's number, or to whichever question is open when q is zero.
// It reports whether the flow was asking at all. The check and the hand-off are one step under the lock that beginAsk opens the next
// question under, so an answer meant for an earlier question never reaches a later one.
func (f *Flow) answer(q int32, text string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	if !f.asking {
		return false
	}
	if q == 0 || q == f.question {
		select {
		case f.answers <- text:
		default:
		}
	}
	return true
}

// endAsk clears the awaiting mark if q is still the number of the open question.
func (f *Flow) endAsk(q int32) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.question == q {
		f.asking = false
	}
}

// linked returns the loopback address where the sign-in at link sends the browser back. It takes the address in the link, or otherwise the
// address the flow reported, and returns empty when both are missing. It always returns empty when another program takes the return. Before
// the link leaves the server, linked gives the link's state to f.back, which takes the flow's return. The browser brings that state back,
// so f.back refuses a return or a pasted address that has another sign-in's state or no state at all, and never takes it for this sign-in's
// return. Lock order: f.mu first, then the callback's lock.
func (f *Flow) linked(link string) string {
	if f.apart {
		return ""
	}
	redirect := loopbackRedirect(link)
	f.mu.Lock()
	defer f.mu.Unlock()
	redirect = cmp.Or(redirect, f.listening)
	if redirect != "" {
		f.redirect = redirect
		if f.back != nil {
			f.back.Expect(linkState(link))
		}
	}
	return redirect
}

// linkState returns the link's state parameter, which the browser brings back, or empty when the link has no such parameter.
func linkState(link string) string {
	parsed, err := url.Parse(strings.TrimSpace(link))
	if err != nil {
		return ""
	}
	return strings.TrimSpace(parsed.Query().Get("state"))
}

// loopbackRedirect returns the loopback address where the sign-in at link redirects the browser, read from its redirect_uri or callback_url
// query parameter, or empty when the link has no such address.
func loopbackRedirect(link string) string {
	parsed, err := url.Parse(strings.TrimSpace(link))
	if err != nil {
		return ""
	}
	query := parsed.Query()
	for _, param := range []string{"redirect_uri", "callback_url"} {
		target := strings.TrimSpace(query.Get(param))
		dest, err := url.Parse(target)
		if target == "" || err != nil || (dest.Scheme != "http" && dest.Scheme != "https") || dest.Port() == "" {
			continue
		}
		if httpx.Loopback(dest.Hostname()) {
			return target
		}
	}
	return ""
}

// listen records redirect as the address the flow reported it listens at, or that it stopped listening when redirect is empty.
func (f *Flow) listen(redirect string) {
	redirect = strings.TrimSpace(redirect)
	f.mu.Lock()
	defer f.mu.Unlock()
	f.listening = redirect
}

// returning records that back takes the browser's return. A pasted address then goes to back as well.
func (f *Flow) returning(back credentials.Return) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.back = back
}

// replace ends the flow for a newer one.
func (f *Flow) replace() {
	f.mu.Lock()
	f.replaced = true
	f.mu.Unlock()
	f.cancel()
}

// fail ends a flow that did not sign in with the last step, which tells its client why: a newer flow replaced it, or what err says, and
// returns that step once its client got it. ctx is the client's request, and a client that left gets nothing, since its stream is gone,
// which fail returns as the error.
func (f *Flow) fail(ctx context.Context, err error, plan Plan) (*signinv1.Step, error) {
	f.mu.Lock()
	replaced := f.replaced
	f.mu.Unlock()
	step := unsigned(err, plan)
	switch {
	case replaced:
		const told = "A newer sign-in replaced this one."
		step = &signinv1.Step{Done: true, Failure: signinv1.Failure_FAILURE_REPLACED, Error: told, Advice: []string{told}}
	case ctx.Err() != nil:
		return nil, ctx.Err()
	}
	if err := f.finish(step); err != nil {
		return nil, err
	}
	return step, nil
}

// unsigned builds the last step for a flow that did not sign in: the kind of failure, the reason, and the advice for the user.
func unsigned(err error, plan Plan) *signinv1.Step {
	step := &signinv1.Step{Done: true, Failure: signinv1.Failure_FAILURE_FAILED, Error: strs.Full(err.Error())}
	refused, isRefused := errors.AsType[*credentials.AuthError](err)
	_, isEmpty := errors.AsType[*Empty](err)
	switch {
	case credentials.Cancelled(err):
		step.Failure, step.Error = signinv1.Failure_FAILURE_CANCELLED, credentials.ErrCancelled.Error()
	case credentials.Unreachable(err):
		step.Failure = signinv1.Failure_FAILURE_UNREACHABLE
	case isEmpty:
		step.Failure = signinv1.Failure_FAILURE_EMPTY
	case isRefused:
		step.Error = strs.Full(refused.Message)
		if refused.Code == credentials.Expired {
			step.Failure = signinv1.Failure_FAILURE_EXPIRED
		}
	}
	if plan.Advice != nil {
		step.Advice = plan.Advice(err)
		return step
	}
	title := strs.Filled(plan.Title, "the sign-in service")
	switch step.Failure {
	case signinv1.Failure_FAILURE_CANCELLED:
		step.Advice = []string{"The sign-in to " + title + " was cancelled. Start it again when you are ready."}
	case signinv1.Failure_FAILURE_UNREACHABLE:
		step.Advice = []string{"icebath could not reach " + title + ", so the sign-in stopped. Check your internet connection or proxy, then " +
			"sign in again.", "  Details: " + err.Error()}
	default:
		step.Advice = []string{"Could not sign in to " + title + ". " + step.Error}
	}
	return step
}

// put sends step, a question, and blocks until it is answered or the flow is cancelled.
func (f *Flow) put(ctx context.Context, writer *stepWriter, step *signinv1.Step) (string, bool) {
	writer.flush()
	q := f.beginAsk()
	defer f.endAsk(q)
	step.Question = q
	if err := f.send(step); err != nil {
		return "", false
	}
	select {
	case text := <-f.answers:
		return text, true
	case <-ctx.Done():
		return "", false
	}
}

// show sends a verification link, an optional user code, and the loopback address where the browser is redirected. With open it asks the
// client to open the link in the user's browser now, because the server never opens the user's browser itself. A client with a browser that
// cannot reach the address relays the browser's return from there, or asks the user to paste the address the browser ended on.
func (f *Flow) show(writer *stepWriter, link, code string, open bool) error {
	writer.flush()
	link, code = strings.TrimSpace(link), strings.TrimSpace(code)
	if link == "" && code == "" {
		return nil
	}
	redirect := f.linked(link)
	return f.send(&signinv1.Step{Link: link, Code: code, Open: open, Redirect: redirect, Relay: f.relays && redirect != ""})
}

// stepWriter buffers what a flow prints and sends the completed lines that are not empty as steps.
type stepWriter struct {
	flow *Flow
	mu   sync.Mutex
	buf  []byte
}

func (w *stepWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	w.buf = append(w.buf, p...)
	var lines []string
	for {
		cut := bytes.IndexByte(w.buf, '\n')
		if cut < 0 {
			break
		}
		line := strings.TrimRight(string(w.buf[:cut]), "\r")
		w.buf = w.buf[cut+1:]
		if strings.TrimSpace(line) != "" {
			lines = append(lines, line)
		}
	}
	w.mu.Unlock()
	if len(lines) > 0 {
		if err := w.flow.send(&signinv1.Step{Say: lines}); err != nil {
			return 0, err
		}
	}
	return len(p), nil
}

// flush sends any buffered trailing line that did not end with a newline.
func (w *stepWriter) flush() {
	w.mu.Lock()
	text := strings.TrimRight(string(w.buf), "\r\n")
	w.buf = nil
	w.mu.Unlock()
	if strings.TrimSpace(text) != "" {
		_ = w.flow.send(&signinv1.Step{Say: []string{text}})
	}
}

// Under returns the newest running sign-in to subject in profile. Without an account, a running sign-in to any account of subject counts.
func (h *SignIns) Under(profile string, subject Subject) (*Flow, bool) {
	flows := h.matching(func(f *Flow) bool {
		f.mu.Lock()
		replaced := f.replaced
		f.mu.Unlock()
		return !replaced && f.profile == profile && f.subject.Kind == subject.Kind && f.subject.Name == subject.Name &&
			(subject.Account == "" || f.subject.Account == subject.Account)
	})
	if len(flows) == 0 {
		return nil, false
	}
	return flows[0], true
}

// Plan resolves request for the profile of cfg. It fails with NotFound for a subject or a method that does not exist and with
// FailedPrecondition, saying what to do, for a sign-in that cannot run.
func (h *SignIns) Plan(ctx context.Context, cfg *config.Config, request Request) (*Planned, error) {
	if request.Subject.Name == "" {
		return nil, connect.NewError(connect.CodeInvalidArgument, "Give the kind and the name of what to sign in to.")
	}
	planned := &Planned{request: request}
	if err := h.owned(request.Subject, func(registrant Registrant) error {
		plan, err := registrant.Plan(ctx, cfg, request)
		planned.Plan = plan
		return err
	}); err != nil {
		return nil, err
	}
	subject := request.Subject
	key := cmp.Or(planned.Key, subject.Kind+"\x00"+subject.Name+"\x00"+subject.Account)
	planned.keys = []string{cfg.Profile() + "\x00" + key}
	for _, claim := range planned.Claims {
		// A claim belongs to this computer and not to the profile. Its key has an empty first part, so it never equals a profile's own key.
		planned.keys = append(planned.keys, "\x00"+claim)
	}
	return planned, nil
}

// Run runs planned for cfg's profile, gives sink its steps, and returns its last step. A flow that obtained a credential returns its last
// step even when the client did not get that step, because a sign-in that was used up at the other end cannot be repeated. Any other flow
// returns an error when its client left before the end or did not get the last step. ctx belongs to the client, so a client that leaves
// cancels a flow that is still waiting. A new flow for something that already has a running flow replaces that flow, after the older one
// frees its callback port.
func (h *SignIns) Run(ctx context.Context, cfg *config.Config, planned *Planned, sink func(*signinv1.Step) error) (*signinv1.Step, error) {
	flowCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	request, plan := planned.request, planned.Plan
	f := &Flow{id: strs.Random(16), profile: cfg.Profile(), subject: request.Subject, keys: planned.keys, apart: plan.Apart, cancel: cancel,
		sink: sink, answers: make(chan string, 1), done: make(chan struct{})}
	f.leave = func() {
		h.mu.Lock()
		delete(h.flows, f.id)
		h.mu.Unlock()
	}
	defer close(f.done)
	h.mu.Lock()
	var older []*Flow
	for _, other := range h.flows {
		if slices.ContainsFunc(other.keys, func(key string) bool { return slices.Contains(f.keys, key) }) {
			older = append(older, other)
		}
	}
	h.flows[f.id] = f
	h.mu.Unlock()
	defer f.leave()
	defer f.close()
	var err error
	f.last, err = h.drive(ctx, flowCtx, cfg, f, planned, older)
	return f.last, err
}

// drive ends the flows in older, which f replaces, and waits for them to free their callback ports. It then runs the plan in planned as f,
// and sends and returns the last step.
func (h *SignIns) drive(ctx, flowCtx context.Context, cfg *config.Config, f *Flow, planned *Planned, older []*Flow) (*signinv1.Step, error) {
	request, plan := planned.request, planned.Plan
	// Every older flow gets the signal to end at once, so none keeps waiting for another older flow while this one waits for it.
	for _, other := range older {
		other.replace()
	}
	for _, other := range older {
		let := time.NewTimer(replaceWait)
		select {
		case <-other.done:
		case <-let.C:
		case <-flowCtx.Done():
			let.Stop()
			// A still newer flow, Cancel, or a stopping server can end this flow while it waits. Its last step then says that, like the
			// last step in any other flow.
			return f.fail(ctx, errors.Join(credentials.ErrCancelled, flowCtx.Err()), plan)
		}
		let.Stop()
	}
	if err := f.send(&signinv1.Step{}); err != nil {
		return nil, err
	}
	go f.alive(flowCtx)
	f.relays = request.Elsewhere && request.Relays
	writer := &stepWriter{flow: f}
	// The flow always sends its links to the client, which is where the user is. When the browser's return cannot reach the server on its
	// own and the client does not relay it, the flow gives the steps for a pasted address instead.
	prompter := &credentials.Prompter{
		Ctx: flowCtx,
		Out: writer,
		Ask: func(label string, secret bool) (string, bool) {
			return f.put(flowCtx, writer, &signinv1.Step{Ask: label, Secret: secret})
		},
		File: func(label string) (string, bool) {
			return f.put(flowCtx, writer, &signinv1.Step{Ask: label, File: true})
		},
		Choose: func(label string, choices []credentials.Choice, other bool) (string, bool) {
			step := &signinv1.Step{Ask: label, Other: other}
			for _, choice := range choices {
				step.Choices = append(step.Choices, &signinv1.Choice{Value: choice.Value, Title: strs.Filled(choice.Title, choice.Value),
					About: choice.About})
			}
			return f.put(flowCtx, writer, step)
		},
		Confirm: func(label string) bool {
			_, ok := f.put(flowCtx, writer, &signinv1.Step{Ask: label, Confirm: true})
			return ok
		},
		Show:      func(link, code string) { _ = f.show(writer, link, code, false) },
		Open:      func(link string) error { return f.show(writer, link, "", true) },
		Listening: f.listen,
		Opened:    func(back *credentials.Callback) { f.returning(back) },
		Returning: f.returning,
		Remote:    request.Elsewhere && !f.relays,
		Relayed:   f.relays,
		Timeout:   request.Timeout,
		Options:   plan.Options,
		Settings:  plan.Settings,
		Env:       cfg.Getenv,
		Profile:   cfg.Profile(),
		Folder:    cfg.ProfileDir(cfg.Profile()),
	}
	if plan.Local && request.Elsewhere {
		// The sign-in reads or opens another program's sign-in, a program or credential files. These are on the server's computer and not
		// on the user's computer.
		prompter.Say("This sign-in uses what is on the computer that runs icebath, not what is on your computer.")
	}
	result, err := plan.Run(prompter)
	writer.flush()
	if unsaved, ok := errors.AsType[*Unsaved](err); ok {
		// The credential is used up either way, so the last step counts whether or not the client got it.
		told := strs.Full(unsaved.Error())
		step := &signinv1.Step{Done: true, Failure: signinv1.Failure_FAILURE_UNSAVED, Error: told,
			Advice: []string{"The sign-in worked, and the account could not be saved. " + told}}
		_ = f.finish(step)
		return step, nil
	}
	if err != nil {
		return f.fail(ctx, err, plan)
	}
	subject := result.Subject
	if subject == (Subject{}) {
		subject = request.Subject
	}
	step := &signinv1.Step{Done: true, SignIn: result.SignIn, Identity: result.Identity, Added: result.Added, Again: result.Again,
		Tools: result.Tools, ToolsError: result.ToolsError}
	if step.SignIn == nil {
		looking, stop := context.WithTimeout(context.WithoutCancel(ctx), standsWait)
		step.SignIn = h.stands(looking, cfg, subject)
		stop()
	}
	// The sign-in is over, so its own ID is no longer one to answer.
	if step.SignIn.GetFlow() == f.id {
		step.SignIn.Flow = ""
	}
	// The sign-in is already saved, so the last step counts whether or not the client got it.
	_ = f.finish(step)
	return step, nil
}

// alive tells the client now and then, until ctx ends, that the server still waits.
func (f *Flow) alive(ctx context.Context) {
	ticker := time.NewTicker(aliveEvery)
	defer ticker.Stop()
	for {
		select {
		case <-ticker.C:
			if f.send(&signinv1.Step{Keepalive: true}) != nil {
				return
			}
		case <-ctx.Done():
			return
		}
	}
}

// Answer passes the content of request to the sign-in with its ID in profile. The content is an answer to the open question, an address the
// user pasted, or the browser's return that a client relayed.
func (h *SignIns) Answer(profile string, request *signinv1.AnswerRequest) (*signinv1.AnswerResponse, error) {
	id := strings.TrimSpace(request.GetId())
	f := h.flow(profile, id)
	var back credentials.Return
	redirected, found := false, f != nil
	if found {
		f.mu.Lock()
		redirected, back = f.redirect != "", f.back
		f.mu.Unlock()
	} else if carried, ok := h.carried(profile, id); ok {
		found, back = true, carried.Back
	}
	if relayed := strings.TrimSpace(request.GetRelayed()); relayed != "" {
		return relay(back, relayed)
	}
	if !found {
		return nil, connect.NewError(connect.CodeNotFound, "Sign-in flow is no longer active.")
	}
	pasted := strings.TrimSpace(request.GetPasted())
	if pasted == "" {
		if f != nil {
			f.answer(request.GetQuestion(), request.GetText())
		}
		return &signinv1.AnswerResponse{}, nil
	}
	// A pasted address answers the question the flow asks for it, and otherwise goes to what awaits the browser.
	if f != nil && f.answer(request.GetQuestion(), pasted) {
		return &signinv1.AnswerResponse{}, nil
	}
	if !redirected && back == nil {
		return nil, connect.NewError(connect.CodeFailedPrecondition, "Sign-in flow is not currently waiting for a browser callback.")
	}
	if err := deliver(back, pasted); err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err.Error())
	}
	return &signinv1.AnswerResponse{}, nil
}

// flow returns the running sign-in id in profile, or nil.
func (h *SignIns) flow(profile, id string) *Flow {
	h.mu.Lock()
	defer h.mu.Unlock()
	if f := h.flows[id]; f != nil && f.profile == profile {
		return f
	}
	return nil
}

// carried returns the sign-in id its owner began itself in profile.
func (h *SignIns) carried(profile, id string) (Carried, bool) {
	for _, registrant := range h.registrants {
		if carrier, ok := registrant.(Carrier); ok {
			if carried, ok := carrier.Carried(profile, id); ok {
				return carried, true
			}
		}
	}
	return Carried{}, false
}

// Returns the subject for the running sign-in id in profile, and false when there is no such sign-in.
func (h *SignIns) Of(profile, id string) (Subject, bool) {
	if f := h.flow(profile, id); f != nil {
		return f.subject, true
	}
	carried, ok := h.carried(profile, id)
	return carried.Subject, ok
}

// Cancel ends the running sign-in id in profile. A sign-in that already ended is left alone.
func (h *SignIns) Cancel(profile, id string) {
	if f := h.flow(profile, id); f != nil {
		f.cancel()
	} else if carried, ok := h.carried(profile, id); ok {
		carried.Cancel()
	}
}

// relay takes relayed, the browser's return that a client caught on the user's computer, and gives it to back in place of the flow's own
// listener. It answers with the page for the browser. A sign-in that is gone, or that is not waiting for a browser here, gets the page that
// says the sign-in stopped waiting, so the browser always gets an answer.
func relay(back credentials.Return, relayed string) (*signinv1.AnswerResponse, error) {
	address, err := url.Parse(relayed)
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, "The relayed address cannot be read. Send the path and query the browser "+
			"asked for.")
	}
	if back == nil {
		return &signinv1.AnswerResponse{Page: credentials.Page("", false, false)}, nil
	}
	if path := address.EscapedPath(); path != "" && path != back.Path() && address.Path != back.Path() {
		return nil, connect.NewError(connect.CodeInvalidArgument, "The relayed address does not end at "+back.Path()+", where this sign-in "+
			"waits for the browser.")
	}
	page, took := back.Returned(address.Query())
	return &signinv1.AnswerResponse{Page: page, Accepted: took}, nil
}

// deliver gives the pasted browser address to back, with the same effect as the browser reaching the flow's listener. The flow runs in this
// process, so the address goes to it here and not over the network. A loopback name is therefore never resolved. Resolving one can be slow,
// and it can give the IPv6 loopback first when the listener uses the IPv4 loopback. Another listener at the same port, in another program
// on another loopback or in another sign-in, never receives the pasted code. back is nil when the flow is not waiting for the browser here.
// Such a flow may still be running: it has not begun to wait, or it asks for the pasted address in its own question. The error therefore
// tells the user to wait for that question and does not say that the sign-in ended.
func deliver(back credentials.Return, pasted string) error {
	if back != nil {
		return back.Deliver(pasted)
	}
	query := pasted
	if _, after, found := strings.Cut(query, "?"); found {
		query = after
	}
	query, _, _ = strings.Cut(query, "#")
	values, err := url.ParseQuery(query)
	if err != nil || values.Get("code") == "" && values.Get("error") == "" {
		return errors.New("The pasted URL does not contain a code or error parameter. Copy the full URL from the browser's address bar, " +
			"even if the page did not load.")
	}
	return errors.New("This sign-in is not listening for the browser here, so the pasted address was not handed to it. If the sign-in " +
		"asks for the address, paste it there.")
}

// Begun is a sign-in a slash command began, as far as its first link or question.
type Begun struct {
	mu sync.Mutex
	// said are the lines of the flow so far, and shown the step that shows its link or asks its question first.
	said  []string
	shown *signinv1.Step
	// ready is closed once the flow shows a link, asks, or ended.
	ready chan struct{}
	once  sync.Once
	// ended is closed once the flow ended, with last its last step.
	ended chan struct{}
	last  *signinv1.Step
}

// take keeps the lines each step says, up to the first step that shows a link or a code or asks a question. It keeps that step too, and
// ignores the steps after it.
func (b *Begun) take(step *signinv1.Step) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.shown == nil {
		b.said = append(b.said, step.GetSay()...)
		if step.GetLink() != "" || step.GetCode() != "" || step.GetAsk() != "" {
			b.shown = step
			b.once.Do(func() { close(b.ready) })
		}
	}
	return nil
}

// Said returns the lines the flow said before its link or question.
func (b *Begun) Said() []string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return slices.Clone(b.said)
}

// Link returns the link to open and the code to enter there, both empty when the flow signed in without one or asks a question first.
func (b *Begun) Link() (link, code string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.shown.GetLink(), b.shown.GetCode()
}

// Ask returns the question the flow asks first, or empty.
func (b *Begun) Ask() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.shown.GetAsk()
}

// Last returns the flow's last step once the flow has ended, and nil while it is still running.
func (b *Begun) Last() *signinv1.Step {
	select {
	case <-b.ended:
		return b.last
	default:
		return nil
	}
}

// Ended is the error for a sign-in that ended without signing in.
type Ended struct{ Step *signinv1.Step }

func (e *Ended) Error() string {
	return strs.Filled(e.Step.GetError(), "The sign-in ended before it finished.")
}

// Begin starts request for cfg's profile in the background, for a caller like a slash command. It returns once the flow shows a link or
// asks a question, or once it signed in without either. The flow then runs until it ends or this host closes. over, when it is not nil,
// gets the last step. A flow that ends before it shows anything returns *Ended. When the caller leaves before that point, the flow is
// cancelled, because nobody has its link.
func (h *SignIns) Begin(ctx context.Context, cfg *config.Config, request Request, over func(*signinv1.Step)) (*Begun, error) {
	planned, err := h.Plan(ctx, cfg, request)
	if err != nil {
		return nil, Plain(err)
	}
	b := &Begun{ready: make(chan struct{}), ended: make(chan struct{})}
	flowCtx, cancel := context.WithCancel(h.ctx)
	go func() {
		defer cancel()
		last, err := h.Run(flowCtx, cfg, planned, b.take)
		if last == nil {
			last = unsigned(errors.Join(credentials.ErrCancelled, err), planned.Plan)
		}
		b.last = last
		close(b.ended)
		b.once.Do(func() { close(b.ready) })
		if over != nil {
			over(last)
		}
	}()
	select {
	case <-b.ready:
	case <-ctx.Done():
		cancel()
		return nil, ctx.Err()
	}
	if last := b.Last(); last.GetFailure() != signinv1.Failure_FAILURE_UNSPECIFIED {
		return nil, &Ended{Step: last}
	}
	return b, nil
}

// Plain returns a Connect error with only its message, for a user to read, and any other error unchanged.
func Plain(err error) error {
	if refused, ok := errors.AsType[*connect.Error](err); ok {
		return errors.New(refused.Message())
	}
	return err
}
