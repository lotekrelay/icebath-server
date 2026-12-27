package monitoring

import "testing"

func TestShownStripsCredentialsAndQueries(t *testing.T) {
	for _, c := range []struct {
		raw, want string
	}{
		{"user:pass@collector:4317", "collector:4317"},
		{"collector:4317?k=v", "collector:4317"},
		{"dns:///collector:4317", "dns:///collector:4317"},
		{"https://user:pa/ss@collector/v1", "https://collector/v1"},
		{"https://user:pass@[2001:db8::1]:4318/v1/traces?token=secret#frag", "https://[2001:db8::1]:4318/v1/traces"},
		{"user:pass@[::1]:4317", "[::1]:4317"},
	} {
		if got := Shown(c.raw); got != c.want {
			t.Errorf("Shown(%q) = %q, want %q", c.raw, got, c.want)
		}
	}
}

// TestDialedLeavesCredentialsOut verifies that the address a gRPC collector is dialed at is its host and port alone: credentials written
// before an @ are in it neither with a scheme nor without one, so no dial error can quote them, and a missing port is the collector's
// usual one.
func TestDialedLeavesCredentialsOut(t *testing.T) {
	for _, c := range []struct {
		raw   string
		want  string
		plain bool
	}{
		{"collector:4317", "collector:4317", false},
		{"collector", "collector:4317", false},
		{"user:pass@collector:4317", "collector:4317", false},
		{"user:pass@collector", "collector:4317", false},
		{"user:pa/ss@collector:4317", "collector:4317", false},
		{"user:pass@[::1]:4317", "[::1]:4317", false},
		{"http://user:pass@collector:4317/", "collector:4317", true},
		{"https://user:pass@collector", "collector:4317", false},
	} {
		got, plain := dialed(c.raw, false)
		if got != c.want || plain != c.plain {
			t.Errorf("dialed(%q) = %q, plain %t, want %q, plain %t", c.raw, got, plain, c.want, c.plain)
		}
	}
}
