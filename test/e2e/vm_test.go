//go:build e2e

package e2e

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// guestCreateLine is what the guest's cluster create prints as it begins the
// kind cluster, which kind then takes about twenty seconds to create.
const guestCreateLine = "==> kind cluster"

// guestTools are the processes rooket's half of up runs in the guest.
var guestTools = []string{"rooket", "kind", "kubectl", "helm"}

// rbdDevices is where a kernel lists the rbd devices it has mapped.
const rbdDevices = "/sys/bus/rbd/devices"

var _ = Describe("rooket VM mode", Ordered, func() {
	BeforeAll(func() {
		if !vmMode {
			Skip("ROOKET_VM is not set: these specs need the suite's cluster brought up in a VM")
		}
		if rookVersion == "" {
			Skip("needs a released Rook (ROOKET_ROOK_VERSION): these specs do not build rook")
		}
	})

	It("comes up in a VM and is ready for clients", func() {
		out, err := rooketRun(40*time.Minute, upArgs("--wait")...)
		Expect(err).NotTo(HaveOccurred(), "rooket up --vm --wait failed:\n%s", tail(out, 60))
		Expect(out).To(ContainSubstring("is ready for clients"),
			"up --wait returned without its wait declaring the cluster ready:\n%s", tail(out, 40))

		By("recording the cluster as a VM cluster")
		mode, err := os.ReadFile(filepath.Join(stateDir, "mode"))
		Expect(err).NotTo(HaveOccurred(), "read the cluster's recorded mode")
		Expect(strings.TrimSpace(string(mode))).To(Equal("vm"), "the cluster is not recorded as a VM cluster")
		rec, err := readVMRecord()
		Expect(err).NotTo(HaveOccurred(), "read the cluster's VM record")
		Expect(rec.Down).To(BeFalse(), "a cluster up --wait found ready is recorded as down")

		By("running its kind cluster in the guest")
		out, err = guestRun(time.Minute, "KIND_EXPERIMENTAL_PROVIDER=podman kind get clusters")
		Expect(err).NotTo(HaveOccurred(), "list the guest's kind clusters")
		Expect(strings.Fields(out)).To(ContainElement(clusterName), "the guest runs no kind cluster of that name")

		By("finding it ready again with a standalone rooket wait")
		out, err = rooketRun(5*time.Minute, "wait", "--name", clusterName, "--timeout", "3m")
		Expect(err).NotTo(HaveOccurred(), "rooket wait failed on a cluster up --wait found ready:\n%s", tail(out, 60))
		Expect(out).To(ContainSubstring("is ready for clients"), "rooket wait:\n%s", out)

		By("showing the cluster live as vm in 'rooket list'")
		out, err = rooketRun(time.Minute, "list")
		Expect(err).NotTo(HaveOccurred(), "rooket list:\n%s", out)
		row := listRow(out, clusterName)
		Expect(row).NotTo(BeEmpty(), "no row for %q in list output:\n%s", clusterName, out)
		Expect(listLive(row)).To(Equal("vm"), "LIVE column of a cluster whose VM runs:\n%s", out)
	})

	It("maps the rbd profile's volume in the guest's kernel and not in the host's", func() {
		// As the krbd spec does: Ceph has to have pools to bind a claim
		// against before the claim is made.
		waitClusterSettled()
		out, err := rooketRun(15*time.Minute, "deploy", "--name", clusterName, "--with-only", "rbd")
		Expect(err).NotTo(HaveOccurred(), "deploy with the rbd profile failed:\n%s", tail(out, 40))

		By("binding the rbd profile's volume and running the pod that mounts it")
		Eventually(func() (string, error) { return pvcPhase("rooket-rbd-pvc") }, 5*time.Minute, 10*time.Second).
			Should(Equal("Bound"), "the rbd profile's claim")
		Eventually(func() (string, error) { return podPhase("rooket-rbd-smoke") }, 5*time.Minute, 10*time.Second).
			Should(Equal("Running"), "the rbd profile's pod, which mounts the claim")

		fsid := clusterFSID()

		By("finding the volume's rbd device in the guest")
		out, err = guestRun(time.Minute, `set -e
for f in `+rbdDevices+`/*/cluster_fsid; do
	if [ -e "$f" ]; then cat "$f"; fi
done`)
		Expect(err).NotTo(HaveOccurred(), "read the guest's rbd devices")
		Expect(strings.Fields(out)).To(ContainElement(fsid),
			"the guest kernel maps no rbd device of the cluster, whose pod has its volume mounted")

		By("finding no rbd device of the cluster on the host")
		host, err := hostRBDFSIDs()
		Expect(err).NotTo(HaveOccurred(), "read the host's rbd devices")
		Expect(host).NotTo(ContainElement(fsid), "the host kernel maps an rbd device of the cluster in the VM")
	})

	It("keeps its cluster through a VM that is cut off without a down", func() {
		fsid := clusterFSID()

		By("forcing the VM off")
		_, err := runStdout(time.Minute, nil, "virsh", "-c", "qemu:///session", "destroy", "rooket-"+clusterName)
		Expect(err).NotTo(HaveOccurred(), "force the VM off")

		// An up without the rbd profile would remove its pod.
		By("bringing it up again")
		out, err := rooketRun(40*time.Minute, upArgs("--wait", "--with-only", "rbd")...)
		Expect(err).NotTo(HaveOccurred(), "rooket up --wait of a VM cut off failed:\n%s", tail(out, 60))
		Expect(out).To(ContainSubstring("resuming the stopped cluster"),
			"up did not resume the cluster in the VM:\n%s", tail(out, 60))
		Expect(clusterFSID()).To(Equal(fsid), "up made a new Ceph cluster rather than resume the one there was")

		By("running the pod that mounts the rbd volume again")
		Eventually(func() (string, error) {
			return kubectl("-n", "rook-ceph", "exec", "rooket-rbd-smoke", "--", "cat", "/mnt/rbd/hello")
		}, 5*time.Minute, 10*time.Second).Should(ContainSubstring("rooket"), "what the pod wrote to its volume")
	})

	It("stops within 90 s with that volume mounted, and comes up again", func() {
		phase, err := podPhase("rooket-rbd-smoke")
		Expect(err).NotTo(HaveOccurred(), "read the rbd profile's pod")
		Expect(phase).To(Equal("Running"), "the rbd profile's pod, which keeps its volume mounted")

		start := time.Now()
		out, err := rooketRun(5*time.Minute, "down", "--name", clusterName)
		took := time.Since(start)
		Expect(err).NotTo(HaveOccurred(), "rooket down failed:\n%s", tail(out, 40))
		Expect(took).To(BeNumerically("<=", 90*time.Second),
			"rooket down of a VM cluster with an rbd volume mounted took %s, more than the 90 s it may:\n%s",
			took.Round(time.Second), tail(out, 40))

		By("leaving the VM shut off and the cluster recorded as down")
		state, err := domainState()
		Expect(err).NotTo(HaveOccurred(), "read the VM's state")
		Expect(state).To(Equal("shut off"), "the VM's state after down")
		rec, err := readVMRecord()
		Expect(err).NotTo(HaveOccurred(), "read the cluster's VM record")
		Expect(rec.Down).To(BeTrue(), "the cluster is not recorded as down after down")

		By("bringing it up again, first deleting in the VM what down left")
		out, err = rooketRun(40*time.Minute, upArgs("--wait")...)
		Expect(err).NotTo(HaveOccurred(), "rooket up --wait after down failed:\n%s", tail(out, 60))
		Expect(out).To(ContainSubstring(fmt.Sprintf("deleting what is left of cluster %q in its VM", clusterName)),
			"up did not delete the cluster down left in the VM before creating it again:\n%s", tail(out, 60))
		Expect(out).To(ContainSubstring("is ready for clients"),
			"up --wait returned without its wait declaring the cluster ready:\n%s", tail(out, 40))
	})

	It("ends what a killed rooket up started in the guest, and comes up after it", func() {
		By("taking the cluster down, so that the next up creates its kind cluster from nothing")
		out, err := rooketRun(5*time.Minute, "down", "--name", clusterName)
		Expect(err).NotTo(HaveOccurred(), "rooket down failed:\n%s", tail(out, 40))

		up := startRooket(guestCreateLine, upArgs()...)
		DeferCleanup(up.stop)
		By("waiting for up to begin creating the kind cluster in the guest")
		reached := up.waitForLine(15 * time.Minute)

		// Part way through kind's creation of the cluster, not at its start.
		time.Sleep(time.Until(reached.Add(3 * time.Second)))
		// The probe after the kill counts processes by name, and would find
		// none of a process that was never running; this one shows the kill
		// lands while the guest's rooket runs kind.
		counts, err := guestProcesses()
		Expect(err).NotTo(HaveOccurred(), "count rooket's processes in the guest")
		Expect(counts).To(And(HaveKeyWithValue("rooket", BeNumerically(">=", 1)), HaveKeyWithValue("kind", BeNumerically(">=", 1))),
			"the guest is not running rooket and kind just before the kill, so the kill could not test what it ends")
		By("killing the host's rooket up with SIGKILL")
		up.kill()

		// The guest's half has had its input closed and has to notice; this is
		// the time it is given to end everything it started.
		time.Sleep(10 * time.Second)
		counts, err = guestProcesses()
		Expect(err).NotTo(HaveOccurred(), "count rooket's processes in the guest")
		Expect(counts).To(Equal(map[string]int{"rooket": 0, "kind": 0, "kubectl": 0, "helm": 0}),
			"processes by name in the guest 10 s after the up that started them was killed")

		By("bringing the cluster up after the kill")
		out, err = rooketRun(40*time.Minute, upArgs("--wait")...)
		Expect(err).NotTo(HaveOccurred(), "rooket up --wait after a killed up failed:\n%s", tail(out, 60))
		Expect(out).To(ContainSubstring(fmt.Sprintf("cluster %q was not completely created last time", clusterName)),
			"up did not delete the cluster the killed up left half created in the VM:\n%s", tail(out, 60))
		Expect(out).To(ContainSubstring("is ready for clients"),
			"up --wait returned without its wait declaring the cluster ready:\n%s", tail(out, 40))
	})
})

// upArgs is up of the suite's cluster with flags; rooketRun and startRooket
// add --vm.
func upArgs(flags ...string) []string {
	args := append([]string{"up"}, flags...)
	args = append(args, sourceArgs()...)
	args = append(args, "--workers", workers, "--name", clusterName)
	return append(args, ipFamilyArgs()...)
}

// vmRecord is what the specs read of the cluster's vm.json.
type vmRecord struct {
	SSHPort int  `json:"sshPort"`
	Down    bool `json:"down"`
}

func readVMRecord() (vmRecord, error) {
	path := filepath.Join(stateDir, "vm.json")
	data, err := os.ReadFile(path)
	if err != nil {
		return vmRecord{}, err
	}
	var r vmRecord
	if err := json.Unmarshal(data, &r); err != nil {
		return vmRecord{}, fmt.Errorf("%s: %w", path, err)
	}
	return r, nil
}

// guestRun runs script as root in the cluster's VM and returns its stdout. It
// logs in with the key and through the port rooket recorded for the VM, as
// rooket does; rooket has no command that runs one of the user's in the
// guest.
func guestRun(timeout time.Duration, script string) (string, error) {
	rec, err := readVMRecord()
	if err != nil {
		return "", err
	}
	if rec.SSHPort == 0 {
		return "", fmt.Errorf("%s records no SSH port", filepath.Join(stateDir, "vm.json"))
	}
	key, err := os.ReadFile(filepath.Join(stateDir, "vm", "known_host"))
	if err != nil {
		return "", err
	}
	known, err := os.CreateTemp("", "rooket-e2e-known-hosts-")
	if err != nil {
		return "", err
	}
	defer os.Remove(known.Name())
	_, err = fmt.Fprintf(known, "[127.0.0.1]:%d %s", rec.SSHPort, key)
	if err := errors.Join(err, known.Close()); err != nil {
		return "", err
	}
	// -F /dev/null: the user's own ssh configuration plays no part, as it
	// plays none in rooket's login.
	return runStdout(timeout, nil, "ssh", "-F", "/dev/null",
		"-i", filepath.Join(stateDir, "vm", "id_ed25519"),
		"-p", strconv.Itoa(rec.SSHPort),
		"-o", "StrictHostKeyChecking=yes",
		"-o", "UserKnownHostsFile="+known.Name(),
		"-o", "LogLevel=ERROR",
		"-o", "ConnectTimeout=5",
		"-o", "BatchMode=yes",
		"-o", "IdentitiesOnly=yes",
		"root@127.0.0.1", script)
}

// guestProcesses counts the guest's processes named each of guestTools in the
// guest's own PID namespace. Those the guest's rooket starts run there; a
// kind node's processes, a kubectl kind runs inside a node among them, run in
// the node's namespace and are not rooket's to end.
func guestProcesses() (map[string]int, error) {
	out, err := guestRun(30*time.Second, `for p in `+strings.Join(guestTools, " ")+`; do
	n=$(pgrep -c -x --ns 1 --nslist pid "$p")
	rc=$?
	# pgrep exits 1 when nothing matched, and prints a count of 0.
	if [ "$rc" -gt 1 ]; then echo "pgrep -c -x $p exited $rc" >&2; exit 1; fi
	echo "$p $n"
done`)
	if err != nil {
		return nil, err
	}
	counts := map[string]int{}
	for _, line := range nonEmptyLines(out) {
		name, count, _ := strings.Cut(strings.TrimSpace(line), " ")
		n, err := strconv.Atoi(count)
		if err != nil {
			return nil, fmt.Errorf("line %q of the guest's process counts: %w", line, err)
		}
		counts[name] = n
	}
	for _, name := range guestTools {
		if _, ok := counts[name]; !ok {
			return nil, fmt.Errorf("the guest gave no count of %s processes:\n%s", name, out)
		}
	}
	return counts, nil
}

// clusterFSID asks the cluster's toolbox for the Ceph cluster's fsid.
func clusterFSID() string {
	out, err := runStdout(2*time.Minute, nil, rooketBin,
		"k", "-n", "rook-ceph", "exec", "deploy/rook-ceph-tools", "--", "ceph", "fsid")
	Expect(err).NotTo(HaveOccurred(), "ask the toolbox for the cluster's fsid")
	fsid := strings.TrimSpace(out)
	Expect(fsid).To(MatchRegexp(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`),
		"ceph fsid printed no fsid")
	return fsid
}

// hostRBDFSIDs returns the cluster fsid of every rbd device the host's kernel
// has mapped.
func hostRBDFSIDs() ([]string, error) {
	entries, err := os.ReadDir(rbdDevices)
	if errors.Is(err, fs.ErrNotExist) {
		// Without the rbd module loaded, the host has mapped no rbd device.
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var fsids []string
	for _, e := range entries {
		data, err := os.ReadFile(filepath.Join(rbdDevices, e.Name(), "cluster_fsid"))
		if errors.Is(err, fs.ErrNotExist) {
			continue // unmapped since the directory was read
		}
		if err != nil {
			return nil, err
		}
		fsids = append(fsids, strings.TrimSpace(string(data)))
	}
	return fsids, nil
}

// listLive is the LIVE column of a row of 'rooket list'.
func listLive(row string) string {
	if f := strings.Fields(row); len(f) > 1 {
		return f[1]
	}
	return ""
}

// guestISCSITargets returns the targets of the cluster's OSD disks the guest
// is logged in to.
func guestISCSITargets() ([]string, error) {
	out, err := guestRun(time.Minute, "iscsiadm -m session")
	if err != nil {
		return nil, err
	}
	var targets []string
	for _, f := range strings.Fields(out) {
		if strings.Contains(f, ".local.rooket:"+clusterName+"-worker") {
			targets = append(targets, f)
		}
	}
	return targets, nil
}

// hostISCSILinks returns the host's by-path links to iSCSI disks of the
// cluster, which the host has only when it is logged in to them.
func hostISCSILinks() ([]string, error) {
	return filepath.Glob("/dev/disk/by-path/ip-*-iscsi-iqn.*.local.rooket:" + clusterName + "-worker*-disk*-lun-*")
}

// domainState is the state libvirt reports for the cluster's VM.
func domainState() (string, error) {
	out, err := runStdout(time.Minute, nil, "virsh", "-c", "qemu:///session", "domstate", "rooket-"+clusterName)
	return strings.TrimSpace(out), err
}

// rooketChild is rooket running in the background, its output streamed to
// the Ginkgo log and kept.
type rooketChild struct {
	cmd     *exec.Cmd
	watch   string
	reached chan time.Time // when a line beginning with watch was read
	exited  chan error     // Wait's result
	reaped  bool

	mu  sync.Mutex
	out strings.Builder
}

// startRooket starts rooket with args, watching its output for a line that
// begins with watch.
func startRooket(watch string, args ...string) *rooketChild {
	args = withVM(args)
	r, w, err := os.Pipe()
	Expect(err).NotTo(HaveOccurred())
	c := &rooketChild{
		cmd:     exec.Command(rooketBin, args...),
		watch:   watch,
		reached: make(chan time.Time, 1),
		exited:  make(chan error, 1),
	}
	// A pipe of the spec's own, so that Wait returns when rooket ends whatever
	// still holds its output.
	c.cmd.Stdout, c.cmd.Stderr = w, w
	err = c.cmd.Start()
	_ = w.Close()
	if err != nil {
		_ = r.Close()
	}
	Expect(err).NotTo(HaveOccurred(), "start rooket %s", strings.Join(args, " "))
	go c.read(r)
	go func() { c.exited <- c.cmd.Wait() }()
	return c
}

func (c *rooketChild) read(r io.ReadCloser) {
	defer r.Close()
	br := bufio.NewReader(r)
	for {
		line, err := br.ReadString('\n')
		if line != "" {
			_, _ = io.WriteString(GinkgoWriter, line)
			c.mu.Lock()
			c.out.WriteString(line)
			c.mu.Unlock()
			if strings.HasPrefix(line, c.watch) {
				select {
				case c.reached <- time.Now():
				default:
				}
			}
		}
		if err != nil {
			return
		}
	}
}

func (c *rooketChild) output() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.out.String()
}

// waitForLine returns when the watched line was read, failing the spec if
// rooket ends or timeout passes first.
func (c *rooketChild) waitForLine(timeout time.Duration) time.Time {
	select {
	case t := <-c.reached:
		return t
	case err := <-c.exited:
		c.reaped = true
		Fail(fmt.Sprintf("rooket ended (%v) before it printed %q:\n%s", err, c.watch, tail(c.output(), 60)))
	case <-time.After(timeout):
		Fail(fmt.Sprintf("rooket did not print %q within %s:\n%s", c.watch, timeout, tail(c.output(), 60)))
	}
	return time.Time{}
}

// kill ends rooket with SIGKILL, failing the spec unless that is what ended
// it.
func (c *rooketChild) kill() {
	Expect(c.cmd.Process.Signal(syscall.SIGKILL)).To(Succeed(),
		"rooket had ended before it could be killed:\n%s", tail(c.output(), 60))
	select {
	case <-c.exited:
		c.reaped = true
	case <-time.After(time.Minute):
		Fail("rooket did not end within a minute of SIGKILL")
	}
	Expect(c.cmd.ProcessState.String()).To(Equal("signal: killed"),
		"how rooket ended; it ended on its own before the SIGKILL reached it:\n%s", tail(c.output(), 60))
}

// stop kills rooket if it is still running, for a spec that failed before
// it was killed.
func (c *rooketChild) stop() {
	if c.reaped {
		return
	}
	_ = c.cmd.Process.Kill()
	select {
	case <-c.exited:
	case <-time.After(time.Minute):
	}
}
