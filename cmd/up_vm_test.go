package cmd

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/spf13/cobra"

	"github.com/spf13/pflag"

	"github.com/jhoblitt/rooket/internal/cluster"
	"github.com/jhoblitt/rooket/internal/engine"
	"github.com/jhoblitt/rooket/internal/registry"
	"github.com/jhoblitt/rooket/internal/vm"
)

// upHost is a stubbed host for up, made by stubUpHost.
type upHost struct {
	root string // holds everything the host is made of
	log  string // each stub's invocation, "<command> <args>" per line
	port int    // a registry port nothing listens on
}

// upHostCommands are the commands up can reach on the host, each stubbed to
// log its invocation, so that none can run for real. The rest of a VM
// cluster's tooling is among them, so that a call of one shows in the log.
var upHostCommands = []string{
	"kind", "podman", "kubectl", "helm", "truncate",
	"targetcli", "iscsiadm", "sudo", "pkexec", "systemctl",
	"virsh", "qemu-img", "ssh",
}

// stubUpHost gives up a host of its own, under one directory: a HOME and a
// TMPDIR, stubs for every command up reaches and nothing else on PATH, an
// empty iSCSI configuration, and by-path links that show cluster name's
// worker-0 disk attached, so that block setup on the host has nothing
// privileged to do. kind lists no cluster, and lists the control plane and one
// worker of any cluster it is asked about; podman runs every script piped into
// a node to its end, has the kind network kind never removes, and reports the
// cache attached to it. The cluster's registry answers once podman has run it.
// $ROOKET_VM is unset, and podman is the engine.
func stubUpHost(t *testing.T, name string) upHost {
	t.Helper()
	isolateUpSource(t)
	root := t.TempDir()
	h := upHost{root: root, log: filepath.Join(root, "calls.log")}
	dirs := map[string]string{}
	for _, d := range []string{"home", "tmp", "bin", "bypath", "dev", "scripts"} {
		dirs[d] = filepath.Join(root, d)
		if err := os.Mkdir(dirs[d], 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("HOME", dirs["home"])
	// cluster.Create writes the kind config it hands kind here.
	t.Setenv("TMPDIR", dirs["tmp"])
	t.Setenv("ROOKET_VM", "")
	t.Setenv("ROOKET_NAME", "")
	t.Setenv("KUBECONFIG", "")
	keep(t, &containerEngine)
	containerEngine = engine.Podman

	keep(t, &hostLIORoot)
	lioRoot := writeFakeLIO(t, nil)
	hostLIORoot = func() string { return lioRoot }
	keep(t, &hostByPathDir)
	hostByPathDir = func() string { return dirs["bypath"] }
	dev := filepath.Join(dirs["dev"], "sdz")
	if err := os.WriteFile(dev, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	iqn := fmt.Sprintf("iqn.2003-01.local.rooket:%s-worker0-disk0", name)
	if err := os.Symlink(dev, filepath.Join(dirs["bypath"], iscsiByPathPrefix+iqn+iscsiByPathSuffix)); err != nil {
		t.Fatal(err)
	}

	bodies := map[string]string{
		"kind":   `[ "$1 $2" = "get nodes" ] && printf '%s\n' "$4-control-plane" "$4-worker"`,
		"podman": kindHostPodman(dirs["scripts"]),
	}
	for _, c := range upHostCommands {
		script := fmt.Sprintf("#!/bin/sh\nprintf '%%s %%s\\n' %s \"$*\" >> %q\n%s\nexit 0\n", c, h.log, bodies[c])
		if err := os.WriteFile(filepath.Join(dirs["bin"], c), []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", dirs["bin"])

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	h.port = ln.Addr().(*net.TCPAddr).Port
	if err := ln.Close(); err != nil {
		t.Fatal(err)
	}
	serveRegistryWhenRun(t, h.log, registry.ContainerName(name), h.port)
	return h
}

// calls returns the stubs' log, one invocation per line.
func (h upHost) calls(t *testing.T) []string {
	t.Helper()
	log := strings.TrimSpace(calls(t, h.log))
	if log == "" {
		return nil
	}
	return strings.Split(log, "\n")
}

// runUp runs up with args as its command line and returns what it printed.
// Every flag and variable a run writes is restored afterwards.
func runUp(t *testing.T, args ...string) (string, error) {
	t.Helper()
	for _, p := range []*string{&upName, &upIQNDate, &upRookDir, &upPromVersion, &upPromRelease,
		&upOperatorRelease, &upClusterRelease, &upNodeImage, &upIPFamily, &upRookVersion, &upConfigDir} {
		keep(t, p)
	}
	for _, p := range []*int{&upWorkers, &upDiskCount, &upDiskSizeGB, &upRegistryPort} {
		keep(t, p)
	}
	for _, p := range []*bool{&upSkipBlock, &upSkipBuild, &upSkipDeploy, &upForceBuild, &upWait} {
		keep(t, p)
	}
	keep(t, &upWaitTimeout)
	keep(t, &upWith)
	keep(t, &upWithOnly)
	t.Cleanup(func() {
		upCmd.Flags().VisitAll(func(f *pflag.Flag) {
			if !f.Changed {
				return
			}
			// Setting an array flag appends; keep restores its variable.
			if f.Value.Type() != "stringArray" {
				_ = f.Value.Set(f.DefValue)
			}
			f.Changed = false
		})
	})
	if err := upCmd.ParseFlags(args); err != nil {
		t.Fatalf("parse %v: %v", args, err)
	}
	var err error
	out := captureStdout(t, func() {
		captureStderr(t, func() { err = upCmd.RunE(upCmd, nil) })
	})
	return out, err
}

// captureStderr returns what fn writes to os.Stderr, where the traces of
// commands that ask the host what is live go.
func captureStderr(t *testing.T, fn func()) string {
	t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	prev := os.Stderr
	os.Stderr = w
	t.Cleanup(func() { os.Stderr = prev })
	done := make(chan string)
	go func() {
		b, _ := io.ReadAll(r)
		done <- string(b)
	}()
	fn()
	os.Stderr = prev
	_ = w.Close()
	out := <-done
	_ = r.Close()
	return out
}

// upGuest is a guest fit to run cluster c1 for up: healthy, with its default
// route through 10.0.0.1 and its cluster's kubeconfig written.
func upGuest(t *testing.T) *fakeGuest {
	t.Helper()
	healthy, half := healthyGuest(t), halfGuest(nil)
	return &fakeGuest{answer: func(cmd string) fakeGuestReply {
		if r := half.answer(cmd); r != (fakeGuestReply{}) {
			return r
		}
		return healthy.answer(cmd)
	}}
}

// requireNoCommands fails the test if the host log has an invocation of any
// of forbidden.
func requireNoCommands(t *testing.T, log []string, forbidden ...string) {
	t.Helper()
	for _, line := range log {
		cmd, _, _ := strings.Cut(line, " ")
		if slices.Contains(forbidden, cmd) {
			t.Errorf("the host ran %q, want none of %q; host calls:\n%s", line, forbidden, strings.Join(log, "\n"))
		}
	}
}

func requireOutputHas(t *testing.T, out string, want ...string) {
	t.Helper()
	for _, w := range want {
		if !strings.Contains(out, w) {
			t.Errorf("up printed\n%s\nwant it to include %q", out, w)
		}
	}
}

func TestUpVMRunsGuestHalfThenDeploy(t *testing.T) {
	h := stubUpHost(t, "c1")
	allPortsBindable(t)
	f := newFakeHypervisor()
	useFakeHypervisor(t, f)
	g := upGuest(t)
	f.guest = g
	order := watchVMOrder(t, f, "c1")

	out, err := runUp(t, "--vm", "--name", "c1", "--rook-version", "v1.20.7", "--skip-deploy",
		"--registry-port", strconv.Itoa(h.port))
	if err != nil {
		t.Fatalf("up --vm: %v\n%s", err, out)
	}

	if port := order(); port != h.port {
		t.Errorf("recorded registry port %d when the VM was made to run, want %d", port, h.port)
	}
	requireCalls(t, f, "preflight", "state c1", "state c1", "preflight", "state c1", "prepared", "overlay", "disk", "define c1", "start c1", "dial")
	requireForwards(t, f, h.port)

	cmds := withoutClock(g.commands())
	block := guestRun(t, cmds, "block", "setup")
	create := guestRun(t, cmds, "cluster", "create")
	if !isGuestSum(cmds[2]) || block.at < 3 || create.at < block.at {
		t.Errorf("guest ran %q, want the VM's checks, then block setup, then cluster create", cmds)
	}
	if got := create.flags["registry-port"]; got != strconv.Itoa(h.port) {
		t.Errorf("guest cluster create was given --registry-port %s, want %d", got, h.port)
	}
	if n := g.closeCalls(); n != 1 {
		t.Errorf("closed the guest connection %d times, want once", n)
	}

	// Deciding the mode of a cluster with no state asks the installed engine
	// whether a kind cluster of that name is live; nothing else reaches the
	// host.
	if log := h.calls(t); !slices.Equal(log, []string{"kind get clusters"}) {
		t.Errorf("the host ran\n%s\nwant only the mode decision's kind get clusters", strings.Join(log, "\n"))
	}

	if !isVM("c1") {
		t.Error("the cluster is not recorded as a VM cluster")
	}
	if p := readRegistryPort("c1"); p != h.port {
		t.Errorf("recorded registry port %d, want %d", p, h.port)
	}
	kc, err := kubeconfigPath("c1")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(kc); err != nil {
		t.Errorf("the kubeconfig up's summary points at: %v", err)
	}
	requireOutputHas(t, out,
		"==> [1/4] VM start\n",
		"==> [2/4] cluster create in the VM\n",
		"==> [3/4] build (skipped: deploying released Rook v1.20.7)\n",
		"==> [4/4] deploy (skipped)\n",
		`rooket up complete in`,
	)
	if i, j := strings.Index(out, "creating the kind cluster in the VM"), strings.Index(out, "[4/4] deploy"); i < 0 || j < i {
		t.Errorf("up printed\n%s\nwant the guest's half before the deploy step", out)
	}
}

func TestUpFollowsRecordedMode(t *testing.T) {
	h := stubUpHost(t, "c1")
	allPortsBindable(t)
	f := newFakeHypervisor()
	useFakeHypervisor(t, f)
	g := upGuest(t)
	f.guest = g
	if err := writeMode("c1", modeVM); err != nil {
		t.Fatal(err)
	}
	existingVM(t, "c1", recordedVM)
	if err := writeRegistryPort("c1", h.port); err != nil {
		t.Fatal(err)
	}
	f.setDomain("c1", vm.ShutOff, true)

	out, err := runUp(t, "--name", "c1", "--rook-version", "v1.20.7", "--skip-deploy")
	if err != nil {
		t.Fatalf("up: %v\n%s", err, out)
	}
	requireCalls(t, f, "preflight", "state c1", "marked c1", "state c1", "preflight", "state c1", "marked c1", "define c1", "start c1", "dial")
	guestRun(t, g.commands(), "cluster", "create")
	if log := h.calls(t); len(log) != 0 {
		t.Errorf("up of a recorded VM cluster ran on the host:\n%s", strings.Join(log, "\n"))
	}
}

// up deploys a VM cluster through deploy, so it refuses host networking as
// deploy does, before any chart is installed.
func TestUpVMRefusesHostNetwork(t *testing.T) {
	const want = `cluster "c1" runs in a VM, where the host cannot reach the cluster's nodes, so host networking is not supported`
	for _, tc := range []struct {
		name string
		args []string
		cfg  map[string]string // files of the configuration home
	}{
		{name: "--with host-network", args: []string{"--with", "host-network"}},
		{name: "profiles: [host-network]", cfg: map[string]string{"config.yaml": "profiles: [host-network]\n"}},
		{name: "enforceHostNetwork in the operator's values", cfg: map[string]string{"values/rook-ceph.yaml": "enforceHostNetwork: true\n"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := stubUpHost(t, "c1")
			allPortsBindable(t)
			f := newFakeHypervisor()
			useFakeHypervisor(t, f)
			f.guest = upGuest(t)
			cfg := t.TempDir()
			t.Setenv("ROOKET_CONFIG_DIR", cfg)
			for rel, content := range tc.cfg {
				writeConfigFile(t, cfg, rel, content)
			}

			args := append([]string{"--vm", "--name", "c1", "--rook-version", "v1.20.7", "--registry-port", strconv.Itoa(h.port)}, tc.args...)
			out, err := runUp(t, args...)
			if err == nil || err.Error() != want {
				t.Fatalf("up %v = %v, want %q\n%s", args, err, want, out)
			}
			// The host is checked for running a VM, libvirt asked whether a
			// domain holds the name, and the mode of a cluster with no state
			// decided, before anything else; nothing more is asked of any of
			// them before the refusal.
			requireCalls(t, f, "preflight", "state c1")
			if log := h.calls(t); !slices.Equal(log, []string{"kind get clusters"}) {
				t.Errorf("the host ran\n%s\nwant only the mode decision's kind get clusters", strings.Join(log, "\n"))
			}
			if dir, _ := stateDirPath("c1"); dirExists(t, dir) {
				t.Errorf("a refused up left state directory %s", dir)
			}
			if _, err := os.Stat(clusterLockFile(t, "c1")); !errors.Is(err, fs.ErrNotExist) {
				t.Errorf("a refused up left the cluster's lock file (stat: %v)", err)
			}
		})
	}

	// With nothing to deploy there is nothing to refuse.
	t.Run("--skip-deploy", func(t *testing.T) {
		h := stubUpHost(t, "c1")
		allPortsBindable(t)
		f := newFakeHypervisor()
		useFakeHypervisor(t, f)
		f.guest = upGuest(t)

		out, err := runUp(t, "--vm", "--name", "c1", "--rook-version", "v1.20.7", "--registry-port", strconv.Itoa(h.port),
			"--with", "host-network", "--skip-deploy")
		if err != nil {
			t.Fatalf("up --skip-deploy: %v\n%s", err, out)
		}
		if !slices.Contains(f.log(), "start c1") {
			t.Errorf("hypervisor calls = %q, want the VM started", f.log())
		}
	})
}

// A running VM's own network process holds the registry port it forwards, so
// the port reads as taken; picking another would leave the host pushing to a
// port the VM does not forward.
func TestUpVMKeepsRunningVMRegistryPort(t *testing.T) {
	h := stubUpHost(t, "c1")
	noPortBindable(t)
	f := newFakeHypervisor()
	useFakeHypervisor(t, f)
	g := upGuest(t)
	f.guest = g
	if err := writeMode("c1", modeVM); err != nil {
		t.Fatal(err)
	}
	existingVM(t, "c1", recordedVM)
	f.setDomain("c1", vm.Running, true)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	held := ln.Addr().(*net.TCPAddr).Port
	if err := writeRegistryPort("c1", held); err != nil {
		t.Fatal(err)
	}

	out, err := runUp(t, "--name", "c1", "--rook-version", "v1.20.7", "--skip-deploy")
	if err != nil {
		t.Fatalf("up: %v\n%s", err, out)
	}
	if p := readRegistryPort("c1"); p != held {
		t.Errorf("recorded registry port %d, want the running VM's %d kept", p, held)
	}
	if got := guestRun(t, g.commands(), "cluster", "create").flags["registry-port"]; got != strconv.Itoa(held) {
		t.Errorf("guest cluster create was given --registry-port %s, want the forwarded %d", got, held)
	}
	requireNoCalls(t, f, "define", "start")
	if log := h.calls(t); len(log) != 0 {
		t.Errorf("up of a running VM cluster ran on the host:\n%s", strings.Join(log, "\n"))
	}
}

// --vm-ignore-memory starts a VM the host has too little memory for, which up
// otherwise refuses before the VM starts.
func TestUpVMIgnoreMemory(t *testing.T) {
	for _, tc := range []struct {
		name    string
		args    []string
		refused bool
	}{
		{name: "without the flag", refused: true},
		{name: "with the flag", args: []string{"--vm-ignore-memory"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := stubUpHost(t, "c1")
			allPortsBindable(t)
			f := newFakeHypervisor()
			useFakeHypervisor(t, f)
			f.guest = upGuest(t)
			f.availableMiB = 1024

			args := append([]string{"--vm", "--name", "c1", "--rook-version", "v1.20.7", "--skip-deploy",
				"--registry-port", strconv.Itoa(h.port)}, tc.args...)
			out, err := runUp(t, args...)
			if tc.refused {
				if err == nil || !strings.Contains(err.Error(), "not enough memory to start the VM") {
					t.Fatalf("up = %v, want the VM refused for want of memory\n%s", err, out)
				}
				requireNoCalls(t, f, "start")
				return
			}
			if err != nil {
				t.Fatalf("up: %v\n%s", err, out)
			}
			if !slices.Contains(f.log(), "start c1") {
				t.Errorf("hypervisor calls = %q, want the VM started", f.log())
			}
		})
	}
}

// A new VM refused for want of memory leaves nothing of itself behind, so the
// same up with the smaller --vm-memory the refusal suggests succeeds.
func TestUpVMRetriesWithLessMemory(t *testing.T) {
	h := stubUpHost(t, "c1")
	allPortsBindable(t)
	f := newFakeHypervisor()
	useFakeHypervisor(t, f)
	f.guest = upGuest(t)
	f.availableMiB = 10240
	args := []string{"--vm", "--name", "c1", "--rook-version", "v1.20.7", "--skip-deploy",
		"--registry-port", strconv.Itoa(h.port)}

	out, err := runUp(t, args...)
	if err == nil || !strings.Contains(err.Error(), "pass --vm-memory") {
		t.Fatalf("up = %v, want the VM refused for want of memory, suggesting --vm-memory\n%s", err, out)
	}
	if out, err := runUp(t, append(args, "--vm-memory", "8")...); err != nil {
		t.Fatalf("up --vm-memory 8 after the refusal: %v\n%s", err, out)
	}
	if len(f.defined) != 1 || f.defined[0].MemoryMiB != 8192 {
		t.Errorf("defined %+v, want one VM of 8192 MiB", f.defined)
	}
}

func TestUpVMRunningWithoutRegistryPortRefused(t *testing.T) {
	stubUpHost(t, "c1")
	allPortsBindable(t)
	f := newFakeHypervisor()
	useFakeHypervisor(t, f)
	f.guest = upGuest(t)
	if err := writeMode("c1", modeVM); err != nil {
		t.Fatal(err)
	}
	existingVM(t, "c1", recordedVM)
	f.setDomain("c1", vm.Running, true)

	out, err := runUp(t, "--name", "c1", "--rook-version", "v1.20.7", "--skip-deploy")
	if err == nil || !strings.Contains(err.Error(), `"c1"`) || !strings.Contains(err.Error(), "registry port") {
		t.Fatalf("up = %v, want an error naming the cluster and its registry port\n%s", err, out)
	}
	requireCalls(t, f, "preflight", "state c1", "marked c1", "state c1")
}

func TestUpVMFlagsRefused(t *testing.T) {
	for _, tc := range []struct {
		name string
		args []string
		want string
		// a flag error, refused before the mode decision asks the host
		// anything
		pure bool
	}{
		{name: "a size for a kind cluster", args: []string{"--vm-memory", "8"}, want: "--vm-memory applies only to a cluster that runs in a VM"},
		{name: "no memory", args: []string{"--vm", "--vm-memory", "0"}, want: "--vm-memory must be more than 0", pure: true},
		{name: "skip block in a VM", args: []string{"--vm", "--skip-block"}, want: "--skip-block does not apply"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := stubUpHost(t, "c1")
			f := newFakeHypervisor()
			useFakeHypervisor(t, f)

			_, err := runUp(t, append([]string{"--name", "c1", "--rook-version", "v1.20.7", "--skip-deploy"}, tc.args...)...)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("up %v = %v, want %q", tc.args, err, tc.want)
			}
			requireCalls(t, f)
			log := h.calls(t)
			requireNoCommands(t, log, "truncate", "targetcli", "iscsiadm", "sudo", "pkexec")
			if tc.pure && len(log) != 0 {
				t.Errorf("up refused a flag only after running on the host:\n%s", strings.Join(log, "\n"))
			}
			if dir, _ := stateDirPath("c1"); dirExists(t, dir) {
				t.Errorf("a refused up left state directory %s", dir)
			}
			if _, err := os.Stat(clusterLockFile(t, "c1")); !errors.Is(err, fs.ErrNotExist) {
				t.Errorf("a refused up left the cluster's lock file (stat: %v)", err)
			}
		})
	}
}

// A host that cannot run a VM is told so by the preflight before anything of
// the cluster is written, and a cluster that did not exist is left with
// nothing at all: a recorded VM cluster without a VM is one only down with
// libvirt could clear.
func TestUpVMPreflightFailsWritingNothing(t *testing.T) {
	errNoVM := errors.New("VM mode needs passt: not found")
	for _, tc := range []struct {
		name     string
		real     bool // the real hypervisor, with no virsh on PATH
		recorded bool // the cluster is already a VM cluster
		dynamic  bool // the host can run a VM, but this rooket is not statically linked
	}{
		{name: "a new cluster"},
		{name: "no virsh on PATH", real: true},
		{name: "a recorded VM cluster", recorded: true},
		{name: "a rooket not statically linked", dynamic: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := stubUpHost(t, "c1")
			allPortsBindable(t)
			f := newFakeHypervisor()
			want := errNoVM
			if tc.real {
				if err := os.Remove(filepath.Join(h.root, "bin", "virsh")); err != nil {
					t.Fatal(err)
				}
				if want = vm.Preflight(); want == nil {
					t.Fatal("vm.Preflight() = nil with no virsh on PATH")
				}
			} else {
				useFakeHypervisor(t, f)
				f.fail = map[string]error{"preflight": errNoVM}
			}
			if tc.dynamic {
				f.fail = nil
				isStaticBinary = func(string) (bool, error) { return false, nil }
				if want = requireStaticRooket(); want == nil {
					t.Fatal("requireStaticRooket() = nil for a rooket that is not statically linked")
				}
			}
			if tc.recorded {
				if err := writeMode("c1", modeVM); err != nil {
					t.Fatal(err)
				}
				existingVM(t, "c1", recordedVM)
			}

			args := []string{"--name", "c1", "--rook-version", "v1.20.7", "--skip-deploy"}
			if !tc.recorded {
				args = append(args, "--vm")
			}
			_, err := runUp(t, args...)
			if err == nil || err.Error() != want.Error() {
				t.Fatalf("up = %v, want the preflight's %q", err, want)
			}
			if !tc.real {
				requireCalls(t, f, "preflight")
			}
			requireNoCommands(t, h.calls(t), "virsh", "qemu-img", "ssh", "truncate", "targetcli", "iscsiadm", "sudo", "pkexec")
			dir, err := stateDirPath("c1")
			if err != nil {
				t.Fatal(err)
			}
			if tc.recorded {
				if !isVM("c1") {
					t.Error("a refused up lost the cluster's record as a VM cluster")
				}
				requireKept(t, vmFilesOf(t, "c1"))
				return
			}
			if dirExists(t, dir) {
				t.Errorf("a refused up left state directory %s", dir)
			}
			if _, err := os.Stat(clusterLockFile(t, "c1")); !errors.Is(err, fs.ErrNotExist) {
				t.Errorf("a refused up left the cluster's lock file (stat: %v)", err)
			}
			if names, err := recordedDomains(); err != nil || len(names) != 0 {
				t.Errorf("the record of rooket's VMs holds %q (%v), want nothing", names, err)
			}
		})
	}
}

// A stopped cluster asked for in another shape is deleted and built anew, so
// the defaults must not stand in for the record of a whole one's.
func TestRequireShape(t *testing.T) {
	for _, tt := range []struct {
		name                  string
		whole, recorded, down bool
		disks, never          bool
		args                  []string
		refused               bool
	}{
		{name: "lost", whole: true, refused: true},
		{name: "lost, and only a part given", whole: true, args: []string{"--workers", "1"}, refused: true},
		{name: "lost, and given", whole: true, args: []string{"--workers", "1", "--disk-count", "1"}},
		{name: "recorded", whole: true, recorded: true},
		{name: "taken down", whole: true, down: true},
		{name: "never created"},
		{name: "lost with the kubeconfig", disks: true, refused: true},
		{name: "lost with the kubeconfig, and given", disks: true, args: []string{"--workers", "1", "--disk-count", "1"}},
		{name: "a VM never logged in to", disks: true, never: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("HOME", t.TempDir())
			if err := writeMode("c1", modeVM); err != nil {
				t.Fatal(err)
			}
			if tt.whole {
				kc, err := kubeconfigPath("c1")
				if err != nil {
					t.Fatal(err)
				}
				writeFile(t, kc, "")
			}
			if tt.recorded {
				if err := writeShape("c1", clusterShape{Workers: 1, DiskCount: 1}); err != nil {
					t.Fatal(err)
				}
			}
			if tt.disks {
				existingVM(t, "c1", recordedVM)
				if err := os.Remove(filepath.Join(filepath.Dir(vmFilesOf(t, "c1").dir), shapeFile)); err != nil {
					t.Fatal(err)
				}
			}
			cmd := &cobra.Command{}
			cmd.Flags().Int("workers", 3, "")
			cmd.Flags().Int("disk-count", 1, "")
			if err := cmd.ParseFlags(tt.args); err != nil {
				t.Fatal(err)
			}
			err := requireShape(cmd, "c1", vmRecord{Down: tt.down, NeverLoggedIn: tt.never})
			if (err != nil) != tt.refused {
				t.Fatalf("requireShape = %v, want refused: %v", err, tt.refused)
			}
			if err != nil && !strings.Contains(err.Error(), "--workers and --disk-count it was created with") {
				t.Errorf("requireShape = %v, want it to say what to pass", err)
			}
		})
	}
}

// Every refusal of a VM cluster that needs only its record and libvirt's
// answer comes before up writes anything: a size that differs from the VM's,
// a VM record that cannot be read, a domain of the cluster's name that rooket
// did not create, and a name an image build gives its throwaway domain. A
// cluster that existed keeps its source and registry port as they were; a new
// name is left with nothing, its lock file included.
func TestUpVMRefusesBeforeWriting(t *testing.T) {
	for _, tc := range []struct {
		name     string
		cluster  string
		recorded string // what the cluster's vm.json holds; "" for a new cluster
		args     []string
		foreign  bool // a domain of the name exists that rooket did not create
		want     string
		calls    []string
	}{
		{
			name: "a size that differs from the VM's", cluster: "c1", recorded: "record",
			args:  []string{"--vm-cpus", "4"},
			want:  `the VM for cluster "c1" is 8 vCPU, 16 GiB memory, 100 GiB disk; its size cannot change`,
			calls: []string{"preflight"},
		},
		{
			name: "a whole cluster whose shape is lost", cluster: "c1", recorded: "whole",
			want:  "pass the --workers and --disk-count it was created with",
			calls: []string{"preflight"},
		},
		{
			name: "a VM record that cannot be read", cluster: "c1", recorded: "{",
			want:  "repair it, or delete that file and run 'rooket up' again",
			calls: []string{"preflight"},
		},
		{
			name: "a domain rooket did not create", cluster: "c1", foreign: true,
			args:  []string{"--vm"},
			want:  "was not created by rooket",
			calls: []string{"preflight", "state c1", "marked c1"},
		},
		{
			name: "a name an image build uses", cluster: "bake-4242",
			args: []string{"--vm"},
			want: `cluster "bake-4242" cannot run in a VM`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := stubUpHost(t, tc.cluster)
			allPortsBindable(t)
			f := newFakeHypervisor()
			useFakeHypervisor(t, f)
			f.guest = upGuest(t)
			if tc.recorded != "" {
				if err := writeMode(tc.cluster, modeVM); err != nil {
					t.Fatal(err)
				}
				existingVM(t, tc.cluster, recordedVM)
				if err := writeRegistryPort(tc.cluster, h.port); err != nil {
					t.Fatal(err)
				}
				f.setDomain(tc.cluster, vm.ShutOff, true)
				switch tc.recorded {
				case "record":
				case "whole":
					kc, err := kubeconfigPath(tc.cluster)
					if err != nil {
						t.Fatal(err)
					}
					writeFile(t, kc, "")
					if err := os.Remove(filepath.Join(filepath.Dir(kc), shapeFile)); err != nil {
						t.Fatal(err)
					}
				default:
					dir, err := stateDirPath(tc.cluster)
					if err != nil {
						t.Fatal(err)
					}
					writeFile(t, filepath.Join(dir, vmRecordFile), tc.recorded)
				}
			}
			if tc.foreign {
				f.setDomain(tc.cluster, vm.ShutOff, false)
			}

			args := append([]string{"--name", tc.cluster, "--rook-version", "v1.20.7", "--skip-deploy"}, tc.args...)
			out, err := runUp(t, args...)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("up %v = %v, want %q\n%s", tc.args, err, tc.want, out)
			}
			requireCalls(t, f, tc.calls...)
			requireNoCommands(t, h.calls(t), "virsh", "qemu-img", "ssh", "truncate", "targetcli", "iscsiadm", "sudo", "pkexec")
			if tc.recorded != "" {
				if _, ok := readSource(tc.cluster); ok {
					t.Error("a refused up recorded the cluster's source")
				}
				if p := readRegistryPort(tc.cluster); p != h.port {
					t.Errorf("a refused up changed the registry port to %d, want %d kept", p, h.port)
				}
				return
			}
			if dir, _ := stateDirPath(tc.cluster); dirExists(t, dir) {
				t.Errorf("a refused up left state directory %s", dir)
			}
			if _, err := os.Stat(clusterLockFile(t, tc.cluster)); !errors.Is(err, fs.ErrNotExist) {
				t.Errorf("a refused up left the cluster's lock file (stat: %v)", err)
			}
		})
	}

	// The name is refused only for a cluster in a VM: a kind cluster of that
	// name has no domain to share with a build.
	t.Run("a kind cluster of a name an image build uses", func(t *testing.T) {
		h := stubUpHost(t, "bake-4242")
		f := newFakeHypervisor()
		useFakeHypervisor(t, f)

		out, err := runUp(t, "--name", "bake-4242", "--rook-version", "v1.20.7", "--skip-deploy",
			"--workers", "1", "--registry-port", strconv.Itoa(h.port))
		requireCalls(t, f)
		if err != nil {
			t.Fatalf("up of a kind cluster named bake-4242: %v\n%s", err, out)
		}
	})
}

// A VM that exists and is not shut off still forwards the registry port it
// was started with, whatever its state, so a refused up does not record
// another: not for a VM libvirt paused, nor for a name another domain holds.
func TestUpVMKeepsRegistryPortOfVMNotShutOff(t *testing.T) {
	for _, tc := range []struct {
		name   string
		state  vm.State
		marked bool
		want   string
	}{
		{name: "paused", state: vm.Paused, marked: true, want: "paused"},
		{name: "held by a domain rooket did not create", state: vm.Running, want: "was not created by rooket"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stubUpHost(t, "c1")
			f := newFakeHypervisor()
			useFakeHypervisor(t, f)
			f.guest = upGuest(t)
			if err := writeMode("c1", modeVM); err != nil {
				t.Fatal(err)
			}
			existingVM(t, "c1", recordedVM)
			f.setDomain("c1", tc.state, tc.marked)
			// The VM's network process holds the port.
			ln, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			defer ln.Close()
			held := ln.Addr().(*net.TCPAddr).Port
			if err := writeRegistryPort("c1", held); err != nil {
				t.Fatal(err)
			}
			keep(t, &portProbe)
			portProbe = func(p int) bool { return p != held }

			out, err := runUp(t, "--name", "c1", "--rook-version", "v1.20.7", "--skip-deploy")
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("up = %v, want %q\n%s", err, tc.want, out)
			}
			if p := readRegistryPort("c1"); p != held {
				t.Errorf("a refused up recorded registry port %d, want the VM's %d kept", p, held)
			}
			requireNoCalls(t, f, "define", "start", "shutdown", "destroy", "undefine")
		})
	}
}

func dirExists(t *testing.T, dir string) bool {
	t.Helper()
	_, err := os.Stat(dir)
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	return err == nil
}

// A run that asks for no VM is the kind bring-up it always was: block setup and
// cluster creation on the host, and no hypervisor or libvirt call. $ROOKET_VM
// names only the mode of a cluster that does not exist yet, so for an existing
// kind cluster it changes nothing up runs or prints.
func TestUpKindUnchanged(t *testing.T) {
	args := func(h upHost) []string {
		return []string{"--name", "c1", "--rook-version", "v1.20.7", "--skip-deploy",
			"--workers", "1", "--registry-port", strconv.Itoa(h.port)}
	}

	t.Run("a new cluster", func(t *testing.T) {
		h := stubUpHost(t, "c1")
		f := newFakeHypervisor()
		useFakeHypervisor(t, f)

		out, err := runUp(t, args(h)...)
		if err != nil {
			t.Fatalf("up: %v\n%s", err, out)
		}
		requireCalls(t, f)
		log := h.calls(t)
		requireNoCommands(t, log, "virsh", "qemu-img", "ssh")
		for _, want := range []string{"truncate -s 10G ", "kind create cluster ", "podman pull " + defaultNodeImage} {
			if !slices.ContainsFunc(log, func(l string) bool { return strings.HasPrefix(l, want) }) {
				t.Errorf("the host ran\n%s\nwant a %q", strings.Join(log, "\n"), want)
			}
		}
		requireOutputHas(t, out, "==> [1/4] block setup + node image\n", "==> [2/4] cluster create\n")
		if isVM("c1") {
			t.Error("a kind cluster was recorded as a VM cluster")
		}
		dir, err := stateDirPath("c1")
		if err != nil {
			t.Fatal(err)
		}
		for _, f := range []string{modeFile, vmRecordFile, "vm"} {
			if _, err := os.Stat(filepath.Join(dir, f)); !os.IsNotExist(err) {
				t.Errorf("a kind cluster's state directory has %s (stat: %v)", f, err)
			}
		}
	})

	// The same existing kind cluster, brought up again with and without
	// $ROOKET_VM, each on a host of its own.
	runs := map[string]struct{ log, out []string }{}
	for _, env := range []string{"", "1"} {
		t.Run("ROOKET_VM="+env, func(t *testing.T) {
			h := stubUpHost(t, "c1")
			f := newFakeHypervisor()
			useFakeHypervisor(t, f)
			if err := writeShape("c1", clusterShape{Workers: 1, DiskCount: 1, IQNDate: "2003-01", IPFamily: "ipv4"}); err != nil {
				t.Fatal(err)
			}
			if err := writeRegistryPort("c1", h.port); err != nil {
				t.Fatal(err)
			}
			t.Setenv("ROOKET_VM", env)

			out, err := runUp(t, args(h)...)
			if err != nil {
				t.Fatalf("up: %v\n%s", err, out)
			}
			requireCalls(t, f)
			log := h.calls(t)
			requireNoCommands(t, log, "virsh", "qemu-img", "ssh")
			if isVM("c1") {
				t.Error("an existing kind cluster was recorded as a VM cluster")
			}
			normal := hostNormalizer(h)
			normalLog := make([]string, len(log))
			for i, l := range log {
				normalLog[i] = normal(l)
			}
			// The stubs log from concurrent steps.
			slices.Sort(normalLog)
			runs[env] = struct{ log, out []string }{normalLog, strings.Split(normal(out), "\n")}
		})
	}
	without, with := runs[""], runs["1"]
	if without.log == nil || with.log == nil {
		t.Fatal("a run did not finish")
	}
	if !slices.Equal(without.log, with.log) {
		t.Errorf("with ROOKET_VM=1 the host ran\n%s\nwant what it ran without:\n%s",
			strings.Join(with.log, "\n"), strings.Join(without.log, "\n"))
	}
	if !slices.Equal(without.out, with.out) {
		t.Errorf("with ROOKET_VM=1 up printed\n%s\nwant what it printed without:\n%s",
			strings.Join(with.out, "\n"), strings.Join(without.out, "\n"))
	}
}

// durationRE matches a duration up prints, which differs from run to run.
var durationRE = regexp.MustCompile(`\b(in|after) [0-9][0-9.µnmsh]*`)

// hostNormalizer returns a function that replaces what differs between two
// stubbed hosts in a log or output — the host's directory, the registry port
// and the step durations — with placeholders.
func hostNormalizer(h upHost) func(string) string {
	port := strconv.Itoa(h.port)
	return func(s string) string {
		s = strings.ReplaceAll(s, h.root, "<root>")
		s = strings.ReplaceAll(s, port, "<port>")
		return durationRE.ReplaceAllString(s, "$1 <duration>")
	}
}

// A VM whose memory libvirt saved comes back forwarding the registry port it
// had, so another must not be recorded, even while something else has that one.
func TestVMRegistryPortOfASavedVM(t *testing.T) {
	for _, tt := range []struct {
		saved    bool
		recorded bool
		moved    bool
		err      string
	}{
		{saved: true, recorded: true},
		{saved: false, recorded: true, moved: true},
		{saved: true, err: "managedsave-remove rooket-c1"},
	} {
		t.Run(fmt.Sprintf("%+v", tt), func(t *testing.T) {
			f := newFakeHypervisor()
			newVMCluster(t, f, "c1")
			existingVM(t, "c1", recordedVM)
			f.setDomain("c1", vm.ShutOff, true)
			f.domains["c1"].saved = tt.saved
			taken, err := net.Listen("tcp", ":0")
			if err != nil {
				t.Fatal(err)
			}
			defer taken.Close()
			port := taken.Addr().(*net.TCPAddr).Port
			if tt.recorded {
				if err := writeRegistryPort("c1", port); err != nil {
					t.Fatal(err)
				}
			}
			got, err := vmRegistryPort(io.Discard, "c1", 0, false)
			if tt.err != "" {
				if err == nil || !strings.Contains(err.Error(), tt.err) {
					t.Errorf("vmRegistryPort = %v, want %q", err, tt.err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if moved := got != port; moved != tt.moved || readRegistryPort("c1") != got {
				t.Errorf("vmRegistryPort = %d with %d recorded, want moved: %v", got, readRegistryPort("c1"), tt.moved)
			}
		})
	}
}

func TestUpVMWarnsOfASmallDataDisk(t *testing.T) {
	for _, tt := range []struct {
		disk, workers int
		made, warns   bool
	}{
		{disk: 6, workers: 1, warns: true},
		{disk: 30, workers: 1},
		{disk: 0, workers: 8},
		{disk: 0, workers: 9, warns: true},
		{disk: 6, workers: 1, made: true},
	} {
		t.Run(fmt.Sprintf("%+v", tt), func(t *testing.T) {
			f := newFakeHypervisor()
			newVMCluster(t, f, "c1")
			if tt.made {
				existingVM(t, "c1", recordedVM)
			}
			var out strings.Builder
			u := &upVM{half: guestHalf{name: "c1", block: true, workers: tt.workers, diskCount: 1, diskSizeGB: 10}, requestedPort: 5007, size: vmSize{DataDiskGB: tt.disk}}
			f.fail = map[string]error{"start": errors.New("not started")}
			if err := u.start(&out); err == nil {
				t.Fatal("start succeeded")
			}
			if warned := strings.Contains(out.String(), strconv.Itoa(tt.workers*10)+" GiB of OSD disks"); warned != tt.warns {
				t.Errorf("warned = %v, want %v: %s", warned, tt.warns, out.String())
			}
		})
	}
}

func TestUpVMWarnsOfTooLittleMemoryForCeph(t *testing.T) {
	for _, tt := range []struct {
		memory int
		ceph   bool
		warns  bool
	}{{8192, true, true}, {8192, false, false}, {12288, true, false}, {0, true, false}} {
		newVMCluster(t, newFakeHypervisor(), "c1")
		var out strings.Builder
		u := &upVM{half: guestHalf{name: "c1"}, size: vmSize{MemoryMiB: tt.memory}, ceph: tt.ceph}
		if err := u.warnSmall(&out); err != nil {
			t.Fatal(err)
		}
		if warned := strings.Contains(out.String(), "GiB Ceph asks for"); warned != tt.warns {
			t.Errorf("%d MiB, Ceph %v: warned = %v, want %v", tt.memory, tt.ceph, warned, tt.warns)
		}
	}
	keep(t, &upSkipDeploy)
	for _, skip := range []bool{true, false} {
		upSkipDeploy = skip
		if u := newUpVM(upCmd, "c1", cluster.IPv4, false); u.ceph == skip {
			t.Errorf("--skip-deploy=%v: Ceph = %v", skip, u.ceph)
		}
	}
}
