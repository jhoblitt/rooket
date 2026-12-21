package cmd

import (
	"context"
	"crypto/sha256"
	"debug/elf"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"os"
	"slices"
	"strconv"
	"strings"
	"unicode"

	"go.yaml.in/yaml/v3"

	"github.com/jhoblitt/rooket/internal/run"
	"github.com/jhoblitt/rooket/internal/vm"
)

// guestConn is what the rest of cmd needs from a guest. *vm.Client satisfies it; tests use a fake.
type guestConn interface {
	Run(ctx context.Context, cmd string, stdout, stderr io.Writer) error
	Output(ctx context.Context, cmd string) (string, error)
	// Put writes r to path with mode. path receives the file whole or not at
	// all: a file already there is replaced, never written into.
	Put(ctx context.Context, r io.Reader, path string, mode os.FileMode) error
	Close() error
}

var _ guestConn = (*vm.Client)(nil)

const (
	// guestRooketPath is the guest's copy of rooket.
	guestRooketPath = "/usr/local/bin/rooket"
	// guestRooketBase begins every rooket command line run in the guest. The
	// guest's rooket drives the guest's podman whatever engine the host chose
	// or exported for its children; the command line is all of the host that
	// reaches it.
	guestRooketBase = guestRooketPath + " --engine podman"
)

// guestRooket runs this build of rooket in the guest for the cluster, streaming its output to out.
func guestRooket(ctx context.Context, g guestConn, out io.Writer, cluster string, args ...string) error {
	var b strings.Builder
	b.WriteString("ROOKET_NAME=" + vm.ShellQuote(cluster) + " " + guestRooketBase + " --die-with-stdin --color never")
	for _, a := range args {
		b.WriteString(" " + vm.ShellQuote(a))
	}
	// The connection copies the command's two streams at once.
	said := &guestLines{w: out}
	w := &syncWriter{w: said}
	err := g.Run(ctx, b.String(), w, w)
	if ferr := said.flush(); err == nil {
		err = ferr
	}
	if err != nil {
		if said.why != "" {
			flags := slices.IndexFunc(args, func(a string) bool { return strings.HasPrefix(a, "-") })
			if flags < 0 {
				flags = len(args)
			}
			return fmt.Errorf("rooket %s in the guest: %s (%w)", strings.Join(args[:flags], " "), said.why, err)
		}
		return fmt.Errorf("rooket %s in the guest: %w", strings.Join(args, " "), err)
	}
	return nil
}

// guestFailed begins the line in which a rooket run in a guest says why it
// failed, which tells that line from the errors of the commands it runs.
const guestFailed = "rooket failed: "

// guestLines passes on what a guest's rooket prints, a line at a time and
// without what would control the terminal it is shown on, and keeps the reason
// it gives for failing.
type guestLines struct {
	w    io.Writer
	line []byte
	why  string
}

// guestLineMax is how much of a line without an end is held back.
const guestLineMax = 64 << 10

func (l *guestLines) Write(p []byte) (int, error) {
	for i, c := range p {
		l.line = append(l.line, c)
		if c == '\n' || len(l.line) >= guestLineMax {
			if err := l.flush(); err != nil {
				return i, err
			}
		}
	}
	return len(p), nil
}

func (l *guestLines) flush() error {
	line := vm.Printable(string(l.line))
	l.line = l.line[:0]
	if why, ok := strings.CutPrefix(line, guestFailed); ok {
		l.why = strings.TrimSpace(why)
	}
	_, err := io.WriteString(l.w, line)
	return err
}

// pushRooket makes the guest's /usr/local/bin/rooket this build, copying only when it differs.
func pushRooket(ctx context.Context, g guestConn, out io.Writer) error {
	f, err := os.Open(runningRooket)
	if err != nil {
		return fmt.Errorf("reading this rooket to copy into the guest: %w", err)
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return fmt.Errorf("reading %s: %w", runningRooket, err)
	}
	sum := hex.EncodeToString(h.Sum(nil))

	guestSum, err := g.Output(ctx, "sha256sum "+guestRooketPath)
	switch _, exited := errors.AsType[*vm.ExitError](err); {
	case exited:
		// The guest has no rooket it can read, which calls for a copy as much
		// as a different one does.
	case err != nil:
		return fmt.Errorf("checking the guest's rooket: %w", err)
	case strings.HasPrefix(guestSum, sum+" "):
		return nil
	}

	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return fmt.Errorf("reading %s: %w", runningRooket, err)
	}
	run.Fprintf(out, "copying this rooket into the guest\n")
	if err := g.Put(ctx, f, guestRooketPath, 0o755); err != nil {
		return fmt.Errorf("copying rooket into the guest: %w", err)
	}
	return nil
}

// staticBinary reports whether the ELF file at path needs no interpreter.
func staticBinary(path string) (bool, error) {
	f, err := elf.Open(path)
	if err != nil {
		return false, fmt.Errorf("reading %s as an executable: %w", path, err)
	}
	defer f.Close()
	for _, p := range f.Progs {
		if p.Type == elf.PT_INTERP {
			return false, nil
		}
	}
	return true, nil
}

// guestGateway returns the guest's default gateway address.
func guestGateway(ctx context.Context, g guestConn) (string, error) {
	out, err := g.Output(ctx, "ip -4 route show default")
	if err != nil {
		return "", fmt.Errorf("asking the guest for its default route: %w", err)
	}
	if out == "" {
		return "", errors.New("the guest has no default route")
	}
	route, _, _ := strings.Cut(out, "\n")
	fields := strings.Fields(route)
	if i := slices.Index(fields, "via"); i >= 0 && i+1 < len(fields) {
		if addr, err := netip.ParseAddr(fields[i+1]); err == nil && addr.Is4() {
			return addr.String(), nil
		}
	}
	return "", fmt.Errorf("the guest's default route %q names no IPv4 gateway", route)
}

// guestDevice resolves one iSCSI target to its device path in the guest.
func guestDevice(ctx context.Context, g guestConn, iqn string) (string, error) {
	out, err := g.Output(ctx, guestRooketBase+" --die-with-stdin --color never block resolve "+vm.ShellQuote(iqn))
	if err != nil {
		return "", fmt.Errorf("resolving %s in the guest: %w", iqn, err)
	}
	// The guest's rooket can print a warning on standard output too. A path
	// picked out of mixed output could pin an OSD to the wrong disk, so only a
	// lone path is taken.
	if !strings.HasPrefix(out, "/dev/") || strings.ContainsFunc(out, func(r rune) bool {
		return unicode.IsSpace(r) || !unicode.IsGraphic(r)
	}) {
		return "", fmt.Errorf("resolving %s in the guest: it answered %q, not one device path", iqn, out)
	}
	return out, nil
}

// adoptedKubeconfig is the part of a kubeconfig the host adopts from the
// guest's. Decoding into it drops everything else the guest's file held, such
// as a credential plugin that would run a command on the host.
type adoptedKubeconfig struct {
	APIVersion     string           `yaml:"apiVersion"`
	Kind           string           `yaml:"kind"`
	Clusters       []adoptedCluster `yaml:"clusters"`
	Users          []adoptedUser    `yaml:"users"`
	Contexts       []adoptedContext `yaml:"contexts"`
	CurrentContext string           `yaml:"current-context"`
}

type adoptedCluster struct {
	Name    string `yaml:"name"`
	Cluster struct {
		Server                   string `yaml:"server"`
		CertificateAuthorityData string `yaml:"certificate-authority-data"`
	} `yaml:"cluster"`
}

type adoptedUser struct {
	Name string `yaml:"name"`
	User struct {
		ClientCertificateData string `yaml:"client-certificate-data"`
		ClientKeyData         string `yaml:"client-key-data"`
	} `yaml:"user"`
}

type adoptedContext struct {
	Name    string `yaml:"name"`
	Context struct {
		Cluster string `yaml:"cluster"`
		User    string `yaml:"user"`
	} `yaml:"context"`
}

// hostKubeconfig turns the kubeconfig kind wrote in the guest into the host's, naming https://127.0.0.1:<apiPort>.
func hostKubeconfig(guest []byte, apiPort int) ([]byte, error) {
	if apiPort < 1 || apiPort > 65535 {
		return nil, fmt.Errorf("adopting the guest's kubeconfig: API server port %d is out of range", apiPort)
	}
	var kc adoptedKubeconfig
	if err := yaml.Unmarshal(guest, &kc); err != nil {
		return nil, fmt.Errorf("reading the guest's kubeconfig: %w", err)
	}
	if len(kc.Clusters) != 1 || len(kc.Users) != 1 || len(kc.Contexts) != 1 {
		return nil, fmt.Errorf("the guest's kubeconfig holds %d clusters, %d users and %d contexts, want one of each",
			len(kc.Clusters), len(kc.Users), len(kc.Contexts))
	}
	cluster, user, kctx := &kc.Clusters[0], kc.Users[0], kc.Contexts[0]
	if kctx.Context.Cluster != cluster.Name || kctx.Context.User != user.Name {
		return nil, fmt.Errorf("the guest's kubeconfig context %q names cluster %q and user %q, want %q and %q",
			kctx.Name, kctx.Context.Cluster, kctx.Context.User, cluster.Name, user.Name)
	}
	if cluster.Cluster.CertificateAuthorityData == "" || user.User.ClientCertificateData == "" || user.User.ClientKeyData == "" {
		return nil, errors.New("the guest's kubeconfig lacks its certificate authority, client certificate or client key data")
	}
	cluster.Cluster.Server = "https://" + net.JoinHostPort("127.0.0.1", strconv.Itoa(apiPort))
	kc.CurrentContext = kctx.Name
	out, err := yaml.Marshal(&kc)
	if err != nil {
		return nil, fmt.Errorf("writing the host's kubeconfig: %w", err)
	}
	return out, nil
}
