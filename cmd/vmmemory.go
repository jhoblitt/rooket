package cmd

import (
	"fmt"
	"io"

	"github.com/jhoblitt/rooket/internal/run"
	"github.com/jhoblitt/rooket/internal/vm"
)

// vmCheckMemory refuses to start the cluster's VM, sized at needMiB, when the
// host has less memory available than that once what the other running rooket
// VMs are sized for and do not yet hold is set aside: a guest fills its memory
// with page cache and never gives it back, so each comes to hold all of it.
// What cannot be read never stops the VM; it is warned about and left out.
// A refusal offers a smaller --vm-memory only when the VM's size is not
// already fixed by its record.
func vmCheckMemory(out io.Writer, name string, needMiB int, sizeFixed bool) error {
	available, err := hv.AvailableMiB()
	if err != nil {
		run.Fprintf(out, "warning: starting the VM without knowing whether the host has the memory for it: %v\n", err)
		return nil
	}
	free := available - otherVMsToComeMiB(out, name)
	if needMiB <= free {
		return nil
	}
	advice := "pass --vm-memory, or --vm-ignore-memory to start it anyway"
	if sizeFixed {
		advice = "stop another VM, or pass --vm-ignore-memory to start it anyway"
	}
	return fmt.Errorf("not enough memory to start the VM for cluster %q: it is sized at %d MiB and %d MiB is available "+
		"(after what other rooket VMs are sized for); %s", name, needMiB, max(free, 0), advice)
}

// otherVMsToComeMiB is the memory that the running VMs of rooket's clusters
// other than name are sized for and do not yet hold. A domain in the record
// of rooket's domains counts only when its cluster has a VM record, which an
// image build's throwaway domain does not, and it is running and rooket's.
func otherVMsToComeMiB(out io.Writer, name string) int {
	clusters, err := recordedDomains()
	if err != nil {
		run.Fprintf(out, "warning: not counting the memory other rooket VMs are sized for: %v\n", err)
		return 0
	}
	var sum int
	for _, c := range clusters {
		if c == name {
			continue
		}
		r, ok := readVMRecord(c)
		if !ok {
			continue
		}
		toCome, err := vmToComeMiB(c, r.MemoryMiB)
		if err != nil {
			run.Fprintf(out, "warning: not counting the memory of the VM of cluster %q: %v\n", c, err)
			continue
		}
		sum += toCome
	}
	return sum
}

// vmToComeMiB is how much of its sizeMiB the cluster's VM does not yet hold:
// 0 when it is not running, or not rooket's.
func vmToComeMiB(cluster string, sizeMiB int) (int, error) {
	// Read quietly: these are asked of every other VM on each start.
	state, err := hv.State(io.Discard, cluster)
	if err != nil || state != vm.Running {
		return 0, err
	}
	marked, err := hv.Marked(io.Discard, cluster)
	if err != nil || !marked {
		return 0, err
	}
	resident, err := hv.ResidentMiB(io.Discard, cluster)
	if err != nil {
		return 0, err
	}
	return max(0, sizeMiB-resident), nil
}
