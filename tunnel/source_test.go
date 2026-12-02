package tunnel

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/hashicorp/yamux"

	"github.com/jiku-app/jikunode/contract"
)

// A source-addressed header must carry a public IPv6 source; a plain header
// must not carry one at all.
func TestStreamHeaderSourceValidation(t *testing.T) {
	cases := []struct {
		name string
		hdr  StreamHeader
		ok   bool
	}{
		{"v1 plain", StreamHeader{V: ProtocolVersion, TargetHost: "api.example.com", TargetPort: 443}, true},
		{"v1 with source", StreamHeader{V: ProtocolVersion, TargetHost: "a", TargetPort: 443, SourceIPv6: "2001:db8:1::2"}, false},
		{"v2 with source", StreamHeader{V: ProtocolVersionSource, TargetHost: "a", TargetPort: 443, SourceIPv6: "2600:70ff:a477:1::2"}, true},
		{"v2 without source", StreamHeader{V: ProtocolVersionSource, TargetHost: "a", TargetPort: 443}, false},
		{"v2 ipv4 source", StreamHeader{V: ProtocolVersionSource, TargetHost: "a", TargetPort: 443, SourceIPv6: "203.0.113.7"}, false},
		{"v2 private source", StreamHeader{V: ProtocolVersionSource, TargetHost: "a", TargetPort: 443, SourceIPv6: "fd00::1"}, false},
		{"v2 loopback source", StreamHeader{V: ProtocolVersionSource, TargetHost: "a", TargetPort: 443, SourceIPv6: "::1"}, false},
		{"unknown version", StreamHeader{V: 3, TargetHost: "a", TargetPort: 443}, false},
		{"v1 bad port", StreamHeader{V: ProtocolVersion, TargetHost: "a", TargetPort: 0}, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			err := c.hdr.Validate()
			if c.ok && err != nil {
				t.Fatalf("expected valid, got %v", err)
			}
			if !c.ok && err == nil {
				t.Fatal("expected rejection")
			}
		})
	}
}

func TestHelloCapabilities(t *testing.T) {
	if (&Hello{}).HasCapability(CapabilitySourceDial) {
		t.Fatal("a plain hello must not claim source-dial")
	}
	hello := &Hello{Capabilities: []string{CapabilitySourceDial}}
	if !hello.HasCapability(CapabilitySourceDial) {
		t.Fatal("expected source-dial capability")
	}
	if hello.HasCapability("something-else") {
		t.Fatal("unknown capability must not match")
	}
	if CapabilitySourceDial != "source-dial" {
		t.Fatalf("capability wire string = %q", CapabilitySourceDial)
	}
}

type fakeSourceDialer struct {
	err    error
	conn   net.Conn
	called bool
	host   string
	port   int
	source net.IP
}

func (f *fakeSourceDialer) DialFrom(_ context.Context, host string, port int, source net.IP) (net.Conn, error) {
	f.called, f.host, f.port, f.source = true, host, port, source
	if f.err != nil {
		return nil, f.err
	}
	return f.conn, nil
}

// Capability is advertised exactly when a SourceDialer is configured.
func TestCapabilitiesFollowSourceDialer(t *testing.T) {
	if got := (&ClientSession{cfg: ClientConfig{}}).capabilities(); len(got) != 0 {
		t.Fatalf("nil dialer advertised %v", got)
	}
	got := (&ClientSession{cfg: ClientConfig{SourceDialer: &fakeSourceDialer{}}}).capabilities()
	if len(got) != 1 || got[0] != CapabilitySourceDial {
		t.Fatalf("capabilities = %v, want [%s]", got, CapabilitySourceDial)
	}
}

// serveSourceHeader runs one source-addressed stream through a client session
// and returns the two-byte dial response the hub side reads.
func serveSourceHeader(t *testing.T, cfg ClientConfig, hdr *StreamHeader) (resp [2]byte, hubStream *yamux.Stream) {
	t.Helper()
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("key: %v", err)
	}
	cfg.NodeID, cfg.PrivateKey = "n1", priv
	sess, err := NewClientSession(cfg)
	if err != nil {
		t.Fatalf("client session: %v", err)
	}
	c1, c2 := net.Pipe()
	nodeSide, _ := yamux.Client(c1, MuxConfig())
	hubSide, _ := yamux.Server(c2, MuxConfig())
	t.Cleanup(func() { nodeSide.Close(); hubSide.Close() })
	sess.ys = nodeSide

	hs, err := hubSide.OpenStream()
	if err != nil {
		t.Fatalf("open stream: %v", err)
	}
	stream, err := nodeSide.AcceptStream()
	if err != nil {
		t.Fatalf("accept stream: %v", err)
	}
	if err := writeFrame(hs, hdr); err != nil {
		t.Fatalf("write header: %v", err)
	}
	go sess.handleStream(context.Background(), stream)

	_ = hs.SetReadDeadline(time.Now().Add(5 * time.Second))
	if _, err := hs.Read(resp[:1]); err != nil {
		t.Fatalf("read response: %v", err)
	}
	if resp[0] == dialError {
		if _, err := hs.Read(resp[1:]); err != nil {
			t.Fatalf("read code: %v", err)
		}
	}
	return resp, hs
}

func sourceHeader() *StreamHeader {
	return &StreamHeader{V: ProtocolVersionSource, TargetHost: "api.example.com", TargetPort: 443, SourceIPv6: "2600:70ff:a477:abcd::2"}
}

// A node without a SourceDialer refuses every source-addressed stream and logs
// the code and target.
func TestNilSourceDialerRefusesOnWire(t *testing.T) {
	var logs bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logs, nil))
	resp, _ := serveSourceHeader(t, ClientConfig{Logger: logger}, sourceHeader())
	if resp[0] != dialError || DialCode(resp[1]) != DialSourceRefused {
		t.Fatalf("response = %v, want dialError/%d", resp, byte(DialSourceRefused))
	}
	out := logs.String()
	if !strings.Contains(out, "code=5") || !strings.Contains(out, "api.example.com:443") {
		t.Fatalf("log line lacks code and target: %s", out)
	}
}

// Each SourceDialer error maps to its wire code, and the source is passed
// through unchanged.
func TestSourceDialerErrorMapping(t *testing.T) {
	cases := []struct {
		name string
		err  error
		code DialCode
	}{
		{"no ipv6", ErrNoIPv6, DialNoIPv6},
		{"wrapped no ipv6", fmt.Errorf("x: %w", ErrNoIPv6), DialNoIPv6},
		{"source refused", ErrSourceRefused, DialSourceRefused},
		{"wrapped source refused", fmt.Errorf("x: %w", ErrSourceRefused), DialSourceRefused},
		{"refused addr", &RefusedAddrError{IP: net.ParseIP("10.0.0.1")}, DialRefused},
		{"deadline", context.DeadlineExceeded, DialTimeout},
		{"other", errors.New("boom"), DialFailed},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			var logs bytes.Buffer
			d := &fakeSourceDialer{err: c.err}
			resp, _ := serveSourceHeader(t, ClientConfig{
				SourceDialer: d,
				Logger:       slog.New(slog.NewTextHandler(&logs, nil)),
			}, sourceHeader())
			if resp[0] != dialError || DialCode(resp[1]) != c.code {
				t.Fatalf("response = %v, want dialError/%d", resp, byte(c.code))
			}
			if !d.called || d.host != "api.example.com" || d.port != 443 || d.source.String() != "2600:70ff:a477:abcd::2" {
				t.Fatalf("dialer got %q %d %v", d.host, d.port, d.source)
			}
			if !strings.Contains(logs.String(), fmt.Sprintf("code=%d", byte(c.code))) || !strings.Contains(logs.String(), "api.example.com:443") {
				t.Fatalf("log line lacks code and target: %s", logs.String())
			}
		})
	}
}

// A successful source dial answers dialOK and never touches the DialPolicy.
func TestSourceDialerSuccess(t *testing.T) {
	c1, c2 := net.Pipe()
	defer c2.Close()
	d := &fakeSourceDialer{conn: c1}
	policy := &DialPolicy{DialContext: func(context.Context, string, string) (net.Conn, error) {
		t.Error("DialPolicy must not be used for a source-addressed stream")
		return nil, errors.New("unexpected")
	}}
	resp, _ := serveSourceHeader(t, ClientConfig{SourceDialer: d, Policy: policy}, sourceHeader())
	if resp[0] != dialOK {
		t.Fatalf("response = %v, want dialOK", resp)
	}
	if !d.called || d.source.String() != "2600:70ff:a477:abcd::2" {
		t.Fatalf("source = %v", d.source)
	}
}

// A plain stream with a SourceDialer configured still dials through the policy.
func TestPlainStreamIgnoresSourceDialer(t *testing.T) {
	d := &fakeSourceDialer{}
	policy := &DialPolicy{Resolver: &fakeResolver{addrs: []net.IPAddr{{IP: net.ParseIP("10.0.0.1")}}}}
	resp, _ := serveSourceHeader(t, ClientConfig{SourceDialer: d, Policy: policy},
		&StreamHeader{V: ProtocolVersion, TargetHost: "api.example.com", TargetPort: 443})
	if resp[0] != dialError || DialCode(resp[1]) != DialRefused {
		t.Fatalf("response = %v, want dialError/%d", resp, byte(DialRefused))
	}
	if d.called {
		t.Fatal("SourceDialer must not serve a plain stream")
	}
}

// ResolveChecked applies the public-address rule to the whole answer.
func TestResolveChecked(t *testing.T) {
	p := &DialPolicy{Resolver: &fakeResolver{addrs: []net.IPAddr{
		{IP: net.ParseIP("2606:4700:4700::1111")},
		{IP: net.ParseIP("203.0.113.7")},
	}}}
	ips, err := p.ResolveChecked(context.Background(), "vendor.example", 443)
	if err != nil || len(ips) != 2 || !ips[0].Equal(net.ParseIP("2606:4700:4700::1111")) {
		t.Fatalf("ips = %v, err = %v", ips, err)
	}

	p = &DialPolicy{Resolver: &fakeResolver{addrs: []net.IPAddr{
		{IP: net.ParseIP("2606:4700:4700::1111")},
		{IP: net.ParseIP("fd00::1")},
	}}}
	var refused *RefusedAddrError
	if _, err := p.ResolveChecked(context.Background(), "vendor.example", 443); !errors.As(err, &refused) {
		t.Fatalf("expected RefusedAddrError, got %v", err)
	}
	if _, err := p.ResolveChecked(context.Background(), "vendor.example", 0); err == nil {
		t.Fatal("expected port error")
	}
}

// A refused dial surfaces as a typed DialRejectedError that still classifies as
// an egress error.
func TestDialRejectedErrorClassification(t *testing.T) {
	err := error(&DialRejectedError{Code: DialSourceRefused})
	if !errors.Is(err, contract.ErrNodeDialFailed) {
		t.Fatal("DialRejectedError must wrap contract.ErrNodeDialFailed")
	}
	var typed *DialRejectedError
	if !errors.As(err, &typed) || typed.Code != DialSourceRefused {
		t.Fatal("code must survive errors.As")
	}
}
