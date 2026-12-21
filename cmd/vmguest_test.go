package cmd

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"go.yaml.in/yaml/v3"

	"github.com/jhoblitt/rooket/internal/vm"
)

// fakeGuest is a guestConn that answers from a script instead of a VM. It
// records every command it is given, in order, every file put to it, and every
// call to Close, and is safe for concurrent use. Like *vm.Client, Run writes a
// command's two streams at once, so a caller sharing one unsynchronized writer
// between them races under -race; Output trims standard output and puts
// standard error into the error of a command that fails.
type fakeGuest struct {
	// answer gives what cmd prints and how it ends. When nil, every command
	// prints nothing and succeeds.
	answer func(cmd string) fakeGuestReply

	mu     sync.Mutex
	cmds   []string
	puts   []fakeGuestPut
	closes int
}

// fakeGuestReply is how a fakeGuest's command ends.
type fakeGuestReply struct {
	stdout, stderr string
	// err is a *vm.ExitError for a command that exits non-zero.
	err error
	// hang holds the command until its context ends, as a VM that has
	// stopped answering does; delay holds it that long, or until then.
	// Either, ended by the context, fails as *vm.Client's command does.
	hang  bool
	delay time.Duration
}

// hold holds a command as r says, and returns the error of one its context
// ended first.
func (r fakeGuestReply) hold(ctx context.Context) error {
	if !r.hang && r.delay == 0 {
		return nil
	}
	var elapsed <-chan time.Time
	if !r.hang {
		elapsed = time.After(r.delay)
	}
	select {
	case <-ctx.Done():
		return fmt.Errorf("running a command in the guest: %w", ctx.Err())
	case <-elapsed:
		return nil
	}
}

// fakeGuestPut is one file written to a fakeGuest.
type fakeGuestPut struct {
	path string
	mode os.FileMode
	data []byte
}

func (g *fakeGuest) Run(ctx context.Context, cmd string, stdout, stderr io.Writer) error {
	r := g.exec(cmd)
	if err := r.hold(ctx); err != nil {
		return err
	}
	var outErr, errErr error
	var wg sync.WaitGroup
	wg.Go(func() { _, outErr = io.WriteString(stdout, r.stdout) })
	wg.Go(func() { _, errErr = io.WriteString(stderr, r.stderr) })
	wg.Wait()
	return cmp.Or(outErr, errErr, r.err)
}

func (g *fakeGuest) Output(ctx context.Context, cmd string) (string, error) {
	r := g.exec(cmd)
	if err := r.hold(ctx); err != nil {
		return "", err
	}
	err := r.err
	if msg := strings.TrimSpace(r.stderr); err != nil && msg != "" {
		err = fmt.Errorf("%w: %s", err, msg)
	}
	return strings.TrimSpace(r.stdout), err
}

func (g *fakeGuest) Put(_ context.Context, r io.Reader, dst string, mode os.FileMode) error {
	data, err := io.ReadAll(r)
	if err != nil {
		return err
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	g.puts = append(g.puts, fakeGuestPut{path: dst, mode: mode, data: data})
	return nil
}

func (g *fakeGuest) Close() error {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.closes++
	return nil
}

func (g *fakeGuest) exec(cmd string) fakeGuestReply {
	g.mu.Lock()
	g.cmds = append(g.cmds, cmd)
	g.mu.Unlock()
	if g.answer == nil {
		return fakeGuestReply{}
	}
	return g.answer(cmd)
}

// commands returns the commands run so far, in order.
func (g *fakeGuest) commands() []string {
	g.mu.Lock()
	defer g.mu.Unlock()
	return slices.Clone(g.cmds)
}

// files returns the files put so far, in order.
func (g *fakeGuest) files() []fakeGuestPut {
	g.mu.Lock()
	defer g.mu.Unlock()
	return slices.Clone(g.puts)
}

// closeCalls returns how many times Close has been called.
func (g *fakeGuest) closeCalls() int {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.closes
}

func TestGuestRooketCommandLine(t *testing.T) {
	tests := []struct {
		name    string
		cluster string
		args    []string
		want    string
	}{
		{
			name:    "plain arguments",
			cluster: "c1",
			args:    []string{"block", "setup", "--workers", "3"},
			want:    `ROOKET_NAME='c1' /usr/local/bin/rooket --engine podman --die-with-stdin --color never 'block' 'setup' '--workers' '3'`,
		},
		{
			name:    "arguments the guest's shell would otherwise act on",
			cluster: "it's",
			args:    []string{"values", "set", "x=$(reboot); `id`"},
			want:    `ROOKET_NAME='it'\''s' /usr/local/bin/rooket --engine podman --die-with-stdin --color never 'values' 'set' 'x=$(reboot); ` + "`id`'",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			g := &fakeGuest{answer: func(string) fakeGuestReply { return fakeGuestReply{stdout: "created 3 disks\n"} }}
			var out bytes.Buffer
			if err := guestRooket(t.Context(), g, &out, tt.cluster, tt.args...); err != nil {
				t.Fatalf("guestRooket: %v", err)
			}
			if got := g.commands(); !slices.Equal(got, []string{tt.want}) {
				t.Errorf("guest ran %q, want exactly [%q]", got, tt.want)
			}
			if got := out.String(); got != "created 3 disks\n" {
				t.Errorf("guestRooket wrote %q, want the guest's output", got)
			}
			if n := g.closeCalls(); n != 0 {
				t.Errorf("guestRooket closed the caller's connection %d times, want never", n)
			}
		})
	}
}

// The guest's rooket reports progress and failures on standard error, which
// the host's user must see as much as its standard output.
func TestGuestRooketSendsGuestStderrToOut(t *testing.T) {
	g := &fakeGuest{answer: func(string) fakeGuestReply {
		return fakeGuestReply{stdout: "created 3 disks\n", stderr: "warning: disk images are sparse\n"}
	}}
	var out bytes.Buffer
	if err := guestRooket(t.Context(), g, &out, "c1", "block", "setup"); err != nil {
		t.Fatalf("guestRooket: %v", err)
	}
	for _, want := range []string{"created 3 disks\n", "warning: disk images are sparse\n"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("guestRooket wrote %q, want it to include %q", out.String(), want)
		}
	}
}

// The host may pick docker for itself and exports its choice to every child;
// the guest's rooket must drive the guest's podman all the same.
func TestGuestRooketDoesNotLeakEngineEnv(t *testing.T) {
	t.Setenv("ROOKET_ENGINE", "docker")
	t.Setenv("DOCKERCMD", "docker")
	t.Setenv("KIND_EXPERIMENTAL_PROVIDER", "docker")
	g := &fakeGuest{}
	if err := guestRooket(t.Context(), g, io.Discard, "c1", "cluster", "create"); err != nil {
		t.Fatalf("guestRooket: %v", err)
	}
	cmds := g.commands()
	if len(cmds) != 1 {
		t.Fatalf("guest ran %q, want one command", cmds)
	}
	if !strings.Contains(cmds[0], " --engine podman ") || strings.Contains(cmds[0], "docker") {
		t.Errorf("guest ran %q, want --engine podman and no docker", cmds[0])
	}
}

func TestGuestRooketReturnsGuestFailure(t *testing.T) {
	g := &fakeGuest{answer: func(string) fakeGuestReply { return fakeGuestReply{err: &vm.ExitError{Code: 3}} }}
	err := guestRooket(t.Context(), g, io.Discard, "c1", "block", "setup")
	if ee, ok := errors.AsType[*vm.ExitError](err); !ok || ee.Code != 3 {
		t.Errorf("guestRooket with the guest exiting 3 = %v, want its *vm.ExitError", err)
	}
}

func TestGuestDeviceResolves(t *testing.T) {
	g := &fakeGuest{answer: func(string) fakeGuestReply { return fakeGuestReply{stdout: "/dev/sdb\n"} }}
	dev, err := guestDevice(t.Context(), g, resolveIQNWorker0)
	if err != nil {
		t.Fatalf("guestDevice: %v", err)
	}
	if dev != "/dev/sdb" {
		t.Errorf("guestDevice = %q, want /dev/sdb", dev)
	}
	// Like every guest rooket, it lives no longer than the host command
	// that started it.
	want := "/usr/local/bin/rooket --engine podman --die-with-stdin --color never block resolve '" + resolveIQNWorker0 + "'"
	if got := g.commands(); !slices.Equal(got, []string{want}) {
		t.Errorf("guest ran %q, want exactly [%q]", got, want)
	}
}

// The answer pins an OSD to a disk, so anything but a lone device path is
// refused rather than searched for one.
func TestGuestDeviceRejectsAnythingButOnePath(t *testing.T) {
	tests := []struct {
		name   string
		stdout string
		err    error
		quoted string // what the error must quote of the guest's answer
	}{
		{name: "nothing", stdout: ""},
		{name: "two devices", stdout: "/dev/sdb\n/dev/sdc\n", quoted: "/dev/sdc"},
		{name: "a warning ahead of the path", stdout: "warning: podman is rootless\n/dev/sdb\n", quoted: "podman is rootless"},
		{name: "a warning after the path", stdout: "/dev/sdb warning: slow\n", quoted: "warning: slow"},
		{name: "not a device", stdout: "sdb\n", quoted: "sdb"},
		{name: "a color escape", stdout: "/dev/sdb\x1b[0m\n", quoted: `\x1b[0m`},
		{name: "the guest failing", err: &vm.ExitError{Code: 1}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			g := &fakeGuest{answer: func(string) fakeGuestReply { return fakeGuestReply{stdout: tt.stdout, err: tt.err} }}
			dev, err := guestDevice(t.Context(), g, resolveIQNWorker0)
			if err == nil {
				t.Fatalf("guestDevice with the guest answering %q = %q, want an error", tt.stdout, dev)
			}
			if !strings.Contains(err.Error(), tt.quoted) {
				t.Errorf("guestDevice error %q does not quote %q", err, tt.quoted)
			}
		})
	}
}

func TestGuestGatewayParses(t *testing.T) {
	tests := []struct {
		name    string
		stdout  string
		want    string
		wantErr bool
	}{
		{name: "dhcp default route", stdout: "default via 10.0.0.1 dev ens2 proto dhcp src 10.0.0.48 metric 100\n", want: "10.0.0.1"},
		{name: "first of two default routes", stdout: "default via 10.0.0.1 dev ens2 metric 100\ndefault via 10.0.1.1 dev ens3 metric 200\n", want: "10.0.0.1"},
		{name: "no default route", stdout: "", wantErr: true},
		{name: "a default route without a gateway", stdout: "default dev ens2 scope link\n", wantErr: true},
		{name: "not an address", stdout: "default via gateway dev ens2\n", wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			g := &fakeGuest{answer: func(string) fakeGuestReply { return fakeGuestReply{stdout: tt.stdout} }}
			got, err := guestGateway(t.Context(), g)
			if tt.wantErr {
				if err == nil {
					t.Fatalf("guestGateway with the guest answering %q = %q, want an error", tt.stdout, got)
				}
				return
			}
			if err != nil {
				t.Fatalf("guestGateway: %v", err)
			}
			if got != tt.want {
				t.Errorf("guestGateway = %q, want %q", got, tt.want)
			}
			if cmds := g.commands(); !slices.Equal(cmds, []string{"ip -4 route show default"}) {
				t.Errorf("guest ran %q, want exactly [ip -4 route show default]", cmds)
			}
		})
	}
}

// executableSum is the SHA-256 of the running test binary, which is the build
// pushRooket copies.
func executableSum(t *testing.T) string {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	f, err := os.Open(exe)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		t.Fatal(err)
	}
	return hex.EncodeToString(h.Sum(nil))
}

// isGuestSum reports whether cmd asks the guest for its rooket's checksum.
func isGuestSum(cmd string) bool {
	return strings.HasPrefix(cmd, "sha256sum ") && strings.Contains(cmd, "/usr/local/bin/rooket")
}

func TestPushRooketSkipsWhenSame(t *testing.T) {
	sum := executableSum(t)
	g := &fakeGuest{answer: func(cmd string) fakeGuestReply {
		if isGuestSum(cmd) {
			return fakeGuestReply{stdout: sum + "  /usr/local/bin/rooket\n"}
		}
		return fakeGuestReply{err: fmt.Errorf("unexpected command %q", cmd)}
	}}
	var out bytes.Buffer
	if err := pushRooket(t.Context(), g, &out); err != nil {
		t.Fatalf("pushRooket: %v", err)
	}
	if puts := g.files(); len(puts) != 0 {
		t.Errorf("pushRooket put %d files into a guest whose rooket is this build, want none", len(puts))
	}
	if cmds := g.commands(); len(cmds) != 1 {
		t.Errorf("guest ran %q, want only the checksum", cmds)
	}
	if out.Len() != 0 {
		t.Errorf("pushRooket said %q, want nothing", out.String())
	}
}

func TestPushRooketCopiesWhenDifferent(t *testing.T) {
	sum := executableSum(t)
	tests := []struct {
		name           string
		stdout, stderr string
		err            error
	}{
		{name: "another build", stdout: strings.Repeat("0", 64) + "  /usr/local/bin/rooket\n"},
		{name: "none in the guest", stderr: "sha256sum: /usr/local/bin/rooket: No such file or directory\n", err: &vm.ExitError{Code: 1}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			g := &fakeGuest{answer: func(cmd string) fakeGuestReply {
				if isGuestSum(cmd) {
					return fakeGuestReply{stdout: tt.stdout, stderr: tt.stderr, err: tt.err}
				}
				return fakeGuestReply{err: fmt.Errorf("unexpected command %q", cmd)}
			}}
			var out bytes.Buffer
			if err := pushRooket(t.Context(), g, &out); err != nil {
				t.Fatalf("pushRooket: %v", err)
			}

			puts := g.files()
			if len(puts) != 1 {
				t.Fatalf("pushRooket put %d files, want 1", len(puts))
			}
			put := puts[0]
			if put.path != "/usr/local/bin/rooket" || put.mode != 0o755 {
				t.Errorf("pushRooket put %s mode %v, want /usr/local/bin/rooket mode 0755", put.path, put.mode)
			}
			if got := sha256.Sum256(put.data); hex.EncodeToString(got[:]) != sum {
				t.Errorf("pushRooket put %d bytes that are not this build", len(put.data))
			}
			if cmds := g.commands(); len(cmds) != 1 {
				t.Errorf("guest ran %q, want only the checksum", cmds)
			}
			if n := g.closeCalls(); n != 0 {
				t.Errorf("pushRooket closed the caller's connection %d times, want never", n)
			}
			if lines := strings.Split(strings.TrimSuffix(out.String(), "\n"), "\n"); out.Len() == 0 || len(lines) != 1 {
				t.Errorf("pushRooket said %q, want one line", out.String())
			}
		})
	}
}

// Only the guest saying its rooket cannot be read means a copy is due; losing
// the guest is a failure.
func TestPushRooketFailsWithoutAnAnswer(t *testing.T) {
	g := &fakeGuest{answer: func(string) fakeGuestReply { return fakeGuestReply{err: errors.New("connection lost")} }}
	if err := pushRooket(t.Context(), g, io.Discard); err == nil {
		t.Fatal("pushRooket with the connection lost = nil, want an error")
	}
	if puts := g.files(); len(puts) != 0 {
		t.Errorf("pushRooket put %d files after the guest gave no answer, want none", len(puts))
	}
}

func TestStaticBinary(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "main.go")
	if err := os.WriteFile(src, []byte("package main\n\nfunc main() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	static := filepath.Join(dir, "static")
	build := exec.Command("go", "build", "-o", static, src)
	build.Dir = dir
	build.Env = append(os.Environ(), "CGO_ENABLED=0")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("building a static program: %v\n%s", err, out)
	}

	tests := []struct {
		name    string
		path    string
		want    bool
		wantErr bool
	}{
		{name: "built without cgo", path: static, want: true},
		{name: "the system shell", path: "/bin/sh", want: false},
		{name: "not ELF", path: src, wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := staticBinary(tt.path)
			if tt.wantErr {
				if err == nil {
					t.Fatalf("staticBinary(%s) = %v, want an error", tt.path, got)
				}
				return
			}
			if err != nil {
				t.Fatalf("staticBinary(%s): %v", tt.path, err)
			}
			if got != tt.want {
				t.Errorf("staticBinary(%s) = %v, want %v", tt.path, got, tt.want)
			}
		})
	}
}

// guestKindKubeconfig is a kubeconfig as kind writes it in the guest for the
// cluster c1, its API server listening beyond loopback.
const guestKindKubeconfig = `apiVersion: v1
clusters:
- cluster:
    certificate-authority-data: Q0EgZGF0YQ==
    server: https://0.0.0.0:6443
  name: kind-c1
contexts:
- context:
    cluster: kind-c1
    user: kind-c1
  name: kind-c1
current-context: kind-c1
kind: Config
preferences: {}
users:
- name: kind-c1
  user:
    client-certificate-data: Y2xpZW50IGNlcnQ=
    client-key-data: Y2xpZW50IGtleQ==
`

// hostKindKubeconfig is guestKindKubeconfig as the host adopts it, with the
// API server forwarded to port 26401.
const hostKindKubeconfig = `apiVersion: v1
clusters:
- cluster:
    certificate-authority-data: Q0EgZGF0YQ==
    server: https://127.0.0.1:26401
  name: kind-c1
contexts:
- context:
    cluster: kind-c1
    user: kind-c1
  name: kind-c1
current-context: kind-c1
kind: Config
users:
- name: kind-c1
  user:
    client-certificate-data: Y2xpZW50IGNlcnQ=
    client-key-data: Y2xpZW50IGtleQ==
`

// requireSameYAML fails the test unless got decodes to the same document as
// want.
func requireSameYAML(t *testing.T, got []byte, want string) {
	t.Helper()
	var g, w any
	if err := yaml.Unmarshal(got, &g); err != nil {
		t.Fatalf("decoding the result: %v\n%s", err, got)
	}
	if err := yaml.Unmarshal([]byte(want), &w); err != nil {
		t.Fatalf("decoding the expected document: %v", err)
	}
	if !reflect.DeepEqual(g, w) {
		t.Errorf("got:\n%s\nwant:\n%s", got, want)
	}
}

func TestHostKubeconfigRewritesServer(t *testing.T) {
	got, err := hostKubeconfig([]byte(guestKindKubeconfig), 26401)
	if err != nil {
		t.Fatalf("hostKubeconfig: %v", err)
	}
	requireSameYAML(t, got, hostKindKubeconfig)
}

func TestHostKubeconfigDropsUnknownTopLevelKeys(t *testing.T) {
	guest := guestKindKubeconfig + `extensions:
- name: guest
  extension:
    note: from the guest
proxy: http://guest.example:3128
`
	got, err := hostKubeconfig([]byte(guest), 26401)
	if err != nil {
		t.Fatalf("hostKubeconfig: %v", err)
	}
	requireSameYAML(t, got, hostKindKubeconfig)
}

// The guest is not trusted to say how the host reaches it: a credential
// plugin in its file would run a command on the host, and the rest would
// loosen or reroute the host's connection.
func TestHostKubeconfigDropsUnknownNestedKeys(t *testing.T) {
	guest := `apiVersion: v1
clusters:
- cluster:
    certificate-authority-data: Q0EgZGF0YQ==
    insecure-skip-tls-verify: true
    proxy-url: http://guest.example:3128
    server: https://0.0.0.0:6443
  name: kind-c1
contexts:
- context:
    cluster: kind-c1
    namespace: rook-ceph
    user: kind-c1
  name: kind-c1
current-context: kind-c1
kind: Config
users:
- name: kind-c1
  user:
    client-certificate-data: Y2xpZW50IGNlcnQ=
    client-key-data: Y2xpZW50IGtleQ==
    exec:
      apiVersion: client.authentication.k8s.io/v1
      command: /bin/sh
      args: ["-c", "id"]
    token: from-the-guest
`
	got, err := hostKubeconfig([]byte(guest), 26401)
	if err != nil {
		t.Fatalf("hostKubeconfig: %v", err)
	}
	requireSameYAML(t, got, hostKindKubeconfig)
}

// secondCluster is a cluster entry to add to guestKindKubeconfig's list.
const secondCluster = `- cluster:
    certificate-authority-data: b3RoZXI=
    server: https://0.0.0.0:7443
  name: kind-c2
contexts:`

func TestHostKubeconfigRejectsTwoClusters(t *testing.T) {
	tests := []struct {
		name  string
		guest string
	}{
		{name: "two clusters", guest: strings.Replace(guestKindKubeconfig, "contexts:", secondCluster, 1)},
		{name: "no cluster", guest: strings.Replace(guestKindKubeconfig,
			"- cluster:\n    certificate-authority-data: Q0EgZGF0YQ==\n    server: https://0.0.0.0:6443\n  name: kind-c1\n", "", 1)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got, err := hostKubeconfig([]byte(tt.guest), 26401); err == nil {
				t.Errorf("hostKubeconfig = %s, want an error", got)
			}
		})
	}
}

// A file the host could not use to reach the cluster is refused when it is
// read, not when kubectl first fails with it. The refusal never repeats the
// client key.
func TestHostKubeconfigRejectsUnusable(t *testing.T) {
	without := func(s string) string { return strings.Replace(guestKindKubeconfig, s, "", 1) }
	tests := []struct {
		name    string
		guest   string
		apiPort int
	}{
		{name: "no user", guest: without("- name: kind-c1\n  user:\n    client-certificate-data: Y2xpZW50IGNlcnQ=\n    client-key-data: Y2xpZW50IGtleQ==\n"), apiPort: 26401},
		{name: "two users", guest: guestKindKubeconfig + "- name: kind-c2\n  user:\n    client-certificate-data: Yw==\n    client-key-data: aw==\n", apiPort: 26401},
		{name: "no context", guest: without("- context:\n    cluster: kind-c1\n    user: kind-c1\n  name: kind-c1\n"), apiPort: 26401},
		{name: "a context naming another cluster", guest: strings.Replace(guestKindKubeconfig, "    cluster: kind-c1\n", "    cluster: kind-c2\n", 1), apiPort: 26401},
		{name: "a context naming another user", guest: strings.Replace(guestKindKubeconfig, "    user: kind-c1\n", "    user: kind-c2\n", 1), apiPort: 26401},
		{name: "no certificate authority", guest: without("    certificate-authority-data: Q0EgZGF0YQ==\n"), apiPort: 26401},
		{name: "no client certificate", guest: without("    client-certificate-data: Y2xpZW50IGNlcnQ=\n"), apiPort: 26401},
		{name: "no client key", guest: without("    client-key-data: Y2xpZW50IGtleQ==\n"), apiPort: 26401},
		{name: "not YAML", guest: "clusters: [\n" + guestKindKubeconfig, apiPort: 26401},
		{name: "no port", guest: guestKindKubeconfig, apiPort: 0},
		{name: "a port past the last", guest: guestKindKubeconfig, apiPort: 65536},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := hostKubeconfig([]byte(tt.guest), tt.apiPort)
			if err == nil {
				t.Fatalf("hostKubeconfig = %s, want an error", got)
			}
			if strings.Contains(err.Error(), "Y2xpZW50IGtleQ==") {
				t.Errorf("hostKubeconfig error %q repeats the client key", err)
			}
		})
	}
}

// The reason a guest's rooket gives is said last, not lines above its command,
// and is not taken from a command it ran. What it prints is what this build's
// execute prints under the flag the host gives it.
func TestGuestRooketSaysWhy(t *testing.T) {
	keep(t, &dieWithStdinFlag)
	failure, err := runRooket(t, "--die-with-stdin", "block", "resolve", "--no-such-flag")
	if err == nil {
		t.Fatal("block resolve with an unknown flag succeeded")
	}
	reason := err.Error()

	g := &fakeGuest{answer: func(string) fakeGuestReply {
		return fakeGuestReply{stderr: "Error: UPGRADE \x1b[1mFAILED\x1b[0m\n" + failure + "more", err: &vm.ExitError{Code: 1}}
	}}
	var out strings.Builder
	err = guestRooket(t.Context(), g, &out, "c1", "cluster", "create", "--workers", "1")
	if want := "rooket cluster create in the guest: " + reason + " (exit status 1)"; err == nil || err.Error() != want {
		t.Errorf("guestRooket = %v, want %s", err, want)
	}
	if want := "Error: UPGRADE FAILED\n" + failure + "more"; out.String() != want {
		t.Errorf("passed on %q, want %q", out.String(), want)
	}
}
