package cluster

import (
	"errors"
	"fmt"
	"io"
	"maps"
	"os/exec"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/jhoblitt/rooket/internal/engine"
	"github.com/jhoblitt/rooket/internal/run"
)

const (
	// apiServerTimeout bounds the wait for a resumed cluster's apiserver. A
	// restarted control-plane restarts etcd and the static pods, which is slower
	// than a cold start of the same components; past this the resume is reported
	// as failed rather than waited on indefinitely.
	apiServerTimeout = 3 * time.Minute
	// nodeReadyTimeout bounds the wait for resumed kubelets to re-register. It
	// is the shorter of the two because the apiserver is already answering by
	// the time it starts, so a kubelet that has not come back by now is not
	// coming back on its own.
	nodeReadyTimeout = 2 * time.Minute
)

// nodeStateFormat renders one node container as "<state> <bind>...". Both
// engines expose .State.Status and .HostConfig.Binds, and inspecting every node
// in a single call returns the results in argument order.
const nodeStateFormat = `{{.State.Status}} {{range .HostConfig.Binds}}{{.}} {{end}}`

// NodeState is a node container's run state together with the OSD block devices
// bound into it when the cluster was created.
type NodeState struct {
	Node string
	// State is the engine's status verbatim — running, exited, paused, created,
	// restarting, dead — rather than a bool. Destroying a cluster is gated on
	// every node being confirmed exited, and "not running" would fold a paused,
	// half-created, or dead node into that: states rooket did not produce and
	// cannot reason about, which deserve a report rather than a wipe.
	State string
	// OSDDevs are host device paths, sorted, as recorded in the container's
	// bind list — NOT what 'rooket block setup' resolves today. The gap between
	// the two is the whole point of CheckDevices.
	OSDDevs []string
}

// Running reports whether the node container is up.
func (s NodeState) Running() bool { return s.State == "running" }

// DeviceCheck compares the OSD devices bound into a node when the cluster was
// created against the devices resolved for that node in this run.
type DeviceCheck struct {
	Node    string
	Bound   []string
	Want    []string
	Drifted bool
}

// Inspect reports one NodeState per name in nodes, in that order — which holds
// only because a single inspect call answers in argument order, so a short or
// long result is a protocol change rather than a partial answer and is an error.
func Inspect(w io.Writer, eng engine.Engine, nodes []string) ([]NodeState, error) {
	if len(nodes) == 0 {
		return nil, nil
	}
	out, err := run.OutputTo(w, eng.String(),
		append([]string{"inspect", "--format", nodeStateFormat}, nodes...)...)
	if err != nil {
		return nil, fmt.Errorf("inspect node containers: %w", withStderr(err))
	}
	lines := strings.Split(out, "\n")
	if len(lines) != len(nodes) {
		return nil, fmt.Errorf("inspect returned %d lines for %d node containers", len(lines), len(nodes))
	}
	states := make([]NodeState, len(nodes))
	for i, node := range nodes {
		states[i] = parseNodeState(node, lines[i])
	}
	return states, nil
}

func parseNodeState(node, line string) NodeState {
	fields := strings.Fields(line)
	if len(fields) == 0 {
		return NodeState{Node: node}
	}
	return NodeState{
		Node:    node,
		State:   fields[0],
		OSDDevs: osdDeviceBinds(fields[1:]),
	}
}

// infraDevBinds are the /dev trees bound into a node for reasons other than an
// OSD disk, and so must not read as one. /dev/disk is rooket's own (see
// kindConfigTmpl); /dev/mapper is kind's, added by both its podman and docker
// providers whenever the engine's graphroot sits on btrfs, xfs, or zfs — xfs
// being the default on the RHEL family, so this is a normal host, not an exotic
// one. Counting either as an OSD device makes EVERY node read as drifted and
// discards a cluster that was perfectly resumable.
var infraDevBinds = []string{"/dev/disk", "/dev/mapper"}

// osdDeviceBinds picks the OSD disks out of a node container's bind list, each
// of which is "hostPath:containerPath:options". Anything under /dev that is not
// an infraDevBinds tree is one of the cluster's OSD devices.
func osdDeviceBinds(binds []string) []string {
	var devs []string
	for _, b := range binds {
		host, _, ok := strings.Cut(b, ":")
		if !ok || !strings.HasPrefix(host, "/dev/") || isInfraDevBind(host) {
			continue
		}
		devs = append(devs, host)
	}
	sort.Strings(devs)
	return devs
}

func isInfraDevBind(host string) bool {
	return slices.ContainsFunc(infraDevBinds, func(p string) bool {
		return host == p || strings.HasPrefix(host, p+"/")
	})
}

// AllRunning reports whether every node container is up. No nodes at all is
// false, not vacuously true: an empty inspect result must never short-circuit
// into a resume.
func AllRunning(states []NodeState) bool {
	for _, s := range states {
		if !s.Running() {
			return false
		}
	}
	return len(states) > 0
}

// AllExited reports whether every node container is confirmed stopped. The
// destructive half of drift recovery is gated on this rather than on
// !AllRunning: a paused, restarting, half-created or dead node means something
// other than a reboot happened, and rooket has no basis for wiping a cluster it
// cannot explain.
func AllExited(states []NodeState) bool {
	for _, s := range states {
		if s.State != "exited" {
			return false
		}
	}
	return len(states) > 0
}

// BoundDevices reports whether any node still has an OSD disk bound into it.
// A run that resolved no devices of its own (--disk-count 0) uses this to tell
// "nothing to check" apart from "cannot check what is there".
func BoundDevices(states []NodeState) bool {
	return slices.ContainsFunc(states, func(s NodeState) bool { return len(s.OSDDevs) > 0 })
}

// CheckDevices compares each node's recorded OSD bindings against the devices
// resolved for it now, keyed by node name exactly as PrepareNodes keys them.
// A node absent from ownDevsByNode (the control-plane) must have no OSD bind.
//
// It reports on the union of both sides, not just the observed containers: a
// node the caller resolved devices for that the cluster does not have is drift
// too — the cluster is smaller than the one being asked for — and checking only
// `states` would resume a 3-worker cluster for a --workers 5 run and call it
// ready.
func CheckDevices(states []NodeState, ownDevsByNode map[string][]string) []DeviceCheck {
	checks := make([]DeviceCheck, 0, len(states))
	seen := make(map[string]bool, len(states))
	for _, s := range states {
		seen[s.Node] = true
		checks = append(checks, newDeviceCheck(s.Node, s.OSDDevs, ownDevsByNode[s.Node]))
	}
	for _, node := range slices.Sorted(maps.Keys(ownDevsByNode)) {
		if !seen[node] {
			checks = append(checks, newDeviceCheck(node, nil, ownDevsByNode[node]))
		}
	}
	return checks
}

// newDeviceCheck sorts both sides rather than trusting either: NodeState is
// exported and constructible by hand, and an unsorted Bound would compare as
// drift and cost the caller its cluster.
func newDeviceCheck(node string, bound, want []string) DeviceCheck {
	bound, want = slices.Clone(bound), slices.Clone(want)
	sort.Strings(bound)
	sort.Strings(want)
	return DeviceCheck{Node: node, Bound: bound, Want: want, Drifted: !slices.Equal(bound, want)}
}

// Drifted reports whether any node's OSD bindings no longer match.
func Drifted(checks []DeviceCheck) bool {
	return slices.ContainsFunc(checks, func(c DeviceCheck) bool { return c.Drifted })
}

// Start starts a stopped cluster's node containers and waits for it to serve
// again. Starting an already-running container is a no-op, so a cluster that
// stopped only partway is handled by the same call.
//
// The engine hands out addresses anew at every start, so a node can come back
// with another one than the cluster knows it by. Start repairs what that
// breaks and does not mend itself, whether or not an address changed: that
// cannot be told once the nodes are up. It is safe to repeat.
//
// The waits are what make a resume safe to hand back to the caller: the
// concurrent steps that follow creation talk to the apiserver, and the deploy
// after them schedules pods, so returning at "containers started" would race
// both.
func Start(w io.Writer, eng engine.Engine, clusterName string, nodes []string) error {
	if err := run.CmdTo(w, eng.String(), append([]string{"start"}, nodes...)...); err != nil {
		return fmt.Errorf("start node containers: %w", err)
	}
	for _, node := range nodes {
		syncNodeConfig(w, eng, node)
	}
	if err := WaitAPIServer(w, clusterName); err != nil {
		return err
	}
	if err := repairKubelet(w, eng, clusterName); err != nil {
		return err
	}
	// The Node objects come back from etcd still carrying the Ready they had
	// when the cluster stopped, and kube-controller-manager only flips them to
	// Unknown a grace period after IT starts. A kubelet that never comes back
	// shows as an address nobody corrected, when the node's has changed, and
	// is otherwise caught only if it had not been Ready.
	run.Fprintf(w, "waiting for nodes to re-register\n")
	if err := waitForNodeAddresses(eng, clusterName, nodes, nodeReadyTimeout); err != nil {
		return err
	}
	if err := restartKindnet(w, clusterName); err != nil {
		return err
	}
	return run.CmdTo(w, "kubectl", "--context", "kind-"+clusterName,
		"wait", "--for=condition=Ready", "nodes", "--all",
		"--timeout="+nodeReadyTimeout.String())
}

// boundedSync defines flush, which writes the filesystem of a path to disk, or
// fails when that takes over 30 s. A sync the kernel never finishes cannot be
// killed, only left behind, and holds none of the output its caller waits for.
const boundedSync = `flush() {
	sync -f "$1" >/dev/null 2>&1 & p=$!; n=0
	while kill -0 $p 2>/dev/null; do
		[ $n -lt 300 ] || { echo "not on disk after 30 s" >&2; return 1; }
		n=$((n+1)); sleep 0.1
	done
	wait $p
}`

// syncNodeConfigScript waits for the entrypoint of a kind node to hand over to
// systemd, which it does once it has rewritten the node's configuration, and
// has that written to disk.
const syncNodeConfigScript = `i=0
while [ "$(cat /proc/1/comm)" != systemd ] && [ $i -lt 300 ]; do i=$((i+1)); sleep 0.1; done
` + boundedSync + `
flush /etc/kubernetes`

// syncNodeConfig writes to disk what the start of node made of its
// configuration. When a node's address has changed, the entrypoint of kind's
// node images rewrites the files the control plane runs from and leaves them
// to the kernel to write. A machine that stops before it has comes back with
// empty ones, and nothing starts from those. A node whose files could not be
// written now is no worse off than before, so that is only warned of.
func syncNodeConfig(w io.Writer, eng engine.Engine, node string) {
	if _, err := run.OutputTo(io.Discard, eng.String(), "exec", node, "sh", "-c", syncNodeConfigScript); err != nil {
		run.Fprintf(w, "warning: writing the configuration of node %s to disk: %v\n", node, withStderr(err))
	}
}

// repairKubeletScript points the control plane's kubelet at the API server by
// name, as the node's admin.conf does. kubeadm writes the node's address into
// kubelet.conf from Kubernetes 1.33 on, and the entrypoint of kind's node
// images corrects a changed address in the other files but, in images that
// predate the fix, not in this one. The kubelet then never reaches the API
// server again. The name holds for whatever address the node has next.
const repairKubeletScript = boundedSync + `
cd /etc/kubernetes || exit 1
want=$(sed -n 's/^ *server: *//p' admin.conf)
[ -n "$want" ] || exit 1
[ "$(sed -n 's/^ *server: *//p' kubelet.conf)" = "$want" ] && exit 0
sed -i "s|^\( *server: *\).*|\1$want|" kubelet.conf && { flush kubelet.conf || :; } && systemctl restart kubelet && echo repaired`

func repairKubelet(w io.Writer, eng engine.Engine, clusterName string) error {
	node := clusterName + "-control-plane"
	out, err := run.OutputTo(io.Discard, eng.String(), "exec", node, "sh", "-c", repairKubeletScript)
	if err != nil {
		return fmt.Errorf("point the kubelet of node %s at the apiserver: %w", node, withStderr(err))
	}
	if out == "repaired" {
		run.Fprintf(w, "pointed the kubelet of node %s at the apiserver by name\n", node)
	}
	return nil
}

const (
	// containerAddrFormat renders the addresses of one node container.
	containerAddrFormat = `{{range .NetworkSettings.Networks}}{{.IPAddress}} {{.GlobalIPv6Address}} {{end}}`
	// nodeAddrPath renders each Node as "<name> <internal address>...".
	nodeAddrPath = `{range .items[*]}{.metadata.name}{range .status.addresses[?(@.type=="InternalIP")]}{" "}{.address}{end}{"\n"}{end}`
)

// waitForNodeAddresses waits until every node is registered under addresses
// its container has now, which only its kubelet can bring about. Like
// waitForAPIServer it polls silently and reports the last answer.
func waitForNodeAddresses(eng engine.Engine, clusterName string, nodes []string, timeout time.Duration) error {
	out, err := run.OutputTo(io.Discard, eng.String(),
		append([]string{"inspect", "--format", containerAddrFormat}, nodes...)...)
	if err != nil {
		return fmt.Errorf("inspect the addresses of the node containers: %w", withStderr(err))
	}
	lines := strings.Split(out, "\n")
	if len(lines) != len(nodes) {
		return fmt.Errorf("inspect returned the addresses of %d node containers, want %d", len(lines), len(nodes))
	}
	now := make(map[string][]string, len(nodes))
	for i, node := range nodes {
		now[node] = strings.Fields(lines[i])
	}
	deadline := time.Now().Add(timeout)
	for {
		out, err := run.OutputTo(io.Discard, "kubectl",
			"--context", "kind-"+clusterName, "--request-timeout=10s",
			"get", "nodes", "-o", "jsonpath="+nodeAddrPath)
		if err == nil {
			if err = staleNode(out, now); err == nil {
				return nil
			}
		}
		if !time.Now().Before(deadline) {
			return fmt.Errorf("the nodes did not re-register within %s: %w", timeout, withStderr(err))
		}
		time.Sleep(nodeAddrPoll)
	}
}

// nodeAddrPoll is how often waitForNodeAddresses asks. Tests shorten it.
var nodeAddrPoll = 2 * time.Second

// staleNode returns an error naming a node of now, the addresses of each
// node's container, that registered, nodeAddrPath's output, does not list
// under those addresses.
func staleNode(registered string, now map[string][]string) error {
	addrs := map[string][]string{}
	for line := range strings.Lines(registered) {
		if f := strings.Fields(line); len(f) > 0 {
			addrs[f[0]] = f[1:]
		}
	}
	for _, node := range slices.Sorted(maps.Keys(now)) {
		known := addrs[node]
		if len(known) == 0 || slices.ContainsFunc(known, func(a string) bool { return !slices.Contains(now[node], a) }) {
			return fmt.Errorf("node %s is registered under %v, and its container has %v", node, known, now[node])
		}
	}
	return nil
}

// restartKindnet replaces the pods of kindnet, the cluster's network. Each is
// told its node's address when it starts, which on a resume is before the
// kubelet has registered a new one. A pod told the old address takes its own
// node for another, and never sets up the network there: a node that had none
// yet stays NotReady. A pod on a node whose kubelet is dead is never gone, so
// the wait for that is bounded.
func restartKindnet(w io.Writer, clusterName string) error {
	kubectl := []string{"--context", "kind-" + clusterName, "-n", "kube-system"}
	if err := run.CmdTo(w, "kubectl", append(kubectl, "delete", "pods", "-l", "app=kindnet",
		"--timeout="+nodeReadyTimeout.String())...); err != nil {
		return fmt.Errorf("restart kindnet: %w", err)
	}
	if err := run.CmdTo(w, "kubectl", append(kubectl, "rollout", "status", "daemonset/kindnet",
		"--timeout="+nodeReadyTimeout.String())...); err != nil {
		return fmt.Errorf("restart kindnet: %w", err)
	}
	return nil
}

// WaitAPIServer blocks until the cluster's apiserver serves /readyz. Every
// caller that hands a cluster to the steps after creation needs it, resumed or
// merely found running: "the node containers are up" says nothing about whether
// the control plane inside them is.
func WaitAPIServer(w io.Writer, clusterName string) error {
	run.Fprintf(w, "waiting for the apiserver to answer\n")
	return waitForAPIServer(clusterName, apiServerTimeout)
}

// waitForAPIServer polls /readyz until the apiserver answers. The polls are
// silent (their trace would otherwise repeat for minutes) and the last failure —
// stderr included — is folded into the timeout error so a caller reports why it
// never came up.
//
// --request-timeout is what makes the deadline enforceable: kubectl waits
// forever by default, and one poll against an apiserver that completes the TLS
// handshake but never answers would otherwise hang the whole command silently,
// past any deadline checked between polls.
func waitForAPIServer(clusterName string, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	for {
		_, err := run.OutputTo(io.Discard, "kubectl",
			"--context", "kind-"+clusterName, "--request-timeout=10s",
			"get", "--raw", "/readyz")
		if err == nil {
			return nil
		}
		if !time.Now().Before(deadline) {
			return fmt.Errorf("apiserver did not become ready within %s: %w", timeout, withStderr(err))
		}
		time.Sleep(2 * time.Second)
	}
}

// withStderr folds a failed command's captured stderr into its error. The
// Output helpers capture it onto the ExitError, where "exit status 1" is all a
// caller would otherwise be able to report — and these errors are the ones that
// decide whether a cluster is discarded.
func withStderr(err error) error {
	var ee *exec.ExitError
	if errors.As(err, &ee) && len(ee.Stderr) > 0 {
		return fmt.Errorf("%w: %s", err, strings.TrimSpace(string(ee.Stderr)))
	}
	return err
}
