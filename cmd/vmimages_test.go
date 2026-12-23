package cmd

import (
	"bufio"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/jhoblitt/rooket/internal/vm"
)

// writeCacheFiles creates each named file, empty, in the VM image cache.
func writeCacheFiles(t *testing.T, cache string, names ...string) {
	t.Helper()
	for _, n := range names {
		writeFile(t, filepath.Join(cache, n), "")
	}
}

// prune removes the images in the VM image cache that no cluster can use: a
// prepared image no cluster records, and a stock image no image it keeps
// overlays. It keeps the image this rooket would use, and the stock image its
// pin names, though no cluster records either: an up records its image only
// after it has let go of the cache. Nothing else in the cache is an image for
// prune to remove, and --dry-run removes nothing.
func TestPruneRemovesOnlyUnusedImages(t *testing.T) {
	const old, gone = "0123456789ab", "fedcba987654"
	used, unused := "prepared-"+old+"-111111111111.qcow2", "prepared-"+old+"-222222222222.qcow2"
	removed := []string{unused, "stock-" + gone, "prepared-" + gone + "-333333333333.qcow2"}
	stock, err := vm.StockImageName()
	if err != nil {
		t.Fatal(err)
	}
	for _, built := range []bool{true, false} {
		t.Run(fmt.Sprintf("this rooket's image built %v", built), func(t *testing.T) {
			f := newFakeHypervisor()
			_, cache := vmSweepHost(t, f, downHost{})
			current, err := vm.PreparedPath(cache)
			if err != nil {
				t.Fatal(err)
			}
			addVMCluster(t, f, "vm-user", vm.Running, filepath.Join(cache, used))
			kept := []string{"stock-" + old, used, stock, ".lock", ".bake-77.qcow2", ".stock-" + gone + ".123.part", "kind-" + old, "tools-" + old + "/kind"}
			if built {
				kept = append(kept, filepath.Base(current))
			}
			if err := os.Mkdir(filepath.Join(cache, "tools-"+old), 0o755); err != nil {
				t.Fatal(err)
			}
			writeCacheFiles(t, cache, slices.Concat(kept, removed)...)

			out, err := runPrune(t, "--dry-run")
			if err != nil {
				t.Fatalf("prune --dry-run: %v\n%s", err, out)
			}
			for _, n := range removed {
				if !strings.Contains(out, filepath.Join(cache, n)) {
					t.Errorf("prune --dry-run printed\n%s\nwant %s listed", out, n)
				}
			}
			for _, n := range slices.Concat(kept, removed) {
				requireFileKept(t, filepath.Join(cache, n))
			}

			if out, err = runPrune(t, "--dry-run=false", "--force"); err != nil {
				t.Fatalf("prune: %v\n%s", err, out)
			}
			for _, n := range removed {
				requireFileGone(t, filepath.Join(cache, n))
			}
			for _, n := range kept {
				requireFileKept(t, filepath.Join(cache, n))
			}
			requireNoCalls(t, f, "shutdown", "destroy", "undefine")
		})
	}
}

// prune removes no image it cannot show unused: none while a cluster's VM
// record cannot be read, since that cluster's image is unknown, and no stock
// image while a prepared image is named in a way it cannot read the stock
// image from.
func TestPruneKeepsImagesItCannotProveUnused(t *testing.T) {
	const old = "0123456789ab"
	unused := "prepared-" + old + "-222222222222.qcow2"

	t.Run("an unreadable VM record", func(t *testing.T) {
		f := newFakeHypervisor()
		_, cache := vmSweepHost(t, f, downHost{})
		addVMCluster(t, f, "vm-user", vm.Running, "")
		dir, err := stateDirPath("vm-user")
		if err != nil {
			t.Fatal(err)
		}
		writeFile(t, filepath.Join(dir, vmRecordFile), "{")
		writeCacheFiles(t, cache, "stock-"+old, unused)

		out, err := runPrune(t, "--force")
		if err != nil {
			t.Fatalf("prune: %v\n%s", err, out)
		}
		requireFileKept(t, filepath.Join(cache, "stock-"+old))
		requireFileKept(t, filepath.Join(cache, unused))
		if !strings.Contains(out, "vm-user") {
			t.Errorf("prune printed\n%s\nwant it to say whose record it could not read", out)
		}
	})

	// The disks of a VM whose record is gone still overlay its image, which
	// only the record named.
	t.Run("a VM's disks without its record", func(t *testing.T) {
		f := newFakeHypervisor()
		_, cache := vmSweepHost(t, f, downHost{})
		addVMCluster(t, f, "vm-user", vm.Running, "")
		dir, err := stateDirPath("vm-user")
		if err != nil {
			t.Fatal(err)
		}
		if err := os.Remove(filepath.Join(dir, vmRecordFile)); err != nil {
			t.Fatal(err)
		}
		writeCacheFiles(t, cache, "stock-"+old, unused)

		out, err := runPrune(t, "--force")
		if err != nil {
			t.Fatalf("prune: %v\n%s", err, out)
		}
		requireFileKept(t, filepath.Join(cache, "stock-"+old))
		requireFileKept(t, filepath.Join(cache, unused))
		if !strings.Contains(out, "vm-user") {
			t.Errorf("prune printed\n%s\nwant it to say whose disks keep the images", out)
		}
	})

	// A record rewritten over the disks of a VM, as one could be before such
	// records were refused, names no image; the disks still overlay one.
	t.Run("a VM's disks with no image recorded", func(t *testing.T) {
		f := newFakeHypervisor()
		_, cache := vmSweepHost(t, f, downHost{})
		addVMCluster(t, f, "vm-user", vm.Running, "")
		writeCacheFiles(t, cache, "stock-"+old, unused)

		out, err := runPrune(t, "--force")
		if err != nil {
			t.Fatalf("prune: %v\n%s", err, out)
		}
		requireFileKept(t, filepath.Join(cache, "stock-"+old))
		requireFileKept(t, filepath.Join(cache, unused))
		if !strings.Contains(out, "vm-user") {
			t.Errorf("prune printed\n%s\nwant it to say whose disks keep the images", out)
		}
	})

	// A first up that ended before it made the root disk has nothing on any
	// image, and does not keep the others.
	for _, record := range []bool{true, false} {
		t.Run(fmt.Sprintf("no root disk yet, a record = %v", record), func(t *testing.T) {
			f := newFakeHypervisor()
			_, cache := vmSweepHost(t, f, downHost{})
			files := addVMCluster(t, f, "vm-user", vm.Running, "")
			if err := os.Remove(files.root); err != nil {
				t.Fatal(err)
			}
			if !record {
				if err := os.Remove(filepath.Join(filepath.Dir(files.dir), vmRecordFile)); err != nil {
					t.Fatal(err)
				}
			}
			writeCacheFiles(t, cache, unused)

			if out, err := runPrune(t, "--force"); err != nil {
				t.Fatalf("prune: %v\n%s", err, out)
			}
			requireFileGone(t, filepath.Join(cache, unused))
		})
	}

	t.Run("a prepared image named another way", func(t *testing.T) {
		f := newFakeHypervisor()
		_, cache := vmSweepHost(t, f, downHost{})
		// Its image overlays a stock image the cache does not hold, so only
		// the image named another way keeps stock-<old>.
		addVMCluster(t, f, "vm-user", vm.Running, filepath.Join(cache, "prepared-fedcba987654-111111111111.qcow2"))
		other := "prepared-" + old + "-0123456789abcdef.qcow2"
		writeCacheFiles(t, cache, "stock-"+old, other, unused)

		if out, err := runPrune(t, "--force"); err != nil {
			t.Fatalf("prune: %v\n%s", err, out)
		}
		requireFileKept(t, filepath.Join(cache, "stock-"+old))
		requireFileKept(t, filepath.Join(cache, other))
		requireFileGone(t, filepath.Join(cache, unused))
	})
}

// prune decides again, holding the image cache's lock, which of the images it
// planned to remove are unused, and removes only those: a cluster that records
// one after prune looked, here as prune removes an orphan's VM before it takes
// the cache's lock, keeps it. It removes none while another rooket holds the
// cache, as an up does while it creates a disk on an image.
func TestPruneDecidesImagesUnderTheCacheLock(t *testing.T) {
	const old, orphan, late = "0123456789ab", "vm-orphan", "vm-late"
	first, second := "prepared-"+old+"-111111111111.qcow2", "prepared-"+old+"-222222222222.qcow2"

	t.Run("an image recorded after prune looked", func(t *testing.T) {
		f := newFakeHypervisor()
		_, cache := vmSweepHost(t, f, downHost{})
		addVMCluster(t, f, orphan, vm.ShutOff, "")
		recordTakenDown(t, orphan)
		writeCacheFiles(t, cache, "stock-"+old, first, second)
		f.hook = func(call string) {
			if call == "undefine "+orphan {
				if err := writeVMRecord(late, vmRecord{Image: filepath.Join(cache, first)}); err != nil {
					t.Error(err)
				}
			}
		}

		out, err := runPrune(t, "--force")
		if err != nil {
			t.Fatalf("prune: %v\n%s", err, out)
		}
		if !strings.Contains(out, filepath.Join(cache, first)) {
			t.Fatalf("prune printed\n%s\nwant %s planned for removal", out, first)
		}
		requireFileKept(t, filepath.Join(cache, first))
		requireFileKept(t, filepath.Join(cache, "stock-"+old))
		requireFileGone(t, filepath.Join(cache, second))
	})

	t.Run("another rooket holding the cache", func(t *testing.T) {
		f := newFakeHypervisor()
		_, cache := vmSweepHost(t, f, downHost{})
		addVMCluster(t, f, "vm-user", vm.Running, filepath.Join(cache, "prepared-fedcba987654-111111111111.qcow2"))
		images := []string{filepath.Join(cache, "stock-"+old), filepath.Join(cache, first)}
		writeCacheFiles(t, cache, "stock-"+old, first)
		held, err := os.OpenFile(filepath.Join(cache, ".lock"), os.O_CREATE|os.O_RDWR, 0o644)
		if err != nil {
			t.Fatal(err)
		}
		if err := syscall.Flock(int(held.Fd()), syscall.LOCK_EX); err != nil {
			t.Fatal(err)
		}
		var once sync.Once
		release := func() { once.Do(func() { held.Close() }) }
		t.Cleanup(release)

		// The other rooket lets go once prune says it is waiting for it, and
		// not before; the bound only ends a prune that never finishes.
		setPruneFlags(t, "--force")
		r, w, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		keep(t, &os.Stdout)
		os.Stdout = w
		var out strings.Builder
		read := make(chan struct{})
		go func() {
			defer close(read)
			lines := bufio.NewScanner(r)
			for lines.Scan() {
				out.WriteString(lines.Text() + "\n")
				if strings.Contains(lines.Text(), "waiting for another rooket") {
					for _, img := range images {
						if _, err := os.Stat(img); err != nil {
							t.Errorf("%s went while another rooket held the image cache (stat: %v)", img, err)
						}
					}
					release()
				}
			}
		}()
		bound := time.AfterFunc(time.Minute, func() {
			t.Error("prune did not finish within a minute")
			release()
		})
		err = pruneCmd.RunE(pruneCmd, nil)
		bound.Stop()
		w.Close()
		<-read
		if err != nil {
			t.Fatalf("prune: %v\n%s", err, out.String())
		}
		if !strings.Contains(out.String(), "waiting for another rooket") {
			t.Errorf("prune printed\n%s\nwant it to say it waited for the image cache", out.String())
		}
		for _, img := range images {
			requireFileGone(t, img)
		}
	})
}
