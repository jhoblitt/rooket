package vm

import (
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
)

// AvailableMiB reads MemAvailable from the given meminfo file.
func AvailableMiB(meminfoPath string) (int, error) {
	data, err := os.ReadFile(meminfoPath)
	if err != nil {
		return 0, fmt.Errorf("reading the host's available memory: %w", err)
	}
	for line := range strings.Lines(string(data)) {
		name, value, ok := strings.Cut(line, ":")
		if !ok || name != "MemAvailable" {
			continue
		}
		v, inKB := strings.CutSuffix(strings.TrimSpace(value), " kB")
		kib, err := strconv.Atoi(strings.TrimSpace(v))
		if !inKB || err != nil || kib < 0 {
			return 0, fmt.Errorf("reading the host's available memory from %s: %q is not a size in kB", meminfoPath, strings.TrimSpace(line))
		}
		return kib / 1024, nil
	}
	return 0, fmt.Errorf("reading the host's available memory: %s has no MemAvailable line", meminfoPath)
}

// ResidentMiB is the resident size of a running domain's QEMU process, 0 if it is not running.
func ResidentMiB(w io.Writer, cluster string) (int, error) {
	out, err := virsh(w, "dommemstat", DomainName(cluster))
	if stderrHas(err, errNoDomain) || stderrHas(err, errNotRunning) {
		return 0, nil
	}
	if err != nil {
		return 0, withStderr("reading the memory statistics of "+DomainName(cluster), err)
	}
	// One "<statistic> <value>" per line; rss is in KiB.
	for line := range strings.Lines(out) {
		f := strings.Fields(line)
		if len(f) != 2 || f[0] != "rss" {
			continue
		}
		kib, err := strconv.Atoi(f[1])
		if err != nil || kib < 0 {
			return 0, fmt.Errorf("reading the resident size of %s: %q is not a size in KiB", DomainName(cluster), f[1])
		}
		return kib / 1024, nil
	}
	return 0, fmt.Errorf("reading the resident size of %s: virsh dommemstat reported none", DomainName(cluster))
}
