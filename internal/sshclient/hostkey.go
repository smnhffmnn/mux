package sshclient

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/knownhosts"

	"github.com/smnhffmnn/mux/internal/logging"
)

// HostKeyPolicy decides which server key is accepted. Exactly one of the
// three applies, in this order: a pinned key, the known_hosts files, or —
// for tunnels that opted in — nothing.
type HostKeyPolicy struct {
	// Pinned is one public key in authorized_keys form ("ssh-ed25519 AAAA…
	// comment") or as a known_hosts line. When set, only this key is accepted
	// and the files are not consulted. A provisioning server that knows its
	// hosts delivers the key here.
	Pinned string
	// KnownHosts lists the files consulted when Pinned is empty. Files that
	// do not exist are skipped; when none exists, every host is unknown and
	// the error says which line to add where.
	KnownHosts []string
	// Insecure accepts any key. Kept for the tunnel's insecure_host_key flag;
	// the connection type has no way to set it.
	Insecure bool
}

// DefaultKnownHostsFiles returns the files mux consults: its own
// known_hosts in the config directory first (the one provisioning and
// containers can manage), then the user's ~/.ssh/known_hosts.
func DefaultKnownHostsFiles(configDir string) []string {
	var files []string
	if configDir != "" {
		files = append(files, filepath.Join(configDir, "known_hosts"))
	}
	if home, err := os.UserHomeDir(); err == nil {
		files = append(files, filepath.Join(home, ".ssh", "known_hosts"))
	}
	return files
}

// ParsePublicKey reads a host key as written in authorized_keys
// ("ssh-ed25519 AAAA… comment") or in known_hosts ("host ssh-ed25519 AAAA…").
// Used to validate a host_key value where it is entered.
func ParsePublicKey(line string) (ssh.PublicKey, error) {
	line = strings.TrimSpace(line)
	if line == "" {
		return nil, errors.New("empty host key")
	}
	if strings.ContainsAny(line, "\r\n") {
		return nil, errors.New("host_key must be a single line")
	}
	if key, _, _, _, err := ssh.ParseAuthorizedKey([]byte(line)); err == nil {
		return key, nil
	}
	if _, _, key, _, _, err := ssh.ParseKnownHosts([]byte(line)); err == nil {
		return key, nil
	}
	return nil, fmt.Errorf("host_key is neither an authorized_keys line (\"ssh-ed25519 AAAA…\") nor a known_hosts line")
}

// HostKeyVerifier is a policy resolved for use: the callback that checks the
// server's key, a description for logs ("pinned ssh-ed25519 SHA256:…",
// "known_hosts: /a, /b"), and the host key algorithms to offer.
type HostKeyVerifier struct {
	Callback    ssh.HostKeyCallback
	Description string
	// Algorithms returns the host key algorithms to offer when connecting to
	// addr (host:port): the algorithms of the keys already known for the host
	// first, then the library defaults. nil when nothing is known.
	//
	// This is what OpenSSH does, and without it a known host fails as a
	// mismatch: a server usually holds an RSA, an ECDSA and an Ed25519 key and
	// presents whichever the client lists first. x/crypto lists Ed25519 after
	// RSA and ECDSA, while OpenSSH clients prefer it — so a typical
	// ~/.ssh/known_hosts has the Ed25519 key, and a client that does not ask
	// for it first is shown ECDSA.
	Algorithms func(addr string) []string
}

// Verifier resolves the policy. It validates a pinned key and parses the
// known_hosts files once.
func (p HostKeyPolicy) Verifier() (*HostKeyVerifier, error) {
	if strings.TrimSpace(p.Pinned) != "" {
		pinned, err := ParsePublicKey(p.Pinned)
		if err != nil {
			return nil, err
		}
		want := pinned.Marshal()
		fp := ssh.FingerprintSHA256(pinned)
		cb := func(hostname string, remote net.Addr, key ssh.PublicKey) error {
			if bytes.Equal(key.Marshal(), want) {
				return nil
			}
			return fmt.Errorf("HOST KEY MISMATCH for %s: the server presented %s %s, the connection pins %s %s — refusing (a reinstalled host needs a new host_key; anything else is a man-in-the-middle)",
				hostname, key.Type(), ssh.FingerprintSHA256(key), pinned.Type(), fp)
		}
		return &HostKeyVerifier{
			Callback:    cb,
			Description: fmt.Sprintf("pinned %s %s", pinned.Type(), fp),
			Algorithms:  func(string) []string { return preferAlgorithms([]string{pinned.Type()}) },
		}, nil
	}

	if p.Insecure {
		return &HostKeyVerifier{Callback: ssh.InsecureIgnoreHostKey(), Description: "host key verification disabled"}, nil
	}

	var existing []string
	for _, f := range p.KnownHosts {
		if f == "" {
			continue
		}
		if _, err := os.Stat(f); err == nil {
			existing = append(existing, f)
		}
	}
	desc := "known_hosts: " + strings.Join(p.KnownHosts, ", ")
	if len(existing) == 0 {
		// Nothing to check against: every host is unknown. Not an error at
		// construction — the message at connect time carries the line to add.
		files := p.KnownHosts
		cb := func(hostname string, remote net.Addr, key ssh.PublicKey) error {
			return unknownHostError(hostname, key, files)
		}
		return &HostKeyVerifier{Callback: cb, Description: desc + " (none present)"}, nil
	}

	inner, origin, err := loadKnownHosts(existing)
	if err != nil {
		return nil, err
	}
	cb := func(hostname string, remote net.Addr, key ssh.PublicKey) error {
		err := inner(hostname, remote, key)
		if err == nil {
			return nil
		}
		var ke *knownhosts.KeyError
		if !errors.As(err, &ke) {
			return err
		}
		if len(ke.Want) == 0 {
			return unknownHostError(hostname, key, p.KnownHosts)
		}
		var known []string
		for _, w := range ke.Want {
			file := w.Filename
			if orig, ok := origin[file]; ok {
				file = orig
			}
			known = append(known, fmt.Sprintf("%s %s (%s:%d)", w.Key.Type(), ssh.FingerprintSHA256(w.Key), file, w.Line))
		}
		return fmt.Errorf("HOST KEY MISMATCH for %s: the server presented %s %s, known_hosts has %s — refusing (a reinstalled host needs its old line removed; anything else is a man-in-the-middle)",
			hostname, key.Type(), ssh.FingerprintSHA256(key), strings.Join(known, "; "))
	}
	return &HostKeyVerifier{
		Callback:    cb,
		Description: desc,
		Algorithms:  func(addr string) []string { return knownAlgorithms(inner, addr) },
	}, nil
}

// knownAlgorithms asks the knownhosts database which keys it holds for addr.
// The database has no lookup API, but its callback reports the keys it
// expected in KeyError.Want when a key does not match — so probing it with a
// throwaway key yields exactly the list. No match: nothing known, nil.
func knownAlgorithms(cb ssh.HostKeyCallback, addr string) []string {
	probe := probeKey()
	if probe == nil {
		return nil // library default order; verification is unaffected
	}
	err := cb(addr, probeAddr(addr), probe)
	var ke *knownhosts.KeyError
	if !errors.As(err, &ke) || len(ke.Want) == 0 {
		return nil
	}
	var types []string
	for _, w := range ke.Want {
		types = append(types, w.Key.Type())
	}
	return preferAlgorithms(types)
}

// preferAlgorithms orders the host key algorithms to offer: the ones for the
// known key types first (an ssh-rsa key is usable through the rsa-sha2
// signature algorithms as well), then the library's defaults, so an unknown
// or re-keyed host still negotiates and is then reported as a mismatch.
func preferAlgorithms(knownTypes []string) []string {
	var out []string
	seen := make(map[string]bool)
	add := func(a string) {
		if !seen[a] {
			seen[a] = true
			out = append(out, a)
		}
	}
	for _, t := range knownTypes {
		switch t {
		case ssh.KeyAlgoRSA:
			add(ssh.KeyAlgoRSASHA512)
			add(ssh.KeyAlgoRSASHA256)
			add(ssh.KeyAlgoRSA)
		default:
			add(t)
		}
	}
	for _, a := range ssh.SupportedAlgorithms().HostKeys {
		add(a)
	}
	return out
}

// probeAddr satisfies the net.Addr the knownhosts callback splits into host
// and port.
type probeAddr string

func (a probeAddr) Network() string { return "tcp" }
func (a probeAddr) String() string  { return string(a) }

var (
	probeKeyOnce sync.Once
	probeKeyVal  ssh.PublicKey
)

// probeKey is a throwaway key no known_hosts file contains, used to make the
// knownhosts callback reveal what it does contain for a host. nil when the
// key could not be generated — then callers keep the library's default order.
func probeKey() ssh.PublicKey {
	probeKeyOnce.Do(func() {
		pub, _, err := ed25519.GenerateKey(rand.Reader)
		if err != nil {
			return
		}
		if key, err := ssh.NewPublicKey(pub); err == nil {
			probeKeyVal = key
		}
	})
	return probeKeyVal
}

// loadKnownHosts builds the knownhosts callback from files, skipping lines the
// parser rejects. OpenSSH ignores a malformed line, and a user's
// ~/.ssh/known_hosts does accumulate junk (an ssh error message appended by a
// script, say). One bad line must not take every SSH connection down with it,
// and it must not disappear without a trace either: each skipped line is
// logged as a warning.
//
// x/crypto's knownhosts.New cannot be handed such a file, because what it does
// with it depends on its version: up to v0.55 at least it refuses the whole
// file at the first bad line, v0.59 skips bad lines without a word and refuses
// only a file that holds nothing else. So mux filters before the library sees
// the file: every line that is neither blank nor a comment is judged on its
// own, and the library gets a temporary copy that holds the accepted lines.
//
// The judge is knownhosts.New itself, not a pre-parser of mux's own: the line
// goes into a temporary file by itself, and for a file of one line every
// version agrees — an error exactly when the verifying parser refuses the
// line. So a line is dropped exactly when that parser would have refused it:
// a trailing multi-word comment, which it accepts, stays, and so do the
// @cert-authority and @revoked markers and hashed host names. A file without
// any valid line loads as empty: every host is unknown.
//
// A rejected line is blanked in the copy rather than deleted, which keeps the
// line numbers aligned with the original for mismatch reports; origin maps the
// temporary names back for those reports. The temporary files are gone when
// loadKnownHosts returns: the library keeps what it parsed in memory.
func loadKnownHosts(files []string) (ssh.HostKeyCallback, map[string]string, error) {
	origin := make(map[string]string, len(files))
	var tmpFiles []string
	defer func() {
		for _, f := range tmpFiles {
			os.Remove(f)
		}
	}()
	newTmp := func() (string, error) {
		tmp, err := os.CreateTemp("", "mux-known_hosts-*")
		if err != nil {
			return "", err
		}
		tmp.Close()
		tmpFiles = append(tmpFiles, tmp.Name())
		return tmp.Name(), nil
	}

	// scratch holds the one line that is being judged; it is created when the
	// first line needs judging that has no verdict yet.
	var scratch string
	judge := func(line string) (reason, err error) {
		if reason, ok := knownHostsVerdicts.get(line); ok {
			return reason, nil
		}
		if scratch == "" {
			if scratch, err = newTmp(); err != nil {
				return nil, err
			}
		}
		if reason, err = judgeKnownHostsLine(scratch, line); err != nil {
			return nil, err
		}
		knownHostsVerdicts.put(line, reason)
		return reason, nil
	}

	// Every file goes through a temporary copy, whether a line had to be
	// blanked or not: one way to load a file, not two.
	var load []string
	for _, file := range files {
		data, err := os.ReadFile(file)
		if err != nil {
			return nil, nil, fmt.Errorf("read known_hosts %s: %w", file, err)
		}
		lines := strings.Split(string(data), "\n")
		for i, line := range lines {
			if knownHostsLineIsEmpty(line) {
				continue
			}
			reason, err := judge(line)
			if err != nil {
				return nil, nil, fmt.Errorf("prepare known_hosts %s: %w", file, err)
			}
			if reason == nil {
				continue
			}
			// A line that revokes a key says which key must not be trusted.
			// Leaving it out would trust that key again: the file is then
			// not usable, as it was not before lines were judged one by one.
			if strings.HasPrefix(strings.TrimSpace(line), "@revoked") && !revokesUnsupportedKey(line) {
				return nil, nil, fmt.Errorf("%w: known_hosts %s, line %d (%v) — its key would be trusted without it", ErrRevocationUnreadable, file, i+1, reason)
			}
			logger.Warn("known_hosts line skipped, the parser rejects it", "path", file, "line", i+1, logging.Err(reason))
			lines[i] = ""
		}
		tmp, err := newTmp()
		if err == nil {
			err = os.WriteFile(tmp, []byte(strings.Join(lines, "\n")), 0o600)
		}
		if err != nil {
			return nil, nil, fmt.Errorf("prepare known_hosts %s: %w", file, err)
		}
		origin[tmp] = file
		load = append(load, tmp)
	}

	cb, err := knownhosts.New(load...)
	if err != nil {
		// Every line left in the copies has passed the parser on its own, so
		// this is the copy that could not be read back.
		msg := err.Error()
		for t, o := range origin {
			msg = strings.ReplaceAll(msg, t, o)
		}
		return nil, nil, fmt.Errorf("parse known_hosts: %s", msg)
	}
	return cb, origin, nil
}

// knownHostsLineIsEmpty reports whether line is blank or a comment, the way
// the knownhosts parser decides it: after the carriage return of a CRLF line
// ending, only space and tab count as whitespace. Such a line never reaches
// the parser and needs no judging.
func knownHostsLineIsEmpty(line string) bool {
	line = strings.Trim(strings.TrimSuffix(line, "\r"), " \t")
	return line == "" || line[0] == '#'
}

// knownHostsVerdicts remembers what the parser said about a line: nil for an
// accepted one, its objection for a rejected one. The verdict depends on
// nothing but the line, and the files are read again at every handshake of
// every connection; without the memory each read would cost a file write per
// line. Skipped lines are logged at every read all the same.
var knownHostsVerdicts = lineVerdicts{max: 1 << 14}

// lineVerdicts is a bounded memory of verdicts by line. When it is full it
// starts over, which costs judging the lines in use once more.
type lineVerdicts struct {
	mu  sync.Mutex // guards m
	m   map[string]error
	max int
}

func (v *lineVerdicts) get(line string) (reason error, ok bool) {
	v.mu.Lock()
	defer v.mu.Unlock()
	reason, ok = v.m[line]
	return reason, ok
}

func (v *lineVerdicts) put(line string, reason error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.m == nil || len(v.m) >= v.max {
		v.m = make(map[string]error)
	}
	v.m[line] = reason
}

// judgeKnownHostsLine asks knownhosts.New whether it accepts line, by handing
// it the file scratch with nothing but that line in it. reason is nil for an
// accepted line and the parser's objection for a rejected one — which includes
// a line longer than the parser reads. err reports that the question could not
// be asked: scratch could not be written or opened.
func judgeKnownHostsLine(scratch, line string) (reason, err error) {
	if err := os.WriteFile(scratch, []byte(line), 0o600); err != nil {
		return nil, err
	}
	_, perr := knownhosts.New(scratch)
	if perr == nil {
		return nil, nil
	}
	// The library returns a file error as it got it and builds a parse error
	// from text, so the type tells the two apart.
	var pathErr *fs.PathError
	if errors.As(perr, &pathErr) {
		return nil, perr
	}
	return errors.New(knownHostsReason(perr.Error(), scratch)), nil
}

// knownHostsReason reduces the error knownhosts.New returns for the one-line
// file to the parser's reason, without the name of the temporary file. The
// error reads "knownhosts: <file>:1: <reason>" or, from the versions that skip
// bad lines, "knownhosts: <file>: no valid entries, line 1: <reason>".
func knownHostsReason(msg, file string) string {
	idx := strings.Index(msg, file)
	if idx < 0 {
		return msg
	}
	rest := msg[idx+len(file):]
	for _, prefix := range []string{": no valid entries, line 1: ", ":1: "} {
		if reason, ok := strings.CutPrefix(rest, prefix); ok {
			return reason
		}
	}
	return strings.TrimLeft(rest, ": ")
}

// unknownHostError is the error for a host no file knows. It carries the
// known_hosts line verbatim, so trusting the host is a paste, not a
// transcription of a fingerprint.
func unknownHostError(hostname string, key ssh.PublicKey, files []string) error {
	line := knownhosts.Line([]string{knownhosts.Normalize(hostname)}, key)
	return fmt.Errorf("host key of %s is not known (%s %s). Checked: %s. To trust this host, add the line below to the first of those files (an ssh connection can pin it with host_key instead); the next attempt re-reads them:\n%s",
		hostname, key.Type(), ssh.FingerprintSHA256(key), strings.Join(nonEmpty(files), ", "), line)
}

func nonEmpty(in []string) []string {
	var out []string
	for _, s := range in {
		if s != "" {
			out = append(out, s)
		}
	}
	if len(out) == 0 {
		return []string{"(no known_hosts files configured)"}
	}
	return out
}

// ErrRevocationUnreadable marks a known_hosts file with a @revoked line the
// parser cannot read. Such a file is not used, at the start and at any
// handshake after it: nobody can say which key the line was meant to stop.
var ErrRevocationUnreadable = errors.New("a @revoked line cannot be read")

// revokesUnsupportedKey reports whether a @revoked line names a key of a
// type this build cannot use at all. No server can present such a key — the
// handshake fails before the key is looked at —, so the line has nothing
// left to stop and is skipped like any other the parser rejects.
func revokesUnsupportedKey(line string) bool {
	fields := strings.Fields(line)
	return len(fields) >= 4 && fields[0] == "@revoked" && fields[2] == "ssh-dss"
}
