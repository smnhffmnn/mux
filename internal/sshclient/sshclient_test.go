package sshclient

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/agent"
	"golang.org/x/crypto/ssh/knownhosts"

	"github.com/smnhffmnn/mux/internal/logging"
	"github.com/smnhffmnn/mux/internal/sshclient/sshtest"
)

func TestKeySource_ParsePlainAndEncrypted(t *testing.T) {
	_, plain := sshtest.GenerateKey(t, "")
	_, encrypted := sshtest.GenerateKey(t, "hunter2")

	if _, _, err := (KeySource{PrivateKey: plain}).resolve(); err != nil {
		t.Fatalf("plain key: %v", err)
	}

	_, _, err := (KeySource{PrivateKey: encrypted, SecretName: "tunnel-x-private-key"}).resolve()
	if err == nil || !strings.Contains(err.Error(), "tunnel-x-private-key-passphrase") {
		t.Fatalf("encrypted key without passphrase: want error naming the passphrase secret, got %v", err)
	}

	_, _, err = (KeySource{PrivateKey: encrypted, Passphrase: "wrong", SecretName: "tunnel-x-private-key"}).resolve()
	if err == nil || !strings.Contains(err.Error(), "decrypt") {
		t.Fatalf("wrong passphrase: want decrypt error, got %v", err)
	}

	_, desc, err := (KeySource{PrivateKey: encrypted, Passphrase: "hunter2"}).resolve()
	if err != nil {
		t.Fatalf("right passphrase: %v", err)
	}
	if !strings.HasPrefix(desc, "key ssh-ed25519 SHA256:") {
		t.Errorf("description = %q, want key type and fingerprint", desc)
	}

	// A passphrase on an unencrypted key is ignored — a stale secret must not
	// break a key that was re-generated without one.
	if _, _, err := (KeySource{PrivateKey: plain, Passphrase: "stale"}).resolve(); err != nil {
		t.Fatalf("plain key with stale passphrase: %v", err)
	}
}

func TestKeySource_KeyFileAndMissing(t *testing.T) {
	_, plain := sshtest.GenerateKey(t, "")
	path := filepath.Join(t.TempDir(), "id_ed25519")
	if err := os.WriteFile(path, []byte(plain), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := (KeySource{KeyFile: path}).resolve(); err != nil {
		t.Fatalf("key_file: %v", err)
	}

	_, _, err := (KeySource{SecretName: "deploy-private-key"}).resolve()
	if err == nil || !strings.Contains(err.Error(), "deploy-private-key") || !strings.Contains(err.Error(), "agent") {
		t.Fatalf("no key: want error naming the secret and the agent alternative, got %v", err)
	}

	_, _, err = (KeySource{Auth: "password"}).resolve()
	if err == nil || !strings.Contains(err.Error(), `"key" or "agent"`) {
		t.Fatalf("bad auth: got %v", err)
	}
}

func TestKeySource_AgentWithoutSocket(t *testing.T) {
	t.Setenv("SSH_AUTH_SOCK", "")
	_, _, err := (KeySource{Auth: AuthAgent}).resolve()
	if err == nil || !strings.Contains(err.Error(), "SSH_AUTH_SOCK") {
		t.Fatalf("agent without socket: got %v", err)
	}
	t.Setenv("SSH_AUTH_SOCK", filepath.Join(t.TempDir(), "nope"))
	_, _, err = (KeySource{Auth: AuthAgent}).resolve()
	if err == nil || !strings.Contains(err.Error(), "not there") {
		t.Fatalf("agent with dead socket path: got %v", err)
	}
}

func TestParsePublicKey(t *testing.T) {
	srv := sshtest.New(t)
	for _, line := range []string{srv.AuthorizedKeyLine(), srv.KnownHostsLine(), "  " + srv.AuthorizedKeyLine() + "  "} {
		key, err := ParsePublicKey(line)
		if err != nil {
			t.Fatalf("%q: %v", line, err)
		}
		if string(key.Marshal()) != string(srv.HostKey.Marshal()) {
			t.Errorf("%q parsed to a different key", line)
		}
	}
	for _, bad := range []string{"", "ssh-ed25519", "not a key at all", "ssh-ed25519 AAAA\nssh-ed25519 BBBB"} {
		if _, err := ParsePublicKey(bad); err == nil {
			t.Errorf("%q: want error", bad)
		}
	}
}

func TestClient_PinnedHostKey(t *testing.T) {
	srv := sshtest.New(t)
	_, keyPEM := sshtest.GenerateKey(t, "")

	c, err := New(Config{
		Name: "t", Host: srv.Host, Port: srv.Port, User: srv.User,
		Key:     KeySource{PrivateKey: keyPEM},
		HostKey: HostKeyPolicy{Pinned: srv.AuthorizedKeyLine()},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if err := c.Connect(context.Background()); err != nil {
		t.Fatalf("connect with pinned key: %v", err)
	}
	if !c.IsUp() {
		t.Error("IsUp = false after Connect")
	}
	if !strings.HasPrefix(c.HostKeyDescription(), "pinned ssh-ed25519 SHA256:") {
		t.Errorf("host key description = %q", c.HostKeyDescription())
	}

	// A different pinned key must be refused as a mismatch.
	other := sshtest.New(t)
	c2, err := New(Config{
		Name: "t2", Host: srv.Host, Port: srv.Port, User: srv.User,
		Key:     KeySource{PrivateKey: keyPEM},
		HostKey: HostKeyPolicy{Pinned: other.AuthorizedKeyLine()},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer c2.Close()
	err = c2.Connect(context.Background())
	if err == nil || !strings.Contains(err.Error(), "HOST KEY MISMATCH") {
		t.Fatalf("mismatched pin: want HOST KEY MISMATCH, got %v", err)
	}
}

func TestClient_KnownHosts(t *testing.T) {
	srv := sshtest.New(t)
	_, keyPEM := sshtest.GenerateKey(t, "")
	dir := t.TempDir()
	missing := filepath.Join(dir, "known_hosts")

	// No file at all: unknown host, error carries the line to paste.
	c, err := New(Config{
		Name: "t", Host: srv.Host, Port: srv.Port, User: srv.User,
		Key: KeySource{PrivateKey: keyPEM}, HostKey: HostKeyPolicy{KnownHosts: []string{missing}},
	})
	if err != nil {
		t.Fatal(err)
	}
	err = c.Connect(context.Background())
	c.Close()
	if err == nil || !strings.Contains(err.Error(), "not known") || !strings.Contains(err.Error(), missing) {
		t.Fatalf("unknown host: got %v", err)
	}
	// The message ends with the known_hosts line; it must parse and match.
	lines := strings.Split(strings.TrimSpace(err.Error()), "\n")
	pasted := lines[len(lines)-1]
	// With nothing known the client offers the library default order, so the
	// server may present either of its keys; the line must name one of them.
	_, _, key, _, _, perr := ssh.ParseKnownHosts([]byte(pasted))
	if perr != nil || !srv.HasHostKey(key) {
		t.Fatalf("pasted line %q does not parse to a server key: %v", pasted, perr)
	}

	// With the line in the file the connection succeeds.
	if err := os.WriteFile(missing, []byte(pasted+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	c, err = New(Config{
		Name: "t", Host: srv.Host, Port: srv.Port, User: srv.User,
		Key: KeySource{PrivateKey: keyPEM}, HostKey: HostKeyPolicy{KnownHosts: []string{missing}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := c.Connect(context.Background()); err != nil {
		t.Fatalf("connect with known_hosts: %v", err)
	}
	c.Close()

	// A different key for the same host is a mismatch, not an unknown host.
	other := sshtest.New(t)
	wrong := strings.Replace(other.KnownHostsLine(), "["+other.Host+"]:"+itoa(other.Port), "["+srv.Host+"]:"+itoa(srv.Port), 1)
	if err := os.WriteFile(missing, []byte(wrong+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	c, err = New(Config{
		Name: "t", Host: srv.Host, Port: srv.Port, User: srv.User,
		Key: KeySource{PrivateKey: keyPEM}, HostKey: HostKeyPolicy{KnownHosts: []string{missing}},
	})
	if err != nil {
		t.Fatal(err)
	}
	err = c.Connect(context.Background())
	c.Close()
	if err == nil || !strings.Contains(err.Error(), "HOST KEY MISMATCH") {
		t.Fatalf("changed host key: want HOST KEY MISMATCH, got %v", err)
	}
}

func TestClient_PublicKeyAuthAndReconnect(t *testing.T) {
	signer, keyPEM := sshtest.GenerateKey(t, "pw")
	srv := sshtest.New(t, sshtest.WithAuthorizedKeys(signer.PublicKey()), sshtest.WithUser("deploy"))

	c, err := New(Config{
		Name: "t", Host: srv.Host, Port: srv.Port, User: "deploy",
		Key:     KeySource{PrivateKey: keyPEM, Passphrase: "pw"},
		HostKey: HostKeyPolicy{Pinned: srv.AuthorizedKeyLine()},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()

	ctx := context.Background()
	first, err := c.Get(ctx)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	again, _ := c.Get(ctx)
	if again != first {
		t.Error("second Get returned a new client although the first is alive")
	}

	// The server drops us; the stale client must be replaced on Reconnect.
	srv.DropConnections()
	deadline := time.Now().Add(5 * time.Second)
	var probeErr error
	for time.Now().Before(deadline) {
		if _, _, probeErr = first.SendRequest("keepalive@openssh.com", true, nil); probeErr != nil {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if probeErr == nil {
		t.Fatal("stale client still answers after the server dropped the connection")
	}
	fresh, err := c.Reconnect(ctx, first)
	if err != nil {
		t.Fatalf("Reconnect: %v", err)
	}
	if fresh == first {
		t.Error("Reconnect returned the stale client")
	}
	if _, _, err := fresh.SendRequest("keepalive@openssh.com", true, nil); err != nil {
		t.Fatalf("fresh client is not usable: %v", err)
	}

	// Wrong user is refused by the server's auth callback.
	bad, err := New(Config{
		Name: "t", Host: srv.Host, Port: srv.Port, User: "nobody",
		Key:     KeySource{PrivateKey: keyPEM, Passphrase: "pw"},
		HostKey: HostKeyPolicy{Pinned: srv.AuthorizedKeyLine()},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer bad.Close()
	if err := bad.Connect(ctx); err == nil || !strings.Contains(err.Error(), "unable to authenticate") {
		t.Fatalf("wrong user: want auth failure, got %v", err)
	}
}

func TestClient_Closed(t *testing.T) {
	srv := sshtest.New(t)
	_, keyPEM := sshtest.GenerateKey(t, "")
	c, err := New(Config{
		Name: "t", Host: srv.Host, Port: srv.Port, User: srv.User,
		Key: KeySource{PrivateKey: keyPEM}, HostKey: HostKeyPolicy{Pinned: srv.AuthorizedKeyLine()},
	})
	if err != nil {
		t.Fatal(err)
	}
	c.Close()
	if _, err := c.Get(context.Background()); err == nil || !strings.Contains(err.Error(), "closed") {
		t.Fatalf("Get after Close: got %v", err)
	}
	if c.IsUp() {
		t.Error("IsUp after Close")
	}
}

func TestClient_DialTimeout(t *testing.T) {
	// 192.0.2.1 is TEST-NET-1: never routable, so the dial has to time out.
	_, keyPEM := sshtest.GenerateKey(t, "")
	c, err := New(Config{
		Name: "t", Host: "192.0.2.1", Port: 22, User: "x",
		Key: KeySource{PrivateKey: keyPEM}, HostKey: HostKeyPolicy{Insecure: true},
		Timeout: 200 * time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	start := time.Now()
	err = c.Connect(context.Background())
	if err == nil {
		t.Fatal("connect to TEST-NET-1 succeeded?")
	}
	if time.Since(start) > 3*time.Second {
		t.Errorf("dial took %s, timeout not applied", time.Since(start))
	}
}

func TestDefaultKnownHostsFiles(t *testing.T) {
	files := DefaultKnownHostsFiles("/cfg")
	if len(files) < 1 || files[0] != filepath.Join("/cfg", "known_hosts") {
		t.Fatalf("files = %v, want config dir first", files)
	}
	if len(files) == 2 && !strings.HasSuffix(files[1], filepath.Join(".ssh", "known_hosts")) {
		t.Errorf("second file = %q, want ~/.ssh/known_hosts", files[1])
	}
}

func itoa(i int) string { return strconv.Itoa(i) }

// skippedLines returns the line numbers of the warnings about skipped
// known_hosts lines among entries, in the order they were logged, and checks
// each of them: a warning of the component "ssh" that names the original file
// and carries the parser's reason, not the temporary copy.
func skippedLines(t *testing.T, entries []logging.Entry, file string) []int64 {
	t.Helper()
	var lines []int64
	for _, e := range entries {
		if e.Message != "known_hosts line skipped, the parser rejects it" {
			continue
		}
		if e.Component != "ssh" || e.Level != slog.LevelWarn {
			t.Errorf("skipped line logged as %s by %q, want a warning by \"ssh\"", e.Level, e.Component)
		}
		if path, _ := e.Attr("path"); path != file {
			t.Errorf("skipped line names %v, want the original file %s", path, file)
		}
		if reason, _ := e.Attr("err"); reason == "" || reason == nil || strings.Contains(fmt.Sprint(reason), "mux-known_hosts-") {
			t.Errorf("skipped line carries reason %q, want the parser's reason without the temporary file", reason)
		}
		line, _ := e.Attr("line")
		n, ok := line.(int64)
		if !ok {
			t.Fatalf("line attribute is %T (%v), want a number", line, line)
		}
		lines = append(lines, n)
	}
	return lines
}

// leftoverKnownHostsCopies fails the test when a temporary file of
// loadKnownHosts is still there. The test must have pointed TMPDIR at a
// directory of its own.
func leftoverKnownHostsCopies(t *testing.T) {
	t.Helper()
	matches, _ := filepath.Glob(filepath.Join(os.TempDir(), "mux-known_hosts-*"))
	if len(matches) != 0 {
		t.Errorf("temporary known_hosts files left behind: %v", matches)
	}
}

// TestClient_KnownHostsSkipsJunkLines: OpenSSH ignores a malformed known_hosts
// line; mux must not let one take every SSH connection down — and says which
// lines it skipped, whatever the library does with them by itself.
func TestClient_KnownHostsSkipsJunkLines(t *testing.T) {
	t.Setenv("TMPDIR", t.TempDir()) // the leftover check below must see only this test's copies
	srv := sshtest.New(t)
	_, keyPEM := sshtest.GenerateKey(t, "")
	file := filepath.Join(t.TempDir(), "known_hosts")
	content := "# comment\n" +
		"some.host.example: Connection timed out\n" + // an ssh error message a script appended
		strings.TrimSpace(srv.KnownHostsLine()) + " added by ops 2026-10\n" + // multi-word comment: valid for the parser, must survive
		"broken line without a key\n"
	if err := os.WriteFile(file, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	entries, restore := logging.Capture()
	defer restore()
	c, err := New(Config{
		Name: "t", Host: srv.Host, Port: srv.Port, User: srv.User,
		Key:     KeySource{PrivateKey: keyPEM},
		HostKey: HostKeyPolicy{KnownHosts: []string{file}},
	})
	if err != nil {
		t.Fatalf("New with junk lines: %v", err)
	}
	defer c.Close()
	// New reads the file once: one warning per junk line, in file order.
	if got := skippedLines(t, entries(), file); !slices.Equal(got, []int64{2, 4}) {
		t.Errorf("after New: skipped lines %v, want [2 4]: %v", got, entries())
	}

	if err := c.Connect(context.Background()); err != nil {
		t.Fatalf("connect: %v", err)
	}
	// The handshake reads the file again and reports its junk lines again.
	if got := skippedLines(t, entries(), file); !slices.Equal(got, []int64{2, 4, 2, 4}) {
		t.Errorf("after the handshake: skipped lines %v, want [2 4 2 4]: %v", got, entries())
	}
	leftoverKnownHostsCopies(t)
}

// TestClient_KnownHostsJunkOnly: a known_hosts file without one valid line is
// an empty one — the host is unknown and the error says which line to add —
// not a reason to refuse every connection.
func TestClient_KnownHostsJunkOnly(t *testing.T) {
	t.Setenv("TMPDIR", t.TempDir())
	srv := sshtest.New(t)
	_, keyPEM := sshtest.GenerateKey(t, "")
	file := filepath.Join(t.TempDir(), "known_hosts")

	connect := func(content string) (connectErr error, skipped []int64) {
		t.Helper()
		if err := os.WriteFile(file, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		entries, restore := logging.Capture()
		defer restore()
		c, err := New(Config{
			Name: "t", Host: srv.Host, Port: srv.Port, User: srv.User,
			Key:     KeySource{PrivateKey: keyPEM},
			HostKey: HostKeyPolicy{KnownHosts: []string{file}},
		})
		if err != nil {
			t.Fatalf("New with known_hosts %q: %v", content, err)
		}
		defer c.Close()
		skipped = skippedLines(t, entries(), file)
		return c.Connect(context.Background()), skipped
	}

	wantErr, skipped := connect("")
	if wantErr == nil || !strings.Contains(wantErr.Error(), "not known") || !strings.Contains(wantErr.Error(), file) {
		t.Fatalf("empty known_hosts: got %v, want the unknown host error", wantErr)
	}
	if len(skipped) != 0 {
		t.Errorf("empty known_hosts: skipped lines %v, want none", skipped)
	}

	gotErr, skipped := connect("# comment\n" +
		"some.host.example: Connection timed out\n" +
		"\n" +
		"broken line without a key\n")
	if gotErr == nil || gotErr.Error() != wantErr.Error() {
		t.Errorf("known_hosts with junk only:\n got %v\nwant %v", gotErr, wantErr)
	}
	if !slices.Equal(skipped, []int64{2, 4}) {
		t.Errorf("known_hosts with junk only: skipped lines %v at New, want [2 4]", skipped)
	}
	leftoverKnownHostsCopies(t)
}

// TestKnownHostsFilterKeepsWhatTheParserAccepts: the filter drops what the
// parser rejects and nothing else. Certificate authorities, revoked keys,
// hashed host names and CRLF line endings come through, and a known key is
// still reported with its line in the original file.
func TestKnownHostsFilterKeepsWhatTheParserAccepts(t *testing.T) {
	t.Setenv("TMPDIR", t.TempDir())
	newKey := func() ssh.Signer {
		signer, _ := sshtest.GenerateKey(t, "")
		return signer
	}
	keyText := func(key ssh.PublicKey) string {
		return strings.TrimSpace(string(ssh.MarshalAuthorizedKey(key)))
	}
	ca, otherCA := newKey(), newKey()
	revoked, hashed, plain, stranger := newKey().PublicKey(), newKey().PublicKey(), newKey().PublicKey(), newKey().PublicKey()

	file := filepath.Join(t.TempDir(), "known_hosts")
	content := strings.Join([]string{
		/*  1 */ "# comment",
		/*  2 */ "some.host.example: Connection timed out",
		/*  3 */ "@cert-authority *.ca.example " + keyText(ca.PublicKey()),
		/*  4 */ "@revoked * " + keyText(revoked),
		/*  5 */ knownhosts.HashHostname("hashed.example") + " " + keyText(hashed),
		/*  6 */ "@no-such-marker marker.example " + keyText(plain),
		/*  7 */ "plain.example " + keyText(plain) + " with a comment\r", // CRLF line ending
		/*  8 */ "revoked.example " + keyText(revoked),
		/*  9 */ "long.example " + strings.Repeat("A", 70_000), // longer than the parser reads
		/* 10 */ " \t\r",
		/* 11 */ "",
	}, "\n")
	if err := os.WriteFile(file, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}

	entries, restore := logging.Capture()
	defer restore()
	verifier, err := HostKeyPolicy{KnownHosts: []string{file}}.Verifier()
	if err != nil {
		t.Fatalf("Verifier: %v", err)
	}
	if got := skippedLines(t, entries(), file); !slices.Equal(got, []int64{2, 6, 9}) {
		t.Errorf("skipped lines %v, want [2 6 9]: %v", got, entries())
	}
	leftoverKnownHostsCopies(t)

	remote := &net.TCPAddr{IP: net.IPv4(192, 0, 2, 7), Port: 22}
	check := func(host string, key ssh.PublicKey) error {
		return verifier.Callback(host+":22", remote, key)
	}

	if err := check("hashed.example", hashed); err != nil {
		t.Errorf("host known by a hashed name: %v", err)
	}
	if algos := verifier.Algorithms("hashed.example:22"); len(algos) == 0 || algos[0] != ssh.KeyAlgoED25519 {
		t.Errorf("host known by a hashed name: algorithms %v, want ssh-ed25519 first", algos)
	}
	if err := check("plain.example", plain); err != nil {
		t.Errorf("host on a line with a CRLF ending: %v", err)
	}
	if err := check("marker.example", plain); err == nil || !strings.Contains(err.Error(), "not known") {
		t.Errorf("host on a line with an unknown marker: got %v, want it unknown", err)
	}

	var revokedErr *knownhosts.RevokedError
	if err := check("revoked.example", revoked); !errors.As(err, &revokedErr) {
		t.Errorf("revoked key: got %v, want a RevokedError", err)
	}

	hostCert := func(authority ssh.Signer) *ssh.Certificate {
		cert := &ssh.Certificate{
			Key:             newKey().PublicKey(),
			CertType:        ssh.HostCert,
			KeyId:           "node",
			ValidPrincipals: []string{"node.ca.example"},
			ValidBefore:     ssh.CertTimeInfinity,
		}
		if err := cert.SignCert(rand.Reader, authority); err != nil {
			t.Fatalf("sign host certificate: %v", err)
		}
		return cert
	}
	if err := check("node.ca.example", hostCert(ca)); err != nil {
		t.Errorf("certificate of the listed authority: %v", err)
	}
	if err := check("node.ca.example", hostCert(otherCA)); err == nil {
		t.Error("certificate of an authority that is not listed was accepted")
	}

	// Line 7 of the original, although two lines before it were blanked.
	err = check("plain.example", stranger)
	if err == nil || !strings.Contains(err.Error(), "HOST KEY MISMATCH") || !strings.Contains(err.Error(), fmt.Sprintf("(%s:7)", file)) {
		t.Errorf("changed host key: got %v, want HOST KEY MISMATCH naming %s:7", err, file)
	}
}

// TestKnownHostsUnreadableFile: a file that exists and cannot be read is an
// error, not an empty file.
func TestKnownHostsUnreadableFile(t *testing.T) {
	dir := t.TempDir() // a directory: present, and not readable as a file
	_, err := HostKeyPolicy{KnownHosts: []string{dir}}.Verifier()
	if err == nil || !strings.Contains(err.Error(), "read known_hosts "+dir) {
		t.Fatalf("got %v, want the read error naming %s", err, dir)
	}
}

// A line the parser cannot read is skipped — unless it revokes a key. Without
// that line the key it names would be trusted again, so the file is refused
// as a whole, the way it was before lines were judged one by one.
func TestKnownHostsRevokedLineThatCannotBeReadRefusesTheFile(t *testing.T) {
	key := "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIOMqqnkVzrm0SdG6UOoqKLsabgH5C9okWi0dh2l9GKJl"
	for name, revoked := range map[string]string{
		"over-long": "@revoked * " + key + " " + strings.Repeat("c", 70*1024),
		"malformed": "@revoked * not-a-key",
	} {
		file := filepath.Join(t.TempDir(), "known_hosts")
		content := "example.org " + key + "\n" + revoked + "\n"
		if err := os.WriteFile(file, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		_, err := HostKeyPolicy{KnownHosts: []string{file}}.Verifier()
		if err == nil || !strings.Contains(err.Error(), "@revoked") {
			t.Errorf("%s: got %v, want the file refused for its @revoked line", name, err)
		}
	}
	// A revoked line that can be read is the parser's business, as before.
	file := filepath.Join(t.TempDir(), "known_hosts")
	if err := os.WriteFile(file, []byte("@revoked * "+key+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := (HostKeyPolicy{KnownHosts: []string{file}}).Verifier(); err != nil {
		t.Errorf("a well-formed @revoked line was refused: %v", err)
	}
}

// TestKnownHostsReason: the reason for a skipped line is the same text for
// both forms of the library's error, and never names the temporary file.
func TestKnownHostsReason(t *testing.T) {
	for _, file := range []string{"/tmp/mux-known_hosts-123", `C:\Users\x\AppData\Local\Temp\mux-known_hosts-123`} {
		for msg, want := range map[string]string{
			"knownhosts: " + file + ":1: knownhosts: missing host pattern":                            "knownhosts: missing host pattern",
			"knownhosts: " + file + ": no valid entries, line 1: knownhosts: missing host pattern":    "knownhosts: missing host pattern",
			"knownhosts: " + file + ": no valid entries, line 1: illegal base64 data at input byte 4": "illegal base64 data at input byte 4",
			"knownhosts: " + file + ": some future wording":                                           "some future wording",
			"bufio.Scanner: token too long":                                                           "bufio.Scanner: token too long",
		} {
			if got := knownHostsReason(msg, file); got != want {
				t.Errorf("knownHostsReason(%q) = %q, want %q", msg, got, want)
			}
		}
	}
}

// TestHostKeyAlgorithms: a host known by its Ed25519 key must negotiate that
// key although the library's default order lists Ed25519 after ECDSA and the
// server also holds an ECDSA key. Pinned keys get the same treatment.
func TestHostKeyAlgorithms(t *testing.T) {
	srv := sshtest.New(t)
	_, keyPEM := sshtest.GenerateKey(t, "")

	// Library default: the server's ECDSA key, which known_hosts does not
	// have, is asked for before its Ed25519 key, which known_hosts has.
	algos := ssh.SupportedAlgorithms().HostKeys
	if ecdsa, ed := slices.Index(algos, ssh.KeyAlgoECDSA256), slices.Index(algos, ssh.KeyAlgoED25519); ecdsa < 0 || ed < ecdsa {
		t.Skipf("library default order changed (%v); the scenario no longer applies", algos)
	}

	file := filepath.Join(t.TempDir(), "known_hosts")
	if err := os.WriteFile(file, []byte(srv.KnownHostsLine()+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	c, err := New(Config{
		Name: "t", Host: srv.Host, Port: srv.Port, User: srv.User,
		Key: KeySource{PrivateKey: keyPEM}, HostKey: HostKeyPolicy{KnownHosts: []string{file}},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if algos := c.HostKeyAlgorithms(); len(algos) == 0 || algos[0] != ssh.KeyAlgoED25519 {
		t.Fatalf("algorithms = %v, want ssh-ed25519 first", algos)
	}
	if err := c.Connect(context.Background()); err != nil {
		t.Fatalf("connect to a host known by its ed25519 key: %v", err)
	}

	// Unknown host: nothing known, library default (nil).
	c2, err := New(Config{
		Name: "t", Host: "203.0.113.5", Port: 22, User: "x",
		Key: KeySource{PrivateKey: keyPEM}, HostKey: HostKeyPolicy{KnownHosts: []string{file}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if algos := c2.HostKeyAlgorithms(); algos != nil {
		t.Errorf("unknown host: algorithms = %v, want nil", algos)
	}

	// RSA known key expands to the rsa-sha2 algorithms, ahead of the defaults.
	got := preferAlgorithms([]string{ssh.KeyAlgoRSA})
	if got[0] != ssh.KeyAlgoRSASHA512 || got[1] != ssh.KeyAlgoRSASHA256 || got[2] != ssh.KeyAlgoRSA {
		t.Errorf("rsa preference = %v", got[:3])
	}
	if len(got) != len(ssh.SupportedAlgorithms().HostKeys)+1 {
		// ssh-rsa itself is not in the defaults; everything else must be
		// deduplicated.
		t.Errorf("preferAlgorithms produced duplicates or dropped entries: %v", got)
	}
}

// TestClient_KeepaliveTrustsTraffic: a server that never answers keepalives
// but keeps delivering channel data is slow, not dead. Once the data stops,
// the unanswered probe marks the connection dead.
func TestClient_KeepaliveTrustsTraffic(t *testing.T) {
	const keepaliveInterval = 150 * time.Millisecond
	srv := sshtest.New(t, sshtest.WithoutKeepaliveReplies())
	_, keyPEM := sshtest.GenerateKey(t, "")

	// An echo listener the tunnel path forwards to; its bytes count as traffic.
	echo, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer echo.Close()
	go func() {
		for {
			conn, err := echo.Accept()
			if err != nil {
				return
			}
			go func() { io.Copy(conn, conn); conn.Close() }()
		}
	}()

	c, err := New(Config{
		Name: "t", Host: srv.Host, Port: srv.Port, User: srv.User,
		Key: KeySource{PrivateKey: keyPEM}, HostKey: HostKeyPolicy{Pinned: srv.AuthorizedKeyLine()},
		KeepaliveInterval: keepaliveInterval,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	conn, err := c.DialContext(context.Background(), "tcp", echo.Addr().String())
	if err != nil {
		t.Fatalf("dial through: %v", err)
	}
	defer conn.Close()

	// Keep traffic flowing for several keepalive intervals.
	deadline := time.Now().Add(6 * keepaliveInterval)
	buf := make([]byte, 4)
	for time.Now().Before(deadline) {
		if _, err := conn.Write([]byte("ping")); err != nil {
			t.Fatalf("write during traffic: %v", err)
		}
		if _, err := io.ReadFull(conn, buf); err != nil {
			t.Fatalf("read during traffic: %v", err)
		}
		time.Sleep(keepaliveInterval / 3)
	}
	if !c.IsUp() {
		t.Fatal("connection marked dead although data kept arriving")
	}

	// Silence: the next unanswered probe must mark it dead.
	deadline = time.Now().Add(10 * keepaliveInterval)
	for c.IsUp() && time.Now().Before(deadline) {
		time.Sleep(keepaliveInterval / 3)
	}
	if c.IsUp() {
		t.Fatal("idle connection with unanswered keepalives was never marked dead")
	}
}

// TestClient_AgentAuth signs through an in-process ssh-agent: the key never
// enters the client, and the agent socket is closed once the handshake is over.
func TestClient_AgentAuth(t *testing.T) {
	keyring := agent.NewKeyring()
	authSigner, authPEM := sshtest.GenerateKey(t, "")
	srv2 := sshtest.New(t, sshtest.WithAuthorizedKeys(authSigner.PublicKey()), sshtest.WithUser("deploy"))
	rawKey, err := ssh.ParseRawPrivateKey([]byte(authPEM))
	if err != nil {
		t.Fatal(err)
	}
	if err := keyring.Add(agent.AddedKey{PrivateKey: rawKey, Comment: "test"}); err != nil {
		t.Fatal(err)
	}
	sock := filepath.Join(t.TempDir(), "agent.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	var served atomic.Int32
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			served.Add(1)
			go func() { agent.ServeAgent(keyring, conn); conn.Close() }()
		}
	}()
	t.Setenv("SSH_AUTH_SOCK", sock)

	c, err := New(Config{
		Name: "t", Host: srv2.Host, Port: srv2.Port, User: "deploy",
		Key:     KeySource{Auth: AuthAgent},
		HostKey: HostKeyPolicy{Pinned: srv2.AuthorizedKeyLine()},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if c.AuthDescription() != "ssh-agent" {
		t.Errorf("auth description = %q", c.AuthDescription())
	}
	if err := c.Connect(context.Background()); err != nil {
		t.Fatalf("connect via agent: %v", err)
	}
	if served.Load() != 1 {
		t.Errorf("agent served %d connections, want 1 per handshake", served.Load())
	}
}

// TestClient_HandshakeTimeoutThroughDialer: a transport that accepts the TCP
// connection but never speaks SSH, and that rejects socket deadlines the way
// a tunnel channel does, must still be bounded by the handshake timeout.
func TestClient_HandshakeTimeoutThroughDialer(t *testing.T) {
	_, keyPEM := sshtest.GenerateKey(t, "")
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			// Hold the connection open and say nothing.
			go func() { io.Copy(io.Discard, conn) }()
		}
	}()

	c, err := New(Config{
		Name: "t", Host: "127.0.0.1", Port: ln.Addr().(*net.TCPAddr).Port, User: "x",
		Key: KeySource{PrivateKey: keyPEM}, HostKey: HostKeyPolicy{Insecure: true},
		Dialer:  noDeadlineDialer{},
		Timeout: 300 * time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	start := time.Now()
	err = c.Connect(context.Background())
	if err == nil {
		t.Fatal("handshake against a silent peer succeeded?")
	}
	if !strings.Contains(err.Error(), "did not complete within") {
		t.Errorf("error = %v, want the handshake timeout", err)
	}
	if time.Since(start) > 3*time.Second {
		t.Errorf("handshake took %s, not bounded", time.Since(start))
	}
}

// noDeadlineDialer dials directly but hands out connections that refuse
// deadlines, like the channel a tunnel returns.
type noDeadlineDialer struct{}

func (noDeadlineDialer) DialContext(ctx context.Context, network, address string) (net.Conn, error) {
	var d net.Dialer
	conn, err := d.DialContext(ctx, network, address)
	if err != nil {
		return nil, err
	}
	return noDeadlineConn{conn}, nil
}

type noDeadlineConn struct{ net.Conn }

func (noDeadlineConn) SetDeadline(time.Time) error      { return errors.New("deadline not supported") }
func (noDeadlineConn) SetReadDeadline(time.Time) error  { return errors.New("deadline not supported") }
func (noDeadlineConn) SetWriteDeadline(time.Time) error { return errors.New("deadline not supported") }

// TestClient_DialRefusedKeepsConnection: a forwarded dial the server refuses
// (target port closed) is an error for that dial only — the SSH connection
// stays, so other forwarded connections on it are not cut.
func TestClient_DialRefusedKeepsConnection(t *testing.T) {
	srv := sshtest.New(t)
	_, keyPEM := sshtest.GenerateKey(t, "")
	c, err := New(Config{
		Name: "t", Host: srv.Host, Port: srv.Port, User: srv.User,
		Key: KeySource{PrivateKey: keyPEM}, HostKey: HostKeyPolicy{Pinned: srv.AuthorizedKeyLine()},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	ctx := context.Background()
	first, err := c.Get(ctx)
	if err != nil {
		t.Fatal(err)
	}
	// A port nothing listens on.
	closed, _ := net.Listen("tcp", "127.0.0.1:0")
	addr := closed.Addr().String()
	closed.Close()
	if _, err := c.DialContext(ctx, "tcp", addr); err == nil {
		t.Fatal("dial to a closed port succeeded?")
	}
	if cur, _ := c.Get(ctx); cur != first {
		t.Error("a refused forwarded dial replaced the SSH connection")
	}

	for _, tc := range []struct {
		err  error
		want bool
	}{
		{&ssh.OpenChannelError{Reason: ssh.ConnectionFailed, Message: "connect failed"}, false},
		{&ssh.ExitError{}, false},
		{io.EOF, true},
		{net.ErrClosed, true},
		{errors.New("ssh: unexpected packet in response to channel open"), true},
		{errors.New("ssh: subsystem request failed"), false},
		{nil, false},
	} {
		if got := IsTransportError(tc.err); got != tc.want {
			t.Errorf("IsTransportError(%v) = %v, want %v", tc.err, got, tc.want)
		}
	}
}

// A revocation written while mux runs counts at the next handshake — also
// when the same edit left a @revoked line behind that cannot be read. The
// files as they were at the start know nothing of it and are not what
// decides then.
func TestARevocationAfterTheStartIsNotLostToAnUnreadableOne(t *testing.T) {
	srv := sshtest.New(t)
	_, keyPEM := sshtest.GenerateKey(t, "")
	file := filepath.Join(t.TempDir(), "known_hosts")
	if err := os.WriteFile(file, []byte(srv.KnownHostsLine()+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	c, err := New(Config{
		Name: "t", Host: srv.Host, Port: srv.Port, User: srv.User,
		Key: KeySource{PrivateKey: keyPEM}, HostKey: HostKeyPolicy{KnownHosts: []string{file}},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()

	_, _, key, _, _, err := ssh.ParseKnownHosts([]byte(srv.KnownHostsLine()))
	if err != nil {
		t.Fatal(err)
	}
	revocation := "@revoked * " + strings.TrimSpace(string(ssh.MarshalAuthorizedKey(key)))
	content := srv.KnownHostsLine() + "\n" + revocation + "\n@revoked * not-a-key\n"
	if err := os.WriteFile(file, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := c.Connect(context.Background()); err == nil || !errors.Is(err, ErrRevocationUnreadable) {
		t.Fatalf("connect = %v, want the handshake refused for the unreadable @revoked line", err)
	}
}

// A revocation of a key type this build cannot use stops nothing any more:
// it is skipped, and the rest of the file is used.
func TestARevokedKeyOfAnUnsupportedTypeDoesNotRefuseTheFile(t *testing.T) {
	key := "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIOMqqnkVzrm0SdG6UOoqKLsabgH5C9okWi0dh2l9GKJl"
	file := filepath.Join(t.TempDir(), "known_hosts")
	content := "example.org " + key + "\n@revoked * ssh-dss AAAAB3NzaC1kc3MAAACBAJ\n"
	if err := os.WriteFile(file, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := (HostKeyPolicy{KnownHosts: []string{file}}).Verifier(); err != nil {
		t.Errorf("the file was refused: %v", err)
	}
	// What it does not cover: an unreadable revocation of a type in use.
	if revokesUnsupportedKey("@revoked * ssh-ed25519 broken") || revokesUnsupportedKey("@revoked ssh-dss") {
		t.Error("a line that is not a DSA revocation was taken for one")
	}
}
