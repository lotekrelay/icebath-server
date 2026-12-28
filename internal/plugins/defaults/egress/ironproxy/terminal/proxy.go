package terminal

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog/log"
	"go.yaml.in/yaml/v3"

	"github.com/lotekrelay/icebath-server/v2/internal/config"
	"github.com/lotekrelay/icebath-server/v2/internal/logs"
	"github.com/lotekrelay/icebath-server/v2/internal/packages"
	ironconfig "github.com/lotekrelay/icebath-server/v2/internal/plugins/defaults/egress/ironproxy/config"
	ironpackages "github.com/lotekrelay/icebath-server/v2/internal/plugins/defaults/egress/ironproxy/packages"
	"github.com/lotekrelay/icebath-server/v2/internal/secrets"
	"github.com/lotekrelay/icebath-server/v2/internal/terminal"
	"github.com/lotekrelay/icebath-server/v2/pkg/fsx"
	"github.com/lotekrelay/icebath-server/v2/pkg/httpx"
	"github.com/lotekrelay/icebath-server/v2/pkg/proc"
	"github.com/lotekrelay/icebath-server/v2/pkg/strs"
)

const (
	// runTimeout caps short iron-proxy runs, such as asking the program for its version.
	runTimeout = 30 * time.Second
	// startupGrace is how long Start waits for the daemon to accept connections.
	startupGrace = 5 * time.Second
	// ManagementKeyEnv passes the management API key to the daemon.
	ManagementKeyEnv = "ICEBATH_IRON_PROXY_MGMT_KEY"
	// managementOffset places the management API port above the tunnel port.
	managementOffset = 2
	// reloadTimeout caps reload requests to the management API.
	reloadTimeout = 15 * time.Second
	// NonceEnv stamps each daemon started by this process to prevent PID reuse collisions.
	NonceEnv = "ICEBATH_IRON_PROXY_NONCE"
	// nonceRead caps bytes read from the nonce file.
	nonceRead = 256
)

// DefaultHosts lists default inference hosts allowed for sandboxes.
var DefaultHosts = []string{"openrouter.ai", "*.openrouter.ai", "api.openai.com", "api.anthropic.com", "generativelanguage.googleapis.com",
	"api.x.ai", "api.mistral.ai", "api.groq.com", "api.together.xyz", "api.deepseek.com"}

// provider defines an API key mapping swapped by the proxy.
type provider struct {
	env     string
	hosts   []string
	headers []string
	aliases []string
}

// bearers lists providers using Bearer authorization headers.
var bearers = []provider{
	{env: "OPENROUTER_API_KEY", hosts: []string{"openrouter.ai", "*.openrouter.ai"}}, {env: "OPENAI_API_KEY", hosts: []string{"api.openai.com"}},
	{env: "GROQ_API_KEY", hosts: []string{"api.groq.com"}}, {env: "TOGETHER_API_KEY", hosts: []string{"api.together.xyz"}},
	{env: "DEEPSEEK_API_KEY", hosts: []string{"api.deepseek.com"}}, {env: "MISTRAL_API_KEY", hosts: []string{"api.mistral.ai"}},
	{env: "XAI_API_KEY", hosts: []string{"api.x.ai"}},
}

// headered lists providers using custom API key headers.
var headered = []provider{
	{env: "ANTHROPIC_API_KEY", hosts: []string{"api.anthropic.com"}, headers: []string{"x-api-key", "Authorization"}},
	{env: "AZURE_OPENAI_API_KEY", hosts: []string{"*.openai.azure.com", "*.cognitiveservices.azure.com", "*.services.ai.azure.com"},
		headers: []string{"api-key", "Authorization"}},
	{env: "GEMINI_API_KEY", hosts: []string{"generativelanguage.googleapis.com"}, headers: []string{"x-goog-api-key"}, aliases: []string{"GOOGLE_API_KEY"}},
}

// Uncoverable lists credentials that cannot be replaced by header swapping.
var Uncoverable = []string{"AWS_ACCESS_KEY_ID", "AWS_SECRET_ACCESS_KEY", "GOOGLE_APPLICATION_CREDENTIALS"}

// recursion lists proxy environment variables stripped from the daemon environment.
var recursion = []string{"HTTPS_PROXY", "https_proxy", "HTTP_PROXY", "http_proxy", "ALL_PROXY", "all_proxy", "NO_PROXY", "no_proxy"}

// ProviderKeyNames returns sorted environment variable names for all supported bearer and headered providers.
func ProviderKeyNames() []string {
	names := make([]string, 0, len(bearers)+len(headered))
	for _, p := range bearers {
		names = append(names, p.env)
	}
	for _, p := range headered {
		names = append(names, p.env)
	}
	slices.Sort(names)
	return names
}

// Status reports the proxy state for a profile.
type Status struct {
	Binary, Version string
	// Config and Authority are paths to proxy.yaml and ca.crt, or empty until generated.
	Config, Authority string
	PID               int
	Listening         bool
	Port              int
}

// Configured reports whether proxy.yaml and the CA certificate exist on disk.
func (s Status) Configured() bool {
	return s.Config != "" && fsx.IsFile(s.Config) && s.Authority != "" && fsx.IsFile(s.Authority)
}

// Mapping describes a provider API key swapped for a stand-in proxy token.
type Mapping struct {
	Token   string   `json:"proxy_token"`
	Env     string   `json:"env_name"`
	Hosts   []string `json:"upstream_hosts"`
	Headers []string `json:"match_headers"`
	Aliases []string `json:"alias_env_names"`
}

// Egress manages the iron-proxy daemon, certificates, tokens, and configuration for each profile.
type Egress struct {
	// terminal provides the child environment used to locate Docker or Podman.
	terminal *terminal.Terminal
	packages *packages.Registry
	secrets  *secrets.Registry
	mu       sync.Mutex
	nonces   map[string]string
	// started holds the proxies this process started, by pidfile.
	started map[string]child
	// versions, listens, and mapped cache parsed file outputs keyed by path and fsx.Settled version.
	versions map[string]stamped[string]
	listens  map[string]stamped[map[string]map[string]string]
	mapped   map[string]stamped[[]Mapping]
	// listeners hear that a profile's proxy started or ended, listened numbers them, and heard guards both.
	heard     sync.Mutex
	listeners map[int]func()
	listened  int
}

// Listen calls fn each time a profile's proxy may have started or ended, until the function it returns is called. fn runs on the path that
// noticed, so it returns at once.
func (e *Egress) Listen(fn func()) (stop func()) {
	e.heard.Lock()
	defer e.heard.Unlock()
	if e.listeners == nil {
		e.listeners = map[int]func(){}
	}
	e.listened++
	id := e.listened
	e.listeners[id] = fn
	return func() {
		e.heard.Lock()
		defer e.heard.Unlock()
		delete(e.listeners, id)
	}
}

// Moved tells the listeners that a profile's proxy may have started or ended.
func (e *Egress) Moved() {
	e.heard.Lock()
	listeners := make([]func(), 0, len(e.listeners))
	for _, fn := range e.listeners {
		listeners = append(listeners, fn)
	}
	e.heard.Unlock()
	for _, fn := range listeners {
		fn()
	}
}

// stamped caches a parsed value alongside its fsx.Settled file version.
type stamped[T any] struct {
	version string
	held    T
}

// of reports whether the cached entry still matches a settled file version.
func (k stamped[T]) of(version string, settled bool) bool {
	return settled && version != "" && k.version == version
}

func newEgress(host *terminal.Terminal, pk *packages.Registry, sources *secrets.Registry) *Egress {
	return &Egress{terminal: host, packages: pk, secrets: sources, nonces: map[string]string{}, versions: map[string]stamped[string]{},
		listens: map[string]stamped[map[string]map[string]string]{}, mapped: map[string]stamped[[]Mapping]{}}
}

// dir returns the profile proxy directory, creating it with mode 0700 when make is true.
func (e *Egress) dir(cfg *config.Config, make bool) (string, error) {
	dir := filepath.Join(cfg.ProfileDir(cfg.Profile()), "proxy")
	if !make {
		return dir, nil
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	_ = os.Chmod(dir, 0o700)
	return dir, nil
}

// Dir returns the profile proxy directory.
func (e *Egress) Dir(cfg *config.Config) string {
	dir, _ := e.dir(cfg, false)
	return dir
}

// LogFile is the proxy log filename in the proxy directory.
const LogFile = "iron-proxy.log"

// AuditFile is the request audit log filename in the proxy directory.
const AuditFile = "audit.log"

// Find locates iron-proxy on PATH or in the package store, installing it if install is true.
func (e *Egress) Find(ctx context.Context, cfg *config.Config, install bool) string {
	return e.packages.Host().Program(ctx, cfg, ironpackages.IronProxy, "iron-proxy", install)
}

// Install installs iron-proxy, clears its cached version, and returns the binary path.
func (e *Egress) Install(ctx context.Context, cfg *config.Config) (string, error) {
	binary, err := e.packages.Host().Provide(ctx, cfg, ironpackages.IronProxy)
	if err != nil {
		return "", err
	}
	e.mu.Lock()
	delete(e.versions, binary)
	e.mu.Unlock()
	return binary, nil
}

// Version returns the cached or freshly queried iron-proxy version string.
func (e *Egress) Version(ctx context.Context, binary string) string {
	version, settled := fsx.Settled(binary)
	e.mu.Lock()
	known, ok := e.versions[binary]
	e.mu.Unlock()
	if ok && known.of(version, settled) {
		return known.held
	}
	out, err := secrets.Run(ctx, []string{binary, "--version"}, nil, runTimeout, "iron-proxy", "iron-proxy --version timed out", nil)
	if err != nil {
		return ""
	}
	text := strings.TrimSpace(out.Stdout)
	if text == "" {
		text = strings.TrimSpace(out.Stderr)
	}
	if text != "" && settled && version != "" {
		e.mu.Lock()
		e.versions[binary] = stamped[string]{version: version, held: text}
		e.mu.Unlock()
	}
	return text
}

// quick runs a short command with timeout and returns its output.
func quick(ctx context.Context, timeout time.Duration, argv ...string) (secrets.Output, error) {
	return secrets.Run(ctx, argv, nil, timeout, argv[0], strings.Join(argv, " ")+" timed out", nil)
}

func failed(out secrets.Output, err error) string {
	if err != nil {
		return err.Error()
	}
	if text := strings.TrimSpace(out.Stderr); text != "" {
		return text
	}
	return fmt.Sprintf("exit status %d", out.Code)
}

// Authority returns the CA certificate and key paths, generating a 10-year self-signed pair via openssl if missing or forced.
func (e *Egress) Authority(ctx context.Context, cfg *config.Config, force bool) (string, string, error) {
	dir, err := e.dir(cfg, true)
	if err != nil {
		return "", "", err
	}
	crt, key := filepath.Join(dir, "ca.crt"), filepath.Join(dir, "ca.key")
	if fsx.IsFile(crt) && fsx.IsFile(key) && !force {
		return crt, key, nil
	}
	if _, err := exec.LookPath("openssl"); err != nil {
		return "", "", errors.New("openssl is not on PATH and is required to generate the CA certificate. Install OpenSSL (for example, `apt install openssl` or `brew install openssl`).")
	}
	scratch, err := os.MkdirTemp("", "icebath-proxy-ca-")
	if err != nil {
		return "", "", err
	}
	defer os.RemoveAll(scratch)
	tmpKey, tmpCrt := filepath.Join(scratch, "ca.key"), filepath.Join(scratch, "ca.crt")
	if out, err := quick(ctx, time.Minute, "openssl", "genrsa", "-out", tmpKey, "4096"); err != nil || out.Code != 0 {
		return "", "", fmt.Errorf("`openssl genrsa` failed: %s", failed(out, err))
	}
	if out, err := quick(ctx, time.Minute, "openssl", "req", "-x509", "-new", "-nodes", "-key", tmpKey, "-sha256", "-days", "3650", "-subj",
		"/CN=icebath iron-proxy CA", "-addext", "basicConstraints=critical,CA:TRUE", "-addext", "keyUsage=critical,keyCertSign", "-out", tmpCrt); err != nil || out.Code != 0 {
		return "", "", fmt.Errorf("`openssl req` failed: %s", failed(out, err))
	}
	keyBytes, err := os.ReadFile(tmpKey)
	if err != nil {
		return "", "", err
	}
	if err := fsx.Write(key, keyBytes, 0o600); err != nil {
		return "", "", err
	}
	crtBytes, err := os.ReadFile(tmpCrt)
	if err != nil {
		return "", "", err
	}
	if err := fsx.Write(crt, crtBytes, 0o644); err != nil {
		return "", "", err
	}
	log.Info().Msg("Generated iron-proxy CA at " + crt)
	return crt, key, nil
}

// Mint generates a random token with a recognizable prefix and 128 random hex bits.
func Mint(prefix string) string {
	return prefix + "-" + strs.Random(16)
}

// textOf reads path, stripping any BOM and whitespace, or returns an empty string on error.
func textOf(path string) string {
	data, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(strings.TrimPrefix(string(data), "\xef\xbb\xbf"))
}

func (e *Egress) managementPath(cfg *config.Config) string {
	return filepath.Join(e.Dir(cfg), "management.token")
}

// Management returns the daemon management API bearer token, creating it if missing or forced.
func (e *Egress) Management(cfg *config.Config, force bool) (string, error) {
	if _, err := e.dir(cfg, true); err != nil {
		return "", err
	}
	path := e.managementPath(cfg)
	if !force {
		if existing := textOf(path); existing != "" {
			return existing, nil
		}
	}
	token := Mint("icebath-mgmt")
	return token, fsx.Write(path, []byte(token), 0o600)
}

// listen splits a host:port address, defaulting an empty host to 127.0.0.1.
func listen(address string) (string, int, bool) {
	at := strings.LastIndex(address, ":")
	if at < 0 {
		return "", 0, false
	}
	port, err := strconv.Atoi(address[at+1:])
	if err != nil {
		return "", 0, false
	}
	host := address[:at]
	if host == "" {
		host = "127.0.0.1"
	}
	return host, port, true
}

func (e *Egress) configPath(cfg *config.Config) string {
	return filepath.Join(e.Dir(cfg), "proxy.yaml")
}

// configListen returns the first configured host and port from a proxy.yaml section.
func (e *Egress) configListen(path, section string, keys ...string) (string, int, bool) {
	block := e.sections(path)[section]
	for _, key := range keys {
		if value := block[key]; value != "" {
			return listen(value)
		}
	}
	return "", 0, false
}

// sections returns parsed string key/value pairs per proxy.yaml section, cached by settled file version.
func (e *Egress) sections(path string) map[string]map[string]string {
	version, settled := fsx.Settled(path)
	if version == "" {
		e.mu.Lock()
		delete(e.listens, path)
		e.mu.Unlock()
		return nil
	}
	e.mu.Lock()
	known, ok := e.listens[path]
	e.mu.Unlock()
	if ok && known.of(version, settled) {
		return known.held
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	var doc map[string]any
	if yaml.Unmarshal(data, &doc) != nil {
		return nil
	}
	sections := map[string]map[string]string{}
	for name, value := range doc {
		block, _ := value.(map[string]any)
		texts := map[string]string{}
		for key, setting := range block {
			if text, ok := setting.(string); ok {
				texts[key] = text
			}
		}
		sections[name] = texts
	}
	e.mu.Lock()
	if settled {
		e.listens[path] = stamped[map[string]map[string]string]{version: version, held: sections}
	} else {
		delete(e.listens, path)
	}
	e.mu.Unlock()
	return sections
}

// target returns the sandbox listener host and port from proxy.yaml, defaulting to 127.0.0.1:9090.
func (e *Egress) target(cfg *config.Config) (string, int) {
	if host, port, ok := e.configListen(e.configPath(cfg), "proxy", "tunnel_listen", "http_listen"); ok {
		return host, port
	}
	return "127.0.0.1", 9090
}

// reloadErrors returns the user-facing message for a management API error status code, or false for a status without one.
func reloadErrors(status int) (string, bool) {
	switch status {
	case 422:
		return "iron-proxy rejected the new rules and kept the current rules active: {body}", true
	case 401:
		return "iron-proxy rejected the management key because it started with a different key. Run /egress restart.", true
	}
	return "", false
}

// Reload asks the running daemon via its management API to reload proxy.yaml rules.
func (e *Egress) Reload(ctx context.Context, cfg *config.Config) error {
	if pid := e.pid(cfg); pid == 0 || !e.alive(cfg, pid) {
		return errors.New("Key proxy is not running, so there is nothing to reload. Run /egress start.")
	}
	host, port, ok := e.configListen(e.configPath(cfg), "management", "listen")
	if !ok {
		return errors.New("proxy.yaml has no management address, so the proxy cannot reload its rules. Run /egress setup, then /egress restart.")
	}
	token := textOf(e.managementPath(cfg))
	if token == "" {
		return errors.New("Management key is missing. Run /egress setup, then /egress restart.")
	}
	return reload(ctx, host, port, token)
}

// reload sends a direct POST /v1/reload request with redirects disabled so the management key is never leaked.
func reload(ctx context.Context, host string, port int, token string) error {
	ctx, cancel := context.WithTimeout(ctx, reloadTimeout)
	defer cancel()
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, fmt.Sprintf("http://%s/v1/reload", net.JoinHostPort(host, strconv.Itoa(port))), nil)
	if err != nil {
		return err
	}
	request.Header.Set("Authorization", "Bearer "+token)
	client := &http.Client{Transport: &http.Transport{Proxy: nil, DialContext: httpx.Dial},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	defer client.CloseIdleConnections()
	response, err := client.Do(request)
	if err != nil {
		return fmt.Errorf("Key proxy did not respond at %s (%v). Run /egress restart, then reload again.", net.JoinHostPort(host, strconv.Itoa(port)), err)
	}
	defer response.Body.Close()
	if response.StatusCode == http.StatusOK {
		return nil
	}
	body, _ := io.ReadAll(io.LimitReader(response.Body, 500))
	if response.StatusCode >= 400 {
		message, ok := reloadErrors(response.StatusCode)
		if !ok {
			message = "iron-proxy reload failed with status {code}: {body}"
		}
		return errors.New(strings.NewReplacer("{code}", strconv.Itoa(response.StatusCode), "{body}", string(body)).Replace(message))
	}
	return fmt.Errorf("iron-proxy returned unexpected status %d on reload", response.StatusCode)
}

// defaultListen returns the daemon listen address for port. On Linux it is the internal icebath-egress gateway when Required is on, and
// otherwise the default bridge gateway of the container engine, which host.docker.internal and host.containers.internal name there. It
// is loopback on macOS and Windows, under Docker Desktop, and when the egress gateway is not an address of this computer, as with a
// rootless or remote engine, since sandboxes then reach the proxy through the forwarder container.
func (e *Egress) defaultListen(ctx context.Context, port int, plan Plan) string {
	var gateway, bridge string
	relayed := runtime.GOOS != "linux"
	if runtime.GOOS == "linux" {
		docker := plan.Docker
		if docker == "" {
			if found, err := exec.LookPath("docker"); err == nil {
				docker = found
			} else if found, err := exec.LookPath("podman"); err == nil {
				docker = found
			}
		}
		if docker != "" {
			relayed, gateway, bridge = listenFacts(ctx, engineRun(docker, plan.DockerEnv), docker, plan.Enforce)
		}
	}
	host := listenHost(runtime.GOOS, plan.Enforce, relayed, gateway, bridge)
	if runtime.GOOS == "linux" && !relayed && host == "127.0.0.1" {
		log.Warn().Msg("No Docker egress network or default bridge gateway found, so iron-proxy is listening on loopback only. Docker sandboxes cannot reach the proxy until restarted with Docker running.")
	}
	return fmt.Sprintf("%s:%d", host, port)
}

// Plan specifies inputs for generating proxy.yaml.
type Plan struct {
	Mappings  []Mapping
	CA, Key   string
	Port      int
	Hosts     []string
	DenyCIDRs []string
	// DenySet reports whether DenyCIDRs was explicitly configured. An empty slice allows all networks.
	DenySet bool
	// Docker is the Docker or Podman executable path used to inspect or create the internal egress network on Linux.
	Docker string
	// DockerEnv is the child environment for invoking Docker.
	DockerEnv map[string]string
	// Enforce reports whether proxy-only network isolation is active (Required on).
	Enforce bool
}

// Build constructs the proxy.yaml configuration map from plan.
func (e *Egress) Build(ctx context.Context, plan Plan) map[string]any {
	port := cmpPort(plan.Port)
	hosts := slices.Clone(DefaultHosts)
	if plan.Hosts != nil {
		hosts = slices.Clone(plan.Hosts)
	}
	for _, m := range plan.Mappings {
		hosts = append(hosts, m.Hosts...)
	}
	hosts = strs.Unique(hosts)
	deny := slices.Clone(ironconfig.DefaultDeny())
	if plan.DenySet {
		deny = append([]string{}, plan.DenyCIDRs...)
	}
	var rules []any
	for _, m := range plan.Mappings {
		headers := m.Headers
		if len(headers) == 0 {
			headers = []string{"Authorization"}
		}
		var on []any
		for _, h := range m.Hosts {
			on = append(on, map[string]any{"host": h})
		}
		rules = append(rules, map[string]any{
			"source":  map[string]any{"type": "env", "var": m.Env},
			"replace": map[string]any{"proxy_value": m.Token, "match_headers": headers, "match_query": true, "match_body": false, "require": true},
			"rules":   on,
		})
	}
	primary := e.defaultListen(ctx, port, plan)
	bind := primary[:strings.LastIndex(primary, ":")]
	return map[string]any{
		"dns": map[string]any{"listen": "127.0.0.1:0", "proxy_ip": "127.0.0.1"},
		"proxy": map[string]any{
			"tunnel_listen": primary, "http_listen": fmt.Sprintf("%s:%d", bind, port+1), "https_listen": "127.0.0.1:0",
			"max_request_body_bytes": 16 * 1024 * 1024, "max_response_body_bytes": 0, "upstream_response_header_timeout": "120s", "upstream_deny_cidrs": deny,
		},
		"metrics":    map[string]any{"listen": "127.0.0.1:0"},
		"management": map[string]any{"listen": fmt.Sprintf("127.0.0.1:%d", port+managementOffset), "api_key_env": ManagementKeyEnv},
		"tls":        map[string]any{"ca_cert": plan.CA, "ca_key": plan.Key, "cert_cache_size": 1000, "leaf_cert_expiry_hours": 168},
		"transforms": []any{
			map[string]any{"name": "allowlist", "config": map[string]any{"domains": hosts}},
			map[string]any{"name": "secrets", "config": map[string]any{"secrets": rules}},
		},
		"log": map[string]any{"level": "info"},
	}
}

// cmpPort returns port, or 9090 if port is zero.
func cmpPort(port int) int {
	if port == 0 {
		return 9090
	}
	return port
}

// Audit ensures the audit log exists with mode 0600.
func Audit(path string) error {
	f, err := appendPrivate(path)
	if err != nil {
		return fmt.Errorf("failed to create private audit log %s: %v (move the file or fix permissions and try again)", path, err)
	}
	return f.Close()
}

// WriteConfig writes proxy.yaml with mode 0600 and invalidates the section cache.
func (e *Egress) WriteConfig(cfg *config.Config, doc map[string]any) (string, error) {
	data, err := yaml.Marshal(doc)
	if err != nil {
		return "", err
	}
	if _, err := e.dir(cfg, true); err != nil {
		return "", err
	}
	path := e.configPath(cfg)
	e.mu.Lock()
	delete(e.listens, path)
	e.mu.Unlock()
	return path, fsx.Write(path, data, 0o600)
}

func (e *Egress) mappingsPath(cfg *config.Config) string {
	return filepath.Join(e.Dir(cfg), "mappings.json")
}

// WriteMappings saves stand-in token mappings to mappings.json and invalidates the cache.
func (e *Egress) WriteMappings(cfg *config.Config, mappings []Mapping) (string, error) {
	for i := range mappings {
		for _, list := range []*[]string{&mappings[i].Hosts, &mappings[i].Headers, &mappings[i].Aliases} {
			if *list == nil {
				*list = []string{}
			}
		}
	}
	if mappings == nil {
		mappings = []Mapping{}
	}
	data, err := json.MarshalIndent(map[string]any{"version": 1, "tokens": mappings}, "", "  ")
	if err != nil {
		return "", err
	}
	if _, err := e.dir(cfg, true); err != nil {
		return "", err
	}
	path := e.mappingsPath(cfg)
	e.mu.Lock()
	delete(e.mapped, path)
	e.mu.Unlock()
	return path, fsx.Write(path, data, 0o600)
}

// Mappings reads stand-in token mappings from mappings.json, caching settled file versions.
func (e *Egress) Mappings(cfg *config.Config) []Mapping {
	path := e.mappingsPath(cfg)
	version, settled := fsx.Settled(path)
	if version != "" {
		e.mu.Lock()
		known, ok := e.mapped[path]
		e.mu.Unlock()
		if ok && known.of(version, settled) {
			return cloned(known.held)
		}
	} else {
		e.mu.Lock()
		delete(e.mapped, path)
		e.mu.Unlock()
	}
	data, err := os.ReadFile(path)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			log.Warn().Msgf("Failed to read iron-proxy mappings.json: %v", err)
		}
		return nil
	}
	var doc struct {
		Tokens []json.RawMessage `json:"tokens"`
	}
	if err := json.Unmarshal(bytes.TrimPrefix(data, []byte("\xef\xbb\xbf")), &doc); err != nil {
		log.Warn().Msgf("Failed to read iron-proxy mappings.json: %v", err)
		return nil
	}
	var out []Mapping
	for _, raw := range doc.Tokens {
		var m Mapping
		if json.Unmarshal(raw, &m) != nil || m.Token == "" || m.Env == "" {
			continue
		}
		if len(m.Headers) == 0 {
			m.Headers = []string{"Authorization"}
		}
		out = append(out, m)
	}
	e.mu.Lock()
	if settled && version != "" {
		e.mapped[path] = stamped[[]Mapping]{version: version, held: cloned(out)}
	} else {
		delete(e.mapped, path)
	}
	e.mu.Unlock()
	return out
}

// cloned returns a deep copy of mappings.
func cloned(mappings []Mapping) []Mapping {
	if mappings == nil {
		return nil
	}
	out := make([]Mapping, len(mappings))
	for i, m := range mappings {
		m.Hosts, m.Headers, m.Aliases = slices.Clone(m.Hosts), slices.Clone(m.Headers), slices.Clone(m.Aliases)
		out[i] = m
	}
	return out
}

// present builds a set from names, or from non-empty profile environment variables when names is nil.
func present(cfg *config.Config, names []string) map[string]bool {
	out := map[string]bool{}
	if names != nil {
		for _, name := range names {
			out[name] = true
		}
		return out
	}
	for name, value := range cfg.Environ() {
		if value != "" {
			out[name] = true
		}
	}
	return out
}

// Discover mints fresh tokens for every known provider with a configured key or alias.
func Discover(cfg *config.Config, names []string) []Mapping {
	set := present(cfg, names)
	var out []Mapping
	for _, p := range append(slices.Clone(bearers), headered...) {
		if !set[p.env] && !slices.ContainsFunc(p.aliases, func(a string) bool { return set[a] }) {
			continue
		}
		headers := p.headers
		if headers == nil {
			headers = []string{"Authorization"}
		}
		out = append(out, Mapping{Token: Mint(strings.ReplaceAll(strings.ToLower(p.env), "_api_key", "")), Env: p.env, Hosts: slices.Clone(p.hosts),
			Headers: slices.Clone(headers), Aliases: slices.Clone(p.aliases)})
	}
	return out
}

// Uncovered returns configured credential variables in Uncoverable.
func Uncovered(cfg *config.Config, names []string) []string {
	set := present(cfg, names)
	var out []string
	for _, name := range Uncoverable {
		if set[name] {
			out = append(out, name)
		}
	}
	return out
}

// Merge preserves existing tokens for discovered mappings unless rotate is true.
func Merge(existing, discovered []Mapping, rotate bool) []Mapping {
	kept := map[string]Mapping{}
	if !rotate {
		for _, m := range existing {
			kept[m.Env] = m
		}
	}
	out := make([]Mapping, 0, len(discovered))
	for _, d := range discovered {
		if prev, ok := kept[d.Env]; ok {
			d.Token = prev.Token
		}
		out = append(out, d)
	}
	return out
}

// Backup copies mappings.json to a timestamped backup before token rotation, returning "" if missing.
func (e *Egress) Backup(cfg *config.Config) (string, error) {
	source := e.mappingsPath(cfg)
	if !fsx.IsFile(source) {
		return "", nil
	}
	backup := source + ".rotated-" + time.Now().Format("20060102T150405")
	return backup, fsx.Copy(source, backup)
}

func (e *Egress) pidPath(cfg *config.Config) string {
	return filepath.Join(e.Dir(cfg), "iron-proxy.pid")
}

func (e *Egress) noncePath(cfg *config.Config) string {
	return filepath.Join(e.Dir(cfg), "iron-proxy.nonce")
}

// pid reads the daemon PID from the pidfile, returning 0 if missing or invalid.
func (e *Egress) pid(cfg *config.Config) int {
	pid, err := strconv.Atoi(textOf(e.pidPath(cfg)))
	if err != nil || pid <= 0 {
		return 0
	}
	return pid
}

// persistedNonce reads the daemon nonce file if present and owned by the current user.
func (e *Egress) persistedNonce(cfg *config.Config) string {
	f, err := openNoFollow(e.noncePath(cfg), os.O_RDONLY, 0)
	if err != nil {
		return ""
	}
	defer f.Close()
	if _, ours, err := owner(f); err != nil || !ours {
		return ""
	}
	buf := make([]byte, nonceRead)
	n, _ := f.Read(buf)
	return strings.TrimSpace(strings.ToValidUTF8(string(buf[:n]), ""))
}

// hasEnvEntry reports whether raw (a NUL-delimited /proc/<pid>/environ payload) contains exact key=value entry want.
func hasEnvEntry(raw []byte, want string) bool {
	for entry := range bytes.SplitSeq(raw, []byte{0}) {
		if string(entry) == want {
			return true
		}
	}
	return false
}

// alive reports whether pid is a running iron-proxy process using nonce verification or process inspection.
func (e *Egress) alive(cfg *config.Config, pid int) bool {
	if pid <= 0 || !exists(pid) {
		return false
	}
	e.mu.Lock()
	candidates := []string{e.nonces[e.Dir(cfg)]}
	e.mu.Unlock()
	candidates = append(candidates, e.persistedNonce(cfg))
	hasNonce := slices.ContainsFunc(candidates, func(s string) bool { return s != "" })
	if env, err := os.ReadFile(fmt.Sprintf("/proc/%d/environ", pid)); err == nil {
		for _, nonce := range candidates {
			if nonce != "" && hasEnvEntry(env, NonceEnv+"="+nonce) {
				return true
			}
		}
		if hasNonce && len(env) > 0 {
			return false
		}
	} else if errors.Is(err, os.ErrPermission) {
		return false
	}
	if fsx.IsFile("/proc/self/cmdline") {
		cmdline, err := os.ReadFile(fmt.Sprintf("/proc/%d/cmdline", pid))
		if err != nil {
			return false
		}
		argv0, _, _ := bytes.Cut(cmdline, []byte{0})
		return strings.HasPrefix(filepath.Base(string(argv0)), "iron-proxy")
	}
	if runtime.GOOS == "windows" {
		if out, err := quick(context.Background(), 2*time.Second, "tasklist", "/FI", fmt.Sprintf("PID eq %d", pid), "/FO", "CSV", "/NH"); err == nil && out.Code == 0 {
			return strings.Contains(strings.ToLower(out.Stdout), "iron-proxy")
		}
		return false
	}
	if out, err := quick(context.Background(), 2*time.Second, "ps", "-p", strconv.Itoa(pid), "-o", "comm="); err == nil && out.Code == 0 {
		return strings.HasPrefix(filepath.Base(strings.TrimSpace(out.Stdout)), "iron-proxy")
	}
	return false
}

// listening reports whether host:port accepts TCP connections.
func listening(host string, port int) bool {
	conn, err := httpx.Dialing(&net.Dialer{Timeout: 500 * time.Millisecond})(context.Background(), "tcp", net.JoinHostPort(host, strconv.Itoa(port)))
	if err != nil {
		return false
	}
	conn.Close()
	return true
}

// Status returns the current proxy status for cfg without modifying state.
func (e *Egress) Status(ctx context.Context, cfg *config.Config) Status {
	host, port := e.target(cfg)
	status := Status{Port: port}
	if status.Binary = e.Find(ctx, cfg, false); status.Binary != "" {
		status.Version = e.Version(ctx, status.Binary)
	}
	if path := e.configPath(cfg); fsx.IsFile(path) {
		status.Config = path
	}
	if path := filepath.Join(e.Dir(cfg), "ca.crt"); fsx.IsFile(path) {
		status.Authority = path
	}
	if pid := e.pid(cfg); pid != 0 && e.alive(cfg, pid) {
		status.PID, status.Listening = pid, listening(host, port)
	}
	return status
}

// Running returns the proxy's process ID for cfg's profile, 0 while the proxy is not running.
func (e *Egress) Running(cfg *config.Config) int {
	if pid := e.pid(cfg); pid != 0 && e.alive(cfg, pid) {
		return pid
	}
	return 0
}

// Process returns the proxy's process ID for cfg's profile, whether it accepts connections, its port and when it started. All are zero
// while the proxy is not running.
func (e *Egress) Process(cfg *config.Config) (pid int, accepts bool, port int, since time.Time) {
	if pid = e.Running(cfg); pid == 0 {
		return 0, false, 0, time.Time{}
	}
	if info, err := os.Stat(e.pidPath(cfg)); err == nil {
		since = info.ModTime()
	}
	host, port := e.target(cfg)
	return pid, listening(host, port), port, since
}

// PidFile returns the path to the file with the proxy's process ID for cfg's profile. The file is there while the proxy runs.
func (e *Egress) PidFile(cfg *config.Config) string {
	return e.pidPath(cfg)
}

// owned records that this process started pid, the proxy recorded in pidfile, and hears its end through exited.
func (e *Egress) owned(pidfile string, pid int, exited <-chan struct{}) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.started == nil {
		e.started = map[string]child{}
	}
	e.started[pidfile] = child{pid: pid, exited: exited}
}

// Hears reports whether this process learns when the proxy pid for cfg's profile ends. It does when it started that proxy. The end of any
// other proxy goes unreported.
func (e *Egress) Hears(cfg *config.Config, pid int) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	held, ok := e.started[e.pidPath(cfg)]
	if !ok || held.pid != pid {
		return false
	}
	select {
	case <-held.exited:
		return false
	default:
		return true
	}
}

// child is a proxy this process started.
type child struct {
	pid    int
	exited <-chan struct{}
}

// tail returns the last n lines from path.
func tail(path string, lines int) string {
	data, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return "(no log file)"
		}
		return fmt.Sprintf("(could not read log: %v)", err)
	}
	if len(data) > 8192 {
		data = data[len(data)-8192:]
	}
	all := strings.Split(strings.TrimSuffix(strings.ToValidUTF8(string(data), "�"), "\n"), "\n")
	if len(all) > lines {
		all = all[len(all)-lines:]
	}
	return strings.Join(all, "\n")
}

// Start configures options for starting the proxy daemon.
type Start struct {
	Install bool
	// Store is the name of the secret store that supplies fresh keys, empty to read them from the profile environment. With Fallback on, a key
	// that is missing in the store is read from the environment too.
	Store    string
	Fallback bool
}

// envHint tells people how to take the keys from the environment instead of a secret store.
const envHint = "run /egress source env"

// PlanStart validates the proxy settings and the credential source of cfg and returns the resolved Start options, or a refusal, hint, and
// notes.
func PlanStart(ctx context.Context, cfg *config.Config, sources *secrets.Registry) (start Start, refusal, hint string, notes []string) {
	start = Start{Install: cfg.GetBool(ironconfig.AutoInstall), Fallback: cfg.GetBool(ironconfig.Fallback)}
	if !cfg.GetBool(ironconfig.Enabled) {
		return Start{}, "Hide is off. Run /egress on first.", "", nil
	}
	source := ironconfig.SourceOf(cfg)
	if source == ironconfig.FromEnv {
		return start, "", "", nil
	}
	host := sources.Host()
	store, known := host.Source(cfg, source)
	label, why := source, "Source is set to "+source+", which is not a secret store in this profile."
	remedy := "Choose another source with /settings " + ironconfig.Source + ", " + envHint
	if known {
		label = store.Spec().Label
		why = "Source is set to " + label + ", but " + label + " is off."
		remedy = "Turn on " + label + " with /secrets on " + source + ", " + envHint
	}
	if !known || !host.Enabled(cfg, source) {
		if !start.Fallback {
			return Start{}, why, remedy + ", or turn on Fallback with /settings " + ironconfig.Fallback + ".", nil
		}
		return start, "", "", []string{why + " Reading keys from the environment because Fallback is enabled. Changes in " + label +
			" will not apply."}
	}
	if lacks := host.Lacks(ctx, cfg, store); lacks != "" {
		return Start{}, "Source is set to " + label + ", which cannot load keys yet. " + lacks, "Finish setting up " + label +
			" from your icebath client, or " + envHint + ".", nil
	}
	start.Store = source
	return start, "", "", nil
}

// PlanStart validates the proxy settings and the credential source of cfg using the egress service's secrets registry.
func (e *Egress) PlanStart(ctx context.Context, cfg *config.Config) (start Start, refusal, hint string, notes []string) {
	return PlanStart(ctx, cfg, e.secrets)
}

// Start launches iron-proxy as a background daemon if not already running and waits until it listens.
func (e *Egress) Start(ctx context.Context, cfg *config.Config, start Start) (Status, error) {
	if pid := e.pid(cfg); pid != 0 && e.alive(cfg, pid) {
		return e.Status(ctx, cfg), nil
	}
	binary := e.Find(ctx, cfg, start.Install)
	if binary == "" {
		return Status{}, errors.New("iron-proxy is not installed. Run /egress setup to install it.")
	}
	path := e.configPath(cfg)
	if !fsx.IsFile(path) {
		return Status{}, fmt.Errorf("proxy.yaml is missing at %s. Run /egress setup first.", path)
	}
	env, err := e.daemonEnv(ctx, cfg, start)
	if err != nil {
		return Status{}, err
	}
	if _, _, ok := e.configListen(path, "management", "listen"); ok {
		token, err := e.Management(cfg, false)
		if err != nil {
			return Status{}, err
		}
		env[ManagementKeyEnv] = token
	}
	nonce := strs.Random(32)
	dir, err := e.dir(cfg, true)
	if err != nil {
		return Status{}, err
	}
	e.mu.Lock()
	e.nonces[dir] = nonce
	e.mu.Unlock()
	env[NonceEnv] = nonce
	logPath := filepath.Join(dir, LogFile)
	host, port := e.target(cfg)
	e.keepListenUp(ctx, cfg, host)
	cmd, err := spawn(cfg, binary, path, env, logPath)
	if err != nil {
		return Status{}, err
	}
	exited := make(chan struct{})
	go func() {
		cmd.Wait()
		close(exited)
		e.Moved()
	}()
	pidfile := e.pidPath(cfg)
	if err := e.writePid(cfg, pidfile, cmd.Process.Pid, nonce); err != nil {
		stopChild(cmd, exited, 2*time.Second)
		return Status{}, err
	}
	abort := func(text string, kill bool) error {
		last := tail(logPath, 20)
		if kill {
			stopChild(cmd, exited, 2*time.Second)
		}
		_ = os.Remove(pidfile)
		return fmt.Errorf("%s Last log lines:\n%s", text, last)
	}
	deadline := time.Now().Add(startupGrace)
	for {
		select {
		case <-exited:
			return Status{}, abort(fmt.Sprintf("iron-proxy exited immediately with code %d.", proc.ExitCode(cmd.ProcessState)), false)
		case <-ctx.Done():
			stopChild(cmd, exited, 2*time.Second)
			_ = os.Remove(pidfile)
			return Status{}, errors.New("Interrupted while waiting for iron-proxy to start.")
		default:
		}
		if listening(host, port) {
			log.Info().Msgf("Started iron-proxy pid=%d config=%s", cmd.Process.Pid, path)
			e.owned(pidfile, cmd.Process.Pid, exited)
			e.Moved()
			return e.Status(ctx, cfg), nil
		}
		if !time.Now().Before(deadline) {
			return Status{}, abort(fmt.Sprintf("iron-proxy did not listen on %s:%d within %s and was stopped.", host, port, strs.Span(startupGrace)), true)
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// writePid writes the pidfile and nonce file, rejecting symlinks and files owned by other users.
func (e *Egress) writePid(cfg *config.Config, pidfile string, pid int, nonce string) error {
	flags := os.O_WRONLY | os.O_CREATE | os.O_EXCL
	f, err := openNoFollow(pidfile, flags, 0o600)
	if errors.Is(err, os.ErrExist) {
		if existing := e.pid(cfg); existing != 0 && e.alive(cfg, existing) {
			return fmt.Errorf("iron-proxy appears to be running as PID %d (%s). Run /egress stop if it is stuck.", existing, pidfile)
		}
		_ = os.Remove(pidfile)
		f, err = openNoFollow(pidfile, flags, 0o600)
	}
	if err != nil {
		return fmt.Errorf("failed to write pidfile %s: %v (remove it and try again)", pidfile, err)
	}
	uid, ours, err := owner(f)
	if err != nil {
		f.Close()
		return err
	}
	if !ours {
		f.Close()
		return fmt.Errorf("pidfile %s is owned by user %s instead of you (remove it and try again)", pidfile, uid)
	}
	_, err = f.WriteString(strconv.Itoa(pid))
	f.Close()
	if err != nil {
		return err
	}
	_ = fsx.Write(e.noncePath(cfg), []byte(nonce), 0o600)
	return nil
}

// authorities lists environment variables configuring trusted CA certificates for the daemon.
var authorities = []string{"SSL_CERT_FILE", "SSL_CERT_DIR"}

// daemonEnv builds the daemon environment with CA vars, provider keys, and proxy vars stripped to prevent loops.
func (e *Egress) daemonEnv(ctx context.Context, cfg *config.Config, start Start) (map[string]string, error) {
	env := proc.Machine()
	for _, name := range authorities {
		if value, ok := cfg.LookupEnv(name); ok {
			env[name] = value
		}
	}
	needed := map[string]bool{}
	aliases := map[string][]string{}
	for _, m := range e.Mappings(cfg) {
		needed[m.Env] = true
		if len(m.Aliases) > 0 {
			aliases[m.Env] = m.Aliases
		}
	}
	for name := range needed {
		if value, ok := cfg.LookupEnv(name); ok {
			env[name] = value
			continue
		}
		for _, alias := range aliases[name] {
			if value := cfg.Getenv(alias); value != "" {
				env[name] = value
				break
			}
		}
	}
	if start.Store != "" {
		if err := e.refresh(ctx, cfg, env, needed, aliases, start); err != nil {
			return nil, err
		}
	}
	for _, name := range recursion {
		delete(env, name)
	}
	if _, set := env["NO_COLOR"]; !set {
		env["NO_COLOR"] = "1"
	}
	return env, nil
}

// shortfall returns an error with text unless fallback is true, in which case it logs warning.
func shortfall(fallback bool, text, warning string) error {
	if !fallback {
		return errors.New(text)
	}
	log.Warn().Msg(warning)
	return nil
}

// refresh overwrites needed keys in env with uncached values from the secret store in start. When the store has a key only under one of its
// aliases, refresh takes the value from that alias.
func (e *Egress) refresh(ctx context.Context, cfg *config.Config, env map[string]string, needed map[string]bool, aliases map[string][]string,
	start Start) error {
	host := e.secrets.Host()
	store, ok := host.Source(cfg, start.Store)
	if !ok {
		return shortfall(start.Fallback, start.Store+" is not a secret store in this profile and Fallback is off. Choose another source with "+
			"/settings "+ironconfig.Source+", "+envHint+", or turn on Fallback with /settings "+ironconfig.Fallback+".",
			"The secret store "+start.Store+" is gone, falling back to profile environment (allow_env_fallback=true).")
	}
	label := store.Spec().Label
	if lacks := host.Lacks(ctx, cfg, store); lacks != "" {
		return shortfall(start.Fallback, "Source is set to "+label+", which cannot load keys yet. "+lacks+" Finish setting it up from your "+
			"icebath client, "+envHint+", or turn on Fallback with /settings "+ironconfig.Fallback+".",
			label+" cannot load keys yet, falling back to profile environment (allow_env_fallback=true). "+lacks)
	}
	result := host.Fetch(ctx, cfg, store, true)
	if !result.OK() {
		return errors.New(result.Error)
	}
	var missing []string
	for name := range needed {
		held := slices.IndexFunc(append([]string{name}, aliases[name]...), func(each string) bool { return result.Secrets[each] != "" })
		switch {
		case held < 0:
			missing = append(missing, name)
		case held == 0:
			env[name] = result.Secrets[name]
		default:
			env[name] = result.Secrets[aliases[name][held-1]]
		}
	}
	slices.Sort(missing)
	if len(missing) > 0 {
		if err := shortfall(start.Fallback, fmt.Sprintf("%s is missing secrets for %s. Add them to %s, %s, or turn on Fallback with "+
			"/settings %s.", label, strings.Join(missing, ", "), label, envHint, ironconfig.Fallback),
			fmt.Sprintf("%s is missing secrets for %v, falling back to host environment (allow_env_fallback=true).", label, missing)); err != nil {
			return err
		}
	}
	if len(result.Warnings) > 0 {
		log.Warn().Msgf("%s returned %d warnings while refreshing keys. See them with /secrets sync %s.", label, len(result.Warnings),
			start.Store)
	}
	return nil
}

// forget removes the pidfile, nonce file, and in-memory nonce.
func (e *Egress) forget(cfg *config.Config) error {
	if err := os.Remove(e.pidPath(cfg)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	_ = os.Remove(e.noncePath(cfg))
	e.mu.Lock()
	delete(e.nonces, e.Dir(cfg))
	e.mu.Unlock()
	return nil
}

// Stop terminates the running daemon and cleans up state, guarding against PID reuse before SIGKILL.
func (e *Egress) Stop(cfg *config.Config) (bool, error) {
	pid := e.pid(cfg)
	if pid == 0 || !e.alive(cfg, pid) {
		return false, e.forget(cfg)
	}
	before := started(pid)
	if err := signal(pid, false); err != nil {
		if !gone(err) {
			return false, err
		}
		return false, e.forget(cfg)
	}
	deadline := time.Now().Add(5 * time.Second)
	exited := false
	for time.Now().Before(deadline) {
		if !e.alive(cfg, pid) {
			exited = true
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	if !exited {
		after := started(pid)
		if (before != "" && after != "" && before != after) || !e.alive(cfg, pid) {
			log.Warn().Msgf("PID %d was reused by another process before SIGKILL, skipping kill.", pid)
		} else if err := signal(pid, true); err != nil && !gone(err) {
			return false, err
		}
	}
	if err := e.forget(cfg); err != nil {
		return false, err
	}
	log.Info().Msgf("Stopped iron-proxy pid=%d", pid)
	e.Moved()
	return true, nil
}

// started returns the process start time from /proc/<pid>/stat on Linux, or "" elsewhere.
func started(pid int) string {
	data, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if err != nil {
		return ""
	}
	text := string(data)
	at := strings.LastIndex(text, ")")
	if at < 0 {
		return ""
	}
	if fields := strings.Fields(text[at+1:]); len(fields) > 19 {
		return fields[19]
	}
	return ""
}

// appendPrivate opens path for appending with mode 0600, rejecting symlinks.
func appendPrivate(path string) (*os.File, error) {
	f, err := openNoFollow(path, os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o600)
	if err != nil {
		return nil, err
	}
	if err := f.Chmod(0o600); err != nil {
		f.Close()
		return nil, err
	}
	return f, nil
}

// spawn launches iron-proxy in a new session with output captured to a private user-owned log file.
func spawn(cfg *config.Config, binary, path string, env map[string]string, logPath string) (*exec.Cmd, error) {
	out, err := logs.Capture(cfg, logPath)
	if err != nil {
		return nil, fmt.Errorf("failed to open iron-proxy log %s: %v (remove it and try again)", logPath, err)
	}
	defer out.Close()
	uid, ours, err := owner(out)
	if err != nil {
		return nil, err
	}
	if !ours {
		return nil, fmt.Errorf("iron-proxy log %s is owned by user %s instead of you (remove it and try again)", logPath, uid)
	}
	cmd := exec.Command(binary, "-config", path)
	cmd.Env = proc.Environ(env)
	cmd.Stdout, cmd.Stderr = out, out
	terminal.NewSession(cmd)
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("failed to start iron-proxy: %v", err)
	}
	return cmd, nil
}

// stopChild sends SIGTERM to cmd and waits for exited, escalating to SIGKILL after grace.
func stopChild(cmd *exec.Cmd, exited <-chan struct{}, grace time.Duration) {
	if cmd.Process == nil || terminate(cmd.Process) != nil {
		return
	}
	select {
	case <-exited:
	case <-time.After(grace):
		cmd.Process.Kill()
		select {
		case <-exited:
		case <-time.After(grace):
		}
	}
}
