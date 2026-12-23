package vm

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestAvailableMiB(t *testing.T) {
	for _, tc := range []struct {
		name    string
		meminfo string // "" for no file at all
		want    int
		wantErr bool
	}{
		{
			name: "a host's meminfo",
			meminfo: "MemTotal:       65536000 kB\nMemFree:         1234567 kB\n" +
				"MemAvailable:   32768000 kB\nBuffers:          123456 kB\nCached:         20000000 kB\n",
			want: 32000,
		},
		{name: "a part of a MiB is not available", meminfo: "MemAvailable:       2047 kB\n", want: 1},
		{name: "no MemAvailable line", meminfo: "MemTotal:       65536000 kB\nMemFree:         1234567 kB\n", wantErr: true},
		{name: "a value that is not a number", meminfo: "MemAvailable:   lots kB\n", wantErr: true},
		{name: "no file", wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "meminfo")
			if tc.meminfo != "" {
				if err := os.WriteFile(path, []byte(tc.meminfo), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			got, err := AvailableMiB(path)
			if (err != nil) != tc.wantErr {
				t.Fatalf("AvailableMiB = %d, %v; want error %v", got, err, tc.wantErr)
			}
			if err == nil && got != tc.want {
				t.Errorf("AvailableMiB = %d, want %d", got, tc.want)
			}
			if err != nil && !strings.Contains(err.Error(), path) {
				t.Errorf("AvailableMiB error %q does not name %s", err, path)
			}
		})
	}
}

// dommemstat is what virsh dommemstat prints, in the C locale, for a running
// domain with a balloon device whose QEMU process holds 4 GiB.
const dommemstat = `actual 16777216
swap_in 0
swap_out 0
major_fault 812
minor_fault 1739450
unused 11534336
available 16393532
usable 12026276
last_update 1733650000
disk_caches 2087696
hugetlb_pgalloc 0
hugetlb_pgfail 0
rss 4194304
`

func TestResidentMiB(t *testing.T) {
	for _, tc := range []struct {
		name    string
		body    string
		want    int
		wantErr bool
	}{
		{name: "running", body: "printf '%s' '" + dommemstat + "'", want: 4096},
		{name: "running, without a balloon", body: "echo 'rss 1048576'", want: 1024},
		{name: "no such domain", body: failAbsent, want: 0},
		{
			name: "shut off",
			body: `printf "error: Failed to get memory statistics for domain 'rooket-foo'\nerror: Requested operation is not valid: domain is not running\n" >&2; exit 1`,
			want: 0,
		},
		{name: "libvirt unreachable", body: failNoLibvirt, wantErr: true},
		{name: "no resident size", body: "echo 'actual 16777216'", wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			logPath := stubVirsh(t, tc.body)
			got, err := ResidentMiB(io.Discard, "foo")
			if (err != nil) != tc.wantErr {
				t.Fatalf("ResidentMiB = %d, %v; want error %v", got, err, tc.wantErr)
			}
			if got != tc.want {
				t.Errorf("ResidentMiB = %d, want %d", got, tc.want)
			}
			if err != nil && !strings.Contains(err.Error(), "rooket-foo") {
				t.Errorf("ResidentMiB error %q does not name the domain", err)
			}
			if calls := virshCalls(t, logPath); !slices.Equal(calls, []string{"-c qemu:///session dommemstat rooket-foo"}) {
				t.Errorf("virsh calls = %q", calls)
			}
		})
	}
}

// virsh translates the messages ResidentMiB reads to tell a domain that is not
// running from a failure.
func TestResidentMiBReadsTheCLocale(t *testing.T) {
	t.Setenv("LC_ALL", "de_DE.UTF-8")
	locales := filepath.Join(t.TempDir(), "locales")
	stubVirsh(t, fmt.Sprintf(`printf '%%s\n' "$LC_ALL" >> %q
echo 'rss 1048576'`, locales))

	if _, err := ResidentMiB(io.Discard, "foo"); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(locales)
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Fields(string(b)); !slices.Equal(got, []string{"C"}) {
		t.Errorf("virsh ran with LC_ALL %q, want C", got)
	}
}
