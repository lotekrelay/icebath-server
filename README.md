# icebath-server

<samp>The icebath server: a headless agentic harness and netrunner toolkit for a deep dive beyond the blackwall.</samp>

icebath is an agentic harness that runs as a server. It runs coding and research agents with tools, skills, memory and MCP servers on
the model providers you configure, connects them to chat apps, runs scheduled and webhook jobs, and keeps sessions, schedules and memory
on your own computer. It draws nothing itself: every capability is a typed Connect RPC, which your icebath client, a Go program or a
program in any other language calls.

This repository is the server, its protos and the Go package that runs or reaches it, with no client in it:

- **The standalone server** (`cmd/icebath`) takes no arguments and runs the icebath server.
- **The Go package** `github.com/lotekrelay/icebath-server/v2` runs the same server inside your own program, and gives your program a
  client for that server or for any other icebath server.

The icebath program, which is this server and its terminal client in one, is built and released in
[`lotekrelay/icebath`](https://github.com/lotekrelay/icebath) around the package. Install icebath from there. Its README also covers
running a server: the settings folder, profiles, the address and the password, services and uninstalling.

## Build the server

Go 1.27 or later: `go install -tags goolm github.com/lotekrelay/icebath-server/v2/cmd/icebath@latest`

In a checkout, `make build` builds `dist/icebath` and `make dev` builds and runs it. The Nix flake builds the same standalone server,
and its `nix` folder holds the NixOS and Home Manager modules that run a server as a service. The icebath repository's flake takes
those modules from here and runs the icebath program with them.

## Reach the server

### From the server's computer

A client on the server's computer does not need the password. It asks the settings folder's private control channel (a Unix socket,
or a named pipe on Windows) for single-use tickets, and sends a ticket in the `Icebath-Ticket` header, which proves it runs as your
account on that computer. `icebath.Local` in Go does this for you.

### From another computer

A client on another computer sends the server password with HTTP Basic authentication, as the user `icebath`, to the server's address.
`/server` shows the password and the address to a client on the server's computer or one that connected with the password, and
`/server link` gives the link a client on another computer connects with, such as `http://icebath:PASSWORD@192.168.1.20:7433`
(`ServerService.Link`). `/server connect <link>` saves a server for a profile, and a client that follows the rule of `icebath.Connect`
uses that server for the profile. When no client runs on the server's computer, start the server with `ICEBATH_SERVER_TOKEN` set to a
password you choose, and the first client connects with that password.

### From Go

The module root is the package `icebath`. This program runs a server inside its own process and calls it:

```go
package main

import (
	"context"
	"fmt"

	icebath "github.com/lotekrelay/icebath-server/v2"
	serverv1 "github.com/lotekrelay/icebath-server/v2/pkg/gen/icebath/server/v1"
	"github.com/lotekrelay/icebath-server/v2/pkg/gen/icebath/server/v1/serverv1connect"
)

func main() {
	ctx := context.Background()
	srv, err := icebath.Start(ctx, icebath.ServerOptions{Private: true})
	if err != nil {
		fmt.Println(err)
		return
	}
	defer srv.Stop()
	c, err := srv.Client(ctx, icebath.ClientOptions{Label: icebath.Label{Name: "notes", Kind: icebath.KindDesktop}, Answers: true})
	if err != nil {
		fmt.Println(err)
		return
	}
	defer c.Close()
	pong, err := serverv1connect.NewServerServiceClient(c.Conn()).Ping(ctx, &serverv1.PingRequest{})
	if err != nil {
		fmt.Println(err)
		return
	}
	fmt.Println(pong.GetPong())
}
```

Build it with `-tags goolm`, which the release builds use too. The package gives four ways in:

- `icebath.Start` runs an embedded server inside your program, and `Server.Client` returns a client for it with full local standing.
  A `Private` server opens neither a port nor a control channel, so only your program reaches it.
- `icebath.Local` attaches to the server that serves a settings folder on this computer, through its control channel.
- `icebath.Remote` dials a server on any computer at its address, with its password in the link.
- `icebath.Connect` uses the server the profile saved while it answers. Otherwise it uses the settings folder's server on this
  computer, or failing that an embedded server it starts, and moves between them while your program keeps one connection.

`icebath.Main` is the standalone server, and `cmd/icebath` in this repository calls it and nothing else. A program in another module
is icebath too when its main package is that module's `cmd/icebath` folder: the icebath program in `lotekrelay/icebath` calls
`icebath.Connect` when it is started in a terminal and `icebath.Main` when it is not, and the server installs, updates and checks it
like its own. The package comment in `icebath.go` and `go doc github.com/lotekrelay/icebath-server/v2` cover events, waits, the window
a client is, and what an embedded server leaves alone.

### From any other language

Every service is defined in the protos under [`proto/icebath`](proto/icebath). Generate a Connect client from them, or post JSON to the
route `/icebath.<feature>.v1.<Service>/<Method>` at the server's address:

```sh
curl -u icebath:PASSWORD -H 'Content-Type: application/json' -d '{}' http://127.0.0.1:7433/icebath.server.v1.ServerService/Ping
```

A client sends its profile in `Icebath-Profile`, its window in `Icebath-Window` and its language in `Icebath-Language`, and declares
itself through `ServerService.Declare`. [`docs/FRONTEND_CONTRACT.md`](docs/FRONTEND_CONTRACT.md) writes down every header, the control
channel and its tickets, the hello and declaration, how a client answers approvals and questions, its own doctor checks and status
sections, and the device bridge.

### HTTP API and MCP

The same address serves an HTTP API for tools that speak OpenAI's protocols (`/v1/chat/completions`, `/v1/responses`, `/v1/models`),
sessions under `/api/sessions`, and runs under `/v1/runs`. `/v1/capabilities` lists every route. A route under `/p/<profile>/` works in
that profile. These routes take the profile's API key as a bearer token in the `Authorization` header. The server generates the key into
the profile's `.env` file as `API_SERVER_KEY`, and `/mcp serve` shows it.

Other agents reach icebath's tools as an MCP server at `/v1/mcp` on the same address, with the same key. `/mcp serve on` turns the
endpoint on for a profile, and `/mcp serve` shows its address and key. A Go program that an MCP host starts and talks to over standard
input and output relays that host to the server with `Client.ServeMCP`.

## License

MIT. `THIRD_PARTY_NOTICES` lists the third-party code in the server with its licenses.
