package vm

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/iotest"
	"time"

	"golang.org/x/crypto/ssh"
)

// execHandler serves one exec request on a fakeSSHD. cmd is the command line
// the client sent and stdin is the client's input to it; exit sends the status
// the client reports, or, given -n, reports the command killed by signal n.
// Returning closes the session, so a handler that returns without calling
// exit is a command that ended with no status.
type execHandler func(cmd string, stdin io.Reader, stdout, stderr io.Writer, exit func(status int))

// fakeSSHD is an SSH server standing in for a guest's sshd. It lets root log
// in with one authorized key, refuses every request but exec, and has an
// ed25519 host key of its own.
type fakeSSHD struct {
	addr    string
	hostKey ssh.PublicKey
}

// startFakeSSHD serves on addr, "127.0.0.1:0" for any free port, and hands
// each exec request to handle in a goroutine of its own; a nil handle refuses
// exec too. It stops when the test ends, closing its connections and waiting
// for every handler to return, so a handler must return once its input ends.
func startFakeSSHD(t *testing.T, addr, authorizedKey string, handle execHandler) *fakeSSHD {
	t.Helper()
	return startFakeSSHDWithKey(t, addr, authorizedKey, newHostKey(t), handle)
}

// newHostKey makes a host key for a guest.
func newHostKey(t *testing.T) ssh.Signer {
	t.Helper()
	_, priv, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := ssh.NewSignerFromKey(priv)
	if err != nil {
		t.Fatal(err)
	}
	return signer
}

// startFakeSSHDWithKey is startFakeSSHD with the guest's host key given.
func startFakeSSHDWithKey(t *testing.T, addr, authorizedKey string, hostSigner ssh.Signer, handle execHandler) *fakeSSHD {
	t.Helper()
	allowed, _, _, _, err := ssh.ParseAuthorizedKey([]byte(authorizedKey))
	if err != nil {
		t.Fatalf("parse the authorized key: %v", err)
	}
	cfg := &ssh.ServerConfig{
		PublicKeyCallback: func(md ssh.ConnMetadata, key ssh.PublicKey) (*ssh.Permissions, error) {
			if md.User() == "root" && bytes.Equal(key.Marshal(), allowed.Marshal()) {
				return nil, nil
			}
			return nil, errors.New("not authorized")
		},
	}
	cfg.AddHostKey(hostSigner)

	ln, err := net.Listen("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	var (
		wg    sync.WaitGroup
		conns connSet
	)
	t.Cleanup(func() {
		ln.Close()
		conns.closeAll()
		wg.Wait()
	})
	wg.Go(func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			conns.add(c)
			wg.Go(func() { serveSSH(c, cfg, &wg, handle) })
		}
	})
	return &fakeSSHD{addr: ln.Addr().String(), hostKey: hostSigner.PublicKey()}
}

func serveSSH(c net.Conn, cfg *ssh.ServerConfig, wg *sync.WaitGroup, handle execHandler) {
	sc, chans, reqs, err := ssh.NewServerConn(c, cfg)
	if err != nil {
		return // a client that gives up or is refused is no failure of the server's
	}
	defer sc.Close()
	wg.Go(func() { ssh.DiscardRequests(reqs) })
	for nc := range chans {
		if nc.ChannelType() != "session" {
			nc.Reject(ssh.UnknownChannelType, "sessions only")
			continue
		}
		ch, chReqs, err := nc.Accept()
		if err != nil {
			continue
		}
		wg.Go(func() { serveSession(ch, chReqs, wg, handle) })
	}
}

func serveSession(ch ssh.Channel, reqs <-chan *ssh.Request, wg *sync.WaitGroup, handle execHandler) {
	for req := range reqs {
		var payload struct{ Command string }
		if req.Type != "exec" || handle == nil || ssh.Unmarshal(req.Payload, &payload) != nil {
			req.Reply(false, nil)
			continue
		}
		req.Reply(true, nil)
		wg.Go(func() {
			defer ch.Close()
			handle(payload.Command, ch, ch, ch.Stderr(), func(status int) {
				if status < 0 {
					ch.SendRequest("exit-signal", false, ssh.Marshal(struct {
						Signal     string
						CoreDumped bool
						Error      string
						Lang       string
					}{Signal: signalNames[-status]}))
					return
				}
				ch.SendRequest("exit-status", false, ssh.Marshal(struct{ Status uint32 }{uint32(status)}))
			})
		})
	}
}

// signalNames are the signals a fakeSSHD's handler can report, by number, as
// SSH names them.
var signalNames = map[int]string{9: "KILL", 15: "TERM"}

// connSet closes every connection added to it once closeAll is called,
// including any added after.
type connSet struct {
	mu     sync.Mutex
	closed bool
	conns  []net.Conn
}

func (s *connSet) add(c net.Conn) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		c.Close()
		return
	}
	s.conns = append(s.conns, c)
}

func (s *connSet) closeAll() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.closed = true
	for _, c := range s.conns {
		c.Close()
	}
}

// startStallingProxy forwards connections from a new loopback address to
// target until stall is called, and from then on forwards nothing in either
// direction while keeping every connection open, as a guest that libvirt has
// paused would. It stops when the test ends.
func startStallingProxy(t *testing.T, target string) (addr string, stall func()) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	stalled := make(chan struct{})
	var (
		once  sync.Once
		wg    sync.WaitGroup
		conns connSet
	)
	t.Cleanup(func() {
		ln.Close()
		conns.closeAll()
		wg.Wait()
	})
	forward := func(dst, src net.Conn) {
		defer dst.Close()
		defer src.Close()
		buf := make([]byte, 32<<10)
		for {
			n, err := src.Read(buf)
			if err != nil {
				return
			}
			select {
			case <-stalled:
			default:
				if _, err := dst.Write(buf[:n]); err != nil {
					return
				}
			}
		}
	}
	wg.Go(func() {
		for {
			client, err := ln.Accept()
			if err != nil {
				return
			}
			guest, err := net.Dial("tcp", target)
			if err != nil {
				client.Close()
				continue
			}
			conns.add(client)
			conns.add(guest)
			wg.Go(func() { forward(guest, client) })
			wg.Go(func() { forward(client, guest) })
		}
	})
	return ln.Addr().String(), func() { once.Do(func() { close(stalled) }) }
}

// newLoginKey makes a login key in a temporary directory and returns its path
// and authorized_keys line.
func newLoginKey(t *testing.T) (keyPath, authorizedKey string) {
	t.Helper()
	keyPath = filepath.Join(t.TempDir(), "id_ed25519")
	authorizedKey, err := NewKey(keyPath)
	if err != nil {
		t.Fatalf("NewKey: %v", err)
	}
	return keyPath, authorizedKey
}

// printHostKey is what guest's sshd prints on its console as it starts.
func printHostKey(guest *fakeSSHD) string {
	return "\r\n" + hostKeyMark + authorizedLine(guest.hostKey) + " root@localhost\r\n"
}

// consoleOf returns the path of a console log on which guest has printed its
// host key.
func consoleOf(t *testing.T, guest *fakeSSHD) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "console.log")
	if err := os.WriteFile(path, []byte(printHostKey(guest)), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// dialTest dials addr, where guest answers, as Dial does for a new guest,
// with nothing recorded of its host key, and closes the client when the test
// ends.
func dialTest(t *testing.T, addr, keyPath string, guest *fakeSSHD) *Client {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	c, err := Dial(ctx, addr, keyPath, filepath.Join(t.TempDir(), "known_host"), consoleOf(t, guest))
	if err != nil {
		t.Fatalf("Dial: %v", err)
	}
	t.Cleanup(func() { c.Close() })
	return c
}

// blockUntil is a reader that has nothing to give until it is closed, and then
// ends.
type blockUntil <-chan struct{}

func (b blockUntil) Read([]byte) (int, error) {
	<-b
	return 0, io.EOF
}

// freeAddr returns a loopback address nothing listens on.
func freeAddr(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	if err := ln.Close(); err != nil {
		t.Fatal(err)
	}
	return addr
}

func readHostKeyFile(t *testing.T, path string) ssh.PublicKey {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read the recorded host key: %v", err)
	}
	key, _, _, _, err := ssh.ParseAuthorizedKey(b)
	if err != nil {
		t.Fatalf("parse the recorded host key %q: %v", b, err)
	}
	return key
}

func TestNewKeyRefusesOverwrite(t *testing.T) {
	path := filepath.Join(t.TempDir(), "id_ed25519")
	if err := os.WriteFile(path, []byte("keep me"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := NewKey(path); err == nil {
		t.Fatal("NewKey over an existing file succeeded, want an error")
	}
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "keep me" {
		t.Errorf("the existing file now holds %q", got)
	}
}

func TestNewKeyMode(t *testing.T) {
	path := filepath.Join(t.TempDir(), "id_ed25519")
	if _, err := NewKey(path); err != nil {
		t.Fatal(err)
	}
	fi, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if got := fi.Mode().Perm(); got != 0o600 {
		t.Errorf("mode = %04o, want 0600", got)
	}
}

// The line is embedded in the domain's XML, which takes one line with no
// newline.
func TestNewKeyReturnsOneLine(t *testing.T) {
	line, err := NewKey(filepath.Join(t.TempDir(), "id_ed25519"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.ContainsAny(line, "\r\n") {
		t.Errorf("authorized key %q is not one line without a newline", line)
	}
	if _, _, _, _, err := ssh.ParseAuthorizedKey([]byte(line)); err != nil {
		t.Errorf("authorized key %q does not parse: %v", line, err)
	}
}

// A VM is defined again at every start, long after NewKey returned the line,
// and the guest must go on accepting the key on disk.
func TestAuthorizedKeyMatchesNewKey(t *testing.T) {
	path := filepath.Join(t.TempDir(), "id_ed25519")
	want, err := NewKey(path)
	if err != nil {
		t.Fatal(err)
	}
	got, err := AuthorizedKey(path)
	if err != nil {
		t.Fatalf("AuthorizedKey: %v", err)
	}
	if got != want {
		t.Errorf("AuthorizedKey = %q, want what NewKey returned, %q", got, want)
	}
}

func TestAuthorizedKeyRefusesWhatIsNotAKey(t *testing.T) {
	dir := t.TempDir()
	garbage := filepath.Join(dir, "garbage")
	if err := os.WriteFile(garbage, []byte("not a key\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{filepath.Join(dir, "missing"), garbage} {
		if line, err := AuthorizedKey(path); err == nil {
			t.Errorf("AuthorizedKey(%s) = %q, want an error", path, line)
		}
	}
}

func TestDialTakesTheConsolesKeyThenPins(t *testing.T) {
	keyPath, authKey := newLoginKey(t)
	known := filepath.Join(t.TempDir(), "known_host")
	first := startFakeSSHD(t, "127.0.0.1:0", authKey, nil)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()

	console := consoleOf(t, first)
	c, err := Dial(ctx, first.addr, keyPath, known, console)
	if err != nil {
		t.Fatalf("first Dial: %v", err)
	}
	c.Close()
	if got := readHostKeyFile(t, known); !bytes.Equal(got.Marshal(), first.hostKey.Marshal()) {
		t.Fatalf("recorded host key %s, want the guest's %s", ssh.FingerprintSHA256(got), ssh.FingerprintSHA256(first.hostKey))
	}

	// What is recorded is enough: the console log starts again at each boot.
	if err := os.Remove(console); err != nil {
		t.Fatal(err)
	}
	c, err = Dial(ctx, first.addr, keyPath, known, console)
	if err != nil {
		t.Fatalf("Dial to the guest whose key is recorded: %v", err)
	}
	c.Close()

	second := startFakeSSHD(t, "127.0.0.1:0", authKey, nil)
	shortCtx, cancelShort := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancelShort()
	_, err = Dial(shortCtx, second.addr, keyPath, known, consoleOf(t, second))
	switch {
	case err == nil:
		t.Fatal("Dial to a guest with another host key succeeded, want an error")
	case errors.Is(err, context.DeadlineExceeded):
		t.Errorf("Dial retried a changed host key until its context ended: %v", err)
	case !strings.Contains(err.Error(), known):
		t.Errorf("error %q does not name %s", err, known)
	}
	if got := readHostKeyFile(t, known); !bytes.Equal(got.Marshal(), first.hostKey.Marshal()) {
		t.Errorf("the recorded host key changed to %s", ssh.FingerprintSHA256(got))
	}
}

func TestDialRetriesUntilServerAppears(t *testing.T) {
	keyPath, authKey := newLoginKey(t)
	known := filepath.Join(t.TempDir(), "known_host")
	addr := freeAddr(t)
	console := filepath.Join(t.TempDir(), "console.log")
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()

	dialed := make(chan error, 1)
	go func() {
		c, err := Dial(ctx, addr, keyPath, known, console)
		if err == nil {
			c.Close()
		}
		dialed <- err
	}()
	time.Sleep(500 * time.Millisecond)
	guest := startFakeSSHD(t, addr, authKey, nil)
	if err := os.WriteFile(console, []byte(printHostKey(guest)), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := <-dialed; err != nil {
		t.Fatalf("Dial: %v", err)
	}
}

// A forward held on the host can accept a connection before the guest is up,
// and then nothing answers it.
func TestDialAbandonsAnAttemptNobodyAnswers(t *testing.T) {
	const limit = 200 * time.Millisecond
	keyPath, authKey := newLoginKey(t)
	known := filepath.Join(t.TempDir(), "known_host")
	addr := freeAddr(t)
	hostKey := newHostKey(t)
	console := consoleOf(t, &fakeSSHD{hostKey: hostKey.PublicKey()})
	silent, err := net.Listen("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	type dialed struct {
		c   *Client
		err error
	}
	result := make(chan dialed, 1)
	start := time.Now()
	go func() {
		c, err := dial(ctx, addr, keyPath, known, console, limit)
		result <- dialed{c, err}
	}()
	// The first attempt is accepted and never answered; the guest's sshd
	// takes the port after it.
	if err := silent.(*net.TCPListener).SetDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatal(err)
	}
	first, err := silent.Accept()
	if err != nil {
		t.Fatalf("the first attempt never connected: %v", err)
	}
	defer first.Close()
	silent.Close()
	startFakeSSHDWithKey(t, addr, authKey, hostKey, func(_ string, _ io.Reader, _, _ io.Writer, exit func(int)) {
		time.Sleep(3 * limit)
		exit(0)
	})

	r := <-result
	if r.err != nil {
		t.Fatalf("dial: %v", r.err)
	}
	t.Cleanup(func() { r.c.Close() })
	if elapsed := time.Since(start); elapsed > 3*time.Second {
		t.Errorf("dial took %v, with each attempt limited to %v", elapsed, limit)
	}
	if err := r.c.Run(t.Context(), "outlast the attempt limit", io.Discard, io.Discard); err != nil {
		t.Errorf("a command outlasting the attempt limit: %v", err)
	}
}

func TestDialStopsWithContext(t *testing.T) {
	keyPath, _ := newLoginKey(t)
	known := filepath.Join(t.TempDir(), "known_host")
	ctx, cancel := context.WithTimeout(t.Context(), 300*time.Millisecond)
	defer cancel()

	start := time.Now()
	_, err := Dial(ctx, freeAddr(t), keyPath, known, filepath.Join(t.TempDir(), "console.log"))
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Dial error = %v, want one wrapping %v", err, context.DeadlineExceeded)
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Errorf("Dial returned %v after it began, for a context of 300ms", elapsed)
	}
	if _, err := os.Stat(known); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("a host key was recorded for a guest never reached: %v", err)
	}
}

// A guest command the OOM killer or anything else killed reports the signal,
// which its exit status alone only implies.
func TestRunReportsTheSignalThatKilledACommand(t *testing.T) {
	for _, tc := range []struct {
		status int
		want   ExitError
		says   string
	}{
		{status: -9, want: ExitError{Code: 137, Signal: "KILL"}, says: "exit status 137 (killed by SIGKILL)"},
		{status: 3, want: ExitError{Code: 3}, says: "exit status 3"},
	} {
		t.Run(tc.says, func(t *testing.T) {
			keyPath, authKey := newLoginKey(t)
			sshd := startFakeSSHD(t, "127.0.0.1:0", authKey, func(_ string, _ io.Reader, _, _ io.Writer, exit func(int)) {
				exit(tc.status)
			})
			c := dialTest(t, sshd.addr, keyPath, sshd)

			err := c.Run(t.Context(), "rooket up", io.Discard, io.Discard)
			ee, ok := errors.AsType[*ExitError](err)
			if !ok || *ee != tc.want {
				t.Fatalf("Run error = %v, want %+v", err, tc.want)
			}
			if err.Error() != tc.says {
				t.Errorf("Run error says %q, want %q", err, tc.says)
			}
		})
	}
}

func TestRunStreamsAndReportsExit(t *testing.T) {
	const cmd = `rooket up --name 'a b'`
	for _, status := range []int{0, 3} {
		t.Run(fmt.Sprintf("exit %d", status), func(t *testing.T) {
			keyPath, authKey := newLoginKey(t)
			got := make(chan string, 1)
			sshd := startFakeSSHD(t, "127.0.0.1:0", authKey, func(cmd string, _ io.Reader, stdout, stderr io.Writer, exit func(int)) {
				got <- cmd
				io.WriteString(stdout, "to stdout")
				io.WriteString(stderr, "to stderr")
				exit(status)
			})
			c := dialTest(t, sshd.addr, keyPath, sshd)

			var stdout, stderr bytes.Buffer
			err := c.Run(t.Context(), cmd, &stdout, &stderr)
			if status == 0 && err != nil {
				t.Errorf("Run: %v", err)
			}
			if status != 0 {
				var ee *ExitError
				if !errors.As(err, &ee) || ee.Code != status {
					t.Errorf("Run error = %v, want *ExitError{Code: %d}", err, status)
				}
			}
			select {
			case g := <-got:
				if g != cmd {
					t.Errorf("the guest ran %q, want %q", g, cmd)
				}
			case <-time.After(time.Second):
				t.Error("the guest ran no command")
			}
			if stdout.String() != "to stdout" || stderr.String() != "to stderr" {
				t.Errorf("stdout = %q, stderr = %q; want each stream on its own writer", stdout.String(), stderr.String())
			}
		})
	}
}

// The guest's rooket stops itself when its input ends, so a host rooket that
// is interrupted must end it.
func TestRunClosesInputWhenItReturns(t *testing.T) {
	keyPath, authKey := newLoginKey(t)
	started := make(chan struct{})
	sawEOF := make(chan struct{})
	sshd := startFakeSSHD(t, "127.0.0.1:0", authKey, func(_ string, stdin io.Reader, _, _ io.Writer, exit func(int)) {
		close(started)
		io.Copy(io.Discard, stdin)
		close(sawEOF)
		exit(0)
	})
	c := dialTest(t, sshd.addr, keyPath, sshd)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	ran := make(chan error, 1)
	go func() { ran <- c.Run(ctx, "rooket up", io.Discard, io.Discard) }()
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("the guest command did not start")
	}
	select {
	case <-sawEOF:
		t.Fatal("the guest saw end of input while Run was running")
	case <-time.After(200 * time.Millisecond):
	}

	cancel()
	select {
	case err := <-ran:
		if !errors.Is(err, context.Canceled) {
			t.Errorf("Run error = %v, want one wrapping %v", err, context.Canceled)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Run did not return within 2s of its context ending")
	}
	select {
	case <-sawEOF:
	case <-time.After(2 * time.Second):
		t.Fatal("the guest did not see end of input within 2s of Run returning")
	}
}

func TestRunReturnsWhenTheGuestStopsAnswering(t *testing.T) {
	for _, tc := range []struct {
		name string
		// stallFirst stalls the guest before Run opens its session, which
		// then never opens; otherwise the guest stalls while the command
		// runs.
		stallFirst bool
	}{
		{"before the command starts", true},
		{"while the command runs", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			keyPath, authKey := newLoginKey(t)
			started := make(chan struct{})
			sshd := startFakeSSHD(t, "127.0.0.1:0", authKey, func(_ string, stdin io.Reader, _, _ io.Writer, exit func(int)) {
				close(started)
				io.Copy(io.Discard, stdin)
				exit(0)
			})
			addr, stall := startStallingProxy(t, sshd.addr)
			c := dialTest(t, addr, keyPath, sshd)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()

			ran := make(chan error, 1)
			if tc.stallFirst {
				stall()
				go func() { ran <- c.Run(ctx, "rooket up", io.Discard, io.Discard) }()
				time.Sleep(300 * time.Millisecond) // for Run to be waiting on the session
			} else {
				go func() { ran <- c.Run(ctx, "rooket up", io.Discard, io.Discard) }()
				select {
				case <-started:
				case err := <-ran:
					t.Fatalf("Run returned before the command started: %v", err)
				}
				stall()
			}
			cancel()
			select {
			case err := <-ran:
				if !errors.Is(err, context.Canceled) {
					t.Errorf("Run error = %v, want one wrapping %v", err, context.Canceled)
				}
			case <-time.After(closeGrace + 5*time.Second):
				t.Fatal("Run did not return after its context ended")
			}
		})
	}
}

// Nothing ends the context here: libvirt reports a VM whose kernel crashed as
// running.
func TestSilentGuestFailsItsCommands(t *testing.T) {
	keyPath, authKey := newLoginKey(t)
	started := make(chan struct{})
	sshd := startFakeSSHD(t, "127.0.0.1:0", authKey, func(_ string, stdin io.Reader, _, _ io.Writer, exit func(int)) {
		close(started)
		io.Copy(io.Discard, stdin)
		exit(0)
	})
	addr, stall := startStallingProxy(t, sshd.addr)
	c := newClient(dialTest(t, addr, keyPath, sshd).conn, 10*time.Millisecond, 500*time.Millisecond)
	ran := make(chan error, 1)
	go func() { ran <- c.Run(t.Context(), "rooket up", io.Discard, io.Discard) }()
	<-started
	// Quiet, but answering for longer than the limit.
	select {
	case err := <-ran:
		t.Fatalf("Run in a guest that answers = %v, want it still running", err)
	case <-time.After(time.Second):
	}
	stall()
	select {
	case err := <-ran:
		if !errors.Is(err, ErrSilent) {
			t.Errorf("Run = %v, want one wrapping %v", err, ErrSilent)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Run did not return once the guest stopped answering")
	}
}

// A VM forced off, or a guest that reboots, drops the connection.
func TestLostConnectionFailsItsCommands(t *testing.T) {
	keyPath, authKey := newLoginKey(t)
	started := make(chan struct{}, 1)
	sshd := startFakeSSHD(t, "127.0.0.1:0", authKey, func(_ string, stdin io.Reader, _, _ io.Writer, _ func(int)) {
		started <- struct{}{}
		io.Copy(io.Discard, stdin)
	})
	c := dialTest(t, sshd.addr, keyPath, sshd)
	ran := make(chan error, 1)
	go func() { ran <- c.Run(t.Context(), "rooket up", io.Discard, io.Discard) }()
	<-started
	c.conn.Close()
	if err := <-ran; !errors.Is(err, ErrLost) {
		t.Errorf("Run = %v, want one wrapping %v", err, ErrLost)
	}
	if err := c.Run(t.Context(), "true", io.Discard, io.Discard); !errors.Is(err, ErrLost) {
		t.Errorf("Run on a connection already lost = %v, want one wrapping %v", err, ErrLost)
	}
}

func TestOutputTrimsStdoutAndKeepsStderr(t *testing.T) {
	keyPath, authKey := newLoginKey(t)
	sshd := startFakeSSHD(t, "127.0.0.1:0", authKey, func(cmd string, _ io.Reader, stdout, stderr io.Writer, exit func(int)) {
		io.WriteString(stdout, "  the answer \n\n")
		if cmd == "fail" {
			io.WriteString(stderr, "it \x1b[2Jbroke\n")
			exit(1)
			return
		}
		exit(0)
	})
	c := dialTest(t, sshd.addr, keyPath, sshd)

	got, err := c.Output(t.Context(), "succeed")
	if err != nil || got != "the answer" {
		t.Errorf("Output = %q, %v; want %q, nil", got, err, "the answer")
	}
	_, err = c.Output(t.Context(), "fail")
	var ee *ExitError
	if !errors.As(err, &ee) || ee.Code != 1 {
		t.Errorf("Output error = %v, want *ExitError{Code: 1}", err)
	}
	if err == nil || !strings.HasSuffix(err.Error(), ": it broke") {
		t.Errorf("Output error %v does not say what the command wrote to stderr", err)
	}
}

// shIn runs each command it is sent with sh in dir, under the umask a guest's
// sshd gives its sessions, as a guest would run it.
func shIn(dir string) execHandler {
	return func(cmd string, stdin io.Reader, stdout, stderr io.Writer, exit func(int)) {
		sh := exec.Command("sh", "-c", "umask 022\n"+cmd)
		sh.Dir = dir
		sh.Stdout, sh.Stderr = stdout, stderr
		// sshd reports a command's exit whether or not its input has ended,
		// but Wait would wait for a Stdin that is not a file to end; the pipe
		// is closed by Wait once the command exits instead.
		in, err := sh.StdinPipe()
		if err == nil {
			err = sh.Start()
		}
		if err == nil {
			// Ends when the input ends, when Wait closes the pipe, or when the
			// session closes after this handler returns.
			go func() {
				io.Copy(in, stdin)
				in.Close()
			}()
			err = sh.Wait()
		}
		var ee *exec.ExitError
		switch {
		case errors.As(err, &ee):
			exit(ee.ExitCode())
		case err != nil:
			fmt.Fprintln(stderr, err)
			exit(127)
		default:
			exit(0)
		}
	}
}

// putName is where the Put tests write, relative to the guest command's
// directory. It begins with "-" and holds quotes and "$", so it must survive
// both the shell's quoting and the option parsing of the commands it is
// handed to.
const putName = `-it's a "$file"`

// newGate returns a channel for blockUntil and the function that closes it,
// which is called when the test ends if not before.
func newGate(t *testing.T) (gate chan struct{}, resume func()) {
	gate = make(chan struct{})
	var once sync.Once
	resume = func() { once.Do(func() { close(gate) }) }
	t.Cleanup(resume)
	return gate, resume
}

// siblings lists what is in dest's directory besides dest.
func siblings(t *testing.T, dest string) []os.DirEntry {
	t.Helper()
	entries, err := os.ReadDir(filepath.Dir(dest))
	if err != nil {
		t.Fatal(err)
	}
	return slices.DeleteFunc(entries, func(e os.DirEntry) bool { return e.Name() == filepath.Base(dest) })
}

// waitForSibling waits for a file to appear beside dest, and returns its
// mode.
func waitForSibling(t *testing.T, dest string) os.FileMode {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		for _, e := range siblings(t, dest) {
			if fi, err := e.Info(); err == nil {
				return fi.Mode()
			}
		}
	}
	t.Fatal("nothing was created beside the destination")
	return 0
}

// The destination a Put replaces is open to everyone, which the file Put
// writes must not inherit.
const (
	oldContent = "old"
	oldMode    = 0o666
)

func writeOld(t *testing.T, dest string) {
	t.Helper()
	if err := os.WriteFile(dest, []byte(oldContent), oldMode); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dest, oldMode); err != nil {
		t.Fatal(err)
	}
}

// checkUntouched fails unless dest is as the test left it: absent, or holding
// the old content with the old mode.
func checkUntouched(t *testing.T, dest string, existed bool) {
	t.Helper()
	fi, err := os.Stat(dest)
	if !existed {
		if !errors.Is(err, os.ErrNotExist) {
			t.Errorf("the destination exists (%v), want it absent", err)
		}
		return
	}
	if err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(dest)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != oldContent || fi.Mode().Perm() != oldMode {
		t.Errorf("the destination holds %d bytes with mode %04o, want %q with mode %04o", len(got), fi.Mode().Perm(), oldContent, oldMode)
	}
}

func TestPutWritesFile(t *testing.T) {
	for _, tc := range []struct {
		name     string
		existing bool
	}{
		{"a new file", false},
		{"over a file open to everyone", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			keyPath, authKey := newLoginKey(t)
			dir := t.TempDir()
			sshd := startFakeSSHD(t, "127.0.0.1:0", authKey, shIn(dir))
			c := dialTest(t, sshd.addr, keyPath, sshd)
			dest := filepath.Join(dir, putName)
			if tc.existing {
				writeOld(t, dest)
			}
			want := bytes.Repeat([]byte("rooket\x00'\"\n"), 50_000)

			// Half the content, then nothing more until the file has been
			// looked at mid-write.
			gate, resume := newGate(t)
			r := io.MultiReader(bytes.NewReader(want[:len(want)/2]), blockUntil(gate), bytes.NewReader(want[len(want)/2:]))
			put := make(chan error, 1)
			go func() { put <- c.Put(t.Context(), r, putName, 0o640) }()

			if perm := waitForSibling(t, dest).Perm(); perm&0o077 != 0 {
				t.Errorf("the file being written has mode %04o, open beyond its owner", perm)
			}
			checkUntouched(t, dest, tc.existing)
			resume()
			if err := <-put; err != nil {
				t.Fatalf("Put: %v", err)
			}

			got, err := os.ReadFile(dest)
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(got, want) {
				t.Errorf("the file holds %d bytes that differ from the %d sent", len(got), len(want))
			}
			fi, err := os.Stat(dest)
			if err != nil {
				t.Fatal(err)
			}
			if fi.Mode().Perm() != 0o640 {
				t.Errorf("mode = %04o, want 0640", fi.Mode().Perm())
			}
			if left := siblings(t, dest); len(left) != 0 {
				t.Errorf("Put left %v beside the file", left)
			}
		})
	}
}

// A guest cannot tell a copy cut short from a whole one, and the host may not
// survive to say, so what Put cannot finish it must not install.
func TestPutLeavesTheDestinationWhenCutShort(t *testing.T) {
	errRead := errors.New("the source went away")
	for _, tc := range []struct {
		name     string
		existing bool
		// cancel cuts the copy short by ending Put's context; otherwise
		// reading r fails.
		cancel bool
	}{
		{"reading fails, no file before", false, false},
		{"reading fails, a file before", true, false},
		{"context ends, no file before", false, true},
		{"context ends, a file before", true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			keyPath, authKey := newLoginKey(t)
			dir := t.TempDir()
			sshd := startFakeSSHD(t, "127.0.0.1:0", authKey, shIn(dir))
			c := dialTest(t, sshd.addr, keyPath, sshd)
			dest := filepath.Join(dir, putName)
			if tc.existing {
				writeOld(t, dest)
			}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()

			gate, _ := newGate(t)
			rest := iotest.ErrReader(errRead)
			if tc.cancel {
				rest = blockUntil(gate)
			}
			r := io.MultiReader(strings.NewReader("the first half"), rest)
			put := make(chan error, 1)
			go func() { put <- c.Put(ctx, r, putName, 0o640) }()
			if tc.cancel {
				waitForSibling(t, dest)
				cancel()
			}

			var err error
			select {
			case err = <-put:
			case <-time.After(closeGrace + 5*time.Second):
				t.Fatal("Put did not return")
			}
			want := errRead
			if tc.cancel {
				want = context.Canceled
			}
			if !errors.Is(err, want) {
				t.Errorf("Put error = %v, want one wrapping %v", err, want)
			}
			checkUntouched(t, dest, tc.existing)
			if left := siblings(t, dest); len(left) != 0 {
				t.Errorf("Put left %v beside the destination", left)
			}
		})
	}
}
