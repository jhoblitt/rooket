package cmd

import (
	"context"
	"errors"
	"fmt"
	"os"

	"github.com/spf13/cobra"

	"github.com/jhoblitt/rooket/internal/cluster"
	"github.com/jhoblitt/rooket/internal/run"
)

// stepwiseMode is decideMode for block setup or cluster create, with refuse
// refusing the command's flags that a VM cluster cannot take. When --vm asks
// for a VM they are refused before the mode is decided, which can ask the
// host's engines; otherwise once the cluster's record has decided it. Either
// way a refusal leaves a cluster that did not exist with nothing.
func stepwiseMode(cmd *cobra.Command, name string, refuse func(*cobra.Command) error) (clusterMode, error) {
	if asked := vmFlagValue(cmd); asked != nil && *asked {
		if err := refuse(cmd); err != nil {
			leaveNothingOfANewCluster(name)
			return "", err
		}
	}
	return decideMode(cmd, name, func() error { return refuse(cmd) })
}

// refuseBlockSetupVMFlags refuses --data-dir for a VM cluster.
func refuseBlockSetupVMFlags(cmd *cobra.Command) error {
	if cmd.Flags().Changed("data-dir") {
		return errors.New("--data-dir does not apply to a cluster that runs in a VM: its disk images are in its VM")
	}
	return nil
}

// refuseCreateVMFlags refuses, for a VM cluster, the flags that rooket on the
// host gives the cluster create in its VM.
func refuseCreateVMFlags(cmd *cobra.Command) error {
	for _, name := range []string{"cache-addr", "api-port", "registry-listen"} {
		if cmd.Flags().Changed(name) {
			return fmt.Errorf("--%s is set by rooket for the cluster inside a VM; it does not apply to a cluster that runs in one", name)
		}
	}
	return nil
}

// stepwiseVM is the host's part of block setup or cluster create for a VM
// cluster, in up's order and through up's units: the cluster is recorded as a
// VM cluster before anything else is, the registry port its VM forwards is
// settled, the VM is made to run, and half runs in its guest. requested and
// explicit are the registry port asked for, as reserveRegistryPort takes
// them. The caller holds the cluster's lock and has checked its flags.
func stepwiseVM(cmd *cobra.Command, half guestHalf, requested int, explicit bool) error {
	// A running VM keeps the port it forwards, so a port asked for that
	// differs from the cluster's is refused here, as up refuses it, rather
	// than ignored.
	if _, err := resolveRegistryPort(half.name, requested, explicit); err != nil {
		return err
	}
	if err := writeMode(half.name, modeVM); err != nil {
		return err
	}
	units := newVMUnits(cmd, half, requested, explicit)
	defer units.close()
	if err := units.start(os.Stdout); err != nil {
		return err
	}
	return units.create(os.Stdout)
}

// blockSetupVM is block setup for a VM cluster: the VM is made to run, and
// block setup runs in it when the cluster has disks.
func blockSetupVM(cmd *cobra.Command, name string) error {
	if err := stepwiseVM(cmd, guestHalf{
		name: name, block: true,
		workers: blockSetupWorkers, diskCount: blockSetupDiskCount, diskSizeGB: blockSetupDiskSizeGB, iqnDate: blockSetupIQNDate,
	}, 0, false); err != nil {
		return err
	}
	if blockSetupDiskCount == 0 {
		run.Printf("==> block setup in the VM (skipped: --disk-count 0 gives the cluster no disks)\n")
	}
	return nil
}

// createVM is cluster create for a VM cluster: the VM is made to run, the
// cluster is created in it, and its kubeconfig and shape are recorded on the
// host. Block setup is not run: a guest without the cluster's devices says so,
// and the block setup it asks for runs in the VM too.
func createVM(cmd *cobra.Command, name string, ipFamily cluster.IPFamily) error {
	return stepwiseVM(cmd, guestHalf{
		name: name, create: true,
		workers: createWorkers, diskCount: createDiskCount, iqnDate: createISCSIQNDate,
		promVersion: createPromCRDsVersion, promRelease: createPromCRDsRelease, nodeImage: createNodeImage,
		ipFamily: ipFamily,
	}, createRegistryPort, cmd.Flags().Changed("registry-port"))
}

// deleteVM is cluster delete for a VM cluster, which is what down does to its
// VM: the cluster is recorded as down and its VM stopped, keeping its disks.
// The guest deletes what is left of the cluster, zapping its OSD disks, the
// next time the cluster is brought up there, so --zap=false is refused. A
// cluster that never had a VM (see neverHadVM) is not asked of libvirt. The
// caller holds the cluster's lock.
func deleteVM(cmd *cobra.Command, name string) error {
	if cmd.Flags().Changed("zap") && !deleteZap {
		return fmt.Errorf("--zap=false cannot be honoured for cluster %q, which runs in a VM: "+
			"its OSD disks are zapped in the VM when the cluster is next brought up there", name)
	}
	recorded, err := recordedDomains()
	if err != nil {
		return err
	}
	dir, err := stateDirPath(name)
	if err != nil {
		return err
	}
	if never, err := neverHadVM(recorded, name, dir); err != nil {
		return err
	} else if never {
		run.Printf("cluster %q has never had a VM; there is nothing of it to delete\n", name)
		return nil
	}
	if err := vmStop(context.Background(), os.Stdout, name); err != nil {
		return err
	}
	run.Printf("the VM of cluster %q is stopped and the cluster recorded as down: "+
		"what is left of it is deleted in the VM when the cluster is next brought up there, "+
		"or with the VM's disks by 'rooket down --delete-disks --name %s'\n", name, name)
	return nil
}
