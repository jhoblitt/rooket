package cmd

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/spf13/cobra"

	"github.com/jhoblitt/rooket/internal/cluster"
	"github.com/jhoblitt/rooket/internal/vm"
)

// fakeHypervisor is a hypervisor that keeps its domains in memory instead of
// in libvirt, for any test that drives a VM cluster. It is safe for
// concurrent use.
//
// It logs every call in order, as the call's name and, for the calls that
// take one, the cluster: "preflight", "prepared", "overlay", "disk", "dial",
// and "state c1", "marked c1", "define c1", "start c1", "shutdown c1",
// "destroy c1", "undefine c1". It keeps what each call was given. The
// memory readings, "available" and "resident c1", are kept apart from that
// log, so that the log of a VM's life reads the same whether or not its start
// was checked for memory.
//
// Its domains change state as libvirt's do: Define makes an absent domain shut
// off and marks it as rooket's, Start runs it, Destroy turns it off, Undefine
// removes it, and Shutdown turns it off once stopPolls more State calls have
// answered running. CreateOverlay and CreateDisk create an empty file at their
// path and, like qemu-img under rooket, refuse to replace one.
type fakeHypervisor struct {
	// dialing, when set, is called by a Dial that then waits for its context.
	dialing func()
	// stopPolls is how many State calls after Shutdown still answer running;
	// a negative count is a guest that never stops.
	stopPolls int
	// preparedPath is what Prepared returns.
	preparedPath string
	// fail makes the call of that name, as logged, return the error. A key
	// that is a whole entry, such as "state c2", fails only that cluster's
	// call, and is looked up first. Memory readings fail the same way.
	fail map[string]error
	// availableMiB is what AvailableMiB answers; newFakeHypervisor's host
	// has memory to spare. residentMiB is what ResidentMiB answers for each
	// cluster, 0 for one it does not name.
	availableMiB int
	residentMiB  map[string]int
	// guest is what Dial returns. Dial fails when it is unset, since every
	// test that reaches a guest must say what that guest answers.
	guest guestConn
	// hook, when set, is called with each call's log entry before the call
	// acts. It runs without the fake's lock held.
	hook func(call string)
	// imageIDs is what ImageID returns for a path, "image 1" for one not in
	// it.
	imageIDs map[string]string

	mu       sync.Mutex
	domains  map[string]*fakeDomain
	calls    []string
	prepared []int // the SSH port each Prepared call was lent
	overlays []fakeOverlay
	disks    []fakeDisk
	defined  []vm.Domain
	dials    []fakeDial
	readings []string
}

// fakeDomain is one domain a fakeHypervisor holds.
type fakeDomain struct {
	state    vm.State
	marked   bool
	saved    bool // libvirt has saved its memory
	stopping bool // Shutdown was called and the guest has not yet stopped
	stopIn   int  // State calls left before a stopping domain reads as shut off
}

type fakeOverlay struct{ backing, path string }

type fakeDisk struct {
	path   string
	sizeGB int
}

type fakeDial struct {
	addr, keyPath, knownHostPath, consolePath string
	// limit is how long the dial's context had left when Dial was called,
	// or 0 when it had no deadline.
	limit time.Duration
}

// newFakeHypervisor returns a fakeHypervisor with no domains whose guests
// stop at the first State call after Shutdown.
func newFakeHypervisor() *fakeHypervisor {
	return &fakeHypervisor{
		preparedPath: "/home/u/.cache/rooket/vm/prepared-50bdc5e70f6a-0123456789ab.qcow2",
		availableMiB: 1 << 20,
		domains:      map[string]*fakeDomain{},
	}
}

// setDomain gives the fake a domain for cluster in state, carrying rooket's
// marker or not.
func (f *fakeHypervisor) setDomain(cluster string, state vm.State, marked bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.domains[cluster] = &fakeDomain{state: state, marked: marked}
}

// domainState returns the state of cluster's domain without logging a call.
func (f *fakeHypervisor) domainState(cluster string) vm.State {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.domain(cluster).state
}

// log returns the calls made so far, in order.
func (f *fakeHypervisor) log() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.calls)
}

// memoryReadings returns the memory readings made so far, in order.
func (f *fakeHypervisor) memoryReadings() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.readings)
}

// called logs entry and returns the error the test asked that call to fail
// with.
func (f *fakeHypervisor) called(entry string) error {
	if f.hook != nil {
		f.hook(entry)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, entry)
	return f.failure(entry)
}

// read records a memory reading and returns the error the test asked it to
// fail with.
func (f *fakeHypervisor) read(entry string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.readings = append(f.readings, entry)
	return f.failure(entry)
}

// failure returns the error the test asked entry to fail with. The caller
// holds f.mu.
func (f *fakeHypervisor) failure(entry string) error {
	if err, ok := f.fail[entry]; ok {
		return err
	}
	name, _, _ := strings.Cut(entry, " ")
	return f.fail[name]
}

// domain returns cluster's domain, absent when the fake has none. The caller
// holds f.mu.
func (f *fakeHypervisor) domain(cluster string) *fakeDomain {
	d, ok := f.domains[cluster]
	if !ok {
		d = &fakeDomain{state: vm.Absent}
		f.domains[cluster] = d
	}
	return d
}

func (f *fakeHypervisor) Preflight() error { return f.called("preflight") }

func (f *fakeHypervisor) Prepared(_ context.Context, _ io.Writer, sshPort int) (string, error) {
	if err := f.called("prepared"); err != nil {
		return "", err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.prepared = append(f.prepared, sshPort)
	return f.preparedPath, nil
}

func (f *fakeHypervisor) ImageID(path string) (string, error) {
	if err := f.failure("imageid"); err != nil {
		return "", err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if id, ok := f.imageIDs[path]; ok {
		return id, nil
	}
	return "image 1", nil
}

func (f *fakeHypervisor) CreateOverlay(_ io.Writer, backing, path string) error {
	if err := f.called("overlay"); err != nil {
		return err
	}
	f.mu.Lock()
	f.overlays = append(f.overlays, fakeOverlay{backing: backing, path: path})
	f.mu.Unlock()
	return createEmpty(path)
}

func (f *fakeHypervisor) CreateDisk(_ io.Writer, path string, sizeGB int) error {
	if err := f.called("disk"); err != nil {
		return err
	}
	f.mu.Lock()
	f.disks = append(f.disks, fakeDisk{path: path, sizeGB: sizeGB})
	f.mu.Unlock()
	return createEmpty(path)
}

// createEmpty creates an empty file at path, refusing to replace one.
func createEmpty(path string) error {
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	return file.Close()
}

func (f *fakeHypervisor) Define(_ io.Writer, d vm.Domain) error {
	if err := f.called("define " + d.Cluster); err != nil {
		return err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.defined = append(f.defined, d)
	dom := f.domain(d.Cluster)
	if dom.state == vm.Absent {
		dom.state = vm.ShutOff
	}
	dom.marked = true
	return nil
}

func (f *fakeHypervisor) Start(_ io.Writer, cluster string) error {
	if err := f.called("start " + cluster); err != nil {
		return err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.domain(cluster).state = vm.Running
	return nil
}

func (f *fakeHypervisor) Shutdown(_ io.Writer, cluster string) error {
	if err := f.called("shutdown " + cluster); err != nil {
		return err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	d := f.domain(cluster)
	d.stopping, d.stopIn = true, f.stopPolls
	return nil
}

func (f *fakeHypervisor) Destroy(_ io.Writer, cluster string) error {
	if err := f.called("destroy " + cluster); err != nil {
		return err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if d := f.domain(cluster); d.state != vm.Absent {
		d.state, d.stopping = vm.ShutOff, false
	}
	return nil
}

func (f *fakeHypervisor) Undefine(_ io.Writer, cluster string) error {
	if err := f.called("undefine " + cluster); err != nil {
		return err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.domains, cluster)
	return nil
}

func (f *fakeHypervisor) State(_ io.Writer, cluster string) (vm.State, error) {
	if err := f.called("state " + cluster); err != nil {
		return "", err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	d := f.domain(cluster)
	if d.stopping {
		switch {
		case d.stopIn == 0:
			d.state, d.stopping = vm.ShutOff, false
		case d.stopIn > 0:
			d.stopIn--
		}
	}
	return d.state, nil
}

// MemorySaved logs a call only for a domain that is saved: it is asked about
// every one that is shut off.
func (f *fakeHypervisor) MemorySaved(_ io.Writer, cluster string) (bool, error) {
	f.mu.Lock()
	saved := f.domain(cluster).saved
	f.mu.Unlock()
	if !saved {
		return false, nil
	}
	return true, f.called("saved " + cluster)
}

func (f *fakeHypervisor) Marked(_ io.Writer, cluster string) (bool, error) {
	if err := f.called("marked " + cluster); err != nil {
		return false, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	d := f.domain(cluster)
	return d.state != vm.Absent && d.marked, nil
}

func (f *fakeHypervisor) AvailableMiB() (int, error) {
	if err := f.read("available"); err != nil {
		return 0, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.availableMiB, nil
}

func (f *fakeHypervisor) ResidentMiB(_ io.Writer, cluster string) (int, error) {
	if err := f.read("resident " + cluster); err != nil {
		return 0, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.residentMiB[cluster], nil
}

func (f *fakeHypervisor) Dial(ctx context.Context, addr, keyPath, knownHostPath, consolePath string) (guestConn, error) {
	if err := f.called("dial"); err != nil {
		return nil, err
	}
	if f.dialing != nil {
		f.dialing()
		<-ctx.Done()
		return nil, ctx.Err()
	}
	var limit time.Duration
	if dl, ok := ctx.Deadline(); ok {
		limit = time.Until(dl)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.dials = append(f.dials, fakeDial{addr: addr, keyPath: keyPath, knownHostPath: knownHostPath, consolePath: consolePath, limit: limit})
	if f.guest == nil {
		return nil, errors.New("fakeHypervisor.Dial: the test set no guest (fakeHypervisor.guest) to connect to")
	}
	return f.guest, nil
}

// useFakeHypervisor makes f the hypervisor for the rest of the test, takes
// the running rooket for a statically linked one, shortens the wait for a VM
// to stop to a few milliseconds, has the host's image cache start without
// touching a container engine, and has a guest command's VM watched only
// once an hour.
func useFakeHypervisor(t *testing.T, f *fakeHypervisor) {
	t.Helper()
	keep(t, &hv)
	keep(t, &isStaticBinary)
	keep(t, &vmStopLimit)
	keep(t, &vmPollInterval)
	keep(t, &vmSetupCache)
	keep(t, &vmWatchInterval)
	keep(t, &vmAPIAnswers)
	hv = f
	vmAPIAnswers = func(int) bool { return true }
	isStaticBinary = func(string) (bool, error) { return true, nil }
	vmStopLimit = 50 * time.Millisecond
	vmPollInterval = time.Millisecond
	vmSetupCache = func(io.Writer) error { return nil }
	// Only a test of the watch hears from it, so the others' logs of calls
	// hold no state reads at times of the scheduler's choosing.
	vmWatchInterval = time.Hour
}

// thisRooketSum is the SHA-256 of the running test binary, the build
// pushRooket copies.
var thisRooketSum = sync.OnceValues(func() (string, error) {
	exe, err := os.Executable()
	if err != nil {
		return "", err
	}
	data, err := os.ReadFile(exe)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:]), nil
})

// healthyGuest is a fakeGuest for a VM fit to run a cluster: its network
// guard is loaded, its data disk mounted and its rooket this build, so
// pushRooket copies nothing. Every other command succeeds silently.
func healthyGuest(t *testing.T) *fakeGuest {
	t.Helper()
	sum, err := thisRooketSum()
	if err != nil {
		t.Fatal(err)
	}
	return &fakeGuest{answer: func(cmd string) fakeGuestReply {
		switch {
		case cmd == "nft list table inet rooket":
			return fakeGuestReply{stdout: "table inet rooket {\n}\n"}
		case isGuestSum(cmd):
			return fakeGuestReply{stdout: sum + "  /usr/local/bin/rooket\n"}
		}
		return fakeGuestReply{}
	}}
}

// testVMFiles are the paths of a cluster's VM files under the test's HOME.
type testVMFiles struct{ dir, root, data, key, knownHost, console string }

func vmFilesOf(t *testing.T, name string) testVMFiles {
	t.Helper()
	state, err := stateDirPath(name)
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(state, "vm")
	return testVMFiles{
		dir:       dir,
		root:      filepath.Join(dir, "root.qcow2"),
		data:      filepath.Join(dir, "data.qcow2"),
		key:       filepath.Join(dir, "id_ed25519"),
		knownHost: filepath.Join(dir, "known_host"),
		console:   filepath.Join(dir, "console.log"),
	}
}

// newVMCluster records cluster name as a VM cluster under a fresh HOME, with
// every port free and f as the hypervisor, as up has before it calls
// vmEnsureRunning.
func newVMCluster(t *testing.T, f *fakeHypervisor, name string) {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	allPortsBindable(t)
	useFakeHypervisor(t, f)
	if err := writeMode(name, modeVM); err != nil {
		t.Fatal(err)
	}
}

// existingVM gives cluster name what a VM that was created leaves on disk:
// its record, its two disks, holding diskContent, and its login key.
func existingVM(t *testing.T, name string, r vmRecord) testVMFiles {
	t.Helper()
	files := vmFilesOf(t, name)
	if err := writeVMRecord(name, r); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(files.dir, 0o700); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{files.root, files.data} {
		if err := os.WriteFile(p, []byte(diskContent), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := vm.NewKey(files.key); err != nil {
		t.Fatal(err)
	}
	if _, ok := readShape(name); !ok {
		if err := writeShape(name, clusterShape{Workers: 3, DiskCount: 1, IQNDate: "2003-01", IPFamily: cluster.IPv4}); err != nil {
			t.Fatal(err)
		}
	}
	return files
}

// diskContent stands for what a VM's disk holds: a disk that still holds it
// was kept.
const diskContent = "the cluster's data"

// recordedVM is the vm.json of a VM created with the default size, its SSH
// and API ports 2205 and 26405, that the host has logged in to: it carries no
// neverLoggedIn mark.
var recordedVM = vmRecord{
	MemoryMiB: 16384, VCPUs: 8, DataDiskGB: 100, SSHPort: 2205, APIPort: 26405,
	Image: "/home/u/.cache/rooket/vm/prepared-old.qcow2",
}

// noPortBindable makes every host port read as taken for the rest of the
// test.
func noPortBindable(t *testing.T) {
	t.Helper()
	keep(t, &portProbe)
	portProbe = func(int) bool { return false }
}

// requireCalls fails the test unless the fake's log is exactly want.
func requireCalls(t *testing.T, f *fakeHypervisor, want ...string) {
	t.Helper()
	if got := f.log(); !slices.Equal(got, want) {
		t.Errorf("hypervisor calls = %q, want %q", got, want)
	}
}

// requireNoCalls fails the test if the fake's log holds a call named in
// forbidden.
func requireNoCalls(t *testing.T, f *fakeHypervisor, forbidden ...string) {
	t.Helper()
	for _, c := range f.log() {
		name, _, _ := strings.Cut(c, " ")
		if slices.Contains(forbidden, name) {
			t.Errorf("hypervisor calls %q include %q, want none of %q", f.log(), c, forbidden)
		}
	}
}

func readVMRecordOK(t *testing.T, name string) vmRecord {
	t.Helper()
	r, ok := readVMRecord(name)
	if !ok {
		t.Fatalf("no vm.json for cluster %s", name)
	}
	return r
}

func TestVMEnsureRunningFirstTime(t *testing.T) {
	f := newFakeHypervisor()
	newVMCluster(t, f, "c1")
	healthy := healthyGuest(t)
	g := &fakeGuest{answer: func(cmd string) fakeGuestReply {
		if isGuestSum(cmd) {
			return fakeGuestReply{stderr: "sha256sum: /usr/local/bin/rooket: No such file or directory", err: &vm.ExitError{Code: 1}}
		}
		return healthy.answer(cmd)
	}}
	f.guest = g
	// prune finds a domain only through the record, so the domain must be
	// recorded before anything a dying run could leave is made.
	var recordedFirst bool
	f.hook = func(call string) {
		if call == "prepared" {
			names, _ := recordedDomains()
			recordedFirst = slices.Contains(names, "c1")
		}
	}

	var out bytes.Buffer
	conn, err := vmEnsureRunning(t.Context(), &out, "c1", vmSize{}, 5007)
	if err != nil {
		t.Fatalf("vmEnsureRunning: %v\n%s", err, out.String())
	}
	if conn != g {
		t.Errorf("vmEnsureRunning returned %v, want the connection Dial made", conn)
	}

	requireCalls(t, f, "preflight", "state c1", "prepared", "overlay", "disk", "define c1", "start c1", "dial")
	if !recordedFirst {
		t.Error("the domain was not in the record of rooket's VMs when the prepared image was asked for")
	}
	if !slices.Equal(f.prepared, []int{2201}) {
		t.Errorf("Prepared was lent SSH ports %v, want the cluster's own [2201]", f.prepared)
	}

	files := vmFilesOf(t, "c1")
	if want := []fakeOverlay{{backing: f.preparedPath, path: files.root}}; !slices.Equal(f.overlays, want) {
		t.Errorf("overlays = %+v, want %+v", f.overlays, want)
	}
	if want := []fakeDisk{{path: files.data, sizeGB: 100}}; !slices.Equal(f.disks, want) {
		t.Errorf("data disks = %+v, want %+v", f.disks, want)
	}
	key, err := vm.AuthorizedKey(files.key)
	if err != nil {
		t.Fatalf("the login key: %v", err)
	}
	for _, p := range []struct {
		path string
		mode fs.FileMode
	}{{files.dir, fs.ModeDir | 0o700}, {files.key, 0o600}} {
		info, err := os.Stat(p.path)
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode() != p.mode {
			t.Errorf("%s has mode %v, want %v", p.path, info.Mode(), p.mode)
		}
	}

	wantDomain := vm.Domain{
		Cluster: "c1", MemoryMiB: 16384, VCPUs: 8,
		RootDisk: files.root, DataDisk: files.data, ConsoleLog: files.console,
		AuthorizedKey: key,
		Ports:         vm.Ports{SSH: 2201, API: 26401, Registry: 5007},
	}
	if !slices.Equal(f.defined, []vm.Domain{wantDomain}) {
		t.Errorf("defined %+v, want %+v", f.defined, wantDomain)
	}

	wantRecord := vmRecord{MemoryMiB: 16384, VCPUs: 8, DataDiskGB: 100, SSHPort: 2201, APIPort: 26401, Image: f.preparedPath, ImageID: "image 1"}
	if got := readVMRecordOK(t, "c1"); got != wantRecord {
		t.Errorf("vm.json = %+v, want %+v", got, wantRecord)
	}
	if names, _ := recordedDomains(); !slices.Equal(names, []string{"c1"}) {
		t.Errorf("the record of rooket's VMs holds %q, want [c1]", names)
	}

	if len(f.dials) != 1 {
		t.Fatalf("dialled %d times, want 1", len(f.dials))
	}
	d := f.dials[0]
	if d.addr != "127.0.0.1:2201" || d.keyPath != files.key || d.knownHostPath != files.knownHost || d.consolePath != files.console {
		t.Errorf("dialled %+v, want 127.0.0.1:2201 with %s, %s and %s", d, files.key, files.knownHost, files.console)
	}
	if d.limit <= 0 || d.limit > 120*time.Second {
		t.Errorf("the dial was given %v, want a limit of at most 120s", d.limit)
	}

	if all := g.commands(); len(withoutClock(slices.Clone(all))) != len(all)-1 {
		t.Errorf("guest ran %q, want its clock checked once", all)
	}
	cmds := withoutClock(g.commands())
	if len(cmds) != 3 || cmds[0] != "nft list table inet rooket" || cmds[1] != "mountpoint -q /var/lib/containers" || !isGuestSum(cmds[2]) {
		t.Errorf("guest ran %q, want the guard and data disk checks, then the rooket checksum", cmds)
	}
	if puts := g.files(); len(puts) != 1 || puts[0].path != "/usr/local/bin/rooket" {
		t.Errorf("put %d files into the guest, want this rooket", len(puts))
	}
	if n := g.closeCalls(); n != 0 {
		t.Errorf("closed the returned connection %d times, want never", n)
	}
}

// A running VM's ports are held by its own network process, so a port check
// would call them taken and record ports the VM does not forward.
func TestVMEnsureRunningAlreadyRunning(t *testing.T) {
	f := newFakeHypervisor()
	newVMCluster(t, f, "c1")
	existingVM(t, "c1", recordedVM)
	f.setDomain("c1", vm.Running, true)
	g := healthyGuest(t)
	f.guest = g
	noPortBindable(t)

	conn, err := vmEnsureRunning(t.Context(), io.Discard, "c1", vmSize{}, 5007)
	if err != nil {
		t.Fatalf("vmEnsureRunning: %v", err)
	}
	if conn != g {
		t.Errorf("vmEnsureRunning returned %v, want the connection Dial made", conn)
	}
	requireCalls(t, f, "preflight", "state c1", "marked c1", "dial")
	if got := readVMRecordOK(t, "c1"); got != recordedVM {
		t.Errorf("vm.json = %+v, want it unchanged at %+v", got, recordedVM)
	}
	if len(f.dials) != 1 || f.dials[0].addr != "127.0.0.1:2205" {
		t.Errorf("dialled %+v, want the recorded 127.0.0.1:2205", f.dials)
	}
	if cmds := withoutClock(g.commands()); len(cmds) != 3 || !isGuestSum(cmds[2]) {
		t.Errorf("guest ran %q, want the two checks, then the rooket checksum", cmds)
	}
}

// The guest pulls through the host's image cache, which nothing else starts
// for a VM cluster. A cache that cannot start costs the guest's pulls going
// upstream, never the VM.
func TestVMEnsureRunningStartsCache(t *testing.T) {
	tests := []struct {
		name     string
		cacheErr error
	}{
		{name: "cache starts"},
		{name: "cache fails", cacheErr: errors.New("podman: image not known")},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newFakeHypervisor()
			newVMCluster(t, f, "c1")
			existingVM(t, "c1", recordedVM)
			f.setDomain("c1", vm.Running, true)
			g := healthyGuest(t)
			f.guest = g
			var started int
			vmSetupCache = func(io.Writer) error {
				started++
				return tt.cacheErr
			}

			var out bytes.Buffer
			conn, err := vmEnsureRunning(t.Context(), &out, "c1", vmSize{}, 5007)
			if err != nil {
				t.Fatalf("vmEnsureRunning: %v\n%s", err, out.String())
			}
			if conn != g {
				t.Errorf("vmEnsureRunning returned %v, want the connection Dial made", conn)
			}
			if started != 1 {
				t.Errorf("started the image cache %d times, want once", started)
			}
			warned := strings.Contains(out.String(), "warning: image cache unavailable")
			if tt.cacheErr == nil && warned {
				t.Errorf("warned of an unavailable cache that started:\n%s", out.String())
			}
			if tt.cacheErr != nil && (!warned || !strings.Contains(out.String(), tt.cacheErr.Error())) {
				t.Errorf("output does not warn that the cache is unavailable, with its cause:\n%s", out.String())
			}
		})
	}
}

// A record with no ports for a running VM leaves nothing to dial; guessing
// would reach another cluster's guest or nothing.
func TestVMEnsureRunningRunningWithoutPorts(t *testing.T) {
	f := newFakeHypervisor()
	newVMCluster(t, f, "c1")
	f.setDomain("c1", vm.Running, true)

	if _, err := vmEnsureRunning(t.Context(), io.Discard, "c1", vmSize{}, 5007); err == nil {
		t.Fatal("vmEnsureRunning for a running VM with no recorded ports = nil, want an error")
	}
	requireNoCalls(t, f, "dial", "define", "start")
}

// A stopped VM is defined again before it starts, from its record and the
// ports it has now, so a port that had to change cannot leave a stale
// forward. Its disks and key are kept.
func TestVMEnsureRunningStopped(t *testing.T) {
	tests := []struct {
		name    string
		taken   int // a host port held by something else
		wantSSH int
		wantAPI int
	}{
		{name: "recorded ports free", wantSSH: 2205, wantAPI: 26405},
		{name: "recorded SSH port taken", taken: 2205, wantSSH: 2201, wantAPI: 26405},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newFakeHypervisor()
			newVMCluster(t, f, "c1")
			files := existingVM(t, "c1", recordedVM)
			f.setDomain("c1", vm.ShutOff, true)
			f.guest = healthyGuest(t)
			keep(t, &portProbe)
			portProbe = func(p int) bool { return p != tt.taken }
			key, err := vm.AuthorizedKey(files.key)
			if err != nil {
				t.Fatal(err)
			}

			if _, err := vmEnsureRunning(t.Context(), io.Discard, "c1", vmSize{}, 5007); err != nil {
				t.Fatalf("vmEnsureRunning: %v", err)
			}
			requireCalls(t, f, "preflight", "state c1", "marked c1", "define c1", "start c1", "dial")
			want := vm.Domain{
				Cluster: "c1", MemoryMiB: 16384, VCPUs: 8,
				RootDisk: files.root, DataDisk: files.data, ConsoleLog: files.console,
				AuthorizedKey: key,
				Ports:         vm.Ports{SSH: tt.wantSSH, API: tt.wantAPI, Registry: 5007},
			}
			if !slices.Equal(f.defined, []vm.Domain{want}) {
				t.Errorf("defined %+v, want %+v", f.defined, want)
			}
			if r := readVMRecordOK(t, "c1"); r.SSHPort != tt.wantSSH || r.APIPort != tt.wantAPI {
				t.Errorf("vm.json records ports %d, %d; want %d, %d", r.SSHPort, r.APIPort, tt.wantSSH, tt.wantAPI)
			}
			if wantAddr := fmt.Sprintf("127.0.0.1:%d", tt.wantSSH); len(f.dials) != 1 || f.dials[0].addr != wantAddr {
				t.Errorf("dialled %+v, want %s", f.dials, wantAddr)
			}
			requireKept(t, files)
		})
	}
}

// requireKept fails the test unless both of the VM's disks still hold
// diskContent.
func requireKept(t *testing.T, files testVMFiles) {
	t.Helper()
	for _, p := range []string{files.root, files.data} {
		if got, err := os.ReadFile(p); err != nil || string(got) != diskContent {
			t.Errorf("%s holds %q (%v), want it kept with %q", p, got, err, diskContent)
		}
	}
}

// A creation that died partway is finished by the next run, and a domain
// undefined by hand comes back with its disks and key: only what is missing
// is made.
func TestVMEnsureRunningCreatesOnlyWhatIsMissing(t *testing.T) {
	tests := []struct {
		name        string
		missing     []string // of "data", "key"
		record      func(*vmRecord)
		wantCalls   []string
		wantNewDisk bool
	}{
		{
			name:        "the run died after the root disk",
			missing:     []string{"data", "key"},
			record:      func(r *vmRecord) { r.NeverLoggedIn = true },
			wantCalls:   []string{"preflight", "state c1", "disk", "define c1", "start c1", "dial"},
			wantNewDisk: true,
		},
		{
			name:      "the domain was undefined by hand",
			wantCalls: []string{"preflight", "state c1", "define c1", "start c1", "dial"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newFakeHypervisor()
			newVMCluster(t, f, "c1")
			record := recordedVM
			if tt.record != nil {
				tt.record(&record)
			}
			files := existingVM(t, "c1", record)
			oldKey, err := os.ReadFile(files.key)
			if err != nil {
				t.Fatal(err)
			}
			for _, m := range tt.missing {
				if err := os.Remove(map[string]string{"data": files.data, "key": files.key}[m]); err != nil {
					t.Fatal(err)
				}
			}
			f.guest = healthyGuest(t)

			if _, err := vmEnsureRunning(t.Context(), io.Discard, "c1", vmSize{}, 5007); err != nil {
				t.Fatalf("vmEnsureRunning: %v", err)
			}
			requireCalls(t, f, tt.wantCalls...)
			if root, err := os.ReadFile(files.root); err != nil || string(root) != diskContent {
				t.Errorf("the root disk holds %q (%v), want it kept", root, err)
			}
			data, err := os.ReadFile(files.data)
			if err != nil {
				t.Fatal(err)
			}
			if kept := string(data) == diskContent; kept == tt.wantNewDisk {
				t.Errorf("data disk kept = %v, want %v", kept, !tt.wantNewDisk)
			}
			key, err := os.ReadFile(files.key)
			if err != nil {
				t.Fatal(err)
			}
			if keptKey := bytes.Equal(key, oldKey); keptKey == slices.Contains(tt.missing, "key") {
				t.Errorf("login key kept = %v, want %v", keptKey, !keptKey)
			}
			if r := readVMRecordOK(t, "c1"); r.Image != recordedVM.Image {
				t.Errorf("vm.json names image %q, want the kept root disk's %q", r.Image, recordedVM.Image)
			}
		})
	}
}

// A VM that is shut off gets back what is missing of its files, as one whose
// domain is gone does.
func TestVMEnsureRunningRemakesTheFilesOfAShutOffVM(t *testing.T) {
	f := newFakeHypervisor()
	newVMCluster(t, f, "c1")
	files := existingVM(t, "c1", recordedVM)
	if err := os.RemoveAll(files.dir); err != nil {
		t.Fatal(err)
	}
	f.setDomain("c1", vm.ShutOff, true)
	f.guest = healthyGuest(t)

	if _, err := vmEnsureRunning(t.Context(), io.Discard, "c1", vmSize{}, 5007); err != nil {
		t.Fatalf("vmEnsureRunning: %v", err)
	}
	requireCalls(t, f, "preflight", "state c1", "marked c1", "prepared", "overlay", "disk", "define c1", "start c1", "dial")
	key, err := vm.AuthorizedKey(files.key)
	if err != nil || len(f.defined) != 1 || f.defined[0].AuthorizedKey != key {
		t.Errorf("defined %+v, want one VM with the new login key %q (%v)", f.defined, key, err)
	}
}

// A VM whose memory libvirt saved is resumed as it was, not defined or booted
// anew. One whose cluster was taken down meanwhile is then shut down first, as
// any running one is.
func TestVMEnsureRunningResumesASavedVM(t *testing.T) {
	for _, tt := range []struct {
		name  string
		down  bool
		calls []string
	}{
		{"a cluster that is up", false, []string{"preflight", "state c1", "marked c1", "saved c1", "start c1", "dial"}},
		{"a cluster taken down", true, []string{"preflight", "state c1", "marked c1", "saved c1", "start c1",
			"shutdown c1", "state c1", "define c1", "start c1", "dial"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f := newFakeHypervisor()
			newVMCluster(t, f, "c1")
			record := recordedVM
			record.Down = tt.down
			files := existingVM(t, "c1", record)
			f.setDomain("c1", vm.ShutOff, true)
			f.domains["c1"].saved = true
			f.guest = healthyGuest(t)

			if _, err := vmEnsureRunning(t.Context(), io.Discard, "c1", vmSize{}, 5007); err != nil {
				t.Fatalf("vmEnsureRunning: %v", err)
			}
			requireCalls(t, f, tt.calls...)
			requireKept(t, files)
		})
	}

	f := newFakeHypervisor()
	newVMCluster(t, f, "c1")
	existingVM(t, "c1", recordedVM)
	f.setDomain("c1", vm.ShutOff, true)
	f.domains["c1"].saved = true
	f.fail = map[string]error{"start": errors.New("exit status 1")}
	_, err := vmEnsureRunning(t.Context(), io.Discard, "c1", vmSize{}, 5007)
	if err == nil || !strings.Contains(err.Error(), "managedsave-remove rooket-c1") {
		t.Errorf("a VM that cannot be resumed = %v, want an error naming the way out", err)
	}
}

// withoutClock returns the commands a guest ran but for the one that sets its
// clock, which names the time.
func withoutClock(cmds []string) []string {
	return slices.DeleteFunc(cmds, func(c string) bool { return strings.Contains(c, "date -s @") })
}

// Runs the command as the guest does, with a clock that is behind, right, and
// ahead.
func TestGuestSetClock(t *testing.T) {
	now := time.Unix(1797998277, 0)
	for _, tt := range []struct {
		name  string
		guest int64
		want  string
	}{
		{"behind", now.Unix() - 153, "-s @1797998277\n"},
		{"ahead", now.Unix() + 3, "-s @1797998277\n"},
		{"right", now.Unix() + 2, ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			set := filepath.Join(dir, "set")
			stub := fmt.Sprintf("#!/bin/sh\nif [ \"$1\" = +%%s ]; then echo %d; else echo \"$*\" >%q; fi\n", tt.guest, set)
			if err := os.WriteFile(filepath.Join(dir, "date"), []byte(stub), 0o755); err != nil {
				t.Fatal(err)
			}
			cmd := exec.Command("sh", "-c", guestSetClock(now))
			cmd.Env = append(os.Environ(), "PATH="+dir+string(os.PathListSeparator)+os.Getenv("PATH"))
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("%v: %s", err, out)
			}
			got, err := os.ReadFile(set)
			if err != nil && !errors.Is(err, fs.ErrNotExist) {
				t.Fatal(err)
			}
			if string(got) != tt.want {
				t.Errorf("date was run with %q, want %q", got, tt.want)
			}
		})
	}
}

// The guest of a VM that has been logged in to accepts only the key it was
// first given. One that runs is left as it is, and one that does not gets a
// new root disk, which takes a new key, keeping the data disk and so its
// cluster.
func TestVMEnsureRunningOfAVMWhoseKeyIsLost(t *testing.T) {
	for _, state := range []vm.State{vm.Absent, vm.ShutOff, vm.Running} {
		t.Run(string(state), func(t *testing.T) {
			f := newFakeHypervisor()
			newVMCluster(t, f, "c1")
			files := existingVM(t, "c1", recordedVM)
			if err := os.Remove(files.key); err != nil {
				t.Fatal(err)
			}
			if state != vm.Absent {
				f.setDomain("c1", state, true)
			}
			f.guest = healthyGuest(t)
			_, err := vmEnsureRunning(t.Context(), io.Discard, "c1", vmSize{}, 5007)
			if state == vm.Running {
				if err == nil || !strings.Contains(err.Error(), "virsh -c qemu:///session destroy rooket-c1") {
					t.Fatalf("vmEnsureRunning = %v, want an error naming the way out that keeps the cluster", err)
				}
				requireNoCalls(t, f, "define", "start", "dial")
				requireFileGone(t, files.key)
				requireKept(t, files)
				return
			}
			if err != nil {
				t.Fatalf("vmEnsureRunning: %v", err)
			}
			if len(f.overlays) != 1 || f.overlays[0].path != files.root {
				t.Errorf("made %+v, want the root disk anew", f.overlays)
			}
			if data, err := os.ReadFile(files.data); err != nil || string(data) != diskContent {
				t.Errorf("data disk = %q, %v; want it kept", data, err)
			}
			if _, err := os.Stat(files.key); err != nil {
				t.Errorf("the new login key: %v", err)
			}
		})
	}
}

// Without its record a VM's image and size are unknown, but its data disk says
// how large it is, and holds the cluster.
func TestVMEnsureRunningOfAVMWhoseRecordIsLost(t *testing.T) {
	f := newFakeHypervisor()
	newVMCluster(t, f, "c1")
	files := existingVM(t, "c1", recordedVM)
	if err := os.Remove(filepath.Join(filepath.Dir(files.dir), vmRecordFile)); err != nil {
		t.Fatal(err)
	}
	disk := append([]byte("QFI\xfb\x00\x00\x00\x03"), make([]byte, 96)...)
	binary.BigEndian.PutUint64(disk[24:], 40<<30)
	if err := os.WriteFile(files.data, disk, 0o600); err != nil {
		t.Fatal(err)
	}
	f.setDomain("c1", vm.ShutOff, true)
	f.guest = healthyGuest(t)

	var out bytes.Buffer
	if _, err := vmEnsureRunning(t.Context(), &out, "c1", vmSize{MemoryMiB: 4096}, 5007); err != nil {
		t.Fatalf("vmEnsureRunning: %v\n%s", err, out.String())
	}
	if want := "gets 4 GiB of memory and 8 vCPU"; !strings.Contains(out.String(), want) {
		t.Errorf("printed\n%s\nwant %q", out.String(), want)
	}
	r := readVMRecordOK(t, "c1")
	if r.DataDiskGB != 40 || r.MemoryMiB != 4096 || r.Image == "" || r.NeverLoggedIn {
		t.Errorf("vm.json = %+v, want the disk's 40 GiB, the 4 GiB asked for and an image", r)
	}
	if len(f.overlays) != 1 || f.overlays[0].path != files.root || len(f.disks) != 0 {
		t.Errorf("made overlays %+v and disks %+v, want only the root disk anew", f.overlays, f.disks)
	}
	if got, err := os.ReadFile(files.data); err != nil || !bytes.Equal(got, disk) {
		t.Errorf("the data disk changed (%v)", err)
	}
}

func TestVMEnsureRunningSaysTheDataDiskIsLost(t *testing.T) {
	for _, lost := range []bool{false, true} {
		t.Run(fmt.Sprint(lost), func(t *testing.T) {
			f := newFakeHypervisor()
			newVMCluster(t, f, "c1")
			f.guest = healthyGuest(t)
			if lost {
				files := existingVM(t, "c1", recordedVM)
				if err := os.Remove(files.data); err != nil {
					t.Fatal(err)
				}
				f.setDomain("c1", vm.ShutOff, true)
			}
			var out bytes.Buffer
			if _, err := vmEnsureRunning(t.Context(), &out, "c1", vmSize{}, 5007); err != nil {
				t.Fatalf("vmEnsureRunning: %v", err)
			}
			if said := strings.Contains(out.String(), "warning: the data disk"); said != lost {
				t.Errorf("warned of a lost data disk = %v, want %v; output:\n%s", said, lost, out.String())
			}
		})
	}
}

func TestWatchNamesAGuestThatWentSilent(t *testing.T) {
	f := newFakeHypervisor()
	newVMCluster(t, f, "c1")
	files := existingVM(t, "c1", recordedVM)
	f.setDomain("c1", vm.Running, true)
	writeFile(t, files.console, "Kernel panic - not syncing\n")

	err := watchVM(t.Context(), "c1").stop(fmt.Errorf("running a command: %w", vm.ErrSilent))
	for _, want := range []string{`cluster "c1" stopped answering`, "rooket down --name c1", "Kernel panic - not syncing"} {
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("error = %v, want it to say %q", err, want)
		}
	}
	if !errors.Is(err, vm.ErrSilent) {
		t.Errorf("error = %v, want the command's own kept", err)
	}
}

// A domain with rooket's name that rooket did not create is never defined
// over, started or stopped, and no ports are taken for it.
func TestVMEnsureRunningRefusesForeignDomain(t *testing.T) {
	for _, state := range []vm.State{vm.ShutOff, vm.Running} {
		t.Run(string(state), func(t *testing.T) {
			f := newFakeHypervisor()
			newVMCluster(t, f, "c1")
			files := existingVM(t, "c1", recordedVM)
			f.setDomain("c1", state, false)
			noPortBindable(t)

			_, err := vmEnsureRunning(t.Context(), io.Discard, "c1", vmSize{}, 5007)
			if err == nil || !strings.Contains(err.Error(), "was not created by rooket") {
				t.Fatalf("vmEnsureRunning over a foreign domain = %v, want an error saying it was not created by rooket", err)
			}
			requireNoCalls(t, f, "define", "start", "shutdown", "destroy", "undefine", "dial", "prepared", "overlay", "disk")
			if got := readVMRecordOK(t, "c1"); got != recordedVM {
				t.Errorf("vm.json = %+v, want it unchanged at %+v", got, recordedVM)
			}
			requireKept(t, files)
		})
	}
}

// A VM that is neither running nor shut off, such as one libvirt paused, is
// reported as it is rather than started.
func TestVMEnsureRunningRefusesVMNotShutOff(t *testing.T) {
	f := newFakeHypervisor()
	newVMCluster(t, f, "c1")
	existingVM(t, "c1", recordedVM)
	f.setDomain("c1", vm.Paused, true)
	noPortBindable(t)

	_, err := vmEnsureRunning(t.Context(), io.Discard, "c1", vmSize{}, 5007)
	if err == nil || !strings.Contains(err.Error(), "paused") {
		t.Fatalf("vmEnsureRunning for a paused VM = %v, want an error naming its state", err)
	}
	requireNoCalls(t, f, "define", "start", "dial")
	if got := readVMRecordOK(t, "c1"); got != recordedVM {
		t.Errorf("vm.json = %+v, want it unchanged at %+v", got, recordedVM)
	}
}

// An up that ends before the VM has a disk leaves only a record of the size it
// was asked for, which binds no later one.
func TestVMEnsureRunningTakesAnotherSizeBeforeTheVMIsMade(t *testing.T) {
	f := newFakeHypervisor()
	newVMCluster(t, f, "c1")
	f.guest = healthyGuest(t)
	f.fail = map[string]error{"prepared": context.Canceled}
	if _, err := vmEnsureRunning(t.Context(), io.Discard, "c1", vmSize{}, 5007); !errors.Is(err, context.Canceled) {
		t.Fatalf("vmEnsureRunning with the image build interrupted = %v, want %v", err, context.Canceled)
	}
	if r := readVMRecordOK(t, "c1"); r.MemoryMiB != vmDefaultMemoryMiB {
		t.Fatalf("vm.json = %+v, want the default size recorded", r)
	}

	f.fail = nil
	if _, err := vmEnsureRunning(t.Context(), io.Discard, "c1", vmSize{MemoryMiB: 8192}, 5007); err != nil {
		t.Fatalf("vmEnsureRunning with another size: %v", err)
	}
	if r := readVMRecordOK(t, "c1"); r.MemoryMiB != 8192 || r.VCPUs != vmDefaultVCPUs {
		t.Errorf("vm.json = %+v, want the 8192 MiB asked for and the vCPUs recorded before", r)
	}
	if len(f.defined) != 1 || f.defined[0].MemoryMiB != 8192 {
		t.Errorf("defined %+v, want one VM of 8192 MiB", f.defined)
	}
}

func TestVMEnsureRunningWarnsOfASmallNewVM(t *testing.T) {
	for _, tt := range []struct {
		name string
		size vmSize
		made bool
		want bool
	}{
		{name: "little memory", size: vmSize{MemoryMiB: 1024}, want: true},
		{name: "one vCPU", size: vmSize{VCPUs: 1}, want: true},
		{name: "the least", size: vmSize{MemoryMiB: vmLeastMemoryMiB, VCPUs: vmLeastVCPUs}},
		{name: "a small VM that exists", made: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f := newFakeHypervisor()
			newVMCluster(t, f, "c1")
			f.guest = healthyGuest(t)
			if tt.made {
				r := recordedVM
				r.MemoryMiB, r.VCPUs = 1024, 1
				existingVM(t, "c1", r)
				f.setDomain("c1", vm.ShutOff, true)
			}
			var out bytes.Buffer
			if _, err := vmEnsureRunning(t.Context(), &out, "c1", tt.size, 5007); err != nil {
				t.Fatalf("vmEnsureRunning: %v", err)
			}
			if warned := strings.Contains(out.String(), "is smaller than"); warned != tt.want {
				t.Errorf("warned of the size = %v, want %v; output:\n%s", warned, tt.want, out.String())
			}
		})
	}
}

// A root disk is corrupt on any image but the one it was made on, so one whose
// image is gone or was built again is made anew. The data disk, which holds
// the cluster, and the login key are kept, and memory libvirt saved of the old
// system is not resumed on the new one.
func TestVMEnsureRunningReplacesARootDiskWithoutItsImage(t *testing.T) {
	record := recordedVM
	record.ImageID = "image 1"
	unknown := recordedVM
	for _, tt := range []struct {
		name    string
		record  vmRecord
		id      string
		state   vm.State
		saved   bool
		down    bool
		replace bool
	}{
		{name: "the same image", record: record, id: "image 1", state: vm.ShutOff},
		{name: "a record that does not say which", record: unknown, id: "image 2", state: vm.ShutOff},
		{name: "a running VM", record: record, state: vm.Running},
		{name: "gone", record: record, state: vm.ShutOff, replace: true},
		{name: "gone, and never said which", record: unknown, state: vm.ShutOff, replace: true},
		{name: "built again", record: record, id: "image 2", state: vm.ShutOff, replace: true},
		{name: "built again, no domain", record: record, id: "image 2", state: vm.Absent, replace: true},
		{name: "built again, memory saved", record: record, id: "image 2", state: vm.ShutOff, saved: true, replace: true},
		{name: "built again, left running by an interrupted down", record: record, id: "image 2", state: vm.Running, down: true, replace: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f := newFakeHypervisor()
			newVMCluster(t, f, "c1")
			tt.record.Down = tt.down
			files := existingVM(t, "c1", tt.record)
			if tt.state != vm.Absent {
				f.setDomain("c1", tt.state, true)
				f.domains["c1"].saved = tt.saved
			}
			f.imageIDs = map[string]string{tt.record.Image: tt.id, f.preparedPath: "image 3"}
			f.guest = healthyGuest(t)

			if _, err := vmEnsureRunning(t.Context(), io.Discard, "c1", vmSize{}, 5007); err != nil {
				t.Fatalf("vmEnsureRunning: %v", err)
			}
			if data, err := os.ReadFile(files.data); err != nil || string(data) != diskContent {
				t.Errorf("data disk = %q, %v; want it kept", data, err)
			}
			if got := len(f.overlays) == 1; got != tt.replace {
				t.Fatalf("made a new root disk = %v, want %v; calls %q", got, tt.replace, f.log())
			}
			r := readVMRecordOK(t, "c1")
			if !tt.replace {
				if r.ImageID != tt.record.ImageID || r.Image != tt.record.Image {
					t.Errorf("vm.json = %+v, want the image unchanged", r)
				}
				return
			}
			if f.overlays[0] != (fakeOverlay{backing: f.preparedPath, path: files.root}) {
				t.Errorf("made %+v, want the root disk on the image of today", f.overlays[0])
			}
			if r.Image != f.preparedPath || r.ImageID != "image 3" || r.NeverLoggedIn {
				t.Errorf("vm.json = %+v, want the new image recorded and the VM not marked as holding nothing", r)
			}
			if f.domains["c1"].saved {
				t.Error("the memory saved of the old system is still there")
			}
			if len(f.defined) != 1 {
				t.Errorf("defined %d domains, want the VM defined anew", len(f.defined))
			}
		})
	}
}

func TestVMEnsureRunningRefusesSizeChange(t *testing.T) {
	const refusal = `the VM for cluster "c1" is 8 vCPU, 16 GiB memory, 100 GiB disk; its size cannot change: run 'rooket down --delete-disks --name c1' first`
	tests := []struct {
		name    string
		size    vmSize
		refused bool
	}{
		{name: "more vCPUs", size: vmSize{VCPUs: 4}, refused: true},
		{name: "less memory", size: vmSize{MemoryMiB: 8192}, refused: true},
		{name: "a bigger disk", size: vmSize{DataDiskGB: 200}, refused: true},
		{name: "the recorded size, asked for", size: vmSize{MemoryMiB: 16384, VCPUs: 8, DataDiskGB: 100}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newFakeHypervisor()
			newVMCluster(t, f, "c1")
			existingVM(t, "c1", recordedVM)
			f.setDomain("c1", vm.Running, true)
			f.guest = healthyGuest(t)

			_, err := vmEnsureRunning(t.Context(), io.Discard, "c1", tt.size, 5007)
			if !tt.refused {
				if err != nil {
					t.Fatalf("vmEnsureRunning: %v", err)
				}
				return
			}
			if err == nil || err.Error() != refusal {
				t.Fatalf("vmEnsureRunning = %v, want %q", err, refusal)
			}
			requireCalls(t, f, "preflight")
			if got := readVMRecordOK(t, "c1"); got != recordedVM {
				t.Errorf("vm.json = %+v, want it unchanged at %+v", got, recordedVM)
			}
		})
	}
}

// A command that died between writing vm.json and recording the mode would
// leave a state directory that reads as a kind cluster for ever.
func TestVMEnsureRunningNeedsVMMode(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	allPortsBindable(t)
	f := newFakeHypervisor()
	useFakeHypervisor(t, f)

	if _, err := vmEnsureRunning(t.Context(), io.Discard, "c1", vmSize{}, 5007); err == nil {
		t.Fatal("vmEnsureRunning for a cluster not recorded as a VM cluster = nil, want an error")
	}
	requireCalls(t, f)
	dir, err := stateDirPath("c1")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(dir); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("state directory %s: %v, want it never created", dir, err)
	}
}

// The refusal names no command: up, block setup and cluster create all reach
// it. It judges the binary this process runs, which the path it was started
// by may no longer name.
func TestVMEnsureRunningRefusesDynamicRooket(t *testing.T) {
	f := newFakeHypervisor()
	newVMCluster(t, f, "c1")
	var judged []string
	isStaticBinary = func(path string) (bool, error) {
		judged = append(judged, path)
		return false, nil
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}

	_, err = vmEnsureRunning(t.Context(), io.Discard, "c1", vmSize{}, 5007)
	want := fmt.Sprintf("a cluster that runs in a VM needs a statically linked rooket, because the same binary runs inside the VM, "+
		"and %s is not: build it with CGO_ENABLED=0, or use a released binary", exe)
	if err == nil || err.Error() != want {
		t.Fatalf("vmEnsureRunning = %v, want %q", err, want)
	}
	if !slices.Equal(judged, []string{"/proc/self/exe"}) {
		t.Errorf("judged %q, want the running binary, /proc/self/exe", judged)
	}
	requireCalls(t, f, "preflight")
	if _, ok := readVMRecord("c1"); ok {
		t.Error("vm.json was written, want nothing recorded before the refusal")
	}
}

// A guest without its network guard could reach the host's networks, and one
// without its data disk would fill its root disk; neither is used.
func TestVMEnsureRunningChecksGuest(t *testing.T) {
	tests := []struct {
		name   string
		failed string // the command the guest fails
		stderr string
		want   []string // what the error must say
	}{
		{
			name:   "no network guard",
			failed: "nft list table inet rooket",
			stderr: "Error: No such file or directory\nlist table inet rooket",
			want:   []string{`"c1"`, "network guard", "Error: No such file or directory"},
		},
		{
			name:   "no data disk",
			failed: "mountpoint -q /var/lib/containers",
			want:   []string{`"c1"`, "data disk", "/var/lib/containers", "exit status 32"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newFakeHypervisor()
			newVMCluster(t, f, "c1")
			existingVM(t, "c1", recordedVM)
			f.setDomain("c1", vm.Running, true)
			healthy := healthyGuest(t)
			g := &fakeGuest{answer: func(cmd string) fakeGuestReply {
				if cmd == tt.failed {
					code := 1
					if strings.HasPrefix(cmd, "mountpoint") {
						code = 32
					}
					return fakeGuestReply{stderr: tt.stderr, err: &vm.ExitError{Code: code}}
				}
				return healthy.answer(cmd)
			}}
			f.guest = g

			conn, err := vmEnsureRunning(t.Context(), io.Discard, "c1", vmSize{}, 5007)
			if err == nil {
				t.Fatal("vmEnsureRunning = nil, want an error")
			}
			if conn != nil {
				t.Errorf("vmEnsureRunning returned a connection with its error")
			}
			for _, w := range tt.want {
				if !strings.Contains(err.Error(), w) {
					t.Errorf("error %q does not say %q", err, w)
				}
			}
			for _, c := range g.commands() {
				if isGuestSum(c) {
					t.Errorf("guest ran %q after a failed check, want no push", c)
				}
			}
			if len(g.files()) != 0 {
				t.Error("put a file into a guest that failed its check")
			}
			if n := g.closeCalls(); n != 1 {
				t.Errorf("closed the connection %d times, want once", n)
			}
		})
	}
}

// guestRooketArgs returns the arguments of a command line guestRooket built,
// or false for any other command. The tests' arguments hold no space or
// quote, so unquoting each word is stripping its quotes.
func guestRooketArgs(cmd string) ([]string, bool) {
	_, rest, ok := strings.Cut(cmd, " --die-with-stdin --color never ")
	if !ok {
		return nil, false
	}
	var args []string
	for w := range strings.FieldsSeq(rest) {
		args = append(args, strings.Trim(w, "'"))
	}
	return args, true
}

func TestVMGuestHalfOrder(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	if err := writeMode("c1", modeVM); err != nil {
		t.Fatal(err)
	}
	if err := writeVMRecord("c1", vmRecord{MemoryMiB: 16384, VCPUs: 8, DataDiskGB: 100, SSHPort: 2201, APIPort: 26401}); err != nil {
		t.Fatal(err)
	}
	g := halfGuest(nil)

	var out bytes.Buffer
	h := upHalfC1()
	h.nodeImage = "kindest/node:v1.35.0"
	err := h.run(t.Context(), g, &out)
	if err != nil {
		t.Fatalf("guest half: %v\n%s", err, out.String())
	}

	cmds := g.commands()
	block := guestRun(t, cmds, "block", "setup")
	create := guestRun(t, cmds, "cluster", "create")
	if block.at > create.at {
		t.Errorf("guest ran %q, want block setup before cluster create", cmds)
	}
	requireFlags(t, block, blockSetupCmd, map[string]string{
		"workers": "3", "disk-count": "1", "disk-size": "10", "iqn-date": "2003-01",
	})
	requireFlags(t, create, createCmd, map[string]string{
		"workers": "3", "disk-count": "1", "iqn-date": "2003-01", "ip-family": "ipv4",
		"node-image":                       "kindest/node:v1.35.0",
		"prometheus-operator-crds-version": "29.0.0",
		"prometheus-operator-crds-release": "prom-crds",
		"registry-port":                    "5007",
		"cache-addr":                       "10.0.0.1:5000",
		"api-port":                         "6443",
		"registry-listen":                  "0.0.0.0",
	})

	kc, err := kubeconfigPath("c1")
	if err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(kc)
	if err != nil {
		t.Fatalf("the host kubeconfig: %v", err)
	}
	requireSameYAML(t, got, hostKindKubeconfig)
	info, err := os.Stat(kc)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Errorf("the host kubeconfig has mode %v, want 0600", info.Mode().Perm())
	}
	if strings.Contains(out.String(), "Y2xpZW50IGtleQ==") {
		t.Error("the guest half printed the kubeconfig's client key")
	}

	wantShape := clusterShape{Workers: 3, DiskCount: 1, IQNDate: "2003-01", IPFamily: cluster.IPv4}
	if s, ok := readShape("c1"); !ok || s != wantShape {
		t.Errorf("recorded shape = %+v, %v; want %+v", s, ok, wantShape)
	}
}

// What the cluster was asked for reaches the guest, and not the defaults.
func TestVMGuestHalfPassesTheShapeOn(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	useFakeHypervisor(t, newFakeHypervisor())
	if err := writeMode("c1", modeVM); err != nil {
		t.Fatal(err)
	}
	if err := writeVMRecord("c1", recordedVM); err != nil {
		t.Fatal(err)
	}
	g := halfGuest(nil)
	h := upHalfC1()
	h.workers, h.diskCount, h.diskSizeGB, h.iqnDate, h.ipFamily = 2, 3, 7, "2004-05", cluster.DualStackIPv6
	if err := h.run(t.Context(), g, io.Discard); err != nil {
		t.Fatal(err)
	}
	cmds := g.commands()
	requireFlags(t, guestRun(t, cmds, "block", "setup"), blockSetupCmd, map[string]string{
		"workers": "2", "disk-count": "3", "disk-size": "7", "iqn-date": "2004-05",
	})
	create := guestRun(t, cmds, "cluster", "create").flags
	for flag, want := range map[string]string{"workers": "2", "disk-count": "3", "iqn-date": "2004-05", "ip-family": "dual-ipv6"} {
		if create[flag] != want {
			t.Errorf("guest cluster create was given --%s %q, want %q", flag, create[flag], want)
		}
	}
}

// Refused once block setup has run, a new shape leaves the disks it made
// behind, on the image of a live OSD among them.
func TestVMGuestHalfRefusesANewShapeOfARunningCluster(t *testing.T) {
	const own = `{"workers":3,"diskCount":1,"iqnDate":"2003-01","ipFamily":"ipv4"}`
	for _, tt := range []struct {
		name, has string
		stopped   bool
		change    func(*guestHalf)
		refused   bool
	}{
		{name: "another IQN date", has: own, change: func(h *guestHalf) { h.iqnDate = "2004-01" }, refused: true},
		{name: "another worker count", has: own, change: func(h *guestHalf) { h.workers = 2 }, refused: true},
		{name: "another IP family", has: own, change: func(h *guestHalf) { h.ipFamily = cluster.DualStack }, refused: true},
		{name: "its own shape", has: own, change: func(*guestHalf) {}},
		{name: "a stopped cluster", has: own, stopped: true, change: func(h *guestHalf) { h.workers = 2 }},
		{name: "block setup alone", has: strings.Replace(own, "ipv4", "dual", 1), change: func(h *guestHalf) { h.create, h.ipFamily = false, "" }},
		{name: "block setup alone in another shape", has: own, change: func(h *guestHalf) { h.create, h.ipFamily, h.workers = false, "", 2 }, refused: true},
		{name: "no record in the guest", change: func(h *guestHalf) { h.workers = 2 }},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("HOME", t.TempDir())
			useFakeHypervisor(t, newFakeHypervisor())
			if err := writeMode("c1", modeVM); err != nil {
				t.Fatal(err)
			}
			if err := writeVMRecord("c1", recordedVM); err != nil {
				t.Fatal(err)
			}
			g := halfGuest(func(cmd string) (fakeGuestReply, bool) {
				switch {
				case strings.HasPrefix(cmd, "cat ") && strings.Contains(cmd, "/c1/shape.json"):
					return fakeGuestReply{stdout: tt.has}, true
				case strings.HasPrefix(cmd, "podman ps -q --filter label=io.x-k8s.kind.cluster='c1'") && !tt.stopped:
					return fakeGuestReply{stdout: "3f2a9c1e0b7d"}, true
				}
				return fakeGuestReply{}, false
			})
			h := upHalfC1()
			tt.change(&h)
			err := h.run(t.Context(), g, io.Discard)
			if (err != nil) != tt.refused {
				t.Fatalf("guest half = %v, want refused: %v", err, tt.refused)
			}
			if tt.refused && !strings.Contains(err.Error(), "is running with 3 worker(s) with 1 disk(s) each, IQN date 2003-01") {
				t.Errorf("guest half = %v, want it to name the shape the cluster has", err)
			}
			if ran := guestRanRooket(g.commands(), "block", "setup"); ran == tt.refused {
				t.Errorf("block setup ran = %v, want %v", ran, !tt.refused)
			}
		})
	}
}

// What a full disk breaks blames the cluster, and advises deleting it.
func TestVMGuestHalfNamesAFullDataDisk(t *testing.T) {
	for _, tt := range []struct {
		name, free string
		fails      bool
		says       bool
		reserves   bool
	}{
		{"full", "  12\n", false, true, false},
		{"full, and create fails", "  12\n", true, true, false},
		{"room left", "40960\n", true, false, true},
		{"a little room left", "4096\n", true, false, false},
		{"no answer", "", true, false, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("HOME", t.TempDir())
			useFakeHypervisor(t, newFakeHypervisor())
			if err := writeMode("c1", modeVM); err != nil {
				t.Fatal(err)
			}
			if err := writeVMRecord("c1", recordedVM); err != nil {
				t.Fatal(err)
			}
			g := halfGuest(func(cmd string) (fakeGuestReply, bool) {
				switch {
				case strings.HasPrefix(cmd, "df "):
					return fakeGuestReply{stdout: tt.free}, true
				case tt.fails && isGuestRooket(cmd, "cluster", "create"):
					return fakeGuestReply{stderr: guestFailed + "discard it\n", err: &vm.ExitError{Code: 1}}, true
				}
				return fakeGuestReply{}, false
			})
			var out bytes.Buffer
			err := upHalfC1().run(t.Context(), g, &out)
			if (err != nil) != tt.fails {
				t.Fatalf("guest half = %v, want failure: %v", err, tt.fails)
			}
			if reserved := slices.Contains(g.commands(), guestReserve); reserved != tt.reserves {
				t.Errorf("set room aside = %v, want %v", reserved, tt.reserves)
			}
			const full = `the data disk of the VM of cluster "c1" is full, with `
			if tt.says && !strings.Contains(out.String(), full+"12 MiB left; do not delete the cluster") {
				t.Errorf("the warning lacks the room left or what not to do\n%s", out.String())
			}
			if got := strings.Contains(out.String(), "warning: "+full); got != tt.says {
				t.Errorf("warned = %v, want %v\n%s", got, tt.says, out.String())
			}
			if tt.fails && strings.Contains(err.Error(), full) != tt.says {
				t.Errorf("guest half = %v, want the full disk named: %v", err, tt.says)
			}
		})
	}
}

// upHalfC1 is up's guest half for cluster c1 as these tests run it: three
// workers of one 10 GiB disk each, and registry port 5007.
func upHalfC1() guestHalf {
	return guestHalf{
		name: "c1", block: true, create: true, registryPort: 5007,
		workers: 3, diskCount: 1, diskSizeGB: 10, iqnDate: "2003-01",
		promVersion: "29.0.0", promRelease: "prom-crds", nodeImage: defaultNodeImage, ipFamily: cluster.IPv4,
	}
}

// halfGuest is a guest whose default route is through 10.0.0.1, which held
// no kind nodes of cluster c1 before the half began, and whose cluster c1 has
// written guestKindKubeconfig. Any other command, a test of whether a path
// exists among them, succeeds. answer, when not nil, is asked first; a reply
// it gives with ok true stands.
func halfGuest(answer func(cmd string) (fakeGuestReply, bool)) *fakeGuest {
	return &fakeGuest{answer: func(cmd string) fakeGuestReply {
		if answer != nil {
			if r, ok := answer(cmd); ok {
				return r
			}
		}
		switch cmd {
		case "ip -4 route show default":
			return fakeGuestReply{stdout: "default via 10.0.0.1 dev ens2 proto dhcp src 10.0.0.48 metric 100\n"}
		case "cat '/root/.local/share/rooket/c1/kubeconfig'":
			return fakeGuestReply{stdout: guestKindKubeconfig}
		}
		return fakeGuestReply{}
	}}
}

// guestKindProbe asks the guest for the kind node containers of cluster c1.
const guestKindProbe = "podman ps -a -q --filter label=io.x-k8s.kind.cluster='c1'"

// guestCall is one guest rooket command: where it ran among the guest's
// commands, and its flags.
type guestCall struct {
	at    int
	flags map[string]string
}

// guestRun finds the first guest rooket command whose arguments begin with
// sub, failing the test when there is none.
func guestRun(t *testing.T, cmds []string, sub ...string) guestCall {
	t.Helper()
	for i, c := range cmds {
		args, ok := guestRooketArgs(c)
		if !ok || len(args) < len(sub) || !slices.Equal(args[:len(sub)], sub) {
			continue
		}
		flags := map[string]string{}
		rest := args[len(sub):]
		for len(rest) >= 2 && strings.HasPrefix(rest[0], "--") {
			flags[strings.TrimPrefix(rest[0], "--")] = rest[1]
			rest = rest[2:]
		}
		if len(rest) != 0 {
			t.Errorf("guest rooket %q ends in %q, want only --flag value pairs", c, rest)
		}
		return guestCall{at: i, flags: flags}
	}
	t.Fatalf("guest ran %q, want a rooket %s", cmds, strings.Join(sub, " "))
	return guestCall{}
}

// requireFlags fails the test unless call's flags are exactly want and each
// is one the real command c defines.
func requireFlags(t *testing.T, call guestCall, c *cobra.Command, want map[string]string) {
	t.Helper()
	for name := range call.flags {
		if c.Flags().Lookup(name) == nil {
			t.Errorf("guest rooket was given --%s, which %q does not define", name, c.CommandPath())
		}
	}
	if !maps.Equal(call.flags, want) {
		t.Errorf("guest rooket flags = %v, want %v", call.flags, want)
	}
}

func TestVMGuestHalfCleansAfterDown(t *testing.T) {
	tests := []struct {
		name     string
		trimFail bool
	}{
		{name: "trim succeeds"},
		{name: "trim fails", trimFail: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("HOME", t.TempDir())
			if err := writeMode("c1", modeVM); err != nil {
				t.Fatal(err)
			}
			if err := writeVMRecord("c1", vmRecord{SSHPort: 2201, APIPort: 26401, Down: true}); err != nil {
				t.Fatal(err)
			}
			g := halfGuest(func(cmd string) (fakeGuestReply, bool) {
				if cmd == "fstrim -a" && tt.trimFail {
					return fakeGuestReply{stderr: "fstrim: /: the discard operation is not supported", err: &vm.ExitError{Code: 1}}, true
				}
				return fakeGuestReply{}, false
			})

			var out bytes.Buffer
			if err := upHalfC1().run(t.Context(), g, &out); err != nil {
				t.Fatalf("guest half: %v\n%s", err, out.String())
			}
			cmds := g.commands()
			if len(cmds) < 3 {
				t.Fatalf("guest ran %q", cmds)
			}
			if args, ok := guestRooketArgs(cmds[0]); !ok || !slices.Equal(args, []string{"down"}) {
				t.Errorf("guest ran %q first, want rooket down", cmds[0])
			}
			if cmds[1] != guestForgetPorts {
				t.Errorf("guest ran %q second, want the old port forwards removed", cmds[1])
			}
			if cmds[2] != "fstrim -a" {
				t.Errorf("guest ran %q third, want fstrim -a", cmds[2])
			}
			if block := guestRun(t, cmds, "block", "setup"); block.at < 3 {
				t.Errorf("guest ran %q, want block setup after the cleanup", cmds)
			}
			if r := readVMRecordOK(t, "c1"); r.Down {
				t.Error("vm.json still says the cluster is down after its remains were cleaned")
			}
			if warned := strings.Contains(out.String(), "warning:"); warned != tt.trimFail {
				t.Errorf("warned = %v, want %v; output:\n%s", warned, tt.trimFail, out.String())
			}
		})
	}
}

// A run interrupted or failing during the cleanup must clean again next time.
func TestVMGuestHalfKeepsDownWhenCleanupFails(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	useFakeHypervisor(t, newFakeHypervisor())
	if err := writeMode("c1", modeVM); err != nil {
		t.Fatal(err)
	}
	if err := writeVMRecord("c1", vmRecord{SSHPort: 2201, APIPort: 26401, Down: true}); err != nil {
		t.Fatal(err)
	}
	g := halfGuest(func(cmd string) (fakeGuestReply, bool) {
		if args, ok := guestRooketArgs(cmd); ok && slices.Equal(args, []string{"down"}) {
			return fakeGuestReply{stderr: "cluster delete: kind: exit status 1", err: &vm.ExitError{Code: 1}}, true
		}
		return fakeGuestReply{}, false
	})

	if err := upHalfC1().run(t.Context(), g, io.Discard); err == nil {
		t.Fatal("guest half with the guest's down failing = nil, want an error")
	}
	if r := readVMRecordOK(t, "c1"); !r.Down {
		t.Error("vm.json no longer says the cluster is down, though its remains were not cleaned")
	}
	if cmds := g.commands(); len(cmds) != 1 {
		t.Errorf("guest ran %q, want only rooket down", cmds)
	}
}

// kind puts a cluster in the guest's kubeconfig only once its nodes are up as a
// cluster. Without it, kind nodes the guest holds for the cluster are a
// creation that was cut short, which the guest's cluster create would resume as if it were
// whole. The host's copy lost by itself is no reason to delete a cluster.
// The guest's state directory for the cluster says nothing of that:
// block setup makes it, ahead of cluster create.
func TestVMGuestHalfCleansAfterIncompleteCreation(t *testing.T) {
	tests := []struct {
		name      string
		hostKC    bool // the host has the cluster's kubeconfig
		noGuestKC bool // the guest has not
		nodes     bool // the guest has kind nodes of the cluster
		wantProbe bool
		wantClean bool
	}{
		{name: "no kubeconfig, kind nodes", noGuestKC: true, nodes: true, wantProbe: true, wantClean: true},
		{name: "no kubeconfig, no kind nodes", noGuestKC: true, wantProbe: true},
		{name: "a complete cluster whose kubeconfig the host lost", nodes: true},
		{name: "a complete cluster", hostKC: true, nodes: true},
		{name: "a rebuild in the guest cut short", hostKC: true, noGuestKC: true, nodes: true, wantProbe: true, wantClean: true},
		{name: "a rebuild in the guest cut short before any node", hostKC: true, noGuestKC: true, wantProbe: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("HOME", t.TempDir())
			if err := writeMode("c1", modeVM); err != nil {
				t.Fatal(err)
			}
			record := vmRecord{SSHPort: 2201, APIPort: 26401}
			if err := writeVMRecord("c1", record); err != nil {
				t.Fatal(err)
			}
			if tt.hostKC {
				kc, err := kubeconfigPath("c1")
				if err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(kc, []byte(hostKindKubeconfig), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			g := halfGuest(func(cmd string) (fakeGuestReply, bool) {
				if cmd == guestKindProbe && tt.nodes {
					return fakeGuestReply{stdout: "3f2a9c1e0b7d\n"}, true
				}
				if cmd == guestKubeconfigProbe("c1") && tt.noGuestKC {
					return fakeGuestReply{stdout: "missing\n"}, true
				}
				return fakeGuestReply{}, false
			})

			var out bytes.Buffer
			if err := upHalfC1().run(t.Context(), g, &out); err != nil {
				t.Fatalf("guest half: %v\n%s", err, out.String())
			}
			cmds := g.commands()
			if probed := slices.Contains(cmds, guestKindProbe); probed != tt.wantProbe {
				t.Errorf("asked the guest for kind nodes = %v, want %v; guest ran %q", probed, tt.wantProbe, cmds)
			}
			down := slices.IndexFunc(cmds, func(c string) bool {
				args, ok := guestRooketArgs(c)
				return ok && slices.Equal(args, []string{"down"})
			})
			if cleaned := down >= 0; cleaned != tt.wantClean {
				t.Fatalf("ran rooket down in the guest = %v, want %v; guest ran %q", cleaned, tt.wantClean, cmds)
			}
			if said := strings.Contains(out.String(), "not completely created"); said != tt.wantClean {
				t.Errorf("said why the guest is cleaned = %v, want %v; output:\n%s", said, tt.wantClean, out.String())
			}
			if tt.wantClean {
				if block := guestRun(t, cmds, "block", "setup"); block.at < down {
					t.Errorf("guest ran %q, want rooket down before block setup", cmds)
				}
				create := guestRun(t, cmds, "cluster", "create")
				if forget := slices.Index(cmds, guestForgetPorts); forget < down || forget > create.at {
					t.Errorf("guest ran %q, want the old port forwards removed after rooket down and before cluster create", cmds)
				}
			}
			if r := readVMRecordOK(t, "c1"); r != record {
				t.Errorf("vm.json = %+v, want it unchanged at %+v", r, record)
			}
		})
	}
}

// Runs the probe as the guest does, on each state kind leaves a kubeconfig in.
func TestGuestKubeconfigProbe(t *testing.T) {
	for _, tt := range []struct{ name, content, want string }{
		{"a cluster's", guestKindKubeconfig, ""},
		{"none", "", "missing\n"},
		{"one kind has taken the cluster out of", "apiVersion: v1\nkind: Config\n", "missing\n"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			kc := filepath.Join(t.TempDir(), "kubeconfig")
			if tt.content != "" {
				writeFile(t, kc, tt.content)
			}
			guestPath := fmt.Sprintf(vmGuestStateDir, "c1") + "/kubeconfig"
			probe := strings.Replace(guestKubeconfigProbe("c1"), guestPath, kc, 1)
			out, err := exec.Command("sh", "-c", probe).Output()
			if err != nil || string(out) != tt.want {
				t.Errorf("%s printed %q (%v), want %q", probe, out, err, tt.want)
			}
		})
	}
}

func TestVMGuestHalfStopsWhenIncompleteCleanupFails(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	useFakeHypervisor(t, newFakeHypervisor())
	if err := writeMode("c1", modeVM); err != nil {
		t.Fatal(err)
	}
	if err := writeVMRecord("c1", vmRecord{SSHPort: 2201, APIPort: 26401}); err != nil {
		t.Fatal(err)
	}
	g := halfGuest(func(cmd string) (fakeGuestReply, bool) {
		switch cmd {
		case guestKubeconfigProbe("c1"):
			return fakeGuestReply{stdout: "missing\n"}, true
		case guestKindProbe:
			return fakeGuestReply{stdout: "3f2a9c1e0b7d\n"}, true
		}
		if args, ok := guestRooketArgs(cmd); ok && slices.Equal(args, []string{"down"}) {
			return fakeGuestReply{stderr: "cluster delete: kind: exit status 1", err: &vm.ExitError{Code: 1}}, true
		}
		return fakeGuestReply{}, false
	})

	if err := upHalfC1().run(t.Context(), g, io.Discard); err == nil {
		t.Fatal("guest half with the guest's down failing = nil, want an error")
	}
	for _, c := range g.commands() {
		if args, ok := guestRooketArgs(c); ok && args[0] != "down" {
			t.Errorf("guest ran %q after its cleanup failed", c)
		}
	}
	kc, err := kubeconfigPath("c1")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(kc); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("host kubeconfig: %v, want none written", err)
	}
}

// Not knowing whether the guest holds a cut-short cluster is not knowing
// that it holds none, and podman failing to say is not podman saying none.
func TestVMGuestHalfFailsWhenKindProbeFails(t *testing.T) {
	for _, probeErr := range []error{errors.New("connection lost"), &vm.ExitError{Code: 1}} {
		t.Run(probeErr.Error(), func(t *testing.T) {
			t.Setenv("HOME", t.TempDir())
			useFakeHypervisor(t, newFakeHypervisor())
			if err := writeMode("c1", modeVM); err != nil {
				t.Fatal(err)
			}
			if err := writeVMRecord("c1", vmRecord{SSHPort: 2201, APIPort: 26401}); err != nil {
				t.Fatal(err)
			}
			g := halfGuest(func(cmd string) (fakeGuestReply, bool) {
				switch cmd {
				case guestKubeconfigProbe("c1"):
					return fakeGuestReply{stdout: "missing\n"}, true
				case guestKindProbe:
					return fakeGuestReply{err: probeErr}, true
				}
				return fakeGuestReply{}, false
			})

			if err := upHalfC1().run(t.Context(), g, io.Discard); err == nil {
				t.Fatal("guest half with the kind probe failing = nil, want an error")
			}
			if cmds := g.commands(); !slices.Equal(cmds, []string{guestKubeconfigProbe("c1"), guestKindProbe}) {
				t.Errorf("guest ran %q, want only the probes for the kubeconfig and for kind nodes", cmds)
			}
		})
	}
}

func TestVMGuestHalfSkipsBlockSetupWithoutDisks(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	if err := writeMode("c1", modeVM); err != nil {
		t.Fatal(err)
	}
	if err := writeVMRecord("c1", vmRecord{SSHPort: 2201, APIPort: 26401}); err != nil {
		t.Fatal(err)
	}
	g := halfGuest(nil)

	h := upHalfC1()
	h.diskCount = 0
	if err := h.run(t.Context(), g, io.Discard); err != nil {
		t.Fatalf("guest half: %v", err)
	}
	cmds := g.commands()
	for _, c := range cmds {
		if args, ok := guestRooketArgs(c); ok && args[0] == "block" {
			t.Errorf("guest ran %q for a cluster with no disks", c)
		}
	}
	if create := guestRun(t, cmds, "cluster", "create"); create.flags["disk-count"] != "0" {
		t.Errorf("cluster create was given --disk-count %q, want 0", create.flags["disk-count"])
	}
}

// stoppableVM is cluster c1 as a VM cluster that is up: recorded, with its
// domain in state and a host kubeconfig, whose path it returns.
func stoppableVM(t *testing.T, f *fakeHypervisor, state vm.State, marked bool) (kubeconfig string) {
	t.Helper()
	newVMCluster(t, f, "c1")
	if err := writeVMRecord("c1", recordedVM); err != nil {
		t.Fatal(err)
	}
	f.setDomain("c1", state, marked)
	kc, err := kubeconfigPath("c1")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(kc, []byte(hostKindKubeconfig), 0o600); err != nil {
		t.Fatal(err)
	}
	return kc
}

// requireDown fails the test unless vm.json says the cluster is down and the
// host kubeconfig at kc is gone.
func requireDown(t *testing.T, kc string) {
	t.Helper()
	if r := readVMRecordOK(t, "c1"); !r.Down {
		t.Error("vm.json does not say the cluster is down")
	}
	if _, err := os.Stat(kc); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("host kubeconfig: %v, want it removed", err)
	}
}

func TestVMStopGraceful(t *testing.T) {
	f := newFakeHypervisor()
	f.stopPolls = 1
	kc := stoppableVM(t, f, vm.Running, true)

	if err := vmStop(t.Context(), io.Discard, "c1"); err != nil {
		t.Fatalf("vmStop: %v", err)
	}
	requireCalls(t, f, "state c1", "marked c1", "shutdown c1", "state c1", "state c1")
	if s := f.domainState("c1"); s != vm.ShutOff {
		t.Errorf("the VM is %s, want shut off", s)
	}
	requireDown(t, kc)
}

func TestVMStopForcesAfterLimit(t *testing.T) {
	f := newFakeHypervisor()
	f.stopPolls = -1
	kc := stoppableVM(t, f, vm.Running, true)

	if err := vmStop(t.Context(), io.Discard, "c1"); err != nil {
		t.Fatalf("vmStop: %v", err)
	}
	calls := f.log()
	if len(calls) < 4 || calls[2] != "shutdown c1" || calls[len(calls)-1] != "destroy c1" {
		t.Errorf("hypervisor calls = %q, want a shutdown, polling, then destroy", calls)
	}
	if s := f.domainState("c1"); s != vm.ShutOff {
		t.Errorf("the VM is %s, want shut off", s)
	}
	requireDown(t, kc)
}

func TestVMStopWhenAlreadyStopped(t *testing.T) {
	f := newFakeHypervisor()
	kc := stoppableVM(t, f, vm.ShutOff, true)

	if err := vmStop(t.Context(), io.Discard, "c1"); err != nil {
		t.Fatalf("vmStop: %v", err)
	}
	requireCalls(t, f, "state c1", "marked c1")
	requireDown(t, kc)
}

// A paused guest cannot answer a request to shut down, and left as it is it
// could never be started again.
func TestVMStopForcesOffPausedVM(t *testing.T) {
	f := newFakeHypervisor()
	kc := stoppableVM(t, f, vm.Paused, true)

	if err := vmStop(t.Context(), io.Discard, "c1"); err != nil {
		t.Fatalf("vmStop: %v", err)
	}
	requireCalls(t, f, "state c1", "marked c1", "destroy c1")
	requireDown(t, kc)
}

// A stop that fails must still leave the cluster marked down: otherwise the
// next up skips the cleanup and the guest resumes the cluster down was asked
// to end.
func TestVMStopMarksDownWhenStopFails(t *testing.T) {
	f := newFakeHypervisor()
	f.fail = map[string]error{"shutdown": errors.New("shutting down rooket-c1: exit status 1")}
	kc := stoppableVM(t, f, vm.Running, true)

	if err := vmStop(t.Context(), io.Discard, "c1"); err == nil {
		t.Fatal("vmStop with the shutdown failing and the VM still running = nil, want an error")
	}
	requireDown(t, kc)
}

func TestVMStopMarksDownWhenInterrupted(t *testing.T) {
	f := newFakeHypervisor()
	f.stopPolls = -1
	kc := stoppableVM(t, f, vm.Running, true)
	vmStopLimit = time.Hour
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	f.hook = func(call string) {
		if call == "shutdown c1" {
			cancel()
		}
	}

	if err := vmStop(ctx, io.Discard, "c1"); !errors.Is(err, context.Canceled) {
		t.Fatalf("vmStop interrupted during its wait = %v, want the context's error", err)
	}
	requireDown(t, kc)
	requireNoCalls(t, f, "destroy")
}

// A guest that powers off between the state read and the request to shut
// down makes virsh fail, though the VM is stopped as asked.
func TestVMStopWhenGuestStopsFirst(t *testing.T) {
	f := newFakeHypervisor()
	f.fail = map[string]error{"shutdown": errors.New("shutting down rooket-c1: exit status 1: error: Requested operation is not valid: domain is not running")}
	kc := stoppableVM(t, f, vm.Running, true)
	f.hook = func(call string) {
		if call == "shutdown c1" {
			f.setDomain("c1", vm.ShutOff, true)
		}
	}

	if err := vmStop(t.Context(), io.Discard, "c1"); err != nil {
		t.Fatalf("vmStop: %v", err)
	}
	requireNoCalls(t, f, "destroy")
	requireDown(t, kc)
}

func TestVMStopLeavesForeignDomain(t *testing.T) {
	f := newFakeHypervisor()
	kc := stoppableVM(t, f, vm.Running, false)

	err := vmStop(t.Context(), io.Discard, "c1")
	if err == nil || !strings.Contains(err.Error(), "was not created by rooket") {
		t.Fatalf("vmStop over a foreign domain = %v, want an error saying it was not created by rooket", err)
	}
	requireNoCalls(t, f, "shutdown", "destroy", "undefine", "define")
	if r := readVMRecordOK(t, "c1"); r.Down {
		t.Error("vm.json says the cluster is down, want it untouched")
	}
	if _, err := os.Stat(kc); err != nil {
		t.Errorf("host kubeconfig: %v, want it untouched", err)
	}
}

func TestVMStopWithoutRecord(t *testing.T) {
	f := newFakeHypervisor()
	newVMCluster(t, f, "c1")
	kc, err := kubeconfigPath("c1")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(kc, []byte(hostKindKubeconfig), 0o600); err != nil {
		t.Fatal(err)
	}

	if err := vmStop(t.Context(), io.Discard, "c1"); err != nil {
		t.Fatalf("vmStop: %v", err)
	}
	if _, ok := readVMRecord("c1"); ok {
		t.Error("vmStop wrote a vm.json for a cluster that had none")
	}
	if _, err := os.Stat(kc); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("host kubeconfig: %v, want it removed", err)
	}
}

func TestVMRemove(t *testing.T) {
	for _, state := range []vm.State{vm.Running, vm.ShutOff, vm.Absent} {
		t.Run(string(state), func(t *testing.T) {
			f := newFakeHypervisor()
			newVMCluster(t, f, "c1")
			files := existingVM(t, "c1", recordedVM)
			if err := recordDomain("c1"); err != nil {
				t.Fatal(err)
			}
			f.setDomain("c1", state, state != vm.Absent)

			if err := vmRemove(io.Discard, "c1"); err != nil {
				t.Fatalf("vmRemove: %v", err)
			}
			want := []string{"state c1", "marked c1", "destroy c1", "undefine c1"}
			if state == vm.Absent {
				want = []string{"state c1"}
			}
			requireCalls(t, f, want...)
			if s := f.domainState("c1"); s != vm.Absent {
				t.Errorf("the domain is %s, want it gone", s)
			}
			if _, err := os.Stat(files.dir); !errors.Is(err, fs.ErrNotExist) {
				t.Errorf("%s: %v, want it removed", files.dir, err)
			}
			if names, _ := recordedDomains(); len(names) != 0 {
				t.Errorf("the record of rooket's VMs holds %q, want it empty", names)
			}
		})
	}
}

// A VM forced off but not removed is recorded as down: resumed as after a
// reboot, it would bring back a cluster its owner asked to be rid of.
func TestVMRemoveThatFailsRecordsDown(t *testing.T) {
	f := newFakeHypervisor()
	newVMCluster(t, f, "c1")
	files := existingVM(t, "c1", recordedVM)
	f.setDomain("c1", vm.Running, true)
	undefine := errors.New("undefining rooket-c1: exit status 1")
	f.fail = map[string]error{"undefine": undefine}

	if err := vmRemove(io.Discard, "c1"); !errors.Is(err, undefine) {
		t.Fatalf("vmRemove = %v, want %v", err, undefine)
	}
	requireKept(t, files)
	if r := readVMRecordOK(t, "c1"); !r.Down {
		t.Error("the cluster is not recorded as down")
	}
}

// libvirt that never answers must not hold a guest command that is done.
func TestWatchStopsWhileLibvirtHangs(t *testing.T) {
	f := newFakeHypervisor()
	newVMCluster(t, f, "c1")
	keep(t, &vmWatchStopLimit)
	vmWatchInterval, vmWatchStopLimit = time.Millisecond, 10*time.Millisecond
	asked, answer := make(chan struct{}), make(chan struct{})
	f.hook = func(string) {
		close(asked)
		<-answer
	}
	w := watchVM(t.Context(), "c1")
	<-asked
	stopped := make(chan error, 1)
	go func() { stopped <- w.stop(nil) }()
	select {
	case err := <-stopped:
		if err != nil {
			t.Errorf("stop = %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Error("stop still waits for libvirt after 10 s")
	}
	close(answer)
	<-w.ended
}

// A run killed as it made a disk or the login key leaves an empty file, which
// the next run makes again instead of using.
func TestVMEnsureRunningRemakesEmptyFiles(t *testing.T) {
	f := newFakeHypervisor()
	newVMCluster(t, f, "c1")
	files := existingVM(t, "c1", recordedVM)
	for _, p := range []string{files.root, files.data, files.key, files.knownHost} {
		if err := os.WriteFile(p, nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	f.guest = healthyGuest(t)

	if _, err := vmEnsureRunning(t.Context(), io.Discard, "c1", vmSize{}, 5007); err != nil {
		t.Fatalf("vmEnsureRunning: %v", err)
	}
	for _, call := range []string{"overlay", "disk"} {
		if !slices.Contains(f.log(), call) {
			t.Errorf("hypervisor calls = %q, want %q among them", f.log(), call)
		}
	}
	if fi, err := os.Stat(files.key); err != nil || fi.Size() == 0 {
		t.Errorf("the login key is still empty or gone (%v)", err)
	}
	requireFileGone(t, files.knownHost)
}

func TestVMRemoveLeavesForeignDomain(t *testing.T) {
	f := newFakeHypervisor()
	newVMCluster(t, f, "c1")
	files := existingVM(t, "c1", recordedVM)
	if err := recordDomain("c1"); err != nil {
		t.Fatal(err)
	}
	f.setDomain("c1", vm.ShutOff, false)

	err := vmRemove(io.Discard, "c1")
	if err == nil || !strings.Contains(err.Error(), "was not created by rooket") {
		t.Fatalf("vmRemove over a foreign domain = %v, want an error saying it was not created by rooket", err)
	}
	requireNoCalls(t, f, "destroy", "undefine")
	requireKept(t, files)
	if names, _ := recordedDomains(); !slices.Equal(names, []string{"c1"}) {
		t.Errorf("the record of rooket's VMs holds %q, want [c1] kept", names)
	}
}

// A build that dies, or whose clean-up could not remove its throwaway domain,
// leaves the domain where prune can find it; one whose domain is gone leaves
// no entry behind, however the build ended.
func TestBakeDomainRecordedWhileBuilding(t *testing.T) {
	tests := []struct {
		name     string
		buildErr error
		left     bool  // the build's domain still exists when it returns
		stateErr error // reading the domain's state afterwards fails
	}{
		{name: "built"},
		{name: "failed and cleaned up", buildErr: errors.New("the recipe failed")},
		{name: "failed and left its domain", buildErr: errors.New("the recipe failed; undefining rooket-bake-42: exit status 1"), left: true},
		{name: "built, its domain's state unreadable", stateErr: errors.New("reading the state of rooket-bake-42: exit status 1")},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("HOME", t.TempDir())
			f := newFakeHypervisor()
			f.fail = map[string]error{"state": tt.stateErr}
			var during []string
			path, err := whileDomainRecorded(io.Discard, f, "bake-42", func() (string, error) {
				during, _ = recordedDomains()
				if tt.left {
					f.setDomain("bake-42", vm.ShutOff, true)
				}
				if tt.buildErr != nil {
					return "", tt.buildErr
				}
				return "/cache/prepared.qcow2", nil
			})
			if !errors.Is(err, tt.buildErr) || (tt.buildErr == nil && path != "/cache/prepared.qcow2") {
				t.Errorf("whileDomainRecorded = %q, %v; want the build's own result", path, err)
			}
			if !slices.Equal(during, []string{"bake-42"}) {
				t.Errorf("the record held %q during the build, want [bake-42]", during)
			}
			var want []string
			if tt.left || tt.stateErr != nil {
				want = []string{"bake-42"}
			}
			if after, _ := recordedDomains(); !slices.Equal(after, want) {
				t.Errorf("the record holds %q after the build, want %q", after, want)
			}
		})
	}
}

// unanswered is what a dial that ran out of time returns.
var unanswered = fmt.Errorf("connecting to the guest at 127.0.0.1:2201: %w", context.DeadlineExceeded)

// A VM whose own creation marked it as never logged in to holds nothing, so
// one that does not answer is removed and created again by the next run,
// after one short chance to answer while it runs, rather than waited for in
// the same way for ever. Its size and ports carry over; its login key and the
// guest's host key do not.
func TestRecreatesVMThatNeverAcceptedTheKey(t *testing.T) {
	f := newFakeHypervisor()
	newVMCluster(t, f, "c1")
	f.fail = map[string]error{"dial": unanswered}
	if _, err := vmEnsureRunning(t.Context(), io.Discard, "c1", vmSize{MemoryMiB: 8192}, 5007); err == nil {
		t.Fatal("vmEnsureRunning with no guest answering = nil, want an error")
	}
	if r := readVMRecordOK(t, "c1"); !r.NeverLoggedIn {
		t.Fatal("vm.json does not mark the VM this run created, and never reached, as never logged in to")
	}
	files := vmFilesOf(t, "c1")
	oldKey, err := os.ReadFile(files.key)
	if err != nil {
		t.Fatal(err)
	}
	// What a guest that answered once, and then failed its checks, leaves.
	if err := os.WriteFile(files.knownHost, []byte("ssh-ed25519 AAAA\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	first := len(f.log())
	f.guest = healthyGuest(t)
	// The VM still runs and does not answer its short chance; the VM created
	// in its place answers.
	var dials int
	f.hook = func(call string) {
		if call == "dial" {
			if dials++; dials == 2 {
				f.fail = nil
			}
		}
	}

	var out bytes.Buffer
	if _, err := vmEnsureRunning(t.Context(), &out, "c1", vmSize{}, 5007); err != nil {
		t.Fatalf("vmEnsureRunning: %v\n%s", err, out.String())
	}
	want := []string{
		"preflight", "state c1", "marked c1", "dial",
		"state c1", "marked c1", "destroy c1", "undefine c1",
		"prepared", "overlay", "disk", "define c1", "start c1", "dial",
	}
	if got := f.log()[first:]; !slices.Equal(got, want) {
		t.Errorf("hypervisor calls = %q, want %q", got, want)
	}
	if len(f.overlays) != 2 || len(f.disks) != 2 {
		t.Errorf("made %d root disks and %d data disks, want each made again", len(f.overlays), len(f.disks))
	}
	if n := strings.Count(out.String(), "creating it again"); n != 1 {
		t.Errorf("said %d times that the VM is created again, want once:\n%s", n, out.String())
	}
	if key, err := os.ReadFile(files.key); err != nil || bytes.Equal(key, oldKey) {
		t.Errorf("the login key (%v) is the old one, want a new key for the new VM", err)
	}
	if _, err := os.Stat(files.knownHost); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("%s: %v, want the old guest's host key removed", files.knownHost, err)
	}
	r := readVMRecordOK(t, "c1")
	if r.NeverLoggedIn || r.MemoryMiB != 8192 || r.SSHPort != 2201 || r.APIPort != 26401 {
		t.Errorf("vm.json = %+v, want the first run's size and ports, and logged in to", r)
	}
	if len(f.defined) != 2 || f.defined[1].MemoryMiB != 8192 {
		t.Errorf("defined %+v, want the VM defined again at 8192 MiB", f.defined)
	}
	if names, _ := recordedDomains(); !slices.Equal(names, []string{"c1"}) {
		t.Errorf("the record of rooket's VMs holds %q, want [c1]", names)
	}
}

// A VM never logged in to that is running may only be slow to boot: one that
// answers its short chance is used as any running VM is, and one that is not
// running is created again without being waited for. A run interrupted while
// it waits has learnt nothing, and removes nothing.
func TestVMEnsureRunningGivesUnusedRunningVMAChance(t *testing.T) {
	tests := []struct {
		name      string
		state     vm.State
		interrupt bool // the run is interrupted while the VM is given its chance
		recreate  bool
	}{
		{name: "running, and answers", state: vm.Running},
		{name: "running, and the run is interrupted", state: vm.Running, interrupt: true},
		{name: "shut off", state: vm.ShutOff, recreate: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newFakeHypervisor()
			newVMCluster(t, f, "c1")
			r := recordedVM
			r.NeverLoggedIn = true
			files := existingVM(t, "c1", r)
			f.setDomain("c1", tt.state, true)
			f.guest = healthyGuest(t)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			if tt.interrupt {
				f.hook = func(call string) {
					if call == "dial" {
						cancel()
						f.fail = map[string]error{"dial": context.Canceled}
					}
				}
			}

			_, err := vmEnsureRunning(ctx, io.Discard, "c1", vmSize{}, 5007)
			if tt.interrupt {
				if !errors.Is(err, context.Canceled) {
					t.Fatalf("vmEnsureRunning interrupted while waiting = %v, want the interruption", err)
				}
				requireNoCalls(t, f, "destroy", "undefine")
				requireKept(t, files)
				return
			}
			if err != nil {
				t.Fatalf("vmEnsureRunning: %v", err)
			}
			calls := f.log()
			removed := slices.Index(calls, "destroy c1")
			if (removed >= 0) != tt.recreate {
				t.Fatalf("hypervisor calls = %q, want the VM removed = %v", calls, tt.recreate)
			}
			if tt.recreate {
				if dialled := slices.Index(calls, "dial"); dialled < removed {
					t.Errorf("hypervisor calls = %q, want no dial before a VM that is not running is removed", calls)
				}
				return
			}
			requireNoCalls(t, f, "undefine", "prepared", "overlay", "disk", "define", "start")
			requireKept(t, files)
			if limit := f.dials[0].limit; limit <= 0 || limit > vmBriefDialLimit {
				t.Errorf("the running VM was given %v to answer first, want at most %v", limit, vmBriefDialLimit)
			}
			if readVMRecordOK(t, "c1").NeverLoggedIn {
				t.Error("vm.json still marks the VM as never logged in to after the host logged in")
			}
		})
	}
}

// Only a VM whose readable record carries the mark its own creation gave it,
// and whose domain is present and rooket's, is removed by a run that brings
// it up. A record without the mark, such as one written before the mark
// existed or one written over disks that were already there, may belong to a
// VM that holds a cluster.
func TestVMEnsureRunningKeepsVMItMayNotRemove(t *testing.T) {
	const olderRecord = `{"memoryMiB": 16384, "vcpus": 8, "dataDiskGB": 100, "sshPort": 2205, "apiPort": 26405, ` +
		`"image": "/home/u/.cache/rooket/vm/prepared-old.qcow2", "down": false, "loggedIn": false}`
	tests := []struct {
		name          string
		neverLoggedIn bool
		vmJSON        string // what vm.json holds instead of the record, when set
		state         vm.State
		marked        bool
		refusal       string // what the error says, empty when there is none
	}{
		{name: "a record without the mark, shut off", state: vm.ShutOff, marked: true},
		{name: "a record without the mark, running", state: vm.Running, marked: true},
		{name: "a record written before the mark existed", vmJSON: olderRecord, state: vm.ShutOff, marked: true},
		{name: "marked, with no domain", neverLoggedIn: true, state: vm.Absent},
		{name: "marked, with a domain not rooket's", neverLoggedIn: true, state: vm.ShutOff, refusal: "was not created by rooket"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newFakeHypervisor()
			newVMCluster(t, f, "c1")
			r := recordedVM
			r.NeverLoggedIn = tt.neverLoggedIn
			files := existingVM(t, "c1", r)
			if tt.vmJSON != "" {
				dir, err := stateDirPath("c1")
				if err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(dir, vmRecordFile), []byte(tt.vmJSON), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			f.setDomain("c1", tt.state, tt.marked)
			f.guest = healthyGuest(t)

			var out bytes.Buffer
			_, err := vmEnsureRunning(t.Context(), &out, "c1", vmSize{}, 5007)
			if tt.refusal == "" && err != nil {
				t.Fatalf("vmEnsureRunning: %v", err)
			}
			if tt.refusal != "" && (err == nil || !strings.Contains(err.Error(), tt.refusal)) {
				t.Fatalf("vmEnsureRunning = %v, want an error saying %q", err, tt.refusal)
			}
			requireNoCalls(t, f, "destroy", "undefine", "prepared", "overlay", "disk")
			requireKept(t, files)
			if strings.Contains(out.String(), "creating it again") {
				t.Errorf("said the VM is created again:\n%s", out.String())
			}
			if tt.refusal == "" && readVMRecordOK(t, "c1").NeverLoggedIn {
				t.Error("vm.json marks as never logged in a VM the host has just logged in to")
			}
		})
	}
}

// A VM record that cannot be read, as after a power loss mid-write or a bad
// hand edit, is refused before libvirt is asked anything and left as it is:
// written over with defaults, it would lose the VM's size and the image its
// root disk overlays, which prune could then delete. down --delete-disks is
// the way out, and the refusal says so. Whatever the lost record held, a VM
// that does not answer included, nothing of the VM is removed.
func TestVMEnsureRunningRefusesUnreadableRecord(t *testing.T) {
	const unreadable = "{not json"
	for _, tc := range []struct {
		name          string
		neverLoggedIn bool // what the record held before it became unreadable
		state         vm.State
		answers       bool
	}{
		{name: "a VM in use", state: vm.ShutOff, answers: true},
		{name: "a VM never logged in to, which does not answer", neverLoggedIn: true, state: vm.Running},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFakeHypervisor()
			newVMCluster(t, f, "c1")
			r := recordedVM
			r.NeverLoggedIn = tc.neverLoggedIn
			files := existingVM(t, "c1", r)
			dir, err := stateDirPath("c1")
			if err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(dir, vmRecordFile)
			writeFile(t, path, unreadable)
			f.setDomain("c1", tc.state, true)
			if tc.answers {
				f.guest = healthyGuest(t)
			} else {
				f.fail = map[string]error{"dial": unanswered}
			}

			_, err = vmEnsureRunning(t.Context(), io.Discard, "c1", vmSize{}, 5007)
			if err == nil {
				t.Fatal("vmEnsureRunning with an unreadable vm.json = nil, want a refusal")
			}
			for _, want := range []string{`"c1"`, path, "repair it", "delete that file", "--vm-memory"} {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("error %q does not say %q", err, want)
				}
			}
			requireCalls(t, f)
			if got, err := os.ReadFile(path); err != nil || string(got) != unreadable {
				t.Errorf("vm.json holds %q (%v), want it left as it was", got, err)
			}
			requireKept(t, files)
		})
	}
}

// An interrupted down can leave the VM running with its record saying the
// cluster is down, and its cluster still live in it with its OSDs mapped. The
// VM is stopped, and started again, before anything runs in it, so that the
// guest's down never deletes a live cluster.
func TestVMEnsureRunningStopsVMRecordedDown(t *testing.T) {
	f := newFakeHypervisor()
	newVMCluster(t, f, "c1")
	r := recordedVM
	r.Down = true
	files := existingVM(t, "c1", r)
	f.setDomain("c1", vm.Running, true)
	g := healthyGuest(t)
	f.guest = g

	var out bytes.Buffer
	if _, err := vmEnsureRunning(t.Context(), &out, "c1", vmSize{}, 5007); err != nil {
		t.Fatalf("vmEnsureRunning: %v\n%s", err, out.String())
	}
	requireCalls(t, f, "preflight", "state c1", "marked c1", "shutdown c1", "state c1", "define c1", "start c1", "dial")
	requireKept(t, files)
	if !readVMRecordOK(t, "c1").Down {
		t.Error("vm.json no longer records the cluster as down, so the guest's half would not clean it")
	}
	if !strings.Contains(out.String(), `shutting down the VM of cluster "c1"`) {
		t.Errorf("vmEnsureRunning printed\n%s\nwant it to say it shuts the VM down", out.String())
	}
}

// A run that makes the root disk again beside a data disk that is already
// there does not mark the VM as never logged in to: the data disk may hold a
// cluster.
func TestVMEnsureRunningDoesNotMarkVMWithData(t *testing.T) {
	f := newFakeHypervisor()
	newVMCluster(t, f, "c1")
	files := existingVM(t, "c1", recordedVM)
	if err := os.Remove(files.root); err != nil {
		t.Fatal(err)
	}
	f.fail = map[string]error{"dial": unanswered}

	if _, err := vmEnsureRunning(t.Context(), io.Discard, "c1", vmSize{}, 5007); err == nil {
		t.Fatal("vmEnsureRunning with no guest answering = nil, want an error")
	}
	if !slices.Contains(f.log(), "overlay") {
		t.Fatalf("hypervisor calls = %q, want the root disk made again", f.log())
	}
	if readVMRecordOK(t, "c1").NeverLoggedIn {
		t.Error("vm.json marks as never logged in a VM whose data disk was already there")
	}
}

// The mark is cleared only once the guest has passed its checks: one that
// fails them is of no use, and holds nothing.
func TestVMEnsureRunningRecordsLogin(t *testing.T) {
	tests := []struct {
		name   string
		failed string // the check the guest fails
	}{
		{name: "the guest passes its checks"},
		{name: "the guest has no network guard", failed: "nft list table inet rooket"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newFakeHypervisor()
			newVMCluster(t, f, "c1")
			r := recordedVM
			r.NeverLoggedIn = true
			existingVM(t, "c1", r)
			healthy := healthyGuest(t)
			f.guest = &fakeGuest{answer: func(cmd string) fakeGuestReply {
				if cmd == tt.failed {
					return fakeGuestReply{err: &vm.ExitError{Code: 1}}
				}
				return healthy.answer(cmd)
			}}

			_, err := vmEnsureRunning(t.Context(), io.Discard, "c1", vmSize{}, 5007)
			passes := tt.failed == ""
			if (err == nil) != passes {
				t.Fatalf("vmEnsureRunning = %v", err)
			}
			if got := readVMRecordOK(t, "c1").NeverLoggedIn; got == passes {
				t.Errorf("vm.json marks the VM never logged in to = %v, want %v", got, !passes)
			}
		})
	}
}

// A VM that libvirt pauses, as when the host's disk fills, answers nothing: a
// command in it gets neither output nor an end, and the command that started
// it would wait for ever. While a guest command runs, libvirt is asked for the
// VM's state, and a VM that reads paused, shut off or gone ends the command
// with an error that says so and keeps the command's own. Here every caller's
// context never ends, and the command blocks in the guest until its own does.
func TestGuestCommandEndsWhenVMStopsAnswering(t *testing.T) {
	const iqn = "iqn.2003-01.local.rooket:c1-worker0-disk0"
	sites := []struct {
		name   string
		hangOn func(cmd string) bool
		run    func(ctx context.Context, g *fakeGuest) error
	}{
		{
			name:   "vmEnsureRunning, once it has dialled",
			hangOn: func(cmd string) bool { return cmd == "nft list table inet rooket" },
			run: func(ctx context.Context, _ *fakeGuest) error {
				_, err := vmEnsureRunning(ctx, io.Discard, "c1", vmSize{}, 5007)
				return err
			},
		},
		{
			name:   "the guest's half",
			hangOn: func(cmd string) bool { return isGuestRooket(cmd, "cluster", "create") },
			run:    func(ctx context.Context, g *fakeGuest) error { return upHalfC1().run(ctx, g, io.Discard) },
		},
		{
			name:   "deploy's device lookup",
			hangOn: func(cmd string) bool { return strings.Contains(cmd, " block resolve ") },
			run: func(ctx context.Context, _ *fakeGuest) error {
				resolve, done, err := clusterDeviceResolver(ctx, "c1")
				if err != nil {
					return err
				}
				defer done()
				_, err = resolve(iqn)
				return err
			},
		},
	}
	for _, site := range sites {
		for _, tc := range []struct {
			state vm.State
			says  string
		}{
			{vm.Paused, `the VM for cluster "c1" is paused by libvirt, which usually means the host is out of disk space`},
			{vm.ShutOff, `the VM for cluster "c1" shut off while rooket was using it`},
			{vm.Absent, `the VM for cluster "c1" stopped existing while rooket was using it`},
		} {
			t.Run(site.name+", "+string(tc.state), func(t *testing.T) {
				f := newFakeHypervisor()
				newVMCluster(t, f, "c1")
				existingVM(t, "c1", recordedVM)
				f.setDomain("c1", vm.Running, true)
				vmWatchInterval = 5 * time.Millisecond
				healthy, half := healthyGuest(t), halfGuest(nil)
				g := &fakeGuest{answer: func(cmd string) fakeGuestReply {
					if site.hangOn(cmd) {
						f.setDomain("c1", tc.state, true)
						return fakeGuestReply{hang: true}
					}
					if strings.Contains(cmd, " block resolve ") {
						return fakeGuestReply{stdout: "/dev/sdb\n"}
					}
					if r := half.answer(cmd); r != (fakeGuestReply{}) {
						return r
					}
					return healthy.answer(cmd)
				}}
				f.guest = g

				ended := make(chan error, 1)
				go func() { ended <- site.run(context.Background(), g) }()
				var err error
				select {
				case err = <-ended:
				case <-time.After(10 * time.Second):
					t.Fatal("the command was still waiting on the guest 10 s after its VM stopped answering")
				}
				if err == nil || !strings.Contains(err.Error(), tc.says) {
					t.Fatalf("the command = %v, want an error saying %q", err, tc.says)
				}
				if !errors.Is(err, context.Canceled) {
					t.Errorf("the command = %v, want it to keep the guest command's own error", err)
				}
				if n := strings.Count(err.Error(), "paused"); tc.state == vm.Paused && n != 1 {
					t.Errorf("error says paused %d times, want once:\n%s", n, err)
				}
			})
		}
	}

	// A command that is only slow, on a VM that runs, is not ended, and
	// neither is one whose VM's state cannot be read.
	for _, tc := range []struct {
		name     string
		stateErr bool
	}{
		{name: "a slow command"},
		{name: "a slow command, its VM's state unreadable", stateErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFakeHypervisor()
			newVMCluster(t, f, "c1")
			if err := writeVMRecord("c1", recordedVM); err != nil {
				t.Fatal(err)
			}
			f.setDomain("c1", vm.Running, true)
			vmWatchInterval = time.Millisecond
			if tc.stateErr {
				f.fail = map[string]error{"state": errors.New("reading the state of rooket-c1: exit status 1")}
			}
			g := halfGuest(func(cmd string) (fakeGuestReply, bool) {
				if isGuestRooket(cmd, "cluster", "create") {
					return fakeGuestReply{delay: 100 * time.Millisecond}, true
				}
				return fakeGuestReply{}, false
			})

			if err := upHalfC1().run(context.Background(), g, io.Discard); err != nil {
				t.Fatalf("guest half: %v", err)
			}
			if n := slices.Index(f.log(), "state c1"); n < 0 {
				t.Errorf("hypervisor calls = %q, want the VM's state asked while the command ran", f.log())
			}
		})
	}
}

// libvirt pauses a VM when the host runs out of disk space, after which
// nothing in it answers. An error met while such a VM is paused says so and
// keeps its own cause; asking the VM's state never hides that cause.
func TestPausedDomainIsNamed(t *testing.T) {
	const paused = `the VM for cluster "c1" is paused by libvirt, which usually means the host is out of disk space`
	stateErr := errors.New("reading the state of rooket-c1: exit status 1")
	tests := []struct {
		name       string
		state      vm.State // what the VM is when the error is met
		stateErr   bool     // its state cannot then be read
		wantPaused bool
	}{
		{name: "paused", state: vm.Paused, wantPaused: true},
		{name: "running", state: vm.Running},
		{name: "its state unreadable", state: vm.Paused, stateErr: true},
	}
	for _, tt := range tests {
		t.Run("vmEnsureRunning, "+tt.name, func(t *testing.T) {
			f := newFakeHypervisor()
			newVMCluster(t, f, "c1")
			existingVM(t, "c1", recordedVM)
			f.setDomain("c1", vm.Running, true)
			f.hook = func(call string) {
				if call != "dial" {
					return
				}
				f.setDomain("c1", tt.state, true)
				if tt.stateErr {
					f.fail = map[string]error{"state": stateErr}
				}
			}

			_, err := vmEnsureRunning(t.Context(), io.Discard, "c1", vmSize{}, 5007)
			if err == nil || !strings.Contains(err.Error(), `reaching the VM of cluster "c1": fakeHypervisor.Dial`) {
				t.Fatalf("vmEnsureRunning = %v, want the dial's error", err)
			}
			if named := strings.Contains(err.Error(), paused); named != tt.wantPaused {
				t.Errorf("error names the VM paused = %v, want %v:\n%s", named, tt.wantPaused, err)
			}
		})
		t.Run("guest half, "+tt.name, func(t *testing.T) {
			t.Setenv("HOME", t.TempDir())
			f := newFakeHypervisor()
			useFakeHypervisor(t, f)
			if err := writeMode("c1", modeVM); err != nil {
				t.Fatal(err)
			}
			if err := writeVMRecord("c1", recordedVM); err != nil {
				t.Fatal(err)
			}
			f.setDomain("c1", tt.state, true)
			if tt.stateErr {
				f.fail = map[string]error{"state": stateErr}
			}
			g := halfGuest(func(cmd string) (fakeGuestReply, bool) {
				if args, ok := guestRooketArgs(cmd); ok && args[0] == "cluster" {
					return fakeGuestReply{err: &vm.ExitError{Code: 1}}, true
				}
				return fakeGuestReply{}, false
			})

			err := upHalfC1().run(t.Context(), g, io.Discard)
			if err == nil || !strings.Contains(err.Error(), "in the guest: exit status 1") {
				t.Fatalf("guest half = %v, want the guest's cluster create error", err)
			}
			if named := strings.Contains(err.Error(), paused); named != tt.wantPaused {
				t.Errorf("error names the VM paused = %v, want %v:\n%s", named, tt.wantPaused, err)
			}
		})
	}
	t.Run("vmEnsureRunning, paused before it is asked to run", func(t *testing.T) {
		f := newFakeHypervisor()
		newVMCluster(t, f, "c1")
		existingVM(t, "c1", recordedVM)
		f.setDomain("c1", vm.Paused, true)

		_, err := vmEnsureRunning(t.Context(), io.Discard, "c1", vmSize{}, 5007)
		if err == nil || !strings.Contains(err.Error(), paused) || !strings.Contains(err.Error(), "rooket down --name c1") {
			t.Fatalf("vmEnsureRunning = %v, want it named paused, and how to stop it", err)
		}
		if n := strings.Count(err.Error(), "paused"); n != 1 {
			t.Errorf("error says paused %d times, want once:\n%s", n, err)
		}
	})
}

// The new cluster is on the guest's disks before the host records it as whole,
// so that a guest that crashes later still has it.
func TestGuestHalfSyncsTheNewCluster(t *testing.T) {
	f := newFakeHypervisor()
	newVMCluster(t, f, "c1")
	if err := writeVMRecord("c1", recordedVM); err != nil {
		t.Fatal(err)
	}
	f.setDomain("c1", vm.Running, true)
	kc, err := kubeconfigPath("c1")
	if err != nil {
		t.Fatal(err)
	}
	created, synced := false, false
	g := halfGuest(func(cmd string) (fakeGuestReply, bool) {
		switch {
		case isGuestRooket(cmd, "cluster", "create"):
			created = true
		case cmd == "sync":
			synced = created
			requireFileGone(t, kc)
		}
		return fakeGuestReply{}, false
	})
	if err := upHalfC1().run(t.Context(), g, io.Discard); err != nil {
		t.Fatalf("guest half: %v", err)
	}
	if !synced {
		t.Error("the guest was not told to sync once it had created the cluster")
	}
}

// An up cut short while the VM starts has recorded the shape it was asked for,
// which the next up then builds. A cluster that is whole keeps its record
// until the guest has rebuilt it.
func TestUpVMRecordsTheShapeBeforeTheVMStarts(t *testing.T) {
	for _, whole := range []bool{false, true} {
		t.Run(fmt.Sprintf("a whole cluster exists: %v", whole), func(t *testing.T) {
			f := newFakeHypervisor()
			newVMCluster(t, f, "c1")
			want := clusterShape{Workers: 1, DiskCount: 1, IQNDate: "2003-01", IPFamily: cluster.IPv4}
			if whole {
				kc, err := kubeconfigPath("c1")
				if err != nil {
					t.Fatal(err)
				}
				writeFile(t, kc, "")
				want.Workers = 2
				if err := writeShape("c1", want); err != nil {
					t.Fatal(err)
				}
			}
			f.fail = map[string]error{"start": errors.New("interrupted")}
			u := &upVM{half: guestHalf{name: "c1", block: true, create: true,
				workers: 1, diskCount: 1, iqnDate: "2003-01", ipFamily: cluster.IPv4}, requestedPort: 5007}
			if err := u.start(io.Discard); err == nil {
				t.Fatal("start succeeded")
			}
			if got, ok := readShape("c1"); !ok || got != want {
				t.Errorf("recorded shape = %+v, %v; want %+v", got, ok, want)
			}
		})
	}
}

// Resuming a saved VM takes its memory as booting it does.
func TestVMResumeSavedChecksTheHostsMemory(t *testing.T) {
	f := newFakeHypervisor()
	newVMCluster(t, f, "c1")
	existingVM(t, "c1", recordedVM)
	f.setDomain("c1", vm.ShutOff, true)
	f.domains["c1"].saved = true
	f.availableMiB = 1024
	f.guest = healthyGuest(t)

	_, err := vmEnsureRunning(t.Context(), io.Discard, "c1", vmSize{}, 5007)
	if err == nil || !strings.Contains(err.Error(), "not enough memory") {
		t.Errorf("vmEnsureRunning = %v, want it refused for want of memory", err)
	}
	requireNoCalls(t, f, "start")
	if _, err := vmEnsureRunning(t.Context(), io.Discard, "c1", vmSize{IgnoreMemory: true}, 5007); err != nil {
		t.Errorf("vmEnsureRunning told to ignore memory: %v", err)
	}
}

func TestDialRunningVMSaysTheKeyIsLost(t *testing.T) {
	f := newFakeHypervisor()
	newVMCluster(t, f, "c1")
	files := existingVM(t, "c1", recordedVM)
	f.setDomain("c1", vm.Running, true)
	if err := os.Remove(files.key); err != nil {
		t.Fatal(err)
	}
	_, err := dialRunningVM(t.Context(), io.Discard, "c1")
	if err == nil || !strings.Contains(err.Error(), "virsh -c qemu:///session destroy rooket-c1") {
		t.Errorf("dialRunningVM = %v, want an error naming the way out that keeps the cluster", err)
	}
}

// deploy and load put rooket in the guest of a running VM, which libvirt may
// pause while they do.
func TestDialRunningVMEndsWhenTheVMIsPaused(t *testing.T) {
	f := newFakeHypervisor()
	newVMCluster(t, f, "c1")
	existingVM(t, "c1", recordedVM)
	f.setDomain("c1", vm.Running, true)
	vmWatchInterval = 5 * time.Millisecond
	f.guest = &fakeGuest{answer: func(string) fakeGuestReply {
		f.setDomain("c1", vm.Paused, true)
		return fakeGuestReply{hang: true}
	}}
	ended := make(chan error, 1)
	go func() {
		_, err := dialRunningVM(context.Background(), io.Discard, "c1")
		ended <- err
	}()
	select {
	case err := <-ended:
		if err == nil || !strings.Contains(err.Error(), "is paused by libvirt") {
			t.Errorf("dialRunningVM = %v, want an error saying the VM is paused", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("dialRunningVM was still waiting on the guest 10 s after its VM was paused")
	}
}

// down costs the cluster, so no message may offer it as a mere restart.
func TestVMErrorsSayWhatDownCosts(t *testing.T) {
	f := newFakeHypervisor()
	newVMCluster(t, f, "c1")
	files := existingVM(t, "c1", recordedVM)
	f.setDomain("c1", vm.Running, true)
	unguarded := &fakeGuest{answer: func(string) fakeGuestReply { return fakeGuestReply{err: errors.New("no such table")} }}
	for what, err := range map[string]error{
		"a VM that does not answer": vmNoAnswer("c1", "127.0.0.1:2205", files.console, context.DeadlineExceeded),
		"a VM that went silent":     vmWentSilent("c1", vm.ErrSilent),
		"a guest without its guard": checkGuest(t.Context(), unguarded, "c1"),
	} {
		for _, want := range []string{"virsh -c qemu:///session destroy rooket-c1", "deletes its cluster"} {
			if err == nil || !strings.Contains(err.Error(), want) {
				t.Errorf("%s: %v, want it to say %q", what, err, want)
			}
		}
	}
	paused := (&vmPausedError{name: "c1", err: errors.New("x")}).Error()
	for _, want := range []string{"virsh -c qemu:///session resume rooket-c1", "makes a new cluster"} {
		if !strings.Contains(paused, want) {
			t.Errorf("a paused VM: %s, want it to say %q", paused, want)
		}
	}
}

// A VM that is forced off, or whose guest reboots, ends the connection long
// before the guest counts as silent, and before the watch next asks libvirt.
func TestWatchNamesALostConnection(t *testing.T) {
	keep(t, &vmLostLimit)
	vmLostLimit = 20 * time.Millisecond
	for _, tt := range []struct {
		state vm.State
		want  []string
	}{
		{vm.Running, []string{"stopped answering", "restarting by itself", "virsh -c qemu:///session destroy rooket-c1", "Kernel panic"}},
		{vm.ShutOff, []string{"shut off while rooket was using it", "run up again", "Kernel panic"}},
		{vm.Paused, []string{"paused by libvirt"}},
	} {
		t.Run(string(tt.state), func(t *testing.T) {
			f := newFakeHypervisor()
			newVMCluster(t, f, "c1")
			files := existingVM(t, "c1", recordedVM)
			f.setDomain("c1", tt.state, true)
			writeFile(t, files.console, "Kernel panic - not syncing\n")
			err := watchVM(t.Context(), "c1").stop(fmt.Errorf("running a command: %w", vm.ErrLost))
			for _, want := range tt.want {
				if err == nil || !strings.Contains(err.Error(), want) {
					t.Errorf("error = %v, want it to say %q", err, want)
				}
			}
			if !errors.Is(err, vm.ErrLost) {
				t.Errorf("error = %v, want the command's own kept", err)
			}
		})
	}
}

// A VM whose data disk is gone has no cluster to keep.
func TestVMRestartAdviceWithoutTheDataDisk(t *testing.T) {
	f := newFakeHypervisor()
	newVMCluster(t, f, "c1")
	files := existingVM(t, "c1", recordedVM)
	if err := os.Remove(files.data); err != nil {
		t.Fatal(err)
	}
	got := vmRestartAdvice("c1")
	if !strings.Contains(got, "rooket down --delete-disks --name c1") || strings.Contains(got, "keep its cluster") {
		t.Errorf("advice = %q, want it to say the cluster is lost and how to start over", got)
	}
}

// A guest that powers off while it is waited for never answers.
func TestVMEnsureRunningEndsWhenTheVMPowersOff(t *testing.T) {
	for _, dial := range []func() error{
		func() error {
			_, err := vmEnsureRunning(context.Background(), io.Discard, "c1", vmSize{}, 5007)
			return err
		},
		func() error { _, err := dialRunningVM(context.Background(), io.Discard, "c1"); return err },
	} {
		f := newFakeHypervisor()
		newVMCluster(t, f, "c1")
		existingVM(t, "c1", recordedVM)
		f.setDomain("c1", vm.Running, true)
		vmWatchInterval = 5 * time.Millisecond
		f.dialing = func() { f.setDomain("c1", vm.ShutOff, true) }
		start := time.Now()
		err := dial()
		if err == nil || !strings.Contains(err.Error(), "run up again to start it") || strings.Contains(err.Error(), "destroy") {
			t.Errorf("a VM that powers off = %v, want an error saying that up starts it", err)
		}
		if took := time.Since(start); took > 10*time.Second {
			t.Errorf("noticed after %s", took)
		}
	}
}

func TestVMOff(t *testing.T) {
	for _, tt := range []struct {
		name  string
		kind  bool
		state vm.State
		fail  bool
		want  string
	}{
		{name: "running", state: vm.Running},
		{name: "off", state: vm.ShutOff, want: "run 'rooket up' to start it"},
		{name: "gone", state: vm.Absent, want: "run 'rooket up' to start it"},
		{name: "paused", state: vm.Paused, want: "resume rooket-c1"},
		{name: "libvirt does not say", state: vm.ShutOff, fail: true},
		{name: "a kind cluster", kind: true, state: vm.ShutOff},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f := newFakeHypervisor()
			if tt.kind {
				t.Setenv("HOME", t.TempDir())
				useFakeHypervisor(t, f)
			} else {
				newVMCluster(t, f, "c1")
			}
			if tt.state != vm.Absent {
				f.setDomain("c1", tt.state, true)
			}
			if tt.fail {
				f.fail = map[string]error{"state": errors.New("no libvirt")}
			}
			err := vmOff("c1")
			if (err != nil) != (tt.want != "") || err != nil && !strings.Contains(err.Error(), tt.want) {
				t.Errorf("vmOff = %v, want %q", err, tt.want)
			}
		})
	}
}

// kubectl alone says no more than that the connection was refused.
func TestCommandsSayTheVMIsOff(t *testing.T) {
	f := newFakeHypervisor()
	newVMCluster(t, f, "c1")
	existingVM(t, "c1", recordedVM)
	writeKubeconfig(t, "c1")
	f.setDomain("c1", vm.ShutOff, true)
	t.Setenv("ROOKET_NAME", "c1")
	t.Setenv("KUBECONFIG", "")
	bin := t.TempDir()
	for _, c := range []string{"kubectl", "helm"} {
		if err := os.WriteFile(filepath.Join(bin, c), []byte("#!/bin/sh\nexit 1\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", bin)
	for name, run := range map[string]func() error{
		"k":    func() error { return kubectlCmd.RunE(kubectlCmd, []string{"get", "nodes"}) },
		"helm": func() error { return helmCmd.RunE(helmCmd, []string{"list"}) },
		"deploy": func() error {
			keep(t, &deployName)
			deployName = "c1"
			_, _, _, err := deploySetup(deployCmd)
			return err
		},
		"wait": func() error { return waitForCluster("c1", time.Hour, io.Discard) },
		"load": func() error {
			if err := writeRegistryPort("c1", 5007); err != nil {
				return err
			}
			return loadCmd.RunE(loadCmd, []string{"localhost/x:1"})
		},
	} {
		if err := run(); err == nil || !strings.Contains(err.Error(), `the VM of cluster "c1" is`) {
			t.Errorf("%s = %v, want it to say that the VM is off", name, err)
		}
	}
}

// A guest that restarted by itself runs, with none of its cluster.
func TestCommandsSayTheClusterDoesNotAnswer(t *testing.T) {
	f := newFakeHypervisor()
	newVMCluster(t, f, "c1")
	existingVM(t, "c1", recordedVM)
	f.setDomain("c1", vm.Running, true)
	answers := vmNotServing("c1")
	vmAPIAnswers = func(port int) bool { return port != recordedVM.APIPort }
	silent := vmNotServing("c1")
	if answers != nil || silent == nil || !strings.Contains(silent.Error(), "run 'rooket up'") {
		t.Errorf("vmNotServing = %v when the API server answers and %v when it does not", answers, silent)
	}

	writeKubeconfig(t, "c1")
	t.Setenv("ROOKET_NAME", "c1")
	t.Setenv("KUBECONFIG", "")
	bin := t.TempDir()
	for _, c := range []string{"kubectl", "helm"} {
		writeFile(t, filepath.Join(bin, c), "#!/bin/sh\nexit 1\n")
		if err := os.Chmod(filepath.Join(bin, c), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", bin)
	for name, run := range map[string]func() error{
		"k":    func() error { return kubectlCmd.RunE(kubectlCmd, []string{"get", "nodes"}) },
		"helm": func() error { return helmCmd.RunE(helmCmd, []string{"list"}) },
	} {
		if err := run(); err == nil || err.Error() != silent.Error() {
			t.Errorf("%s = %v, want %v", name, err, silent)
		}
	}
	stubDeployHost(t, "c1", f)
	if err := writeMode("c1", modeVM); err != nil {
		t.Fatal(err)
	}
	if err := writeVMRecord("c1", recordedVM); err != nil {
		t.Fatal(err)
	}
	if err := runDeploy(t); err != nil {
		t.Errorf("deploy when the API server answers = %v", err)
	}
	vmAPIAnswers = func(int) bool { return false }
	if err := runDeploy(t); err == nil || err.Error() != silent.Error() {
		t.Errorf("deploy = %v, want %v", err, silent)
	}
	vmAPIAnswers = func(int) bool { return true }
	kc, err := kubeconfigPath("c1")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(kc); err != nil {
		t.Fatal(err)
	}
	if err := runDeploy(t); err == nil || !strings.Contains(err.Error(), "no kubeconfig for cluster") {
		t.Errorf("deploy without a kubeconfig = %v", err)
	}
}

func TestVMAPIAnswers(t *testing.T) {
	refuses := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusForbidden)
	}))
	defer refuses.Close()
	// What a VM's port forward does when nothing listens in the guest.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			c.Close()
		}
	}()
	if port := refuses.Listener.Addr().(*net.TCPAddr).Port; !vmAPIAnswers(port) {
		t.Error("an API server that refuses the request does not count as answering")
	}
	if vmAPIAnswers(ln.Addr().(*net.TCPAddr).Port) {
		t.Error("a connection closed without an answer counts as one")
	}
}

// Without its record a VM cannot be marked down, and the next up resumes it.
func TestVMStopSaysWhenDownIsNotRecorded(t *testing.T) {
	for _, tt := range []struct {
		record string
		warns  bool
	}{{"", true}, {"{", true}, {"kept", false}} {
		f := newFakeHypervisor()
		newVMCluster(t, f, "c1")
		existingVM(t, "c1", recordedVM)
		f.setDomain("c1", vm.ShutOff, true)
		dir, err := stateDirPath("c1")
		if err != nil {
			t.Fatal(err)
		}
		switch p := filepath.Join(dir, vmRecordFile); tt.record {
		case "":
			if err := os.Remove(p); err != nil {
				t.Fatal(err)
			}
		case "{":
			writeFile(t, p, "{")
		}
		var out bytes.Buffer
		if err := vmStop(t.Context(), &out, "c1"); err != nil {
			t.Fatal(err)
		}
		if warned := strings.Contains(out.String(), "cannot be recorded as down"); warned != tt.warns {
			t.Errorf("record %q: warned = %v, want %v\n%s", tt.record, warned, tt.warns, out.String())
		}
	}
}
