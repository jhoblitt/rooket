package vm

import (
	"bytes"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"runtime"
	"slices"
	"strings"

	"github.com/jhoblitt/rooket/internal/run"
)

// State is a domain's state as virsh domstate names it, or Absent.
type State string

// The states rooket acts on. DomState returns any other state virsh reports
// as a State holding virsh's own words.
const (
	Running State = "running"
	ShutOff State = "shut off"
	Paused  State = "paused"
	Absent  State = "absent"
)

// What virsh writes to stderr, in the C locale, for the failures that can mean
// there is nothing to act on. virsh says errNoDomain whenever it could not look
// a domain up, whatever the reason; see noDomain.
const (
	errNoDomain   = "failed to get domain"
	errNotRunning = "domain is not running"
	// errHasSnapshots is in the refusal to undefine a domain with snapshots,
	// "cannot delete inactive domain with 1 snapshots".
	errHasSnapshots = "cannot delete inactive domain with"
)

// errNoMetadata is how libvirt's own source words a missing metadata element.
// virsh 12.0.0 answers that case with a blank line and success instead; this
// covers a virsh that passes the error through, which has not been observed.
const errNoMetadata = "metadata not found"

// Preflight returns an error naming the first thing this host lacks to run a
// VM: an amd64 host, virsh, qemu-img and passt, read-write access to
// /dev/kvm, and a libvirt session daemon that answers and can run a KVM
// guest.
func Preflight() error {
	return preflight(runtime.GOARCH, exec.LookPath, "/dev/kvm", sessionCanRunKVM)
}

func preflight(arch string, lookPath func(string) (string, error), kvm string, session func() error) error {
	if arch != "amd64" {
		return fmt.Errorf("VM mode runs only on amd64 hosts, and this one is %s", arch)
	}
	for _, tool := range []string{"virsh", "qemu-img", "passt"} {
		if _, err := lookPath(tool); err != nil {
			return fmt.Errorf("VM mode needs %s: %w", tool, err)
		}
	}
	f, err := os.OpenFile(kvm, os.O_RDWR, 0)
	if err != nil {
		return fmt.Errorf("VM mode needs read-write access to %s: %w", kvm, err)
	}
	if err := f.Close(); err != nil {
		return err
	}
	return session()
}

// sessionCanRunKVM asks libvirt's session daemon, which virsh starts when it
// is not running, what a KVM guest can have. Only whether it answers is read:
// it cannot without its QEMU driver and a QEMU that can run KVM.
func sessionCanRunKVM() error {
	if _, err := virsh(io.Discard, "domcapabilities", "--virttype", "kvm"); err != nil {
		return withStderr("VM mode needs libvirt's session daemon, with its QEMU driver and a QEMU that can run a KVM guest "+
			"(virsh -c "+URI+" domcapabilities --virttype kvm)", err)
	}
	return nil
}

// Define defines the domain xml describes, replacing the definition of a
// domain that already has its name and UUID.
func Define(w io.Writer, xml []byte) error {
	var stderr bytes.Buffer
	err := run.CmdWithStdinSplitTo(w, &stderr, bytes.NewReader(xml), "virsh", "-c", URI, "define", "/dev/stdin")
	return failed("defining a domain", err, stderr.Bytes())
}

// Start boots the cluster's VM, or resumes it, as it was defined then, when
// libvirt has saved its memory (see MemorySaved).
func Start(w io.Writer, cluster string) error {
	_, err := virsh(w, "start", DomainName(cluster))
	return withStderr("starting "+DomainName(cluster), err)
}

// MemorySaved reports whether libvirt holds a saved image of the memory of the
// cluster's VM, as it can make of a running VM when the host shuts down. Such
// a VM reads as shut off.
func MemorySaved(w io.Writer, cluster string) (bool, error) {
	out, err := virsh(w, "list", "--all", "--with-managed-save", "--name")
	if err != nil {
		return false, withStderr("asking whether the memory of "+DomainName(cluster)+" is saved", err)
	}
	return slices.Contains(strings.Fields(out), DomainName(cluster)), nil
}

// Shutdown asks the cluster's guest to power off, and returns without waiting
// for it to.
func Shutdown(w io.Writer, cluster string) error {
	_, err := virsh(w, "shutdown", DomainName(cluster))
	return withStderr("shutting down "+DomainName(cluster), err)
}

// Destroy forces the cluster's VM off. A VM that is already off, or does not
// exist, is not an error.
func Destroy(w io.Writer, cluster string) error {
	_, err := virsh(w, "destroy", DomainName(cluster))
	if noDomain(w, cluster, err) || stderrHas(err, errNotRunning) {
		return nil
	}
	return withStderr("forcing off "+DomainName(cluster), err)
}

// Undefine removes the cluster's domain definition, with any memory image
// libvirt saved of it, leaving its disks. A domain that does not exist is not
// an error.
func Undefine(w io.Writer, cluster string) error {
	_, err := virsh(w, "undefine", DomainName(cluster), "--managed-save")
	if noDomain(w, cluster, err) {
		return nil
	}
	if stderrHas(err, errHasSnapshots) {
		return fmt.Errorf("%w; 'virsh -c %s snapshot-list %[3]s' names them and 'virsh -c %[2]s snapshot-delete %[3]s <name>' removes one, "+
			"then run this again", withStderr("undefining "+DomainName(cluster), err), URI, DomainName(cluster))
	}
	return withStderr("undefining "+DomainName(cluster), err)
}

// DomState reports the state of the cluster's VM, Absent when it has no
// domain.
func DomState(w io.Writer, cluster string) (State, error) {
	out, err := virsh(w, "domstate", DomainName(cluster))
	if noDomain(w, cluster, err) {
		return Absent, nil
	}
	if err != nil {
		return "", withStderr("reading the state of "+DomainName(cluster), err)
	}
	return State(out), nil
}

// Marked reports whether the cluster's domain exists and carries rooket's
// marker naming this cluster. A domain that merely has rooket's name prefix
// is not rooket's to touch.
func Marked(w io.Writer, cluster string) (bool, error) {
	out, err := virsh(w, "metadata", DomainName(cluster), "--uri", MarkerNS)
	if stderrHas(err, errNoMetadata) || noDomain(w, cluster, err) {
		return false, nil
	}
	if err != nil {
		return false, withStderr("reading the marker of "+DomainName(cluster), err)
	}
	if out == "" {
		return false, nil
	}
	var marker struct {
		XMLName xml.Name
		Text    string `xml:",chardata"`
	}
	if err := xml.Unmarshal([]byte(out), &marker); err != nil {
		return false, fmt.Errorf("reading the marker of %s from %q: %w", DomainName(cluster), out, err)
	}
	return marker.XMLName.Local == "cluster" && marker.Text == cluster, nil
}

// noDomain reports whether err is virsh failing because the cluster has no
// domain. virsh words every failed lookup that way, one cut short by a
// restarting libvirt too, and taking that for an absent domain would delete the
// disks of a VM that runs. So it is believed only when libvirt then lists its
// domains and this is not one of them.
func noDomain(w io.Writer, cluster string, err error) bool {
	if !stderrHas(err, errNoDomain) {
		return false
	}
	out, err := virsh(w, "list", "--all", "--name")
	return err == nil && !slices.Contains(strings.Fields(out), DomainName(cluster))
}

// virsh runs virsh on the session connection and returns its stdout, its
// stderr captured on the error. It runs in the C locale because virsh
// translates both its messages and its state names, and callers read both.
func virsh(w io.Writer, args ...string) (string, error) {
	return run.OutputWithEnvTo(w, []string{"LC_ALL=C"}, "virsh", append([]string{"-c", URI}, args...)...)
}

// stderrHas reports whether err is virsh exiting with stderr containing msg.
func stderrHas(err error, msg string) bool {
	var ee *exec.ExitError
	return errors.As(err, &ee) && strings.Contains(string(ee.Stderr), msg)
}

// withStderr is failed with the stderr the Output helpers capture on the
// error.
func withStderr(doing string, err error) error {
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		return failed(doing, err, ee.Stderr)
	}
	return failed(doing, err, nil)
}

// failed wraps a failed virsh with what it was doing and what it said on
// stderr, which is all that says why.
func failed(doing string, err error, stderr []byte) error {
	if err == nil {
		return nil
	}
	if msg := strings.TrimSpace(string(stderr)); msg != "" {
		return fmt.Errorf("%s: %w: %s", doing, err, msg)
	}
	return fmt.Errorf("%s: %w", doing, err)
}
