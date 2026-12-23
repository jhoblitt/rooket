package cmd

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestVMRecordRoundTrip(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	want := vmRecord{
		MemoryMiB: 16384, VCPUs: 8, DataDiskGB: 100, SSHPort: 2201, APIPort: 26401,
		Image: "/home/u/.cache/rooket/vm/prepared-abc.qcow2", Down: true, NeverLoggedIn: true,
	}
	if err := writeVMRecord("alpha", want); err != nil {
		t.Fatalf("writeVMRecord: %v", err)
	}
	got, ok := readVMRecord("alpha")
	if !ok {
		t.Fatal("readVMRecord found no record after writeVMRecord")
	}
	if got != want {
		t.Errorf("readVMRecord = %+v, want %+v", got, want)
	}
}

// neverLoggedIn is on disk only while it is set, so that a record without it,
// such as one written before it existed, reads as a VM that may hold a
// cluster.
func TestVMRecordNeverLoggedInOnDisk(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	dir, err := ensureStateDir("alpha")
	if err != nil {
		t.Fatal(err)
	}
	for _, set := range []bool{true, false} {
		if err := writeVMRecord("alpha", vmRecord{MemoryMiB: 16384, NeverLoggedIn: set}); err != nil {
			t.Fatal(err)
		}
		data, err := os.ReadFile(filepath.Join(dir, vmRecordFile))
		if err != nil {
			t.Fatal(err)
		}
		if has := bytes.Contains(data, []byte(`"neverLoggedIn": true`)); has != set {
			t.Errorf("vm.json with the mark %v holds %s", set, data)
		}
		if !set && bytes.Contains(data, []byte("neverLoggedIn")) {
			t.Errorf("vm.json without the mark holds %s", data)
		}
	}
}

func TestVMRecordAbsent(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	if _, err := ensureStateDir("alpha"); err != nil {
		t.Fatal(err)
	}
	if r, ok := readVMRecord("alpha"); ok {
		t.Errorf("readVMRecord of a kind cluster = %+v, true; want no record", r)
	}
}

// A record that is absent is told from one that cannot be read, which names
// its file.
func TestLoadVMRecord(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	dir, err := ensureStateDir("alpha")
	if err != nil {
		t.Fatal(err)
	}
	if r, ok, err := loadVMRecord("alpha"); ok || err != nil {
		t.Errorf("loadVMRecord with no vm.json = %+v, %v, %v; want no record and no error", r, ok, err)
	}
	path := filepath.Join(dir, vmRecordFile)
	writeFile(t, path, "{")
	if _, ok, err := loadVMRecord("alpha"); ok || err == nil || !strings.Contains(err.Error(), path) {
		t.Errorf("loadVMRecord with an unreadable vm.json = %v, %v; want an error naming %s", ok, err, path)
	}
}

// A VM record that cannot be read holds what the VM was made with, its size
// and its image, so reserving ports refuses it rather than writing a new one
// over it.
func TestReserveVMPortsKeepsAnUnreadableRecord(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	allPortsBindable(t)
	dir, err := ensureStateDir("beta")
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, vmRecordFile)
	writeFile(t, path, "{")

	if ssh, api, err := reserveVMPorts("beta"); err == nil {
		t.Fatalf("reserveVMPorts over an unreadable vm.json = %d, %d; want an error", ssh, api)
	}
	if got, err := os.ReadFile(path); err != nil || string(got) != "{" {
		t.Errorf("vm.json holds %q (%v), want it left as it was", got, err)
	}
}

// recordVMPorts plants a cluster's vm.json with the ports a previous run
// reserved.
func recordVMPorts(t *testing.T, cluster string, ssh, api int) {
	t.Helper()
	if err := writeVMRecord(cluster, vmRecord{MemoryMiB: 16384, VCPUs: 8, DataDiskGB: 100, SSHPort: ssh, APIPort: api}); err != nil {
		t.Fatalf("writeVMRecord(%s): %v", cluster, err)
	}
}

func reserveVMPortsOK(t *testing.T, cluster string) (ssh, api int) {
	t.Helper()
	ssh, api, err := reserveVMPorts(cluster)
	if err != nil {
		t.Fatalf("reserveVMPorts(%s): %v", cluster, err)
	}
	return ssh, api
}

func TestReserveVMPortsAvoidsOtherClusters(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	allPortsBindable(t)
	recordVMPorts(t, "alpha", 2201, 26401)

	ssh, api := reserveVMPortsOK(t, "beta")
	if ssh != 2202 || api != 26402 {
		t.Errorf("reserveVMPorts = %d, %d; want 2202, 26402", ssh, api)
	}
	// The reservation is what keeps the next cluster off these ports, so it
	// must be recorded before the allocation lock is let go.
	if r, _ := readVMRecord("beta"); r.SSHPort != 2202 || r.APIPort != 26402 {
		t.Errorf("vm.json records %d, %d; want 2202, 26402", r.SSHPort, r.APIPort)
	}
}

func TestReserveVMPortsKeepsRecordedWhenFree(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	allPortsBindable(t)
	recordVMPorts(t, "beta", 2207, 26409)

	if ssh, api := reserveVMPortsOK(t, "beta"); ssh != 2207 || api != 26409 {
		t.Errorf("reserveVMPorts = %d, %d; want the recorded 2207, 26409", ssh, api)
	}
	if r, _ := readVMRecord("beta"); r.MemoryMiB != 16384 || r.VCPUs != 8 || r.DataDiskGB != 100 {
		t.Errorf("reserving ports changed the VM's recorded size: %+v", r)
	}
}

func TestReserveVMPortsReplacesTaken(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	keep(t, &portProbe)
	portProbe = func(p int) bool { return p != 2207 }
	recordVMPorts(t, "beta", 2207, 26409)

	ssh, api := reserveVMPortsOK(t, "beta")
	if ssh != 2201 || api != 26409 {
		t.Errorf("reserveVMPorts = %d, %d; want 2201 in place of the taken 2207, and 26409 kept", ssh, api)
	}
	if r, _ := readVMRecord("beta"); r.SSHPort != 2201 {
		t.Errorf("vm.json still records SSH port %d", r.SSHPort)
	}
}

// The VM forwards its SSH, API and registry ports together, so no two of them
// may be the same number.
func TestReserveVMPortsNeverReusesTheClustersOwnPorts(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	allPortsBindable(t)
	recordPort(t, "beta", 2201)

	if ssh, _ := reserveVMPortsOK(t, "beta"); ssh == 2201 {
		t.Errorf("SSH port %d is the cluster's own registry port", ssh)
	}

	t.Setenv("HOME", t.TempDir())
	recordVMPorts(t, "beta", 26401, 0)
	if ssh, api := reserveVMPortsOK(t, "beta"); ssh != 26401 || api == ssh {
		t.Errorf("reserveVMPorts = %d, %d; want the recorded SSH port kept and a different API port", ssh, api)
	}
}

// A recorded port is dropped, though nothing holds it now, when it is the
// cluster's own registry port or another cluster's.
func TestReserveVMPortsReplacesARecordedPortThatIsSpokenFor(t *testing.T) {
	t.Run("the cluster's registry port", func(t *testing.T) {
		t.Setenv("HOME", t.TempDir())
		allPortsBindable(t)
		recordPort(t, "beta", 2207)
		recordVMPorts(t, "beta", 2207, 26409)
		if ssh, api := reserveVMPortsOK(t, "beta"); ssh != 2201 || api != 26409 {
			t.Errorf("reserveVMPorts = %d, %d; want 2201, 26409", ssh, api)
		}
	})
	t.Run("another cluster's ports", func(t *testing.T) {
		t.Setenv("HOME", t.TempDir())
		allPortsBindable(t)
		recordVMPorts(t, "alpha", 2207, 26409)
		recordVMPorts(t, "beta", 2207, 26409)
		if ssh, api := reserveVMPortsOK(t, "beta"); ssh != 2201 || api != 26401 {
			t.Errorf("reserveVMPorts = %d, %d; want 2201, 26401", ssh, api)
		}
	})
}

func TestRecordedPortsIncludesVMPorts(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	recordPort(t, "alpha", 5001)
	recordVMPorts(t, "alpha", 2201, 26401)

	taken := recordedPorts("beta")
	for _, p := range []int{5001, 2201, 26401} {
		if taken[p] != "alpha" {
			t.Errorf("recordedPorts[%d] = %q, want alpha", p, taken[p])
		}
	}
	if own := recordedPorts("alpha"); len(own) != 0 {
		t.Errorf("recordedPorts(alpha) = %v, want none of alpha's own ports", own)
	}
}

func TestDomainRecord(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	if got, err := recordedDomains(); err != nil || len(got) != 0 {
		t.Fatalf("recordedDomains before any record = %v, %v; want empty", got, err)
	}
	for _, c := range []string{"beta", "alpha", "beta"} {
		if err := recordDomain(c); err != nil {
			t.Fatalf("recordDomain(%s): %v", c, err)
		}
	}
	if got, err := recordedDomains(); err != nil || !slices.Equal(got, []string{"alpha", "beta"}) {
		t.Errorf("recordedDomains = %v, %v; want [alpha beta]", got, err)
	}
	if err := forgetDomain("alpha"); err != nil {
		t.Fatalf("forgetDomain: %v", err)
	}
	if got, err := recordedDomains(); err != nil || !slices.Equal(got, []string{"beta"}) {
		t.Errorf("recordedDomains after forgetting alpha = %v, %v; want [beta]", got, err)
	}
}

// A record that cannot be read must not be replaced: every domain it lists
// would then be one prune can no longer find.
func TestDomainRecordKeepsAnUnreadableRecord(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	root, err := stateDirRoot()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(root, 0o755); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(root, ".vm-domains.json")
	garbage := []byte("{not json")
	if err := os.WriteFile(path, garbage, 0o644); err != nil {
		t.Fatal(err)
	}

	if err := recordDomain("alpha"); err == nil {
		t.Error("recordDomain over an unreadable record succeeded")
	}
	if _, err := recordedDomains(); err == nil {
		t.Error("recordedDomains of an unreadable record succeeded")
	}
	if got, _ := os.ReadFile(path); !bytes.Equal(got, garbage) {
		t.Errorf("the unreadable record was replaced with %q", got)
	}
}

// domainsHelperEnv makes a re-exec of this test binary act as a rooket
// recording domains, each named with the variable's value as a prefix.
const domainsHelperEnv = "ROOKET_TEST_DOMAINS_HELPER"

// Two commands may record domains at the same moment; neither may lose the
// other's entries.
func TestDomainRecordConcurrent(t *testing.T) {
	const perProcess = 20
	if prefix := os.Getenv(domainsHelperEnv); prefix != "" {
		for i := range perProcess {
			if err := recordDomain(fmt.Sprintf("%s-%d", prefix, i)); err != nil {
				fmt.Fprintln(os.Stderr, err)
				os.Exit(1)
			}
		}
		return
	}

	home := t.TempDir()
	var children []*exec.Cmd
	var outputs []*bytes.Buffer
	for _, prefix := range []string{"p", "q"} {
		c := exec.Command(os.Args[0], "-test.run=^TestDomainRecordConcurrent$")
		c.Env = append(os.Environ(), domainsHelperEnv+"="+prefix, "HOME="+home)
		var out bytes.Buffer
		c.Stdout, c.Stderr = &out, &out
		children, outputs = append(children, c), append(outputs, &out)
	}
	for i, c := range children {
		if err := c.Start(); err != nil {
			t.Fatalf("start child %d: %v", i, err)
		}
	}
	for i, c := range children {
		if err := c.Wait(); err != nil {
			t.Fatalf("child %d: %v\n%s", i, err, outputs[i])
		}
	}

	t.Setenv("HOME", home)
	got, err := recordedDomains()
	if err != nil {
		t.Fatalf("recordedDomains: %v", err)
	}
	if len(got) != 2*perProcess {
		t.Errorf("recordedDomains lists %d domains, want %d: %v", len(got), 2*perProcess, got)
	}
}
