package wireguard

import (
	"crypto/rand"
	"encoding/base64"
	"io"
	"log/slog"
	"net/netip"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/smnhffmnn/mux/internal/config"
	"github.com/smnhffmnn/mux/internal/logging"
)

// DNS values often arrive verbatim from wg-quick .conf files, where the DNS
// field mixes resolver IPs with split-DNS routing domains ("~example.com" or
// bare domain names). Those must not fail tunnel creation — only IPs count.
func TestParseDNSToleratesRoutingDomains(t *testing.T) {
	cases := []struct {
		name string
		dns  string
		want []string
	}{
		{"empty", "", nil},
		{"single v4", "10.0.0.1", []string{"10.0.0.1"}},
		{"single v6", "fd00:1701:d::1", []string{"fd00:1701:d::1"}},
		{
			"v6 with routing domains",
			"fd00:1701:d::1, ~naskorsports.com, ~stores.myfit24.de",
			[]string{"fd00:1701:d::1"},
		},
		{"bare domain", "resolver.example.com", nil},
		{"mixed order", "~corp.example.com, 10.0.0.1, fd00::1", []string{"10.0.0.1", "fd00::1"}},
		{"whitespace and empties", " , fd00::1 , ", []string{"fd00::1"}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := parseDNS("test", tc.dns)
			if len(got) != len(tc.want) {
				t.Fatalf("parseDNS(%q) = %v, want %v", tc.dns, got, tc.want)
			}
			for i, w := range tc.want {
				if got[i] != netip.MustParseAddr(w) {
					t.Errorf("parseDNS(%q)[%d] = %v, want %v", tc.dns, i, got[i], w)
				}
			}
		})
	}
}

// An IP-literal endpoint must pass through untouched — no DNS, no reordering.
func TestResolveEndpointCandidatesIPLiteral(t *testing.T) {
	for _, ep := range []string{"89.20.94.230:51820", "[2a02:2170:303:32::3]:51820"} {
		got, err := resolveEndpointCandidates(ep)
		if err != nil {
			t.Fatalf("resolveEndpointCandidates(%q): %v", ep, err)
		}
		if len(got) != 1 || got[0] != ep {
			t.Fatalf("resolveEndpointCandidates(%q) = %v, want [%s]", ep, got, ep)
		}
	}
}

// The port flows verbatim into UAPI set lines — non-numeric values (including
// injection attempts) must be rejected before any IPC string is built.
func TestResolveEndpointCandidatesRejectsBadPort(t *testing.T) {
	for _, ep := range []string{
		"1.2.3.4:udp",
		"1.2.3.4:70000",
		"1.2.3.4:51820\nallowed_ip=0.0.0.0/0",
	} {
		if got, err := resolveEndpointCandidates(ep); err == nil {
			t.Fatalf("resolveEndpointCandidates(%q) = %v, want error", ep, got)
		}
	}
}

func TestNextRoutableIndex(t *testing.T) {
	candidates := []string{"a", "b", "c"}
	routable := func(ok ...string) func(string) bool {
		set := map[string]bool{}
		for _, s := range ok {
			set[s] = true
		}
		return func(s string) bool { return set[s] }
	}

	cases := []struct {
		name     string
		start    int
		routable func(string) bool
		want     int
	}{
		{"start is routable", 1, routable("b"), 1},
		{"skip to next routable", 1, routable("c"), 2},
		{"wraps around", 2, routable("a"), 0},
		{"nothing routable keeps start", 1, routable(), 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := nextRoutableIndex(candidates, tc.start, tc.routable); got != tc.want {
				t.Fatalf("nextRoutableIndex(start=%d) = %d, want %d", tc.start, got, tc.want)
			}
		})
	}
}

// The preferred family leads, the other family stays available as failover.
// A v4-only network must lead with v4 even though an AAAA record exists —
// the record proves nothing about local routability (MUX-18).
func TestOrderCandidates(t *testing.T) {
	v4 := []netip.Addr{netip.MustParseAddr("89.20.94.230")}
	v6 := []netip.Addr{netip.MustParseAddr("2a02:2170:303:32::3")}

	got := orderCandidates(v4, v6, "51820", false)
	want := []string{"89.20.94.230:51820", "[2a02:2170:303:32::3]:51820"}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("v4-preferred order = %v, want %v", got, want)
		}
	}

	got = orderCandidates(v4, v6, "51820", true)
	want = []string{"[2a02:2170:303:32::3]:51820", "89.20.94.230:51820"}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("v6-preferred order = %v, want %v", got, want)
		}
	}
}

func TestParsePeerStats(t *testing.T) {
	ipc := "private_key=abc\npublic_key=def\nendpoint=1.2.3.4:51820\n" +
		"last_handshake_time_sec=1753876000\nlast_handshake_time_nsec=123\n" +
		"tx_bytes=4242\nrx_bytes=99\nprotocol_version=1\n"
	s := parsePeerStats(ipc)
	if s.txBytes != 4242 || s.rxBytes != 99 || s.lastHandshake != 1753876000 {
		t.Fatalf("parsePeerStats = %+v", s)
	}
}

// The watchdog must only see failure when traffic demonstrably fails:
// we sent, nothing came back, no handshake completed. Idle and healthy
// intervals reset the streak.
func TestShouldCountFailure(t *testing.T) {
	base := peerStats{txBytes: 100, rxBytes: 50, lastHandshake: 1000}
	cases := []struct {
		name string
		cur  peerStats
		want bool
	}{
		{"idle interval", base, false},
		{"sent, nothing back", peerStats{txBytes: 200, rxBytes: 50, lastHandshake: 1000}, true},
		{"sent and received", peerStats{txBytes: 200, rxBytes: 80, lastHandshake: 1000}, false},
		{"sent, fresh handshake", peerStats{txBytes: 200, rxBytes: 50, lastHandshake: 2000}, false},
		{"received only (keepalive)", peerStats{txBytes: 100, rxBytes: 80, lastHandshake: 1000}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := shouldCountFailure(base, tc.cur); got != tc.want {
				t.Fatalf("shouldCountFailure(%+v, %+v) = %v, want %v", base, tc.cur, got, tc.want)
			}
		})
	}
}

// captureStdout points os.Stdout at a file until the returned function is
// called, which puts it back and returns what was written meanwhile. A logger
// that holds os.Stdout takes it when it is created, so the swap comes first.
func captureStdout(t *testing.T) (written func() string) {
	t.Helper()
	f, err := os.CreateTemp(t.TempDir(), "stdout")
	if err != nil {
		t.Fatal(err)
	}
	previous := os.Stdout
	os.Stdout = f
	restore := func() { os.Stdout = previous }
	t.Cleanup(func() {
		restore()
		f.Close()
	})
	return func() string {
		restore()
		if _, err := f.Seek(0, io.SeekStart); err != nil {
			t.Fatal(err)
		}
		out, err := io.ReadAll(f)
		if err != nil {
			t.Fatal(err)
		}
		return string(out)
	}
}

// deviceRecords returns the records the device logger wrote among entries
// for the tunnel: the details of its errors and of its verbose reports.
func deviceRecords(t *testing.T, entries []logging.Entry, tunnel string) (errs, verbose []string) {
	t.Helper()
	for _, e := range entries {
		var want slog.Level
		switch e.Message {
		case "wireguard device error":
			// A warning: the device reports every packet it could not
			// send, and nobody has to act on one.
			want = slog.LevelWarn
		case "wireguard device":
			want = slog.LevelDebug
		default:
			continue
		}
		if e.Component != "wireguard" || e.Level != want {
			t.Errorf("%q logged as %s by %q, want %s by \"wireguard\"", e.Message, e.Level, e.Component, want)
		}
		if name, _ := e.Attr("tunnel"); name != tunnel {
			t.Errorf("%q names tunnel %v, want %q", e.Message, name, tunnel)
		}
		detail, _ := e.Attr("detail")
		text, _ := detail.(string)
		if want == slog.LevelWarn {
			errs = append(errs, text)
		} else {
			verbose = append(verbose, text)
		}
	}
	return errs, verbose
}

// What wireguard-go logs must reach the log as records and never stdout,
// which carries the MCP protocol in a stdio instance.
func TestDeviceLogger(t *testing.T) {
	stdout := captureStdout(t)
	entries, restore := logging.Capture()
	defer restore()

	l := deviceLogger("office")
	if l.Errorf == nil || l.Verbosef == nil {
		t.Fatal("the device calls both functions without a nil check; both must be set")
	}
	l.Errorf("Failed to send data packets: %v", "network is unreachable")
	l.Verbosef("%v - Sending keepalive packet", "peer(AbCd…WxYz)")

	errs, verbose := deviceRecords(t, entries(), "office")
	if len(errs) != 1 || errs[0] != "Failed to send data packets: network is unreachable" {
		t.Errorf("error records = %q, want the formatted line once", errs)
	}
	if len(verbose) != 1 || verbose[0] != "peer(AbCd…WxYz) - Sending keepalive packet" {
		t.Errorf("debug records = %q, want the formatted line once", verbose)
	}

	// Above debug, a verbose report is neither recorded nor formatted.
	logging.SetLevel(slog.LevelInfo)
	arg := &countingStringer{}
	l.Verbosef("%v", arg)
	if _, verbose := deviceRecords(t, entries(), "office"); len(verbose) != 1 {
		t.Errorf("debug records at level info = %q, want none added", verbose)
	}
	if arg.calls != 0 {
		t.Errorf("verbose report formatted %d times although debug is off", arg.calls)
	}

	if out := stdout(); out != "" {
		t.Errorf("device logger wrote to stdout: %q", out)
	}
}

type countingStringer struct{ calls int }

func (c *countingStringer) String() string {
	c.calls++
	return "formatted"
}

// A tunnel started with New hands its device the logger above: an error the
// device reports shows up as a record of the tunnel, and stdout stays empty
// from the start of the device to its end.
func TestTunnelDeviceLogsToTheLog(t *testing.T) {
	key := func() string {
		raw := make([]byte, 32)
		if _, err := rand.Read(raw); err != nil {
			t.Fatal(err)
		}
		return base64.StdEncoding.EncodeToString(raw)
	}
	stdout := captureStdout(t)
	entries, restore := logging.Capture()
	defer restore()

	tun, err := New(config.TunnelConfig{
		Name:          "office",
		PrivateKey:    key(),
		PeerPublicKey: key(),
		PeerEndpoint:  "127.0.0.1:51820", // never contacted: nothing is sent through the tunnel
		TunnelAddress: "10.99.0.2/32",
		AllowedIPs:    "10.99.0.0/24",
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	// The device reports a rejected configuration line as an error.
	if err := tun.dev.IpcSet("not a configuration line\n"); err == nil {
		t.Error("the device accepted a malformed configuration line")
	}
	tun.Close()

	errs, verbose := deviceRecords(t, entries(), "office")
	if !slices.ContainsFunc(errs, func(detail string) bool { return strings.Contains(detail, "not a configuration line") }) {
		t.Errorf("error records = %q, want one about the rejected line", errs)
	}
	if len(verbose) == 0 {
		t.Error("no debug record from the device, although it reports starting and stopping at its verbose level")
	}
	if out := stdout(); out != "" {
		t.Errorf("the device wrote to stdout: %q", out)
	}
}
