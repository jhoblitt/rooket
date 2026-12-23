package cmd

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"time"

	"github.com/jhoblitt/rooket/internal/lockowner"
)

// vmRecordFile names a VM cluster's vmRecord in its state directory.
const vmRecordFile = "vm.json"

// vmRecord is vm.json in the cluster's state directory.
type vmRecord struct {
	MemoryMiB  int    `json:"memoryMiB"`
	VCPUs      int    `json:"vcpus"`
	DataDiskGB int    `json:"dataDiskGB"`
	SSHPort    int    `json:"sshPort"`
	APIPort    int    `json:"apiPort"`
	Image      string `json:"image"` // the prepared image the root disk overlays
	// ImageID is what tells Image from another build of it by the same name
	// (see hypervisor.ImageID); empty in a record written before it existed.
	ImageID string `json:"imageID,omitempty"`
	Down    bool   `json:"down"` // the cluster was taken down and its remains are not yet cleaned
	// NeverLoggedIn is set only by the run that creates the VM's root disk,
	// and cleared once the host has logged in to the VM and found the guest
	// fit for use. A VM it marks holds nothing. A record without it, such as
	// one written before it existed, or one rewritten over disks that were
	// already there, says nothing either way.
	NeverLoggedIn bool `json:"neverLoggedIn,omitempty"`
}

// readVMRecord returns a cluster's vmRecord. A kind cluster has none, and an
// unreadable record reads as none: what must not take one for the other uses
// loadVMRecord.
func readVMRecord(name string) (vmRecord, bool) {
	r, ok, _ := loadVMRecord(name)
	return r, ok
}

// loadVMRecord returns a cluster's vmRecord, and whether it has one. A record
// that exists but cannot be read is an error naming its file.
func loadVMRecord(name string) (vmRecord, bool, error) {
	dir, err := stateDirPath(name)
	if err != nil {
		return vmRecord{}, false, err
	}
	path := filepath.Join(dir, vmRecordFile)
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return vmRecord{}, false, nil
	}
	if err != nil {
		return vmRecord{}, false, fmt.Errorf("read the VM record %s: %w", path, err)
	}
	var r vmRecord
	if err := json.Unmarshal(data, &r); err != nil {
		return vmRecord{}, false, fmt.Errorf("read the VM record %s: %w", path, err)
	}
	return r, true, nil
}

// usableVMRecord is loadVMRecord for a command that would bring the cluster's
// VM up, which refuses a record that cannot be read rather than take it for
// none: written over, it would lose the VM's size and the image its root disk
// overlays.
func usableVMRecord(name string) (vmRecord, error) {
	r, _, err := loadVMRecord(name)
	if err != nil {
		return vmRecord{}, fmt.Errorf("%w: repair it, or delete that file and run 'rooket up' again with the --vm-memory and --vm-cpus the VM of cluster %q had, which keeps the cluster",
			err, name)
	}
	return r, nil
}

// writeVMRecord records a cluster's vmRecord atomically.
func writeVMRecord(name string, r vmRecord) error {
	dir, err := ensureStateDir(name)
	if err != nil {
		return err
	}
	data, err := json.MarshalIndent(r, "", "  ")
	if err != nil {
		return err
	}
	if err := writeFileAtomic(filepath.Join(dir, vmRecordFile), append(data, '\n'), 0o644); err != nil {
		return fmt.Errorf("record the VM: %w", err)
	}
	return nil
}

// Where the search for a VM's forwarded host ports starts.
const (
	vmSSHPortStart = 2201
	vmAPIPortStart = 26401
)

// reserveVMPorts gives the cluster an SSH and an API port, keeping recorded
// ones that are still free, and records them before the allocation lock is let
// go, as reserveRegistryPort does, so that no other cluster can be handed them.
// The VM must not be running: its network process holds the ports it
// forwards, which would then read as taken and be replaced by ports it does
// not forward.
//
// The VM forwards these with the cluster's registry port, so none of the three
// may be the same number.
func reserveVMPorts(name string) (ssh, api int, err error) {
	release, err := LockPorts()
	if err != nil {
		return 0, 0, err
	}
	defer release()

	r, _, err := loadVMRecord(name)
	if err != nil {
		return 0, 0, err
	}
	taken := recordedPorts(name)
	var own []int
	if p := readRegistryPort(name); p != 0 {
		own = append(own, p)
	}
	usable := func(p int) bool {
		if p == 0 || slices.Contains(own, p) {
			return false
		}
		if _, ok := taken[p]; ok {
			return false
		}
		return portProbe(p)
	}
	if !usable(r.SSHPort) {
		if r.SSHPort, err = freePortAvoiding(name, vmSSHPortStart, own); err != nil {
			return 0, 0, err
		}
	}
	own = append(own, r.SSHPort)
	if !usable(r.APIPort) {
		if r.APIPort, err = freePortAvoiding(name, vmAPIPortStart, own); err != nil {
			return 0, 0, err
		}
	}
	if err := writeVMRecord(name, r); err != nil {
		return 0, 0, err
	}
	return r.SSHPort, r.APIPort, nil
}

// freePortAvoiding is freePortFor that also passes over the ports in avoid,
// which are the cluster's own and so not in what freePortFor excludes.
func freePortAvoiding(name string, start int, avoid []int) (int, error) {
	for from := start; ; {
		p, err := freePortFor(name, from)
		if err != nil {
			return 0, err
		}
		if !slices.Contains(avoid, p) {
			return p, nil
		}
		from = p + 1
	}
}

// The host-wide record of the libvirt domains rooket has defined, and its
// lock. They sit in the state root, not in any cluster's state directory,
// because prune removes those: a domain whose directory was removed could
// otherwise never be found again. The leading dot keeps both out of
// stateDirNames and away from any cluster's "<name>.lock".
const (
	domainsFile = ".vm-domains.json"
	domainsLock = ".vm-domains.lock"
)

// domainsLockWait bounds the wait for the record's lock, which is held only
// for a read and a write of a small file. Two commands defining domains at
// once is the case the lock exists for, so one waits for the other.
const domainsLockWait = 30 * time.Second

// domainsRecord is the content of domainsFile.
type domainsRecord struct {
	Clusters []string `json:"clusters"`
}

// recordDomain adds the domain of cluster to the record. It is called before
// the domain is defined, so a crash between the two leaves an entry with no
// domain rather than a domain no entry names.
func recordDomain(cluster string) error {
	if err := validateClusterName(cluster); err != nil {
		return err
	}
	return updateDomains(func(names []string) []string {
		if slices.Contains(names, cluster) {
			return names
		}
		return append(names, cluster)
	})
}

// forgetDomain removes the domain of cluster from the record.
func forgetDomain(cluster string) error {
	return updateDomains(func(names []string) []string {
		return slices.DeleteFunc(names, func(n string) bool { return n == cluster })
	})
}

// recordedDomains lists the clusters whose domains the record holds, sorted.
// It is empty when the record does not exist.
func recordedDomains() ([]string, error) {
	root, err := stateDirRoot()
	if err != nil {
		return nil, err
	}
	return readDomains(filepath.Join(root, domainsFile))
}

func readDomains(path string) ([]string, error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read the record of rooket's VMs: %w", err)
	}
	var rec domainsRecord
	if err := json.Unmarshal(data, &rec); err != nil {
		return nil, fmt.Errorf("read the record of rooket's VMs at %s: %w", path, err)
	}
	slices.Sort(rec.Clusters)
	return rec.Clusters, nil
}

// updateDomains rewrites the record with change applied, under its lock. A
// record that cannot be read is left as it is.
func updateDomains(change func([]string) []string) error {
	root, err := stateDirRoot()
	if err != nil {
		return err
	}
	if err := os.MkdirAll(root, 0o755); err != nil {
		return fmt.Errorf("create the rooket state directory: %w", err)
	}
	lockPath := filepath.Join(root, domainsLock)
	f, err := acquireFlock(lockPath, domainsLockWait)
	if err != nil {
		if errors.Is(err, errLockBusy) {
			return fmt.Errorf("another rooket has been updating the record of rooket's VMs for over %s%s; "+
				"if it is wedged, kill it and retry", domainsLockWait, lockowner.At(lockPath))
		}
		return fmt.Errorf("lock the record of rooket's VMs: %w", err)
	}
	lockowner.Write(f)
	defer f.Close()

	path := filepath.Join(root, domainsFile)
	names, err := readDomains(path)
	if err != nil {
		return err
	}
	names = change(names)
	slices.Sort(names)
	data, err := json.MarshalIndent(domainsRecord{Clusters: names}, "", "  ")
	if err != nil {
		return err
	}
	if err := writeFileAtomic(path, append(data, '\n'), 0o644); err != nil {
		return fmt.Errorf("record rooket's VMs: %w", err)
	}
	return nil
}
