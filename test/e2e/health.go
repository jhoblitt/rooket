// This file carries no build tag on purpose: the rest of the e2e package is
// gated behind //go:build e2e and so never runs under the plain `go test`
// unit job. Pure helpers with interesting logic live here instead, where that
// job compiles and tests them deterministically without standing up a cluster.

package e2e

import (
	"errors"
	"fmt"
	"io/fs"
	"net/netip"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
)

var (
	rePgsTotal = regexp.MustCompile(`(\d+)\s+pgs:`)
	// Matched against every state group, not just the first: `ceph pg stat`
	// lists one "<count> <state>" group per distinct state, and the states
	// that EXTEND active+clean — +scrubbing, +scrubbing+deep, +snaptrim — get
	// their own group, listed ahead of the plain one. Reading a single match
	// bound to whichever came first, so a cluster with a scrub running
	// reported only its scrubbing PGs as clean ("only 6/265") and the check
	// failed for its whole window on a cluster that was entirely healthy.
	rePgsClean = regexp.MustCompile(`(\d+)\s+active\+clean`)
)

// pgSettleTolerance is how many placement groups may still be short of
// active+clean and the cluster still count as settled. Rook creates the RGW
// and CephFS metadata pools last, so a PG or two is often still peering or
// activating when settling is otherwise complete; demanding a pristine 100% at
// one sampled instant is what made this check flaky. The data-path specs
// (PVC bind, pod I/O) are the real functional gate, so a small transient
// remainder is fine here — scaled to the cluster so it stays ~1% rather than a
// fixed fraction that means different things at 60 vs 600 PGs.
func pgSettleTolerance(total int) int {
	if t := total / 100; t > 1 {
		return t
	}
	return 1
}

// pgsSettledEnough parses `ceph pg stat` output and reports whether the cluster
// is settled enough to proceed: every PG active+clean, or all but a tolerated
// transient remainder (see pgSettleTolerance). The returned detail is the
// human-readable reason when it is not, for the assertion message.
func pgsSettledEnough(statOut string) (bool, string) {
	tot := rePgsTotal.FindStringSubmatch(statOut)
	cln := rePgsClean.FindAllStringSubmatch(statOut, -1)
	if tot == nil {
		return false, "no pg total in:\n" + statOut
	}
	if len(cln) == 0 {
		// No "active+clean" at all — nothing has settled yet.
		return false, "no active+clean pgs in:\n" + statOut
	}
	total := mustAtoi(tot[1])
	clean := 0
	for _, g := range cln {
		clean += mustAtoi(g[1])
	}
	if clean >= total {
		return true, ""
	}
	if total-clean <= pgSettleTolerance(total) {
		return true, ""
	}
	return false, fmt.Sprintf("only %d/%d PGs active+clean (tolerate %d short):\n%s",
		clean, total, pgSettleTolerance(total), statOut)
}

// clusterFamilies returns the address families, the primary one first, that a
// cluster created with the given --ip-family puts its nodes and pods on. An
// empty value is the flag left unset.
func clusterFamilies(ipFamily string) ([]string, error) {
	switch ipFamily {
	case "", "ipv4":
		return []string{"ipv4"}, nil
	case "dual":
		return []string{"ipv4", "ipv6"}, nil
	case "dual-ipv6":
		return []string{"ipv6", "ipv4"}, nil
	}
	return nil, fmt.Errorf("ROOKET_IP_FAMILY=%q is not an --ip-family this suite knows", ipFamily)
}

// addrFamilies names the family of each address, in order. Kubernetes lists a
// node's InternalIPs and a pod's podIPs with the primary family first, so for
// those the result is the cluster's families as clusterFamilies gives them.
func addrFamilies(addrs []string) ([]string, error) {
	families := make([]string, 0, len(addrs))
	for _, a := range addrs {
		ip, err := netip.ParseAddr(a)
		if err != nil {
			return nil, fmt.Errorf("address %q: %w", a, err)
		}
		if ip.Is4() {
			families = append(families, "ipv4")
		} else {
			families = append(families, "ipv6")
		}
	}
	return families, nil
}

// sysBlock is where the kernel lists the host's block devices.
const sysBlock = "/sys/block"

// attachedLoops returns the loop devices attached under a sysfs block
// directory, each as "<device> <backing file>", sorted. The kernel gives a
// loop device its backing_file attribute only while a file is attached, so one
// without it is free and is left out.
func attachedLoops(sysBlock string) ([]string, error) {
	files, err := filepath.Glob(filepath.Join(sysBlock, "loop*", "loop", "backing_file"))
	if err != nil {
		return nil, err
	}
	loops := make([]string, 0, len(files))
	for _, f := range files {
		backing, err := os.ReadFile(f)
		if errors.Is(err, fs.ErrNotExist) {
			// Detached between the glob and the read.
			continue
		}
		if err != nil {
			return nil, err
		}
		dev := filepath.Base(filepath.Dir(filepath.Dir(f)))
		loops = append(loops, dev+" "+strings.TrimSpace(string(backing)))
	}
	slices.Sort(loops)
	return loops, nil
}

// loopsSince returns the loop devices of now that before does not hold: the
// ones attached, or attached to another file, in between.
func loopsSince(before, now []string) []string {
	var added []string
	for _, l := range now {
		if !slices.Contains(before, l) {
			added = append(added, l)
		}
	}
	return added
}

// mustAtoi converts a regexp-captured \d+ group; the pattern guarantees digits,
// so a parse error is impossible and treated as zero.
func mustAtoi(s string) int {
	n := 0
	for _, r := range s {
		if r < '0' || r > '9' {
			return 0
		}
		n = n*10 + int(r-'0')
	}
	return n
}
