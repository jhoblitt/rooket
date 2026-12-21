package vm

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/crypto/ssh"
)

const (
	// dialPause is how long Dial waits between attempts while the guest
	// boots.
	dialPause = 500 * time.Millisecond
	// attemptLimit is how long one attempt at connecting may take, from the
	// TCP connect to the end of the SSH handshake. An attempt can connect and
	// then never be answered, as when a forward held on the host accepts the
	// connection before the guest is up; without a limit, that one attempt
	// would use up the whole of Dial's context.
	attemptLimit = 5 * time.Second
	// closeGrace is how long a guest has to let go of a command whose
	// context has ended before the connection is closed under it.
	closeGrace = 2 * time.Second
	// aliveInterval is how often a connected guest is asked whether it still
	// answers, and aliveLimit how long it has to. The limit is long because a
	// guest that is only busy, as one starting a cluster is, must not be taken
	// for a dead one.
	aliveInterval = 15 * time.Second
	aliveLimit    = 60 * time.Second
	// cleanupLimit is how long Put spends removing what a failed copy left.
	cleanupLimit = 2 * time.Second
)

// NewKey writes a new ed25519 private key to path (mode 0600) and returns the
// matching authorized_keys line. It refuses to overwrite a file.
func NewKey(path string) (authorizedKey string, err error) {
	pub, priv, err := ed25519.GenerateKey(nil)
	if err != nil {
		return "", fmt.Errorf("generating a login key: %w", err)
	}
	block, err := ssh.MarshalPrivateKey(priv, "")
	if err != nil {
		return "", fmt.Errorf("encoding a login key: %w", err)
	}
	sshPub, err := ssh.NewPublicKey(pub)
	if err != nil {
		return "", fmt.Errorf("encoding a login key: %w", err)
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return "", fmt.Errorf("writing a login key: %w", err)
	}
	// Synced so that a power loss cannot leave an empty key, which would
	// fail every start of the VM until it was deleted by hand.
	if err := errors.Join(pem.Encode(f, block), f.Sync(), f.Close()); err != nil {
		os.Remove(path)
		return "", fmt.Errorf("writing a login key to %s: %w", path, err)
	}
	return authorizedLine(sshPub), nil
}

// AuthorizedKey returns the authorized_keys line of the private key at
// keyPath: the line NewKey returned when it wrote the key.
func AuthorizedKey(keyPath string) (string, error) {
	signer, err := readLoginKey(keyPath)
	if err != nil {
		return "", err
	}
	return authorizedLine(signer.PublicKey()), nil
}

// authorizedLine is pub as one authorized_keys line, without its newline.
func authorizedLine(pub ssh.PublicKey) string {
	return strings.TrimSuffix(string(ssh.MarshalAuthorizedKey(pub)), "\n")
}

// readLoginKey reads the private key NewKey wrote at keyPath.
func readLoginKey(keyPath string) (ssh.Signer, error) {
	pemKey, err := os.ReadFile(keyPath)
	if err != nil {
		return nil, fmt.Errorf("reading the guest login key: %w", err)
	}
	signer, err := ssh.ParsePrivateKey(pemKey)
	if err != nil {
		return nil, fmt.Errorf("reading the guest login key %s: %w", keyPath, err)
	}
	return signer, nil
}

// Client is one SSH connection to a guest, logged in as root. It runs any
// number of commands, one after another or at once. A command whose context
// ended and whose guest did not let go of it within closeGrace closes the
// whole connection (see Run): every other command on it fails, and the
// Client is of no further use. A guest that stops answering altogether, as one
// whose kernel has crashed does, has its connection closed too, and every
// command on it fails with ErrSilent.
type Client struct {
	conn *ssh.Client
	// silent is set before the connection is closed because the guest stopped
	// answering.
	silent atomic.Bool
	closed chan struct{} // closed once the connection has ended
}

// ErrSilent is a guest that is connected and has stopped answering.
var ErrSilent = errors.New("the guest stopped answering")

// ErrLost is a connection that ended under a command, as when the VM is forced
// off or its guest reboots.
var ErrLost = errors.New("the connection to the guest was lost")

// newClient returns a Client on conn that asks the guest every interval
// whether it still answers, and gives it limit to.
func newClient(conn *ssh.Client, interval, limit time.Duration) *Client {
	c := &Client{conn: conn, closed: make(chan struct{})}
	go func() {
		_ = conn.Wait()
		close(c.closed)
	}()
	go c.keepAlive(interval, limit)
	return c
}

// keepAlive closes the connection once the guest has left a question
// unanswered for limit. Nothing else would end a command in a guest whose
// kernel has crashed: libvirt reports its VM as running, and TCP has nothing
// to send that could go unacknowledged. It returns when the connection closes.
func (c *Client) keepAlive(interval, limit time.Duration) {
	for {
		select {
		case <-c.closed:
			return
		case <-time.After(interval):
		}
		answered := make(chan struct{})
		go func() {
			// Any answer will do, and sshd's is a refusal. An error means the
			// connection closed.
			_, _, _ = c.conn.SendRequest("keepalive@openssh.com", true, nil)
			close(answered)
		}()
		select {
		case <-answered:
		case <-c.closed:
			return
		case <-time.After(limit):
			c.silent.Store(true)
			c.conn.Close()
			return
		}
	}
}

// Dial connects as root with the key at keyPath, retrying until ctx ends.
//
// Only the guest's own host key is accepted: the one recorded at
// knownHostPath, or, while there is none, the one the guest printed on its
// console, logged at consolePath, which is recorded once a login with it
// succeeds. Until one of them is known nothing is sent to addr: it is a
// loopback port, which any user of the host could be listening on while the
// VM is not.
func Dial(ctx context.Context, addr, keyPath, knownHostPath, consolePath string) (*Client, error) {
	return dial(ctx, addr, keyPath, knownHostPath, consolePath, attemptLimit)
}

// dial is Dial with each attempt limited to limit.
func dial(ctx context.Context, addr, keyPath, knownHostPath, consolePath string, limit time.Duration) (*Client, error) {
	signer, err := readLoginKey(keyPath)
	if err != nil {
		return nil, err
	}
	pinned, err := readHostKey(knownHostPath)
	if err != nil {
		return nil, err
	}
	want := pinned
	for {
		var err error
		if want == nil {
			want, err = consoleHostKey(consolePath)
		}
		var conn *ssh.Client
		if err == nil {
			conn, err = dialOnce(ctx, limit, addr, signer, want)
		}
		if err == nil {
			if pinned == nil {
				if err := writeHostKey(knownHostPath, want); err != nil {
					conn.Close()
					return nil, err
				}
			}
			return newClient(conn, aliveInterval, aliveLimit), nil
		}
		if errors.Is(err, errWrongHostKey) {
			if pinned != nil {
				return nil, fmt.Errorf("connecting to the guest at %s: %w recorded in %s; delete that file if the guest was rebuilt", addr, errWrongHostKey, knownHostPath)
			}
			return nil, fmt.Errorf("connecting to the guest at %s: %w the guest printed in its console log %s; something else may be answering on that port", addr, errWrongHostKey, consolePath)
		}
		select {
		case <-ctx.Done():
			if errors.Is(err, ctx.Err()) {
				return nil, fmt.Errorf("connecting to the guest at %s: %w", addr, err)
			}
			return nil, fmt.Errorf("connecting to the guest at %s: %w; the last attempt failed: %w", addr, ctx.Err(), err)
		case <-time.After(dialPause):
		}
	}
}

// errWrongHostKey is whatever answered presenting a host key other than the
// guest's. Its text runs on into where the guest's key was read.
var errWrongHostKey = errors.New("its host key is not the one")

// dialOnce makes one attempt at connecting, given at most limit, to a guest
// whose host key is want.
func dialOnce(ctx context.Context, limit time.Duration, addr string, signer ssh.Signer, want ssh.PublicKey) (*ssh.Client, error) {
	cfg := &ssh.ClientConfig{
		User: "root",
		Auth: []ssh.AuthMethod{ssh.PublicKeys(signer)},
		// Only ed25519, so the guest presents the same one of its host keys on
		// every dial, whatever order the ssh package comes to prefer them in.
		HostKeyAlgorithms: []string{ssh.KeyAlgoED25519},
		HostKeyCallback: func(_ string, _ net.Addr, key ssh.PublicKey) error {
			if !bytes.Equal(key.Marshal(), want.Marshal()) {
				return errWrongHostKey
			}
			return nil
		},
	}
	attempt, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	var d net.Dialer
	conn, err := d.DialContext(attempt, "tcp", addr)
	if err != nil {
		return nil, err
	}
	// The handshake takes no context: closing the connection is what ends it
	// when the attempt ends. stop disarms that before the deferred cancel, so
	// the limit ends with the handshake and never cuts a command.
	stop := context.AfterFunc(attempt, func() { conn.Close() })
	sc, chans, reqs, err := ssh.NewClientConn(conn, addr, cfg)
	if !stop() {
		if err == nil {
			sc.Close()
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, fmt.Errorf("no answer within %v", limit)
	}
	if err != nil {
		return nil, err
	}
	return ssh.NewClient(sc, chans, reqs), nil
}

// readHostKey returns the guest's host key recorded at path, or nil when none
// has been recorded.
func readHostKey(path string) (ssh.PublicKey, error) {
	b, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("reading the guest's host key: %w", err)
	}
	key, _, _, _, err := ssh.ParseAuthorizedKey(b)
	if err != nil {
		return nil, fmt.Errorf("reading the guest's host key from %s: %w", path, err)
	}
	return key, nil
}

// writeHostKey records key at path through a rename, so that path never holds
// part of a key.
func writeHostKey(path string, key ssh.PublicKey) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), filepath.Base(path)+".tmp-*")
	if err != nil {
		return fmt.Errorf("recording the guest's host key: %w", err)
	}
	defer os.Remove(tmp.Name())
	_, err = tmp.Write(ssh.MarshalAuthorizedKey(key))
	if err := errors.Join(err, tmp.Sync(), tmp.Close()); err != nil {
		return fmt.Errorf("recording the guest's host key in %s: %w", path, err)
	}
	if err := os.Rename(tmp.Name(), path); err != nil {
		return fmt.Errorf("recording the guest's host key: %w", err)
	}
	return nil
}

// Run runs cmd in the guest. The command's input stays open for exactly as
// long as Run is running: when Run returns for any reason, including ctx
// ending or the process dying, the guest sees end of input.
//
// When ctx ends, Run closes the command's session and waits for the guest to
// let go of it. A guest that has not done so within closeGrace has stopped
// answering, and Run then closes the whole connection, which fails every other
// command on it.
func (c *Client) Run(ctx context.Context, cmd string, stdout, stderr io.Writer) error {
	return c.exec(ctx, cmd, nil, stdout, stderr)
}

// Output is Run with stdout captured and returned trimmed. Its error carries
// what the command wrote to stderr.
func (c *Client) Output(ctx context.Context, cmd string) (string, error) {
	var stdout, stderr bytes.Buffer
	err := c.Run(ctx, cmd, &stdout, &stderr)
	return strings.TrimSpace(stdout.String()), withGuestStderr(err, &stderr)
}

// Put writes r to path in the guest with the given mode.
//
// path gets the content whole or not at all. r is copied into a new,
// owner-only file beside path, which is given mode and renamed over path only
// once r has ended and the copy has succeeded. Until then a file already at
// path is untouched, and a copy cut short leaves at most that new file behind.
//
// As with Run, a guest that does not let go of a copy whose context ended
// within closeGrace has the whole connection closed under it. A Put that was
// cut short may still be reading r when it returns, so r must not be used
// again.
func (c *Client) Put(ctx context.Context, r io.Reader, path string, mode os.FileMode) error {
	tmp := path + ".tmp-" + rand.Text()
	qtmp := ShellQuote(tmp)
	var stderr bytes.Buffer
	// cat cannot tell r's end from input cut short, as by ctx ending; only a
	// copy that exec reports whole goes on to take path's place. exec also
	// reports a failure to read r, which x/crypto's Wait surfaces even
	// though the guest then sees a clean end of input.
	err := c.exec(ctx, "umask 077 && cat > "+qtmp, r, io.Discard, &stderr)
	if err == nil {
		stderr.Reset()
		install := fmt.Sprintf("chmod -- %04o %s && mv -f -- %s %s", mode.Perm(), qtmp, qtmp, ShellQuote(path))
		err = c.exec(ctx, install, nil, io.Discard, &stderr)
	}
	if err != nil {
		c.removeQuietly(ctx, tmp)
		return fmt.Errorf("writing %s in the guest: %w", path, withGuestStderr(err, &stderr))
	}
	return nil
}

// removeQuietly tries to remove path in the guest, giving up after
// cleanupLimit. It runs after ctx may have ended, as when ending it is what
// cut a Put short, and any error is dropped: the caller already holds the
// one that matters.
func (c *Client) removeQuietly(ctx context.Context, path string) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), cleanupLimit)
	defer cancel()
	_ = c.exec(ctx, "rm -f -- "+ShellQuote(path), nil, io.Discard, io.Discard)
}

// Close closes the connection, ending every command still running on it.
func (c *Client) Close() error { return c.conn.Close() }

// exec runs cmd in a session of its own with stdin as its input, or, when
// stdin is nil, with input that stays open until exec returns. Its error wraps
// ErrSilent when the guest stopped answering, and ErrLost when the connection
// ended for any other reason than ctx ending.
func (c *Client) exec(ctx context.Context, cmd string, stdin io.Reader, stdout, stderr io.Writer) error {
	err := c.session(ctx, cmd, stdin, stdout, stderr)
	if err != nil && c.silent.Load() {
		return fmt.Errorf("%w: %w", ErrSilent, err)
	}
	if _, exited := errors.AsType[*ExitError](err); err == nil || exited || ctx.Err() != nil {
		return err
	}
	// The command's session can end just before the connection it was on.
	select {
	case <-c.closed:
		return fmt.Errorf("%w: %w", ErrLost, err)
	case <-time.After(lostGrace):
		return err
	}
}

// lostGrace is how long a command that failed without an exit status waits
// to learn whether its connection ended.
const lostGrace = time.Second

func (c *Client) session(ctx context.Context, cmd string, stdin io.Reader, stdout, stderr io.Writer) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("running a command in the guest: %w", err)
	}
	defer c.closeIfStuck(ctx)()
	s, err := c.conn.NewSession()
	if err != nil {
		return sessionError(ctx, "opening a session", err)
	}
	defer s.Close()
	s.Stdout, s.Stderr = stdout, stderr
	if stdin != nil {
		s.Stdin = stdin
	} else {
		in, err := s.StdinPipe()
		if err != nil {
			return fmt.Errorf("opening a command's input in the guest: %w", err)
		}
		defer in.Close()
	}
	if err := s.Start(cmd); err != nil {
		return sessionError(ctx, "starting a command", err)
	}
	done := make(chan error, 1)
	// Wait returns once the session's channel closes: when the command ends,
	// once the guest answers the close below, or when the connection drops.
	go func() { done <- s.Wait() }()
	select {
	case err := <-done:
		var ee *ssh.ExitError
		if errors.As(err, &ee) {
			return &ExitError{Code: ee.ExitStatus(), Signal: ee.Signal()}
		}
		if err != nil {
			return fmt.Errorf("running a command in the guest: %w", err)
		}
		return nil
	case <-ctx.Done():
		s.Close()
		<-done
		return fmt.Errorf("running a command in the guest: %w", ctx.Err())
	}
}

// closeIfStuck closes the connection if ctx ends and release is not called
// within closeGrace after. A guest that answers nothing for that long has
// stopped, as a paused VM does, and the ssh package's calls take no context:
// closing the connection is the only way to release a call waiting on it.
func (c *Client) closeIfStuck(ctx context.Context) (release func()) {
	released := make(chan struct{})
	var wg sync.WaitGroup
	// Ends when release is called, having closed the connection first if
	// ctx ended more than closeGrace before.
	wg.Go(func() {
		select {
		case <-released:
			return
		case <-ctx.Done():
		}
		select {
		case <-released:
		case <-time.After(closeGrace):
			c.conn.Close()
		}
	})
	return func() {
		close(released)
		wg.Wait()
	}
}

// sessionError wraps err from doing, or ctx's error when ctx has ended, since
// that is then why doing failed.
func sessionError(ctx context.Context, doing string, err error) error {
	if ctxErr := ctx.Err(); ctxErr != nil {
		err = ctxErr
	}
	return fmt.Errorf("%s in the guest: %w", doing, err)
}

// withGuestStderr adds what a failed guest command wrote to stderr to its
// error, which is all that says why it failed.
func withGuestStderr(err error, stderr *bytes.Buffer) error {
	if err == nil {
		return nil
	}
	if msg := strings.TrimSpace(Printable(stderr.String())); msg != "" {
		return fmt.Errorf("%w: %s", err, msg)
	}
	return err
}

// ShellQuote quotes s as one word for a POSIX shell, such as the guest's.
func ShellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// ExitError is returned by Run and Output when the guest command exits
// non-zero, or is killed by a signal.
type ExitError struct {
	Code int
	// Signal names the signal that killed the command, as SSH names it
	// ("KILL"), and is empty for a command that exited.
	Signal string
}

// Error reports the guest command's exit status, and the signal that killed
// it.
func (e *ExitError) Error() string {
	if e.Signal != "" {
		return fmt.Sprintf("exit status %d (killed by SIG%s)", e.Code, e.Signal)
	}
	return fmt.Sprintf("exit status %d", e.Code)
}
