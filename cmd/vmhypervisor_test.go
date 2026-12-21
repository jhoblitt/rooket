package cmd

import (
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/jhoblitt/rooket/internal/vm"
)

// prune removes, under the image cache's lock, an image no record names, so
// the lock must be held while a root disk is made on one.
func TestCreateOverlayHoldsTheImageCacheLock(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	cache, err := vm.CacheDir()
	if err != nil {
		t.Fatal(err)
	}
	bin := t.TempDir()
	seen := filepath.Join(bin, "seen")
	stub := "#!/bin/sh\nif flock -n '" + filepath.Join(cache, ".lock") + "' true; then echo free; else echo held; fi >>'" + seen + "'\n"
	if err := os.WriteFile(filepath.Join(bin, "qemu-img"), []byte(stub), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	backing := filepath.Join(cache, "prepared-x.qcow2")
	writeFile(t, backing, "an image")

	if err := (libvirtHypervisor{}).CreateOverlay(io.Discard, backing, filepath.Join(t.TempDir(), "root.qcow2")); err != nil {
		t.Fatalf("CreateOverlay: %v", err)
	}
	if got, err := os.ReadFile(seen); err != nil || string(got) != "held\n" {
		t.Errorf("the image cache's lock was %q while qemu-img ran (%v), want it held", got, err)
	}
}

func TestImageIDTellsBuildsApart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "prepared.qcow2")
	id := func() string {
		t.Helper()
		got, err := (libvirtHypervisor{}).ImageID(path)
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	if got := id(); got != "" {
		t.Errorf("ImageID of no image = %q, want none", got)
	}
	writeFile(t, path, "one build")
	first := id()
	if first == "" || id() != first {
		t.Errorf("ImageID = %q then %q, want the same one twice", first, id())
	}
	later := time.Now().Add(time.Hour)
	if err := os.Chtimes(path, later, later); err != nil {
		t.Fatal(err)
	}
	if got := id(); got == first {
		t.Errorf("ImageID of a later build of the same size = %q, the first one's", got)
	}
}
