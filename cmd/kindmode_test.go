package cmd

import (
	"fmt"
	"io"
	"math/rand/v2"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/jhoblitt/rooket/internal/registry"
)

// A kind cluster built from a clone has its block setup, node-image pull and
// cluster creation run on the host beside make, as before VM mode, unless
// block setup must prompt for root: then they run first, alone, so that the
// prompt is not lost in make's output. $ROOKET_VM changes nothing of it for a
// cluster that exists.
func TestUpKindOverlapsTheBuildUnlessBlockSetupPrompts(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("block setup never prompts root")
	}
	// Found before the stubbed host leaves nothing else on PATH.
	ln, err := exec.LookPath("ln")
	if err != nil {
		t.Fatal(err)
	}
	const overlapped = "==> [1-2/4] block setup + node image + cluster create (concurrent with [3/4] build)\n"
	const first, beside = "==> [1/4] block setup + node image\n", "==> [2/4] cluster create (concurrent with [3/4] build)\n"
	tests := []struct {
		name     string
		prompts  bool
		existing bool   // c1 is a kind cluster already
		rooketVM string // $ROOKET_VM
	}{
		{name: "block setup needs no prompt"},
		{name: "block setup must prompt", prompts: true},
		{name: "an existing cluster, ROOKET_VM=1", existing: true, rooketVM: "1"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h := stubUpHost(t, "c1")
			f := newFakeHypervisor()
			useFakeHypervisor(t, f)
			t.Setenv("ROOKET_VM", tt.rooketVM)
			if tt.existing {
				if err := writeShape("c1", clusterShape{Workers: 1, DiskCount: 1, IQNDate: "2003-01", IPFamily: "ipv4"}); err != nil {
					t.Fatal(err)
				}
				if err := writeRegistryPort("c1", h.port); err != nil {
					t.Fatal(err)
				}
			}
			bin := filepath.Join(h.root, "bin")
			writeStub(t, bin, "make", fmt.Sprintf("printf 'make %%s\\n' \"$*\" >> %q\necho '=== container build build-0/ceph-amd64'", h.log))
			if tt.prompts {
				// The worker's disk is not attached yet, and sudo needs a
				// password, so only pkexec can attach it, and it prompts.
				iqn := "iqn.2003-01.local.rooket:c1-worker0-disk0"
				link := filepath.Join(h.root, "bypath", iscsiByPathPrefix+iqn+iscsiByPathSuffix)
				dev, err := os.Readlink(link)
				if err != nil {
					t.Fatal(err)
				}
				if err := os.Remove(link); err != nil {
					t.Fatal(err)
				}
				writeStub(t, bin, "sudo", fmt.Sprintf("printf 'sudo %%s\\n' \"$*\" >> %q\nexit 1", h.log))
				writeStub(t, bin, "pkexec", fmt.Sprintf("printf 'pkexec %%s\\n' \"$*\" >> %q\n%q -s %q %q", h.log, ln, dev, link))
			}

			out, err := runUp(t, "--name", "c1", "--dir", t.TempDir(), "--force-build", "--skip-deploy",
				"--workers", "1", "--registry-port", strconv.Itoa(h.port))
			if err != nil {
				t.Fatalf("up: %v\n%s", err, out)
			}
			requireCalls(t, f)
			log := h.calls(t)
			requireNoCommands(t, log, "virsh", "qemu-img", "ssh")
			for _, want := range []string{"make ", "truncate -s 10G ", "kind create cluster "} {
				if !slices.ContainsFunc(log, func(l string) bool { return strings.HasPrefix(l, want) }) {
					t.Errorf("the host ran\n%s\nwant a %q", strings.Join(log, "\n"), want)
				}
			}
			prompted := slices.ContainsFunc(log, func(l string) bool { return strings.HasPrefix(l, "pkexec ") })
			if prompted != tt.prompts {
				t.Errorf("block setup ran pkexec: %v, want %v; the host ran\n%s", prompted, tt.prompts, strings.Join(log, "\n"))
			}

			if !tt.prompts {
				requireOutputHas(t, out, overlapped)
				return
			}
			i, j := strings.Index(out, first), strings.Index(out, beside)
			if i < 0 || j < i {
				t.Errorf("up printed\n%s\nwant %q, then %q", out, first, beside)
			}
			if strings.Contains(out, overlapped) {
				t.Errorf("up ran a block setup that prompts beside make; it printed\n%s", out)
			}
		})
	}
}

// writeStub replaces the command name in bin with a shell script running body.
func writeStub(t *testing.T, bin, name, body string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(bin, name), []byte("#!/bin/sh\n"+body+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
}

// The repair of a kind cluster's recorded registry port asks this run's engine
// about the registry, as it did before VM mode, and no hypervisor: a port the
// cluster's own running registry holds is kept, and one something else holds
// is given up, along with the stopped registry that cannot be started on it.
// That a kind up comes here, whatever $ROOKET_VM says, and not to a VM's
// forwarded port is TestUpRepairsAKindRegistryPortHeldElsewhere's to show.
func TestRegistryPortRepairKindUnchanged(t *testing.T) {
	const name = "c1"
	reg := registry.ContainerName(name)
	listing := "ps -a --filter name=^" + reg + "$ --format {{.Names}}"
	tests := []struct {
		name      string
		podman    func(held int) string // the stub's answers
		kept      bool
		wantCalls []string
	}{
		{
			name: "its running registry holds it",
			podman: func(held int) string {
				return fmt.Sprintf("case \"$1\" in\ninspect) echo true ;;\nport) echo 127.0.0.1:%d ;;\nesac", held)
			},
			kept:      true,
			wantCalls: []string{"inspect -f {{.State.Running}} " + reg, "port " + reg + " 5000/tcp"},
		},
		{
			name: "something else holds it and its registry is stopped",
			podman: func(int) string {
				return fmt.Sprintf("case \"$1\" in\ninspect) echo false ;;\nps) echo %s ;;\nesac", reg)
			},
			wantCalls: []string{"inspect -f {{.State.Running}} " + reg, listing, listing, "rm -f -v " + reg},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("HOME", t.TempDir())
			f := newFakeHypervisor()
			useFakeHypervisor(t, f)
			allPortsBindable(t)
			ln, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = ln.Close() })
			held := ln.Addr().(*net.TCPAddr).Port
			if err := writeRegistryPort(name, held); err != nil {
				t.Fatal(err)
			}
			logPath := stubPodman(t, tt.podman(held))

			got, err := reserveRegistryPort(io.Discard, name, reg, 0, false)
			if err != nil {
				t.Fatalf("reserveRegistryPort: %v", err)
			}
			// allPortsBindable makes 5001 the first free port.
			want := 5001
			if tt.kept {
				want = held
			}
			if got != want || readRegistryPort(name) != want {
				t.Errorf("port = %d, recorded %d; want %d", got, readRegistryPort(name), want)
			}
			if got := logLines(calls(t, logPath)); !slices.Equal(got, tt.wantCalls) {
				t.Errorf("podman ran %q, want %q", got, tt.wantCalls)
			}
			requireCalls(t, f)
		})
	}
}

// A kind up whose recorded registry port something else now holds repairs it
// as it did before VM mode, whatever $ROOKET_VM says: its registry moves to
// the first free port from 5001, and no hypervisor is asked anything.
func TestUpRepairsAKindRegistryPortHeldElsewhere(t *testing.T) {
	for _, rooketVM := range []string{"", "1"} {
		t.Run("ROOKET_VM="+rooketVM, func(t *testing.T) {
			h := stubUpHost(t, "c1")
			f := newFakeHypervisor()
			useFakeHypervisor(t, f)
			t.Setenv("ROOKET_VM", rooketVM)
			if err := writeShape("c1", clusterShape{Workers: 1, DiskCount: 1, IQNDate: "2003-01", IPFamily: "ipv4"}); err != nil {
				t.Fatal(err)
			}
			ln, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = ln.Close() })
			held := ln.Addr().(*net.TCPAddr).Port
			if err := writeRegistryPort("c1", held); err != nil {
				t.Fatal(err)
			}
			// The only port the search finds free is one the test can serve
			// the moved registry on.
			free := freePortFrom(t, 5001)
			keep(t, &portProbe)
			portProbe = func(p int) bool { return p == free }
			serveRegistryWhenRun(t, h.log, registry.ContainerName("c1"), free)

			out, err := runUp(t, "--name", "c1", "--rook-version", "v1.20.7", "--skip-deploy", "--workers", "1")
			if err != nil {
				t.Fatalf("up: %v\n%s", err, out)
			}
			requireOutputHas(t, out, fmt.Sprintf("recorded registry port %d is now in use elsewhere; using %d instead\n", held, free))
			if p := readRegistryPort("c1"); p != free {
				t.Errorf("recorded registry port %d, want %d", p, free)
			}
			requireCalls(t, f)
			requireNoCommands(t, h.calls(t), "virsh", "qemu-img", "ssh")
		})
	}
}

// freePortFrom returns a port that this host can bind among the thousand from
// start that freePortFor searches. It begins at a random one, so that two runs
// of the tests on one host do not take the same.
func freePortFrom(t *testing.T, start int) int {
	t.Helper()
	first := rand.IntN(1000)
	for i := range 1000 {
		p := start + (first+i)%1000
		if ln, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", p)); err == nil {
			_ = ln.Close()
			return p
		}
	}
	t.Skipf("no free port in [%d, %d)", start, start+1000)
	return 0
}

// k, helm, wait and deploy on a kind cluster that is down fail as they did
// before VM mode, whatever $ROOKET_VM says, and ask neither a hypervisor nor
// virsh why.
func TestClusterCommandsKindUnchanged(t *testing.T) {
	const name = "k1"
	commands := []struct {
		name string
		run  func(t *testing.T) error
	}{
		{"k", func(*testing.T) error { return kubectlCmd.RunE(kubectlCmd, []string{"get", "nodes"}) }},
		{"helm", func(*testing.T) error { return helmCmd.RunE(helmCmd, []string{"list"}) }},
		{"wait", func(t *testing.T) error {
			setWaitFlags(t, name)
			return waitCmd.RunE(waitCmd, nil)
		}},
	}
	for _, c := range commands {
		for _, rooketVM := range []string{"", "1"} {
			t.Run(fmt.Sprintf("%s, ROOKET_VM=%s", c.name, rooketVM), func(t *testing.T) {
				t.Setenv("HOME", t.TempDir())
				t.Setenv("ROOKET_VM", rooketVM)
				t.Setenv("ROOKET_NAME", name)
				t.Setenv("KUBECONFIG", "")
				f := newFakeHypervisor()
				useFakeHypervisor(t, f)
				bin := t.TempDir()
				log := filepath.Join(bin, "calls.log")
				writeVirshStub(t, log)
				t.Setenv("PATH", bin)
				if err := writeShape(name, clusterShape{Workers: 1, DiskCount: 1, IQNDate: "2003-01"}); err != nil {
					t.Fatal(err)
				}
				if err := writeRegistryPort(name, 5001); err != nil {
					t.Fatal(err)
				}
				kc, err := kubeconfigPath(name)
				if err != nil {
					t.Fatal(err)
				}

				var runErr error
				captureStdout(t, func() { runErr = c.run(t) })
				want := fmt.Sprintf("no kubeconfig for cluster %q at %s (is it up?)", name, kc)
				if runErr == nil || runErr.Error() != want {
					t.Errorf("%s = %v, want %q", c.name, runErr, want)
				}
				requireCalls(t, f)
				if got := calls(t, log); got != "" {
					t.Errorf("%s ran\n%s", c.name, got)
				}
			})
		}
	}

	// deploy has no check of its own that the cluster is up: the operator
	// chart's helm run finds it down, and helm's failure is deploy's.
	const unreachable = "Error: Kubernetes cluster unreachable"
	for _, rooketVM := range []string{"", "1"} {
		t.Run("deploy, ROOKET_VM="+rooketVM, func(t *testing.T) {
			f := newFakeHypervisor()
			_, log := stubDeployHost(t, name, f)
			t.Setenv("ROOKET_VM", rooketVM)
			bin := filepath.Dir(log)
			writeStub(t, bin, "helm", fmt.Sprintf("printf 'helm %%s\\n' \"$*\" >> %q\n"+
				"case \"$*\" in *upgrade*) echo %q; exit 1 ;; esac", log, unreachable))
			writeVirshStub(t, log)

			var runErr error
			out := captureStdout(t, func() { runErr = deployCmd.RunE(deployCmd, nil) })
			if runErr == nil || runErr.Error() != "exit status 1" {
				t.Errorf("deploy = %v, want helm's exit status 1", runErr)
			}
			if !strings.Contains(out, unreachable) {
				t.Errorf("deploy printed\n%s\nwant helm's %q", out, unreachable)
			}
			requireCalls(t, f)
			if got := calls(t, log); strings.Contains(got, "virsh ") {
				t.Errorf("deploy ran\n%s", got)
			}
		})
	}
}

// The flags block setup and cluster delete refuse for a VM cluster still work
// for a kind cluster, whatever $ROOKET_VM says, and on the host: block setup
// --data-dir puts the disk images where it names, cluster delete deletes the
// kind cluster and zaps its disk images, and cluster delete --zap=false
// deletes it and leaves them as they were.
func TestStepwiseKindFlagsUnchanged(t *testing.T) {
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

			dataDir := t.TempDir()
			if out, err := runStep(t, blockSetupCmd, "--name", "c1", "--data-dir", dataDir); err != nil {
				t.Fatalf("block setup --data-dir: %v\n%s", err, out)
			}
			if want := "truncate -s 10G " + filepath.Join(dataDir, "worker0-disk0.img"); !slices.Contains(h.calls(t), want) {
				t.Errorf("block setup --data-dir ran\n%s\nwant %q", strings.Join(h.calls(t), "\n"), want)
			}

			dir, err := stateDirPath("c1")
			if err != nil {
				t.Fatal(err)
			}
			img := filepath.Join(dir, "worker0-disk0.img")
			// The default before --zap=false: runStep restores the flag only
			// when the test ends.
			for _, tc := range []struct {
				args   []string
				zapped bool
			}{
				{zapped: true},
				{args: []string{"--zap=false"}},
			} {
				if err := os.WriteFile(img, []byte("an OSD"), 0o644); err != nil {
					t.Fatal(err)
				}
				before := len(h.calls(t))
				out, err := runStep(t, deleteCmd, append([]string{"--name", "c1"}, tc.args...)...)
				if err != nil {
					t.Fatalf("cluster delete %v: %v\n%s", tc.args, err, out)
				}
				if log := h.calls(t)[before:]; !slices.Contains(log, "kind delete cluster --name c1") {
					t.Errorf("cluster delete %v ran\n%s\nwant the kind cluster deleted on the host", tc.args, strings.Join(log, "\n"))
				}
				data, err := os.ReadFile(img)
				if err != nil {
					t.Fatal(err)
				}
				if zapped := string(data) != "an OSD"; zapped != tc.zapped {
					t.Errorf("cluster delete %v zapped %s: %v, want %v; it printed\n%s", tc.args, img, zapped, tc.zapped, out)
				}
				if !strings.HasSuffix(out, "cluster \"c1\" deleted\n") {
					t.Errorf("cluster delete %v printed\n%s\nwant it to end saying the cluster is deleted", tc.args, out)
				}
			}
			requireCalls(t, f)
			requireNoCommands(t, h.calls(t), "virsh", "qemu-img", "ssh")
			if isVM("c1") {
				t.Error("a kind cluster was recorded as a VM cluster")
			}
		})
	}
}

// ceph-config of a host-networked kind cluster writes its ceph.conf whatever
// $ROOKET_VM says, and asks no hypervisor: its refusal is a VM cluster's alone.
func TestCephConfigKindUnchanged(t *testing.T) {
	for _, env := range []string{"", "1"} {
		t.Run("ROOKET_VM="+env, func(t *testing.T) {
			t.Setenv("HOME", t.TempDir())
			t.Setenv("KUBECONFIG", "")
			t.Setenv("ROOKET_VM", env)
			f := newFakeHypervisor()
			useFakeHypervisor(t, f)
			writeKubeconfig(t, "k1")
			out := filepath.Join(t.TempDir(), "ceph")
			setCephConfigFlags(t, "k1", out)
			stubKubectl(t, hostNetworked(1))

			var err error
			captureStdout(t, func() { err = cephConfigCmd.RunE(cephConfigCmd, nil) })
			if err != nil {
				t.Fatalf("ceph-config: %v", err)
			}
			if _, err := os.Stat(filepath.Join(out, "ceph.conf")); err != nil {
				t.Errorf("ceph-config wrote no ceph.conf: %v", err)
			}
			requireCalls(t, f)
		})
	}
}
