package cmd

import (
	"cmp"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/jhoblitt/rooket/internal/cluster"
	"github.com/jhoblitt/rooket/internal/run"
	"github.com/jhoblitt/rooket/internal/vm"
)

// vmSize is what --vm-memory, --vm-cpus and --vm-disk ask for. A zero field
// is a flag the user did not pass.
type vmSize struct {
	MemoryMiB, VCPUs, DataDiskGB int
	// IgnoreMemory is --vm-ignore-memory. It is not a size: it is never
	// recorded, and has no part in whether a VM's size has changed.
	IgnoreMemory bool
}

// The size of a VM created without the size flags.
const (
	vmDefaultMemoryMiB  = 16384
	vmDefaultVCPUs      = 8
	vmDefaultDataDiskGB = 100
)

// The smallest VM a one-worker cluster without Ceph has been seen to come up
// in; a new VM below it draws a warning.
const (
	vmLeastMemoryMiB = 4096
	vmLeastVCPUs     = 2
)

// hypervisor is what vmlifecycle needs from internal/vm; tests use a fake.
type hypervisor interface {
	Preflight() error
	Prepared(ctx context.Context, w io.Writer, sshPort int) (string, error) // takes the cache lock itself
	ImageID(path string) (string, error)                                    // empty when there is no image
	CreateOverlay(w io.Writer, backing, path string) error
	CreateDisk(w io.Writer, path string, sizeGB int) error
	Define(w io.Writer, d vm.Domain) error
	Start(w io.Writer, cluster string) error
	Shutdown(w io.Writer, cluster string) error
	Destroy(w io.Writer, cluster string) error
	Undefine(w io.Writer, cluster string) error
	State(w io.Writer, cluster string) (vm.State, error)
	Marked(w io.Writer, cluster string) (bool, error)
	MemorySaved(w io.Writer, cluster string) (bool, error)
	AvailableMiB() (int, error)
	ResidentMiB(w io.Writer, cluster string) (int, error) // 0 for a VM that is not running
	Dial(ctx context.Context, addr, keyPath, knownHostPath, consolePath string) (guestConn, error)
}

var hv hypervisor = libvirtHypervisor{} // the real one; tests replace it

// isStaticBinary answers whether the rooket at a path is statically linked.
// Tests replace it, since a test binary is not.
var isStaticBinary = staticBinary

// vmSetupCache starts the host's shared image cache. Tests replace it, since
// the real one drives the container engine.
var vmSetupCache = setupCache

// How long the VM's life waits, and how often it looks. Tests shorten them.
var (
	// vmDialLimit bounds the wait for a started guest to answer SSH.
	vmDialLimit = 120 * time.Second
	// vmBriefDialLimit bounds the chance a running VM never logged in to has
	// to answer before it is taken for one that never will.
	vmBriefDialLimit = 15 * time.Second
	// vmStopLimit is how long a guest has to power off when asked before it
	// is forced off. A guest running a kind cluster took 11 s.
	vmStopLimit = 30 * time.Second
	// vmPollInterval is how often a stopping VM's state is read.
	vmPollInterval = time.Second
	// vmWatchInterval is how often the state of a VM that guest commands run
	// in is read (see watchVM).
	vmWatchInterval = 3 * time.Second
	// vmWatchStopLimit is how long the end of a guest command waits for the
	// question the watch last asked libvirt.
	vmWatchStopLimit = 5 * time.Second
	// vmLostLimit is how long libvirt is given to report a VM stopped once
	// the connection to its guest was lost.
	vmLostLimit = 3 * time.Second
)

// vmGuestStateDir is the guest's rooket's state directory for a cluster.
const vmGuestStateDir = "/root/.local/share/rooket/%s"

// vmFiles are the paths of a cluster's VM files, all in <state dir>/vm.
type vmFiles struct {
	dir, root, data, key, knownHost, console string
}

func vmFilesFor(name string) (vmFiles, error) {
	state, err := stateDirPath(name)
	if err != nil {
		return vmFiles{}, err
	}
	dir := filepath.Join(state, "vm")
	return vmFiles{
		dir:       dir,
		root:      filepath.Join(dir, "root.qcow2"),
		data:      filepath.Join(dir, "data.qcow2"),
		key:       filepath.Join(dir, "id_ed25519"),
		knownHost: filepath.Join(dir, "known_host"),
		console:   filepath.Join(dir, "console.log"),
	}, nil
}

// vmEnsureRunning makes the cluster's VM exist and run, and returns a connection to it.
//
// The caller holds the cluster's lock (LockCluster) throughout, and has
// already recorded the cluster's mode as vm: this never creates the state
// directory, so a run that dies here cannot leave one that reads as a kind
// cluster. A VM that does not exist is made from whatever of its disks and
// key are missing; what exists is kept. A VM that is shut off is defined again
// from its record and the ports it has now, then started. A running VM is
// used as it is, unless its record says the cluster was taken down: then it
// is shut down first and started as a stopped one is. The guest must have its
// network guard loaded and its data disk mounted before anything is put in
// it. registryPort is forwarded into the guest as the same port. A VM record
// that cannot be read is refused before libvirt is asked anything.
//
// The one thing in <state dir>/vm this ever deletes is a VM the host has never
// logged in to, which holds nothing: when its readable record carries the
// mark the run that created its root disk gave it, its domain exists and is
// rooket's, and it is not running or does not answer within vmBriefDialLimit,
// the VM is removed and created again, keeping its record, before anything
// else is done with it. Otherwise a VM that never answers would be waited for,
// and timed out on, by every run.
func vmEnsureRunning(ctx context.Context, out io.Writer, name string, size vmSize, registryPort int) (_ guestConn, err error) {
	if !isVM(name) {
		return nil, fmt.Errorf("cluster %q is not recorded as a VM cluster", name)
	}
	recorded, err := usableVMRecord(name)
	if err != nil {
		return nil, err
	}
	if err := vmPreflight(); err != nil {
		return nil, err
	}
	made, err := vmHasDisks(name)
	if err != nil {
		return nil, err
	}
	recordLost := made && recorded == (vmRecord{})
	if recordLost {
		if recorded.DataDiskGB, err = vmDataDiskGB(name); err != nil {
			return nil, err
		}
	}
	r, err := vmSized(name, recorded, size, made)
	if err != nil {
		return nil, err
	}
	if recordLost {
		run.Fprintf(out, "warning: the record of the VM of cluster %q, its %s, is missing; the VM keeps its data disk and gets %d GiB of memory and %d vCPU, which --vm-memory and --vm-cpus set\n",
			name, vmRecordFile, r.MemoryMiB/1024, r.VCPUs)
	}
	if !made && (r.MemoryMiB < vmLeastMemoryMiB || r.VCPUs < vmLeastVCPUs) {
		run.Fprintf(out, "warning: a VM of %d GiB and %d vCPU is smaller than the %d GiB and %d vCPU a one-worker cluster without Ceph needs, and may never come up\n",
			r.MemoryMiB/1024, r.VCPUs, vmLeastMemoryMiB/1024, vmLeastVCPUs)
	}
	files, err := vmFilesFor(name)
	if err != nil {
		return nil, err
	}

	state, err := ownDomainState(out, name)
	if err != nil {
		return nil, err
	}
	// From here any domain of the cluster's name is its VM.
	defer func() { err = namePaused(name, err) }()
	if state == vm.ShutOff || state == vm.Absent {
		if state, err = vmDropOrphanedRoot(out, name, recorded, files, state); err != nil {
			return nil, err
		}
	}
	if state == vm.ShutOff {
		if state, err = vmResumeSaved(out, name, recorded, size); err != nil {
			return nil, err
		}
	}
	// An interrupted down leaves the VM running with its cluster recorded as
	// down, and still live in it. The guest's half deletes such a cluster,
	// which must not happen while its OSDs are mapped.
	if state == vm.Running && recorded.Down {
		if err := shutdownVM(ctx, out, name); err != nil {
			return nil, err
		}
		if state, err = vmDropOrphanedRoot(out, name, recorded, files, vm.ShutOff); err != nil {
			return nil, err
		}
	}
	if recorded.NeverLoggedIn && state != vm.Absent {
		answers, err := vmAnswersBriefly(ctx, out, name, state, recorded.SSHPort, files)
		if err != nil {
			return nil, err
		}
		if !answers {
			run.Fprintf(out, "==> the VM of cluster %q has never been logged in to and does not answer, so it holds nothing; creating it again\n", name)
			if err := vmRemove(out, name); err != nil {
				return nil, err
			}
			state = vm.Absent
		}
	}
	switch state {
	case vm.Running:
		// The VM's own network process holds its ports, so they are used as
		// recorded rather than checked.
		if r.SSHPort == 0 || r.APIPort == 0 {
			return nil, fmt.Errorf("the VM for cluster %q is running, but rooket has no record of the ports it forwards: %s",
				name, vmRestartAdvice(name))
		}
		if missing, err := isMissing(files.key); err != nil {
			return nil, err
		} else if missing {
			return nil, vmKeyLost(name, files.key)
		}
	case vm.Paused:
		return nil, &vmPausedError{name: name, err: errors.New("rooket does not resume it")}
	case vm.Absent, vm.ShutOff:
		// Checked before the VM's record, ports and disks are written or
		// made, so that a refused new VM keeps only what was recorded before
		// it was asked to run, its mode, source and registry port, and a
		// retry with less memory works. vmSized refuses a change to a
		// recorded size.
		checkMemory := func(out io.Writer) error {
			if size.IgnoreMemory {
				return nil
			}
			return vmCheckMemory(out, name, r.MemoryMiB, made)
		}
		if err := checkMemory(out); err != nil {
			return nil, err
		}
		if r, err = vmStart(ctx, out, name, r, files, registryPort, checkMemory); err != nil {
			return nil, err
		}
	default:
		return nil, fmt.Errorf("the VM for cluster %q is %s, and rooket starts only one that is shut off: %s",
			name, state, vmRestartAdvice(name))
	}

	// The guest pulls through the host's cache, and nothing else starts it for
	// a VM cluster. Without it the guest pulls from upstream, so it only warns.
	run.Fprintf(out, "==> starting the shared OCI pull-through cache\n")
	if err := vmSetupCache(out); err != nil {
		run.Fprintf(out, "warning: image cache unavailable (%v); the VM will pull directly from upstream\n", err)
	}

	addr := net.JoinHostPort("127.0.0.1", strconv.Itoa(r.SSHPort))
	run.Fprintf(out, "==> waiting for the VM of cluster %q to answer on %s\n", name, addr)
	w := watchVM(ctx, name)
	defer func() { err = w.stop(err) }()
	dialCtx, cancel := context.WithTimeout(w.ctx, vmDialLimit)
	g, err := hv.Dial(dialCtx, addr, files.key, files.knownHost, files.console)
	cancel()
	if errors.Is(err, context.DeadlineExceeded) {
		return nil, vmNoAnswer(name, addr, files.console, err)
	}
	if err != nil {
		return nil, fmt.Errorf("reaching the VM of cluster %q: %w", name, err)
	}
	if err := checkGuest(w.ctx, g, name); err != nil {
		g.Close()
		return nil, err
	}
	if err := recordLoggedIn(name); err != nil {
		g.Close()
		return nil, err
	}
	if _, err := g.Output(w.ctx, guestSetClock(time.Now())); err != nil {
		run.Fprintf(out, "warning: could not check the clock of the VM of cluster %q: %v\n", name, err)
	}
	if err := pushRooket(w.ctx, g, out); err != nil {
		g.Close()
		return nil, err
	}
	return g, nil
}

// guestSetClock is the command that sets the guest's clock to now unless it is
// within two seconds of it. A VM that was paused, or whose memory was saved,
// goes on from the time it had, and the guest's chrony, which steps the clock
// only when it starts, would take hours to catch up.
func guestSetClock(now time.Time) string {
	return fmt.Sprintf("d=$(($(date +%%s) - %d)); [ ${d#-} -le 2 ] || date -s @%d", now.Unix(), now.Unix())
}

// runningRooket is the binary this process runs. The path os.Executable
// returns can name a file replaced since the process started, as by a go
// install during an up; this cannot.
const runningRooket = "/proc/self/exe"

// requireStaticRooket refuses a rooket that needs the host's libraries, since
// the same binary is run inside the guest.
func requireStaticRooket() error {
	static, err := isStaticBinary(runningRooket)
	if err != nil {
		return err
	}
	if !static {
		exe, err := os.Executable()
		if err != nil {
			exe = runningRooket
		}
		return fmt.Errorf("a cluster that runs in a VM needs a statically linked rooket, because the same binary runs inside the VM, "+
			"and %s is not: build it with CGO_ENABLED=0, or use a released binary", exe)
	}
	return nil
}

// vmSized returns the cluster's VM record r, the zero record when it has none,
// with its size settled. A VM's size is fixed once it is made, that is, has a
// disk, so a size flag that then disagrees with the record is refused. Until
// then the size asked for replaces a recorded one, which an interrupted run
// left. For a size neither gives, the default is what the VM will have.
// Nothing is written.
func vmSized(name string, r vmRecord, size vmSize, made bool) (vmRecord, error) {
	for _, f := range []struct {
		asked    int
		recorded *int
	}{
		{size.MemoryMiB, &r.MemoryMiB}, {size.VCPUs, &r.VCPUs}, {size.DataDiskGB, &r.DataDiskGB},
	} {
		if !made && f.asked != 0 {
			*f.recorded = f.asked
		}
		if f.asked != 0 && *f.recorded != 0 && f.asked != *f.recorded {
			return vmRecord{}, fmt.Errorf("the VM for cluster %q is %d vCPU, %d GiB memory, %d GiB disk; "+
				"its size cannot change: run 'rooket down --delete-disks --name %s' first",
				name, r.VCPUs, r.MemoryMiB/1024, r.DataDiskGB, name)
		}
	}
	fill := func(recorded *int, asked, def int) {
		if *recorded == 0 {
			*recorded = cmp.Or(asked, def)
		}
	}
	fill(&r.MemoryMiB, size.MemoryMiB, vmDefaultMemoryMiB)
	fill(&r.VCPUs, size.VCPUs, vmDefaultVCPUs)
	fill(&r.DataDiskGB, size.DataDiskGB, vmDefaultDataDiskGB)
	return r, nil
}

// vmHasDisks reports whether the cluster's VM has a disk. One an interrupted
// run left empty holds nothing and does not count.
func vmHasDisks(name string) (bool, error) {
	files, err := vmFilesFor(name)
	if err != nil {
		return false, err
	}
	for _, p := range []string{files.root, files.data} {
		fi, err := os.Lstat(p)
		if err == nil && fi.Size() > 0 {
			return true, nil
		}
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return false, fmt.Errorf("inspect %s: %w", p, err)
		}
	}
	return false, nil
}

// vmDataDiskGB is the size of the cluster's data disk as the disk itself has
// it, or 0 when there is none.
func vmDataDiskGB(name string) (int, error) {
	files, err := vmFilesFor(name)
	if err != nil {
		return 0, err
	}
	size, err := vm.DiskSize(files.data)
	if errors.Is(err, fs.ErrNotExist) {
		return 0, nil
	}
	return int(size >> 30), err
}

// vmDropOrphanedRoot removes the root disk of the cluster's VM, in state and
// not running, when the image it overlays is not on record, is gone from the
// image cache or has been built again, or when the login key, the only one its guest accepts, is
// missing, and returns the state the VM is then in. Such a disk can never boot,
// or never be logged in to. The cluster is on the data disk, which is kept, and vmCreate
// makes a root disk on the image of today. The domain goes with the disk:
// memory libvirt saved of the old one must not be resumed on the new.
func vmDropOrphanedRoot(out io.Writer, name string, r vmRecord, files vmFiles, state vm.State) (vm.State, error) {
	if missing, err := isMissing(files.root); err != nil || missing {
		return state, err
	}
	keyLost, err := isMissing(files.key)
	if err != nil {
		return state, err
	}
	var why string
	if r.Image == "" {
		why = fmt.Sprintf("rooket has no record of the image that the VM of cluster %q was made from", name)
	} else if keyLost && !r.NeverLoggedIn {
		why = fmt.Sprintf("the login key %s of the VM of cluster %q is missing, and its guest accepts no other", files.key, name)
	} else {
		id, err := hv.ImageID(r.Image)
		if err != nil {
			return state, err
		}
		if id != "" && (r.ImageID == "" || id == r.ImageID) {
			return state, nil
		}
		why = fmt.Sprintf("the image %s that the VM of cluster %q was made from is gone or was built again", r.Image, name)
	}
	run.Fprintf(out, "==> %s; making the VM's root disk anew and keeping its data disk, which holds the cluster\n", why)
	if state != vm.Absent {
		if err := hv.Undefine(out, name); err != nil {
			return state, err
		}
	}
	if err := os.Remove(files.root); err != nil {
		return vm.Absent, fmt.Errorf("remove the root disk of the VM of cluster %q: %w", name, err)
	}
	return vm.Absent, nil
}

// vmResumeSaved resumes the cluster's shut-off VM when libvirt has saved its
// memory, and returns the state the VM is then in. Booting it instead would
// lose whatever its guest had not yet written to its disks, as a power cut
// does. It comes back as it was defined when it was saved, so its ports are
// those recorded.
func vmResumeSaved(out io.Writer, name string, r vmRecord, size vmSize) (vm.State, error) {
	saved, err := hv.MemorySaved(out, name)
	if err != nil {
		return "", err
	}
	if !saved {
		return vm.ShutOff, nil
	}
	if !size.IgnoreMemory {
		if err := vmCheckMemory(out, name, r.MemoryMiB, true); err != nil {
			return "", err
		}
	}
	run.Fprintf(out, "==> resuming the VM of cluster %q, whose memory libvirt saved\n", name)
	if err := hv.Start(out, name); err != nil {
		return "", fmt.Errorf("%w; it needs the ports it had, so free one that is taken and run up again; if it cannot be resumed, %s",
			err, vmDiscardSavedAdvice(name))
	}
	return vm.Running, nil
}

// vmDiscardSavedAdvice says how to go on without the memory libvirt saved.
func vmDiscardSavedAdvice(name string) string {
	return fmt.Sprintf("'virsh -c %s managedsave-remove %s' discards the saved memory, "+
		"and the next up boots the VM afresh, as after a power cut", vm.URI, vm.DomainName(name))
}

// vmStart records r, the size of a VM that is not running, gives the VM its
// ports, creates what it lacks, defines it from r and those ports,
// and starts it. It returns the record as it now stands. checkMemory is as
// vmCreate takes it.
func vmStart(ctx context.Context, out io.Writer, name string, r vmRecord, files vmFiles, registryPort int, checkMemory func(io.Writer) error) (vmRecord, error) {
	if err := writeVMRecord(name, r); err != nil {
		return r, err
	}
	var err error
	if r.SSHPort, r.APIPort, err = reserveVMPorts(name); err != nil {
		return r, err
	}
	if r, err = vmCreate(ctx, out, name, r, files, checkMemory); err != nil {
		return r, err
	}
	key, err := vm.AuthorizedKey(files.key)
	if err != nil {
		return r, err
	}
	run.Fprintf(out, "==> defining the VM of cluster %q\n", name)
	if err := hv.Define(out, vm.Domain{
		Cluster:       name,
		MemoryMiB:     r.MemoryMiB,
		VCPUs:         r.VCPUs,
		RootDisk:      files.root,
		DataDisk:      files.data,
		ConsoleLog:    files.console,
		AuthorizedKey: key,
		Ports:         vm.Ports{SSH: r.SSHPort, API: r.APIPort, Registry: registryPort},
	}); err != nil {
		return r, err
	}
	run.Fprintf(out, "==> starting the VM of cluster %q\n", name)
	return r, hv.Start(out, name)
}

// vmCreate makes whichever of the VM's root disk, data disk and login key do
// not exist, keeping those that do: a creation that died partway is finished,
// and a VM whose domain or files were removed by hand comes back with what is
// left. The key is made before the root disk, and one missing beside a root
// disk that has been logged in to is refused: a guest keeps the first key it is
// given, and accepts no other (see vmDropOrphanedRoot). The domain is recorded first, so that prune can
// find whatever a run that dies here leaves. checkMemory is asked again once the image is ready and before
// the VM has a disk that would fix its size: building the image can take
// minutes, in which another VM can have taken the host's memory.
func vmCreate(ctx context.Context, out io.Writer, name string, r vmRecord, files vmFiles, checkMemory func(io.Writer) error) (vmRecord, error) {
	if err := recordDomain(name); err != nil {
		return r, err
	}
	if err := os.MkdirAll(files.dir, 0o700); err != nil {
		return r, fmt.Errorf("create the VM directory of cluster %q: %w", name, err)
	}
	hadCluster := r.Image != "" && !r.NeverLoggedIn
	rootMissing, err := isUnmade(files.root)
	if err != nil {
		return r, err
	}
	if missing, err := isUnmade(files.key); err != nil {
		return r, err
	} else if missing {
		if !rootMissing && !r.NeverLoggedIn {
			return r, vmKeyLost(name, files.key)
		}
		if _, err := vm.NewKey(files.key); err != nil {
			return r, err
		}
	}
	if rootMissing {
		// A new root disk makes host keys of its own.
		if err := os.Remove(files.knownHost); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return r, fmt.Errorf("forget the host key of the VM of cluster %q: %w", name, err)
		}
		run.Fprintf(out, "==> preparing the VM image\n")
		// Nothing listens on the cluster's SSH port until its VM starts, so
		// the image build may borrow it.
		image, err := hv.Prepared(ctx, out, r.SSHPort)
		if err != nil {
			return r, err
		}
		// What it warns of has been said.
		if err := checkMemory(io.Discard); err != nil {
			return r, err
		}
		if r.ImageID, err = hv.ImageID(image); err != nil {
			return r, err
		}
		// Recorded before the overlay exists, so the record never lacks the
		// image of a root disk that does, nor, until the host logs in, the
		// mark that lets a later run remove a VM this run made. A data disk
		// already there may hold a cluster, so its VM is not marked.
		r.Image = image
		dataMissing, err := isUnmade(files.data)
		if err != nil {
			return r, err
		}
		if dataMissing {
			r.NeverLoggedIn = true
		}
		if err := writeVMRecord(name, r); err != nil {
			return r, err
		}
		run.Fprintf(out, "==> creating the VM's root disk\n")
		if err := hv.CreateOverlay(out, image, files.root); err != nil {
			return r, err
		}
	}
	if missing, err := isUnmade(files.data); err != nil {
		return r, err
	} else if missing {
		if hadCluster {
			run.Fprintf(out, "warning: the data disk %s of cluster %q is missing, and what the cluster held with it; making an empty one\n", files.data, name)
		}
		run.Fprintf(out, "==> creating the VM's %d GiB data disk\n", r.DataDiskGB)
		if err := hv.CreateDisk(out, files.data, r.DataDiskGB); err != nil {
			return r, err
		}
	}
	return r, nil
}

// vmKeyLost is the error for the cluster's VM existing without the login key
// at path, the only one its guest accepts.
func vmKeyLost(name, path string) error {
	return fmt.Errorf("the login key %s of the VM of cluster %q is missing, and its guest accepts no other; "+
		"once the VM is off, up makes it a new system disk and key: %s", path, name, vmRestartAdvice(name))
}

// isUnmade reports whether a disk or key of a VM is still to be made. Each is
// made by claiming its name with an empty file and then writing it, so a run
// killed in between leaves an empty one, which holds nothing, is removed, and
// is made again.
func isUnmade(path string) (bool, error) {
	fi, err := os.Lstat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return true, nil
	}
	if err != nil {
		return false, fmt.Errorf("inspect %s: %w", path, err)
	}
	if !fi.Mode().IsRegular() || fi.Size() > 0 {
		return false, nil
	}
	if err := os.Remove(path); err != nil {
		return false, fmt.Errorf("remove the empty file an interrupted run left: %w", err)
	}
	return true, nil
}

func isMissing(path string) (bool, error) {
	_, err := os.Stat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return true, nil
	}
	if err != nil {
		return false, fmt.Errorf("inspect %s: %w", path, err)
	}
	return false, nil
}

// ownDomainState returns the state of the cluster's domain, refusing one that
// exists without rooket's marker for this cluster.
func ownDomainState(out io.Writer, name string) (vm.State, error) {
	state, err := hv.State(out, name)
	if err != nil {
		return "", err
	}
	if state == vm.Absent {
		return state, nil
	}
	marked, err := hv.Marked(out, name)
	if err != nil {
		return "", err
	}
	if !marked {
		return "", fmt.Errorf("the libvirt domain %s was not created by rooket, so rooket leaves it alone: "+
			"remove it yourself, or use another cluster name than %q", vm.DomainName(name), name)
	}
	return state, nil
}

// vmAnswersBriefly reports whether the cluster's VM, in state, answers SSH on
// sshPort within vmBriefDialLimit. A running VM never logged in to may only be
// slow to boot; one that is not running cannot answer, and is not waited for.
// Only an interruption of ctx is an error.
func vmAnswersBriefly(ctx context.Context, out io.Writer, name string, state vm.State, sshPort int, files vmFiles) (bool, error) {
	if state != vm.Running || sshPort == 0 {
		return false, nil
	}
	addr := net.JoinHostPort("127.0.0.1", strconv.Itoa(sshPort))
	run.Fprintf(out, "==> the VM of cluster %q has never been logged in to; giving it %s to answer on %s\n", name, vmBriefDialLimit, addr)
	dialCtx, cancel := context.WithTimeout(ctx, vmBriefDialLimit)
	defer cancel()
	g, err := hv.Dial(dialCtx, addr, files.key, files.knownHost, files.console)
	if err == nil {
		g.Close()
		return true, nil
	}
	if ctx.Err() != nil {
		return false, fmt.Errorf("waiting for the VM of cluster %q to answer: %w", name, ctx.Err())
	}
	return false, nil
}

// recordLoggedIn clears the mark of a VM never logged in to once the host has
// logged in to it and found the guest fit for use: from then on the VM may
// hold a cluster, and is never created again. A record that cannot be read is
// left as it is.
func recordLoggedIn(name string) error {
	r, ok := readVMRecord(name)
	if !ok || !r.NeverLoggedIn {
		return nil
	}
	r.NeverLoggedIn = false
	return writeVMRecord(name, r)
}

// vmPausedError is err, met while libvirt has the cluster's VM paused: libvirt
// pauses a VM whose disk images cannot be written, and nothing in it answers
// until it is resumed.
type vmPausedError struct {
	name string
	err  error
}

func (e *vmPausedError) Error() string {
	return fmt.Sprintf("the VM for cluster %q is paused by libvirt, which usually means the host is out of disk space: %v; "+
		"once there is space, 'virsh -c %s resume %s' continues it with its cluster, "+
		"while 'rooket down --name %s' stops it and the next up makes a new cluster",
		e.name, e.err, vm.URI, vm.DomainName(e.name), e.name)
}

func (e *vmPausedError) Unwrap() error { return e.err }

// vmOff returns an error saying that the VM of cluster name does not run, for
// a command that reached nothing in it, or nil when the VM runs, its state
// cannot be read, or the cluster has none.
func vmOff(name string) error {
	if !isVM(name) {
		return nil
	}
	switch state, err := hv.State(io.Discard, name); {
	case err != nil:
		return nil
	case state == vm.Paused:
		return &vmPausedError{name: name, err: errors.New("nothing in it answers")}
	case state == vm.ShutOff || state == vm.Absent:
		return fmt.Errorf("the VM of cluster %q is %s; run 'rooket up' to start it", name, state)
	}
	return nil
}

// vmNotServing is vmOff for a command that needs the cluster's API server: it
// also names one that does not answer though the VM runs, as after the guest
// restarted by itself, which starts none of the cluster.
func vmNotServing(name string) error {
	if err := vmOff(name); err != nil {
		return err
	}
	if !isVM(name) {
		return nil
	}
	if r, ok := readVMRecord(name); !ok || r.APIPort == 0 || vmAPIAnswers(r.APIPort) {
		return nil
	}
	return fmt.Errorf("the VM of cluster %q runs, but the cluster's API server in it does not answer; "+
		"run 'rooket up', which resumes the cluster or says why it cannot", name)
}

// vmAPIAnswers reports whether an API server answers on the host's port that a
// VM forwards to its cluster's. Any answer will do, so whose it is goes
// unchecked, and nothing is sent that would matter. Tests replace it.
var vmAPIAnswers = func(port int) bool {
	c := http.Client{Timeout: 15 * time.Second, Transport: &http.Transport{
		TLSClientConfig:   &tls.Config{InsecureSkipVerify: true},
		DisableKeepAlives: true,
	}}
	resp, err := c.Get("https://" + net.JoinHostPort("127.0.0.1", strconv.Itoa(port)) + "/readyz")
	if err != nil {
		return false
	}
	resp.Body.Close()
	return true
}

// namePaused returns err as a vmPausedError when libvirt reports the cluster's
// VM paused and err does not already say so. A state that cannot be read
// leaves err as it is.
func namePaused(name string, err error) error {
	if err == nil {
		return nil
	}
	if _, said := errors.AsType[*vmPausedError](err); said {
		return err
	}
	if state, serr := hv.State(io.Discard, name); serr == nil && state == vm.Paused {
		return &vmPausedError{name: name, err: err}
	}
	return err
}

// vmWatch watches the VM of a cluster while guest commands run in it; see
// watchVM.
type vmWatch struct {
	ctx    context.Context // ends when the VM stops being able to answer
	cancel context.CancelCauseFunc
	name   string
	quit   chan struct{}
	ended  chan struct{}
}

// vmStopped is why a vmWatch ended its context: the state its VM was read in.
type vmStopped struct{ state vm.State }

func (s vmStopped) Error() string { return fmt.Sprintf("the VM is %s", s.state) }

// watchVM starts watching the VM of cluster name while guest commands run in
// it, under the context it returns, derived from ctx. A command in a VM that
// libvirt has paused, as it does one whose disk images cannot be written, gets
// neither output nor an end, and would hold the command that started it for
// ever. So every vmWatchInterval libvirt is asked, quietly, for the VM's state,
// and the context ends when the VM reads paused, shut off or gone; the guest
// command then ends as one whose context ended does. A state that cannot be
// read ends nothing. The caller calls stop once its commands are done.
func watchVM(ctx context.Context, name string) *vmWatch {
	wctx, cancel := context.WithCancelCause(ctx)
	w := &vmWatch{ctx: wctx, cancel: cancel, name: name, quit: make(chan struct{}), ended: make(chan struct{})}
	go func() {
		defer close(w.ended)
		tick := time.NewTicker(vmWatchInterval)
		defer tick.Stop()
		for {
			select {
			case <-w.quit:
				return
			case <-wctx.Done():
				return
			case <-tick.C:
			}
			state, err := hv.State(io.Discard, name)
			if err == nil && (state == vm.Paused || state == vm.ShutOff || state == vm.Absent) {
				cancel(vmStopped{state: state})
				return
			}
		}
	}()
	return w
}

// named returns err, the error of a command run under w's context, saying
// why the VM stopped answering when that is what ended the command. The
// command's own error is kept.
func (w *vmWatch) named(err error) error {
	if err == nil {
		return nil
	}
	stopped, ok := errors.AsType[vmStopped](context.Cause(w.ctx))
	if !ok && errors.Is(err, vm.ErrLost) {
		stopped, ok = vmStoppedNow(w.name)
	}
	if !ok {
		if errors.Is(err, vm.ErrSilent) || errors.Is(err, vm.ErrLost) {
			return vmWentSilent(w.name, err)
		}
		return err
	}
	switch stopped.state {
	case vm.Paused:
		return &vmPausedError{name: w.name, err: err}
	case vm.Absent:
		return fmt.Errorf("the VM for cluster %q stopped existing while rooket was using it: %w", w.name, err)
	default:
		return fmt.Errorf("the VM for cluster %q %s while rooket was using it: %w; run up again to start it; %s",
			w.name, stopped.state, err, vmConsoleEnd(w.name))
	}
}

// vmStoppedNow reports the state of a VM whose connection was just lost, if it
// has stopped. libvirt can take a moment to say so.
func vmStoppedNow(name string) (vmStopped, bool) {
	for deadline := time.Now().Add(vmLostLimit); ; time.Sleep(vmLostLimit / 10) {
		state, err := hv.State(io.Discard, name)
		if err == nil && (state == vm.Paused || state == vm.ShutOff || state == vm.Absent) {
			return vmStopped{state: state}, true
		}
		if time.Now().After(deadline) {
			return vmStopped{}, false
		}
	}
}

// stop ends the watch and returns err as named returns it. The watch may be
// waiting for libvirt, which a wedged daemon never ends, so stop waits for it
// no longer than vmWatchStopLimit: the commands it watched are done.
func (w *vmWatch) stop(err error) error {
	close(w.quit)
	select {
	case <-w.ended:
	case <-time.After(vmWatchStopLimit):
	}
	err = w.named(err)
	w.cancel(nil)
	return err
}

// checkGuest refuses a guest that would not keep the cluster where it
// belongs: one whose network guard is not loaded could reach the host's
// networks, and one whose data disk is not mounted would fill its root disk.
func checkGuest(ctx context.Context, g guestConn, name string) error {
	for _, c := range []struct{ cmd, failed string }{
		{"nft list table inet rooket", "its network guard is not loaded"},
		{"mountpoint -q /var/lib/containers", "its data disk is not mounted at /var/lib/containers"},
	} {
		if _, err := g.Output(ctx, c.cmd); err != nil {
			return fmt.Errorf("the VM of cluster %q cannot be used: %s (%s: %w); %s",
				name, c.failed, c.cmd, err, vmRestartAdvice(name))
		}
	}
	return nil
}

// guestHalf is the kernel-facing half of a VM cluster's bring-up, run in its
// guest: block setup and cluster creation, either or both, and what the host
// tells the guest's rooket for them. up runs both; block setup and cluster
// create each run their own.
type guestHalf struct {
	name          string
	block, create bool

	registryPort                                 int
	workers, diskCount, diskSizeGB               int
	iqnDate, promVersion, promRelease, nodeImage string
	ipFamily                                     cluster.IPFamily
}

// run runs the half in the guest g and, when it creates the cluster, adopts
// its kubeconfig.
//
// The caller holds the cluster's lock throughout. What is left of an old
// cluster is first deleted in the guest when the cluster is recorded as down,
// or when its creation was cut short (see guestCluster). A cluster recorded
// as down is recorded as up only once that cleanup has succeeded, so an
// interrupted cleanup is done again. Then come block setup, when the cluster
// has disks, and cluster creation, told the ports the host chose and the cache
// through the guest's gateway. The guest's kubeconfig is rewritten to reach
// the API server through its forwarded port, and the shape is recorded on the
// host. The VM is watched throughout (see watchVM), and an error met while
// libvirt has the VM paused says so.
func (h guestHalf) run(ctx context.Context, g guestConn, out io.Writer) (err error) {
	name := h.name
	defer func() { err = namePaused(name, err) }()
	w := watchVM(ctx, name)
	defer func() { err = w.stop(err) }()
	ctx = w.ctx
	r, ok := readVMRecord(name)
	if !ok {
		return fmt.Errorf("cluster %q has no record of its VM", name)
	}
	clean, whole := r.Down, false
	if clean {
		run.Fprintf(out, "==> deleting what is left of cluster %q in its VM\n", name)
	} else {
		var cutShort bool
		if whole, cutShort, err = guestCluster(ctx, g, name); err != nil {
			return err
		}
		if cutShort {
			run.Fprintf(out, "==> cluster %q was not completely created last time; deleting what is left of it in its VM\n", name)
			clean = true
		}
	}
	if h.block && !whole {
		if err := recordNewShape(name, h.shape()); err != nil {
			return err
		}
	}
	if clean {
		if err := guestRooket(ctx, g, out, name, "down"); err != nil {
			return err
		}
		if _, err := g.Output(ctx, guestForgetPorts); err != nil {
			return fmt.Errorf("clearing the port forwards the old cluster left in the VM of cluster %q: %w", name, err)
		}
		// The zap freed the OSD disks' blocks in the guest; trimming hands
		// them back to the host's disk image.
		if _, err := g.Output(ctx, "fstrim -a"); err != nil {
			run.Fprintf(out, "warning: could not trim the VM's disks, so the space the old cluster used stays allocated on the host: %v\n", err)
		}
	}
	if r.Down {
		r.Down = false
		if err := writeVMRecord(name, r); err != nil {
			return err
		}
	}

	var gateway string
	if h.create {
		if gateway, err = guestGateway(ctx, g); err != nil {
			return err
		}
	}
	if free, full := guestDiskFull(ctx, g); full {
		run.Fprintf(out, "warning: %s\n", vmDiskFull(name, free))
	} else if free < guestRoomyMiB {
		// Room just given up is the cluster's to resume in, not to take back.
	} else if _, err := g.Output(ctx, guestReserve); err != nil {
		run.Fprintf(out, "warning: could not set room aside on the data disk of the VM of cluster %q: %v\n", name, err)
	}
	defer func() {
		if err == nil || ctx.Err() != nil {
			return
		}
		if free, full := guestDiskFull(ctx, g); full {
			err = fmt.Errorf("%s: %w", vmDiskFull(name, free), err)
		}
	}()
	if whole && h.block && h.diskCount > 0 {
		if err := h.refuseNewShapeOfRunning(ctx, g); err != nil {
			return err
		}
	}
	shape := []string{"--workers", strconv.Itoa(h.workers), "--disk-count", strconv.Itoa(h.diskCount), "--iqn-date", h.iqnDate}
	if h.block && h.diskCount > 0 {
		run.Fprintf(out, "==> block setup in the VM\n")
		args := append([]string{"block", "setup"}, shape...)
		if err := guestRooket(ctx, g, out, name, append(args, "--disk-size", strconv.Itoa(h.diskSizeGB))...); err != nil {
			return err
		}
	}
	if !h.create {
		return nil
	}
	run.Fprintf(out, "==> creating the kind cluster in the VM\n")
	args := append([]string{"cluster", "create"}, shape...)
	args = append(args,
		"--ip-family", string(h.ipFamily),
		"--node-image", h.nodeImage,
		"--prometheus-operator-crds-version", h.promVersion,
		"--prometheus-operator-crds-release", h.promRelease,
		"--registry-port", strconv.Itoa(h.registryPort),
		"--cache-addr", net.JoinHostPort(gateway, "5000"),
		"--api-port", strconv.Itoa(vm.GuestAPIPort),
		"--registry-listen", "0.0.0.0",
	)
	if err := guestRooket(ctx, g, out, name, args...); err != nil {
		return err
	}
	// A guest that crashes before its kernel has written the images podman
	// just pulled is left with an image store podman cannot use.
	if _, err := g.Output(ctx, "sync"); err != nil {
		return fmt.Errorf("writing the new cluster to the disks of the VM of cluster %q: %w", name, err)
	}

	run.Fprintf(out, "==> writing the host's kubeconfig for cluster %q\n", name)
	// The file holds the cluster's client key: it is never printed.
	guestKC, err := g.Output(ctx, "cat "+vm.ShellQuote(fmt.Sprintf(vmGuestStateDir, name)+"/kubeconfig"))
	if err != nil {
		return fmt.Errorf("reading the guest's kubeconfig: %w", err)
	}
	hostKC, err := hostKubeconfig([]byte(guestKC), r.APIPort)
	if err != nil {
		return err
	}
	kc, err := kubeconfigPath(name)
	if err != nil {
		return err
	}
	if err := writeFileAtomic(kc, hostKC, 0o600); err != nil {
		return fmt.Errorf("writing the kubeconfig of cluster %q: %w", name, err)
	}
	return writeShape(name, h.shape())
}

func (h guestHalf) shape() clusterShape {
	return clusterShape{Workers: h.workers, DiskCount: h.diskCount, IQNDate: h.iqnDate, IPFamily: h.ipFamily}
}

// guestCluster reports whether the guest holds a whole cluster, and otherwise
// whether it holds one whose creation never finished: kind nodes of the cluster, without a kubeconfig in the guest.
// The guest's cluster create would resume those as if they were whole, or
// refuse them.
//
// kind puts the cluster in the guest's kubeconfig only when the cluster is
// complete, and takes it out before it deletes a node. What cluster create
// does after that it does again on a cluster that is there. The host's copy
// tells nothing: one lost by itself is no reason to delete the cluster, and it
// outlives a cluster that the guest's cluster create itself deletes to build
// it anew, for another worker count or because its device paths changed. The
// guest's state directory for the cluster tells nothing: block setup makes it,
// ahead of cluster creation.
func guestCluster(ctx context.Context, g guestConn, name string) (whole, cutShort bool, err error) {
	out, err := g.Output(ctx, guestKubeconfigProbe(name))
	if err != nil {
		return false, false, fmt.Errorf("asking the VM for the kubeconfig of cluster %q: %w", name, err)
	}
	if strings.TrimSpace(out) != "missing" {
		return true, false, nil
	}
	nodes, err := g.Output(ctx, "podman ps -a -q --filter label=io.x-k8s.kind.cluster="+vm.ShellQuote(name))
	if err != nil {
		return false, false, fmt.Errorf("asking the VM whether it holds kind nodes of cluster %q: %w", name, err)
	}
	return false, nodes != "", nil
}

const (
	// guestFullMiB is how little room on the guest's data disk is called none.
	// It is more than guestReserve gives up, so that a disk whose room was is
	// still said to be full.
	guestFullMiB = 2048
	// guestRoomyMiB is how much room there must be for guestReserve to take
	// its own.
	guestRoomyMiB = 8192
)

// guestReserve is the guest command that sets room aside on the data disk.
// A cluster does not resume on a full one, so nothing could be removed by its
// means; deleting this file first lets it.
const guestReserve = "[ -e /var/lib/containers/rooket-reserve ] || fallocate -l 1G /var/lib/containers/rooket-reserve"

// guestDiskFull returns the room left on the guest's data disk, in MiB, and
// whether that is next to none. A guest that does not say is not full.
func guestDiskFull(ctx context.Context, g guestConn) (free int, full bool) {
	out, err := g.Output(ctx, "df -m --output=avail /var/lib/containers | tail -n 1")
	if err != nil {
		return 0, false
	}
	free, err = strconv.Atoi(strings.TrimSpace(out))
	return free, err == nil && free < guestFullMiB
}

// vmDiskFull says that the data disk of cluster name's VM has free MiB left,
// and what to do about it. Nothing in the cluster says so itself, and what
// fails for it advises deleting the cluster.
func vmDiskFull(name string, free int) string {
	return fmt.Sprintf("the data disk of the VM of cluster %q is full, with %d MiB left; "+
		"do not delete the cluster for what fails: free room as the README's \"A full data disk\" says, "+
		"which keeps the cluster", name, free)
}

// refuseNewShapeOfRunning refuses a shape other than the one the guest's
// cluster was created with while its nodes run. The guest's cluster create
// refuses it too, but only after block setup has made the disks of the new
// shape, a second target on a live OSD's image among them.
func (h guestHalf) refuseNewShapeOfRunning(ctx context.Context, g guestConn) error {
	data, err := g.Output(ctx, "cat "+vm.ShellQuote(fmt.Sprintf(vmGuestStateDir, h.name)+"/"+shapeFile)+" 2>/dev/null || true")
	if err != nil {
		return fmt.Errorf("asking the VM for the shape of cluster %q: %w", h.name, err)
	}
	var has clusterShape
	if json.Unmarshal([]byte(data), &has) != nil {
		return nil
	}
	want := h.shape()
	if !h.create {
		want.IPFamily = has.IPFamily // block setup is asked for none
	}
	if has == want {
		return nil
	}
	nodes, err := g.Output(ctx, "podman ps -q --filter label=io.x-k8s.kind.cluster="+vm.ShellQuote(h.name))
	if err != nil {
		return fmt.Errorf("asking the VM whether cluster %q runs: %w", h.name, err)
	}
	if nodes == "" {
		return nil
	}
	describe := func(s clusterShape) string {
		return fmt.Sprintf("%d worker(s) with %d disk(s) each, IQN date %s and IP family %s", s.Workers, s.DiskCount, s.IQNDate, s.IPFamily)
	}
	return fmt.Errorf("cluster %q is running with %s, and this run asks for %s: 'rooket down --name %s' deletes the cluster, and the next up makes the new one",
		h.name, describe(has), describe(want), h.name)
}

// guestForgetPorts is the guest command that removes podman's port forwards
// once no container runs. A podman killed while it starts a container leaves
// that container's forward behind, to an address nothing has any more, and
// deleting the container does not remove it. The next cluster's API server is
// published on the same port, and the old forward is matched first. podman
// makes the table again when it next starts a container.
const guestForgetPorts = `[ -n "$(podman ps -q)" ] || nft destroy table inet netavark`

// guestKubeconfigProbe is the guest command that prints "missing" when the
// guest's kubeconfig for the cluster is not there or names no cluster.
func guestKubeconfigProbe(name string) string {
	return "grep -qs server: " + vm.ShellQuote(fmt.Sprintf(vmGuestStateDir, name)+"/kubeconfig") + " || echo missing"
}

// vmStop is what down does: it records the cluster as down and stops its VM,
// keeping its disks.
//
// The caller holds the cluster's lock. A domain rooket did not create is
// refused and nothing is touched. Otherwise, before the VM is touched, a
// cluster with a VM record is recorded as down and the host's kubeconfig is
// removed, so 'rooket k' says the cluster is down. A stop that then fails or
// is interrupted leaves that record, and the next up still deletes what is
// left of the old cluster instead of resuming it. A running guest is asked to
// power off and forced off if it has not within vmStopLimit; a VM in any other
// active state, such as paused, cannot answer and is forced off at once.
func vmStop(ctx context.Context, out io.Writer, name string) error {
	state, err := ownDomainState(out, name)
	if err != nil {
		return err
	}
	if r, ok := readVMRecord(name); ok {
		r.Down = true
		if err := writeVMRecord(name, r); err != nil {
			return err
		}
	} else if made, err := vmHasDisks(name); err == nil && made {
		run.Fprintf(out, "warning: the record of the VM of cluster %q, its %s, is missing or cannot be read, so the cluster cannot be recorded as down, "+
			"and the next up may resume it instead of making a new one; 'rooket down --delete-disks --name %s' deletes it\n", name, vmRecordFile, name)
	}
	kc, err := kubeconfigPath(name)
	if err != nil {
		return err
	}
	if err := os.Remove(kc); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("remove the kubeconfig of cluster %q: %w", name, err)
	}

	switch state {
	case vm.Absent, vm.ShutOff:
	case vm.Running:
		if err := shutdownVM(ctx, out, name); err != nil {
			return err
		}
	default:
		run.Fprintf(out, "==> forcing off the VM of cluster %q, which is %s\n", name, state)
		return hv.Destroy(out, name)
	}
	return nil
}

// shutdownVM asks the cluster's running guest to power off and waits up to
// vmStopLimit for it, forcing it off if it has not.
func shutdownVM(ctx context.Context, out io.Writer, name string) error {
	run.Fprintf(out, "==> shutting down the VM of cluster %q\n", name)
	if err := hv.Shutdown(out, name); err != nil {
		// virsh refuses to shut down a guest that has just powered off of
		// its own accord, which is the stop that was asked for.
		if state, serr := hv.State(io.Discard, name); serr == nil && (state == vm.ShutOff || state == vm.Absent) {
			return nil
		}
		return err
	}
	deadline := time.Now().Add(vmStopLimit)
	for {
		// Polled quietly: each read would otherwise trace a virsh line.
		state, err := hv.State(io.Discard, name)
		if err != nil {
			return err
		}
		if state == vm.ShutOff || state == vm.Absent {
			return nil
		}
		if !time.Now().Before(deadline) {
			break
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("waiting for the VM of cluster %q to shut down: %w", name, ctx.Err())
		case <-time.After(vmPollInterval):
		}
	}
	run.Fprintf(out, "the VM did not shut down within %s; forcing it off\n", vmStopLimit)
	return hv.Destroy(out, name)
}

// vmRemove is what down --delete-disks does to the VM: it forces the VM off,
// removes its definition and every file in <state dir>/vm, its disks
// included, and drops it from the record of rooket's domains.
//
// The caller holds the cluster's lock. A domain rooket did not create is
// refused and nothing is touched; when there is no domain, the files and the
// record entry are removed all the same.
func vmRemove(out io.Writer, name string) error {
	state, err := ownDomainState(out, name)
	if err != nil {
		return err
	}
	if state != vm.Absent {
		run.Fprintf(out, "==> removing the VM of cluster %q\n", name)
		if err := hv.Destroy(out, name); err != nil {
			return err
		}
		if err := hv.Undefine(out, name); err != nil {
			return errors.Join(err, recordForcedOff(name))
		}
	}
	files, err := vmFilesFor(name)
	if err != nil {
		return err
	}
	if err := os.RemoveAll(files.dir); err != nil {
		return fmt.Errorf("remove the VM disks of cluster %q: %w", name, err)
	}
	return forgetDomain(name)
}

// recordForcedOff records the cluster as down when its VM was forced off but
// could not be removed. Its cluster was meant to go, so the next up builds a
// new one instead of resuming it as after a host reboot. A VM with no record,
// a leftover's or one that cannot be read, has none to change.
func recordForcedOff(name string) error {
	r, ok := readVMRecord(name)
	if !ok {
		return nil
	}
	r.Down = true
	return writeVMRecord(name, r)
}
