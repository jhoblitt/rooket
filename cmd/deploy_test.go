package cmd

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/spf13/cobra"

	"github.com/jhoblitt/rooket/internal/chartcache"
	"github.com/jhoblitt/rooket/internal/values"
	"github.com/jhoblitt/rooket/internal/vm"
)

func writeChartYAML(t *testing.T, content string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "Chart.yaml")
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestCephCsiOperatorDep(t *testing.T) {
	t.Run("v1.20+/master style: installCsiOperator condition", func(t *testing.T) {
		p := writeChartYAML(t, `apiVersion: v2
name: rook-ceph
version: 0.0.1
dependencies:
  - name: library
    version: "0.0.1"
    repository: "file://../library"
  - name: ceph-csi-operator
    version: 1.0.1
    repository: https://ceph.github.io/ceph-csi-operator
    alias: ceph-csi-operator
    condition: csi.installCsiOperator
`)
		v, c, err := cephCsiOperatorDep(p)
		if err != nil || v != "1.0.1" || c != "csi.installCsiOperator" {
			t.Fatalf("got (%q, %q, %v), want (1.0.1, csi.installCsiOperator, nil)", v, c, err)
		}
	})

	t.Run("v1.18/v1.19 style: rookUseCsiOperator condition", func(t *testing.T) {
		p := writeChartYAML(t, `dependencies:
  - name: ceph-csi-operator
    version: "0.6.0"
    repository: https://ceph.github.io/ceph-csi-operator
    alias: ceph-csi-operator
    condition: csi.rookUseCsiOperator
`)
		v, c, err := cephCsiOperatorDep(p)
		if err != nil || v != "0.6.0" || c != "csi.rookUseCsiOperator" {
			t.Fatalf("got (%q, %q, %v), want (0.6.0, csi.rookUseCsiOperator, nil)", v, c, err)
		}
	})

	t.Run("no ceph-csi-operator dependency", func(t *testing.T) {
		p := writeChartYAML(t, `dependencies:
  - name: library
    version: "0.0.1"
    repository: "file://../library"
`)
		v, c, err := cephCsiOperatorDep(p)
		if err != nil || v != "" || c != "" {
			t.Fatalf("got (%q, %q, %v), want empty fields and nil error", v, c, err)
		}
	})

	t.Run("other dependency's fields not picked up", func(t *testing.T) {
		p := writeChartYAML(t, `dependencies:
  - name: ceph-csi-operator
    version: 1.2.3
    condition: csi.installCsiOperator
  - name: something-else
    version: "9.9.9"
    condition: other.flag
`)
		v, c, err := cephCsiOperatorDep(p)
		if err != nil || v != "1.2.3" || c != "csi.installCsiOperator" {
			t.Fatalf("got (%q, %q, %v), want (1.2.3, csi.installCsiOperator, nil)", v, c, err)
		}
	})

	t.Run("missing file errors", func(t *testing.T) {
		if _, _, err := cephCsiOperatorDep(filepath.Join(t.TempDir(), "nope.yaml")); err == nil {
			t.Fatal("got nil error for missing file")
		}
	})
}

// A released chart's dependencies come unpacked, so the archive check would
// count them missing and run helm inside the chart cache entry that every
// cluster deploying that version shares.
func TestRestoreChartDepsLeavesAReleasedChartAlone(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	// Were the restore to run, it would find no helm here rather than fetch.
	t.Setenv("PATH", t.TempDir())
	prev := deployName
	t.Cleanup(func() { deployName = prev })
	deployName = "released"

	entry := t.TempDir()
	chartDir := filepath.Join(entry, "deploy", "charts", chartOperator)
	if err := os.MkdirAll(filepath.Join(chartDir, "charts", "ceph-csi-operator"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(chartDir, "Chart.yaml"), []byte(`apiVersion: v2
name: rook-ceph
version: v1.20.7
dependencies:
  - name: ceph-csi-operator
    version: 1.0.1
    repository: https://ceph.github.io/ceph-csi-operator
`), 0o644); err != nil {
		t.Fatal(err)
	}
	before := treeFiles(t, chartDir)

	if err := restoreChartDeps(rookSource{charts: entry, released: "v1.20.7"}, chartOperator); err != nil {
		t.Fatalf("restoreChartDeps = %v, want nil: a released chart has nothing to restore", err)
	}
	if after := treeFiles(t, chartDir); !slices.Equal(after, before) {
		t.Errorf("chart directory holds %v after the restore, want it untouched: %v", after, before)
	}
}

// treeFiles lists every path under dir, relative to it.
func treeFiles(t *testing.T, dir string) []string {
	t.Helper()
	var out []string
	err := filepath.WalkDir(dir, func(p string, _ fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(dir, p)
		out = append(out, rel)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func TestClusterStorageNodesFromDisks(t *testing.T) {
	got, err := clusterStorageNodes("c", 2, 1, func(iqn string) (string, error) {
		return "/dev/disk/by-path/" + iqn, nil
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(got) != 2 {
		t.Fatalf("got %#v", got)
	}
	if got[0].Name != "c-worker" || got[1].Name != "c-worker2" {
		t.Errorf("node names = %q, %q", got[0].Name, got[1].Name)
	}
	if len(got[0].Devices) != 1 {
		t.Errorf("devices = %#v", got[0].Devices)
	}
}

func TestClusterStorageNodesUnresolvedDeviceErrors(t *testing.T) {
	resolveErr := errors.New("boom")
	got, err := clusterStorageNodes("c", 2, 1, func(iqn string) (string, error) {
		return "", resolveErr
	})
	if err == nil {
		t.Fatal("got nil error, want an error from the unresolved device")
	}
	if !errors.Is(err, resolveErr) {
		t.Errorf("error %v does not wrap %v", err, resolveErr)
	}
	if got != nil {
		t.Errorf("got %#v nodes, want nil", got)
	}
}

func TestApplyWithOnlyGuardPreservesUpForwardedValue(t *testing.T) {
	t.Cleanup(func() { deployWithOnlySet = false })

	// Simulate 'rooket up' having already forwarded --with-only before
	// calling deployCmd.RunE, on a path where deployCmd's own flag is unset.
	deployWithOnlySet = true
	applyWithOnlyGuard(false)
	if !deployWithOnlySet {
		t.Error("deployWithOnlySet was cleared though deploy's own --with-only flag was not changed")
	}
}

// isolateDeploySetup gives deploySetup a throwaway home, rook clone, and
// cluster recorded with shape, and restores the package state it writes.
func isolateDeploySetup(t *testing.T, cluster string, shape clusterShape) {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", "")
	t.Setenv("KUBECONFIG", "")
	t.Setenv("ROOKET_CONFIG_DIR", "")
	name, dir, ctx, iqn := deployName, deployDir, deployKubeContext, deployIQNDate
	port, workers, disks, env := deployRegistryPort, deployWorkers, deployDiskCount, deployHelmEnv
	version, config, with := deployRookVersion, deployConfigDir, deployWith
	t.Cleanup(func() {
		deployName, deployDir, deployKubeContext, deployIQNDate = name, dir, ctx, iqn
		deployRegistryPort, deployWorkers, deployDiskCount, deployHelmEnv = port, workers, disks, env
		deployRookVersion, deployConfigDir, deployWith = version, config, with
	})

	if err := writeShape(cluster, shape); err != nil {
		t.Fatal(err)
	}
	if err := writeRegistryPort(cluster, 5001); err != nil {
		t.Fatal(err)
	}
	deployName, deployDir, deployKubeContext = cluster, t.TempDir(), ""
	deployWorkers, deployDiskCount, deployIQNDate = 3, 1, "2003-01"
	deployRookVersion, deployConfigDir, deployWith = "", "", nil
}

// After 'rooket up --workers 1', a plain 'rooket deploy' pinned OSDs for three
// workers and waited on iSCSI disks that were never created. 'up' reaches
// deploySetup the same way this does: deployCmd with none of its flags set.
func TestDeploySetupUsesTheRecordedShape(t *testing.T) {
	isolateDeploySetup(t, "single", clusterShape{Workers: 1, DiskCount: 1, IQNDate: "2003-01"})

	_, _, release, err := deploySetup(deployCmd)
	if err != nil {
		t.Fatalf("deploySetup: %v", err)
	}
	defer release()
	if deployWorkers != 1 {
		t.Errorf("deployWorkers = %d, want the recorded 1 rather than the flag default", deployWorkers)
	}
}

// A state directory alone makes a name a kind cluster's, which up --vm refuses
// to put in a VM.
func TestDeploySetupLeavesNothingOfANameWithoutACluster(t *testing.T) {
	isolateDeploySetup(t, "none", clusterShape{Workers: 1, DiskCount: 1, IQNDate: "2003-01"})
	dir, err := stateDirPath("none")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(dir); err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := deploySetup(deployCmd); err == nil || !strings.Contains(err.Error(), `there is no cluster "none"`) {
		t.Errorf("deploySetup = %v, want it to say there is no such cluster", err)
	}
	if dirExists(t, dir) {
		t.Errorf("deploySetup made %s", dir)
	}
	requireFileGone(t, dir+".lock")
}

func TestDeploySetupRejectsAContradictingWorkersFlag(t *testing.T) {
	isolateDeploySetup(t, "single", clusterShape{Workers: 1, DiskCount: 1, IQNDate: "2003-01"})
	parseDeployFlags(t, "--workers=3")

	if _, _, _, err := deploySetup(deployCmd); err == nil {
		t.Fatal("deploySetup = nil error, want --workers 3 refused for a cluster created with 1")
	}
}

// parseDeployFlags parses args into deployCmd's flags as a command line would,
// and resets every flag these tests set when the test ends, so none leaks
// into the next.
func parseDeployFlags(t *testing.T, args ...string) {
	t.Helper()
	if err := deployCmd.ParseFlags(args); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		for _, name := range []string{"rook-version", "config-dir", "workers"} {
			f := deployCmd.Flags().Lookup(name)
			_ = f.Value.Set(f.DefValue)
			f.Changed = false
		}
	})
}

func TestDeploySetupReleasedUsesTheChartCacheAndRecordsIt(t *testing.T) {
	isolateDeploySetup(t, "released", clusterShape{Workers: 1, DiskCount: 1, IQNDate: "2003-01"})
	stubChartPuller(t)
	parseDeployFlags(t, "--rook-version=v1.20.7")

	src, _, release, err := deploySetup(deployCmd)
	if err != nil {
		t.Fatalf("deploySetup: %v", err)
	}
	defer release()
	if src.released != "v1.20.7" {
		t.Errorf("released = %q, want v1.20.7", src.released)
	}
	if _, err := os.Stat(filepath.Join(src.charts, "deploy", "charts", chartCluster, "Chart.yaml")); err != nil {
		t.Errorf("charts %s is not a pulled cache entry: %v", src.charts, err)
	}
	if rec, ok := readSource("released"); !ok || rec.RookVersion != "v1.20.7" {
		t.Errorf("record = (%+v, %v), want v1.20.7 recorded for later commands", rec, ok)
	}
}

// Recorded before the pull, a version that was never published would be
// retried by every later deploy that does not name another.
func TestDeploySetupRecordsNoVersionItCouldNotPull(t *testing.T) {
	isolateDeploySetup(t, "released", clusterShape{Workers: 1, DiskCount: 1, IQNDate: "2003-01"})
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	pullErr := errors.New("chart not found")
	prev := chartPuller
	chartPuller = func([]string) chartcache.Puller {
		return func(dir, chart, version string) error { return pullErr }
	}
	t.Cleanup(func() { chartPuller = prev })
	parseDeployFlags(t, "--rook-version=v9.9.9")

	if _, _, _, err := deploySetup(deployCmd); !errors.Is(err, pullErr) {
		t.Fatalf("deploySetup = %v, want the pull's error", err)
	}
	if rec, ok := readSource("released"); ok {
		t.Errorf("record = %+v, want none for a version that was never pulled", rec)
	}
}

// A deploy that stops at its profile selection deployed nothing, so the
// record must not claim the cluster runs the version it named.
func TestDeploySetupRecordsNothingWhenAProfileFailsToLoad(t *testing.T) {
	isolateDeploySetup(t, "released", clusterShape{Workers: 1, DiskCount: 1, IQNDate: "2003-01"})
	stubChartPuller(t)
	parseDeployFlags(t, "--rook-version=v1.20.7")
	deployWith = []string{"typo"}

	if _, _, _, err := deploySetup(deployCmd); err == nil {
		t.Fatal("deploySetup = nil error, want the unknown profile refused")
	}
	if rec, ok := readSource("released"); ok {
		t.Errorf("record = %+v, want none for a deploy refused on its profiles", rec)
	}
}

func TestDeploySetupTakesTheReleasedVersionFromTheRecord(t *testing.T) {
	isolateDeploySetup(t, "released", clusterShape{Workers: 1, DiskCount: 1, IQNDate: "2003-01"})
	stubChartPuller(t)
	if err := writeSource("released", clusterSource{RookVersion: "v1.20.7"}); err != nil {
		t.Fatal(err)
	}

	src, _, release, err := deploySetup(deployCmd)
	if err != nil {
		t.Fatalf("deploySetup: %v", err)
	}
	defer release()
	if src.released != "v1.20.7" {
		t.Errorf("released = %q, want the recorded v1.20.7", src.released)
	}
}

// Given --rook-version, deploy reads no rook tree and --dir only locates its
// configuration home, so a clone --dir points at does not name the cluster:
// taking that clone's name would upgrade the clone's own cluster to released
// charts and record it as released.
func TestDeploySetupRefusesAnUnnamedCluster(t *testing.T) {
	for _, pointed := range []string{"no clone", "a clone"} {
		t.Run("released, --dir at "+pointed, func(t *testing.T) {
			isolateDeploySetup(t, "unused", clusterShape{Workers: 1, DiskCount: 1, IQNDate: "2003-01"})
			stubChartPuller(t)
			t.Setenv("ROOKET_NAME", "")
			t.Chdir(t.TempDir())
			dir := t.TempDir()
			if pointed == "a clone" {
				writeGoMod(t, dir, rookModulePath)
			}
			deployName, deployDir = "", dir
			parseDeployFlags(t, "--rook-version=v1.20.7")

			_, _, release, err := deploySetup(deployCmd)
			if err == nil {
				release()
			}
			if rec, ok := readSource(encodePath(dir)); ok {
				t.Errorf("record = %+v for the cluster --dir's clone names, want none written", rec)
			}
			if _, err := os.Stat(clusterLockFile(t, encodePath(dir))); !os.IsNotExist(err) {
				t.Errorf("the cluster --dir's clone names was locked (stat: %v), want the refusal first", err)
			}
			assertRefused(t, err, "--name")
		})
	}
}

// Traced failure: while T1 holds cluster "released"'s lock (recorded at
// v1.20.7), T2's deploySetup for the same cluster with a differing
// --rook-version must be refused before it ever writes — or T1's own deploy
// step, which reads the record with no --rook-version of its own, would pick
// up a version it never asked for.
func TestDeploySetupWritesNoRecordWhenTheClusterIsLocked(t *testing.T) {
	isolateDeploySetup(t, "released", clusterShape{Workers: 1, DiskCount: 1, IQNDate: "2003-01"})
	stubChartPuller(t)
	if err := writeSource("released", clusterSource{RookVersion: "v1.20.7"}); err != nil {
		t.Fatal(err)
	}
	parseDeployFlags(t, "--rook-version=v1.20.8")
	lockClusterExternally(t, "released")

	if _, _, _, err := deploySetup(deployCmd); err == nil || !strings.Contains(err.Error(), "locked by another rooket") {
		t.Fatalf("deploySetup = %v, want the locked cluster refused", err)
	}
	if rec, ok := readSource("released"); !ok || rec.RookVersion != "v1.20.7" {
		t.Errorf("record = (%+v, %v), want the original v1.20.7 unchanged", rec, ok)
	}
}

// Unchecked, clone.Open(dir).Ensure() would MkdirAll a typo'd --dir into a
// fresh, empty .rooket tree and deploy with no sticky configuration, silently.
func TestDeploySetupReleasedRefusesAMissingDir(t *testing.T) {
	isolateDeploySetup(t, "released", clusterShape{Workers: 1, DiskCount: 1, IQNDate: "2003-01"})
	stubChartPuller(t)
	parseDeployFlags(t, "--rook-version=v1.20.7")
	missing := filepath.Join(t.TempDir(), "typo")
	deployDir = missing

	if _, _, _, err := deploySetup(deployCmd); err == nil || !strings.Contains(err.Error(), missing) {
		t.Fatalf("deploySetup = %v, want the missing --dir refused, naming %s", err, missing)
	}
	if _, err := os.Stat(missing); err == nil {
		t.Errorf("a typo'd --dir got created rather than refused")
	}
}

// deploy never read --disk-size: block setup sizes the disks, before deploy
// runs. The flag stays so a script passing it keeps working, but deploy and
// each of its subcommands say it does nothing.
func TestDeployDiskSizeIsDeprecated(t *testing.T) {
	for _, c := range []*cobra.Command{deployCmd, deployOperatorCmd, deployClusterCmd} {
		t.Run(c.Name(), func(t *testing.T) {
			var out bytes.Buffer
			c.SetOut(&out)
			t.Cleanup(func() { c.SetOut(nil) })
			setFlag(t, c, "disk-size", "5")
			if want := "Flag --disk-size has been deprecated, it has no effect on deploy"; !strings.Contains(out.String(), want) {
				t.Errorf("%s --disk-size printed %q, want %q", c.CommandPath(), out.String(), want)
			}
		})
	}
}

// A VM cluster's OSD devices are its guest's: deploy asks the guest of the
// running VM, over a connection to the port and with the key and host key
// recorded for it, and closes the connection once every device is found.
func TestDeployResolvesDevicesInGuest(t *testing.T) {
	f := newFakeHypervisor()
	newVMCluster(t, f, "c1")
	files := existingVM(t, "c1", recordedVM)
	f.setDomain("c1", vm.Running, true)
	guestDevs := map[string]string{
		"iqn.2003-01.local.rooket:c1-worker0-disk0": "/dev/sdb",
		"iqn.2003-01.local.rooket:c1-worker1-disk0": "/dev/sdc",
	}
	g := &fakeGuest{answer: func(cmd string) fakeGuestReply {
		if _, iqn, ok := strings.Cut(cmd, " block resolve "); ok {
			return fakeGuestReply{stdout: guestDevs[strings.Trim(iqn, "'")] + "\n"}
		}
		return fakeGuestReply{err: &vm.ExitError{Code: 127}}
	}}
	f.guest = g
	keep(t, &deployIQNDate)
	deployIQNDate = "2003-01"

	var nodes []values.StorageNode
	captureStdout(t, func() {
		resolve, done, err := clusterDeviceResolver(t.Context(), "c1")
		if err != nil {
			t.Fatalf("clusterDeviceResolver: %v", err)
		}
		nodes, err = clusterStorageNodes("c1", 2, 1, resolve)
		done()
		if err != nil {
			t.Fatalf("clusterStorageNodes: %v", err)
		}
	})

	want := []values.StorageNode{
		{Name: "c1-worker", Devices: []string{"/dev/sdb"}},
		{Name: "c1-worker2", Devices: []string{"/dev/sdc"}},
	}
	if !slices.EqualFunc(nodes, want, func(a, b values.StorageNode) bool {
		return a.Name == b.Name && slices.Equal(a.Devices, b.Devices)
	}) {
		t.Errorf("storage nodes = %+v, want %+v", nodes, want)
	}
	requireCalls(t, f, "state c1", "marked c1", "dial")
	if len(f.dials) != 1 || f.dials[0].addr != "127.0.0.1:2205" ||
		f.dials[0].keyPath != files.key || f.dials[0].knownHostPath != files.knownHost || f.dials[0].consolePath != files.console {
		t.Errorf("dialled %+v, want 127.0.0.1:2205 with %s, %s and %s", f.dials, files.key, files.knownHost, files.console)
	}
	if n := g.closeCalls(); n != 1 {
		t.Errorf("closed the guest connection %d times, want once", n)
	}
}

// The host always sends the guest its own build, so a guest whose rooket is
// another, as after the host's rooket was upgraded, has it replaced before
// deploy asks it anything; one that already has this build is left alone.
func TestDeployResolvesWithThisBuildInTheGuest(t *testing.T) {
	sum, err := thisRooketSum()
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name       string
		guestSum   string
		wantPushed bool
	}{
		{name: "another build in the guest", guestSum: strings.Repeat("0", 64), wantPushed: true},
		{name: "this build in the guest", guestSum: sum},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFakeHypervisor()
			newVMCluster(t, f, "c1")
			existingVM(t, "c1", recordedVM)
			f.setDomain("c1", vm.Running, true)
			g := &fakeGuest{answer: func(cmd string) fakeGuestReply {
				switch {
				case isGuestSum(cmd):
					return fakeGuestReply{stdout: tc.guestSum + "  /usr/local/bin/rooket\n"}
				case strings.Contains(cmd, " block resolve "):
					return fakeGuestReply{stdout: "/dev/sdb\n"}
				}
				return fakeGuestReply{err: &vm.ExitError{Code: 127}}
			}}
			f.guest = g

			var err error
			captureStdout(t, func() {
				var resolve func(string) (string, error)
				var done func()
				if resolve, done, err = clusterDeviceResolver(t.Context(), "c1"); err != nil {
					return
				}
				defer done()
				_, err = resolve("iqn.2003-01.local.rooket:c1-worker0-disk0")
			})
			if err != nil {
				t.Fatalf("resolving a device: %v", err)
			}
			if pushed := slices.ContainsFunc(g.files(), func(p fakeGuestPut) bool { return p.path == guestRooketPath }); pushed != tc.wantPushed {
				t.Errorf("copied this rooket into the guest = %v, want %v", pushed, tc.wantPushed)
			}
			cmds := g.commands()
			if last := cmds[len(cmds)-1]; !strings.Contains(last, " block resolve ") || len(cmds) != 2 || !isGuestSum(cmds[0]) {
				t.Errorf("guest ran %q, want its rooket checked, then block resolve", cmds)
			}
		})
	}
}

// deploy never makes a VM run: that is up's work.
func TestDeployVMNotRunning(t *testing.T) {
	for _, state := range []vm.State{vm.ShutOff, vm.Absent, vm.Paused} {
		t.Run(string(state), func(t *testing.T) {
			f := newFakeHypervisor()
			newVMCluster(t, f, "c1")
			existingVM(t, "c1", recordedVM)
			if state != vm.Absent {
				f.setDomain("c1", state, true)
			}

			var err error
			captureStdout(t, func() { _, _, err = clusterDeviceResolver(t.Context(), "c1") })
			if want := `the VM for cluster "c1" is not running (run 'rooket up')`; err == nil || err.Error() != want {
				t.Fatalf("clusterDeviceResolver = %v, want %q", err, want)
			}
			requireNoCalls(t, f, "preflight", "define", "start", "dial")
		})
	}
}

// hostNetworkAsk is one way to ask deploy for host networking, made in the
// configuration home at cfg, and the value it sets at path in the values of
// chart.
type hostNetworkAsk struct {
	name  string
	ask   func(t *testing.T, cfg string)
	chart string
	path  []string
	value any
}

// writeConfigFile writes content to rel under the configuration home cfg.
func writeConfigFile(t *testing.T, cfg, rel, content string) {
	t.Helper()
	p := filepath.Join(cfg, rel)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

// hostNetworkAsks are the ways to ask deploy for host networking: the
// profile, by --with or by the configuration home's sticky list, and the
// configuration home's values for the cluster chart, with the provider or
// with the legacy field Rook still honours when no provider is named; and the
// operator's setting that puts every Ceph pod on its node's network, in the
// configuration home's values for the operator chart or in a profile's.
var hostNetworkAsks = []hostNetworkAsk{
	{
		name:  "--with host-network",
		ask:   func(*testing.T, string) { deployWith = []string{"host-network"} },
		chart: chartCluster, path: []string{"cephClusterSpec", "network", "provider"}, value: "host",
	},
	{
		name:  "profiles: [host-network]",
		ask:   func(t *testing.T, cfg string) { writeConfigFile(t, cfg, "config.yaml", "profiles: [host-network]\n") },
		chart: chartCluster, path: []string{"cephClusterSpec", "network", "provider"}, value: "host",
	},
	{
		name: "a values file naming the provider",
		ask: func(t *testing.T, cfg string) {
			writeConfigFile(t, cfg, "values/rook-ceph-cluster.yaml", "cephClusterSpec:\n  network:\n    provider: host\n")
		},
		chart: chartCluster, path: []string{"cephClusterSpec", "network", "provider"}, value: "host",
	},
	{
		name: "a values file setting hostNetwork",
		ask: func(t *testing.T, cfg string) {
			writeConfigFile(t, cfg, "values/rook-ceph-cluster.yaml", "cephClusterSpec:\n  network:\n    hostNetwork: true\n")
		},
		chart: chartCluster, path: []string{"cephClusterSpec", "network", "hostNetwork"}, value: true,
	},
	{
		name: "a values file enforcing host networking",
		ask: func(t *testing.T, cfg string) {
			writeConfigFile(t, cfg, "values/rook-ceph.yaml", "enforceHostNetwork: true\n")
		},
		chart: chartOperator, path: []string{"enforceHostNetwork"}, value: true,
	},
	{
		name: "a profile enforcing host networking",
		ask: func(t *testing.T, _ string) {
			dir := filepath.Join(t.TempDir(), "enforced")
			writeConfigFile(t, dir, "profile.yaml", "description: every Ceph pod on its node's network\n")
			writeConfigFile(t, dir, "values/rook-ceph.yaml", "enforceHostNetwork: true\n")
			deployWith = []string{dir}
		},
		chart: chartOperator, path: []string{"enforceHostNetwork"}, value: true,
	},
}

// valueAt returns the value at path in v, or nil.
func valueAt(v map[string]any, path []string) any {
	var cur any = v
	for _, k := range path {
		m, _ := cur.(map[string]any)
		cur = m[k]
	}
	return cur
}

// stubDeployHost readies deploy of cluster name, recorded with one worker and
// no disks, from a released Rook's stand-in charts, with its configuration
// home at the directory it returns, on a host whose helm and kubectl log
// their calls to the file it returns and do nothing else. f is the
// hypervisor.
func stubDeployHost(t *testing.T, name string, f *fakeHypervisor) (cfg, log string) {
	t.Helper()
	isolateDeploySetup(t, name, clusterShape{Workers: 1, DiskCount: 0, IQNDate: "2003-01"})
	keep(t, &deployWithOnly)
	keep(t, &deployWithOnlySet)
	stubChartPuller(t)
	useFakeHypervisor(t, f)
	if err := writeSource(name, clusterSource{RookVersion: "v1.20.7"}); err != nil {
		t.Fatal(err)
	}
	writeKubeconfig(t, name)
	cfg = t.TempDir()
	t.Setenv("ROOKET_CONFIG_DIR", cfg)
	bin := t.TempDir()
	log = filepath.Join(bin, "calls.log")
	for _, c := range []string{"helm", "kubectl"} {
		script := fmt.Sprintf("#!/bin/sh\nprintf '%%s %%s\\n' %s \"$*\" >> %q\n", c, log)
		if err := os.WriteFile(filepath.Join(bin, c), []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", bin)
	return cfg, log
}

// runDeploy runs deploy as up does, with none of its flags set, and returns
// its error.
func runDeploy(t *testing.T) error {
	t.Helper()
	var err error
	captureStdout(t, func() { err = deployCmd.RunE(deployCmd, nil) })
	return err
}

// A VM cluster's nodes are reached from the host only through the ports its
// VM forwards, so host networking cannot work there. However it is asked for,
// deploy refuses it before it installs anything, and asks libvirt nothing.
// Rook reads the legacy field only when no provider is named, so naming
// another provider beside it asks for no host networking.
func TestDeployVMRefusesHostNetwork(t *testing.T) {
	const want = `cluster "c1" runs in a VM, where the host cannot reach the cluster's nodes, so host networking is not supported`
	for _, tc := range hostNetworkAsks {
		t.Run(tc.name, func(t *testing.T) {
			f := newFakeHypervisor()
			cfg, log := stubDeployHost(t, "c1", f)
			if err := writeMode("c1", modeVM); err != nil {
				t.Fatal(err)
			}
			tc.ask(t, cfg)

			if err := runDeploy(t); err == nil || err.Error() != want {
				t.Fatalf("deploy = %v, want %q", err, want)
			}
			if got := calls(t, log); got != "" {
				t.Errorf("a refused deploy ran\n%s", got)
			}
			requireCalls(t, f)
		})
	}

	t.Run("hostNetwork beside another provider", func(t *testing.T) {
		f := newFakeHypervisor()
		cfg, log := stubDeployHost(t, "c1", f)
		if err := writeMode("c1", modeVM); err != nil {
			t.Fatal(err)
		}
		f.setDomain("c1", vm.Running, true)
		writeConfigFile(t, cfg, "values/rook-ceph-cluster.yaml",
			"cephClusterSpec:\n  network:\n    provider: multus\n    hostNetwork: true\n")

		if err := runDeploy(t); err != nil {
			t.Fatalf("deploy: %v", err)
		}
		if got := calls(t, log); !strings.Contains(got, "upgrade --install --create-namespace rook-ceph-cluster ") {
			t.Errorf("deploy ran\n%s\nwant the cluster chart installed", got)
		}
	})
}

// For a kind cluster, host networking deploys as it always did, however it is
// asked for: the chart is installed with values that ask for it.
func TestDeployKindAllowsHostNetwork(t *testing.T) {
	for _, tc := range hostNetworkAsks {
		t.Run(tc.name, func(t *testing.T) {
			f := newFakeHypervisor()
			cfg, log := stubDeployHost(t, "k1", f)
			t.Setenv("ROOKET_VM", "1")
			tc.ask(t, cfg)

			if err := runDeploy(t); err != nil {
				t.Fatalf("deploy: %v", err)
			}
			if got := calls(t, log); !strings.Contains(got, "upgrade --install --create-namespace "+tc.chart+" ") {
				t.Errorf("deploy ran\n%s\nwant the %s chart installed", got, tc.chart)
			}
			dir, err := deployValuesDir("k1")
			if err != nil {
				t.Fatal(err)
			}
			v, err := values.LoadFile(filepath.Join(dir, tc.chart+".yaml"))
			if err != nil {
				t.Fatal(err)
			}
			if got := valueAt(v, tc.path); got != tc.value {
				t.Errorf("the %s chart's %s = %v, want %v", tc.chart, strings.Join(tc.path, "."), got, tc.value)
			}
			requireCalls(t, f)
		})
	}
}

// deploy operator installs only the operator chart, so of a VM cluster it
// refuses the operator's setting that puts every Ceph pod on its node's
// network, and nothing of the cluster chart's, which it does not install.
func TestDeployOperatorVMRefusesHostNetwork(t *testing.T) {
	const want = `cluster "c1" runs in a VM, where the host cannot reach the cluster's nodes, so host networking is not supported`
	for _, tc := range hostNetworkAsks {
		t.Run(tc.name, func(t *testing.T) {
			f := newFakeHypervisor()
			cfg, log := stubDeployHost(t, "c1", f)
			if err := writeMode("c1", modeVM); err != nil {
				t.Fatal(err)
			}
			f.setDomain("c1", vm.Running, true)
			tc.ask(t, cfg)

			var err error
			captureStdout(t, func() { err = deployOperatorCmd.RunE(deployOperatorCmd, nil) })
			if tc.chart == chartCluster {
				requireCalls(t, f, "state c1")
				if err != nil {
					t.Fatalf("deploy operator: %v", err)
				}
				if got := calls(t, log); !strings.Contains(got, "upgrade --install --create-namespace rook-ceph ") {
					t.Errorf("deploy operator ran\n%s\nwant the operator chart installed", got)
				}
				return
			}
			requireCalls(t, f)
			if err == nil || err.Error() != want {
				t.Fatalf("deploy operator = %v, want %q", err, want)
			}
			if got := calls(t, log); got != "" {
				t.Errorf("a refused deploy operator ran\n%s", got)
			}
		})
	}
}

// A kind cluster's devices are the host's, found as they always were, and
// libvirt is not asked.
func TestDeployResolvesKindDevicesOnHost(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	f := newFakeHypervisor()
	useFakeHypervisor(t, f)
	keep(t, &hostByPathDir)
	byPath := t.TempDir()
	hostByPathDir = func() string { return byPath }
	dev := filepath.Join(t.TempDir(), "sdz")
	if err := os.WriteFile(dev, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	const iqn = "iqn.2003-01.local.rooket:k1-worker0-disk0"
	if err := os.Symlink(dev, filepath.Join(byPath, iscsiByPathPrefix+iqn+iscsiByPathSuffix)); err != nil {
		t.Fatal(err)
	}

	resolve, done, err := clusterDeviceResolver(t.Context(), "k1")
	if err != nil {
		t.Fatalf("clusterDeviceResolver: %v", err)
	}
	defer done()
	if got, err := resolve(iqn); err != nil || got != dev {
		t.Errorf("resolve(%s) = %q, %v; want the host's %s", iqn, got, err, dev)
	}
	requireCalls(t, f)
}
