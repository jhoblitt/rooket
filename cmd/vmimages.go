package cmd

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"

	"github.com/jhoblitt/rooket/internal/vm"
)

// unusedImages returns the paths of the images in the VM image cache that no
// cluster can use, the clusters with a state dir being names less removing.
//
// A prepared image is unused when no cluster's VM record names it and it is
// not the one this rooket would use: an up records its image only after it
// has let go of the cache, so for a moment no record names a new cluster's
// image. A stock image is unused when it is not the one this rooket's pin
// names and no prepared image that is kept overlays it. A prepared image
// whose name does not say which stock image it overlays keeps them all, and
// is kept. Nothing else in the cache is an image to remove. A cluster whose
// VM's disks may overlay an image no record names, its record lost,
// unreadable, or naming no image, stops the removal of any.
//
// The proof has two limits. It reads the VM records of one state root, this
// rooket's, which follows $HOME, while the image cache follows
// $XDG_CACHE_HOME first: setups that share a cache and not a state root see
// each other's images as unused. And between an up's build letting go of the
// cache and its record naming the image, that image is kept only as the one
// this rooket would use, so a rooket with another recipe sees it as unused.
func unusedImages(names []string, removing map[string]bool) ([]string, error) {
	inUse := map[string]bool{}
	for _, n := range names {
		if removing[n] {
			continue
		}
		dir, err := stateDirPath(n)
		if err != nil {
			continue
		}
		files, err := vmFilesFor(n)
		if err != nil {
			return nil, err
		}
		if _, err := os.Stat(filepath.Join(dir, vmRecordFile)); errors.Is(err, fs.ErrNotExist) {
			// The VM's root disk overlays the image only the record named.
			if _, err := os.Lstat(files.root); err == nil {
				return nil, fmt.Errorf("cluster %q has its VM's root disk but no VM record, so the image it uses is unknown", n)
			} else if !errors.Is(err, fs.ErrNotExist) {
				return nil, err
			}
			continue
		} else if err != nil {
			return nil, err
		}
		r, ok := readVMRecord(n)
		if !ok {
			return nil, fmt.Errorf("the VM record of cluster %q cannot be read, so the image it uses is unknown", n)
		}
		if r.Image == "" {
			// A record written over the disks of a VM, as one could be before
			// an unreadable record was refused, names no image. A first up
			// that ended before it made the root disk has none to name.
			if _, err := os.Lstat(files.root); err == nil {
				return nil, fmt.Errorf("the VM record of cluster %q names no image, but its VM has a root disk, so the image it uses is unknown", n)
			} else if !errors.Is(err, fs.ErrNotExist) {
				return nil, err
			}
			continue
		}
		inUse[filepath.Base(r.Image)] = true
	}

	cacheDir, err := vm.CacheDir()
	if err != nil {
		return nil, err
	}
	current, err := vm.PreparedPath(cacheDir)
	if err != nil {
		return nil, err
	}
	inUse[filepath.Base(current)] = true
	stock, err := vm.StockImageName()
	if err != nil {
		return nil, err
	}
	stockInUse := map[string]bool{stock: true}
	allStockInUse := false
	for name := range inUse {
		if img, ok := vm.ParseImage(name); ok && img.Prepared {
			stockInUse[img.Stock] = true
			allStockInUse = allStockInUse || img.Stock == ""
		}
	}
	entries, err := os.ReadDir(cacheDir)
	if err != nil {
		return nil, err
	}
	for _, e := range entries {
		if img, ok := vm.ParseImage(e.Name()); ok && img.Prepared && (img.Stock == "" || !e.Type().IsRegular()) {
			allStockInUse = true
		}
	}
	var unused []string
	for _, e := range entries {
		img, ok := vm.ParseImage(e.Name())
		if !ok || img.Stock == "" || !e.Type().IsRegular() {
			continue
		}
		if (img.Prepared && !inUse[e.Name()]) || (!img.Prepared && !stockInUse[img.Stock] && !allStockInUse) {
			unused = append(unused, filepath.Join(cacheDir, e.Name()))
		}
	}
	return unused, nil
}

// removeUnusedImages removes each of planned that is still unused. The caller
// holds the image cache's lock, which every up that creates a disk on an
// image holds while it does.
func removeUnusedImages(out io.Writer, planned []string) {
	_, names, err := stateDirNames()
	if err == nil {
		var unused []string
		if unused, err = unusedImages(names, nil); err == nil {
			for _, img := range planned {
				if !slices.Contains(unused, img) {
					continue
				}
				if err := os.Remove(img); err != nil {
					fmt.Fprintf(out, "warning: remove %s: %v\n", img, err)
				} else {
					fmt.Fprintf(out, "removed %s\n", img)
				}
			}
			return
		}
	}
	fmt.Fprintf(out, "warning: not removing any VM image: %v\n", err)
}
