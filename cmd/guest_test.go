package cmd

import (
	"bufio"
	"bytes"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/spf13/cobra"
)

// runRooketSplit is runRooket with standard output kept apart from everything
// else printed.
func runRooketSplit(t *testing.T, args ...string) (stdout, stderr string, err error) {
	t.Helper()
	var out, rest bytes.Buffer
	rootCmd.SetArgs(args)
	rootCmd.SetOut(&out)
	rootCmd.SetErr(&rest)
	t.Cleanup(func() {
		rootCmd.SetArgs(nil)
		rootCmd.SetOut(nil)
		rootCmd.SetErr(nil)
	})
	err = execute(&rest)
	return out.String(), rest.String(), err
}

// byPathLinks points hostByPathDir at a directory holding, for each target
// IQN, a by-path link to its device.
func byPathLinks(t *testing.T, devices map[string]string) {
	t.Helper()
	keep(t, &hostByPathDir)
	dir := t.TempDir()
	for iqn, dev := range devices {
		if err := os.Symlink(dev, filepath.Join(dir, iscsiByPathPrefix+iqn+iscsiByPathSuffix)); err != nil {
			t.Fatal(err)
		}
	}
	hostByPathDir = func() string { return dir }
}

const (
	resolveIQNWorker0 = "iqn.2003-01.local.rooket:g4-worker0-disk0"
	resolveIQNWorker1 = "iqn.2003-01.local.rooket:g4-worker1-disk0"
)

// The host pins each OSD of a VM cluster to the device the guest sees, reading
// one line per target in the order it asked.
func TestBlockResolvePrintsDevices(t *testing.T) {
	fakeRootfulPodman(t)
	t.Setenv("HOME", t.TempDir())
	byPathLinks(t, map[string]string{resolveIQNWorker1: "/dev/sdc", resolveIQNWorker0: "/dev/sdb"})

	stdout, stderr, err := runRooketSplit(t, "block", "resolve", resolveIQNWorker1, resolveIQNWorker0)
	if err != nil {
		t.Fatalf("block resolve: %v\n%s", err, stderr)
	}
	if want := "/dev/sdc\n/dev/sdb\n"; stdout != want {
		t.Errorf("block resolve printed %q, want %q", stdout, want)
	}
}

// A partial answer would leave the host pinning some OSDs and not others, so
// one target that cannot be found fails the whole lookup. The missing target
// costs waitForISCSIDevice's full wait.
func TestBlockResolveFailsWhole(t *testing.T) {
	fakeRootfulPodman(t)
	t.Setenv("HOME", t.TempDir())
	byPathLinks(t, map[string]string{resolveIQNWorker1: "/dev/sdc"})

	stdout, _, err := runRooketSplit(t, "block", "resolve", resolveIQNWorker1, resolveIQNWorker0)
	if err == nil || !strings.Contains(err.Error(), resolveIQNWorker0) {
		t.Fatalf("block resolve with %s unattached = %v, want an error naming it", resolveIQNWorker0, err)
	}
	if stdout != "" {
		t.Errorf("a failed block resolve printed %q, want nothing", stdout)
	}
}

// dieWithStdinHelperEnv makes a re-exec of this test binary act as a guest's
// rooket running the command line the variable holds. Under every command in
// hookOwners that rooket has one extra command, start-sleep <seconds>, which
// starts a sleep, prints "CHILD <pid>", and waits for it. With --chatter it
// also keeps writing to standard output, reporting each write that fails on
// fd 3, which the test must then provide.
const dieWithStdinHelperEnv = "ROOKET_TEST_DIE_WITH_STDIN_HELPER"

// hookOwners lists the root and every command with a PersistentPreRunE of its
// own: cobra runs only the nearest one, so each owns its commands' start-up.
func hookOwners() []*cobra.Command {
	var owners []*cobra.Command
	var walk func(c *cobra.Command)
	walk = func(c *cobra.Command) {
		if c.PersistentPreRunE != nil {
			owners = append(owners, c)
		}
		for _, sub := range c.Commands() {
			walk(sub)
		}
	}
	walk(rootCmd)
	return owners
}

// divertToDieWithStdinHelper turns a re-exec started by
// startDieWithStdinHelper into the helper, and does not return there.
func divertToDieWithStdinHelper() {
	args := os.Getenv(dieWithStdinHelperEnv)
	if args == "" {
		return
	}
	// A child holding the report open would hide the helper's death from it.
	syscall.CloseOnExec(3)
	for _, owner := range hookOwners() {
		var chatter bool
		start := &cobra.Command{
			Use:  "start-sleep <seconds>",
			Args: cobra.ExactArgs(1),
			RunE: func(cmd *cobra.Command, args []string) error {
				sleep := exec.Command("sleep", args[0])
				if err := sleep.Start(); err != nil {
					return err
				}
				fmt.Fprintf(cmd.OutOrStdout(), "CHILD %d\n", sleep.Process.Pid)
				if chatter {
					go chatterOn(cmd.OutOrStdout(), os.NewFile(3, "report"))
				}
				return sleep.Wait()
			},
		}
		start.Flags().BoolVar(&chatter, "chatter", false, "keep writing to standard output")
		owner.AddCommand(start)
	}
	rootCmd.SetArgs(strings.Fields(args))
	if execute(os.Stderr) != nil {
		os.Exit(1)
	}
	os.Exit(0)
}

// chatterOn writes to out until the process ends, reporting on report each
// write that fails.
func chatterOn(out, report io.Writer) {
	for {
		if _, err := fmt.Fprintln(out, "chatter"); err != nil {
			fmt.Fprintf(report, "write failed: %v\n", err)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// dieWithStdinHelper is a running helper process.
type dieWithStdinHelper struct {
	cmd      *exec.Cmd
	out      *os.File // the read end of its standard output
	sleepPID int
	exited   chan struct{} // closed once cmd has been waited for
	stderr   bytes.Buffer  // complete once exited is closed
}

// startDieWithStdinHelper re-execs this test binary as the helper, inside
// test, running args with stdin as its standard input and extra from fd 3 on,
// and returns once the helper has started its sleep. attr must keep the helper
// out of the test runner's process group, so that a group signal it sends
// cannot reach the runner. The cleanup kills the helper, its group, and its
// sleep, so a failing test leaves nothing running.
func startDieWithStdinHelper(t *testing.T, test, args string, stdin *os.File, attr *syscall.SysProcAttr, extra ...*os.File) *dieWithStdinHelper {
	t.Helper()
	fakeRootfulPodman(t)
	t.Setenv("HOME", t.TempDir())
	out, outW, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	h := &dieWithStdinHelper{out: out, exited: make(chan struct{})}
	h.cmd = exec.Command(os.Args[0], "-test.run=^"+test+"$")
	h.cmd.Env = append(os.Environ(), dieWithStdinHelperEnv+"="+args)
	h.cmd.Stdin, h.cmd.Stdout, h.cmd.Stderr = stdin, outW, &h.stderr
	h.cmd.ExtraFiles = extra
	h.cmd.SysProcAttr = attr
	err = h.cmd.Start()
	_ = outW.Close()
	_ = stdin.Close()
	for _, f := range extra {
		_ = f.Close()
	}
	if err != nil {
		_ = out.Close()
		t.Fatalf("starting the helper: %v", err)
	}
	go func() {
		_ = h.cmd.Wait()
		close(h.exited)
	}()
	stop := func() {
		// Once reaped, its PID and process group may be another process's.
		select {
		case <-h.exited:
			return
		default:
		}
		_ = syscall.Kill(-h.cmd.Process.Pid, syscall.SIGKILL)
		_ = syscall.Kill(h.cmd.Process.Pid, syscall.SIGKILL)
		<-h.exited
	}
	t.Cleanup(func() {
		stop()
		if h.sleepPID != 0 && alive(h.sleepPID) {
			_ = syscall.Kill(h.sleepPID, syscall.SIGKILL)
		}
		_ = out.Close()
	})

	select {
	case s := <-firstLine(out):
		if _, err := fmt.Sscanf(s, "CHILD %d\n", &h.sleepPID); err != nil {
			stop()
			t.Fatalf("the helper printed %q, want its sleep's PID\n%s", s, h.stderr.String())
		}
	case <-time.After(30 * time.Second):
		stop()
		t.Fatalf("the helper printed no PID in 30s\n%s", h.stderr.String())
	}
	return h
}

// firstLine delivers the first line read from r, or "" if r ends first.
func firstLine(r io.Reader) <-chan string {
	line := make(chan string, 1)
	go func() {
		s, _ := bufio.NewReader(r).ReadString('\n')
		line <- s
	}()
	return line
}

// alive reports whether pid is a process that has not exited; a zombie waiting
// to be reaped has.
func alive(pid int) bool {
	stat, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if err != nil {
		return false
	}
	// The state follows the parenthesized command name, which may itself
	// contain a parenthesis.
	i := bytes.LastIndexByte(stat, ')')
	return i < 0 || len(stat) < i+3 || stat[i+2] != 'Z'
}

// startHeldHelper starts the helper with an input the test holds open until it
// closes hold.
func startHeldHelper(t *testing.T, test, args string, attr *syscall.SysProcAttr, extra ...*os.File) (h *dieWithStdinHelper, hold *os.File) {
	t.Helper()
	stdin, hold, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = hold.Close() })
	return startDieWithStdinHelper(t, test, args, stdin, attr, extra...), hold
}

// requireDeathOnClose closes hold, the helper's input, and fails t unless
// within 5s the helper has exited non-zero and its sleep is gone.
func requireDeathOnClose(t *testing.T, h *dieWithStdinHelper, hold *os.File) {
	t.Helper()
	_ = hold.Close()
	deadline := time.Now().Add(5 * time.Second)
	select {
	case <-h.exited:
	case <-time.After(time.Until(deadline)):
		t.Fatal("the helper was still running 5s after its standard input closed")
	}
	if h.cmd.ProcessState.Success() {
		t.Errorf("the helper exited 0 at the end of its input, want non-zero")
	}
	for alive(h.sleepPID) {
		if time.Now().After(deadline) {
			t.Fatalf("its sleep (PID %d) was still running 5s after the helper's standard input closed", h.sleepPID)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// The host holds a guest command's standard input open for as long as the host
// command lives. When the host's rooket is interrupted or killed, the guest's
// must stop and take what it started with it, or the next command would race a
// half-created cluster.
//
// Under sshd the guest's rooket either leads the session, when the login shell
// execs it, and cannot change its process group, or shares the group of a
// shell that forked it, which the signal must not reach.
func TestDieWithStdinKillsChildren(t *testing.T) {
	divertToDieWithStdinHelper()
	for _, c := range []struct {
		name     string
		launcher bool // start the helper in a stand-in launcher's process group
	}{
		{name: "leading its own session"},
		{name: "in its launcher's process group", launcher: true},
	} {
		t.Run(c.name, func(t *testing.T) {
			attr := &syscall.SysProcAttr{Setsid: true}
			var launcher *exec.Cmd
			if c.launcher {
				launcher = exec.Command("sleep", "300")
				launcher.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
				if err := launcher.Start(); err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() {
					_ = syscall.Kill(-launcher.Process.Pid, syscall.SIGKILL)
					_ = launcher.Wait()
				})
				attr = &syscall.SysProcAttr{Setpgid: true, Pgid: launcher.Process.Pid}
			}
			h, hold := startHeldHelper(t, "TestDieWithStdinKillsChildren", "--die-with-stdin start-sleep 300", attr)
			requireDeathOnClose(t, h, hold)
			if launcher != nil && !alive(launcher.Process.Pid) {
				t.Errorf("the signal reached the process group the helper was started in")
			}
		})
	}
}

// Cobra runs only the nearest PersistentPreRunE, so the flag takes effect under
// a command whose hook replaces the root's only if that hook calls
// beginCommand. The walk finds every such hook, including one added later;
// TestDieWithStdinKillsChildren covers the root's.
func TestDieWithStdinUnderEveryHook(t *testing.T) {
	divertToDieWithStdinHelper()
	var replacing []*cobra.Command
	for _, owner := range hookOwners() {
		if owner != rootCmd {
			replacing = append(replacing, owner)
		}
	}
	if len(replacing) == 0 {
		t.Fatal("no command replaces the root's PersistentPreRunE, so this test covers nothing")
	}
	for _, owner := range replacing {
		path := strings.TrimPrefix(owner.CommandPath(), rootCmd.Name()+" ")
		t.Run(path, func(t *testing.T) {
			h, hold := startHeldHelper(t, "TestDieWithStdinUnderEveryHook",
				"--die-with-stdin "+path+" start-sleep 300", &syscall.SysProcAttr{Setsid: true})
			requireDeathOnClose(t, h, hold)
		})
	}
}

// Without the flag rooket never watches its standard input, so one that is
// already closed changes nothing.
func TestWithoutDieWithStdinIgnoresEOF(t *testing.T) {
	divertToDieWithStdinHelper()
	stdin, closed, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	_ = closed.Close()
	h := startDieWithStdinHelper(t, "TestWithoutDieWithStdinIgnoresEOF", "start-sleep 1", stdin, &syscall.SysProcAttr{Setpgid: true})

	select {
	case <-h.exited:
	case <-time.After(30 * time.Second):
		t.Fatal("the helper had not finished 30s into a 1s sleep")
	}
	if !h.cmd.ProcessState.Success() {
		t.Errorf("the helper ended with %v, want it to finish its sleep and exit 0\n%s", h.cmd.ProcessState, h.stderr.String())
	}
}

// sshd closes a guest command's output along with its input. A rooket killed
// by SIGPIPE writing to that output before its watch saw the end of the input
// would leave its children running, so with the flag a closed output costs
// rooket only its writes. Its children keep the default SIGPIPE.
func TestDieWithStdinOutlivesAClosedOutput(t *testing.T) {
	divertToDieWithStdinHelper()
	h, hold, report := startChatteringHelper(t, "TestDieWithStdinOutlivesAClosedOutput", "--die-with-stdin start-sleep --chatter 300")
	if ignoresSIGPIPE(t, h.sleepPID) {
		t.Errorf("the helper's sleep ignores SIGPIPE, want rooket's children to keep the default")
	}

	if !closeOutput(t, h, report) {
		t.Fatalf("the helper ended with %v once its output closed, want it alive until its input ends", h.cmd.ProcessState)
	}
	if !alive(h.cmd.Process.Pid) {
		t.Fatal("the helper died after a write to its closed output failed, want it alive until its input ends")
	}
	requireDeathOnClose(t, h, hold)
}

// Without the flag nothing changes: like any Go program, a rooket whose output
// is closed, as one piped into head has, dies of SIGPIPE at its next write.
func TestWithoutDieWithStdinAClosedOutputKills(t *testing.T) {
	divertToDieWithStdinHelper()
	h, _, report := startChatteringHelper(t, "TestWithoutDieWithStdinAClosedOutputKills", "start-sleep --chatter 300")

	if closeOutput(t, h, report) {
		t.Fatal("the helper went on after a write to its closed output failed, want it killed by SIGPIPE")
	}
	if ws, ok := h.cmd.ProcessState.Sys().(syscall.WaitStatus); !ok || !ws.Signaled() || ws.Signal() != syscall.SIGPIPE {
		t.Errorf("the helper ended with %v once its output closed, want SIGPIPE", h.cmd.ProcessState)
	}
}

// startChatteringHelper starts the helper running args, which must give
// start-sleep --chatter, with an input the test holds open and the read end of
// its report of failed writes.
func startChatteringHelper(t *testing.T, test, args string) (h *dieWithStdinHelper, hold, report *os.File) {
	t.Helper()
	report, reportW, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = report.Close() })
	h, hold = startHeldHelper(t, test, args, &syscall.SysProcAttr{Setsid: true}, reportW)
	return h, hold, report
}

// closeOutput closes the helper's standard output and reports whether the
// helper went on after a write to it failed. If it did not, the helper has
// exited by the time closeOutput returns.
func closeOutput(t *testing.T, h *dieWithStdinHelper, report *os.File) bool {
	t.Helper()
	_ = h.out.Close()
	select {
	case s := <-firstLine(report):
		if s != "" {
			return true
		}
	case <-time.After(30 * time.Second):
		t.Fatal("the helper neither reported a failed write nor ended in 30s after its output closed")
	}
	select {
	case <-h.exited:
	case <-time.After(30 * time.Second):
		t.Fatal("the helper closed its report but was still running 30s later")
	}
	return false
}

// ignoresSIGPIPE reports whether process pid ignores SIGPIPE.
func ignoresSIGPIPE(t *testing.T, pid int) bool {
	t.Helper()
	status, err := os.ReadFile(fmt.Sprintf("/proc/%d/status", pid))
	if err != nil {
		t.Fatal(err)
	}
	for line := range strings.Lines(string(status)) {
		if mask, ok := strings.CutPrefix(line, "SigIgn:"); ok {
			ignored, err := strconv.ParseUint(strings.TrimSpace(mask), 16, 64)
			if err != nil {
				t.Fatalf("SigIgn of process %d: %v", pid, err)
			}
			return ignored&(1<<(syscall.SIGPIPE-1)) != 0
		}
	}
	t.Fatalf("process %d's status has no SigIgn", pid)
	return false
}
