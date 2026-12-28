package config

import (
	"net/netip"
	"slices"
	"strings"
	"sync"

	"github.com/spf13/cast"

	"github.com/lotekrelay/icebath-server/v2/internal/config"
	"github.com/lotekrelay/icebath-server/v2/internal/web"
)

const (
	Key = "proxy"
	// Enabled routes sandbox traffic through the proxy.
	Enabled = Key + ".enabled"
	// Enforce blocks Docker sandbox startup when the proxy is not ready.
	Enforce = Key + ".enforce_on_docker"
	// Source is where the injected keys come from: FromEnv or the name of a secret store.
	Source = Key + ".credential_source"
	// Fallback lets startup fall back to environment variables when a key is missing from the secret store.
	Fallback    = Key + ".allow_env_fallback"
	AutoInstall = Key + ".auto_install"
	TunnelPort  = Key + ".tunnel_port"
	ExtraHosts  = Key + ".extra_allowed_hosts"
	// DenyCIDRs lists network ranges the proxy blocks. An empty list allows all networks.
	DenyCIDRs = Key + ".upstream_deny_cidrs"
)

// DefaultDeny lists the local, private, and embedded IPv4-in-IPv6 network ranges the proxy blocks by default, built on first use.
var DefaultDeny = sync.OnceValue(func() []string {
	all := slices.Concat(
		web.Unroutable(),
		web.Embedded(netip.MustParsePrefix("::/96")),
		web.Embedded(netip.MustParsePrefix("::ffff:0:0/96")),
		web.Embedded(netip.MustParsePrefix("::ffff:0:0:0/96")),
		web.Embedded(netip.MustParsePrefix("64:ff9b::/96")),
		web.Embedded(netip.MustParsePrefix("64:ff9b:1::/96")),
		web.Embedded(netip.MustParsePrefix("2002::/16")),
	)
	out := make([]string, 0, len(all))
	for _, prefix := range all {
		out = append(out, prefix.String())
	}
	return out
})

// FromEnv is the credential source that reads the keys from the profile's environment. Every other source is the name of a secret store.
const FromEnv = "env"

// SourceOf returns the written credential source for cfg's profile, with variables read. A store the profile no longer has stays named, so
// that its keys are never taken from somewhere else without a word.
func SourceOf(cfg *config.Config) string {
	if source := strings.ToLower(strings.TrimSpace(cast.ToString(cfg.Expanded(cfg.Written(Source))))); source != "" {
		return source
	}
	return FromEnv
}

// Service is the key proxies' runner service, and Unit is the name for a profile's proxy among its units.
const (
	Service = "key-proxy"
	Unit    = "proxy"
)

// DefaultTunnelPort is the default proxy tunnel port (plain HTTP uses port+1, management uses port+2).
const DefaultTunnelPort = 9090
