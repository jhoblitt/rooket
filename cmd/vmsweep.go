package cmd

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"

	"github.com/jhoblitt/rooket/internal/run"
	"github.com/jhoblitt/rooket/internal/vm"
)

// sweepModes splits the clusters with a state dir, names, into kind clusters
// and VM clusters.
func sweepModes(names []string) (kinds, vms []string) {
	for _, n := range names {
		if isVM(n) {
			vms = append(vms, n)
		} else {
			kinds = append(kinds, n)
		}
	}
	return kinds, vms
}

// neverHadVM reports whether VM cluster name, whose state dir is dir, never
// had a VM, so that libvirt need not be asked about it: recorded, the record
// of rooket's domains as read, does not hold it, and dir holds no VM's files
// (see holdsVMFiles). A domain is recorded before its disks are made, and
// forgotten only after they are removed, so files the record does not account
// for mean the record lost the domain, which libvirt is then asked about.
func neverHadVM(recorded []string, name, dir string) (bool, error) {
	if slices.Contains(recorded, name) {
		return false, nil
	}
	holds, err := holdsVMFiles(dir)
	if err != nil {
		return false, fmt.Errorf("look for the files of the VM of cluster %q: %w", name, err)
	}
	return !holds, nil
}

// isLeftoverVM reports whether rooket recorded a VM for the cluster, which has
// no state directory any more. The throwaway VM of an image build never has
// one, and is not a cluster's.
func isLeftoverVM(name string) bool {
	dir, err := stateDirPath(name)
	if err != nil || vm.IsBakeCluster(name) {
		return false
	}
	if missing, err := isMissing(dir); err != nil || !missing {
		return false
	}
	recorded, err := recordedDomains()
	if err != nil {
		run.Printf("warning: cannot tell whether cluster %q has left a VM: %v\n", name, err)
		return false
	}
	return slices.Contains(recorded, name)
}

// domainProbe is what libvirt says of a cluster's domain: its state, and
// whether it carries rooket's marker for the cluster; or why it could not say.
type domainProbe struct {
	state  vm.State
	marked bool
	err    error
}

// foreign reports whether the domain exists without rooket's marker for its
// cluster, and so is not rooket's to touch.
func (p domainProbe) foreign() bool {
	return p.err == nil && p.state != vm.Absent && !p.marked
}

// ownState is the state of the cluster's own VM: none, when the domain is not
// rooket's.
func (p domainProbe) ownState() vm.State {
	if p.foreign() {
		return vm.Absent
	}
	return p.state
}

// probeDomain asks libvirt about cluster name's domain, tracing to w.
func probeDomain(w io.Writer, name string) domainProbe {
	state, err := hv.State(w, name)
	if err != nil || state == vm.Absent {
		return domainProbe{state: state, err: err}
	}
	marked, err := hv.Marked(w, name)
	return domainProbe{state: state, marked: marked, err: err}
}

// probeDomains is probeDomain for each of names.
func probeDomains(w io.Writer, names []string) map[string]domainProbe {
	probes := map[string]domainProbe{}
	for _, n := range names {
		probes[n] = probeDomain(w, n)
	}
	return probes
}

// removeLeftovers is removeLeftoversLocked under the image cache's lock.
func removeLeftovers(out io.Writer, root string, names []string) (left []string) {
	cacheDir, err := vm.CacheDir()
	if err == nil {
		var release func()
		if release, err = vm.LockCache(out, cacheDir); err == nil {
			defer release()
			return removeLeftoversLocked(out, root, names)
		}
	}
	run.Fprintf(out, "warning: leaving every leftover VM: %v\n", err)
	return names
}

// removeLeftoversLocked removes each leftover in names, a domain the record of
// rooket's domains holds for a cluster with no state dir, with vmRemove, which
// leaves alone a domain rooket did not create. It returns those it left.
//
// The caller holds the image cache's lock, without which no leftover can be
// told from the throwaway domain of an image build in progress: a build
// records its domain, with no state dir, and holds the lock until it has
// removed it. Any other cluster has a state dir before its domain is recorded,
// and each leftover's own lock, held from the check that it still has none to
// its removal, keeps one from appearing.
func removeLeftoversLocked(out io.Writer, root string, names []string) (left []string) {
	locks, skipped := lockSweep(out, root, names)
	defer locks.releaseAll()
	recorded, err := recordedDomains()
	if err != nil {
		run.Fprintf(out, "warning: leaving every leftover VM: %v\n", err)
		return names
	}
	var held []string
	for _, n := range names {
		if skipped[n] {
			left = append(left, n)
			continue
		}
		held = append(held, n)
		if !slices.Contains(recorded, n) {
			continue
		}
		if _, err := os.Stat(filepath.Join(root, n)); !errors.Is(err, fs.ErrNotExist) {
			run.Fprintf(out, "skipping %s: cluster %q has a state directory now\n", vm.DomainName(n), n)
			left = append(left, n)
			continue
		}
		if err := vmRemove(out, n); err != nil {
			run.Fprintf(out, "warning: leaving %s: %v\n", vm.DomainName(n), err)
			left = append(left, n)
			continue
		}
		run.Fprintf(out, "removed %s\n", vm.DomainName(n))
	}
	removeStatelessLockFiles(root, held)
	return left
}
