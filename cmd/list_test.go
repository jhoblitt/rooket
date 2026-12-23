package cmd

import (
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/jhoblitt/rooket/internal/vm"
)

// runList runs list and returns what it printed to stdout and to stderr.
func runList(t *testing.T) (stdout, stderr string) {
	t.Helper()
	var err error
	stdout = captureStdout(t, func() {
		stderr = captureStderr(t, func() { err = listCmd.RunE(listCmd, nil) })
	})
	if err != nil {
		t.Fatalf("list: %v\n%s", err, stderr)
	}
	return stdout, stderr
}

// liveColumns maps each row of list's table to its LIVE column.
func liveColumns(t *testing.T, out string) map[string]string {
	t.Helper()
	cols := map[string]string{}
	for i, line := range strings.Split(strings.TrimSpace(out), "\n") {
		if i == 0 {
			continue
		}
		f := strings.Fields(line)
		if len(f) != 4 {
			t.Fatalf("list row %q does not have four columns:\n%s", line, out)
		}
		cols[f[0]] = f[1]
	}
	return cols
}

// writeVirshStub puts a virsh beside the other stubs in log's directory that
// logs its invocation to log.
func writeVirshStub(t *testing.T, log string) {
	t.Helper()
	script := fmt.Sprintf("#!/bin/sh\nprintf 'virsh %%s\\n' \"$*\" >> %q\nexit 1\n", log)
	if err := os.WriteFile(filepath.Join(filepath.Dir(log), "virsh"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
}

func TestListShowsVM(t *testing.T) {
	f := newFakeHypervisor()
	newVMCluster(t, f, "v-running")
	stubDownHost(t, downHost{live: []string{"k1"}})
	if err := writeRegistryPort("k1", 5001); err != nil {
		t.Fatal(err)
	}
	for _, d := range []struct {
		name   string
		state  vm.State
		marked bool
	}{
		{"v-running", vm.Running, true},
		{"v-stopped", vm.ShutOff, true},
		{"v-paused", vm.Paused, true},
		// Not the cluster's VM, whatever its name.
		{"v-foreign", vm.Running, false},
	} {
		if err := writeMode(d.name, modeVM); err != nil {
			t.Fatal(err)
		}
		if err := recordDomain(d.name); err != nil {
			t.Fatal(err)
		}
		f.setDomain(d.name, d.state, d.marked)
	}

	out, stderr := runList(t)
	want := map[string]string{"k1": "podman", "v-running": "vm", "v-stopped": "-", "v-paused": "vm(paused)", "v-foreign": "-"}
	got := liveColumns(t, out)
	for name, live := range want {
		if got[name] != live {
			t.Errorf("list shows %s's LIVE as %q, want %q:\n%s", name, got[name], live, out)
		}
	}
	if len(got) != len(want) {
		t.Errorf("list shows rows %v, want %v", got, want)
	}
	if strings.Contains(stderr, "warning") {
		t.Errorf("list warned:\n%s\nwant a domain that is not rooket's skipped silently", stderr)
	}
}

// list shows a leftover, an entry in the record of rooket's domains for a
// cluster with no state dir, as vm while its domain runs and as - while it
// does not or is gone, with no state dir: prune removes each of these. A
// domain rooket did not create gets no row.
func TestListShowsLeftoverDomains(t *testing.T) {
	f := newFakeHypervisor()
	t.Setenv("HOME", t.TempDir())
	useFakeHypervisor(t, f)
	stubDownHost(t, downHost{live: []string{"k1"}})
	addLeftover(t, f, "left-running", vm.Running, true)
	addLeftover(t, f, "left-off", vm.ShutOff, true)
	addLeftover(t, f, "left-foreign", vm.Running, false)
	addLeftover(t, f, "left-gone", vm.Absent, false)

	out, _ := runList(t)
	rows := map[string][]string{}
	for i, line := range strings.Split(strings.TrimSpace(out), "\n") {
		if i > 0 {
			f := strings.Fields(line)
			rows[f[0]] = f[1:]
		}
	}
	want := map[string][]string{
		"k1":           {"podman", "-", "-"},
		"left-running": {"vm", "-", "-"},
		"left-off":     {"-", "-", "-"},
		"left-gone":    {"-", "-", "-"},
	}
	if !reflect.DeepEqual(rows, want) {
		t.Errorf("list shows rows %q, want %q:\n%s", rows, want, out)
	}
}

// A host that has never had a VM cluster runs nothing it did not run before,
// and its kind clusters' rows are what they always were. A cluster recorded as
// a VM cluster whose domain was never defined is not live, and libvirt is not
// asked about it.
func TestListDoesNotConsultLibvirtWithoutDomains(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	log := stubDownHost(t, downHost{live: []string{"k1"}})
	writeVirshStub(t, log)
	if err := writeRegistryPort("k1", 5001); err != nil {
		t.Fatal(err)
	}
	root, err := stateDirRoot()
	if err != nil {
		t.Fatal(err)
	}

	t.Run("kind clusters only", func(t *testing.T) {
		out, _ := runList(t)
		want := "NAME  LIVE    REGISTRY PORT  STATE DIR\n" +
			"k1    podman  5001           " + filepath.Join(root, "k1") + "\n"
		if out != want {
			t.Errorf("list printed\n%q\nwant\n%q", out, want)
		}
	})
	t.Run("a VM cluster with no domain", func(t *testing.T) {
		if err := writeMode("v1", modeVM); err != nil {
			t.Fatal(err)
		}
		out, _ := runList(t)
		if got := liveColumns(t, out); got["k1"] != "podman" || got["v1"] != "-" {
			t.Errorf("list shows LIVE %v, want k1 podman and v1 -:\n%s", got, out)
		}
	})
	if got := calls(t, log); strings.Contains(got, "virsh ") {
		t.Errorf("list ran virsh with no domain recorded:\n%s", got)
	}

	// The stub is the virsh list would run: once a domain is recorded, it is
	// asked, and its failure leaves only the VM cluster's liveness unknown.
	t.Run("a recorded domain", func(t *testing.T) {
		if err := recordDomain("v1"); err != nil {
			t.Fatal(err)
		}
		out, stderr := runList(t)
		if got := liveColumns(t, out); got["k1"] != "podman" || got["v1"] != "?" {
			t.Errorf("list shows LIVE %v, want k1 podman and v1 ?:\n%s", got, out)
		}
		if !strings.Contains(stderr, "could not ask libvirt") {
			t.Errorf("list warned\n%s\nwant a warning that libvirt could not be asked", stderr)
		}
		if got := calls(t, log); !strings.Contains(got, "virsh -c qemu:///session domstate rooket-v1") {
			t.Errorf("list ran\n%s\nwant virsh asked for rooket-v1's state", got)
		}
	})
}
