package cmd

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"

	"github.com/jhoblitt/rooket/internal/run"
	"github.com/jhoblitt/rooket/internal/vm"
)

// libvirtHypervisor is the hypervisor: libvirt's session, through internal/vm.
type libvirtHypervisor struct{}

func (libvirtHypervisor) Preflight() error { return vm.Preflight() }

// Prepared returns the prepared image under the image cache's lock, lending
// the build sshPort. The build's throwaway domain is in the record of
// rooket's domains while it may exist, so a build that dies, or one that
// cannot remove its domain, leaves a domain the next build, or prune, finds.
func (h libvirtHypervisor) Prepared(ctx context.Context, w io.Writer, sshPort int) (string, error) {
	dir, err := vm.CacheDir()
	if err != nil {
		return "", err
	}
	release, err := vm.LockCache(w, dir)
	if err != nil {
		return "", err
	}
	defer release()
	removeInterruptedBuilds(w)
	return whileDomainRecorded(w, h, vm.BakeCluster(), func() (string, error) {
		return vm.Prepared(ctx, w, dir, sshPort)
	})
}

// removeInterruptedBuilds removes the throwaway domains that interrupted image
// builds left: each in the record of rooket's domains that is named as a
// build's, has no state dir, and whose process is gone. The caller holds
// the image cache's lock, which a build holds from before it records its
// domain until it has removed it, but only that of its own cache: the record
// follows $HOME and the cache $XDG_CACHE_HOME first, so a process still there
// may be building in another cache.
// removeLeftoversLocked takes each one's own lock, checks again that it has
// no state dir, and leaves alone a domain rooket did not create.
func removeInterruptedBuilds(w io.Writer) {
	recorded, err := recordedDomains()
	if err != nil {
		run.Fprintf(w, "warning: not looking for VMs left by interrupted image builds: %v\n", err)
		return
	}
	root, err := stateDirRoot()
	if err != nil {
		run.Fprintf(w, "warning: not looking for VMs left by interrupted image builds: %v\n", err)
		return
	}
	var left []string
	for _, n := range recorded {
		if !vm.IsBakeCluster(n) || bakeAlive(n) {
			continue
		}
		if _, err := os.Stat(filepath.Join(root, n)); errors.Is(err, fs.ErrNotExist) {
			left = append(left, n)
		}
	}
	if len(left) == 0 {
		return
	}
	run.Fprintf(w, "==> removing the VMs that interrupted image builds left\n")
	removeLeftoversLocked(w, root, left)
}

// bakeAlive reports whether the process that named the image build's cluster n
// for itself is there, or one that has its number since. A var so tests can
// answer for processes of their own.
var bakeAlive = func(n string) bool {
	if n == vm.BakeCluster() {
		return true
	}
	_, pid, _ := strings.Cut(n, "-")
	p, err := strconv.Atoi(pid)
	if err != nil || p < 1 {
		return false
	}
	return !errors.Is(syscall.Kill(p, 0), syscall.ESRCH)
}

// whileDomainRecorded runs build with cluster's domain in the record of
// rooket's domains. When build returns, however it ends, the domain is dropped
// from the record only if h finds it gone.
func whileDomainRecorded(w io.Writer, h hypervisor, cluster string, build func() (string, error)) (string, error) {
	if err := recordDomain(cluster); err != nil {
		return "", err
	}
	path, err := build()
	state, serr := h.State(w, cluster)
	switch {
	case serr != nil:
		run.Fprintf(w, "warning: %s stays in the record of rooket's VMs, since its state cannot be read: %v\n", vm.DomainName(cluster), serr)
	case state != vm.Absent:
		run.Fprintf(w, "warning: %s was left %s; it stays in the record of rooket's VMs for prune to remove\n", vm.DomainName(cluster), state)
	default:
		if ferr := forgetDomain(cluster); ferr != nil {
			run.Fprintf(w, "warning: %s stays in the record of rooket's VMs: %v\n", vm.DomainName(cluster), ferr)
		}
	}
	return path, err
}

// ImageID identifies the image at path by its size and when it was built, and
// is empty when there is none. No two builds make the same image, and a disk
// that overlays one of them is corrupt on any other.
func (libvirtHypervisor) ImageID(path string) (string, error) {
	fi, err := os.Stat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("inspect the VM image: %w", err)
	}
	return fmt.Sprintf("%d-%d", fi.Size(), fi.ModTime().UnixNano()), nil
}

// CreateOverlay holds the image cache's lock while it runs, since backing is
// in the cache.
func (libvirtHypervisor) CreateOverlay(w io.Writer, backing, path string) error {
	dir, err := vm.CacheDir()
	if err != nil {
		return err
	}
	release, err := vm.LockCache(w, dir)
	if err != nil {
		return err
	}
	defer release()
	return vm.CreateOverlay(w, backing, path)
}

func (libvirtHypervisor) CreateDisk(w io.Writer, path string, sizeGB int) error {
	return vm.CreateDisk(w, path, sizeGB)
}

func (libvirtHypervisor) Define(w io.Writer, d vm.Domain) error {
	xml, err := vm.DomainXML(d)
	if err != nil {
		return err
	}
	return vm.Define(w, xml)
}

func (libvirtHypervisor) Start(w io.Writer, cluster string) error { return vm.Start(w, cluster) }

func (libvirtHypervisor) Shutdown(w io.Writer, cluster string) error { return vm.Shutdown(w, cluster) }

func (libvirtHypervisor) Destroy(w io.Writer, cluster string) error { return vm.Destroy(w, cluster) }

func (libvirtHypervisor) Undefine(w io.Writer, cluster string) error { return vm.Undefine(w, cluster) }

func (libvirtHypervisor) State(w io.Writer, cluster string) (vm.State, error) {
	return vm.DomState(w, cluster)
}

func (libvirtHypervisor) MemorySaved(w io.Writer, cluster string) (bool, error) {
	return vm.MemorySaved(w, cluster)
}

func (libvirtHypervisor) Marked(w io.Writer, cluster string) (bool, error) {
	return vm.Marked(w, cluster)
}

func (libvirtHypervisor) AvailableMiB() (int, error) { return vm.AvailableMiB("/proc/meminfo") }

func (libvirtHypervisor) ResidentMiB(w io.Writer, cluster string) (int, error) {
	return vm.ResidentMiB(w, cluster)
}

func (libvirtHypervisor) Dial(ctx context.Context, addr, keyPath, knownHostPath, consolePath string) (guestConn, error) {
	c, err := vm.Dial(ctx, addr, keyPath, knownHostPath, consolePath)
	if err != nil {
		// A nil *vm.Client in the interface would not compare equal to nil.
		return nil, err
	}
	return c, nil
}
