package cmd

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jhoblitt/rooket/internal/vm"
)

// Every test in this package starts with guardHypervisor in place of the real
// hypervisor, so a test that reaches a VM without installing a fake fails at
// once instead of running virsh against the developer's own libvirt, and with
// $XDG_CACHE_HOME in a directory of its own (see isolateImageCache).
func init() {
	hv = guardHypervisor{}
	isolateImageCache()
}

// testTempRoot is where the tests' own directories are made, read before any
// test sets TMPDIR.
var testTempRoot = os.TempDir()

// testImageCachePrefix begins the name of the directory isolateImageCache
// makes.
const testImageCachePrefix = "rooket-cmd-test-cache-"

// testImageCache is the directory isolateImageCache made, which TestMain
// removes; empty in a helper this package's tests started.
var testImageCache string

// isolateImageCache points $XDG_CACHE_HOME at a new directory. vm.CacheDir
// follows it before $HOME, so a test that isolates only HOME would otherwise
// reach the developer's real VM image cache, from which prune removes images.
// A helper process a test re-execs inherits its parent's directory.
func isolateImageCache() {
	if dir := os.Getenv("XDG_CACHE_HOME"); filepath.Dir(dir) == testTempRoot && strings.HasPrefix(filepath.Base(dir), testImageCachePrefix) {
		return
	}
	dir, err := os.MkdirTemp(testTempRoot, testImageCachePrefix)
	if err != nil {
		panic(err)
	}
	if err := os.Setenv("XDG_CACHE_HOME", dir); err != nil {
		panic(err)
	}
	testImageCache = dir
}

func TestMain(m *testing.M) {
	code := m.Run()
	if testImageCache != "" {
		os.RemoveAll(testImageCache)
	}
	os.Exit(code)
}

// Every test starts with the VM image cache in a directory of the package's
// own, whatever the developer's environment says, so isolating HOME is enough.
func TestImageCacheIsIsolated(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	dir, err := vm.CacheDir()
	if err != nil {
		t.Fatal(err)
	}
	if want := os.Getenv("XDG_CACHE_HOME"); !strings.HasPrefix(filepath.Base(want), testImageCachePrefix) || !strings.HasPrefix(dir, want+string(filepath.Separator)) {
		t.Errorf("vm.CacheDir() = %s with $XDG_CACHE_HOME %q, want it in a directory the tests made", dir, want)
	}
}

func TestGuardHypervisorRefusesHostVirsh(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "virsh"), []byte("#!/bin/sh\necho running\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir)
	if s, err := hv.State(io.Discard, "c1"); err != nil || s != vm.Running {
		t.Fatalf("State through a test's virsh stub = %q, %v; want the stub's running", s, err)
	}

	keep(t, &testTempRoot)
	testTempRoot = filepath.Join(dir, "elsewhere") // the stub now reads as the host's own virsh
	defer func() {
		if recover() == nil {
			t.Error("State through the host's virsh did not panic")
		}
	}()
	_, _ = hv.State(io.Discard, "c1")
}

// guardHypervisor is the real hypervisor for a test whose PATH holds no virsh
// but the test's own stub, and nothing for any other: each of its calls
// panics, naming the call, when the virsh on PATH is the host's. Calls that
// reach other parts of the host (image downloads, qemu-img, /proc/meminfo, a
// guest's SSH) always panic.
type guardHypervisor struct{}

func (guardHypervisor) refuse(call string) {
	panic(fmt.Sprintf("a test called the hypervisor's %s without installing a fake (useFakeHypervisor); "+
		"the real one would reach this host's libvirt", call))
}

// viaStub returns the real hypervisor for call, and panics when the virsh it
// would run is the host's own: one on PATH outside the tests' directories.
func (h guardHypervisor) viaStub(call string) libvirtHypervisor {
	if p, err := exec.LookPath("virsh"); err == nil && !strings.HasPrefix(p, testTempRoot+string(filepath.Separator)) {
		h.refuse(call)
	}
	return libvirtHypervisor{}
}

func (h guardHypervisor) Preflight() error { return h.viaStub("Preflight").Preflight() }

func (h guardHypervisor) Prepared(context.Context, io.Writer, int) (string, error) {
	h.refuse("Prepared")
	return "", nil
}

func (h guardHypervisor) ImageID(string) (string, error) { h.refuse("ImageID"); return "", nil }

func (h guardHypervisor) CreateOverlay(io.Writer, string, string) error {
	h.refuse("CreateOverlay")
	return nil
}

func (h guardHypervisor) CreateDisk(io.Writer, string, int) error { h.refuse("CreateDisk"); return nil }

func (h guardHypervisor) AvailableMiB() (int, error) { h.refuse("AvailableMiB"); return 0, nil }

func (h guardHypervisor) Dial(context.Context, string, string, string, string) (guestConn, error) {
	h.refuse("Dial")
	return nil, nil
}

func (h guardHypervisor) Define(w io.Writer, d vm.Domain) error {
	return h.viaStub("Define").Define(w, d)
}

func (h guardHypervisor) Start(w io.Writer, c string) error { return h.viaStub("Start").Start(w, c) }

func (h guardHypervisor) Shutdown(w io.Writer, c string) error {
	return h.viaStub("Shutdown").Shutdown(w, c)
}

func (h guardHypervisor) Destroy(w io.Writer, c string) error {
	return h.viaStub("Destroy").Destroy(w, c)
}

func (h guardHypervisor) Undefine(w io.Writer, c string) error {
	return h.viaStub("Undefine").Undefine(w, c)
}

func (h guardHypervisor) State(w io.Writer, c string) (vm.State, error) {
	return h.viaStub("State").State(w, c)
}

func (h guardHypervisor) Marked(w io.Writer, c string) (bool, error) {
	return h.viaStub("Marked").Marked(w, c)
}

func (h guardHypervisor) MemorySaved(w io.Writer, c string) (bool, error) {
	return h.viaStub("MemorySaved").MemorySaved(w, c)
}

func (h guardHypervisor) ResidentMiB(w io.Writer, c string) (int, error) {
	return h.viaStub("ResidentMiB").ResidentMiB(w, c)
}
