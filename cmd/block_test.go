package cmd

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestShQuote(t *testing.T) {
	cases := map[string]string{
		"plain":   "'plain'",
		"a b":     "'a b'",
		"semi;rm": "'semi;rm'",
		"$(hi)":   "'$(hi)'",
		"it's":    `'it'\''s'`,
	}
	for in, want := range cases {
		if got := shQuote(in); got != want {
			t.Errorf("shQuote(%q) = %q, want %q", in, got, want)
		}
	}
}

// A shell metacharacter in an operand must be confined to a single-quoted
// literal, so it cannot start a new command in the root-run script. None of
// these payloads contains a single quote, so each must appear verbatim wrapped
// in single quotes.
func TestBuildISCSIStepsQuoteOperands(t *testing.T) {
	evil := iscsiDisk{
		imgPath:       "/tmp/x; touch /tmp/pwned",
		backstoreName: "clus-$(id)",
		targetIQN:     "iqn.2003-01.local.rooket:clus;reboot",
	}
	initIQN := "iqn.2003-01.local.rooket:initiator"

	mustQuote := func(t *testing.T, label, script string, operands ...string) {
		for _, op := range operands {
			if !strings.Contains(script, "'"+op+"'") {
				t.Errorf("%s: operand %q not single-quoted in script:\n%s", label, op, script)
			}
		}
	}
	mustQuote(t, "setup", renderScript(buildISCSISteps(initIQN, []iscsiDisk{evil}, 10, true)),
		evil.imgPath, evil.backstoreName, evil.targetIQN)
	mustQuote(t, "teardown", renderScript(buildISCSITeardownSteps([]iscsiDisk{evil})),
		evil.backstoreName, evil.targetIQN)
}

// Every step the builders emit must be covered by the sudoers vocabulary; an
// uncovered one would silently fall back to a pkexec prompt on a host that
// installed the rule.
func TestBuiltStepsAreGranted(t *testing.T) {
	disks := []iscsiDisk{{
		imgPath:       "/home/u/.local/share/rooket/c/worker0-disk0.img",
		backstoreName: "c-worker0-disk0",
		targetIQN:     "iqn.2003-01.local.rooket:c-worker0-disk0",
	}}
	initIQN := "iqn.2003-01.local.rooket:initiator"
	orphans := []lioOrphan{{
		object: fileio("c-worker3-disk0", "/home/u/.local/share/rooket/c/worker3-disk0.img"),
		iqns:   []string{"iqn.2003-01.local.rooket:c-worker3-disk0"},
	}}

	cases := []struct {
		name  string
		steps []privStep
	}{
		{"setup writing the initiator name", buildISCSISteps(initIQN, disks, 10, true)},
		{"setup keeping the initiator name", buildISCSISteps(initIQN, disks, 10, false)},
		{"teardown", buildISCSITeardownSteps(disks)},
		{"orphan repair", buildLIORepairSteps(orphans)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if len(tc.steps) == 0 {
				t.Fatal("builder emitted no steps")
			}
			if err := validateSteps(tc.steps); err != nil {
				t.Error(err)
			}
		})
	}
}

func TestValidateIQNDate(t *testing.T) {
	for _, ok := range []string{"2003-01", "2026-12", "0000-00"} {
		if err := validateIQNDate(ok); err != nil {
			t.Errorf("validateIQNDate(%q) = %v, want nil", ok, err)
		}
	}
	for _, bad := range []string{"", "2003", "2003-1", "2003-01-01", "x; rm", "2003_01"} {
		if err := validateIQNDate(bad); err == nil {
			t.Errorf("validateIQNDate(%q) = nil, want error", bad)
		}
	}
}

func TestResolveDeviceLink(t *testing.T) {
	dir := t.TempDir()

	t.Run("absolute target", func(t *testing.T) {
		link := filepath.Join(dir, "abs")
		if err := os.Symlink("/dev/sdz", link); err != nil {
			t.Fatal(err)
		}
		if got := resolveDeviceLink(link); got != "/dev/sdz" {
			t.Errorf("resolveDeviceLink = %q, want /dev/sdz", got)
		}
	})

	t.Run("relative target resolved against the link's directory", func(t *testing.T) {
		link := filepath.Join(dir, "rel")
		if err := os.Symlink("../../dev/sdy", link); err != nil {
			t.Fatal(err)
		}
		want := filepath.Clean(filepath.Join(dir, "../../dev/sdy"))
		if got := resolveDeviceLink(link); got != want {
			t.Errorf("resolveDeviceLink = %q, want %q", got, want)
		}
	})

	t.Run("missing link", func(t *testing.T) {
		if got := resolveDeviceLink(filepath.Join(dir, "nope")); got != "" {
			t.Errorf("resolveDeviceLink on a missing link = %q, want empty", got)
		}
	})
}

// Block setup, create, and deploy find a target's device through the host's
// by-path links, read from hostByPathDir like prune's scan, so a test can hand
// them links of its own rather than the machine's sessions.
func TestISCSIDeviceLookupsReadTheByPathLinksThroughTheSeam(t *testing.T) {
	keep(t, &hostByPathDir)
	byPath := t.TempDir()
	hostByPathDir = func() string { return byPath }
	dev := filepath.Join(t.TempDir(), "sdz")
	if err := os.WriteFile(dev, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	const iqn = "iqn.2003-01.local.rooket:y6-seam-worker0-disk0"
	if err := os.Symlink(dev, filepath.Join(byPath, iscsiByPathPrefix+iqn+iscsiByPathSuffix)); err != nil {
		t.Fatal(err)
	}

	if !iscsiDevicePresent(iqn) {
		t.Errorf("iscsiDevicePresent(%s) = false, want the device the stubbed link names", iqn)
	}
	if got, err := waitForISCSIDevice(iqn); err != nil || got != dev {
		t.Errorf("waitForISCSIDevice(%s) = %q, %v; want %q", iqn, got, err, dev)
	}
}

func TestInitiatorNameCurrent(t *testing.T) {
	const want = "iqn.2003-01.local.rooket:initiator"
	cases := []struct {
		name    string
		content string
		write   bool // false => do not create the file at all
		current bool
	}{
		{name: "exact match", content: "InitiatorName=" + want + "\n", write: true, current: true},
		{name: "trailing whitespace", content: "InitiatorName=" + want + "  \n", write: true, current: true},
		{name: "with comments", content: "# comment\n\nInitiatorName=" + want + "\n", write: true, current: true},
		{name: "different iqn", content: "InitiatorName=iqn.2003-01.local.other:initiator\n", write: true},
		{name: "second assignment mismatched", content: "InitiatorName=" + want + "\nInitiatorName=iqn.x\n", write: true},
		// The rule is "declare the wanted name and nothing else": a second
		// assignment must be rejected even when it repeats the same IQN, not
		// only when it disagrees.
		{name: "second assignment repeats the wanted iqn", content: "InitiatorName=" + want + "\nInitiatorName=" + want + "\n", write: true},
		{name: "no assignment", content: "# nothing here\n", write: true},
		{name: "empty file", content: "", write: true},
		{name: "absent file", write: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "initiatorname.iscsi")
			if tc.write {
				if err := os.WriteFile(path, []byte(tc.content), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			if got := initiatorNameCurrent(path, want); got != tc.current {
				t.Errorf("initiatorNameCurrent = %v, want %v", got, tc.current)
			}
		})
	}
}

// The restart exists only to make iscsid pick up a changed initiator name, and
// iscsid is shared by every other cluster's live sessions — so it must be
// emitted if and only if the write is.
func TestBuildISCSIScriptInitiatorWriteGatesRestart(t *testing.T) {
	disks := []iscsiDisk{{
		imgPath:       "/tmp/worker0-disk0.img",
		backstoreName: "c-worker0-disk0",
		targetIQN:     "iqn.2003-01.local.rooket:c-worker0-disk0",
	}}
	initIQN := "iqn.2003-01.local.rooket:initiator"

	has := func(steps []privStep, argv ...string) bool {
		for _, s := range steps {
			if slices.Equal(s.argv, argv) {
				return true
			}
		}
		return false
	}

	with := buildISCSISteps(initIQN, disks, 10, true)
	if !has(with, "tee", "/etc/iscsi/initiatorname.iscsi") {
		t.Error("writeInitiator=true omitted the tee step")
	}
	if !has(with, "systemctl", "restart", "iscsid") {
		t.Error("writeInitiator=true omitted the iscsid restart")
	}

	// A run cut off between the two leaves iscsid with the old name, and no
	// later run restarts it: nothing may come between them, nor start iscsid
	// with the old name first.
	if !slices.Equal(with[0].argv, []string{"tee", "/etc/iscsi/initiatorname.iscsi"}) ||
		!slices.Equal(with[1].argv, []string{"systemctl", "restart", "iscsid"}) {
		t.Errorf("the steps begin with %q and %q, want the write and then the restart", with[0].argv, with[1].argv)
	}

	without := buildISCSISteps(initIQN, disks, 10, false)
	if has(without, "tee", "/etc/iscsi/initiatorname.iscsi") {
		t.Error("writeInitiator=false emitted the tee step")
	}
	if has(without, "systemctl", "restart", "iscsid") {
		t.Error("writeInitiator=false emitted the iscsid restart")
	}
	if !has(without, "systemctl", "start", "iscsid") {
		t.Error("writeInitiator=false dropped the unconditional iscsid start")
	}
}

// --login is a no-op on a target the initiator already has a session with, so
// a LUN added to that target after the session was established is never
// scanned in by --login alone. A per-disk rescan after --login is the actual
// recovery; this must appear for every disk, in both writeInitiator states,
// and only after --login.
func TestBuildISCSIStepsRescansAfterLogin(t *testing.T) {
	disks := []iscsiDisk{
		{targetIQN: "iqn.2003-01.local.rooket:c-worker0-disk0"},
		{targetIQN: "iqn.2003-01.local.rooket:c-worker1-disk0"},
	}
	initIQN := "iqn.2003-01.local.rooket:initiator"

	for _, write := range []bool{true, false} {
		steps := buildISCSISteps(initIQN, disks, 10, write)

		// One login each, in the order of disks, which is the order the
		// kernel names them in.
		loginIdx := -1
		var logins []string
		for i, s := range steps {
			if slices.Contains(s.argv, "--login") {
				loginIdx = i
				logins = append(logins, strings.Join(s.argv, " "))
			}
		}
		wantLogins := []string{
			"iscsiadm -m node -T " + disks[0].targetIQN + " --login",
			"iscsiadm -m node -T " + disks[1].targetIQN + " --login",
		}
		if !slices.Equal(logins, wantLogins) {
			t.Fatalf("writeInitiator=%v: logins = %q, want %q", write, logins, wantLogins)
		}

		for _, d := range disks {
			want := []string{"iscsiadm", "-m", "node", "-T", d.targetIQN, "-R"}
			idx := -1
			for i, s := range steps {
				if slices.Equal(s.argv, want) {
					idx = i
					break
				}
			}
			if idx == -1 {
				t.Errorf("writeInitiator=%v: no rescan step for %s", write, d.targetIQN)
				continue
			}
			if idx <= loginIdx {
				t.Errorf("writeInitiator=%v: rescan step for %s at index %d is not after --login at index %d", write, d.targetIQN, idx, loginIdx)
			}
			if !steps[idx].ignoreErr {
				t.Errorf("writeInitiator=%v: rescan step for %s must tolerate failure like --login does", write, d.targetIQN)
			}
		}
	}
}
