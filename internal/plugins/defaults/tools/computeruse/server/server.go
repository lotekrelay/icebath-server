package server

import (
	"context"
	"errors"
	"fmt"
	"runtime"
	"slices"
	"strings"

	"connectrpc.com/connect/v2"

	"github.com/lotekrelay/icebath-server/v2/internal/config"
	cuconfig "github.com/lotekrelay/icebath-server/v2/internal/plugins/defaults/tools/computeruse/config"
	"github.com/lotekrelay/icebath-server/v2/internal/plugins/defaults/tools/computeruse/drivers"
	"github.com/lotekrelay/icebath-server/v2/internal/server"
	computerusev1 "github.com/lotekrelay/icebath-server/v2/pkg/gen/icebath/plugins/computeruse/v1"
	"github.com/lotekrelay/icebath-server/v2/pkg/gen/icebath/plugins/computeruse/v1/computerusev1connect"
	"github.com/lotekrelay/icebath-server/v2/pkg/strs"
)

// Verbs is what ComputerUseService and /computer do, so the RPC and the slash command run the same code and answer with the same results.
type Verbs struct {
	catalog *drivers.Catalog
}

// NewVerbs returns the verbs for the drivers catalog finds for a profile.
func NewVerbs(catalog *drivers.Catalog) *Verbs {
	return &Verbs{catalog: catalog}
}

// NoPermission is the error Grant returns when the selected driver does not need the named permission.
type NoPermission struct{ Text string }

func (n *NoPermission) Error() string { return n.Text }

// Status reports the selected driver, or says why it cannot be found.
func (v *Verbs) Status(ctx context.Context, cfg *config.Config) (*computerusev1.DriverStatus, error) {
	d, err := v.catalog.Active(cfg)
	if err != nil {
		return &computerusev1.DriverStatus{Name: drivers.Selected(cfg), Platform: runtime.GOOS, Supported: true, Problem: err.Error()}, nil
	}
	return d.Status(ctx, cfg)
}

// Health runs the selected driver's health checks, limited to the checks include names when it names any and without those skip
// names. A driver an extension provides without checks is checked for whether it can run. ComputerUseService.Doctor, /computer health and
// /doctor all answer from this report.
func (v *Verbs) Health(ctx context.Context, cfg *config.Config, include, skip []string) (*computerusev1.DoctorResponse, error) {
	d, err := v.catalog.Active(cfg)
	switch {
	case err != nil:
		return &computerusev1.DoctorResponse{Driver: drivers.Selected(cfg), Verdict: computerusev1.Verdict_VERDICT_UNAVAILABLE,
			Problem: err.Error()}, nil
	case d.Doctor != nil:
		return d.Doctor(ctx, cfg, include, skip)
	}
	return reach(ctx, cfg, d, include, skip), nil
}

// reach is the health report for a driver an extension provides without checks: one check, called available, of whether the driver can
// run. A request that leaves the check out gets a report without checks or a verdict.
func reach(ctx context.Context, cfg *config.Config, d drivers.Driver, include, skip []string) *computerusev1.DoctorResponse {
	const name = "available"
	if len(include) > 0 && !slices.Contains(include, name) || slices.Contains(skip, name) {
		return &computerusev1.DoctorResponse{Driver: d.Name}
	}
	check := &computerusev1.Check{Name: name, Status: computerusev1.CheckStatus_CHECK_STATUS_PASS, Reported: "pass",
		Detail: fmt.Sprintf("The %s driver from the %s extension can run.", d.Title, d.From)}
	response := &computerusev1.DoctorResponse{Driver: d.Name, Verdict: computerusev1.Verdict_VERDICT_OK, Checks: []*computerusev1.Check{check}}
	if d.Available == nil || !d.Available(ctx, cfg) {
		response.Verdict = computerusev1.Verdict_VERDICT_FAILED
		check.Status, check.Reported = computerusev1.CheckStatus_CHECK_STATUS_FAIL, "fail"
		check.Detail = fmt.Sprintf("The %s driver from the %s extension cannot run right now.", d.Title, d.From)
		check.Fix = fmt.Sprintf("Check the %s extension with /extensions, or set %s to another driver.", d.From, cuconfig.Backend)
	}
	return response
}

// Permissions reports which of the system's permissions the selected driver needs and has, and does not ask for any.
func (v *Verbs) Permissions(ctx context.Context, cfg *config.Config) (*computerusev1.DriverPermissions, error) {
	d, err := v.catalog.Active(cfg)
	if err != nil {
		return &computerusev1.DriverPermissions{Driver: drivers.Selected(cfg), Problem: err.Error()}, nil
	}
	return d.Permissions(ctx, cfg)
}

// Grant asks the system for the permission named, or for each one the selected driver lacks when permission is empty, and reports the
// permissions the driver has once the request ends. A permission the driver has already is not asked for again.
func (v *Verbs) Grant(ctx context.Context, cfg *config.Config, permission string) (*computerusev1.DriverPermissions, error) {
	d, err := v.catalog.Active(cfg)
	if err != nil {
		return &computerusev1.DriverPermissions{Driver: drivers.Selected(cfg), Problem: err.Error()}, nil
	}
	p, err := d.Permissions(ctx, cfg)
	if err != nil {
		return nil, err
	}
	if permission = strings.ToLower(strings.TrimSpace(permission)); permission != "" {
		at := slices.IndexFunc(p.GetPermissions(), func(one *computerusev1.Permission) bool { return one.GetName() == permission })
		switch {
		case at < 0 && p.GetProblem() != "":
			return p, nil
		case at < 0 && len(p.GetPermissions()) == 0:
			return nil, &NoPermission{Text: d.Title + " does not need any permissions on the server's computer."}
		case at < 0:
			var names []string
			for _, one := range p.GetPermissions() {
				names = append(names, one.GetName())
			}
			return nil, &NoPermission{Text: fmt.Sprintf("%s has no permission named %q. Its permissions are %s.", d.Title, permission,
				strs.And(names))}
		case p.GetPermissions()[at].GetState() == computerusev1.PermissionState_PERMISSION_STATE_GRANTED:
			return p, nil
		case !p.GetPermissions()[at].GetGrantable():
			p.Problem = d.Title + " cannot ask for " + p.GetPermissions()[at].GetTitle() + "."
			return p, nil
		}
	}
	if d.Grant == nil {
		if len(p.GetPermissions()) > 0 && p.GetProblem() == "" {
			p.Problem = d.Title + " does not ask for permissions."
		}
		return p, nil
	}
	return d.Grant(ctx, cfg, permission)
}

// Drivers lists the drivers the profile can select, waiting for its extensions to start so their drivers are listed.
func (v *Verbs) Drivers(ctx context.Context, cfg *config.Config) *computerusev1.DriversResponse {
	listed := v.catalog.Settled(ctx, cfg)
	response := &computerusev1.DriversResponse{Selected: drivers.Selected(cfg)}
	if !slices.ContainsFunc(listed, func(d drivers.Driver) bool { return d.Name == response.Selected }) {
		if _, err := v.catalog.Active(cfg); err != nil {
			response.Problem = err.Error()
		}
	}
	for _, d := range listed {
		response.Drivers = append(response.Drivers, &computerusev1.DriverInfo{Name: d.Name, Title: d.Title, About: d.About,
			Available: d.Available(ctx, cfg), Builtin: d.Builtin(), Extension: d.Extension, Doctor: d.Doctor != nil})
	}
	return response
}

type service struct {
	config *config.Config
	verbs  *Verbs
	// Answers of the Grant requests that carried a request ID
	granted server.Receipts[*computerusev1.DriverPermissions]
}

// Register adds ComputerUseService to registry, answering each call with verbs for the profile it names.
func Register(registry *server.Registry, cfg *config.Config, verbs *Verbs) {
	registry.Register(&service{config: cfg, verbs: verbs})
}

// Mount serves ComputerUseService on services.
func (s *service) Mount(services *connect.Server) {
	computerusev1connect.RegisterComputerUseServiceHandler(services, s)
}

// Guards keeps Grant to the user's own word: letting the driver see and operate every app lowers a protection on the server's computer,
// so an agent process never calls it, and a program nothing shows to be the user's waits for /confirm.
func (s *service) Guards() map[string]string {
	return map[string]string{computerusev1connect.ComputerUseServiceGrantProcedure: server.CanLower}
}

// Status reports the selected driver for the profile the request names.
func (s *service) Status(ctx context.Context, request *computerusev1.StatusRequest) (*computerusev1.DriverStatus, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	return s.verbs.Status(ctx, cfg)
}

// Doctor runs the selected driver's health checks for the profile the request names.
func (s *service) Doctor(ctx context.Context, request *computerusev1.DoctorRequest) (*computerusev1.DoctorResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	return s.verbs.Health(ctx, cfg, request.GetInclude(), request.GetSkip())
}

// Permissions reports the permissions the selected driver needs, for the profile the request names.
func (s *service) Permissions(ctx context.Context, request *computerusev1.PermissionsRequest) (*computerusev1.DriverPermissions, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	return s.verbs.Permissions(ctx, cfg)
}

// Grant asks the system for a permission the selected driver lacks, for the profile the request names.
func (s *service) Grant(ctx context.Context, request *computerusev1.GrantRequest) (*computerusev1.DriverPermissions, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	id, permission := request.GetRequestId(), request.GetPermission()
	return s.granted.Once(ctx, cfg.Profile()+"\x00"+permission, id, func() (*computerusev1.DriverPermissions, error) {
		if id != "" {
			// The first request waits out the system's prompt when its caller goes away, so a repeat reads what the person granted.
			ctx = context.WithoutCancel(ctx)
		}
		answer, err := s.verbs.Grant(ctx, cfg, permission)
		if none, ok := errors.AsType[*NoPermission](err); ok {
			return nil, connect.NewError(connect.CodeInvalidArgument, none.Text)
		}
		return answer, err
	})
}

// Drivers lists the drivers the profile can select, waiting for its extensions to start so their drivers are listed.
func (s *service) Drivers(ctx context.Context, request *computerusev1.DriversRequest) (*computerusev1.DriversResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	return s.verbs.Drivers(ctx, cfg), nil
}
