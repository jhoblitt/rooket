// No build tag: this runs in the plain `go test` unit job, unlike the rest of
// the e2e package. See health.go.

package e2e

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
)

// fakeSysBlock lays out a sysfs block directory: each device a directory, and
// each attached loop device with the loop/backing_file the kernel gives it.
func fakeSysBlock(t *testing.T, devices []string, backing map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	for _, dev := range devices {
		if err := os.MkdirAll(filepath.Join(dir, dev), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for dev, file := range backing {
		loop := filepath.Join(dir, dev, "loop")
		if err := os.MkdirAll(loop, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(loop, "backing_file"), []byte(file+"\n"), 0o444); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

// The devices a GitHub runner's snaps hold, beside a free loop device and a
// disk: only the attached loop devices count.
func TestAttachedLoops(t *testing.T) {
	dir := fakeSysBlock(t, []string{"loop0", "loop1", "loop2", "sda"}, map[string]string{
		"loop1": "/var/lib/snapd/snaps/snapd_28332.snap",
		"loop0": "/var/lib/snapd/snaps/core22_3129.snap",
	})

	got, err := attachedLoops(dir)
	want := []string{
		"loop0 /var/lib/snapd/snaps/core22_3129.snap",
		"loop1 /var/lib/snapd/snaps/snapd_28332.snap",
	}
	if err != nil || !slices.Equal(got, want) {
		t.Errorf("attachedLoops = (%q, %v), want (%q, nil)", got, err, want)
	}
}

func TestAttachedLoopsOnAHostWithNone(t *testing.T) {
	got, err := attachedLoops(fakeSysBlock(t, []string{"loop0", "sda"}, nil))
	if err != nil || len(got) != 0 {
		t.Errorf("attachedLoops = (%q, %v), want none", got, err)
	}
}

func TestLoopsSince(t *testing.T) {
	snaps := []string{
		"loop0 /var/lib/snapd/snaps/core22_3129.snap",
		"loop1 /var/lib/snapd/snaps/snapd_28332.snap",
	}
	cases := []struct {
		name        string
		before, now []string
		want        []string
	}{
		{"the host's own devices are not the bring-up's", snaps, snaps, nil},
		{"none before and none now", nil, nil, nil},
		{"a device gone since is not one attached", snaps, snaps[:1], nil},
		{
			"a device attached since",
			snaps, append(slices.Clone(snaps), "loop2 /var/lib/rook/osd.img"),
			[]string{"loop2 /var/lib/rook/osd.img"},
		},
		{
			"a device reattached to another file",
			snaps, []string{snaps[0], "loop1 /var/lib/rook/osd.img"},
			[]string{"loop1 /var/lib/rook/osd.img"},
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := loopsSince(c.before, c.now); !slices.Equal(got, c.want) {
				t.Errorf("loopsSince(%q, %q) = %q, want %q", c.before, c.now, got, c.want)
			}
		})
	}
}

func TestAddrFamilies(t *testing.T) {
	cases := []struct {
		name  string
		addrs []string
		want  []string
	}{
		{"single-stack IPv4", []string{"10.244.1.7"}, []string{"ipv4"}},
		{"dual stack, IPv4 primary", []string{"10.89.0.40", "fc00:f853:ccd:e793::28"}, []string{"ipv4", "ipv6"}},
		{"dual stack, IPv6 primary", []string{"fd00:10:244:1::7", "10.244.1.7"}, []string{"ipv6", "ipv4"}},
		{"no addresses", nil, []string{}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, err := addrFamilies(c.addrs)
			if err != nil || !slices.Equal(got, c.want) {
				t.Errorf("addrFamilies(%q) = (%q, %v), want (%q, nil)", c.addrs, got, err, c.want)
			}
		})
	}

	// kubectl's output when a jsonpath matched nothing, or printed an error
	// into the stream the spec reads, must not pass for an address list.
	if got, err := addrFamilies([]string{"10.244.1.7", "<none>"}); err == nil {
		t.Errorf("addrFamilies with a non-address = (%q, nil), want an error", got)
	}
}

func TestClusterFamilies(t *testing.T) {
	for ipFamily, want := range map[string][]string{
		"":          {"ipv4"},
		"ipv4":      {"ipv4"},
		"dual":      {"ipv4", "ipv6"},
		"dual-ipv6": {"ipv6", "ipv4"},
	} {
		got, err := clusterFamilies(ipFamily)
		if err != nil || !slices.Equal(got, want) {
			t.Errorf("clusterFamilies(%q) = (%q, %v), want (%q, nil)", ipFamily, got, err, want)
		}
	}
	// A typo in ROOKET_IP_FAMILY must fail the spec, not have it assert the
	// default against a cluster rooket refused to build.
	if got, err := clusterFamilies("dual-stack"); err == nil {
		t.Errorf("clusterFamilies(dual-stack) = (%q, nil), want an error", got)
	}
}

func TestPgsSettledEnough(t *testing.T) {
	// The exact line that flaked CI: 264/265, one PG peering. Functionally
	// healthy (data flowing) and one short — must count as settled.
	const flaked = "265 pgs: 1 peering, 264 active+clean; 621 KiB data, 137 MiB used, 30 GiB / 30 GiB avail; 1.2 KiB/s rd, 2 op/s"

	// The other line that failed CI, on a cluster that was fully healthy: all
	// 265 PGs are active+clean, 6 of them additionally scrubbing.
	const scrubbing = "265 pgs: 6 active+clean+scrubbing, 259 active+clean; 3.8 MiB data, 196 MiB used, 30 GiB / 30 GiB avail; 938 B/s rd, 1 op/s"

	cases := []struct {
		name string
		in   string
		want bool
	}{
		{"all clean", "265 pgs: 265 active+clean", true},
		{"scrubbing PGs are clean, the CI failure", scrubbing, true},
		{"deep scrubbing is clean too", "265 pgs: 3 active+clean+scrubbing+deep, 262 active+clean", true},
		{"every PG scrubbing", "265 pgs: 265 active+clean+scrubbing", true},
		{"scrubbing does not mask a real straggler", "265 pgs: 6 active+clean+scrubbing, 256 active+clean, 3 peering", false},
		{"one peering, the CI flake", flaked, true},
		{"two short on a ~265 cluster", "265 pgs: 2 peering, 263 active+clean", true},
		{"three short exceeds ~1% tolerance", "265 pgs: 3 peering, 262 active+clean", false},
		{"small cluster, one short is tolerated", "64 pgs: 1 peering, 63 active+clean", true},
		{"small cluster, two short is not", "64 pgs: 2 peering, 62 active+clean", false},
		{"large cluster, six short is ~1% and tolerated", "600 pgs: 6 peering, 594 active+clean", true},
		{"large cluster, seven short is not", "600 pgs: 7 peering, 593 active+clean", false},
		{"half the cluster stuck is a real failure", "265 pgs: 130 peering, 135 active+clean", false},
		{"nothing clean yet", "265 pgs: 265 creating", false},
		{"no pg total", "waiting for the mgr", false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, detail := pgsSettledEnough(c.in)
			if got != c.want {
				t.Errorf("pgsSettledEnough(%q) = %v (detail=%q), want %v", c.in, got, detail, c.want)
			}
			if !got && detail == "" {
				t.Errorf("a not-settled result must carry a detail message for the assertion")
			}
		})
	}
}
