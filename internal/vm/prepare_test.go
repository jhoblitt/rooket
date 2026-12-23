package vm

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

// recipeVersionOf is RecipeVersion as computed here, from the asset files on
// disk: each in name order as its name, length and content, then the three
// tool pins' checksums.
func recipeVersionOf(t *testing.T, kind, kubectl, helm Pin) string {
	t.Helper()
	entries, err := os.ReadDir("assets")
	if err != nil {
		t.Fatal(err)
	}
	h := sha256.New()
	for _, e := range entries {
		b, err := os.ReadFile(filepath.Join("assets", e.Name()))
		if err != nil {
			t.Fatal(err)
		}
		fmt.Fprintf(h, "%s\x00%d\x00", e.Name(), len(b))
		h.Write(b)
	}
	for _, p := range []Pin{kind, kubectl, helm} {
		fmt.Fprintf(h, "%s\x00", p.SHA256)
	}
	return hex.EncodeToString(h.Sum(nil))[:12]
}

func TestRecipeVersionTracksAssets(t *testing.T) {
	v := RecipeVersion()
	if !regexp.MustCompile(`^[0-9a-f]{12}$`).MatchString(v) {
		t.Fatalf("RecipeVersion = %q, want 12 lowercase hex characters", v)
	}
	if want := recipeVersionOf(t, KindTool, KubectlTool, HelmTool); v != want {
		t.Errorf("RecipeVersion = %s, want %s from every file in assets/ and the tool pins", v, want)
	}

	// The image holds the tools, so a new one is a new image.
	newer := Pin{URLs: KubectlTool.URLs, SHA256: strings.Repeat("0", 64)}
	pinTools(t, KindTool, newer, HelmTool)
	again := RecipeVersion()
	if again == v {
		t.Errorf("RecipeVersion stayed %s when the kubectl pin changed", v)
	}
	if want := recipeVersionOf(t, KindTool, newer, HelmTool); again != want {
		t.Errorf("RecipeVersion = %s after the kubectl pin changed, want %s", again, want)
	}
}

func TestIsBakeCluster(t *testing.T) {
	for name, want := range map[string]bool{
		BakeCluster(): true,
		"bake-1":      true,
		"bake-":       false,
		"bake":        false,
		"bake-12a":    false,
		"bake--1":     false,
		"xbake-1":     false,
		"rgw-bake-1":  false,
	} {
		if got := IsBakeCluster(name); got != want {
			t.Errorf("IsBakeCluster(%q) = %v, want %v", name, got, want)
		}
	}
}

func embedded(t *testing.T, name string) string {
	t.Helper()
	b, err := assets.ReadFile("assets/" + name)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// recipeCommands returns the recipe's commands in order, with comments and
// blank lines dropped and continued lines joined.
func recipeCommands(t *testing.T) []string {
	t.Helper()
	var cmds []string
	var cont string
	for line := range strings.Lines(embedded(t, "recipe.sh")) {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if joined, ok := strings.CutSuffix(line, `\`); ok {
			cont += joined
			continue
		}
		cmds = append(cmds, cont+line)
		cont = ""
	}
	return cmds
}

func TestRecipeNamesTheDataDiskBySerial(t *testing.T) {
	want := "/dev/disk/by-id/virtio-" + DataDiskSerial +
		" /var/lib/containers xfs defaults,nofail,x-systemd.makefs,x-systemd.device-timeout=10s 0 0"
	if !strings.Contains(embedded(t, "recipe.sh"), want) {
		t.Errorf("the recipe does not hold the fstab line %q", want)
	}
}

func TestRecipeInstallsByName(t *testing.T) {
	var dnf []string
	for _, c := range recipeCommands(t) {
		if strings.HasPrefix(c, "dnf ") && c != "dnf clean all" {
			dnf = append(dnf, c)
		}
	}
	if len(dnf) != 1 {
		t.Fatalf("the recipe runs dnf %d times, want one transaction: %q", len(dnf), dnf)
	}
	args := strings.Fields(dnf[0])[1:]
	if args[0] != "install" {
		t.Fatalf("the recipe runs %q, want dnf install", dnf[0])
	}
	for _, flag := range []string{"-y", "--setopt=install_weak_deps=False"} {
		if !slices.Contains(args, flag) {
			t.Errorf("%q lacks %s", dnf[0], flag)
		}
	}
	var pkgs []string
	for _, a := range args[1:] {
		if !strings.HasPrefix(a, "-") {
			pkgs = append(pkgs, a)
		}
	}
	slices.Sort(pkgs)
	// nftables, podman and xfsprogs are named although the stock image may
	// carry them: the guard needs nft, kind needs podman, and the data disk
	// is formatted with mkfs.xfs.
	want := []string{"iscsi-initiator-utils", "lvm2", "nftables", "podman", "targetcli", "xfsprogs"}
	if !slices.Equal(pkgs, want) {
		t.Errorf("dnf installs %q, want %q", pkgs, want)
	}
}

// iscsi.service logs in at boot to every target whose node is not manual, all
// at once, and disks that come back in another order cost the cluster.
func TestRecipeLeavesTheLoginsToRooket(t *testing.T) {
	cmds := recipeCommands(t)
	set := slices.Index(cmds, `sed -i 's/^node\.startup *=.*/node.startup = manual/' /etc/iscsi/iscsid.conf`)
	check := slices.Index(cmds, "grep -qx 'node.startup = manual' /etc/iscsi/iscsid.conf")
	if set < 0 || check < set {
		t.Errorf("the recipe runs %q, want it to make iSCSI nodes manual and then check that it did", cmds)
	}
}

// The stock limit on inotify instances is too low for three workers and Ceph:
// after a restart of the VM, kube-proxy and the registry could not start.
func TestRecipeRaisesTheInotifyLimits(t *testing.T) {
	cmds := recipeCommands(t)
	at := slices.Index(cmds, "cat >/etc/sysctl.d/90-rooket.conf <<'EOF'")
	if at < 0 {
		t.Fatalf("the recipe runs %q, want it to write /etc/sysctl.d/90-rooket.conf", cmds)
	}
	for _, want := range []string{"fs.inotify.max_user_instances = 8192", "fs.inotify.max_user_watches = 524288"} {
		if !slices.Contains(cmds[at:], want) {
			t.Errorf("the recipe does not set %s", want)
		}
	}
}

// With the stock 30 s, a VM cut off soon after an image was pulled comes back
// with the image's files empty.
func TestRecipeWritesToDiskSoon(t *testing.T) {
	cmds := recipeCommands(t)
	at := slices.Index(cmds, "cat >/etc/sysctl.d/91-rooket-writeback.conf <<'EOF'")
	if at < 0 {
		t.Fatalf("the recipe runs %q, want it to write /etc/sysctl.d/91-rooket-writeback.conf", cmds)
	}
	for _, want := range []string{"vm.dirty_expire_centisecs = 100", "vm.dirty_writeback_centisecs = 100"} {
		if !slices.Contains(cmds[at:], want) {
			t.Errorf("the recipe does not set %s", want)
		}
	}
}

// Nothing in a node's container can load the modules kube-proxy serves IPv6
// Services through.
func TestRecipeLoadsTheIPv6ServiceModules(t *testing.T) {
	want := `printf '%s\n' ip6table_filter ip6table_mangle ip6table_nat >/etc/modules-load.d/90-rooket.conf`
	if cmds := recipeCommands(t); !slices.Contains(cmds, want) {
		t.Errorf("the recipe runs %q, want %q", cmds, want)
	}
}

// A root disk made anew must find the networks the containers on the data disk
// are attached to, or none of them starts.
func TestRecipeKeepsNetworksOnTheDataDisk(t *testing.T) {
	cmds := recipeCommands(t)
	at := slices.Index(cmds, "cat >/etc/containers/containers.conf.d/90-rooket.conf <<'EOF'")
	if at < 0 {
		t.Fatalf("the recipe runs %q, want it to write podman's configuration", cmds)
	}
	want := []string{"[network]", `network_config_dir = "/var/lib/containers/networks"`, "EOF"}
	if got := cmds[at+1:]; len(got) < len(want) || !slices.Equal(got[:len(want)], want) {
		t.Errorf("podman's configuration is %q, want %q", got[:min(len(got), len(want))], want)
	}
}

// A machine's identity cleared before anything that can bring it back, such as
// a unit enabled after it, would be no identity cleared at all; and a deleted
// or "uninitialized" machine-id makes every VM's first boot re-apply presets.
func TestRecipeClearsIdentityLast(t *testing.T) {
	cmds := recipeCommands(t)
	identity := []string{
		"truncate -s 0 /etc/machine-id",
		"rm -f /etc/ssh/ssh_host_*",
		"rm -f /root/.ssh/authorized_keys",
	}
	first := len(cmds)
	for _, id := range identity {
		i := slices.Index(cmds, id)
		if i < 0 {
			t.Fatalf("the recipe lacks %q", id)
		}
		first = min(first, i)
	}
	for _, c := range cmds {
		if strings.Contains(c, "/etc/machine-id") && c != identity[0] {
			t.Errorf("the recipe runs %q; the machine ID must only be emptied", c)
		}
	}
	for _, c := range cmds[:first] {
		if slices.Contains(identity, c) {
			t.Errorf("%q comes before the rest of the identity is cleared", c)
		}
	}
	var tail []string
	for _, c := range cmds[first:] {
		if !slices.Contains(identity, c) {
			tail = append(tail, strings.Fields(c)[0])
		}
	}
	// What may follow: removing the copied files, trimming, and syncing.
	if want := []string{"rm", "fstrim", "sync"}; !slices.Equal(tail, want) {
		t.Errorf("after clearing the identity the recipe runs %q, want only %q", tail, want)
	}
}

// The repositories' metadata dnf keeps would otherwise be in every host's
// image.
func TestRecipeCleansDNFAfterInstalling(t *testing.T) {
	cmds := recipeCommands(t)
	clean := slices.Index(cmds, "dnf clean all")
	if clean < 0 {
		t.Fatal("the recipe does not run dnf clean all")
	}
	for _, c := range cmds[clean+1:] {
		if strings.HasPrefix(c, "dnf ") {
			t.Errorf("%q runs after dnf clean all", c)
		}
	}
	removeBake := slices.Index(cmds, `rm -rf -- "$bake"`)
	if removeBake < 0 || clean > removeBake {
		t.Errorf("dnf clean all is command %d, want it before the bake directory is removed (%d)", clean, removeBake)
	}
}

func TestRecipeParses(t *testing.T) {
	cmd := exec.Command("bash", "-n")
	cmd.Stdin = strings.NewReader(embedded(t, "recipe.sh"))
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Errorf("bash -n: %v: %s", err, out)
	}
	if first := recipeCommands(t)[0]; first != "set -euo pipefail" {
		t.Errorf("the recipe begins with %q, want set -euo pipefail so that a failed step fails the build", first)
	}
}

// unitSettings returns a unit file's settings, each key's values in order.
func unitSettings(unit string) map[string][]string {
	s := map[string][]string{}
	for line := range strings.Lines(unit) {
		line = strings.TrimSpace(line)
		if k, v, ok := strings.Cut(line, "="); ok && !strings.HasPrefix(line, "#") {
			s[k] = append(s[k], v)
		}
	}
	return s
}

// recipeSymlinkTarget returns where the recipe points rooket's state root.
func recipeSymlinkTarget(t *testing.T) string {
	t.Helper()
	for _, c := range recipeCommands(t) {
		f := strings.Fields(c)
		if f[0] == "ln" && f[len(f)-1] == "/root/.local/share/rooket" {
			return f[len(f)-2]
		}
	}
	t.Fatal("the recipe does not link /root/.local/share/rooket")
	return ""
}

func TestUnitsRunAtBoot(t *testing.T) {
	for _, tc := range []struct {
		unit string
		want map[string]string
	}{
		{"rooket-guard.service", map[string]string{
			"Type":            "oneshot",
			"RemainAfterExit": "yes",
			"Wants":           "network-online.target",
			"After":           "network-online.target",
			// sshd waits for the guard, so the host cannot log in to a
			// guest whose guard has not loaded yet.
			"Before":    "multi-user.target sshd.service",
			"ExecStart": "/usr/local/sbin/rooket-guard",
			"WantedBy":  "multi-user.target",
		}},
		{"rooket-guard-follow.service", map[string]string{
			"After":     "rooket-guard.service",
			"ExecStart": "/usr/local/sbin/rooket-guard --follow",
			"Restart":   "always",
			"WantedBy":  "multi-user.target",
		}},
		// The link to the state directory dangles until the directory exists
		// on the data disk, and rooket fails on a dangling state root; sshd
		// waits for it so the host cannot run rooket before it exists.
		{"rooket-state.service", map[string]string{
			"Type":              "oneshot",
			"RemainAfterExit":   "yes",
			"RequiresMountsFor": "/var/lib/containers",
			"Before":            "sshd.service",
			"ExecStartPre":      "-/usr/bin/rm -f /var/lib/containers/storage/overlay/.has-mount-program",
			"ExecStart":         "/usr/bin/mkdir -p " + recipeSymlinkTarget(t),
			"WantedBy":          "multi-user.target",
		}},
	} {
		t.Run(tc.unit, func(t *testing.T) {
			got := unitSettings(embedded(t, tc.unit))
			for k, v := range tc.want {
				if !slices.Equal(got[k], []string{v}) {
					t.Errorf("%s = %q, want %q", k, got[k], v)
				}
			}
			cmds := recipeCommands(t)
			if !slices.ContainsFunc(cmds, func(c string) bool {
				f := strings.Fields(c)
				return f[0] == "install" && f[len(f)-1] == "/etc/systemd/system/"+tc.unit
			}) {
				t.Errorf("the recipe does not install %s into /etc/systemd/system", tc.unit)
			}
			if !slices.Contains(cmds, "systemctl enable "+tc.unit) {
				t.Errorf("the recipe does not enable %s", tc.unit)
			}
		})
	}
	if !slices.ContainsFunc(recipeCommands(t), func(c string) bool {
		f := strings.Fields(c)
		return f[0] == "install" && f[len(f)-1] == "/usr/local/sbin/rooket-guard"
	}) {
		t.Error("the recipe does not install rooket-guard where its unit runs it")
	}
}

// guardRanges are the destinations the guard closes.
var guardRanges = []string{
	"10.0.0.0/8", "172.16.0.0/12", "192.168.0.0/16", "100.64.0.0/10", "169.254.0.0/16",
	"fc00::/7", "fe80::/10",
}

func TestGuardRuleOrder(t *testing.T) {
	var lines []string
	for line := range strings.Lines(embedded(t, "rooket-guard")) {
		if line = strings.TrimSpace(line); !strings.HasPrefix(line, "#") {
			lines = append(lines, line)
		}
	}
	established := slices.IndexFunc(lines, func(l string) bool {
		return strings.HasPrefix(l, "ct state established,related accept")
	})
	if established < 0 {
		t.Fatal("the guard has no rule accepting established connections")
	}
	for i, l := range lines {
		if strings.HasSuffix(l, " drop") && i < established {
			t.Errorf("%q comes before established connections are accepted, and would cut the host's SSH session", l)
		}
	}
	// The gateway is the host's loopback to the guest: closed but for the
	// cache, whatever range its address is in.
	cache := slices.Index(lines, "ip daddr $gateway tcp dport 5000 accept")
	gateway := slices.Index(lines, "ip daddr $gateway drop")
	ranges := slices.IndexFunc(lines, func(l string) bool { return strings.HasPrefix(l, "ip daddr {") })
	if cache < 0 || gateway < cache || gateway > ranges {
		t.Errorf("the gateway's drop is line %d, want it after the cache's accept (%d) and before the range drops (%d)", gateway, cache, ranges)
	}
	text := strings.Join(lines, "\n")
	for _, r := range guardRanges {
		if !strings.Contains(text, r) {
			t.Errorf("the guard does not name %s", r)
		}
	}
}

// guardRun is what came of running the guard against stub ip and nft.
type guardRun struct {
	err      error
	stderr   string
	nftCalls []string // each call's arguments
	nftInput string   // what nft read, over every call
}

// runGuard runs the embedded guard under sh with only stubs on PATH: an ip
// whose answers to the IPv4 and IPv6 default-route queries are ipAnswer and
// ip6Answer, and an nft that records its arguments and input.
//
// Its sleep, which only --follow calls, writes a line to a file ip can read,
// slept in the working directory, and fails the fifth time, which ends it.
func runGuard(t *testing.T, ipAnswer, ip6Answer string, args ...string) guardRun {
	t.Helper()
	dir := t.TempDir()
	calls, input := filepath.Join(dir, "nft.calls"), filepath.Join(dir, "nft.input")
	stubs := map[string]string{
		"ip": fmt.Sprintf("#!/bin/sh\ncase \"$*\" in\n\"-4 route show default\")\n%s\n;;\n\"-6 route show default\")\n%s\n;;\n*) echo \"unexpected ip $*\" >&2; exit 1 ;;\nesac\n",
			ipAnswer, ip6Answer),
		"nft": fmt.Sprintf("#!/bin/sh\nprintf '%%s\\n' \"$*\" >> %q\nwhile IFS= read -r line; do printf '%%s\\n' \"$line\"; done >> %q\n",
			calls, input),
		"sleep":        "#!/bin/sh\necho >> slept\nn=0\nwhile read -r _; do n=$((n+1)); done < slept\n[ $n -lt 5 ]\n",
		"rooket-guard": embedded(t, "rooket-guard"),
	}
	for name, body := range stubs {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	cmd := exec.Command("/bin/sh", append([]string{filepath.Join(dir, "rooket-guard")}, args...)...)
	cmd.Dir = dir
	cmd.Env = []string{"PATH=" + dir}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	r := guardRun{err: cmd.Run(), stderr: stderr.String()}
	if b, err := os.ReadFile(calls); err == nil {
		r.nftCalls = strings.Split(strings.TrimSuffix(string(b), "\n"), "\n")
	}
	if b, err := os.ReadFile(input); err == nil {
		r.nftInput = string(b)
	}
	return r
}

func TestGuardLoadsOneTransaction(t *testing.T) {
	for _, tc := range []struct {
		name                string
		ipAnswer, ip6Answer string
		// The gateways and interface of the routes in use; with no IPv6
		// gateway there is no IPv6 gateway drop.
		gateway, gateway6, iface string
	}{
		{
			name: "a private gateway, the first of two default routes",
			ipAnswer: `echo 'default via 10.0.2.2 dev enp1s0 proto dhcp src 10.0.2.15 metric 100'
echo 'default via 192.168.1.1 dev wlan0 proto dhcp src 192.168.1.20 metric 600'`,
			ip6Answer: "true",
			gateway:   "10.0.2.2",
			iface:     "enp1s0",
		},
		// No range drop covers this gateway, so only its own drop closes the
		// host's loopback.
		{
			name:      "a public gateway",
			ipAnswer:  `echo 'default via 203.0.113.1 dev eth0 proto static metric 100'`,
			ip6Answer: "true",
			gateway:   "203.0.113.1",
			iface:     "eth0",
		},
		{
			name:     "a link-local IPv6 gateway, the first of two default routes",
			ipAnswer: `echo 'default via 10.0.2.2 dev enp1s0 proto dhcp src 10.0.2.15 metric 100'`,
			ip6Answer: `echo 'default via fe80::1 dev enp1s0 proto ra metric 100 pref medium'
echo 'default via fe80::2 dev wlan0 proto ra metric 600 pref medium'`,
			gateway:  "10.0.2.2",
			gateway6: "fe80::1",
			iface:    "enp1s0",
		},
		// The IPv6 gateway is the host's loopback too, and no range drop
		// covers a global one.
		{
			name:      "a global IPv6 gateway",
			ipAnswer:  `echo 'default via 10.0.2.2 dev enp1s0 proto dhcp src 10.0.2.15 metric 100'`,
			ip6Answer: `echo 'default via 2001:db8::1 dev enp1s0 proto static metric 100 pref medium'`,
			gateway:   "10.0.2.2",
			gateway6:  "2001:db8::1",
			iface:     "enp1s0",
		},
		{
			name:      "an IPv6 default route with no gateway",
			ipAnswer:  `echo 'default via 10.0.2.2 dev enp1s0 proto dhcp src 10.0.2.15 metric 100'`,
			ip6Answer: "echo 'default dev wg0 metric 1024 pref medium'",
			gateway:   "10.0.2.2",
			iface:     "enp1s0",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := runGuard(t, tc.ipAnswer, tc.ip6Answer)
			if r.err != nil {
				t.Fatalf("the guard: %v: %s", r.err, r.stderr)
			}
			if !slices.Equal(r.nftCalls, []string{"-f -"}) {
				t.Fatalf("nft ran with %q, want once with -f -, so the rules load in one transaction", r.nftCalls)
			}

			var lines []string
			for line := range strings.Lines(r.nftInput) {
				if line = strings.TrimSpace(line); line != "" {
					lines = append(lines, line)
				}
			}
			if len(lines) < 2 || lines[0] != "destroy table inet rooket" || lines[1] != "table inet rooket {" {
				t.Fatalf("nft read\n%s\nwant the table destroyed and then defined, in that order", r.nftInput)
			}
			chains := map[string][]string{}
			var in string
			for _, l := range lines[2:] {
				switch name, ok := strings.CutPrefix(l, "chain "); {
				case ok:
					in = strings.TrimSuffix(name, " {")
				case l == "}":
					in = ""
				case in != "":
					chains[in] = append(chains[in], l)
				}
			}
			rules := []string{
				"ct state established,related accept",
				`oifname != "` + tc.iface + `" accept`,
				"meta l4proto { tcp, udp } th dport 53 accept",
				"ip daddr " + tc.gateway + " tcp dport 5000 accept",
				"ip daddr " + tc.gateway + " drop",
			}
			if tc.gateway6 != "" {
				rules = append(rules, "ip6 daddr "+tc.gateway6+" drop")
			}
			rules = append(rules,
				"ip daddr { 10.0.0.0/8, 172.16.0.0/12, 192.168.0.0/16, 100.64.0.0/10, 169.254.0.0/16 } drop",
				"ip6 daddr { fc00::/7, fe80::/10 } drop",
			)
			for _, hook := range []string{"output", "forward"} {
				want := append([]string{"type filter hook " + hook + " priority filter; policy accept;"}, rules...)
				if !slices.Equal(chains[hook], want) {
					t.Errorf("chain %s =\n%s\nwant\n%s", hook, strings.Join(chains[hook], "\n"), strings.Join(want, "\n"))
				}
			}
			if got := slices.Sorted(maps.Keys(chains)); !slices.Equal(got, []string{"forward", "output"}) {
				t.Errorf("the table has chains %q, want output and forward only", got)
			}
		})
	}
}

// The IPv6 route comes after the guard has first run. Following it, the guard
// loads the rules once for each gateway it finds, and not again meanwhile.
func TestGuardFollowsTheIPv6Gateway(t *testing.T) {
	r := runGuard(t, `echo 'default via 10.0.2.2 dev enp1s0 proto dhcp metric 100'`,
		`n=0
if [ -e slept ]; then while read -r _; do n=$((n+1)); done < slept; fi
case $n in
0) ;;
1|2) echo 'default via 2001:db8::1 dev enp1s0 proto ra metric 100' ;;
3) ;;
*) echo 'default via 2001:db8::2 dev enp1s0 proto ra metric 100' ;;
esac`, "--follow")
	if !slices.Equal(r.nftCalls, []string{"-f -", "-f -"}) {
		t.Fatalf("nft ran with %q, want twice with -f -; stderr: %s", r.nftCalls, r.stderr)
	}
	first, second, _ := strings.Cut(strings.TrimPrefix(r.nftInput, "destroy table inet rooket"), "destroy table inet rooket")
	for i, load := range []string{first, second} {
		if want := fmt.Sprintf("ip6 daddr 2001:db8::%d drop", i+1); strings.Count(load, want) != 2 {
			t.Errorf("load %d was\n%s\nwant %q in both chains", i+1, load, want)
		}
		if !strings.Contains(load, "ip daddr 10.0.2.2 drop") {
			t.Errorf("load %d was\n%s\nwant the IPv4 gateway closed too", i+1, load)
		}
	}
}

// A guard that installs nothing must not look like one that ran.
func TestGuardFailsWithoutDefaultRoute(t *testing.T) {
	ipv6Route := "echo 'default via fe80::1 dev enp1s0 proto ra metric 100 pref medium'"
	for _, tc := range []struct{ name, ipAnswer, ip6Answer string }{
		{"no default route", "true", ipv6Route},
		{"a default route with no gateway", "echo 'default dev wg0 scope link'", ipv6Route},
		{"ip fails", "echo 'Cannot open netlink socket' >&2; exit 2", ipv6Route},
		{
			"ip fails for IPv6",
			"echo 'default via 10.0.2.2 dev enp1s0 proto dhcp src 10.0.2.15 metric 100'",
			"echo 'Cannot open netlink socket' >&2; exit 2",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := runGuard(t, tc.ipAnswer, tc.ip6Answer)
			if r.err == nil {
				t.Error("the guard exited 0")
			}
			if strings.TrimSpace(r.stderr) == "" {
				t.Error("the guard said nothing on stderr")
			}
			if r.nftCalls != nil {
				t.Errorf("nft ran with %q", r.nftCalls)
			}
		})
	}
}

// stockBody is what the stock image's download holds in these tests.
var stockBody = []byte("a stock image")

// pinStock points the stock image's pin at p for the rest of the test.
func pinStock(t *testing.T, p Pin) {
	t.Helper()
	prev := StockImage
	StockImage = p
	t.Cleanup(func() { StockImage = prev })
}

// bakeDomain is what the tests read of the definition a build gives virsh.
type bakeDomain struct {
	Name      string   `xml:"name"`
	MemoryMiB int      `xml:"memory"`
	VCPUs     int      `xml:"vcpu"`
	OEM       []string `xml:"sysinfo>oemStrings>entry"`
	Disks     []struct {
		Source struct {
			File string `xml:"file,attr"`
		} `xml:"source"`
		Serial string `xml:"serial"`
	} `xml:"devices>disk"`
	Forwards []struct {
		Range struct {
			Start int `xml:"start,attr"`
			To    int `xml:"to,attr"`
		} `xml:"range"`
	} `xml:"devices>interface>portForward"`
	Console struct {
		Path string `xml:"path,attr"`
	} `xml:"devices>serial>source"`
}

func (d bakeDomain) authorizedKey() string {
	for _, e := range d.OEM {
		if k, ok := strings.CutPrefix(e, "io.systemd.credential:ssh.authorized_keys.root="); ok {
			return k
		}
	}
	return ""
}

// bakeHost plays everything a build talks to: virsh and qemu-img, as stubs on
// PATH, and the guest the build boots, as a fake sshd that runs the build's
// commands under a directory standing in for the guest's root. virsh and
// qemu-img calls and guest commands are appended to one log in the order they
// happen.
type bakeHost struct {
	cache string // the cache the build uses
	log   string
	xml   string // where the define stub keeps the definition it was given
	began string // a file the start stub makes: the domain has started
	addr  string // the build's SSH address
	port  int
	root  string // the guest's /

	// Set before the build starts.
	silent  bool   // the guest never answers SSH
	console string // what the guest writes to its console as it boots
	failCmd string // a guest command containing this fails, as on a full disk
	// recipe plays the recipe's run and returns its exit status; nil plays
	// one that succeeds.
	recipe func(stdin io.Reader, stdout, stderr io.Writer) int

	booted bool

	mu     sync.Mutex
	staged map[string]string // the guest's bake directory when the recipe ran
	early  []string          // prepared-* files in the cache when the recipe ran
}

// newBakeHost serves the stock image and the tools, and stubs virsh with
// virshCases, case patterns tried before the defaults: define keeps the
// definition, start lets the guest boot, domstate reports it powered off, and
// anything else succeeds.
func newBakeHost(t *testing.T, virshCases string) *bakeHost {
	t.Helper()
	srv := newFileServer(t, map[string]http.HandlerFunc{"/stock": serve(stockBody)})
	pinStock(t, pinOf(stockBody, srv.URL+"/stock"))
	serveTools(t)

	stubs := t.TempDir()
	h := &bakeHost{
		cache: t.TempDir(),
		log:   filepath.Join(stubs, "calls"),
		xml:   filepath.Join(stubs, "domain.xml"),
		began: filepath.Join(stubs, "started"),
		addr:  freeAddr(t),
		root:  t.TempDir(),
	}
	_, port, err := net.SplitHostPort(h.addr)
	if err != nil {
		t.Fatal(err)
	}
	if h.port, err = strconv.Atoi(port); err != nil {
		t.Fatal(err)
	}
	scripts := map[string]string{
		"virsh": fmt.Sprintf(`#!/bin/sh
printf 'virsh %%s\n' "$*" >> %[1]q
case "$*" in
%[2]s
*" define "*) while IFS= read -r line; do printf '%%s\n' "$line"; done > %[3]q ;;
*" start "*) : > %[4]q ;;
*" domstate "*) echo 'shut off' ;;
esac
`, h.log, virshCases, h.xml, h.began),
		"qemu-img": fmt.Sprintf(`#!/bin/sh
printf 'qemu-img %%s\n' "$*" >> %q
for last; do :; done
echo 'the overlay the guest ran on' > "$last"
`, h.log),
	}
	for name, body := range scripts {
		if err := os.WriteFile(filepath.Join(stubs, name), []byte(body), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", stubs)
	return h
}

// prepare runs Prepared against h, booting the guest once the build has
// started its domain: the guest answers SSH for the key the definition
// carries.
func (h *bakeHost) prepare(t *testing.T, ctx context.Context) (string, error) {
	t.Helper()
	type result struct {
		path string
		err  error
	}
	done := make(chan result, 1)
	go func() {
		path, err := Prepared(ctx, io.Discard, h.cache, h.port)
		done <- result{path, err}
	}()
	for {
		select {
		case r := <-done:
			return r.path, r.err
		case <-time.After(10 * time.Millisecond):
		}
		if h.booted {
			continue
		}
		d, ok := h.domain()
		if !ok {
			continue
		}
		h.booted = true
		console := h.console
		if !h.silent {
			console += printHostKey(startFakeSSHD(t, h.addr, d.authorizedKey(), h.serve))
		}
		if err := os.WriteFile(d.Console.Path, []byte(console), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

// domain returns the definition the build gave virsh, once the domain has
// started.
func (h *bakeHost) domain() (bakeDomain, bool) {
	var d bakeDomain
	if _, err := os.Stat(h.began); err != nil {
		return d, false
	}
	b, err := os.ReadFile(h.xml)
	if err != nil || xml.Unmarshal(b, &d) != nil {
		return d, false
	}
	return d, true
}

func (h *bakeHost) record(line string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	f, err := os.OpenFile(h.log, os.O_WRONLY|os.O_APPEND|os.O_CREATE, 0o644)
	if err != nil {
		panic(err)
	}
	defer f.Close()
	fmt.Fprintln(f, line)
}

// serve is the guest's sshd.
func (h *bakeHost) serve(cmd string, stdin io.Reader, stdout, stderr io.Writer, exit func(int)) {
	h.record("guest " + cmd)
	switch {
	case h.failCmd != "" && strings.Contains(cmd, h.failCmd):
		io.WriteString(stderr, "No space left on device\n")
		exit(1)
	case cmd == "bash "+guestBakeDir+"/recipe.sh":
		h.snapshot()
		if h.recipe == nil {
			io.WriteString(stdout, "Complete!\n")
			exit(0)
			return
		}
		exit(h.recipe(stdin, stdout, stderr))
	case !strings.Contains(cmd, guestBakeDir):
		// Run below on this host, a command that named no path under the
		// bake directory could act on the host's own files.
		io.WriteString(stderr, "the fake guest runs only commands within "+guestBakeDir+"\n")
		exit(127)
	default:
		// A command's input stays open until the client sees it end, so the
		// shell is fed through a pipe: exec would wait for any other reader
		// to reach end of input before reporting the shell's exit.
		in, feed, err := os.Pipe()
		if err != nil {
			fmt.Fprintln(stderr, err)
			exit(127)
			return
		}
		defer in.Close()
		go func() {
			io.Copy(feed, stdin)
			feed.Close()
		}()
		sh := exec.Command("/bin/sh", "-c", strings.ReplaceAll(cmd, guestBakeDir, filepath.Join(h.root, guestBakeDir)))
		sh.Env = []string{"PATH=/usr/bin:/bin"}
		sh.Stdin, sh.Stdout, sh.Stderr = in, stdout, stderr
		err = sh.Run()
		var ee *exec.ExitError
		switch {
		case errors.As(err, &ee):
			exit(ee.ExitCode())
		case err != nil:
			fmt.Fprintln(stderr, err)
			exit(127)
		default:
			exit(0)
		}
	}
}

// snapshot records what the guest's bake directory and the cache hold as the
// recipe starts.
func (h *bakeHost) snapshot() {
	staged := map[string]string{}
	dir := filepath.Join(h.root, guestBakeDir)
	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		b, _ := os.ReadFile(filepath.Join(dir, e.Name()))
		staged[e.Name()] = string(b)
	}
	early, _ := filepath.Glob(filepath.Join(h.cache, "prepared-*"))
	h.mu.Lock()
	defer h.mu.Unlock()
	h.staged, h.early = staged, early
}

func (h *bakeHost) calls(t *testing.T) []string {
	t.Helper()
	h.mu.Lock()
	defer h.mu.Unlock()
	b, err := os.ReadFile(h.log)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	return strings.Split(strings.TrimSuffix(string(b), "\n"), "\n")
}

// steps reads the log as the steps of a build: overlay, then virsh's verbs,
// and recipe. Polling the domain's state and the guest commands that copy
// files in are left out.
func (h *bakeHost) steps(t *testing.T) []string {
	t.Helper()
	var steps []string
	for _, line := range h.calls(t) {
		f := strings.Fields(line)
		switch {
		case f[0] == "qemu-img":
			steps = append(steps, "overlay")
		case f[0] == "virsh" && f[3] != "domstate":
			steps = append(steps, f[3])
		case line == "guest bash "+guestBakeDir+"/recipe.sh":
			steps = append(steps, "recipe")
		}
	}
	return steps
}

// buildFiles lists what builds keep in the cache while they run.
func buildFiles(t *testing.T, cache string) []string {
	t.Helper()
	var left []string
	for _, n := range dirNames(t, cache) {
		if strings.HasPrefix(n, ".bake-") {
			left = append(left, n)
		}
	}
	return left
}

func preparedImages(t *testing.T, cache string) []string {
	t.Helper()
	m, err := filepath.Glob(filepath.Join(cache, "prepared-*"))
	if err != nil {
		t.Fatal(err)
	}
	return m
}

func TestPreparedSequence(t *testing.T) {
	h := newBakeHost(t, "")
	path, err := h.prepare(t, t.Context())
	if err != nil {
		t.Fatalf("Prepared: %v", err)
	}

	if want := filepath.Join(h.cache, "prepared-"+sha256Hex(stockBody)[:12]+"-"+RecipeVersion()+".qcow2"); path != want {
		t.Errorf("Prepared = %s, want %s", path, want)
	}
	assertContent(t, path, []byte("the overlay the guest ran on\n"))
	if got, want := h.steps(t), []string{"overlay", "define", "start", "recipe", "shutdown", "undefine"}; !slices.Equal(got, want) {
		t.Errorf("the build's steps = %q, want %q", got, want)
	}

	// The overlay is on the stock image, named by its absolute path.
	overlayCall := "qemu-img create -f qcow2 -b " + entryFor(h.cache, stockName, stockBody) + " -F qcow2 "
	overlay, ok := strings.CutPrefix(h.calls(t)[0], overlayCall)
	if !ok || filepath.Dir(overlay) != h.cache {
		t.Errorf("the first call is %q, want %q and an overlay in the cache", h.calls(t)[0], overlayCall+"<overlay>")
	}
	d, _ := h.domain()
	if d.Name != DomainName(BakeCluster()) || d.VCPUs != 4 || d.MemoryMiB != 4096 {
		t.Errorf("the build defined %s with %d vCPUs and %d MiB, want %s with 4 and 4096", d.Name, d.VCPUs, d.MemoryMiB, DomainName(BakeCluster()))
	}
	if len(d.Disks) != 1 || d.Disks[0].Source.File != overlay || d.Disks[0].Serial != "" {
		t.Errorf("the build's disks are %+v, want only the overlay %s", d.Disks, overlay)
	}
	if len(d.Forwards) != 1 || d.Forwards[0].Range.Start != h.port || d.Forwards[0].Range.To != 22 {
		t.Errorf("the build forwards %+v, want only %d to SSH", d.Forwards, h.port)
	}
	for _, c := range h.calls(t) {
		if f := strings.Fields(c); f[0] == "virsh" && f[3] != "define" && f[4] != DomainName(BakeCluster()) {
			t.Errorf("virsh call %q is not for %s", c, DomainName(BakeCluster()))
		}
	}

	want := map[string]string{}
	for name, body := range toolBodies {
		want[name] = string(body)
	}
	entries, err := os.ReadDir("assets")
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		b, err := os.ReadFile(filepath.Join("assets", e.Name()))
		if err != nil {
			t.Fatal(err)
		}
		want[e.Name()] = string(b)
	}
	h.mu.Lock()
	staged, early := h.staged, h.early
	h.mu.Unlock()
	for name, body := range want {
		if staged[name] != body {
			t.Errorf("as the recipe ran, %s/%s held %d bytes, want the %d of %s", guestBakeDir, name, len(staged[name]), len(body), name)
		}
	}
	if len(staged) != len(want) {
		t.Errorf("as the recipe ran, %s held %d files, want %d", guestBakeDir, len(staged), len(want))
	}
	if !slices.Contains(recipeCommands(t), "bake="+guestBakeDir) {
		t.Errorf("the recipe does not install from %s, where the build puts the files", guestBakeDir)
	}
	if len(early) != 0 {
		t.Errorf("as the recipe ran, the cache already held %q", early)
	}
	if left := buildFiles(t, h.cache); len(left) != 0 {
		t.Errorf("the build left %q in the cache", left)
	}
}

// PreparedPath and StockImageName name, before either exists, the image
// Prepared builds and returns and the stock image it fetches and builds on, so
// prune can keep the images this rooket would use although no cluster records
// them yet. ParseImage reads the one as overlaying the other.
func TestPreparedPathNamesWhatPreparedBuilds(t *testing.T) {
	h := newBakeHost(t, "")
	want, err := PreparedPath(h.cache)
	if err != nil {
		t.Fatalf("PreparedPath: %v", err)
	}
	stock, err := StockImageName()
	if err != nil {
		t.Fatalf("StockImageName: %v", err)
	}
	for _, p := range []string{want, filepath.Join(h.cache, stock)} {
		if _, err := os.Stat(p); !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("%s exists before the build (stat: %v)", p, err)
		}
	}
	got, err := h.prepare(t, t.Context())
	if err != nil {
		t.Fatalf("Prepared: %v", err)
	}
	if got != want {
		t.Errorf("Prepared = %s, want %s, which PreparedPath named", got, want)
	}
	if _, err := os.Stat(filepath.Join(h.cache, stock)); err != nil {
		t.Errorf("the build fetched no %s, which StockImageName named: %v", stock, err)
	}
	if img, ok := ParseImage(filepath.Base(got)); !ok || img != (CachedImage{Prepared: true, Stock: stock}) {
		t.Errorf("ParseImage(%s) = %+v, %v; want a prepared image over %s", filepath.Base(got), img, ok, stock)
	}

	t.Chdir(filepath.Dir(h.cache))
	if rel, err := PreparedPath(filepath.Base(h.cache)); err != nil || rel != want {
		t.Errorf("PreparedPath of the cache by a relative path = %q, %v; want %s", rel, err, want)
	}
}

// ParseImage tells the cache's images, and which stock image a prepared image
// overlays, from everything else in the cache, and reads a prepared image whose
// name does not say what it overlays as one whose stock image is unknown.
func TestParseImage(t *testing.T) {
	const sum, recipe = "0123456789ab", "fedcba987654"
	for _, tc := range []struct {
		name string
		want CachedImage
		ok   bool
	}{
		{"prepared-" + sum + "-" + recipe + ".qcow2", CachedImage{Prepared: true, Stock: "stock-" + sum}, true},
		{"stock-" + sum, CachedImage{Stock: "stock-" + sum}, true},
		{"prepared-" + sum + "-0123456789abcdef.qcow2", CachedImage{Prepared: true}, true},
		{"prepared-old.qcow2", CachedImage{Prepared: true}, true},
		{"prepared-" + sum + "-" + recipe, CachedImage{Prepared: true}, true},
		{"stock-" + sum + ".qcow2", CachedImage{}, false},
		{"stock-ABCDEF012345", CachedImage{}, false},
		{".stock-" + sum + ".123.part", CachedImage{}, false},
		{".bake-77.qcow2", CachedImage{}, false},
		{".lock", CachedImage{}, false},
		{"tools-" + sum, CachedImage{}, false},
		{"kind-" + sum, CachedImage{}, false},
	} {
		if got, ok := ParseImage(tc.name); got != tc.want || ok != tc.ok {
			t.Errorf("ParseImage(%q) = %+v, %v; want %+v, %v", tc.name, got, ok, tc.want, tc.ok)
		}
	}
}

func TestPreparedBuildsOnceThenReuses(t *testing.T) {
	h := newBakeHost(t, "")
	first, err := h.prepare(t, t.Context())
	if err != nil {
		t.Fatalf("first Prepared: %v", err)
	}
	before := len(h.calls(t))
	second, err := h.prepare(t, t.Context())
	if err != nil {
		t.Fatalf("second Prepared: %v", err)
	}
	if second != first {
		t.Errorf("second Prepared = %s, want %s", second, first)
	}
	if again := h.calls(t)[before:]; len(again) != 0 {
		t.Errorf("the second Prepared made %q, want nothing: the image exists", again)
	}
}

func TestPreparedForcesOffAGuestThatWillNotStop(t *testing.T) {
	prev := shutdownLimit
	shutdownLimit = 200 * time.Millisecond
	t.Cleanup(func() { shutdownLimit = prev })
	h := newBakeHost(t, `*" domstate "*) echo running ;;`)

	path, err := h.prepare(t, t.Context())
	if err != nil {
		t.Fatalf("Prepared: %v", err)
	}
	if got, want := h.steps(t), []string{"overlay", "define", "start", "recipe", "shutdown", "destroy", "undefine"}; !slices.Equal(got, want) {
		t.Errorf("the build's steps = %q, want %q", got, want)
	}
	assertContent(t, path, []byte("the overlay the guest ran on\n"))
}

func TestPreparedRemovesStaleBuildFiles(t *testing.T) {
	h := newBakeHost(t, "")
	stale := []string{".bake-1.qcow2", ".bake-1.key", ".bake-1.known_host", ".bake-1.console.log"}
	for _, n := range append(stale, cacheLockName) {
		if err := os.WriteFile(filepath.Join(h.cache, n), []byte("left by a rooket that was killed"), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	if _, err := h.prepare(t, t.Context()); err != nil {
		t.Fatalf("Prepared: %v", err)
	}
	if left := buildFiles(t, h.cache); len(left) != 0 {
		t.Errorf("the cache still holds %q", left)
	}
	if _, err := os.Stat(filepath.Join(h.cache, cacheLockName)); err != nil {
		t.Errorf("the cache's lock file went too: %v", err)
	}
}

// A failed build leaves no domain, nothing named as an image, and nothing of
// its own in the cache, wherever it fails.
func TestPreparedFailureLeavesNothing(t *testing.T) {
	for _, tc := range []struct {
		name    string
		virsh   string // virsh stub cases
		setup   func(t *testing.T, h *bakeHost, cancel context.CancelFunc)
		timeout time.Duration
		want    []string // what the error says
		wantErr error    // what the error wraps
		defined bool     // whether the domain was defined, and so must be removed
	}{
		{
			name: "the stock image cannot be fetched",
			setup: func(t *testing.T, _ *bakeHost, _ context.CancelFunc) {
				srv := newFileServer(t, nil)
				pinStock(t, pinOf(stockBody, srv.URL+"/gone"))
			},
			want: []string{"/gone"},
		},
		{
			name:  "virsh refuses the definition",
			virsh: `*" define "*) echo "error: XML error: no such device" >&2; exit 1 ;;`,
			want:  []string{"XML error: no such device"},
		},
		{
			name:    "the domain does not start",
			virsh:   `*" start "*) echo "error: internal error: passt failed" >&2; exit 1 ;;`,
			want:    []string{"passt failed"},
			defined: true,
		},
		{
			name: "the guest never answers SSH",
			setup: func(_ *testing.T, h *bakeHost, _ context.CancelFunc) {
				h.silent = true
				h.console = "Kernel panic - not syncing: VFS: Unable to mount root fs\n"
			},
			timeout: time.Second,
			want:    []string{"Kernel panic"},
			wantErr: context.DeadlineExceeded,
			defined: true,
		},
		{
			name:    "copying a tool into the guest fails",
			setup:   func(_ *testing.T, h *bakeHost, _ context.CancelFunc) { h.failCmd = guestBakeDir + "/kind" },
			want:    []string{"No space left on device"},
			defined: true,
		},
		{
			name: "the recipe fails",
			setup: func(_ *testing.T, h *bakeHost, _ context.CancelFunc) {
				h.recipe = func(_ io.Reader, stdout, stderr io.Writer) int {
					io.WriteString(stdout, "Updating and loading repositories:\n")
					io.WriteString(stderr, "Failed to download metadata for repo 'fedora'\n")
					return 1
				}
			},
			want:    []string{"Failed to download metadata for repo 'fedora'"},
			defined: true,
		},
		{
			name: "the context ends during the recipe",
			setup: func(_ *testing.T, h *bakeHost, cancel context.CancelFunc) {
				h.recipe = func(stdin io.Reader, _, _ io.Writer) int {
					cancel()
					io.Copy(io.Discard, stdin)
					return 0
				}
			},
			wantErr: context.Canceled,
			defined: true,
		},
		{
			name: "the user interrupts the recipe",
			setup: func(_ *testing.T, h *bakeHost, _ context.CancelFunc) {
				h.recipe = func(stdin io.Reader, _, _ io.Writer) int {
					syscall.Kill(os.Getpid(), syscall.SIGINT)
					io.Copy(io.Discard, stdin)
					return 0
				}
			},
			wantErr: context.Canceled,
			defined: true,
		},
		{
			name: "the user closes the terminal during the recipe",
			setup: func(_ *testing.T, h *bakeHost, _ context.CancelFunc) {
				h.recipe = func(stdin io.Reader, _, _ io.Writer) int {
					syscall.Kill(os.Getpid(), syscall.SIGHUP)
					io.Copy(io.Discard, stdin)
					return 0
				}
			},
			wantErr: context.Canceled,
			defined: true,
		},
		{
			name: "rooket is terminated during the recipe",
			setup: func(_ *testing.T, h *bakeHost, _ context.CancelFunc) {
				h.recipe = func(stdin io.Reader, _, _ io.Writer) int {
					syscall.Kill(os.Getpid(), syscall.SIGTERM)
					io.Copy(io.Discard, stdin)
					return 0
				}
			},
			wantErr: context.Canceled,
			defined: true,
		},
		{
			name:    "the guest cannot be asked to shut down",
			virsh:   `*" shutdown "*) echo "error: Requested operation is not valid: domain is not running" >&2; exit 1 ;;`,
			want:    []string{"Requested operation is not valid"},
			defined: true,
		},
		// After a clean power-off the image is whole, but its name is given
		// only once its domain is gone.
		{
			name:    "the domain cannot be undefined after the guest powered off",
			virsh:   `*" undefine "*) echo "error: Failed to undefine domain 'rooket-bake-1'" >&2; exit 1 ;;`,
			want:    []string{"Failed to undefine domain"},
			defined: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), cmp.Or(tc.timeout, time.Minute))
			defer cancel()
			h := newBakeHost(t, tc.virsh)
			if tc.setup != nil {
				tc.setup(t, h, cancel)
			}

			_, err := h.prepare(t, ctx)
			if err == nil {
				t.Fatal("Prepared succeeded")
			}
			for _, s := range tc.want {
				if !strings.Contains(err.Error(), s) {
					t.Errorf("Prepared error %q does not say %q", err, s)
				}
			}
			if tc.wantErr != nil && !errors.Is(err, tc.wantErr) {
				t.Errorf("Prepared error = %v, want one wrapping %v", err, tc.wantErr)
			}
			steps := h.steps(t)
			if tc.defined {
				if len(steps) < 2 || !slices.Equal(steps[len(steps)-2:], []string{"destroy", "undefine"}) {
					t.Errorf("the build's steps = %q, want it to end by forcing the domain off and undefining it", steps)
				}
			} else if slices.Contains(steps, "destroy") || slices.Contains(steps, "undefine") {
				t.Errorf("the build's steps = %q: it removed a domain it never defined", steps)
			}
			if m := preparedImages(t, h.cache); len(m) != 0 {
				t.Errorf("the cache holds %q", m)
			}
			if left := buildFiles(t, h.cache); len(left) != 0 {
				t.Errorf("the build left %q in the cache", left)
			}
		})
	}
}
