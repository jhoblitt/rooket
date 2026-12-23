package cmd

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"os"
	"path/filepath"
	"strconv"

	"github.com/spf13/cobra"

	"github.com/jhoblitt/rooket/internal/cluster"
	"github.com/jhoblitt/rooket/internal/registry"
	"github.com/jhoblitt/rooket/internal/run"
	"github.com/jhoblitt/rooket/internal/vm"
)

// checkVMSizeFlags refuses a VM size flag the user set to less than 1. Like
// checkShapeFlags it needs no cluster, so it runs before one is named.
func checkVMSizeFlags(cmd *cobra.Command) error {
	f := cmd.Flags()
	for _, name := range []string{"vm-memory", "vm-cpus", "vm-disk"} {
		if !f.Changed(name) {
			continue
		}
		if v, err := f.GetInt(name); err != nil {
			return err
		} else if v < 1 {
			return fmt.Errorf("--%s must be more than 0, not %d", name, v)
		}
	}
	return nil
}

// decideMode decides the mode of cluster name for a command that can begin
// one, up, block setup or cluster create, and refuses what does not apply to
// it: the VM's flags for a kind cluster, and, through refuseVM, the command's
// own flags that a VM cluster cannot take. For a VM cluster it then refuses,
// before anything of the cluster is recorded, all that needs only the
// cluster's record and libvirt's answer: a name an image build gives its
// throwaway domain, a host or a rooket that cannot run a VM (see
// vmPreflight), a VM record that cannot be read, a size flag that differs
// from the VM's, and a domain of the cluster's name that rooket did not
// create. A refusal leaves a cluster that did not exist with nothing, its
// lock file included. The caller holds the cluster's lock.
func decideMode(cmd *cobra.Command, name string, refuseVM func() error) (_ clusterMode, err error) {
	defer func() {
		if err != nil {
			leaveNothingOfANewCluster(name)
		}
	}()
	mode, err := resolveMode(name, vmFlagValue(cmd))
	if err != nil {
		return "", err
	}
	if err := checkVMFlags(cmd, mode); err != nil {
		return "", err
	}
	if mode != modeVM {
		return mode, nil
	}
	if err := refuseVM(); err != nil {
		return "", err
	}
	// The build's domain is named, and its UUID derived, as a cluster's
	// would be, so a cluster of the same name would share them.
	if vm.IsBakeCluster(name) {
		return "", fmt.Errorf("cluster %q cannot run in a VM: rooket gives a name of the form bake-<number> to the throwaway VM "+
			"it builds its guest image in; use another name", name)
	}
	// The VM forwards the registry's port as the same number.
	if f := cmd.Flags().Lookup("registry-port"); f != nil && f.Changed && f.Value.String() == strconv.Itoa(vm.GuestAPIPort) {
		return "", fmt.Errorf("--registry-port %d cannot be used for a cluster that runs in a VM: the cluster's API server has that port there", vm.GuestAPIPort)
	}
	if err := vmPreflight(); err != nil {
		return "", err
	}
	recorded, err := usableVMRecord(name)
	if err != nil {
		return "", err
	}
	made, err := vmHasDisks(name)
	if err != nil {
		return "", err
	}
	if _, err := vmSized(name, recorded, vmSizeFlags(cmd), made); err != nil {
		return "", err
	}
	if err := requireShape(cmd, name, recorded); err != nil {
		return "", err
	}
	if _, err := ownDomainState(os.Stdout, name); err != nil {
		return "", err
	}
	return mode, nil
}

// refuseUpVMFlags refuses --skip-block for a VM cluster, whose block setup
// runs in its VM every time the VM starts because cluster creation there needs
// it.
func refuseUpVMFlags() error {
	if upSkipBlock {
		return fmt.Errorf("--skip-block does not apply to a cluster that runs in a VM: its block setup runs in the VM every time the VM starts")
	}
	return nil
}

// requireShape refuses a VM cluster that may exist, not taken down, whose
// recorded shape is lost, unless cmd is given one. It may exist when the host
// has its kubeconfig, or its VM a disk and a login behind it. The defaults would stand in
// for it, and a stopped cluster is deleted to be built anew when it is asked
// for in another shape than its own.
func requireShape(cmd *cobra.Command, name string, r vmRecord) error {
	if _, ok := readShape(name); ok || r.Down {
		return nil
	}
	kc, err := kubeconfigPath(name)
	if err != nil {
		return err
	}
	missing, err := isMissing(kc)
	if err != nil {
		return err
	}
	if missing {
		if made, err := vmHasDisks(name); err != nil || !made || r.NeverLoggedIn {
			return err
		}
	}
	if cmd.Flags().Changed("workers") && cmd.Flags().Changed("disk-count") {
		return nil
	}
	return fmt.Errorf("the record of cluster %q's shape, %s, is missing or cannot be read, and bringing the cluster up in another shape than its own deletes it: "+
		"pass the --workers and --disk-count it was created with, and its --iqn-date and --ip-family if it was given any",
		name, filepath.Join(filepath.Dir(kc), shapeFile))
}

// checkVMFlags refuses the VM's flags for a cluster of mode m that is not a
// VM cluster.
func checkVMFlags(cmd *cobra.Command, m clusterMode) error {
	if m == modeVM {
		return nil
	}
	for _, name := range []string{"vm-memory", "vm-cpus", "vm-disk", "vm-ignore-memory"} {
		if cmd.Flags().Changed(name) {
			return fmt.Errorf("--%s applies only to a cluster that runs in a VM; pass --vm for one", name)
		}
	}
	return nil
}

// vmPreflight checks that this host can run a VM and that this rooket can run
// in one: the same binary runs in the guest, so it must be statically linked.
func vmPreflight() error {
	if err := hv.Preflight(); err != nil {
		return err
	}
	return requireStaticRooket()
}

// leaveNothingOfANewCluster has the release of the cluster's lock remove its
// lock file when the cluster has no state directory, for a command refused
// before it recorded anything of a cluster that did not exist.
func leaveNothingOfANewCluster(name string) {
	if dir, err := stateDirPath(name); err == nil {
		if _, err := os.Stat(dir); errors.Is(err, fs.ErrNotExist) {
			removeClusterLockOnRelease(name)
		}
	}
}

// refuseUpVMHostNetwork refuses an up of cluster name, which is to run in a
// VM, whose deploy would ask for host networking, before anything of the
// cluster is recorded or made. src is where up would deploy from, and
// withOnlySet whether --with-only was passed.
func refuseUpVMHostNetwork(name string, src rookSource, withOnlySet bool) error {
	names, err := activeProfileNames(src.config, upWith, upWithOnly, withOnlySet)
	if err != nil {
		return err
	}
	active, err := loadProfiles(names)
	if err != nil {
		return err
	}
	if err := vmHostNetworkRefusal(name, src, active, upWorkers, true); err != nil {
		leaveNothingOfANewCluster(name)
		return err
	}
	return nil
}

// upVM is a VM cluster's two units of bring-up, in place of block setup with
// the node-image pre-pull and of cluster creation: making the VM run, and the
// guest's half. up runs them with both of the half's steps, and block setup
// and cluster create with their own. start runs before create, and close
// after both.
type upVM struct {
	half          guestHalf // its registry port is the one start settles
	size          vmSize
	requestedPort int
	portExplicit  bool
	ceph          bool // Ceph is deployed once the cluster is up

	g guestConn // the connection start opened, until create closes it
}

// newUpVM is up's units for cluster name.
func newUpVM(cmd *cobra.Command, name string, ipFamily cluster.IPFamily, portExplicit bool) *upVM {
	u := newVMUnits(cmd, guestHalf{
		name: name, block: true, create: true,
		workers: upWorkers, diskCount: upDiskCount, diskSizeGB: upDiskSizeGB, iqnDate: upIQNDate,
		promVersion: upPromVersion, promRelease: upPromRelease, nodeImage: upNodeImage, ipFamily: ipFamily,
	}, upRegistryPort, portExplicit)
	u.ceph = !upSkipDeploy
	return u
}

// newVMUnits is the units that run half, with the VM sized by cmd's flags and
// the registry port asked for as reserveRegistryPort takes it.
func newVMUnits(cmd *cobra.Command, half guestHalf, requestedPort int, portExplicit bool) *upVM {
	return &upVM{half: half, size: vmSizeFlags(cmd), requestedPort: requestedPort, portExplicit: portExplicit}
}

// vmSizeFlags is the size --vm-memory, --vm-cpus and --vm-disk ask for, with
// a zero field for each one the user did not pass, and --vm-ignore-memory.
func vmSizeFlags(cmd *cobra.Command) vmSize {
	f := cmd.Flags()
	get := func(name string) int {
		if !f.Changed(name) {
			return 0
		}
		v, _ := f.GetInt(name)
		return v
	}
	ignore, _ := f.GetBool("vm-ignore-memory")
	return vmSize{MemoryMiB: get("vm-memory") * 1024, VCPUs: get("vm-cpus"), DataDiskGB: get("vm-disk"), IgnoreMemory: ignore}
}

func (u *upVM) start(w io.Writer) error {
	port, err := vmRegistryPort(w, u.half.name, u.requestedPort, u.portExplicit)
	if err != nil {
		return err
	}
	if err := u.recordShape(); err != nil {
		return err
	}
	if err := u.warnSmall(w); err != nil {
		return err
	}
	g, err := vmEnsureRunning(context.Background(), w, u.half.name, u.size, port)
	if err != nil {
		return err
	}
	u.half.registryPort, u.g = port, g
	return nil
}

// recordShape records the shape of a cluster not yet created before the
// minutes its VM takes (see recordNewShape). A cluster create alone does not:
// one that finds no disks set up says nothing of the shape they will have. A
// VM that has been logged in to may hold a whole cluster, whatever became
// of the host's kubeconfig and record, so its shape is left for guestHalf.run
// to record once the guest says it holds none.
func (u *upVM) recordShape() error {
	if !u.half.block {
		return nil
	}
	made, err := vmHasDisks(u.half.name)
	if err != nil {
		return err
	}
	r, _ := readVMRecord(u.half.name)
	if made && !r.Down && !r.NeverLoggedIn {
		return nil
	}
	return recordNewShape(u.half.name, u.half.shape())
}

// vmImagesGB is the room a data disk needs beside the OSD disks. The container
// images of a one-worker cluster with Ceph took 9 GiB of it, and each further
// worker holds its own copy of most of them.
const vmImagesGB = 20

// vmCephMemoryMiB is about what the pods of a one-worker cluster ask for with
// the default charts: 7.6 GiB, and 4 GiB for the CephFS MDS.
const vmCephMemoryMiB = 12288

// warnSmall warns when a VM about to be made is too small for what it is to
// hold. Its data disk is when the OSD disks, full, do not fit beside the
// container images: they are sparse, so such a cluster may come up, and run
// out of space later. Its memory is when Ceph's pods ask for more.
func (u *upVM) warnSmall(w io.Writer) error {
	made, err := vmHasDisks(u.half.name)
	if err != nil || made {
		return err
	}
	size := u.size.DataDiskGB
	if size == 0 {
		size = vmDefaultDataDiskGB
	}
	osds := 0
	if u.half.block {
		osds = u.half.workers * u.half.diskCount * u.half.diskSizeGB
	}
	if size < osds+vmImagesGB {
		run.Fprintf(w, "warning: the VM's %d GiB data disk holds the container images, 9 GiB or more with Ceph, and %d GiB of OSD disks, and may fill up; --vm-disk sets its size\n",
			size, osds)
	}
	if mem := u.size.MemoryMiB; u.ceph && mem != 0 && mem < vmCephMemoryMiB {
		run.Fprintf(w, "warning: a VM of %d GiB is smaller than the %d GiB Ceph asks for with the default charts and one worker, so some of its pods, the CephFS MDS first, may stay Pending\n",
			mem/1024, vmCephMemoryMiB/1024)
	}
	return nil
}

// vmRegistryPort settles a VM cluster's registry port before its VM starts,
// since the VM forwards it into the guest as the same number; requested and
// explicit are as reserveRegistryPort takes them. Only a VM that is shut off
// or absent has its port settled, and not one whose memory libvirt saved,
// which comes back forwarding the port it was started with. Any other's own
// network process holds that port, whatever the VM's state, so it is kept:
// settled as a kind cluster's, it would read as taken by something other than
// the cluster's registry, and be replaced by one the VM does not forward. The
// port of a name another domain holds is kept too, for vmEnsureRunning to
// refuse that domain with the cluster's record as it was.
func vmRegistryPort(w io.Writer, name string, requested int, explicit bool) (int, error) {
	state, err := hv.State(w, name)
	if err != nil {
		return 0, err
	}
	saved := false
	if state == vm.ShutOff {
		if saved, err = hv.MemorySaved(w, name); err != nil {
			return 0, err
		}
	}
	if state == vm.Absent || state == vm.ShutOff && !saved {
		return reserveRegistryPort(w, name, registry.ContainerName(name), requested, explicit)
	}
	p := readRegistryPort(name)
	if p == 0 && saved {
		return 0, fmt.Errorf("the VM for cluster %q has saved memory, but rooket has no record of the registry port it forwards: %s",
			name, vmDiscardSavedAdvice(name))
	}
	if p == 0 {
		return 0, fmt.Errorf("the VM for cluster %q is %s, but rooket has no record of the registry port it forwards: %s",
			name, state, vmRestartAdvice(name))
	}
	return p, nil
}

func (u *upVM) create(w io.Writer) error {
	defer u.close()
	return u.half.run(context.Background(), u.g, w)
}

// close closes the guest connection when create has not.
func (u *upVM) close() {
	if u.g != nil {
		u.g.Close()
		u.g = nil
	}
}

// vmRunning reports whether the cluster's VM is running. A domain without
// rooket's marker is not the cluster's VM, so it does not count; it is left
// for vmEnsureRunning to refuse.
func vmRunning(w io.Writer, name string) (bool, error) {
	state, err := hv.State(w, name)
	if err != nil || state != vm.Running {
		return false, err
	}
	return hv.Marked(w, name)
}

// dialRunningVM connects to the cluster's VM, which must already be running:
// unlike vmEnsureRunning, it neither creates nor starts one. As every command
// that uses the guest does, it makes the guest's rooket this build first,
// watching the VM while it does (see watchVM).
func dialRunningVM(ctx context.Context, out io.Writer, name string) (guestConn, error) {
	state, err := ownDomainState(out, name)
	if err != nil {
		return nil, err
	}
	if state != vm.Running {
		return nil, fmt.Errorf("the VM for cluster %q is not running (run 'rooket up')", name)
	}
	r, _ := readVMRecord(name)
	if r.SSHPort == 0 {
		return nil, fmt.Errorf("the VM for cluster %q is running, but rooket has no record of the SSH port it forwards: %s",
			name, vmRestartAdvice(name))
	}
	files, err := vmFilesFor(name)
	if err != nil {
		return nil, err
	}
	if missing, err := isMissing(files.key); err != nil {
		return nil, err
	} else if missing {
		return nil, vmKeyLost(name, files.key)
	}
	w := watchVM(ctx, name)
	dialCtx, cancel := context.WithTimeout(w.ctx, vmDialLimit)
	defer cancel()
	g, err := hv.Dial(dialCtx, net.JoinHostPort("127.0.0.1", strconv.Itoa(r.SSHPort)), files.key, files.knownHost, files.console)
	if err != nil {
		return nil, w.stop(fmt.Errorf("reaching the VM of cluster %q: %w", name, err))
	}
	if err := w.stop(pushRooket(w.ctx, g, out)); err != nil {
		g.Close()
		return nil, err
	}
	return g, nil
}
