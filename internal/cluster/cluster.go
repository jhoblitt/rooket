// Package cluster manages kind Kubernetes clusters configured for Rook testing.
package cluster

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"sync"
	"text/template"
	"time"

	"go.yaml.in/yaml/v3"

	"github.com/jhoblitt/rooket/internal/engine"
	"github.com/jhoblitt/rooket/internal/run"
)

// Disk describes a single OSD block device to bind-mount into a worker node.
type Disk struct {
	// HostPath is the path to the block device on the host (e.g. /dev/sdb).
	HostPath string
	// ContainerPath is where the device appears inside the node container.
	ContainerPath string
}

// IPFamily names the IP families a cluster's pods and Services get, and which
// of them is primary: the family of a pod's status.podIP and of a Service's
// clusterIP.
type IPFamily string

const (
	// IPv4 is single-stack IPv4, what kind builds when its config says nothing.
	IPv4 IPFamily = "ipv4"
	// DualStack is IPv4 and IPv6 with IPv4 primary.
	DualStack IPFamily = "dual"
	// DualStackIPv6 is IPv4 and IPv6 with IPv6 primary.
	DualStackIPv6 IPFamily = "dual-ipv6"
)

// IPFamilies lists every family rooket builds a cluster with, the default
// first. Single-stack IPv6 is not among them: nothing has needed it.
var IPFamilies = []IPFamily{IPv4, DualStack, DualStackIPv6}

// ParseIPFamily returns the family s names, refusing one rooket does not
// build.
func ParseIPFamily(s string) (IPFamily, error) {
	if f := IPFamily(s); slices.Contains(IPFamilies, f) {
		return f, nil
	}
	names := make([]string, len(IPFamilies))
	for i, f := range IPFamilies {
		names[i] = string(f)
	}
	return "", fmt.Errorf("%q is not an IP family rooket builds (%s)", s, strings.Join(names, ", "))
}

// IPv6Primary reports whether the family's primary one is IPv6.
func (f IPFamily) IPv6Primary() bool { return f == DualStackIPv6 }

// kindNetworking is the networking block of a kind cluster config.
type kindNetworking struct {
	IPFamily string
	// PodSubnet and ServiceSubnet are set together, or left empty for kind's
	// defaults.
	PodSubnet     string
	ServiceSubnet string
	// APIServerPort, when positive, publishes the API server on 0.0.0.0 at
	// that port instead of kind's loopback and random port.
	APIServerPort int
}

// networking returns the kind config's networking block for the family, nil
// for IPv4 and the zero value, which need none.
//
// kind has one dual-stack ipFamily and reads the primary family off the order
// of the subnets: the node addresses, and with them the apiserver's advertise
// address, follow the first Service subnet. Its defaults list IPv4 first, so
// an IPv6-primary cluster is those same defaults the other way round.
func (f IPFamily) networking() (*kindNetworking, error) {
	switch f {
	case "", IPv4:
		return nil, nil
	case DualStack:
		return &kindNetworking{IPFamily: "dual"}, nil
	case DualStackIPv6:
		return &kindNetworking{
			IPFamily:      "dual",
			PodSubnet:     "fd00:10:244::/56,10.244.0.0/16",
			ServiceSubnet: "fd00:10:96::/112,10.96.0.0/16",
		}, nil
	}
	_, err := ParseIPFamily(string(f))
	return nil, err
}

// Config holds all parameters needed to create a kind cluster for Rook.
type Config struct {
	// Name is the kind cluster name.
	Name string
	// Workers is the number of worker nodes.
	Workers int
	// IPFamily is the IP families of the cluster's pods and Services; empty
	// means IPv4.
	IPFamily IPFamily
	// NodeImage is the kindest/node image passed to `kind create cluster
	// --image`. Pinning it (rather than letting kind pick its built-in default)
	// keeps the Kubernetes version reproducible and lets the caller pre-pull the
	// exact ref concurrently with other work; empty means use kind's default.
	NodeImage string
	// WorkerDisks maps worker index → Disk descriptors to bind-mount into each
	// worker node. kind runs node containers privileged, so a bind-mounted
	// device file is usable inside the node under either engine (podman's crun
	// also adds such devices to the cgroup device allowlist automatically).
	WorkerDisks map[int][]Disk
	// APIServerPort, when positive, publishes the API server on every address
	// of the host at this port, with 127.0.0.1 and localhost among the
	// serving certificate's names. Zero keeps kind's loopback and random port.
	APIServerPort int
}

// kindConfigTmpl is the kind cluster configuration template.
var kindConfigTmpl = template.Must(template.New("kind").Parse(`kind: Cluster
apiVersion: kind.x-k8s.io/v1alpha4
containerdConfigPatches:
- |-
  [plugins."io.containerd.grpc.v1.cri".registry]
    config_path = "/etc/containerd/certs.d"
{{- with .Networking}}{{if .APIServerPort}}
  [plugins."io.containerd.grpc.v1.cri"]
    image_pull_with_sync_fs = true
{{- end}}{{end}}
{{- with .Networking}}
networking:
  {{- if .IPFamily}}
  ipFamily: {{.IPFamily}}
  {{- end}}
  {{- if .PodSubnet}}
  podSubnet: "{{.PodSubnet}}"
  serviceSubnet: "{{.ServiceSubnet}}"
  {{- end}}
  {{- if .APIServerPort}}
  apiServerAddress: "0.0.0.0"
  apiServerPort: {{.APIServerPort}}
  {{- end}}
{{- end}}
{{- if .Networking}}{{if .Networking.APIServerPort}}
kubeadmConfigPatches:
- |
  kind: ClusterConfiguration
  apiServer:
    certSANs:
    - "127.0.0.1"
    - "localhost"
    - "0.0.0.0"
{{- end}}{{end}}
nodes:
- role: control-plane
{{- range $i, $w := .Workers}}
- role: worker
  {{- if $w.Disks}}
  extraMounts:
  # ceph-volume reads /run/udev to inventory disks; without it Rook fails with
  # "No udev data could be retrieved" and skips the device.
  - hostPath: /run/udev
    containerPath: /run/udev
    propagation: HostToContainer
  # /dev/disk/by-path carries the stable iSCSI symlinks Rook pins OSDs to; the
  # node runs no udevd, so without the host's /dev/disk these are absent.
  - hostPath: /dev/disk
    containerPath: /dev/disk
    propagation: HostToContainer
  {{- range $w.Disks}}
  - hostPath: {{.HostPath}}
    containerPath: {{.ContainerPath}}
    propagation: HostToContainer
  {{- end}}
  {{- end}}
{{- end}}
`))

type workerNode struct {
	Disks []Disk
}

type kindConfigData struct {
	Workers    []workerNode
	Networking *kindNetworking
}

// GenerateConfig renders the kind cluster YAML configuration.
func GenerateConfig(cfg Config) ([]byte, error) {
	var workers []workerNode
	for i := 0; i < cfg.Workers; i++ {
		workers = append(workers, workerNode{Disks: cfg.WorkerDisks[i]})
	}
	networking, err := cfg.IPFamily.networking()
	if err != nil {
		return nil, err
	}
	if cfg.APIServerPort > 0 {
		if networking == nil {
			networking = &kindNetworking{}
		}
		networking.APIServerPort = cfg.APIServerPort
	}
	data := kindConfigData{Workers: workers, Networking: networking}

	var buf bytes.Buffer
	if err := kindConfigTmpl.Execute(&buf, data); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// List returns the names of all kind clusters known to the given engine's kind
// provider. The provider is passed explicitly (overriding the ambient
// KIND_EXPERIMENTAL_PROVIDER) so callers like prune and list can query engines
// other than the session's resolved one.
func List(w io.Writer, eng engine.Engine) ([]string, error) {
	out, err := run.OutputWithEnvEchoedTo(w,
		[]string{"KIND_EXPERIMENTAL_PROVIDER=" + eng.String()},
		"kind", "get", "clusters")
	if err != nil {
		return nil, err
	}
	var names []string
	for line := range strings.SplitSeq(out, "\n") {
		if s := strings.TrimSpace(line); s != "" {
			names = append(names, s)
		}
	}
	return names, nil
}

// Exists returns true if a kind cluster with the given name already exists
// under the given engine's kind provider.
func Exists(w io.Writer, eng engine.Engine, name string) (bool, error) {
	names, err := List(w, eng)
	if err != nil {
		return false, err
	}
	for _, n := range names {
		if n == name {
			return true, nil
		}
	}
	return false, nil
}

// Create creates the kind cluster using the provided configuration.
func Create(w io.Writer, cfg Config) error {
	configBytes, err := GenerateConfig(cfg)
	if err != nil {
		return fmt.Errorf("generate kind config: %w", err)
	}

	tmpFile := filepath.Join(os.TempDir(), fmt.Sprintf("rooket-kind-%s.yaml", cfg.Name))
	if err := os.WriteFile(tmpFile, configBytes, 0o600); err != nil {
		return fmt.Errorf("write kind config: %w", err)
	}
	defer os.Remove(tmpFile)

	run.Fprintf(w, "kind cluster config:\n%s\n", configBytes)

	// The kind provider comes from KIND_EXPERIMENTAL_PROVIDER, which the root
	// command exports from the selected engine.
	args := []string{
		"create", "cluster",
		"--name", cfg.Name,
		"--config", tmpFile,
	}
	// A pinned node image keeps the Kubernetes version reproducible and lets the
	// caller pre-pull the exact ref; kind picks its built-in default when unset.
	if cfg.NodeImage != "" {
		args = append(args, "--image", cfg.NodeImage)
	}
	return run.CmdTo(w, "kind", args...)
}

// Delete deletes the named kind cluster under an explicit engine's kind
// provider, writing the trace and child output to w — cluster create runs
// concurrently with the build, so it must not write to os.Stdout. A non-empty
// kubeconfig overrides the ambient one, which 'down --all' needs to reach
// clusters owned by an engine other than the session's resolved one.
func Delete(w io.Writer, eng engine.Engine, name, kubeconfig string) error {
	env := []string{"KIND_EXPERIMENTAL_PROVIDER=" + eng.String()}
	if kubeconfig != "" {
		env = append(env, "KUBECONFIG="+kubeconfig)
	}
	return run.CmdWithEnvTo(w, env, "kind", "delete", "cluster", "--name", name)
}

// ZapISCSIDisks wipes this cluster's iSCSI OSD disks so the next bring-up sees
// clean devices. It re-creates each backing image as a fresh sparse file
// (truncate to 0, then back to its size), which clears every Ceph bluestore
// label while keeping the image sparse — the LIO fileio backstore supports
// neither UNMAP/blkdiscard nor (on ext2) hole-punching, so zeroing through the
// device would permanently inflate the image instead. It then refreshes the host
// udev DB (the truncate doesn't notify the kernel, so lsblk/ceph-volume would
// otherwise see a stale "ceph_bluestore" signature and skip the disk). Run AFTER
// the kind cluster is deleted, when the disks are idle. Targets the image files
// in dataDir (the cluster's state directory). Output goes to w so a caller
// zapping several clusters concurrently can buffer each cluster's lines.
//
// An image that could not be wiped is returned as an error, not just logged: a
// caller that rebuilds the cluster afterwards would otherwise put fresh nodes on
// a disk still carrying its old bluestore signature, and Rook skips a non-empty
// device — leaving a cluster with silently missing OSDs. A failure between the
// two truncates leaves that image zero-length, which is likewise not a state to
// build on. The udev refresh below stays best-effort: it only affects whether
// the host's cached view is stale, not whether the data is gone.
func ZapISCSIDisks(w io.Writer, eng engine.Engine, clusterName, dataDir string) error {
	imgs, _ := filepath.Glob(filepath.Join(dataDir, "*.img"))
	if len(imgs) == 0 {
		run.Fprintf(w, "no OSD disk images for cluster %q; skipping zap\n", clusterName)
		return nil
	}

	run.Fprintf(w, "==> zapping OSD disks (re-sparsifying backing images)\n")
	var errs []error
	for _, img := range imgs {
		fi, err := os.Stat(img)
		if err != nil {
			errs = append(errs, fmt.Errorf("stat %s: %w", img, err))
			continue
		}
		if err := os.Truncate(img, 0); err != nil {
			errs = append(errs, fmt.Errorf("truncate %s to 0: %w", img, err))
			continue
		}
		if err := os.Truncate(img, fi.Size()); err != nil {
			errs = append(errs, fmt.Errorf("truncate %s back to %d (image is now empty): %w", img, fi.Size(), err))
			continue
		}
		run.Fprintf(w, "zapped %s\n", img)
	}

	// Refresh udev so lsblk/ceph-volume don't see the stale "ceph_bluestore"
	// signature. Needs privileges, so use a throwaway privileged container, with
	// the host's /run/udev mounted so udevadm shares real udev state (else settle
	// hangs and the re-probe is unreliable). blockdev --flushbufs first drops the
	// iSCSI initiator's stale block-device cache (the truncate happened on the
	// backstore file, behind the initiator) so the re-probe reads the now-zeroed
	// device rather than cached bluestore blocks.
	if cimg := kindNodeImageID(w, eng); cimg != "" {
		script := fmt.Sprintf(`for dev in /dev/disk/by-path/ip-127.0.0.1:3260-iscsi-iqn.*.local.rooket:%s-worker*-disk*-lun-0; do
  [ -e "$dev" ] || continue
  blockdev --flushbufs "$dev" 2>/dev/null || true
done
udevadm trigger --action=change --subsystem-match=block >/dev/null 2>&1 || true
udevadm settle >/dev/null 2>&1 || true`, clusterName)
		_ = run.CmdTo(w, eng.String(), "run", "--rm", "--privileged",
			"-v", "/dev:/dev", "-v", "/run/udev:/run/udev",
			"--entrypoint", "sh", cimg, "-c", script)
	}
	return errors.Join(errs...)
}

// kindNodeImageID returns the image ID of a locally-present kindest/node image,
// used as a throwaway privileged container for disk zapping. Empty if none.
func kindNodeImageID(w io.Writer, eng engine.Engine) string {
	out, err := run.OutputTo(w, eng.String(), "images", "--format", "{{.ID}} {{.Repository}}")
	if err != nil {
		return ""
	}
	for _, line := range strings.Split(out, "\n") {
		if strings.Contains(line, "kindest/node") {
			if f := strings.Fields(line); len(f) > 0 {
				return f[0]
			}
		}
	}
	return ""
}

// Nodes returns the list of node container names for the cluster.
func Nodes(w io.Writer, clusterName string) ([]string, error) {
	out, err := run.OutputTo(w, "kind", "get", "nodes", "--name", clusterName)
	if err != nil {
		return nil, err
	}
	var nodes []string
	for line := range strings.SplitSeq(out, "\n") {
		if n := strings.TrimSpace(line); n != "" {
			nodes = append(nodes, n)
		}
	}
	return nodes, nil
}

// PrepareNodes readies every node for Rook OSD provisioning:
//   - lifts the node container's own pids cgroup limit (see nodePidsLimit),
//     which is the ceiling every pod on the node shares,
//   - remounts /sys read-write (kind mounts it read-only, but ceph-volume and
//     kernel RBD mapping must write it),
//   - raises systemd DefaultTasksMax so a pod's thread pool (notably rgw's) is
//     not capped at the node's derived default,
//   - installs lvm2 and cryptsetup when missing (absent from kindest/node
//     images, but required for LVM-backed and encrypted OSDs),
//   - prunes this node's /dev to an allowlist plus the node's own OSD disk(s),
//     removing every other block or char device node. kind runs the node
//     privileged and podman (or docker) then fills its /dev with a node for
//     EVERY host device — the host's root LVM and system nvme, other clusters'
//     iSCSI disks, the char passthrough paths to them (/dev/sg*, the nvme
//     controller), and unrelated host hardware (/dev/mem, /dev/kvm, ...) — all
//     openable from the node and from the pods that bind-mount its /dev. Keeping
//     only allowedDevs (see nodePrepScript) plus the node's own disk holds the
//     host's real devices out of reach AND stops Rook mis-attributing OSDs: its
//     non-PVC inventory is a global ceph-volume scan that would otherwise adopt
//     every visible disk and pin all OSDs onto one node. /dev is a per-node
//     tmpfs and no udevd runs, so the prune is node-local and stays put; rooket
//     OSDs are raw bluestore on the whole disk (no LVM child), so keeping the
//     node's own /dev/sdX suffices. ownDevsByNode maps node name -> the OSD
//     device(s) it keeps; a node absent from the map (the control-plane) keeps
//     only the allowlist,
//   - pre-creates /dev/rbdN block device nodes so ceph-csi can krbd-map RBD
//     PVCs onto a node's per-node tmpfs /dev (see rbdNodeScript); best-effort
//     and never fails prep.
//
// Failures across all nodes are collected and returned together (not just
// logged), so creation aborts before deploying onto a mis-prepared node — for
// example one whose device mask failed and can still see another worker's OSD
// disk or a host disk. The /run/udev and /dev/disk bind-mounts live in the kind
// config, not here.
//
// Each node runs ONE shell script (piped over stdin, so the trace stays
// short) and all nodes run concurrently; a node's output is buffered and
// flushed as a block afterwards, in node order, so logs stay readable.
func PrepareNodes(w io.Writer, eng engine.Engine, clusterName string, ownDevsByNode map[string][]string) error {
	nodes, err := Nodes(w, clusterName)
	if err != nil {
		return err
	}

	return forEachNode(w, nodes, func(node string, out *bytes.Buffer) []error {
		// Before the script: the container's pids limit is the ceiling the
		// script's DefaultTasksMax drop-in raises a pod's share of.
		raiseNodePidsLimit(eng, out, node)
		keep := append([]string(nil), ownDevsByNode[node]...)
		sort.Strings(keep)
		return runNodeScript(eng, out, node, nodePrepScript(keep))
	})
}

// nodePidsLimit is the pids cgroup limit rooket sets on every node container,
// as the `--pids-limit` value both engines take: -1, unlimited.
//
// podman defaults a container to 2048 pids (podman-run(1): "The default is 2048
// on systems that support 'pids' cgroup controller"), which is below what a
// Rook cluster of any size asks of a node. One radosgw daemon was measured at
// ~638 pids — 512 of them its io_context_pool threads, from ceph's
// rgw_thread_pool_size default of 512 — so a CephObjectStore with
// gateway.instances: 3 alone exceeds the cap: all three gateways abort ~3s in
// with SIGABRT out of pthread_create's EAGAIN inside the noexcept
// io_context_pool::start(). Worse, the node-wide fork failure then reaches the
// operator too, whose log fills with "fork/exec /usr/bin/ceph: resource
// temporarily unavailable" and which stops reconciling stores at all. A
// faithful multi-store cluster settles around 4034 pids per node.
//
// Unlimited rather than a generous finite number, for three reasons. docker
// sets no pids limit of its own (dockerd carries no such default and its
// `--pids-limit` defaults to 0), so a finite value would TIGHTEN the engine
// that works today in order to fix the engine that does not; unlimited is the
// one value that makes both engines behave alike. The node already runs
// privileged with the host's /lib/modules and its OSD block devices, and its
// systemd already runs at DefaultTasksMax=infinity, so a pids cap is no
// containment boundary rooket relies on. And a finite number is a number to
// re-tune every time a test shape grows a daemon, on disposable nodes where
// nothing is gained by getting it right.
//
// kind's cluster config (kind.x-k8s.io/v1alpha4) has no pids knob, so this
// cannot ride along in the config template and has to be an engine call
// against the node containers after the cluster exists.
const nodePidsLimit = "-1"

// raiseNodePidsLimit lifts one node container's pids limit to nodePidsLimit.
// Both engines spell it `update --pids-limit`.
//
// Best-effort: an engine that refuses the update warns and prep continues. A
// cluster that came up is more useful than a failed bring-up, and only a
// workload big enough to reach the limit is affected — so what carrying on
// costs is a cluster good for everything short of a multi-gateway object
// store, with this warning in its log to explain the abort if one is created.
func raiseNodePidsLimit(eng engine.Engine, out io.Writer, node string) {
	if err := run.CmdTo(out, eng.String(), "update", "--pids-limit", nodePidsLimit, node); err != nil {
		run.Fprintf(out, "warning: could not raise the pids limit on node %s (%v); "+
			"a CephObjectStore with several gateways may fail to start on it\n", node, err)
		return
	}
	run.Fprintf(out, "pids limit lifted on node %s\n", node)
}

// runNodeScript executes a marker-protocol script inside a node and converts
// the outcome into per-operation errors.
//
// The script travels over stdin, but the shell must not READ it from stdin:
// children like apt-get inherit the shell's fd 0, and a child that reads
// stdin would consume the rest of the script — silently skipping the
// safety-critical device masking. `eval "$(cat)"` slurps the whole script
// before executing it, so children only ever see the drained stream.
//
// The trailing ROOKET_DONE sentinel proves the script ran to its end; a run
// without it (exec died, or something still consumed the script) is retried
// — every script operation is idempotent — and is an error even when earlier
// markers were already emitted.
func runNodeScript(eng engine.Engine, out *bytes.Buffer, node, script string) []error {
	const attempts = 3
	for attempt := 1; ; attempt++ {
		var buf bytes.Buffer
		err := run.CmdWithStdinTo(&buf, strings.NewReader(script),
			eng.String(), "exec", "-i", node, "sh", "-c", `eval "$(cat)"`)
		out.Write(buf.Bytes())
		output := buf.String()
		if strings.Contains(output, "ROOKET_DONE") {
			return nodeScriptErrors(node, output, err)
		}
		if attempt == attempts {
			errs := nodeScriptErrors(node, output, nil)
			if err == nil {
				err = fmt.Errorf("script output ended before ROOKET_DONE")
			}
			return append(errs, fmt.Errorf("node script did not complete on node %s after %d attempts: %w", node, attempts, err))
		}
		run.Fprintf(out, "node script did not complete on node %s (attempt %d/%d); retrying\n", node, attempt, attempts)
		time.Sleep(5 * time.Second)
	}
}

// forEachNode runs fn for every node concurrently, buffering each node's
// output and flushing the blocks in node order once all are done. The
// per-node error lists are combined into one error.
func forEachNode(w io.Writer, nodes []string, fn func(node string, out *bytes.Buffer) []error) error {
	outs := make([]bytes.Buffer, len(nodes))
	errLists := make([][]error, len(nodes))
	var wg sync.WaitGroup
	for i, node := range nodes {
		wg.Add(1)
		go func() {
			defer wg.Done()
			errLists[i] = fn(node, &outs[i])
		}()
	}
	wg.Wait()
	var errs []error
	for i := range nodes {
		w.Write(outs[i].Bytes())
		errs = append(errs, errLists[i]...)
	}
	return errors.Join(errs...)
}

// rbdMaxDevices is how many /dev/rbdN nodes nodePrepScript pre-creates (see
// rbdNodeScript), and so how many krbd mappings can be usable from kind nodes
// at once, counted across the whole HOST — NOT per node. Every kind node is a
// container on the one host kernel, and the rbd module draws every device's
// ID, the N in rbdN, from one module-wide allocator (rbd_dev_id_ida in
// drivers/block/rbd.c) whatever its single_major setting; single_major decides
// only which device numbers an ID maps to. So every node in this cluster,
// every other rooket cluster on the workstation, and any `rbd map` the
// operator runs outside rooket draw from the same IDs. The allocator hands out
// the lowest free ID and frees it on unmap, so a mapping gets an ID past the
// last pre-created node only while this many are already mapped.
//
// 256 is rooket's bound, not the kernel's, which allows IDs up to 65535. It is
// generous for a ceiling that host-wide sharing makes easy to reach, and
// cheap: 256 empty inodes in each node's tmpfs, and 256 paths in the
// allowlist every node's prep script carries.
const rbdMaxDevices = 256

// allowedDevs is the allowlist of device-node paths kept in every node's /dev;
// nodePrepScript removes every other block or char node, plus per node the
// node's own OSD disk. It is the minimal set a kind node needs: the OCI standard
// devices (null/zero/full/random/urandom/tty/console/ptmx) plus the kernel-log
// (kmsg), FUSE, CNI tun, device-mapper-control and loop-control nodes, plus the
// /dev/rbdN nodes nodePrepScript itself pre-creates — listed here so the prune
// doesn't strip one a privileged node container already inherited from the
// host before prep ran. None of these is a host-storage, -memory, or -hardware
// access path — unlike the host disks, /dev/mem, /dev/kvm, /dev/sg*, etc. that
// the prune strips.
var allowedDevs = "/dev/null /dev/zero /dev/full /dev/random /dev/urandom " +
	"/dev/tty /dev/console /dev/ptmx /dev/kmsg /dev/fuse /dev/net/tun " +
	"/dev/mapper/control /dev/loop-control" + rbdAllowlist()

// rbdAllowlist renders the " /dev/rbd0 /dev/rbd1 ... /dev/rbdN-1" suffix
// appended to allowedDevs.
func rbdAllowlist() string {
	var b strings.Builder
	for i := 0; i < rbdMaxDevices; i++ {
		fmt.Fprintf(&b, " /dev/rbd%d", i)
	}
	return b.String()
}

// nodePrepScript renders the per-node preparation script. Operations do NOT
// stop at the first failure — a failed remount must not skip the
// safety-critical device masking — so each failure emits a ROOKET_FAIL
// marker that nodeScriptErrors converts back into a per-operation error.
//
// The tail of the script is the device mask. kind runs the node privileged and
// podman — and docker — then populate its /dev with a node for EVERY host
// device: not just the block disks but the char passthrough paths to them
// (/dev/sg*, the NVMe controller) and unrelated host hardware (/dev/mem,
// /dev/kvm, /dev/snapshot, ...). Rather than deny-list those, the prune keeps an
// allowlist — allowedDevs, the minimal set kubelet, containerd, the CNI and
// ceph-volume need — plus the node's own OSD disk(s), and removes every other
// block or char device node. 'find -xdev' stays on the /dev tmpfs, so the
// devpts/shm/mqueue submounts (and the ptys of live exec sessions) are left
// alone; a shell 'case' membership test against the space-padded allow+keep set
// spares the kept nodes. An empty keep-set (the control-plane) keeps only the
// allowlist. rooket OSDs are whole raw disks, so an exact /dev/sdX match
// suffices — no realpath needed.
//
// lvm2 and cryptsetup are absent from kindest/node images but required for
// LVM-backed and encrypted OSDs; nodes of a reused cluster already carry
// them from their first prep, so the probe skips apt — and its
// deb.debian.org network dependency — when both are present. apt retries
// ride out transient network failures.
//
// The DefaultTasksMax drop-in lifts the per-pod PID/task ceiling. The node's
// systemd derives DefaultTasksMax as 15% of the tightest PID limit it sees —
// podman caps the node container at 2048 pids by default, so that is 307 —
// and stamps it onto every pod's cgroup scope. rgw (rgw_thread_pool_size
// defaults to 512, plus RADOS/messenger threads) then dies at startup with
// "Resource temporarily unavailable" when pthread_create hits 307. Writing
// the drop-in during node prep — before the Rook cluster is deployed — lets
// every pod scope inherit the raised default. The container's own pids limit
// is the ceiling above it, raised by raiseNodePidsLimit before this script
// runs. The 90- prefix keeps a stock kind-image drop-in from
// lexicographically overriding it, and the post-reload check fails loudly if
// something did. Guarded so warm reruns skip the reload.
//
// After the mask, rbdNodeScript pre-creates the krbd device nodes. UNLIKE the
// rest of this script, that step is best-effort and never sets rc or emits a
// ROOKET_FAIL marker — see its own doc comment for why.
func nodePrepScript(keepDevs []string) string {
	var b strings.Builder
	b.WriteString(`rc=0
mount -o remount,rw /sys || { echo "ROOKET_FAIL:remount /sys read-write"; rc=1; }
if [ "$(systemctl show -p DefaultTasksMax --value)" = infinity ]; then
  echo "systemd DefaultTasksMax already unlimited"
elif mkdir -p /etc/systemd/system.conf.d &&
     printf '[Manager]\nDefaultTasksMax=infinity\n' > /etc/systemd/system.conf.d/90-rooket-tasksmax.conf &&
     systemctl daemon-reload &&
     [ "$(systemctl show -p DefaultTasksMax --value)" = infinity ]; then
  echo "systemd DefaultTasksMax set to unlimited"
else
  echo "ROOKET_FAIL:raise systemd DefaultTasksMax"; rc=1
fi
if command -v vgs >/dev/null && command -v cryptsetup >/dev/null; then
  echo "lvm2 and cryptsetup already present"
else
  ok=""
  for attempt in 1 2 3; do
    if apt-get update && DEBIAN_FRONTEND=noninteractive apt-get install -y lvm2 cryptsetup; then ok=1; break; fi
    if [ "$attempt" -lt 3 ]; then echo "apt install attempt $attempt/3 failed; retrying"; sleep 5; fi
  done
  [ -n "$ok" ] || { echo "ROOKET_FAIL:install lvm2/cryptsetup"; rc=1; }
fi
`)
	keep := allowedDevs + " " + strings.Join(keepDevs, " ")
	b.WriteString("for dev in $(find /dev -xdev \\( -type b -o -type c \\) 2>/dev/null); do\n")
	fmt.Fprintf(&b, "  case \" %s \" in *\" $dev \"*) continue ;; esac\n", keep)
	b.WriteString(`  rm -f "$dev" || { echo "ROOKET_FAIL:mask host device $dev"; rc=1; }
done
`)
	// A warm rerun against a live cluster never unlinks an already-mapped
	// /dev/rbdN out from under its mount: every such path (0..rbdMaxDevices-1)
	// is always a member of the static allowedDevs list above, so the case
	// match above always takes the "continue" branch for it and this rm -f
	// never runs against it; rbdNodeScript's own mknod loop then also skips
	// any path that already exists. There is no remove-then-recreate step, so
	// no window where the path is briefly absent.
	b.WriteString(rbdNodeScript())
	b.WriteString("echo ROOKET_DONE\nexit $rc\n")
	return b.String()
}

// rbdNodeScript renders the best-effort step that pre-creates /dev/rbdN block
// device nodes for N in [0, rbdMaxDevices).
//
// ceph-csi already maps krbd volumes with --options noudev, so udev is not
// the problem: the kernel's own map still creates the device node, but it
// does so in the HOST's devtmpfs. A kind node's /dev is a per-node tmpfs, so
// that node is invisible inside the node container, and mounting the PVC
// fails with exactly this observed error:
//
//	rbd: mapping succeeded but /dev/rbd0 is not accessible, is host /dev
//	mounted?
//
// rook's own CI dodges this by bind-mounting the host's whole /dev into every
// node, which rooket cannot do: that would re-expose every host device the
// prune above just stripped (and re-enable Rook's global ceph-volume scan
// misattributing OSDs across nodes — see PrepareNodes). Pre-creating the
// nodes here sidesteps both problems.
//
// This has a residual isolation cost: because every node's /dev/rbdN nodes
// are pre-created with the SAME major:minor pairs and those numbers address
// the one shared host kernel object, a privileged pod on node A can open the
// device mapped for node B's mount, bypassing Kubernetes' single-attach
// semantics. This is acceptable for rooket's threat model — a single-operator
// local dev cluster where the node containers are already privileged and the
// operator already has host root — but would not be for a multi-tenant
// cluster.
//
// With the module's single_major parameter on — the kernel's default, and
// what `rbd map` asks for when it loads the module itself — the kernel
// registers one block major named plain "rbd" and gives the device with ID N
// minor N<<4, confirmed against the kernel source (drivers/block/rbd.c:
// rbd_dev_id_to_minor() returns dev_id<<RBD_SINGLE_MAJOR_PART_SHIFT, and
// RBD_SINGLE_MAJOR_PART_SHIFT is 4), not merely documentation. The script
// never reads the parameter: without single-major each device gets its own
// major named rbd0, rbd1, ..., so no plain "rbd" line appears in
// /proc/devices and the script creates nothing. This step is best-effort: a
// node that can't load the module or find its major just can't mount RBD, so
// it warns rather than failing prep (no rc=1, no ROOKET_FAIL marker —
// contrast the mask above). kind bind-mounts the host's /lib/modules
// read-only into every node, so modprobe can load the host kernel's module
// when it is not already loaded.
//
// The mknod loop below fails silently until mount time. A wrong N<<4 minor
// still mknods successfully (a wrong minor is still a valid minor), and rbd
// map then rejects the node as "does not match expected M:m"; an exhausted
// rbdMaxDevices leaves /dev/rbdN missing, the exact "rbd: mapping succeeded
// but /dev/rbdN is not accessible" error this step exists to eliminate.
// Neither points at rooket as the cause; if either resurfaces, look here
// first.
func rbdNodeScript() string {
	return fmt.Sprintf(`modprobe rbd 2>/dev/null || true
rbd_major=$(awk '$2 == "rbd" { print $1 }' /proc/devices)
if [ -n "$rbd_major" ]; then
  i=0
  while [ "$i" -lt %d ]; do
    minor=$((i << 4))
    [ -e "/dev/rbd$i" ] || mknod "/dev/rbd$i" b "$rbd_major" "$minor" || echo "warning: mknod /dev/rbd$i failed"
    i=$((i + 1))
  done
else
  echo "warning: rbd kernel module not loaded and no major found in /proc/devices; RBD PVCs will not be mountable on this node"
fi
`, rbdMaxDevices)
}

// nodeScriptErrors converts a node script's ROOKET_FAIL markers back into
// per-operation errors. A failed run with no markers (e.g. the exec itself
// failed) yields one generic error.
func nodeScriptErrors(node, output string, runErr error) []error {
	var errs []error
	for _, line := range strings.Split(output, "\n") {
		if op, ok := strings.CutPrefix(strings.TrimSpace(line), "ROOKET_FAIL:"); ok {
			errs = append(errs, fmt.Errorf("%s on node %s", op, node))
		}
	}
	if runErr != nil && len(errs) == 0 {
		errs = append(errs, fmt.Errorf("node script on node %s: %w", node, runErr))
	}
	return errs
}

// shellQuote single-quotes s for safe interpolation into a shell script.
func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// ConfigureContainerd writes every containerd mirror a node needs — the
// per-cluster registry, plus one hosts.toml per proxied upstream when the
// shared cache is up — in a single per-node pass, all nodes concurrently (see
// PrepareNodes).
//
// Registry and cache wiring are composed into one script rather than run as two
// passes: they mutate the same exclusive resource (an exec into each node), so
// concurrency.md invariant 2 forbids overlapping them, and one script halves
// the execs that sequencing them would cost. Pass a nil cacheUpstreams to wire
// the registry alone.
func ConfigureContainerd(w io.Writer, eng engine.Engine, clusterName, registryName string,
	hostPort int, cacheAddr string, cacheUpstreams []string) error {
	nodes, err := Nodes(w, clusterName)
	if err != nil {
		return err
	}
	script := containerdScript(registryName, hostPort, cacheAddr, cacheUpstreams)
	return forEachNode(w, nodes, func(node string, out *bytes.Buffer) []error {
		errs := runNodeScript(eng, out, node, script)
		if len(errs) == 0 {
			run.Fprintf(out, "configured containerd mirrors on node %s\n", node)
		}
		return errs
	})
}

// hostsFileBlock renders the shell that writes one hosts.toml, embedding the
// content via a quoted heredoc.
func hostsFileBlock(dir, hostsToml string) string {
	return fmt.Sprintf(`mkdir -p %[1]s || { echo %[3]s; rc=1; }
[ "$rc" = 0 ] && { cat > %[1]s/hosts.toml <<'ROOKET_EOF' || { echo "ROOKET_FAIL:write hosts.toml"; rc=1; }
%[2]sROOKET_EOF
}
`, shellQuote(dir), hostsToml, shellQuote("ROOKET_FAIL:mkdir "+dir))
}

// containerdScript renders a node's full mirror configuration.
func containerdScript(registryName string, hostPort int, cacheAddr string, cacheUpstreams []string) string {
	var b strings.Builder
	b.WriteString("rc=0\n")

	b.WriteString(hostsFileBlock(
		fmt.Sprintf("/etc/containerd/certs.d/localhost:%d", hostPort),
		fmt.Sprintf(`server = "http://%s:5000"

[host."http://%s:5000"]
  capabilities = ["pull", "resolve", "push"]
`, registryName, registryName)))

	// The cache blocks emit no 'server' line. Omitting it leaves the upstream
	// namespace as the fallback server, which is what keeps the cache a soft
	// dependency: a cache that is down or wedged costs pull speed, not a failed
	// bring-up.
	//
	// override_path is required because each host URL carries a path — the
	// upstream's repository prefix inside the cache. Without it containerd
	// appends its own /v2 and the request misses.
	for _, ns := range cacheUpstreams {
		b.WriteString(hostsFileBlock(
			"/etc/containerd/certs.d/"+ns,
			fmt.Sprintf(`[host."http://%s/v2/%s"]
  capabilities = ["pull", "resolve"]
  override_path = true
`, cacheAddr, ns)))
	}

	b.WriteString("echo ROOKET_DONE\nexit $rc\n")
	return b.String()
}

// InstallPrometheusOperatorCRDs installs the prometheus-operator-crds helm
// chart directly from the prometheus-community repository URL (no repo
// entry needed). The upgrade is skipped when promCRDsCurrent proves the
// release is already deployed at the requested version with its CRDs
// intact; otherwise 'helm upgrade --install' reconciles it.
const (
	// promCRDsChart is the upstream chart rooket installs the monitoring CRDs from.
	promCRDsChart = "prometheus-operator-crds"
	// DefaultPromCRDsRelease is the helm release name rooket installs that chart
	// under.
	DefaultPromCRDsRelease = promCRDsChart
	// LegacyPromCRDsRelease is the name rooket used before it stopped copying
	// the upstream chart's `helm install my-<chart>` example verbatim. Clusters
	// created back then still own their CRDs under it.
	LegacyPromCRDsRelease = "my-" + promCRDsChart
)

// resolvePromCRDsRelease returns the release name to install the CRDs under,
// preferring one this cluster already has.
//
// The chart renders its CRDs as templates, so they carry helm's
// meta.helm.sh/release-name ownership annotation and helm refuses to let a
// second release adopt them — the same collision the namespace pin below
// avoids, reached by a different route. A cluster created before the rename
// would therefore fail every install with "invalid ownership metadata" until it
// was destroyed.
//
// Adopting the release it already has costs nothing (the name is cosmetic and
// never referenced elsewhere) and mutates nothing, where re-annotating live CRDs
// to chase the new name risks the cluster's monitoring for the same result. New
// clusters get the current name, so the legacy one disappears as clusters are
// rebuilt. An explicitly chosen release name is always honored as given.
func resolvePromCRDsRelease(w io.Writer, clusterName, releaseName string, extraEnv []string) string {
	if releaseName != DefaultPromCRDsRelease ||
		deployedChart(w, clusterName, releaseName, extraEnv) != "" ||
		deployedChart(w, clusterName, LegacyPromCRDsRelease, extraEnv) == "" {
		return releaseName
	}
	run.Fprintf(w, "adopting the existing %q release: this cluster predates the rename to %q\n",
		LegacyPromCRDsRelease, DefaultPromCRDsRelease)
	return LegacyPromCRDsRelease
}

// deployedChart returns the chart of the deployed helm release with exactly this
// name, or "" if the cluster has no such release.
func deployedChart(w io.Writer, clusterName, releaseName string, extraEnv []string) string {
	out, err := run.OutputWithEnvTo(w, extraEnv, "helm",
		"--kube-context", "kind-"+clusterName,
		"-n", "rook-ceph",
		"list", "-o", "json",
		"--filter", "^"+regexp.QuoteMeta(releaseName)+"$",
	)
	if err != nil {
		return ""
	}
	return parseDeployedChart(out, releaseName)
}

// parseDeployedChart picks the deployed release's chart out of `helm list -o
// json`. The --filter is a regex helm applies loosely, so the name is re-checked
// here rather than trusting the server to have returned only the one asked for.
func parseDeployedChart(listJSON, releaseName string) string {
	var releases []struct {
		Name   string `json:"name"`
		Chart  string `json:"chart"`
		Status string `json:"status"`
	}
	if json.Unmarshal([]byte(listJSON), &releases) != nil {
		return ""
	}
	for _, r := range releases {
		if r.Name == releaseName && r.Status == "deployed" {
			return r.Chart
		}
	}
	return ""
}

func InstallPrometheusOperatorCRDs(w io.Writer, clusterName, releaseName, version string, extraEnv []string) error {
	releaseName = resolvePromCRDsRelease(w, clusterName, releaseName, extraEnv)
	if promCRDsCurrent(w, clusterName, releaseName, version, extraEnv) {
		run.Fprintf(w, "prometheus-operator-crds %s already deployed with its CRDs present, skipping\n", version)
		return nil
	}
	// Pin the release namespace: rooket later switches the kube-context's default
	// namespace to rook-ceph, so an unpinned install lands in a different namespace
	// on re-run and collides with the CRDs' helm ownership annotations.
	args := []string{
		"--kube-context", "kind-" + clusterName,
		"-n", "rook-ceph",
		"upgrade", "--install",
		releaseName,
		promCRDsChart,
		"--repo", "https://prometheus-community.github.io/helm-charts",
		"--version", version,
		"--create-namespace",
	}
	// helm downloads the chart each time and does not retry: one lost
	// connection would fail the creation of the whole cluster.
	const attempts = 3
	for attempt := 1; ; attempt++ {
		err := run.CmdWithEnvTo(w, extraEnv, "helm", args...)
		if err == nil || attempt == attempts {
			return err
		}
		run.Fprintf(w, "installing %s failed (attempt %d/%d): %v; retrying\n", promCRDsChart, attempt, attempts, err)
		time.Sleep(chartRetryPause)
	}
}

// chartRetryPause is how long InstallPrometheusOperatorCRDs waits before it
// tries again. A var so tests need not wait.
var chartRetryPause = 5 * time.Second

// promCRDsCurrent reports whether the prometheus-operator-crds release is
// already deployed at the requested chart version AND every CRD in its
// manifest still exists. A deployed release alone doesn't prove its
// resources survived — the upgrade is the reconciler — so both halves must
// hold before the install is skipped. Any probe failure means "not current".
func promCRDsCurrent(w io.Writer, clusterName, releaseName, version string, extraEnv []string) bool {
	if deployedChart(w, clusterName, releaseName, extraEnv) != promCRDsChart+"-"+version {
		return false
	}

	manifest, err := run.OutputWithEnvTo(w, extraEnv, "helm",
		"--kube-context", "kind-"+clusterName,
		"-n", "rook-ceph",
		"get", "manifest", releaseName,
	)
	if err != nil {
		return false
	}
	crds, err := manifestCRDNames(manifest)
	if err != nil || len(crds) == 0 {
		return false
	}
	args := append([]string{"get", "crd", "--context", "kind-" + clusterName, "-o", "name"}, crds...)
	_, err = run.OutputTo(w, "kubectl", args...)
	return err == nil
}

// manifestCRDNames extracts the metadata names of every
// CustomResourceDefinition document in a rendered helm manifest. Documents
// are decoded structurally; any document that fails to decode, or a CRD
// without a metadata.name, is an error so the caller cannot skip based on a
// partial view of the chart's CRDs.
func manifestCRDNames(manifest string) ([]string, error) {
	dec := yaml.NewDecoder(strings.NewReader(manifest))
	var names []string
	for {
		var doc struct {
			Kind     string `yaml:"kind"`
			Metadata struct {
				Name string `yaml:"name"`
			} `yaml:"metadata"`
		}
		err := dec.Decode(&doc)
		if errors.Is(err, io.EOF) {
			return names, nil
		}
		if err != nil {
			return nil, fmt.Errorf("decode manifest document: %w", err)
		}
		if doc.Kind != "CustomResourceDefinition" {
			continue
		}
		if doc.Metadata.Name == "" {
			return nil, fmt.Errorf("CustomResourceDefinition document without metadata.name")
		}
		names = append(names, doc.Metadata.Name)
	}
}

// ApplyRegistryConfigMap creates the standard registry ConfigMap.
func ApplyRegistryConfigMap(w io.Writer, clusterName, registryName string, hostPort int) error {
	cm := fmt.Sprintf(`apiVersion: v1
kind: ConfigMap
metadata:
  name: local-registry-hosting
  namespace: kube-public
data:
  localRegistryHosting.v1: |
    host: "localhost:%d"
    hostFromContainerRuntime: "%s:5000"
    help: "https://kind.sigs.k8s.io/docs/user/local-registry/"
`, hostPort, registryName)

	return run.CmdWithStdinTo(
		w,
		strings.NewReader(cm),
		"kubectl", "apply",
		"--context", "kind-"+clusterName,
		"-f", "-",
	)
}
