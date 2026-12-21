package cmd

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/spf13/cobra"
)

// TestResolveMode pins how a command that can begin a cluster decides its
// mode. The rows with $ROOKET_VM set over existing state are the ones that
// protect people with kind clusters who export it: every such cluster must stay
// a kind cluster, silently.
func TestResolveMode(t *testing.T) {
	const name = "alpha"
	yes, no := true, false
	tests := []struct {
		desc    string
		host    downHost
		state   func(t *testing.T, name string) // what the cluster has on disk
		env     string                          // $ROOKET_VM
		flag    *bool
		want    clusterMode
		wantErr string
	}{
		{desc: "no state, no flag", want: modeKind},
		{desc: "no state, --vm", flag: &yes, want: modeVM},
		{desc: "no state, ROOKET_VM=1", env: "1", want: modeVM},
		{desc: "no state, ROOKET_VM=1, --vm=false", env: "1", flag: &no, want: modeKind},
		{desc: "state dir without a mode, ROOKET_VM=1", state: stateDirOnly, env: "1", want: modeKind},
		{desc: "state dir without a mode, ROOKET_VM=1, --vm", state: stateDirOnly, env: "1", flag: &yes, wantErr: "is a kind cluster"},
		{desc: "a mode never written, ROOKET_VM=1", state: emptyStateDir, env: "1", want: modeVM},
		{desc: "a mode never written, --vm", state: emptyStateDir, flag: &yes, want: modeVM},
		{desc: "a mode never written, no flag", state: emptyStateDir, want: modeKind},
		{desc: "a mode never written, live kind cluster", state: emptyStateDir, host: downHost{live: []string{name}}, env: "1", want: modeKind},
		{
			desc: "host iSCSI targets only, ROOKET_VM=1",
			host: downHost{lio: map[string]string{name + "-worker0-disk0": "/img/worker0-disk0.img"}},
			env:  "1", want: modeKind,
		},
		{desc: "live kind cluster under podman only, ROOKET_VM=1", host: downHost{live: []string{name}}, env: "1", want: modeKind},
		{
			desc: "live kind cluster under docker only, ROOKET_VM=1",
			host: downHost{docker: true, dockerLive: []string{name}},
			env:  "1", want: modeKind,
		},
		{desc: "a vm record, no flag", state: vmModeRecorded, want: modeVM},
		{desc: "a vm record, --vm=false", state: vmModeRecorded, flag: &no, wantErr: "is a vm cluster"},
		{desc: "a VM's files and no mode record, no flag", state: vmRecordOnly, want: modeVM},
		{desc: "a VM's files and no mode record, --vm=false", state: vmRecordOnly, flag: &no, wantErr: "is a vm cluster"},
	}
	for _, tc := range tests {
		t.Run(tc.desc, func(t *testing.T) {
			t.Setenv("HOME", t.TempDir())
			t.Setenv("ROOKET_VM", tc.env)
			stubDownHost(t, tc.host)
			if tc.state != nil {
				tc.state(t, name)
			}

			got, err := resolveMode(name, tc.flag)
			if tc.wantErr != "" {
				if err == nil {
					t.Fatalf("resolveMode = %q, want an error containing %q", got, tc.wantErr)
				}
				for _, want := range []string{tc.wantErr, "rooket down --delete-disks --name " + name} {
					if !strings.Contains(err.Error(), want) {
						t.Errorf("error %q does not contain %q", err, want)
					}
				}
				return
			}
			if err != nil {
				t.Fatalf("resolveMode: %v", err)
			}
			if got != tc.want {
				t.Errorf("resolveMode = %q, want %q", got, tc.want)
			}
		})
	}
}

// Kind mode must not change for anyone who does not ask for a VM: deciding the
// mode then runs no kind and asks no engine anything.
func TestResolveModeAsksNoEngineWithoutAVMRequest(t *testing.T) {
	no := false
	for _, flag := range []*bool{nil, &no} {
		t.Setenv("HOME", t.TempDir())
		t.Setenv("ROOKET_VM", "")
		log := stubDownHost(t, downHost{live: []string{"alpha"}, docker: true})

		if got, err := resolveMode("alpha", flag); err != nil || got != modeKind {
			t.Fatalf("resolveMode = %q, %v, want kind", got, err)
		}
		if c := calls(t, log); c != "" {
			t.Errorf("deciding a kind cluster's mode ran:\n%s", c)
		}
	}
}

func TestWriteMode(t *testing.T) {
	t.Setenv("HOME", t.TempDir())

	if err := writeMode("alpha", modeVM); err != nil {
		t.Fatalf("writeMode(vm): %v", err)
	}
	if !isVM("alpha") || recordedMode("alpha") != modeVM {
		t.Errorf("after writeMode(vm): isVM = %v, recordedMode = %q", isVM("alpha"), recordedMode("alpha"))
	}
	if isVM("beta") {
		t.Errorf("a cluster with no record reads as a VM cluster")
	}
}

// Until the mode is recorded, anything else in the state directory makes the
// cluster a kind one, which the next up would build on the host.
func TestUpSourceRecordsTheModeFirst(t *testing.T) {
	for _, version := range []string{"", "v1.20.7"} {
		isolateUpSource(t)
		stubChartPuller(t)
		clone := t.TempDir()
		writeGoMod(t, clone, rookModulePath)
		t.Chdir(clone)
		if version != "" {
			parseUpFlags(t, "--rook-version="+version)
		}
		dir, err := stateDirPath("first")
		if err != nil {
			t.Fatal(err)
		}
		// A directory where the record belongs has its write fail.
		if err := os.MkdirAll(filepath.Join(dir, modeFile), 0o755); err != nil {
			t.Fatal(err)
		}
		if _, _, err := upSource(upCmd, "first", modeVM); err == nil || !strings.Contains(err.Error(), "record cluster mode") {
			t.Fatalf("upSource = %v, want the mode's write to fail", err)
		}
		entries, err := os.ReadDir(dir)
		if err != nil || len(entries) != 1 {
			t.Errorf("an up that could not record the mode left %v (%v)", entries, err)
		}
	}
}

func TestVMFlags(t *testing.T) {
	newCmd := func(args ...string) *cobra.Command {
		t.Helper()
		c := &cobra.Command{Use: "x", RunE: func(*cobra.Command, []string) error { return nil }}
		addVMFlags(c)
		if err := c.ParseFlags(args); err != nil {
			t.Fatalf("ParseFlags(%q): %v", args, err)
		}
		return c
	}

	if v := vmFlagValue(newCmd()); v != nil {
		t.Errorf("vmFlagValue without --vm = %v, want nil", *v)
	}
	if v := vmFlagValue(newCmd("--vm")); v == nil || !*v {
		t.Errorf("vmFlagValue with --vm = %v, want a pointer to true", v)
	}
	if v := vmFlagValue(newCmd("--vm=false")); v == nil || *v {
		t.Errorf("vmFlagValue with --vm=false = %v, want a pointer to false", v)
	}

	c := newCmd()
	for flag, want := range map[string]string{
		"vm": "false", "vm-memory": "16", "vm-cpus": "8", "vm-disk": "100", "vm-ignore-memory": "false",
	} {
		f := c.Flags().Lookup(flag)
		if f == nil {
			t.Errorf("--%s is not registered", flag)
			continue
		}
		if f.DefValue != want {
			t.Errorf("--%s defaults to %s, want %s", flag, f.DefValue, want)
		}
	}
}

// emptyStateDir gives the cluster what a first up --vm leaves that was killed
// as it recorded the mode.
func emptyStateDir(t *testing.T, name string) {
	t.Helper()
	dir, err := ensureStateDir(name)
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(dir, modeFile+".tmp-123"), "v")
}

// stateDirOnly gives the cluster a state directory without a mode, as a
// cluster made before VM mode has.
func stateDirOnly(t *testing.T, name string) {
	t.Helper()
	if err := writeRegistryPort(name, 5007); err != nil {
		t.Fatal(err)
	}
}

func vmModeRecorded(t *testing.T, name string) {
	t.Helper()
	if err := writeMode(name, modeVM); err != nil {
		t.Fatal(err)
	}
}

// vmRecordOnly gives the cluster a state directory holding its VM's record
// and no mode record, as a VM cluster whose mode record was lost has.
func vmRecordOnly(t *testing.T, name string) {
	t.Helper()
	dir, err := ensureStateDir(name)
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(dir, vmRecordFile), "{}\n")
}

// What counts as holding a VM's files is the same for the mode a cluster has
// and for whether it had a VM: a VM's record, or a directory for its disks.
// A file in place of that directory is neither.
func TestVMFilesAreOneDefinition(t *testing.T) {
	const name = "alpha"
	for _, tc := range []struct {
		desc string
		make func(t *testing.T, dir string)
		want bool
	}{
		{desc: "nothing", make: func(*testing.T, string) {}},
		{desc: "a VM record", make: func(t *testing.T, dir string) { writeFile(t, filepath.Join(dir, vmRecordFile), "{}\n") }, want: true},
		{desc: "a directory for its disks", make: func(t *testing.T, dir string) {
			if err := os.Mkdir(filepath.Join(dir, "vm"), 0o700); err != nil {
				t.Fatal(err)
			}
		}, want: true},
		{desc: "a file named vm", make: func(t *testing.T, dir string) { writeFile(t, filepath.Join(dir, "vm"), "") }},
	} {
		t.Run(tc.desc, func(t *testing.T) {
			t.Setenv("HOME", t.TempDir())
			dir, err := ensureStateDir(name)
			if err != nil {
				t.Fatal(err)
			}
			tc.make(t, dir)
			if got := recordedMode(name) == modeVM; got != tc.want {
				t.Errorf("recordedMode reads a VM cluster = %v, want %v", got, tc.want)
			}
			never, err := neverHadVM(nil, name, dir)
			if err != nil {
				t.Fatal(err)
			}
			if got := !never; got != tc.want {
				t.Errorf("neverHadVM says it had a VM = %v, want %v", got, tc.want)
			}
		})
	}
}

// A cluster whose state directory holds its VM's record or its directory of
// disks is a VM cluster whatever its mode record says, or whether it can be
// read at all: only a VM cluster's state directory holds either, and only
// once its mode is recorded. One with neither and no mode record is a kind
// cluster.
func TestRecordedModeReadsAVMsFiles(t *testing.T) {
	const name = "alpha"
	unreadable := func(t *testing.T, dir string) {
		if err := os.Mkdir(filepath.Join(dir, modeFile), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	record := func(t *testing.T, dir string) { writeFile(t, filepath.Join(dir, vmRecordFile), "{}\n") }
	disks := func(t *testing.T, dir string) {
		if err := os.Mkdir(filepath.Join(dir, "vm"), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	for _, tc := range []struct {
		desc  string
		state []func(t *testing.T, dir string)
		want  clusterMode
	}{
		{desc: "nothing", want: modeKind},
		{desc: "its VM's record", state: []func(*testing.T, string){record}, want: modeVM},
		{desc: "its VM's disks", state: []func(*testing.T, string){disks}, want: modeVM},
		{desc: "an unreadable mode record", state: []func(*testing.T, string){unreadable}, want: modeKind},
		{desc: "an unreadable mode record and its VM's record", state: []func(*testing.T, string){unreadable, record}, want: modeVM},
	} {
		t.Run(tc.desc, func(t *testing.T) {
			t.Setenv("HOME", t.TempDir())
			dir, err := ensureStateDir(name)
			if err != nil {
				t.Fatal(err)
			}
			for _, s := range tc.state {
				s(t, dir)
			}
			if got := recordedMode(name); got != tc.want {
				t.Errorf("recordedMode = %q, want %q", got, tc.want)
			}
			if got := isVM(name); got != (tc.want == modeVM) {
				t.Errorf("isVM = %v, want %v", got, tc.want == modeVM)
			}
		})
	}
}
