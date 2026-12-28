package server

import (
	"context"
	"strconv"
	"strings"

	"github.com/lotekrelay/icebath-server/v2/internal/config"
	"github.com/lotekrelay/icebath-server/v2/internal/server"
	installv1 "github.com/lotekrelay/icebath-server/v2/pkg/gen/icebath/install/v1"
)

// lasting returns the context the work of a request runs under: ctx, or for a request that carries the request ID id, ctx without its
// cancellation, so the first request finishes what it started after its connection dropped and the request sent again reads its answer.
func lasting(ctx context.Context, id string) context.Context {
	if id == "" {
		return ctx
	}
	return context.WithoutCancel(ctx)
}

// asker names whose request a change to the background service is and what it acts on, for the request IDs of Remove and Restart: the
// settings folder and the window of the request.
func (s *service) asker(ctx context.Context) string {
	return s.daemon.Dir() + "\x00" + server.WindowID(ctx)
}

// minter names whose ticket request it is and what it asks for, for the request IDs of Ticket: the profile and the window of the request,
// the person and the process a ticket that authenticated the connection stands for, and the purpose and the profile the ticket is for.
func minter(ctx context.Context, cfg *config.Config, request *installv1.TicketRequest) string {
	grant, _ := server.Granted(ctx)
	return strings.Join([]string{cfg.Profile(), server.WindowID(ctx), grant.Subject, strconv.Itoa(grant.PID), request.GetPurpose(),
		request.GetProfile()}, "\x00")
}
