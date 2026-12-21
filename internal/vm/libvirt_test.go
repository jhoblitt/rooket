package vm

import (
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// stubVirsh makes the only thing on PATH a virsh that appends its arguments to
// the returned log, one call per line, and then runs body.
func stubVirsh(t *testing.T, body string) string {
	t.Helper()
	dir := t.TempDir()
	logPath := filepath.Join(dir, "calls")
	script := fmt.Sprintf("#!/bin/sh\nprintf '%%s\\n' \"$*\" >> %q\n%s\n", logPath, body)
	if err := os.WriteFile(filepath.Join(dir, "virsh"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir)
	return logPath
}

func virshCalls(t *testing.T, logPath string) []string {
	t.Helper()
	b, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatalf("read the virsh stub's call log: %v", err)
	}
	return strings.Split(strings.TrimSuffix(string(b), "\n"), "\n")
}

// What virsh 12.0.0 answers, in the C locale, in the cases this package tells
// apart.
const (
	failAbsent = `case "$*" in *" list "*) echo rooket-foobar; exit 0 ;; esac
echo "error: failed to get domain 'rooket-foo'" >&2; exit 1`
	failNotRunning = `printf "error: Failed to destroy domain 'rooket-foo'\nerror: Requested operation is not valid: domain is not running\n" >&2; exit 1`
	// metadata --uri, for a domain that exists without that element.
	answerNoMetadata = "echo"
)

// failNoMetadata is how libvirt's own source words a missing metadata element;
// virsh 12.0.0 was not seen to print it.
const failNoMetadata = `echo "error: metadata not found: Requested metadata element is not present" >&2; exit 1`

// failNoLibvirt stands for any failure this package does not tell apart.
const failNoLibvirt = `echo "error: failed to connect to the hypervisor" >&2; exit 1`

func TestDomStateParses(t *testing.T) {
	for _, tc := range []struct {
		name    string
		body    string
		want    State
		wantErr bool
	}{
		{"running", "echo running", Running, false},
		{"shut off", "echo 'shut off'", ShutOff, false},
		{"paused", "echo paused", Paused, false},
		{"a state this package does not name", "echo 'in shutdown'", State("in shutdown"), false},
		{"no such domain", failAbsent, Absent, false},
		{"libvirt unreachable", failNoLibvirt, "", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			logPath := stubVirsh(t, tc.body)
			got, err := DomState(io.Discard, "foo")
			if (err != nil) != tc.wantErr {
				t.Fatalf("DomState error = %v, want error %v", err, tc.wantErr)
			}
			if got != tc.want {
				t.Errorf("DomState = %q, want %q", got, tc.want)
			}
			want := []string{"-c qemu:///session domstate rooket-foo"}
			if tc.want == Absent {
				want = append(want, "-c qemu:///session list --all --name")
			}
			if calls := virshCalls(t, logPath); !slices.Equal(calls, want) {
				t.Errorf("virsh calls = %q", calls)
			}
		})
	}
}

func TestDestroyAndUndefineTolerateAbsent(t *testing.T) {
	for _, op := range []struct {
		name string
		call func(io.Writer, string) error
		// tolerated are the failures that mean there is nothing left to do.
		tolerated []string
	}{
		{"destroy", Destroy, []string{failAbsent, failNotRunning}},
		{"undefine", Undefine, []string{failAbsent}},
	} {
		t.Run(op.name, func(t *testing.T) {
			for _, body := range op.tolerated {
				stubVirsh(t, body)
				if err := op.call(io.Discard, "foo"); err != nil {
					t.Errorf("stub %q: %v, want nil", body, err)
				}
			}
			stubVirsh(t, failNoLibvirt)
			err := op.call(io.Discard, "foo")
			if err == nil || !strings.Contains(err.Error(), "failed to connect to the hypervisor") {
				t.Errorf("an unrelated failure gave %v, want an error carrying virsh's message", err)
			}
		})
	}
}

// libvirt keeps a domain that has snapshots, and does not say what to do.
func TestUndefineNamesTheSnapshots(t *testing.T) {
	stubVirsh(t, `printf "error: Failed to undefine domain 'rooket-foo'\nerror: Requested operation is not valid: cannot delete inactive domain with 1 snapshots\n" >&2; exit 1`)
	err := Undefine(io.Discard, "foo")
	for _, want := range []string{"with 1 snapshots", "virsh -c qemu:///session snapshot-list rooket-foo'", "virsh -c qemu:///session snapshot-delete rooket-foo <name>'"} {
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("Undefine = %v, want %q in it", err, want)
		}
	}
}

func TestMemorySaved(t *testing.T) {
	for _, tc := range []struct {
		name, body string
		want, fail bool
	}{
		{"saved", "echo other; echo rooket-foo", true, false},
		{"another VM's", "echo rooket-foobar", false, false},
		{"none", "echo", false, false},
		{"libvirt unreachable", failNoLibvirt, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			logPath := stubVirsh(t, tc.body)
			got, err := MemorySaved(io.Discard, "foo")
			if got != tc.want || (err != nil) != tc.fail {
				t.Errorf("MemorySaved = %v, %v; want %v, failure %v", got, err, tc.want, tc.fail)
			}
			if calls := virshCalls(t, logPath); !slices.Equal(calls, []string{"-c qemu:///session list --all --with-managed-save --name"}) {
				t.Errorf("virsh calls = %q", calls)
			}
		})
	}
}

// virsh words any failed lookup as a missing domain. One that libvirt lists, or
// that it cannot be asked about, is not absent: the caller would go on to
// delete a running VM's disks.
func TestFailedLookupIsNotAbsence(t *testing.T) {
	for name, list := range map[string]string{
		"the domain exists":       "echo other; echo rooket-foo; exit 0",
		"libvirt does not answer": failNoLibvirt,
	} {
		t.Run(name, func(t *testing.T) {
			stubVirsh(t, `case "$*" in *" list "*) `+list+` ;; esac
echo "error: failed to get domain 'rooket-foo'" >&2; exit 1`)
			for op, call := range map[string]func() error{
				"DomState": func() error { _, err := DomState(io.Discard, "foo"); return err },
				"Marked":   func() error { _, err := Marked(io.Discard, "foo"); return err },
				"Destroy":  func() error { return Destroy(io.Discard, "foo") },
				"Undefine": func() error { return Undefine(io.Discard, "foo") },
			} {
				if err := call(); err == nil {
					t.Errorf("%s took a failed lookup for an absent domain", op)
				}
			}
		})
	}
}

func TestEveryCallUsesSessionURI(t *testing.T) {
	logPath := stubVirsh(t, `case "$*" in *" metadata "*) echo '<cluster>foo</cluster>' ;; esac`)

	for name, call := range map[string]func() error{
		"Define":   func() error { return Define(io.Discard, []byte("<domain/>")) },
		"Start":    func() error { return Start(io.Discard, "foo") },
		"Shutdown": func() error { return Shutdown(io.Discard, "foo") },
		"Destroy":  func() error { return Destroy(io.Discard, "foo") },
		"Undefine": func() error { return Undefine(io.Discard, "foo") },
		"DomState": func() error { _, err := DomState(io.Discard, "foo"); return err },
		"Marked":   func() error { _, err := Marked(io.Discard, "foo"); return err },
	} {
		if err := call(); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}

	calls := virshCalls(t, logPath)
	slices.Sort(calls)
	want := []string{
		"-c qemu:///session define /dev/stdin",
		"-c qemu:///session destroy rooket-foo",
		"-c qemu:///session domstate rooket-foo",
		"-c qemu:///session metadata rooket-foo --uri https://github.com/jhoblitt/rooket",
		"-c qemu:///session shutdown rooket-foo",
		"-c qemu:///session start rooket-foo",
		"-c qemu:///session undefine rooket-foo --managed-save",
	}
	if !slices.Equal(calls, want) {
		t.Errorf("virsh calls =\n%s\nwant\n%s", strings.Join(calls, "\n"), strings.Join(want, "\n"))
	}
}

func TestDefineSendsTheXMLOnStdin(t *testing.T) {
	got := filepath.Join(t.TempDir(), "stdin")
	stubVirsh(t, fmt.Sprintf(`while IFS= read -r line; do printf '%%s\n' "$line"; done > %q`, got))

	xml := []byte("<domain type='kvm'>\n  <name>rooket-foo</name>\n</domain>\n")
	if err := Define(io.Discard, xml); err != nil {
		t.Fatalf("Define: %v", err)
	}
	if b, err := os.ReadFile(got); err != nil || string(b) != string(xml) {
		t.Errorf("virsh read %q (%v) on stdin, want %q", b, err, xml)
	}
}

func TestDefineReportsWhyVirshRefused(t *testing.T) {
	stubVirsh(t, `echo "error: Failed to define domain from /dev/stdin" >&2; echo "error: XML error: bad port" >&2; exit 1`)

	err := Define(io.Discard, []byte("<domain/>"))
	if err == nil || !strings.Contains(err.Error(), "XML error: bad port") {
		t.Errorf("Define error = %v, want one carrying virsh's reason", err)
	}
}

// virsh translates both its messages and the state names it prints, and this
// package reads both.
func TestVirshIsReadInTheCLocale(t *testing.T) {
	t.Setenv("LC_ALL", "de_DE.UTF-8")
	locales := filepath.Join(t.TempDir(), "locales")
	stubVirsh(t, fmt.Sprintf(`printf '%%s\n' "$LC_ALL" >> %q
case "$*" in *" metadata "*) echo '<cluster>foo</cluster>' ;; *" domstate "*) echo running ;; esac`, locales))

	if _, err := DomState(io.Discard, "foo"); err != nil {
		t.Fatal(err)
	}
	if _, err := Marked(io.Discard, "foo"); err != nil {
		t.Fatal(err)
	}
	if err := Destroy(io.Discard, "foo"); err != nil {
		t.Fatal(err)
	}
	if err := Undefine(io.Discard, "foo"); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(locales)
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Fields(string(b)); !slices.Equal(got, []string{"C", "C", "C", "C"}) {
		t.Errorf("virsh ran with LC_ALL %q, want C for every call", got)
	}
}

func TestMarkedRejectsForeignDomain(t *testing.T) {
	for _, tc := range []struct {
		name    string
		body    string
		want    bool
		wantErr bool
	}{
		{"this cluster's marker", "echo '<cluster>foo</cluster>'", true, false},
		{"this cluster's marker with its namespace", `echo "<rooket:cluster xmlns:rooket='https://github.com/jhoblitt/rooket'>foo</rooket:cluster>"`, true, false},
		{"another cluster's marker", "echo '<cluster>foobar</cluster>'", false, false},
		{"no marker", answerNoMetadata, false, false},
		{"no marker, reported as an error", failNoMetadata, false, false},
		{"no such domain", failAbsent, false, false},
		{"libvirt unreachable", failNoLibvirt, false, true},
		{"an answer that is not XML", "echo foo", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stubVirsh(t, tc.body)
			got, err := Marked(io.Discard, "foo")
			if (err != nil) != tc.wantErr {
				t.Fatalf("Marked error = %v, want error %v", err, tc.wantErr)
			}
			if got != tc.want {
				t.Errorf("Marked = %v, want %v", got, tc.want)
			}
		})
	}
}

// The session daemon is asked what a KVM guest can have, which it answers
// only with a QEMU that can run one; a refusal names what is missing and
// carries libvirt's own words.
func TestSessionCanRunKVM(t *testing.T) {
	const noDriver = "error: failed to connect to the hypervisor\nerror: no connection driver available for qemu:///session"
	for _, tc := range []struct {
		name string
		body string
		want string // "" for no error
	}{
		{name: "it can", body: "echo '<domainCapabilities/>'"},
		{name: "no QEMU driver", body: "printf '" + noDriver + "\\n' >&2; exit 1", want: "no connection driver available for qemu:///session"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			log := stubVirsh(t, tc.body)
			err := sessionCanRunKVM()
			if want := []string{"-c " + URI + " domcapabilities --virttype kvm"}; !slices.Equal(virshCalls(t, log), want) {
				t.Errorf("virsh ran %q, want %q", virshCalls(t, log), want)
			}
			if tc.want == "" {
				if err != nil {
					t.Fatalf("sessionCanRunKVM: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.want) || !strings.Contains(err.Error(), "session daemon") {
				t.Errorf("sessionCanRunKVM = %v, want libvirt's %q and what is missing", err, tc.want)
			}
		})
	}
}

func TestPreflightNamesTheFirstMissingPrerequisite(t *testing.T) {
	kvm := filepath.Join(t.TempDir(), "kvm")
	if err := os.WriteFile(kvm, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	readOnly := filepath.Join(t.TempDir(), "kvm")
	if err := os.WriteFile(readOnly, nil, 0o400); err != nil {
		t.Fatal(err)
	}
	without := func(missing ...string) func(string) (string, error) {
		return func(file string) (string, error) {
			if slices.Contains(missing, file) {
				return "", &exec.Error{Name: file, Err: exec.ErrNotFound}
			}
			return "/usr/bin/" + file, nil
		}
	}

	const noSession = "no session daemon"
	for _, tc := range []struct {
		name     string
		arch     string
		lookPath func(string) (string, error)
		kvm      string
		session  bool   // the session daemon answers and can run a KVM guest
		want     string // "" for no error
		notWant  string
	}{
		{"everything present", "amd64", without(), kvm, true, "", ""},
		{"another architecture", "arm64", without("virsh", "qemu-img", "passt"), "/nonexistent", false, "arm64", "virsh"},
		{"no virsh", "amd64", without("virsh", "passt"), "/nonexistent", false, "virsh", "passt"},
		{"no qemu-img", "amd64", without("qemu-img", "passt"), "/nonexistent", false, "qemu-img", "passt"},
		{"no passt", "amd64", without("passt"), "/nonexistent", false, "passt", "/nonexistent"},
		{"no kvm device", "amd64", without(), "/nonexistent", false, "/nonexistent", noSession},
		{"kvm device not writable", "amd64", without(), readOnly, false, readOnly, noSession},
		{"no session daemon that can run a KVM guest", "amd64", without(), kvm, false, noSession, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.kvm == readOnly && os.Geteuid() == 0 {
				t.Skip("root opens a read-only file for writing")
			}
			session := func() error {
				if tc.session {
					return nil
				}
				return errors.New(noSession)
			}
			err := preflight(tc.arch, tc.lookPath, tc.kvm, session)
			if tc.want == "" {
				if err != nil {
					t.Fatalf("preflight: %v", err)
				}
				return
			}
			if err == nil {
				t.Fatalf("preflight passed, want an error naming %q", tc.want)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Errorf("error %q does not name %q", err, tc.want)
			}
			if tc.notWant != "" && strings.Contains(err.Error(), tc.notWant) {
				t.Errorf("error %q names %q, which is checked later", err, tc.notWant)
			}
		})
	}
}
