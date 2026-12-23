package cmd

import (
	"fmt"
	"io"
	"os"
	"os/signal"
	"syscall"

	"github.com/spf13/cobra"
)

// blockResolveCmd answers a host that runs a VM cluster: its OSDs are pinned
// to device paths, and only the guest can say which device each target is.
var blockResolveCmd = &cobra.Command{
	Use:    "resolve <iqn>...",
	Short:  "Print the device each iSCSI target is attached as, one per line",
	Hidden: true,
	RunE:   blockResolveRun,
}

func blockResolveRun(cmd *cobra.Command, iqns []string) error {
	// Nothing is printed until every target resolves: the caller must never
	// mistake a partial answer for a whole one.
	devices := make([]string, 0, len(iqns))
	for _, iqn := range iqns {
		dev, err := waitForISCSIDevice(iqn)
		if err != nil {
			return err
		}
		devices = append(devices, dev)
	}
	for _, dev := range devices {
		if _, err := fmt.Fprintln(cmd.OutOrStdout(), dev); err != nil {
			return err
		}
	}
	return nil
}

// dieWithStdin ends rooket, and everything it starts, once in is exhausted.
// Unless rooket already leads its process group it first leads a new one, so
// that its children share the group and whoever launched it does not; the
// signal goes to that group alone.
func dieWithStdin(in io.Reader) error {
	pid := os.Getpid()
	if syscall.Getpgrp() != pid {
		if err := syscall.Setpgid(0, 0); err != nil {
			return fmt.Errorf("--die-with-stdin: leading a process group of its own: %w", err)
		}
	}
	// When the host's command ends, rooket's output usually closes along with
	// its input. A Go program that writes to a closed standard output or error
	// dies of SIGPIPE unless it asks for the signal, so rooket could die before
	// the watch below ends the group. Asked for, such a write only fails.
	// Ignoring the signal instead would be inherited by rooket's children; a
	// caught one is not. Nothing reads the channel: deliveries that do not fit
	// are dropped.
	signal.Notify(make(chan os.Signal, 1), syscall.SIGPIPE)
	go func() {
		_, _ = io.Copy(io.Discard, in)
		_ = syscall.Kill(-pid, syscall.SIGTERM)
		// The signal normally ends rooket too; this covers its not doing so.
		os.Exit(1)
	}()
	return nil
}
