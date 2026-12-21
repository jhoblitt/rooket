package cmd

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/spf13/cobra"
)

// clusterMode is which side of the VM boundary a cluster lives on. It is
// decided once, when the cluster begins, and every later command follows it.
type clusterMode string

const (
	modeKind clusterMode = "kind"
	modeVM   clusterMode = "vm"
)

// modeFile names the record of a cluster's mode in its state directory. Only a
// VM cluster has one: every cluster made before VM mode existed has none, and
// must go on reading as the kind cluster it is.
const modeFile = "mode"

// recordedMode is modeVM when the cluster's state directory says it is a VM
// cluster's: its mode record says vm, or it holds a VM's files (see
// holdsVMFiles). Only a VM cluster's state directory holds those, and only
// once its mode is recorded, so they show a VM cluster whose mode record was
// lost or cannot be read for what it is, and every command takes the VM path
// for it. Anything else is modeKind.
func recordedMode(name string) clusterMode {
	dir, err := stateDirPath(name)
	if err != nil {
		return modeKind
	}
	if data, err := os.ReadFile(filepath.Join(dir, modeFile)); err == nil &&
		clusterMode(strings.TrimSpace(string(data))) == modeVM {
		return modeVM
	}
	if holds, err := holdsVMFiles(dir); err == nil && holds {
		return modeVM
	}
	return modeKind
}

// holdsVMFiles reports whether the state directory dir holds a VM's files: its
// record, or the directory of its disks (vmFilesFor's).
func holdsVMFiles(dir string) (bool, error) {
	if _, err := os.Lstat(filepath.Join(dir, vmRecordFile)); err == nil {
		return true, nil
	} else if !errors.Is(err, fs.ErrNotExist) {
		return false, err
	}
	fi, err := os.Lstat(filepath.Join(dir, "vm"))
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return fi.IsDir(), nil
}

// isVM reports whether the cluster is a VM cluster, as recordedMode tells.
func isVM(name string) bool { return recordedMode(name) == modeVM }

// writeMode records that a cluster is of mode m, which only a VM cluster's
// state directory records: a kind cluster's mode is the absence of a record,
// as it is for every cluster made before VM mode.
func writeMode(name string, m clusterMode) error {
	return writeModeFrom(name, m, enclosingClone("."))
}

// writeModeFrom is writeMode for a cluster built from clone. The mode is the
// first thing written to a new state directory, the clone's record included:
// with anything else in it, one without a mode is a kind cluster's.
func writeModeFrom(name string, m clusterMode, clone string) error {
	if m != modeVM {
		return fmt.Errorf("only a VM cluster's mode is recorded, not %q", m)
	}
	dir, err := stateDirPath(name)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("create state dir: %w", err)
	}
	if err := writeFileAtomic(filepath.Join(dir, modeFile), []byte(string(m)+"\n"), 0o644); err != nil {
		return fmt.Errorf("record cluster mode: %w", err)
	}
	recordClonePath(dir, clone)
	return nil
}

// resolveMode decides a cluster's mode for a command that can begin one.
// vmFlag is nil when --vm was not passed.
//
// A cluster recordedMode reads as vm is a VM cluster. Any other cluster with
// state is a kind cluster, whatever $ROOKET_VM says, since that covers every
// cluster made before VM mode existed. Only a cluster with no state at all
// takes its mode from --vm or, without it, $ROOKET_VM. Asking for the other
// mode than a cluster has is refused rather than honoured.
func resolveMode(name string, vmFlag *bool) (clusterMode, error) {
	if recordedMode(name) == modeVM {
		if vmFlag != nil && !*vmFlag {
			return "", modeChangeError(name, modeVM)
		}
		return modeVM, nil
	}
	wantVM := envTruthy("ROOKET_VM")
	if vmFlag != nil {
		wantVM = *vmFlag
	}
	// Whatever state the cluster has, the answer is now kind, so the engines
	// are not asked: a run that does not ask for a VM runs nothing new.
	if !wantVM {
		return modeKind, nil
	}
	has, err := clusterHasState(name)
	if err != nil {
		return "", err
	}
	if !has {
		return modeVM, nil
	}
	if vmFlag != nil {
		return "", modeChangeError(name, modeKind)
	}
	return modeKind, nil
}

func modeChangeError(name string, has clusterMode) error {
	return fmt.Errorf("cluster %q is a %s cluster; a cluster's mode cannot change in place: "+
		"run 'rooket down --delete-disks --name %s' first", name, has, name)
}

// clusterHasState reports whether a cluster has anything a kind cluster
// leaves: a state directory that holds anything, host iSCSI targets, or a kind
// cluster under an engine that answers. A directory that holds nothing, or only
// a mode half written, is what a first up --vm leaves that failed or was killed
// as it recorded the mode, on a full disk for one.
//
// Unlike clusterLeftovers, a probe that cannot answer finds nothing. A host
// without LIO has no targets, and an engine that cannot be queried, such as a
// docker the user has no access to, would otherwise bar VM mode outright.
func clusterHasState(name string) (bool, error) {
	dir, err := stateDirPath(name)
	if err != nil {
		return false, err
	}
	entries, err := os.ReadDir(dir)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return false, fmt.Errorf("inspect the state of cluster %q: %w", name, err)
	}
	if slices.ContainsFunc(entries, func(e fs.DirEntry) bool { return !strings.HasPrefix(e.Name(), modeFile+".tmp-") }) {
		return true, nil
	}
	// The IQN date only names the target of a backstore that has none, so it
	// cannot change which clusters are found.
	if len(lioDisks(hostLIORoot(), name, "2003-01")) > 0 {
		return true, nil
	}
	live, _, _ := liveClusters()
	_, ok := live[name]
	return ok, nil
}

// addVMFlags registers --vm, --vm-memory, --vm-cpus, --vm-disk and
// --vm-ignore-memory.
func addVMFlags(cmd *cobra.Command) {
	f := cmd.Flags()
	f.Bool("vm", false, "run the cluster inside a VM")
	f.Int("vm-memory", vmDefaultMemoryMiB/1024, "the VM's memory in GiB")
	f.Int("vm-cpus", vmDefaultVCPUs, "the VM's vCPUs")
	f.Int("vm-disk", vmDefaultDataDiskGB, "the size of the VM's data disk in GiB")
	f.Bool("vm-ignore-memory", false, "start the VM even when the host has less memory available than the VM is sized for")
}

// vmFlagValue returns nil when --vm was not passed on the command line, and a
// pointer to its value otherwise.
func vmFlagValue(cmd *cobra.Command) *bool {
	f := cmd.Flags().Lookup("vm")
	if f == nil || !f.Changed {
		return nil
	}
	v := f.Value.String() == "true"
	return &v
}
