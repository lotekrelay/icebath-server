package packages

import (
	"context"

	"github.com/lotekrelay/icebath-server/v2/internal/config"
)

// User is implemented by features that declare a program or Python set and keep it running, such as a server started from it. The host asks
// them to stop it before a user-requested run (an install, check, update or pin) replaces the files, and to start it again afterward.
type User interface {
	Registrant
	// Pause stops what runs the program or Python set name and returns the function that starts it again, or nil when nothing runs it. The
	// host calls that function once the run is over, whether or not the files were replaced. The host holds the program store while Pause
	// runs, so Pause must not install or remove a program. The function it returns may do that.
	Pause(ctx context.Context, name string) (resume func())
}

// users collects the User registrants of r and all nested registries.
func (r *Registry) users() []User {
	var out []User
	for _, registrant := range r.registrants {
		switch got := registrant.(type) {
		case *Registry:
			out = append(out, got.users()...)
		case User:
			out = append(out, got)
		}
	}
	return out
}

// pause has every feature that runs the program or Python set name stop it, and returns the function that starts all of it again.
func (h *Packages) pause(ctx context.Context, name string) func() {
	var resumes []func()
	for _, user := range h.Registry.users() {
		if resume := user.Pause(ctx, name); resume != nil {
			resumes = append(resumes, resume)
		}
	}
	return func() {
		for _, resume := range resumes {
			resume()
		}
	}
}

// Allowed refuses a caller who may not install, change or remove one of the named programs in cfg's profile (Package.Holds). It skips
// unknown names, because the run itself reports them.
func (h *Packages) Allowed(ctx context.Context, cfg *config.Config, names []string) error {
	for _, name := range names {
		if p, err := h.Package(name); err == nil && p.Holds != nil {
			if err := p.Holds(ctx, cfg); err != nil {
				return err
			}
		}
	}
	return nil
}
