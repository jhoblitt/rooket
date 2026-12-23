package cmd

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"strings"

	"github.com/jhoblitt/rooket/internal/vm"
)

// vmNoAnswer is the error for the cluster's VM not answering at addr before
// the dial, which failed with err, ran out of time. It says how libvirt sees
// the VM and how the guest's console ends, which is where a failed boot says
// why.
func vmNoAnswer(name, addr, console string, err error) error {
	var state string
	if s, serr := hv.State(io.Discard, name); serr != nil {
		state = fmt.Sprintf("its state cannot be read (%v)", serr)
	} else {
		state = "libvirt reports it as " + string(s)
	}
	return fmt.Errorf("the VM of cluster %q did not answer on %s within %s: %w; %s; %s; %s",
		name, addr, vmDialLimit, err, state, vmRestartAdvice(name), consoleEnd(console))
}

// vmRestartAdvice says how to restart the VM of a cluster that rooket cannot
// use as it is. down alone would do, and would cost the cluster in it.
func vmRestartAdvice(name string) string {
	if files, err := vmFilesFor(name); err == nil {
		if gone, err := isMissing(files.data); err == nil && gone {
			return fmt.Sprintf("its disk %s is gone, and its cluster with it: run 'rooket down --delete-disks --name %s', then up to make a new one",
				files.data, name)
		}
	}
	return fmt.Sprintf("to restart the VM and keep its cluster, force it off with 'virsh -c %s destroy %s' and run up again; "+
		"'rooket down --name %s' stops it too, but the next up then deletes its cluster and makes a new one",
		vm.URI, vm.DomainName(name), name)
}

// vmWentSilent is the error for the cluster's VM no longer answering a
// connection, which failed a command with err.
func vmWentSilent(name string, err error) error {
	return fmt.Errorf("the VM of cluster %q stopped answering while rooket was using it, as when its kernel crashes: %w; "+
		"it may be restarting by itself, so run up again first; %s; %s",
		name, err, vmRestartAdvice(name), vmConsoleEnd(name))
}

// vmConsoleEnd is consoleEnd of the cluster's VM.
func vmConsoleEnd(name string) string {
	files, err := vmFilesFor(name)
	if err != nil {
		return fmt.Sprintf("where its console log is cannot be told: %v", err)
	}
	return consoleEnd(files.console)
}

// How much of a guest's console a VM that does not answer is reported with,
// and how much of the end of the log is read to find it: the log grows for as
// long as the VM runs.
const (
	consoleEndLines = 20
	consoleEndBytes = 64 << 10
)

// consoleEnd describes the end of the guest's console log at path: its last
// consoleEndLines lines, or why there are none.
func consoleEnd(path string) string {
	text, err := fileEnd(path, consoleEndBytes)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return fmt.Sprintf("its console log %s does not exist", path)
	case err != nil:
		return fmt.Sprintf("its console log %s cannot be read: %v", path, err)
	}
	text = strings.TrimRight(vm.Printable(text), " \t\n")
	if text == "" {
		return fmt.Sprintf("its console log %s is empty", path)
	}
	lines := strings.Split(text, "\n")
	lines = lines[max(0, len(lines)-consoleEndLines):]
	return fmt.Sprintf("the end of its console log %s:\n%s", path, strings.Join(lines, "\n"))
}

// fileEnd returns at most the last limit bytes of the file at path, from the
// first whole line among them.
func fileEnd(path string, limit int64) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return "", err
	}
	start := max(0, info.Size()-limit)
	buf := make([]byte, info.Size()-start)
	n, err := f.ReadAt(buf, start)
	if err != nil && !errors.Is(err, io.EOF) {
		return "", err
	}
	text := string(buf[:n])
	if start > 0 {
		if _, rest, ok := strings.Cut(text, "\n"); ok {
			text = rest
		}
	}
	return text, nil
}
