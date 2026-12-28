package packages

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/fstest"
	"time"

	"github.com/lotekrelay/icebath-server/v2/internal/config"
	packagesconfig "github.com/lotekrelay/icebath-server/v2/internal/packages/config"
	"github.com/lotekrelay/icebath-server/v2/pkg/strs"
)

// home is the synthetic origin owning the hub token and source header in these tests.
const home = "https://assets.example.test"

// origins is a local test RoundTripper and server recording request headers and full URLs per path.
type origins struct {
	server *httptest.Server
	mu     sync.Mutex
	heard  map[string]http.Header
	went   map[string]*url.URL
}

func newOrigins(t *testing.T) *origins {
	o := &origins{heard: map[string]http.Header{}, went: map[string]*url.URL{}}
	o.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		o.mu.Lock()
		o.heard[r.URL.Path] = r.Header.Clone()
		o.mu.Unlock()
		if to := r.URL.Query().Get("to"); to != "" {
			http.Redirect(w, r, to, http.StatusFound)
		}
	}))
	t.Cleanup(o.server.Close)
	return o
}

// RoundTrip records the full request URL and forwards requests over HTTP to the local test server.
func (o *origins) RoundTrip(req *http.Request) (*http.Response, error) {
	address := *req.URL
	o.mu.Lock()
	o.went[req.URL.Path] = &address
	o.mu.Unlock()
	out := req.Clone(req.Context())
	out.URL.Scheme, out.URL.Host = "http", o.server.Listener.Addr().String()
	return o.server.Client().Transport.RoundTrip(out)
}

// seen returns recorded request headers for path, or nil if unvisited.
func (o *origins) seen(path string) http.Header {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.heard[path]
}

// address returns the recorded full URL for path, or nil if unvisited.
func (o *origins) address(path string) *url.URL {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.went[path]
}

// hop builds an origin URL redirecting to target with a credential query parameter.
func hop(origin, target string) string {
	return origin + "/hop?key=query-a&to=" + url.QueryEscape(target)
}

// fetched sends a ranged GET request with auth and source headers through the fetch client.
func fetched(t *testing.T, o *origins, address string) error {
	t.Helper()
	c := client(nil)
	c.Transport = o
	req, err := http.NewRequest(http.MethodGet, address, nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("User-Agent", userAgent)
	req.Header.Set("Accept-Encoding", "identity")
	req.Header.Set("Authorization", "Bearer hub-token-a")
	req.Header.Set("X-Hub-Project", "project-a")
	req.Header.Set("Range", "bytes=0-9")
	req.Header.Set("If-Range", `"etag-a"`)
	resp, err := c.Do(req)
	if err != nil {
		return err
	}
	resp.Body.Close()
	return nil
}

// portableKept verifies that non-credential request headers reached path.
func portableKept(t *testing.T, got http.Header, path string) {
	t.Helper()
	want := map[string]string{"User-Agent": userAgent, "Accept-Encoding": "identity", "Range": "bytes=0-9", "If-Range": `"etag-a"`}
	for name, value := range want {
		if got.Get(name) != value {
			t.Errorf("%s at %s = %q, want %q", name, path, got.Get(name), value)
		}
	}
}

func TestFetchRedirectKeepsHeadersOnOrigin(t *testing.T) {
	o := newOrigins(t)
	if err := fetched(t, o, home+"/first"); err != nil {
		t.Fatal(err)
	}
	if err := fetched(t, o, hop(home, "https://ASSETS.example.test:443/same")); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"/first", "/same"} {
		got := o.seen(path)
		if got == nil {
			t.Fatalf("no request reached %s", path)
		}
		if got.Get("Authorization") != "Bearer hub-token-a" || got.Get("X-Hub-Project") != "project-a" {
			t.Errorf("headers at %s = %v, want hub token and source header", path, got)
		}
		portableKept(t, got, path)
	}
	if got := o.seen("/same").Get("Referer"); !strings.Contains(got, "key=query-a") {
		t.Errorf("Referer on origin = %q, want previous URL with query", got)
	}
}

func TestFetchRedirectDropsHeadersOffOrigin(t *testing.T) {
	hops := []struct{ change, from, target string }{
		{"host", home, "https://cdn.example.test/host"},
		{"subdomain", home, "https://cdn.assets.example.test/subdomain"},
		{"port", home, "https://assets.example.test:8443/port"},
		{"scheme", "http://localhost:7000", "https://localhost:7000/scheme"},
		{"loopback-port", "http://127.0.0.1:7000", "http://127.0.0.1:7001/loopback-port"},
	}
	for _, h := range hops {
		t.Run(h.change, func(t *testing.T) {
			o := newOrigins(t)
			if err := fetched(t, o, hop(h.from, h.target)); err != nil {
				t.Fatal(err)
			}
			got := o.seen("/" + h.change)
			if got == nil {
				t.Fatalf("redirect never reached %s", h.target)
			}
			for _, name := range []string{"Authorization", "X-Hub-Project", "Referer"} {
				if value := got.Get(name); value != "" {
					t.Errorf("%s = %q reached %s after %s changed", name, value, h.target, h.change)
				}
			}
			portableKept(t, got, h.target)
		})
	}
}

func TestFetchRedirectRefusesPlainHTTP(t *testing.T) {
	o := newOrigins(t)
	err := fetched(t, o, hop(home, "http://assets.example.test/plain"))
	if _, ok := errors.AsType[*DownloadError](err); !ok {
		t.Fatalf("error = %v, want DownloadError for redirect to plain HTTP", err)
	}
	if got := o.seen("/plain"); got != nil {
		t.Errorf("redirect to plain HTTP was followed with %v", got)
	}
}

func TestFetchRedirectNeverBringsHeadersBack(t *testing.T) {
	o := newOrigins(t)
	if err := fetched(t, o, hop(home, hop("https://cdn.example.test", home+"/back"))); err != nil {
		t.Fatal(err)
	}
	got := o.seen("/back")
	if got == nil {
		t.Fatal("redirects never returned to origin")
	}
	if got.Get("Authorization") != "" || got.Get("X-Hub-Project") != "" {
		t.Errorf("headers back on origin = %v, want hub token and source header stripped after cross-origin hop", got)
	}
	portableKept(t, got, "/back")
}

// TestFetchRedirectKeepsAddressCredentialsOnOrigin verifies that URL userinfo and credential query params stay on same-origin redirects and are stripped cross-origin.
func TestFetchRedirectKeepsAddressCredentialsOnOrigin(t *testing.T) {
	const keyed = "https://user-a:pass-a@assets.example.test"
	for path, target := range map[string]string{
		"/kept": keyed + "/kept?key=query-a&q=words",
		"/left": "https://user-a:pass-a@cdn.example.test/left?key=query-a&q=words",
	} {
		o := newOrigins(t)
		if err := fetched(t, o, hop(keyed, target)); err != nil {
			t.Fatal(err)
		}
		got := o.address(path)
		if got == nil {
			t.Fatalf("redirect never reached %s", target)
		}
		kept := path == "/kept"
		if (got.User.String() == "user-a:pass-a") != kept || got.Query().Has("key") != kept || got.Query().Get("q") != "words" {
			t.Errorf("redirect to %s resolved to %s", target, got)
		}
		if first := o.address("/hop"); first == nil || first.User.String() != "user-a:pass-a" || first.Query().Get("key") != "query-a" {
			t.Errorf("initial request URL = %v", first)
		}
	}
}

// TestFetchRedirectRefusalHidesTheAddressCredentials verifies that a refused plain-HTTP redirect error omits URL userinfo and query.
func TestFetchRedirectRefusalHidesTheAddressCredentials(t *testing.T) {
	o := newOrigins(t)
	err := fetched(t, o, hop(home, "http://user-a:pass-a@assets.example.test/plain?key=query-a"))
	refused, ok := errors.AsType[*DownloadError](err)
	if !ok || refused.Message != "Server redirected to non-HTTPS URL: http://assets.example.test/plain" {
		t.Fatalf("error = %v, want DownloadError showing bare target URL", err)
	}
}

// TestFetchRedirectStopsAtTheTenthRedirect verifies that 9 same-origin redirects succeed and the 10th fails with a non-DownloadError.
func TestFetchRedirectStopsAtTheTenthRedirect(t *testing.T) {
	for count, reached := range map[int]bool{9: true, 10: false} {
		o := newOrigins(t)
		address := home + "/end"
		for range count {
			address = hop(home, address)
		}
		err := fetched(t, o, address)
		if _, refused := errors.AsType[*DownloadError](err); (err == nil) != reached || refused || (o.seen("/end") != nil) != reached {
			t.Errorf("%d redirects: chain ended with %v", count, err)
		}
	}
}

// standIn has every request to one of hosts over HTTPS reach api instead, through the proxy and the certificate authority the environment
// names, and refuses every other host.
func standIn(t *testing.T, api http.Handler, hosts ...string) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	issued := &x509.Certificate{SerialNumber: big.NewInt(1), NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		KeyUsage: x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true, IsCA: true, DNSNames: hosts}
	signed, err := x509.CreateCertificate(rand.Reader, issued, issued, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	authority := filepath.Join(t.TempDir(), "roots.pem")
	if err := os.WriteFile(authority, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: signed}), 0o600); err != nil {
		t.Fatal(err)
	}
	served := httptest.NewUnstartedServer(api)
	served.TLS = &tls.Config{MinVersion: tls.VersionTLS12, Certificates: []tls.Certificate{{Certificate: [][]byte{signed}, PrivateKey: key}}}
	served.StartTLS()
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if host, port, _ := net.SplitHostPort(r.Host); r.Method != http.MethodConnect || port != "443" || !slices.Contains(hosts, host) {
			http.Error(w, "this host is not reached here", http.StatusForbidden)
			return
		}
		to, err := net.Dial("tcp", served.Listener.Addr().String())
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
		from, _, err := w.(http.Hijacker).Hijack()
		if err != nil {
			to.Close()
			return
		}
		io.WriteString(from, "HTTP/1.1 200 Connection Established\r\n\r\n")
		for _, way := range [][2]net.Conn{{to, from}, {from, to}} {
			go func() {
				io.Copy(way[0], way[1])
				way[0].Close()
			}()
		}
	}))
	t.Cleanup(func() {
		served.Close()
		proxy.Close()
	})
	for name, value := range map[string]string{"HTTPS_PROXY": proxy.URL, "https_proxy": proxy.URL, "HTTP_PROXY": proxy.URL,
		"http_proxy": proxy.URL, "ALL_PROXY": "", "all_proxy": "", "NO_PROXY": "", "no_proxy": "", "SSL_CERT_FILE": authority} {
		t.Setenv(name, value)
	}
}

// TestTheInstallerIsNamedForAPerson verifies that a program installed through a package manager names the manager the profile chose, npm
// when it chooses none, and a Node package manager in general while none is usable.
func TestTheInstallerIsNamedForAPerson(t *testing.T) {
	chooses := func(manager string, err error) func(*config.Config) (string, error) {
		return func(*config.Config) (string, error) { return manager, err }
	}
	for want, via := range map[string]*Via{
		"npm":                    {With: ViaNode},
		"pnpm":                   {With: ViaNode, Manager: chooses("pnpm", nil)},
		"a Node package manager": {With: ViaNode, Manager: chooses("", errors.New("No package manager is set up."))},
		"uv":                     {With: ViaPython},
		"Go":                     {With: ViaGo},
	} {
		if got := via.Installer(nil); got != want {
			t.Errorf("Installer of %+v = %q, want %q", via, got, want)
		}
	}
}

// resolved returns the version an update of via from locked moves to and the one the release age holds back.
func resolved(t *testing.T, cfg *config.Config, via *Via, locked string) (version, held string) {
	t.Helper()
	d, err := resolveVia(cfg, &Package{Name: "demo", Via: via}, "", &locked, nil)
	if err != nil {
		t.Fatalf("resolving %s from %s: %v", via.Module, locked, err)
	}
	if d.name != "demo" || strs.Deref(d.locked) != locked || d.build != strs.Deref(d.version) {
		t.Errorf("resolving %s from %s = %+v, want the program, its pin and one version to build", via.Module, locked, d)
	}
	return strs.Deref(d.version), d.held
}

// TestANodeUpdateKeepsToTheReleaseAge verifies that an update of a Node program moves to the newest version its registry serves that is
// neither withdrawn nor a prerelease, within the pinned major version when it has to, that a newer version younger than the minimum release
// age is named as held back, that an exception and turning the age off let it through, and that a pin to a version the registry lacks is
// refused.
func TestANodeUpdateKeepsToTheReleaseAge(t *testing.T) {
	days := func(n int) string { return time.Now().Add(-time.Duration(n) * 24 * time.Hour).Format(time.RFC3339) }
	registry := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/@vendor/demo" {
			http.NotFound(w, r)
			return
		}
		json.NewEncoder(w).Encode(map[string]any{
			"versions": map[string]any{"1.2.0": map[string]any{}, "1.3.0": map[string]any{}, "1.4.0": map[string]any{"deprecated": "Broken."},
				"1.5.0": map[string]any{}, "2.0.0": map[string]any{}, "2.1.0-beta.1": map[string]any{}, "2.2.0": map[string]any{"deprecated": true}},
			"time": map[string]string{"1.2.0": days(400), "1.3.0": days(300), "1.4.0": days(200), "1.5.0": days(1), "2.0.0": days(100),
				"2.1.0-beta.1": days(50), "2.2.0": days(40)}})
	}))
	t.Cleanup(registry.Close)
	t.Setenv("npm_config_registry", registry.URL)
	_, cfg := demoHost(t, "")
	within, across := &Via{With: ViaNode, Module: "@vendor/demo", SameMajor: true}, &Via{With: ViaNode, Module: "@vendor/demo"}
	check := func(when string, via *Via, wantVersion, wantHeld string) {
		t.Helper()
		if version, held := resolved(t, cfg, via, "1.2.0"); version != wantVersion || held != wantHeld {
			t.Errorf("%s: an update moves to %q and holds back %q, want %q and %q", when, version, held, wantVersion, wantHeld)
		}
	}
	check("within the major version", within, "1.3.0", "@vendor/demo@1.5.0")
	check("across major versions", across, "2.0.0", "")
	if err := cfg.Set(packagesconfig.ReleaseExempt, []string{"@vendor/demo@1.5.0"}); err != nil {
		t.Fatal(err)
	}
	check("with an exception", within, "1.5.0", "")
	for key, value := range map[string]any{packagesconfig.ReleaseExempt: nil, packagesconfig.ReleaseAge: 0} {
		if err := cfg.Set(key, value); err != nil {
			t.Fatal(err)
		}
	}
	check("without a release age", within, "1.5.0", "")

	demo := &Package{Name: "demo", Via: within}
	if err := demo.serves(cfg, "1.3.0"); err != nil {
		t.Errorf("a pin to a version the registry serves = %v, want it taken", err)
	}
	if err := demo.serves(cfg, "9.9.9"); err == nil || err.Error() != "@vendor/demo has no version 9.9.9." {
		t.Errorf("a pin to a version the registry lacks = %v, want it refused", err)
	}
	locked := "1.0.0"
	if d, err := resolveVia(cfg, &Package{Name: "gone", Via: &Via{With: ViaNode, Module: "gone"}}, "", &locked, nil); err == nil {
		t.Errorf("resolving a package the registry does not have = %+v, want its failure", d)
	}
}

// TestAGoUpdateAsksTheProxyOfTheProfile verifies that an update of a Go program asks the first module proxy GOPROXY names for the newest
// version, with each capital letter of the module escaped as a proxy wants it, that a pin is checked there, and that a profile without a
// proxy moves to nothing and takes any pin.
func TestAGoUpdateAsksTheProxyOfTheProfile(t *testing.T) {
	for module, want := range map[string]string{"github.com/Vendor/DemoTool": "github.com/!vendor/!demo!tool", "example.com/demo/v2": "example.com/demo/v2",
		"": ""} {
		if got := goEscaped(module); got != want {
			t.Errorf("goEscaped(%q) = %q, want %q", module, got, want)
		}
	}
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/github.com/!vendor/!demo!tool/@latest", "/github.com/!vendor/!demo!tool/@v/v1.4.0.info":
			io.WriteString(w, `{"Version":"v1.4.0","Time":"2026-01-02T03:04:05Z"}`)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(proxy.Close)
	t.Setenv("GOPROXY", "direct, "+proxy.URL+"/ ,https://proxy.example.invalid")
	_, cfg := demoHost(t, "")
	via := &Via{With: ViaGo, Module: "github.com/Vendor/DemoTool"}
	demo := &Package{Name: "demo", Via: via}
	if version, held := resolved(t, cfg, via, "1.3.0"); version != "1.4.0" || held != "" {
		t.Errorf("an update moves to %q and holds back %q, want 1.4.0 and nothing", version, held)
	}
	if err := demo.serves(cfg, "1.4.0"); err != nil {
		t.Errorf("a pin to a version the proxy serves = %v, want it taken", err)
	}
	if err := demo.serves(cfg, "9.9.9"); err == nil || err.Error() != "github.com/Vendor/DemoTool has no version 9.9.9." {
		t.Errorf("a pin to a version the proxy lacks = %v, want it refused", err)
	}
	t.Setenv("GOPROXY", "off")
	if version, held := resolved(t, cfg, via, "1.3.0"); version != "" || held != "" {
		t.Errorf("without a proxy an update moves to %q and holds back %q, want neither", version, held)
	}
	if err := demo.serves(cfg, "9.9.9"); err != nil {
		t.Errorf("without a proxy a pin = %v, want it taken", err)
	}
}

// TestAPythonUpdateLeavesOutYankedReleases verifies that an update of a Python program moves to the newest release PyPI serves that has
// files, was not yanked and is no prerelease, and that a program built from a project icebath ships is updated with icebath alone.
func TestAPythonUpdateLeavesOutYankedReleases(t *testing.T) {
	standIn(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/pypi/demo/json" {
			http.NotFound(w, r)
			return
		}
		io.WriteString(w, `{"releases": {"1.0": [{"upload_time_iso_8601": "2025-01-02T03:04:05Z"}],
			"1.1": [{"upload_time_iso_8601": "2025-02-02T03:04:05Z"}], "1.2": [{"yanked": true}], "1.3": [], "2.0rc1": [{}], "2.0.dev1": [{}]}}`)
	}), "pypi.org")
	_, cfg := demoHost(t, "")
	if version, held := resolved(t, cfg, &Via{With: ViaPython, Module: "demo"}, "1.0"); version != "1.1" || held != "" {
		t.Errorf("an update moves to %q and holds back %q, want 1.1 and nothing", version, held)
	}
	shipped := &Via{With: ViaNode, Project: fstest.MapFS{"package.json": {Data: []byte("{}")}}}
	if version, held := resolved(t, cfg, shipped, "1.0"); version != "" || held != "" {
		t.Errorf("a shipped project moves to %q and holds back %q, want neither", version, held)
	}
	if err := (&Package{Name: "demo", Via: shipped}).serves(cfg, "1.1"); err == nil || !strings.Contains(err.Error(), "comes with icebath") {
		t.Errorf("a pin of a shipped project = %v, want it refused", err)
	}
}
