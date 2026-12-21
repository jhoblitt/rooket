package cmd

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"

	"github.com/jhoblitt/rooket/internal/registry"
	"github.com/jhoblitt/rooket/internal/vm"
)

// vmSweepHost gives the test a fresh stubbed host, h, with f as the
// hypervisor and a VM image cache of its own, and returns the stubs' log and
// the cache.
func vmSweepHost(t *testing.T, f *fakeHypervisor, h downHost) (log, cache string) {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	allPortsBindable(t)
	useFakeHypervisor(t, f)
	log = stubDownHost(t, h)
	cache, err := vm.CacheDir()
	if err != nil {
		t.Fatal(err)
	}
	return log, cache
}

// addVMCluster gives the host VM cluster name as up leaves it, its VM in
// state and rooket's: its mode, its VM's files and its record naming image,
// its kubeconfig, and its entry in the record of rooket's domains.
func addVMCluster(t *testing.T, f *fakeHypervisor, name string, state vm.State, image string) testVMFiles {
	t.Helper()
	if err := writeMode(name, modeVM); err != nil {
		t.Fatal(err)
	}
	r := recordedVM
	r.Image = image
	files := existingVM(t, name, r)
	writeKubeconfig(t, name)
	addLeftover(t, f, name, state, true)
	return files
}

// recordTakenDown records VM cluster name as taken down, as down does before
// it stops the VM.
func recordTakenDown(t *testing.T, name string) {
	t.Helper()
	r := readVMRecordOK(t, name)
	r.Down = true
	if err := writeVMRecord(name, r); err != nil {
		t.Fatal(err)
	}
}

// addLeftover records a domain for cluster name in the record of rooket's
// domains, the domain in state and carrying rooket's marker or not. Unless
// the test gives name a state directory, the domain is a leftover.
func addLeftover(t *testing.T, f *fakeHypervisor, name string, state vm.State, marked bool) {
	t.Helper()
	if err := recordDomain(name); err != nil {
		t.Fatal(err)
	}
	if state != vm.Absent {
		f.setDomain(name, state, marked)
	}
}

// requireNotNamed fails the test if a line of the stubs' log names cluster.
func requireNotNamed(t *testing.T, log, cluster string) {
	t.Helper()
	for line := range strings.SplitSeq(log, "\n") {
		if strings.Contains(line, cluster) {
			t.Errorf("the host ran %q for %s", line, cluster)
		}
	}
}

// requireCall fails the test unless the fake's log holds call, and returns
// where.
func requireCall(t *testing.T, f *fakeHypervisor, call string) int {
	t.Helper()
	i := slices.Index(f.log(), call)
	if i < 0 {
		t.Errorf("hypervisor calls = %q, want %q among them", f.log(), call)
	}
	return i
}

// requireNoCallFor fails the test if the fake's log holds a call for cluster.
func requireNoCallFor(t *testing.T, f *fakeHypervisor, cluster string) {
	t.Helper()
	for _, c := range f.log() {
		if _, name, _ := strings.Cut(c, " "); name == cluster {
			t.Errorf("hypervisor calls = %q, want none for %s", f.log(), cluster)
			return
		}
	}
}

// cacheLockHeld reports whether anyone, this process included, holds the VM
// image cache's lock, by trying it through an open file description of its
// own and letting go at once.
func cacheLockHeld(t *testing.T, cache string) bool {
	t.Helper()
	f, err := os.Open(filepath.Join(cache, ".lock"))
	if err != nil {
		return false
	}
	defer f.Close()
	return errors.Is(syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB), syscall.EWOULDBLOCK)
}

// sweepCommands are the two commands that act on every cluster at once, each
// as a run of it that removes whatever it can.
var sweepCommands = []struct {
	name string
	down bool // the command is down --all, which fails when it leaves a cluster
	run  func(t *testing.T) (string, error)
}{
	{"prune", false, func(t *testing.T) (string, error) { return runPrune(t, "--force") }},
	{"down --all --delete-disks", true, func(t *testing.T) (string, error) {
		return runDown(t, "--all", "--delete-disks", "--force")
	}},
}

// requireSweepResult fails the test unless a sweep's error is what it should
// be: down --all, when left says it left cluster name, fails naming it, and
// otherwise, and prune always, succeeds.
func requireSweepResult(t *testing.T, command string, down bool, err error, name string, left bool) {
	t.Helper()
	switch {
	case down && left:
		if err == nil || !strings.Contains(err.Error(), name) {
			t.Errorf("%s = %v, want it to fail naming %s", command, err, name)
		}
	case err != nil:
		t.Errorf("%s = %v, want success", command, err)
	}
}

// A domain named as rooket names a cluster's, but without rooket's marker, or
// whose marker virsh cannot read, is never stopped, forced off or undefined by
// prune or down --all --delete-disks, whether or not the cluster has a state
// dir, and it stays recorded. Each command says why it leaves the domain, and
// down --all fails when it could not take down a cluster it set out to. This
// drives the real virsh calls, against a stub that reports the domain running.
func TestNeverTouchesUnmarkedDomain(t *testing.T) {
	const name = "foo"
	markers := []struct{ name, script, says string }{
		{"no marker", "echo", "not created by rooket"},
		{"an unreadable marker", "echo 'error: internal error: cannot parse metadata' >&2; exit 1", "cannot parse metadata"},
	}
	for _, c := range sweepCommands {
		for _, m := range markers {
			for _, withState := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s, %s, state dir %v", c.name, m.name, withState), func(t *testing.T) {
					t.Setenv("HOME", t.TempDir())
					t.Setenv("XDG_CACHE_HOME", t.TempDir())
					keep(t, &hv)
					hv = libvirtHypervisor{}
					log := stubDownHost(t, downHost{})
					virsh := fmt.Sprintf("#!/bin/sh\nprintf 'virsh %%s\\n' \"$*\" >> %q\ncase \"$3\" in\ndomstate) echo running ;;\nmetadata) %s ;;\nesac\nexit 0\n", log, m.script)
					if err := os.WriteFile(filepath.Join(filepath.Dir(log), "virsh"), []byte(virsh), 0o755); err != nil {
						t.Fatal(err)
					}
					if err := recordDomain(name); err != nil {
						t.Fatal(err)
					}
					var files testVMFiles
					if withState {
						if err := writeMode(name, modeVM); err != nil {
							t.Fatal(err)
						}
						files = existingVM(t, name, recordedVM)
					}

					var out string
					var err error
					captureStderr(t, func() { out, err = c.run(t) })
					if !strings.Contains(out, vm.DomainName(name)) || !strings.Contains(out, m.says) {
						t.Errorf("%s printed\n%s\nwant it to say it leaves %s, as %s", c.name, out, vm.DomainName(name), m.says)
					}
					// down --all leaves a domain without the marker out of its
					// plan, but tries to remove anything else it may own.
					requireSweepResult(t, c.name, c.down, err, name, withState || m.name != "no marker")
					got := calls(t, log)
					if !strings.Contains(got, "virsh -c "+vm.URI+" domstate "+vm.DomainName(name)) {
						t.Fatalf("%s never asked virsh about %s:\n%s", c.name, vm.DomainName(name), got)
					}
					for _, verb := range []string{"shutdown", "destroy", "undefine"} {
						if strings.Contains(got, "virsh -c "+vm.URI+" "+verb+" ") {
							t.Errorf("%s ran virsh %s on a domain rooket did not create:\n%s", c.name, verb, got)
						}
					}
					if names, _ := recordedDomains(); !slices.Equal(names, []string{name}) {
						t.Errorf("the record of rooket's VMs holds %q, want [%s]", names, name)
					}
					if withState {
						requireKept(t, files)
					}
				})
			}
		}
	}
}

// An image build that was interrupted, as by Ctrl-C, leaves its throwaway VM
// running and recorded with no state dir. The next build removes it, holding
// the image cache's lock, which every build holds while it runs, and so
// proves no build of its own is behind it, and the leftover's own lock; it
// goes through the sweeps' guarded removal, so a domain rooket did not create
// is left alone, as is a cluster of such a name that has a state dir.
func TestPreparedRemovesInterruptedBuilds(t *testing.T) {
	const left, foreign, withState = "bake-4242", "bake-4343", "bake-4444"
	// A build in another image cache, whose lock says nothing here, and a
	// cluster that has lost its state dir.
	const alive, cluster = "bake-4545", "vm-c1"
	keep(t, &bakeAlive)
	bakeAlive = func(n string) bool { return n == alive }
	f := newFakeHypervisor()
	log, cache := vmSweepHost(t, f, downHost{})
	root, err := stateDirRoot()
	if err != nil {
		t.Fatal(err)
	}
	addLeftover(t, f, left, vm.Running, true)
	addLeftover(t, f, foreign, vm.Running, false)
	addLeftover(t, f, withState, vm.ShutOff, true)
	addLeftover(t, f, alive, vm.Running, true)
	addLeftover(t, f, cluster, vm.Running, true)
	if err := writeMode(withState, modeVM); err != nil {
		t.Fatal(err)
	}
	// The build itself asks libvirt about its own domain, through virsh.
	virsh := fmt.Sprintf("#!/bin/sh\nprintf 'virsh %%s\\n' \"$*\" >> %q\n[ \"$3\" = list ] && exit 0\necho \"error: failed to get domain '$4'\" >&2\nexit 1\n", log)
	if err := os.WriteFile(filepath.Join(filepath.Dir(log), "virsh"), []byte(virsh), 0o755); err != nil {
		t.Fatal(err)
	}
	prepared, err := vm.PreparedPath(cache)
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, prepared, "")
	f.hook = func(call string) {
		verb, n, _ := strings.Cut(call, " ")
		if (verb == "destroy" || verb == "undefine") && (!clusterLockHeld(t, root, n) || !cacheLockHeld(t, cache)) {
			t.Errorf("%q ran without the lock of the cluster and of the image cache", call)
		}
	}

	var out strings.Builder
	path, err := libvirtHypervisor{}.Prepared(t.Context(), &out, 2201)
	if err != nil || path != prepared {
		t.Fatalf("Prepared = %q, %v; want %s\n%s", path, err, prepared, out.String())
	}
	requireCall(t, f, "destroy "+left)
	requireCall(t, f, "undefine "+left)
	for _, c := range f.log() {
		if verb, n, _ := strings.Cut(c, " "); n != left && verb != "state" && verb != "marked" {
			t.Errorf("hypervisor calls = %q, want only questions for the rest", f.log())
		}
	}
	if want := "removed " + vm.DomainName(left); !strings.Contains(out.String(), want) {
		t.Errorf("Prepared printed\n%s\nwant %q", out.String(), want)
	}
	if names, err := recordedDomains(); err != nil || !slices.Equal(names, []string{foreign, withState, alive, cluster}) {
		t.Errorf("the record of rooket's VMs holds %q (%v), want [%s %s]", names, err, foreign, withState)
	}
	requireFileGone(t, clusterLockFile(t, left))
}

// A VM cluster whose mode record was lost is told by the VM's files in its
// state dir, here only its directory of disks. down --all --delete-disks
// takes it down as the VM cluster it is: its VM removed through vmRemove while
// its state dir still holds the disks, under its lock, then the state dir,
// with no kind or iSCSI teardown naming it. prune treats it as the VM cluster
// it is too, and keeps it: with its VM record lost, nothing says the cluster
// was taken down, so its shut-off VM is as live as one a host reboot stopped.
// A domain of its name that rooket did not create is not touched, and the
// command says so.
func TestSweepsTakeDownAVMClusterWhoseModeRecordIsLost(t *testing.T) {
	const name = "vm-lost-mode"
	for _, c := range sweepCommands {
		for _, marked := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s, domain marked %v", c.name, marked), func(t *testing.T) {
				f := newFakeHypervisor()
				log, _ := vmSweepHost(t, f, downHost{lio: map[string]string{name + "-worker0-disk0": "/gone/worker0-disk0.img"}})
				files := lostModeVMCluster(t, f, name, vm.ShutOff, marked)
				dir := filepath.Dir(files.dir)
				root := filepath.Dir(dir)
				f.hook = func(call string) {
					if verb, n, _ := strings.Cut(call, " "); n == name && (verb == "destroy" || verb == "undefine") {
						if _, err := os.Stat(files.dir); err != nil {
							t.Errorf("at %q the VM's disks are gone: %v", call, err)
						}
						if !clusterLockHeld(t, root, name) {
							t.Errorf("%q ran without the cluster's lock", call)
						}
					}
				}

				out, err := c.run(t)
				requireSweepResult(t, c.name, c.down, err, name, !marked)
				requireNotNamed(t, calls(t, log), name)
				if marked && !c.down {
					requireNoCalls(t, f, "shutdown", "destroy", "undefine")
					requireKept(t, files)
					return
				}
				if !marked {
					requireNoCalls(t, f, "shutdown", "destroy", "undefine")
					requireKept(t, files)
					if !strings.Contains(out, vm.DomainName(name)) || !strings.Contains(out, "not created by rooket") {
						t.Errorf("%s printed\n%s\nwant it to say it leaves %s, which rooket did not create", c.name, out, vm.DomainName(name))
					}
					if names, _ := recordedDomains(); !slices.Equal(names, []string{name}) {
						t.Errorf("the record of rooket's VMs holds %q, want [%s]", names, name)
					}
					return
				}
				requireCall(t, f, "destroy "+name)
				requireCall(t, f, "undefine "+name)
				requireFileGone(t, dir)
				if names, err := recordedDomains(); err != nil || len(names) != 0 {
					t.Errorf("the record of rooket's VMs holds %q (%v), want it empty", names, err)
				}
			})
		}
	}
}

// down --delete-disks takes a VM cluster whose mode record was lost down as
// the VM cluster it is, through vmRemove, and runs no kind or iSCSI teardown
// on the host.
func TestDownTakesDownAVMClusterWhoseModeRecordIsLost(t *testing.T) {
	const name = "c1"
	f := newFakeHypervisor()
	log, _ := vmSweepHost(t, f, downHost{lio: map[string]string{name + "-worker0-disk0": "/gone/worker0-disk0.img"}})
	files := lostModeVMCluster(t, f, name, vm.Running, true)

	out, err := runDown(t, "--name", name, "--delete-disks")
	if err != nil {
		t.Fatalf("down --delete-disks: %v\n%s", err, out)
	}
	destroy, undefine := requireCall(t, f, "destroy "+name), requireCall(t, f, "undefine "+name)
	if destroy >= undefine {
		t.Errorf("hypervisor calls = %q, want the VM forced off, then undefined", f.log())
	}
	requireNoCalls(t, f, "shutdown")
	requireNoHostTeardown(t, calls(t, log))
	requireFileGone(t, filepath.Dir(files.dir))
	requireFileGone(t, clusterLockFile(t, name))
	if names, err := recordedDomains(); err != nil || len(names) != 0 {
		t.Errorf("the record of rooket's VMs holds %q (%v), want it empty", names, err)
	}
}

// lostModeVMCluster gives the host VM cluster name as up leaves it, its
// domain recorded and in state, carrying rooket's marker or not, and then
// takes away its mode record and its VM's record, so only its directory of
// disks says it is a VM cluster.
func lostModeVMCluster(t *testing.T, f *fakeHypervisor, name string, state vm.State, marked bool) testVMFiles {
	t.Helper()
	files := addVMCluster(t, f, name, state, "")
	f.setDomain(name, state, marked)
	dir := filepath.Dir(files.dir)
	for _, p := range []string{filepath.Join(dir, modeFile), filepath.Join(dir, vmRecordFile)} {
		if err := os.Remove(p); err != nil {
			t.Fatal(err)
		}
	}
	return files
}

// A state dir that holds no VM's files is a kind cluster's, whatever the
// record of rooket's domains holds for its name, and so is a live kind
// cluster with no state dir: prune, down --all and down --all --delete-disks
// run the same host commands for such clusters whether the record holds their
// names or not. An entry in the record for a name with no state dir stays a
// leftover, and the code for leftovers deals with it.
func TestSweepsTakeKindClustersDownWhateverTheRecordHolds(t *testing.T) {
	const live, orphan, bare = "k1", "k2", "k3" // live with a state dir; a state dir only; live, rooket's by its registry
	commands := append([]struct {
		name string
		down bool
		run  func(t *testing.T) (string, error)
	}{
		{"down --all", true, func(t *testing.T) (string, error) { return runDown(t, "--all", "--force") }},
	}, sweepCommands...)
	for _, c := range commands {
		t.Run(c.name, func(t *testing.T) {
			runs := map[bool]string{}
			for _, recorded := range []bool{false, true} {
				t.Run(fmt.Sprintf("recorded %v", recorded), func(t *testing.T) {
					f := newFakeHypervisor()
					home := t.TempDir()
					t.Setenv("HOME", home)
					t.Setenv("XDG_CACHE_HOME", filepath.Join(home, ".cache"))
					useFakeHypervisor(t, f)
					root, err := stateDirRoot()
					if err != nil {
						t.Fatal(err)
					}
					log := stubDownHost(t, downHost{
						live:       []string{live, bare},
						containers: []string{registry.ContainerName(live), registry.ContainerName(bare)},
						lio: map[string]string{
							live + "-worker0-disk0":   filepath.Join(root, live, "worker0-disk0.img"),
							orphan + "-worker0-disk0": filepath.Join(root, orphan, "worker0-disk0.img"),
						},
					})
					for _, n := range []string{live, orphan} {
						writeOSDImage(t, n)
					}
					if recorded {
						for _, n := range []string{live, orphan, bare} {
							addLeftover(t, f, n, vm.Absent, false)
						}
					}

					out, err := c.run(t)
					if err != nil {
						t.Fatalf("%s: %v\n%s", c.name, err, out)
					}
					got := calls(t, log)
					if c.down {
						for _, n := range []string{live, bare} {
							if !strings.Contains(got, "kind delete cluster --name "+n+"\n") {
								t.Errorf("%s did not delete the kind cluster %s:\n%s", c.name, n, got)
							}
						}
					} else if !slices.Contains(deletedTargets(got), workerTargets(orphan, 0)[0]) {
						t.Errorf("%s did not tear down the orphan %s:\n%s", c.name, orphan, got)
					}
					// The kind clusters are deleted concurrently, so their
					// commands interleave in either order.
					lines := strings.Split(strings.NewReplacer(home, "<home>", filepath.Dir(log), "<bin>").Replace(got), "\n")
					slices.Sort(lines)
					runs[recorded] = strings.Join(lines, "\n")
				})
			}
			if runs[true] != runs[false] {
				t.Errorf("with the names in the record of rooket's domains, the host ran\n%s\nwant what it ran without:\n%s", runs[true], runs[false])
			}
		})
	}
}

// lostDomainsRecord takes away the record of rooket's domains, as deleting
// its file does; a missing file reads as a record that holds nothing.
func lostDomainsRecord(t *testing.T) {
	t.Helper()
	root, err := stateDirRoot()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(root, domainsFile)); err != nil && !errors.Is(err, fs.ErrNotExist) {
		t.Fatal(err)
	}
}

// A domain is recorded before a VM's disks are made and forgotten only after
// they are removed, so a VM cluster whose state dir holds its VM's disks has,
// or had, a domain, whatever the record of rooket's domains says: with the
// record lost, down --delete-disks, cluster delete, down --all --delete-disks
// and prune still ask libvirt, and its answer rules. A domain of rooket's is
// stopped, and removed before the state dir with the disks goes, by the
// commands that remove one; prune leaves a running one, and a stopped one
// whose cluster was never taken down, which are live. A domain that is not
// there leaves nothing to stop. A domain rooket did not
// create keeps everything. A VM cluster with no disks and no entry in the
// record never had a VM, and is cleared without asking libvirt anything.
func TestLostDomainsRecordStillAsksLibvirt(t *testing.T) {
	const name = "c1"
	type outcome int
	const (
		removed outcome = iota // the VM, if any, then the state dir
		stopped                // the VM stopped, the cluster recorded as down, its disks kept
		kept                   // nothing touched
		refused                // nothing touched, and the command says why
	)
	commands := []struct {
		name string
		run  func(t *testing.T) (string, error)
	}{
		{"down --delete-disks", func(t *testing.T) (string, error) { return runDown(t, "--name", name, "--delete-disks") }},
		{"cluster delete", func(t *testing.T) (string, error) { return runStep(t, deleteCmd, "--name", name) }},
		{"down --all --delete-disks", func(t *testing.T) (string, error) {
			return runDown(t, "--all", "--delete-disks", "--force")
		}},
		{"prune", func(t *testing.T) (string, error) { return runPrune(t, "--force") }},
	}
	for _, tc := range []struct {
		name   string
		disks  bool // the state dir holds the VM's disks
		state  vm.State
		marked bool
		down   bool // the cluster's record says it was taken down
		want   map[string]outcome
	}{
		{name: "a running VM of rooket's", disks: true, state: vm.Running, marked: true,
			want: map[string]outcome{"down --delete-disks": removed, "cluster delete": stopped, "down --all --delete-disks": removed, "prune": kept}},
		{name: "a stopped VM of rooket's", disks: true, state: vm.ShutOff, marked: true,
			want: map[string]outcome{"down --delete-disks": removed, "cluster delete": stopped, "down --all --delete-disks": removed, "prune": kept}},
		{name: "a VM of rooket's stopped by down", disks: true, state: vm.ShutOff, marked: true, down: true,
			want: map[string]outcome{"down --delete-disks": removed, "cluster delete": stopped, "down --all --delete-disks": removed, "prune": removed}},
		{name: "no domain", disks: true, state: vm.Absent,
			want: map[string]outcome{"down --delete-disks": removed, "cluster delete": stopped, "down --all --delete-disks": removed, "prune": removed}},
		{name: "a domain rooket did not create", disks: true, state: vm.ShutOff,
			want: map[string]outcome{"down --delete-disks": refused, "cluster delete": refused, "down --all --delete-disks": refused, "prune": refused}},
		{name: "no disks and no domain", state: vm.Absent,
			want: map[string]outcome{"down --delete-disks": removed, "cluster delete": kept, "down --all --delete-disks": removed, "prune": removed}},
	} {
		for _, c := range commands {
			t.Run(tc.name+", "+c.name, func(t *testing.T) {
				f := newFakeHypervisor()
				vmSweepHost(t, f, downHost{})
				t.Setenv("KUBECONFIG", "")
				var files testVMFiles
				if tc.disks {
					files = addVMCluster(t, f, name, tc.state, "")
					if tc.state != vm.Absent {
						f.setDomain(name, tc.state, tc.marked)
					}
					if tc.down {
						recordTakenDown(t, name)
					}
				} else if err := writeMode(name, modeVM); err != nil {
					t.Fatal(err)
				}
				lostDomainsRecord(t)
				dir, err := stateDirPath(name)
				if err != nil {
					t.Fatal(err)
				}
				f.hook = func(call string) {
					if verb, n, _ := strings.Cut(call, " "); n == name && (verb == "destroy" || verb == "undefine") {
						if _, err := os.Stat(files.dir); err != nil {
							t.Errorf("at %q the VM's disks are gone: %v", call, err)
						}
					}
				}

				out, err := c.run(t)
				want := tc.want[c.name]
				if tc.disks {
					requireCall(t, f, "state "+name)
				} else {
					requireCalls(t, f)
				}
				switch want {
				case removed:
					if err != nil {
						t.Fatalf("%s: %v\n%s", c.name, err, out)
					}
					if tc.state != vm.Absent {
						requireCall(t, f, "undefine "+name)
					}
					requireFileGone(t, dir)
				case stopped:
					if err != nil {
						t.Fatalf("%s: %v\n%s", c.name, err, out)
					}
					if tc.state == vm.Running {
						requireCall(t, f, "shutdown "+name)
					}
					requireNoCalls(t, f, "destroy", "undefine")
					if r := readVMRecordOK(t, name); !r.Down {
						t.Error("vm.json does not record the cluster as down")
					}
					requireKept(t, files)
				case kept, refused:
					if want == kept && err != nil {
						t.Fatalf("%s: %v\n%s", c.name, err, out)
					}
					requireNoCalls(t, f, "shutdown", "destroy", "undefine")
					requireFileKept(t, dir)
					if tc.disks {
						requireKept(t, files)
					}
					if want == refused {
						said := out
						if err != nil {
							said += err.Error()
						}
						if (c.name != "prune" && err == nil) || !strings.Contains(said, "not created by rooket") {
							t.Errorf("%s = %v, printing\n%s\nwant it to say it leaves a domain rooket did not create", c.name, err, out)
						}
					}
				}
			})
		}
	}
}

// A sweep decides what is a leftover before it has the clusters' locks. One
// that an up has given a state directory since is a cluster again.
func TestRemoveLeftoversKeepsAClusterThatHasReturned(t *testing.T) {
	f := newFakeHypervisor()
	vmSweepHost(t, f, downHost{})
	addVMCluster(t, f, "back", vm.Running, "")
	addLeftover(t, f, "gone", vm.Running, true)
	root, err := stateDirRoot()
	if err != nil {
		t.Fatal(err)
	}

	if left := removeLeftovers(io.Discard, root, []string{"back", "gone"}); !slices.Equal(left, []string{"back"}) {
		t.Errorf("left %q, want [back]", left)
	}
	if back, gone := f.domainState("back"), f.domainState("gone"); back != vm.Running || gone != vm.Absent {
		t.Errorf("back's VM is %s and gone's %s, want running and absent", back, gone)
	}
}

func TestBakeAlive(t *testing.T) {
	dead := exec.Command("true")
	if err := dead.Run(); err != nil {
		t.Fatal(err)
	}
	for n, want := range map[string]bool{
		vm.BakeCluster():                         true,
		fmt.Sprintf("bake-%d", os.Getppid()):     true,
		fmt.Sprintf("bake-%d", dead.Process.Pid): false,
		"bake-0":                                 false,
	} {
		if got := bakeAlive(n); got != want {
			t.Errorf("bakeAlive(%s) = %v, want %v", n, got, want)
		}
	}
}
