package cmd

import (
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/jhoblitt/rooket/internal/registry"
	"github.com/jhoblitt/rooket/internal/vm"
)

func TestStateDirNames(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)

	root, names, err := stateDirNames()
	if err != nil {
		t.Fatalf("stateDirNames with no root: %v", err)
	}
	if want := filepath.Join(home, ".local", "share", "rooket"); root != want {
		t.Errorf("root = %q, want %q", root, want)
	}
	if len(names) != 0 {
		t.Errorf("names for missing root = %v, want none", names)
	}

	for _, d := range []string{"alpha", "beta"} {
		if err := os.MkdirAll(filepath.Join(root, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(root, "stray-file"), nil, 0o644); err != nil {
		t.Fatal(err)
	}

	_, names, err = stateDirNames()
	if err != nil {
		t.Fatalf("stateDirNames: %v", err)
	}
	if len(names) != 2 || names[0] != "alpha" || names[1] != "beta" {
		t.Errorf("names = %v, want [alpha beta]", names)
	}
}

func TestStateDirDisks(t *testing.T) {
	dir := t.TempDir()
	for _, f := range []string{"worker0-disk0.img", "worker2-disk1.img", "kubeconfig", "stray.img"} {
		if err := os.WriteFile(filepath.Join(dir, f), nil, 0o644); err != nil {
			t.Fatal(err)
		}
	}

	disks := stateDirDisks("myclus", dir, "2003-01")
	if len(disks) != 2 {
		t.Fatalf("got %d disks, want 2: %+v", len(disks), disks)
	}
	want := []iscsiDisk{
		{
			imgPath:       filepath.Join(dir, "worker0-disk0.img"),
			backstoreName: "myclus-worker0-disk0",
			targetIQN:     "iqn.2003-01.local.rooket:myclus-worker0-disk0",
		},
		{
			imgPath:       filepath.Join(dir, "worker2-disk1.img"),
			backstoreName: "myclus-worker2-disk1",
			targetIQN:     "iqn.2003-01.local.rooket:myclus-worker2-disk1",
		},
	}
	for i, w := range want {
		if disks[i] != w {
			t.Errorf("disk[%d] = %+v, want %+v", i, disks[i], w)
		}
	}

	if got := stateDirDisks("myclus", filepath.Join(dir, "nonexistent"), "2003-01"); len(got) != 0 {
		t.Errorf("disks for missing dir = %+v, want none", got)
	}
}

// planRows maps each row of down --all's plan to its LIVE and STATE DIR
// columns.
func planRows(t *testing.T, out string) map[string][2]string {
	t.Helper()
	rows := map[string][2]string{}
	in := false
	for line := range strings.SplitSeq(out, "\n") {
		if strings.HasPrefix(line, "  NAME ") {
			in = true
			continue
		}
		if !in {
			continue
		}
		if !strings.HasPrefix(line, "  ") {
			break
		}
		f := strings.Fields(line)
		if len(f) != 3 {
			t.Fatalf("plan row %q does not have three columns:\n%s", line, out)
		}
		rows[f[0]] = [2]string{f[1], f[2]}
	}
	return rows
}

// down --all stops each VM cluster's VM, keeping its disks and state as a
// plain down does, and its plan shows the running VM as live. A leftover
// domain has no cluster for a plain down --all to stop.
func TestDownAllStopsVMs(t *testing.T) {
	f := newFakeHypervisor()
	log, _ := vmSweepHost(t, f, downHost{})
	const name, left = "vm-c1", "vm-left"
	files := addVMCluster(t, f, name, vm.Running, "")
	addLeftover(t, f, left, vm.Running, true)
	dir, err := stateDirPath(name)
	if err != nil {
		t.Fatal(err)
	}

	out, err := runDown(t, "--all", "--force")
	if err != nil {
		t.Fatalf("down --all: %v\n%s", err, out)
	}
	if got, want := planRows(t, out), map[string][2]string{name: {"vm", dir}}; !maps.Equal(got, want) {
		t.Errorf("the plan has rows %v, want %v:\n%s", got, want, out)
	}
	requireCall(t, f, "shutdown "+name)
	requireNoCalls(t, f, "destroy", "undefine")
	requireNoCallFor(t, f, left)
	if r := readVMRecordOK(t, name); !r.Down {
		t.Error("vm.json does not record the cluster as down")
	}
	kc, err := kubeconfigPath(name)
	if err != nil {
		t.Fatal(err)
	}
	requireFileGone(t, kc)
	requireKept(t, files)
	requireFileKept(t, clusterLockFile(t, name))
	if names, _ := recordedDomains(); !slices.Equal(names, []string{name, left}) {
		t.Errorf("the record of rooket's VMs holds %q, want [%s %s]", names, name, left)
	}
	requireNotNamed(t, calls(t, log), name)
}

// down --all --delete-disks removes each VM cluster as down --delete-disks
// does: its VM forced off and removed with its disks, then its state dir and
// lock file, all under the cluster's lock. A VM cluster that never had a VM is
// removed without asking libvirt, and a leftover domain with no state dir is
// removed under its cluster's lock and the image cache's, which a build holds
// while its own domain looks just the same. No image is removed.
func TestDownAllDeleteDisksRemovesVMs(t *testing.T) {
	f := newFakeHypervisor()
	log, cache := vmSweepHost(t, f, downHost{})
	root, err := stateDirRoot()
	if err != nil {
		t.Fatal(err)
	}
	const running, never, left = "vm-running", "vm-never", "vm-left"
	addVMCluster(t, f, running, vm.Running, "")
	if err := writeMode(never, modeVM); err != nil {
		t.Fatal(err)
	}
	addLeftover(t, f, left, vm.ShutOff, true)
	image := filepath.Join(cache, "prepared-0123456789ab-0123456789ab.qcow2")
	writeFile(t, image, "")
	f.hook = func(call string) {
		switch call {
		case "destroy " + running, "undefine " + running:
			if _, err := os.Stat(filepath.Join(root, running)); err != nil {
				t.Errorf("at %q the state dir is gone: %v", call, err)
			}
			if !clusterLockHeld(t, root, running) {
				t.Errorf("%q ran without the cluster's lock", call)
			}
		case "destroy " + left, "undefine " + left:
			if !clusterLockHeld(t, root, left) || !cacheLockHeld(t, cache) {
				t.Errorf("%q ran without the lock of the cluster and of the image cache", call)
			}
		}
	}

	out, err := runDown(t, "--all", "--delete-disks", "--force")
	if err != nil {
		t.Fatalf("down --all --delete-disks: %v\n%s", err, out)
	}
	if got := planRows(t, out); got[running][0] != "vm" || got[left] != [2]string{"-", "-"} || got[never][0] != "-" {
		t.Errorf("the plan has rows %v, want %s vm, %s with no state dir and %s not live:\n%s", got, running, left, never, out)
	}
	destroy, undefine := requireCall(t, f, "destroy "+running), requireCall(t, f, "undefine "+running)
	if destroy >= undefine {
		t.Errorf("hypervisor calls = %q, want the VM forced off, then undefined", f.log())
	}
	requireNoCalls(t, f, "shutdown")
	requireCall(t, f, "destroy "+left)
	requireCall(t, f, "undefine "+left)
	requireNoCallFor(t, f, never)
	for _, n := range []string{running, never, left} {
		requireFileGone(t, filepath.Join(root, n))
		requireFileGone(t, clusterLockFile(t, n))
		requireNotNamed(t, calls(t, log), n)
	}
	if names, err := recordedDomains(); err != nil || len(names) != 0 {
		t.Errorf("the record of rooket's VMs holds %q (%v), want it empty", names, err)
	}
	requireFileKept(t, image)
}

// down --all --dry-run shows the plan, VM clusters and leftovers included,
// and does nothing: libvirt is only asked, no cluster is locked, and every VM,
// disk, state dir and entry in the record of rooket's domains stays as it was.
func TestDownAllDryRunTouchesNothing(t *testing.T) {
	f := newFakeHypervisor()
	log, _ := vmSweepHost(t, f, downHost{})
	const name, left = "vm-c1", "vm-left"
	files := addVMCluster(t, f, name, vm.Running, "")
	addLeftover(t, f, left, vm.ShutOff, true)
	dir, err := stateDirPath(name)
	if err != nil {
		t.Fatal(err)
	}
	f.hook = func(call string) {
		if verb, _, _ := strings.Cut(call, " "); verb != "state" && verb != "marked" {
			t.Errorf("down --all --dry-run called the hypervisor's %q", call)
		}
	}

	out, err := runDown(t, "--all", "--delete-disks", "--dry-run")
	if err != nil {
		t.Fatalf("down --all --dry-run: %v\n%s", err, out)
	}
	want := map[string][2]string{name: {"vm", dir}, left: {"-", "-"}}
	if got := planRows(t, out); !maps.Equal(got, want) {
		t.Errorf("the plan has rows %v, want %v:\n%s", got, want, out)
	}
	if !strings.Contains(out, "VMs will be removed with their disks.\n") {
		t.Errorf("down --all --dry-run printed\n%s\nwant it to say the VMs would be removed", out)
	}
	requireKept(t, files)
	requireFileKept(t, dir)
	if r := readVMRecordOK(t, name); r.Down {
		t.Error("a dry run recorded the cluster as down")
	}
	for _, n := range []string{name, left} {
		requireFileGone(t, clusterLockFile(t, n))
		requireNotNamed(t, calls(t, log), n)
	}
	if names, _ := recordedDomains(); !slices.Equal(names, []string{name, left}) {
		t.Errorf("the record of rooket's VMs holds %q, want [%s %s]", names, name, left)
	}
}

// down --all runs no kind, registry or iSCSI teardown for a VM cluster, whose
// cluster lives in its VM, beside a kind cluster that gets them: not even when
// a kind cluster on the host has the VM cluster's name, which is not the
// cluster rooket keeps state for, and is said to be left alone.
func TestDownAllRunsNoKindTeardownForVM(t *testing.T) {
	const kindName, vmName = "k1", "vm-c1"
	for _, args := range [][]string{nil, {"--delete-disks"}} {
		t.Run(fmt.Sprint(args), func(t *testing.T) {
			f := newFakeHypervisor()
			log, _ := vmSweepHost(t, f, downHost{
				live:       []string{kindName, vmName},
				containers: []string{registry.ContainerName(kindName), registry.ContainerName(vmName)},
			})
			writeOSDImage(t, kindName)
			addVMCluster(t, f, vmName, vm.ShutOff, "")
			// A resume cut short is over once the cluster is gone.
			marker, err := resumeMarker(kindName)
			if err != nil {
				t.Fatal(err)
			}
			writeFile(t, marker, "")

			out, err := runDown(t, append([]string{"--all", "--force"}, args...)...)
			if err != nil {
				t.Fatalf("down --all %v: %v\n%s", args, err, out)
			}
			requireFileGone(t, marker)
			got := calls(t, log)
			if !strings.Contains(got, "kind delete cluster --name "+kindName) {
				t.Errorf("down --all %v did not delete the kind cluster %s:\n%s", args, kindName, got)
			}
			for _, line := range strings.Split(got, "\n") {
				if strings.Contains(line, vmName) && !strings.HasSuffix(line, " get clusters") {
					t.Errorf("the host ran %q for the VM cluster %s", line, vmName)
				}
			}
			if want := fmt.Sprintf("leaving the kind cluster %q", vmName); !strings.Contains(out, want) {
				t.Errorf("down --all %v printed\n%s\nwant %q", args, out, want)
			}
		})
	}
}

// On a host where libvirt cannot be asked, down --all still takes the kind
// clusters down and clears a VM cluster that never had a VM, while each VM
// cluster with a VM is reported with libvirt's error and keeps its state, and
// the run fails naming it.
func TestDownAllReportsVMsLibvirtCannotAnswer(t *testing.T) {
	const kindName, withVM, never = "k1", "vm-c1", "vm-never"
	const libvirtErr = "cannot connect to the libvirt session"
	for _, args := range [][]string{nil, {"--delete-disks"}} {
		t.Run(fmt.Sprint(args), func(t *testing.T) {
			f := newFakeHypervisor()
			log, _ := vmSweepHost(t, f, downHost{live: []string{kindName}})
			if _, err := ensureStateDir(kindName); err != nil {
				t.Fatal(err)
			}
			files := addVMCluster(t, f, withVM, vm.Running, "")
			if err := writeMode(never, modeVM); err != nil {
				t.Fatal(err)
			}
			f.fail = map[string]error{"state": errors.New(libvirtErr)}

			out, err := runDown(t, append([]string{"--all", "--force"}, args...)...)
			if err == nil || !strings.Contains(err.Error(), withVM) || strings.Contains(err.Error(), kindName) || strings.Contains(err.Error(), never) {
				t.Errorf("down --all %v = %v, want it to fail naming only %s", args, err, withVM)
			}
			if !strings.Contains(out, libvirtErr) {
				t.Errorf("down --all %v printed\n%s\nwant libvirt's error %q", args, out, libvirtErr)
			}
			if !strings.Contains(calls(t, log), "kind delete cluster --name "+kindName) {
				t.Errorf("down --all %v did not delete the kind cluster %s:\n%s", args, kindName, calls(t, log))
			}
			requireKept(t, files)
			requireFileKept(t, filepath.Join(filepath.Dir(files.dir), vmRecordFile))
			neverDir, err := stateDirPath(never)
			if err != nil {
				t.Fatal(err)
			}
			if len(args) > 0 {
				requireFileGone(t, neverDir)
			} else {
				requireFileKept(t, neverDir)
			}
		})
	}
}

// A VM cluster whose VM down --all --delete-disks could not force off or
// remove keeps its state dir, and the run fails naming it.
func TestDownAllKeepsAVMItCouldNotRemove(t *testing.T) {
	const name = "vm-c1"
	for _, failing := range []string{"destroy", "undefine"} {
		t.Run(failing, func(t *testing.T) {
			f := newFakeHypervisor()
			vmSweepHost(t, f, downHost{})
			files := addVMCluster(t, f, name, vm.Running, "")
			f.fail = map[string]error{failing: errors.New("virsh " + failing + " failed")}

			_, err := runDown(t, "--all", "--delete-disks", "--force")
			if err == nil || !strings.Contains(err.Error(), name) {
				t.Errorf("down --all --delete-disks = %v, want it to fail naming %s", err, name)
			}
			if failing == "destroy" {
				requireNoCalls(t, f, "undefine")
			}
			requireNoCalls(t, f, "shutdown")
			requireKept(t, files)
			requireFileKept(t, clusterLockFile(t, name))
			if names, _ := recordedDomains(); !slices.Equal(names, []string{name}) {
				t.Errorf("the record of rooket's VMs holds %q, want [%s]", names, name)
			}
		})
	}
}

// A kind cluster brought up again in a VM after down --all looked, before the
// sweep locked it, is no kind cluster to tear down: the sweep leaves its state
// dir, which now holds its VM's disks, and fails naming it.
func TestDownAllLeavesAClusterBroughtUpInAVMSinceItLooked(t *testing.T) {
	f := newFakeHypervisor()
	log, _ := vmSweepHost(t, f, downHost{})
	const name = "k-now-vm"
	dir, _ := writeOSDImage(t, name)
	lockFile := clusterLockFile(t, name)
	keep(t, &betweenOpenAndFlock)
	betweenOpenAndFlock = func(p string) {
		if p == lockFile {
			if err := writeMode(name, modeVM); err != nil {
				t.Error(err)
			}
		}
	}

	_, err := runDown(t, "--all", "--delete-disks", "--force")
	if err == nil || !strings.Contains(err.Error(), name) {
		t.Errorf("down --all --delete-disks = %v, want it to fail naming %s", err, name)
	}
	requireFileKept(t, filepath.Join(dir, modeFile))
	if got := deletedTargets(calls(t, log)); len(got) != 0 {
		t.Errorf("down --all tore down %v, want nothing of %s", got, name)
	}
}

// A host with no VM cluster runs down --all and prune as it always has: the
// same host commands and the same output with $ROOKET_VM exported, and with a
// record of rooket's domains that is empty, and no hypervisor is asked
// anything.
func TestDownAllAndPruneKindUnchanged(t *testing.T) {
	const live, parked, orphan = "k1", "k2", "k3"
	scenarios := []struct {
		name string
		run  func(t *testing.T) (string, error)
	}{
		{"down --all", func(t *testing.T) (string, error) { return runDown(t, "--all", "--force") }},
		{"down --all --delete-disks", func(t *testing.T) (string, error) { return runDown(t, "--all", "--delete-disks", "--force") }},
		{"prune", func(t *testing.T) (string, error) { return runPrune(t, "--force") }},
	}
	variants := []struct {
		name        string
		rooketVM    string
		emptyRecord bool
	}{
		{name: "default"},
		{name: "ROOKET_VM=1", rooketVM: "1"},
		{name: "an empty record of rooket's domains", emptyRecord: true},
	}
	for _, sc := range scenarios {
		t.Run(sc.name, func(t *testing.T) {
			runs := map[string][2]string{}
			for _, v := range variants {
				t.Run(v.name, func(t *testing.T) {
					f := newFakeHypervisor()
					home := t.TempDir()
					t.Setenv("HOME", home)
					t.Setenv("XDG_CACHE_HOME", filepath.Join(home, ".cache"))
					t.Setenv("ROOKET_VM", v.rooketVM)
					useFakeHypervisor(t, f)
					root, err := stateDirRoot()
					if err != nil {
						t.Fatal(err)
					}
					log := stubDownHost(t, downHost{
						live:       []string{live},
						containers: []string{registry.ContainerName(live)},
						lio: map[string]string{
							live + "-worker0-disk0":  filepath.Join(root, live, "worker0-disk0.img"),
							"stranded-worker0-disk0": "/gone/worker0-disk0.img",
						},
					})
					bin := filepath.Dir(log)
					virsh := fmt.Sprintf("#!/bin/sh\nprintf 'virsh %%s\\n' \"$*\" >> %q\n", log)
					if err := os.WriteFile(filepath.Join(bin, "virsh"), []byte(virsh), 0o755); err != nil {
						t.Fatal(err)
					}
					clone := t.TempDir()
					for _, n := range []string{live, parked, orphan} {
						writeOSDImage(t, n)
					}
					writeFile(t, filepath.Join(root, parked, clonePathFile), clone+"\n")
					if v.emptyRecord {
						writeFile(t, filepath.Join(root, domainsFile), "{\"clusters\": []}\n")
					}

					out, err := sc.run(t)
					if err != nil {
						t.Fatalf("%s: %v\n%s", sc.name, err, out)
					}
					requireCalls(t, f)
					got := calls(t, log)
					if strings.Contains(got, "virsh ") {
						t.Errorf("%s ran virsh:\n%s", sc.name, got)
					}
					normal := strings.NewReplacer(home, "<home>", bin, "<bin>", clone, "<clone>")
					runs[v.name] = [2]string{normal.Replace(got), normal.Replace(out)}
				})
			}
			base, ok := runs["default"]
			if !ok {
				t.Fatal("the default run did not finish")
			}
			for _, v := range variants[1:] {
				got, ok := runs[v.name]
				if !ok {
					t.Errorf("the run with %s did not finish", v.name)
					continue
				}
				if got[0] != base[0] {
					t.Errorf("with %s the host ran\n%s\nwant what it ran by default:\n%s", v.name, got[0], base[0])
				}
				if got[1] != base[1] {
					t.Errorf("with %s, %s printed\n%s\nwant what it printed by default:\n%s", v.name, sc.name, got[1], base[1])
				}
			}
		})
	}
}
