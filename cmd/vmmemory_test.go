package cmd

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"testing"

	"github.com/jhoblitt/rooket/internal/vm"
)

// otherVM gives the host the VM of another rooket cluster, name, sized at
// memoryMiB: its record, its entry in the record of rooket's domains, and,
// unless state is vm.Absent, its domain, carrying rooket's marker or not.
func otherVM(t *testing.T, f *fakeHypervisor, name string, memoryMiB int, state vm.State, marked bool) {
	t.Helper()
	if err := writeMode(name, modeVM); err != nil {
		t.Fatal(err)
	}
	if err := writeVMRecord(name, vmRecord{MemoryMiB: memoryMiB, VCPUs: 8, DataDiskGB: 100}); err != nil {
		t.Fatal(err)
	}
	if err := recordDomain(name); err != nil {
		t.Fatal(err)
	}
	if state != vm.Absent {
		f.setDomain(name, state, marked)
	}
}

// warnings returns the lines of out that warn.
func warnings(out string) []string {
	var w []string
	for line := range strings.Lines(out) {
		if strings.Contains(line, "warning:") {
			w = append(w, line)
		}
	}
	return w
}

// A guest fills its memory with page cache and never gives it back, so a VM
// the host has not the memory for would have the host swap. A new VM is
// refused before anything of it is recorded or made, so that the same up with
// a smaller --vm-memory, as the refusal advises, is not refused as a change of
// a recorded size.
func TestVMEnsureRunningRefusesNewVMWithoutMemory(t *testing.T) {
	const refusal = `not enough memory to start the VM for cluster "c1": it is sized at 24576 MiB and 20000 MiB is available ` +
		`(after what other rooket VMs are sized for); pass --vm-memory, or --vm-ignore-memory to start it anyway`
	f := newFakeHypervisor()
	newVMCluster(t, f, "c1")
	f.availableMiB = 20000
	f.guest = healthyGuest(t)

	_, err := vmEnsureRunning(t.Context(), io.Discard, "c1", vmSize{MemoryMiB: 24576}, 5007)
	if err == nil || err.Error() != refusal {
		t.Fatalf("vmEnsureRunning = %v, want %q", err, refusal)
	}
	requireNoCalls(t, f, "prepared", "overlay", "disk", "define", "start", "dial")
	if r, ok := readVMRecord("c1"); ok {
		t.Errorf("vm.json = %+v, want none for a VM that was refused", r)
	}
	if names, _ := recordedDomains(); len(names) != 0 {
		t.Errorf("the record of rooket's VMs holds %q, want it empty", names)
	}
	if dir := vmFilesOf(t, "c1").dir; dirExists(t, dir) {
		t.Errorf("%s exists, want nothing made for a VM that was refused", dir)
	}

	if _, err := vmEnsureRunning(t.Context(), io.Discard, "c1", vmSize{MemoryMiB: 20000}, 5007); err != nil {
		t.Fatalf("vmEnsureRunning with a size that fits: %v", err)
	}
	if r := readVMRecordOK(t, "c1"); r.MemoryMiB != 20000 {
		t.Errorf("vm.json records %d MiB, want the 20000 asked for", r.MemoryMiB)
	}
	if len(f.defined) != 1 || f.defined[0].MemoryMiB != 20000 {
		t.Errorf("defined %+v, want one VM of 20000 MiB", f.defined)
	}
}

// Building the image can take minutes, in which another VM can take the memory
// that was there when up began. The VM must then not start, nor have a disk,
// which would fix the size the refusal advises to change.
func TestVMEnsureRunningChecksMemoryAgainAfterTheImageBuild(t *testing.T) {
	f := newFakeHypervisor()
	newVMCluster(t, f, "c1")
	f.guest = healthyGuest(t)
	f.hook = func(call string) {
		if call == "prepared" {
			f.availableMiB = 10000
		}
	}
	_, err := vmEnsureRunning(t.Context(), io.Discard, "c1", vmSize{}, 5007)
	if err == nil || !strings.Contains(err.Error(), "pass --vm-memory") {
		t.Fatalf("vmEnsureRunning = %v, want the VM refused for want of memory, suggesting --vm-memory", err)
	}
	requireNoCalls(t, f, "overlay", "disk", "define", "start", "dial")

	if _, err := vmEnsureRunning(t.Context(), io.Discard, "c1", vmSize{MemoryMiB: 8192}, 5007); err != nil {
		t.Fatalf("vmEnsureRunning with a size that fits: %v", err)
	}
}

// A VM that exists keeps its size, so a refusal to start it offers only what
// can help. It is refused before it is defined again or started, changing
// nothing.
func TestVMEnsureRunningRefusesVMWithoutMemory(t *testing.T) {
	const refusal = `not enough memory to start the VM for cluster "c1": it is sized at 16384 MiB and 8192 MiB is available ` +
		`(after what other rooket VMs are sized for); stop another VM, or pass --vm-ignore-memory to start it anyway`
	tests := []struct {
		name  string
		state vm.State
	}{
		{name: "stopped", state: vm.ShutOff},
		// Its disks and record are kept, so its size is fixed all the same.
		{name: "its domain removed by hand", state: vm.Absent},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newFakeHypervisor()
			newVMCluster(t, f, "c1")
			files := existingVM(t, "c1", recordedVM)
			f.setDomain("c1", tt.state, true)
			f.availableMiB = 8192
			f.guest = healthyGuest(t)

			_, err := vmEnsureRunning(t.Context(), io.Discard, "c1", vmSize{}, 5007)
			if err == nil || err.Error() != refusal {
				t.Fatalf("vmEnsureRunning = %v, want %q", err, refusal)
			}
			requireNoCalls(t, f, "define", "start", "dial", "prepared", "overlay", "disk")
			if got := readVMRecordOK(t, "c1"); got != recordedVM {
				t.Errorf("vm.json = %+v, want it unchanged at %+v", got, recordedVM)
			}
			requireKept(t, files)
		})
	}
}

// What another running rooket VM is sized for and does not yet hold is
// counted as taken, since its guest will come to fill it. Only the running VMs
// of rooket's clusters count; one whose state or size cannot be read is
// warned about and left out, never a reason to refuse.
func TestVMEnsureRunningCountsOtherVMs(t *testing.T) {
	tests := []struct {
		name      string
		available int
		refusal   string // empty when the VM starts
	}{
		// c1 needs 16384, and c2 has 16384 - 4096 still to take.
		{name: "enough for both", available: 28672},
		{
			name: "a MiB short", available: 28671,
			refusal: `not enough memory to start the VM for cluster "c1": it is sized at 16384 MiB and 16383 MiB is available ` +
				`(after what other rooket VMs are sized for); pass --vm-memory, or --vm-ignore-memory to start it anyway`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newFakeHypervisor()
			newVMCluster(t, f, "c1")
			f.guest = healthyGuest(t)
			f.availableMiB = tt.available
			otherVM(t, f, "c2", 16384, vm.Running, true)
			otherVM(t, f, "c3", 16384, vm.ShutOff, true)
			otherVM(t, f, "c4", 16384, vm.Running, false)
			otherVM(t, f, "c5", 16384, vm.Running, true)
			otherVM(t, f, "c6", 16384, vm.Running, true)
			otherVM(t, f, "c7", 16384, vm.Absent, false)
			// An image build's throwaway domain is recorded, and has no VM
			// record.
			if err := recordDomain("bake-42"); err != nil {
				t.Fatal(err)
			}
			f.setDomain("bake-42", vm.Running, true)
			f.residentMiB = map[string]int{"c2": 4096}
			f.fail = map[string]error{
				"state c5":    errors.New("reading the state of rooket-c5: exit status 1"),
				"resident c6": errors.New("reading the memory statistics of rooket-c6: exit status 1"),
			}

			var out bytes.Buffer
			_, err := vmEnsureRunning(t.Context(), &out, "c1", vmSize{}, 5007)
			if tt.refusal == "" {
				if err != nil {
					t.Fatalf("vmEnsureRunning: %v\n%s", err, out.String())
				}
			} else if err == nil || err.Error() != tt.refusal {
				t.Fatalf("vmEnsureRunning = %v, want %q", err, tt.refusal)
			}
			want := []string{"available", "resident c2", "resident c6"}
			if tt.refusal == "" {
				want = append(want, want...) // checked again once the image is ready
			}
			if got := f.memoryReadings(); !slices.Equal(got, want) {
				t.Errorf("memory readings = %q, want %q", got, want)
			}
			w := warnings(out.String())
			if len(w) != 2 || !strings.Contains(w[0], "rooket-c5: exit status 1") || !strings.Contains(w[1], "rooket-c6: exit status 1") {
				t.Errorf("warned %q, want one line each for c5 and c6 with their causes", w)
			}
		})
	}
}

func TestVMEnsureRunningIgnoreMemory(t *testing.T) {
	for _, existing := range []bool{false, true} {
		t.Run(fmt.Sprintf("existing VM %v", existing), func(t *testing.T) {
			f := newFakeHypervisor()
			newVMCluster(t, f, "c1")
			if existing {
				existingVM(t, "c1", recordedVM)
				f.setDomain("c1", vm.ShutOff, true)
			}
			f.guest = healthyGuest(t)
			f.availableMiB = 0

			if _, err := vmEnsureRunning(t.Context(), io.Discard, "c1", vmSize{IgnoreMemory: true}, 5007); err != nil {
				t.Fatalf("vmEnsureRunning with --vm-ignore-memory: %v", err)
			}
			if !slices.Contains(f.log(), "start c1") {
				t.Errorf("hypervisor calls = %q, want the VM started", f.log())
			}
			if got := f.memoryReadings(); len(got) != 0 {
				t.Errorf("memory readings = %q, want none with --vm-ignore-memory", got)
			}
		})
	}
}

// The memory check stops only a VM it is about to start, and only for want of
// memory: a running VM is not asked about, and a host whose available memory
// cannot be read starts the VM with a warning.
func TestVMEnsureRunningSkipsMemoryCheck(t *testing.T) {
	tests := []struct {
		name         string
		state        vm.State
		availableErr error
		wantReadings []string
		wantWarned   bool
	}{
		{name: "a running VM", state: vm.Running},
		{
			name: "available memory unreadable", state: vm.ShutOff,
			availableErr: errors.New("reading the host's available memory: open /proc/meminfo: permission denied"),
			wantReadings: []string{"available"}, wantWarned: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newFakeHypervisor()
			newVMCluster(t, f, "c1")
			existingVM(t, "c1", recordedVM)
			f.setDomain("c1", tt.state, true)
			f.guest = healthyGuest(t)
			f.availableMiB = 0
			f.fail = map[string]error{"available": tt.availableErr}

			var out bytes.Buffer
			if _, err := vmEnsureRunning(t.Context(), &out, "c1", vmSize{}, 5007); err != nil {
				t.Fatalf("vmEnsureRunning: %v\n%s", err, out.String())
			}
			if got := f.memoryReadings(); !slices.Equal(got, tt.wantReadings) {
				t.Errorf("memory readings = %q, want %q", got, tt.wantReadings)
			}
			w := warnings(out.String())
			if warned := len(w) == 1 && strings.Contains(w[0], "permission denied"); warned != tt.wantWarned || len(w) > 1 {
				t.Errorf("warned %q, want one line with the cause = %v", w, tt.wantWarned)
			}
		})
	}
}
