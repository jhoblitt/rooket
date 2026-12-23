package cmd

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"

	"github.com/jhoblitt/rooket/internal/cluster"
	"github.com/jhoblitt/rooket/internal/vm"
	"github.com/jhoblitt/rooket/internal/zot"
)

// runStep runs c with args as its command line and returns what it printed.
// Every flag of c, and the variable behind it, is restored afterwards.
func runStep(t *testing.T, c *cobra.Command, args ...string) (string, error) {
	t.Helper()
	c.Flags().VisitAll(func(f *pflag.Flag) {
		prev, changed := f.Value.String(), f.Changed
		t.Cleanup(func() {
			_ = f.Value.Set(prev)
			f.Changed = changed
		})
	})
	if err := c.ParseFlags(args); err != nil {
		t.Fatalf("parse %v: %v", args, err)
	}
	var err error
	out := captureStdout(t, func() {
		captureStderr(t, func() { err = c.RunE(c, nil) })
	})
	return out, err
}

// registrySumRE matches the digest of a registry's config, which changes
// whenever rooket's pin of zot does.
var registrySumRE = regexp.MustCompile(`registry-config=[0-9a-f]{64}`)

// stepNormalizer is hostNormalizer, with rooket's pins of the node image and
// of zot, and the digest of the registry's config, replaced too.
func stepNormalizer(h upHost) func(string) string {
	host := hostNormalizer(h)
	return func(s string) string {
		s = strings.ReplaceAll(host(s), defaultNodeImage, "<node-image>")
		s = strings.ReplaceAll(s, zot.Image, "<zot>")
		return registrySumRE.ReplaceAllString(s, "registry-config=<sum>")
	}
}

// stepwiseKindToday is what block setup, cluster create and block teardown ran
// on stubUpHost's host and printed, for a one-worker kind cluster c1 with one
// disk, before any of them could act on a VM cluster: recorded from that code
// and normalized by stepNormalizer. cluster create's steps run concurrently,
// so its host log is sorted.
var stepwiseKindToday = []struct {
	log []string
	out string
}{
	{ // rooket block setup
		log: []string{
			"truncate -s 10G <root>/home/.local/share/rooket/c1/worker0-disk0.img",
		},
		out: `==> creating disk images
+ truncate -s 10G <root>/home/.local/share/rooket/c1/worker0-disk0.img
created <root>/home/.local/share/rooket/c1/worker0-disk0.img (10GiB)
==> iSCSI targets already present, skipping privileged setup
==> waiting for block devices
worker0 disk0: <root>/dev/sdz
`,
	},
	{ // rooket cluster create
		log: []string{
			"helm --kube-context kind-c1 -n rook-ceph list -o json --filter ^my-prometheus-operator-crds$",
			"helm --kube-context kind-c1 -n rook-ceph list -o json --filter ^prometheus-operator-crds$",
			"helm --kube-context kind-c1 -n rook-ceph list -o json --filter ^prometheus-operator-crds$",
			"helm --kube-context kind-c1 -n rook-ceph upgrade --install prometheus-operator-crds prometheus-operator-crds --repo https://prometheus-community.github.io/helm-charts --version 29.0.0 --create-namespace",
			"kind create cluster --name c1 --config <root>/tmp/rooket-kind-c1.yaml --image <node-image>",
			"kind get clusters",
			"kind get nodes --name c1",
			"kind get nodes --name c1",
			"kubectl apply --context kind-c1 -f -",
			"podman exec -i c1-control-plane sh -c eval \"$(cat)\"",
			"podman exec -i c1-control-plane sh -c eval \"$(cat)\"",
			"podman exec -i c1-worker sh -c eval \"$(cat)\"",
			"podman exec -i c1-worker sh -c eval \"$(cat)\"",
			"podman inspect -f {{range $name, $net := .NetworkSettings.Networks}}{{$name}} {{end}} rooket-cache",
			"podman network ls --filter name=^kind$ --format {{.Name}}",
			"podman ps -a --filter name=^c1-registry$ --format {{.Names}}",
			"podman ps -a --filter name=^rooket-cache$ --format {{.Names}}",
			"podman ps -a --filter name=^rooket-cache$ --format {{.Names}}",
			"podman run -d --restart=always -p 127.0.0.1:5000:5000 -v rooket-cache-data:/var/lib/zot -v <root>/home/.config/rooket/cache-config.json:/etc/zot/config.json:ro,z --name rooket-cache --network=kind <zot> serve /etc/zot/config.json",
			"podman run -d --restart=always -p 127.0.0.1:<port>:5000 -v <root>/home/.local/share/rooket/c1/registry-config.json:/etc/zot/config.json:ro,z --label dev.rooket.registry-config=<sum> --name c1-registry --network=kind <zot> serve /etc/zot/config.json",
			"podman update --pids-limit -1 c1-control-plane",
			"podman update --pids-limit -1 c1-worker",
		},
		out: `==> locating iSCSI block devices
worker0 disk0: <root>/dev/sdz
==> kind cluster
+ KIND_EXPERIMENTAL_PROVIDER=podman kind get clusters
kind cluster config:
kind: Cluster
apiVersion: kind.x-k8s.io/v1alpha4
containerdConfigPatches:
- |-
  [plugins."io.containerd.grpc.v1.cri".registry]
    config_path = "/etc/containerd/certs.d"
nodes:
- role: control-plane
- role: worker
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
  - hostPath: <root>/dev/sdz
    containerPath: <root>/dev/sdz
    propagation: HostToContainer

+ kind create cluster --name c1 --config <root>/tmp/rooket-kind-c1.yaml --image <node-image>
==> preparing nodes, registry, cache, ConfigMap, and prometheus CRDs (concurrent)
==> preparing nodes for OSD provisioning
+ kind get nodes --name c1
+ podman update --pids-limit -1 c1-control-plane
pids limit lifted on node c1-control-plane
+ podman exec -i c1-control-plane sh -c eval "$(cat)"
ROOKET_DONE
+ podman update --pids-limit -1 c1-worker
pids limit lifted on node c1-worker
+ podman exec -i c1-worker sh -c eval "$(cat)"
ROOKET_DONE
==> creating local OCI registry on the kind network
installed registry config <root>/home/.local/share/rooket/c1/registry-config.json
+ podman ps -a --filter name=^c1-registry$ --format {{.Names}}
+ podman run -d --restart=always -p 127.0.0.1:<port>:5000 -v <root>/home/.local/share/rooket/c1/registry-config.json:/etc/zot/config.json:ro,z --label dev.rooket.registry-config=<sum> --name c1-registry --network=kind <zot> serve /etc/zot/config.json
==> applying local-registry-hosting ConfigMap
+ kubectl apply --context kind-c1 -f -
==> installing prometheus-operator-crds helm chart
+ helm --kube-context kind-c1 -n rook-ceph list -o json --filter ^prometheus-operator-crds$
+ helm --kube-context kind-c1 -n rook-ceph list -o json --filter ^my-prometheus-operator-crds$
+ helm --kube-context kind-c1 -n rook-ceph list -o json --filter ^prometheus-operator-crds$
+ helm --kube-context kind-c1 -n rook-ceph upgrade --install prometheus-operator-crds prometheus-operator-crds --repo https://prometheus-community.github.io/helm-charts --version 29.0.0 --create-namespace
==> starting the shared OCI pull-through cache
+ podman ps -a --filter name=^rooket-cache$ --format {{.Names}}
+ podman ps -a --filter name=^rooket-cache$ --format {{.Names}}
+ podman run -d --restart=always -p 127.0.0.1:5000:5000 -v rooket-cache-data:/var/lib/zot -v <root>/home/.config/rooket/cache-config.json:/etc/zot/config.json:ro,z --name rooket-cache --network=kind <zot> serve /etc/zot/config.json
==> configuring containerd mirrors on cluster nodes
+ kind get nodes --name c1
+ podman exec -i c1-control-plane sh -c eval "$(cat)"
ROOKET_DONE
configured containerd mirrors on node c1-control-plane
+ podman exec -i c1-worker sh -c eval "$(cat)"
ROOKET_DONE
configured containerd mirrors on node c1-worker

Cluster "c1" is ready.

  kubectl:           rooket k <args>   (or: export KUBECONFIG="$(rooket kubeconfig --path)")
  local registry:    localhost:<port>
  push images with:  podman push localhost:<port>/<image>
  image cache:       rooket-cache (shared by every rooket cluster on this host)

`,
	},
	{ // rooket block teardown
		log: []string{
			"sudo -n cat /etc/sudoers.d/rooket",
			"sudo -n <root>/bin/iscsiadm -m node -T iqn.2003-01.local.rooket:c1-worker0-disk0 -u",
			"sudo -n <root>/bin/iscsiadm -m node -T iqn.2003-01.local.rooket:c1-worker0-disk0 -o delete",
			"sudo -n <root>/bin/targetcli /iscsi delete iqn.2003-01.local.rooket:c1-worker0-disk0",
			"sudo -n <root>/bin/targetcli /backstores/fileio delete c1-worker0-disk0",
			"sudo -n <root>/bin/targetcli saveconfig",
		},
		out: `==> tearing down iSCSI targets
+ sudo -n <root>/bin/iscsiadm -m node -T iqn.2003-01.local.rooket:c1-worker0-disk0 -u
+ sudo -n <root>/bin/iscsiadm -m node -T iqn.2003-01.local.rooket:c1-worker0-disk0 -o delete
+ sudo -n <root>/bin/targetcli /iscsi delete iqn.2003-01.local.rooket:c1-worker0-disk0
+ sudo -n <root>/bin/targetcli /backstores/fileio delete c1-worker0-disk0
+ sudo -n <root>/bin/targetcli saveconfig
disk images preserved (pass --delete-disks to remove them)
`,
	},
}

// A person who never asks for a VM sees no change: block setup, cluster create
// and block teardown of a kind cluster run on the host and print what they did
// before, whether the cluster is new or existing, and with $ROOKET_VM exported
// for an existing one, and no hypervisor or libvirt is asked anything.
func TestStepwiseKindUnchanged(t *testing.T) {
	for _, tc := range []struct {
		name     string
		existing bool
		env      string
	}{
		{name: "a new cluster"},
		{name: "an existing cluster", existing: true},
		{name: "an existing cluster with ROOKET_VM=1", existing: true, env: "1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := stubUpHost(t, "c1")
			f := newFakeHypervisor()
			useFakeHypervisor(t, f)
			if tc.existing {
				if err := writeShape("c1", clusterShape{Workers: 1, DiskCount: 1, IQNDate: "2003-01", IPFamily: "ipv4"}); err != nil {
					t.Fatal(err)
				}
				if err := writeRegistryPort("c1", h.port); err != nil {
					t.Fatal(err)
				}
			}
			t.Setenv("ROOKET_VM", tc.env)
			normal := stepNormalizer(h)

			for i, step := range []struct {
				c    *cobra.Command
				args []string
			}{
				{blockSetupCmd, []string{"--name", "c1", "--workers", "1"}},
				{createCmd, []string{"--name", "c1", "--workers", "1", "--registry-port", strconv.Itoa(h.port)}},
				{blockTeardownCmd, []string{"--name", "c1"}},
			} {
				before := len(h.calls(t))
				out, err := runStep(t, step.c, step.args...)
				if err != nil {
					t.Fatalf("%s: %v\n%s", step.c.CommandPath(), err, out)
				}
				var log []string
				for _, l := range h.calls(t)[before:] {
					log = append(log, normal(l))
				}
				if step.c == createCmd {
					slices.Sort(log)
				}
				want := stepwiseKindToday[i]
				if !slices.Equal(log, want.log) {
					t.Errorf("%s ran on the host\n%s\nwant what it ran before:\n%s",
						step.c.CommandPath(), strings.Join(log, "\n"), strings.Join(want.log, "\n"))
				}
				if got := normal(out); got != want.out {
					t.Errorf("%s printed\n%s\nwant what it printed before:\n%s", step.c.CommandPath(), got, want.out)
				}
			}
			requireCalls(t, f)
			if isVM("c1") {
				t.Error("a kind cluster was recorded as a VM cluster")
			}
		})
	}
}

// vmStepHost is a stubbed host, as stubUpHost makes it, for a VM cluster c1:
// every port is free, f is the hypervisor, and its guests are g.
func vmStepHost(t *testing.T, g *fakeGuest) (upHost, *fakeHypervisor) {
	t.Helper()
	h := stubUpHost(t, "c1")
	allPortsBindable(t)
	f := newFakeHypervisor()
	useFakeHypervisor(t, f)
	f.guest = g
	return h, f
}

// recordedVMCluster makes c1 a VM cluster up has brought up before: recorded,
// with its VM's files, its domain in the record of rooket's domains and in
// state, and its registry port.
func recordedVMCluster(t *testing.T, f *fakeHypervisor, state vm.State, registryPort int) testVMFiles {
	t.Helper()
	if err := writeMode("c1", modeVM); err != nil {
		t.Fatal(err)
	}
	files := existingVM(t, "c1", recordedVM)
	if err := recordDomain("c1"); err != nil {
		t.Fatal(err)
	}
	if err := writeRegistryPort("c1", registryPort); err != nil {
		t.Fatal(err)
	}
	if state != vm.Absent {
		f.setDomain("c1", state, true)
	}
	return files
}

// watchVMOrder has f watch that a VM cluster's first steps run in up's order:
// the host is checked for running a VM before the cluster has a state
// directory, the cluster is recorded as a VM cluster before anything is made
// for its VM or done to a domain, and its registry port is recorded before
// its VM is made to run. Asking libvirt about the cluster's domain comes
// earlier, since a domain rooket did not create is refused before anything is
// recorded. The function it returns fails the test unless each held, and
// returns the registry port recorded then.
func watchVMOrder(t *testing.T, f *fakeHypervisor, name string) func() int {
	t.Helper()
	dir, err := stateDirPath(name)
	if err != nil {
		t.Fatal(err)
	}
	var preflightFirst, modeFirst, preflighted, asked bool
	var port int
	f.hook = func(call string) {
		switch {
		case call == "preflight" && !preflighted:
			preflighted, preflightFirst = true, !dirExists(t, dir)
		case call == "preflight":
			port = readRegistryPort(name)
		case strings.HasPrefix(call, "state ") || strings.HasPrefix(call, "marked "):
		case !asked:
			asked, modeFirst = true, isVM(name)
		}
	}
	return func() int {
		t.Helper()
		if !preflightFirst {
			t.Error("the state directory existed when the host was first checked for running a VM")
		}
		if !modeFirst {
			t.Error("the cluster was not recorded as a VM cluster when its VM was first acted on")
		}
		if port == 0 {
			t.Error("no registry port was recorded when the VM was made to run")
		}
		return port
	}
}

// requireForwards fails the test unless the one domain f defined forwards
// registry port port.
func requireForwards(t *testing.T, f *fakeHypervisor, port int) {
	t.Helper()
	if len(f.defined) != 1 || f.defined[0].Ports.Registry != port {
		t.Errorf("defined %+v, want one domain forwarding registry port %d", f.defined, port)
	}
}

// isGuestRooket reports whether cmd runs the guest's rooket with arguments
// that begin with sub.
func isGuestRooket(cmd string, sub ...string) bool {
	args, ok := guestRooketArgs(cmd)
	return ok && len(args) >= len(sub) && slices.Equal(args[:len(sub)], sub)
}

// guestRanRooket reports whether the guest ran its rooket with arguments that
// begin with sub.
func guestRanRooket(cmds []string, sub ...string) bool {
	return slices.ContainsFunc(cmds, func(c string) bool { return isGuestRooket(c, sub...) })
}

func TestBlockSetupVM(t *testing.T) {
	for _, tc := range []struct {
		name     string
		recorded bool
		args     []string
	}{
		{name: "a new cluster given --vm", args: []string{"--vm"}},
		{name: "a recorded VM cluster", recorded: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := upGuest(t)
			h, f := vmStepHost(t, g)
			var order func() int
			if tc.recorded {
				recordedVMCluster(t, f, vm.ShutOff, h.port)
			} else {
				order = watchVMOrder(t, f, "c1")
			}

			out, err := runStep(t, blockSetupCmd, append([]string{"--name", "c1", "--workers", "1"}, tc.args...)...)
			if err != nil {
				t.Fatalf("block setup: %v\n%s", err, out)
			}

			log := h.calls(t)
			requireNoCommands(t, log, "truncate", "targetcli", "iscsiadm", "sudo", "pkexec", "systemctl")
			if tc.recorded {
				requireCalls(t, f, "preflight", "state c1", "marked c1", "state c1", "preflight", "state c1", "marked c1", "define c1", "start c1", "dial")
				requireForwards(t, f, h.port)
				if len(log) != 0 {
					t.Errorf("block setup of a recorded VM cluster ran on the host:\n%s", strings.Join(log, "\n"))
				}
			} else {
				port := order()
				requireCalls(t, f, "preflight", "state c1", "state c1", "preflight", "state c1", "prepared", "overlay", "disk", "define c1", "start c1", "dial")
				requireForwards(t, f, port)
			}

			cmds := g.commands()
			requireFlags(t, guestRun(t, cmds, "block", "setup"), blockSetupCmd, map[string]string{
				"workers": "1", "disk-count": "1", "disk-size": "10", "iqn-date": "2003-01",
			})
			if guestRanRooket(cmds, "cluster") || guestRanRooket(cmds, "down") {
				t.Errorf("guest ran %q, want only block setup of the guest's rooket", cmds)
			}
			if n := g.closeCalls(); n != 1 {
				t.Errorf("closed the guest connection %d times, want once", n)
			}
			if !isVM("c1") {
				t.Error("the cluster is not recorded as a VM cluster")
			}
		})
	}
}

func TestClusterCreateVM(t *testing.T) {
	for _, tc := range []struct {
		name     string
		recorded bool
		args     []string
	}{
		{name: "a new cluster given --vm", args: []string{"--vm"}},
		{name: "a recorded VM cluster", recorded: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := upGuest(t)
			h, f := vmStepHost(t, g)
			var order func() int
			if tc.recorded {
				recordedVMCluster(t, f, vm.ShutOff, h.port)
			} else {
				order = watchVMOrder(t, f, "c1")
			}

			args := append([]string{"--name", "c1", "--registry-port", strconv.Itoa(h.port)}, tc.args...)
			out, err := runStep(t, createCmd, args...)
			if err != nil {
				t.Fatalf("cluster create: %v\n%s", err, out)
			}

			log := h.calls(t)
			if tc.recorded {
				requireCalls(t, f, "preflight", "state c1", "marked c1", "state c1", "preflight", "state c1", "marked c1", "define c1", "start c1", "dial")
				if len(log) != 0 {
					t.Errorf("cluster create of a recorded VM cluster ran on the host:\n%s", strings.Join(log, "\n"))
				}
			} else {
				if port := order(); port != h.port {
					t.Errorf("recorded registry port %d when the VM was made to run, want %d", port, h.port)
				}
				requireCalls(t, f, "preflight", "state c1", "state c1", "preflight", "state c1", "prepared", "overlay", "disk", "define c1", "start c1", "dial")
				// Deciding the mode of a cluster with no state asks the
				// installed engine whether a kind cluster of that name is live.
				if !slices.Equal(log, []string{"kind get clusters"}) {
					t.Errorf("the host ran\n%s\nwant only the mode decision's kind get clusters", strings.Join(log, "\n"))
				}
			}
			requireForwards(t, f, h.port)

			cmds := g.commands()
			requireFlags(t, guestRun(t, cmds, "cluster", "create"), createCmd, map[string]string{
				"workers": "3", "disk-count": "1", "iqn-date": "2003-01", "ip-family": "ipv4",
				"node-image":                       defaultNodeImage,
				"prometheus-operator-crds-version": "29.0.0",
				"prometheus-operator-crds-release": cluster.DefaultPromCRDsRelease,
				"registry-port":                    strconv.Itoa(h.port),
				"cache-addr":                       "10.0.0.1:5000",
				"api-port":                         "6443",
				"registry-listen":                  "0.0.0.0",
			})
			if guestRanRooket(cmds, "block") || guestRanRooket(cmds, "down") {
				t.Errorf("guest ran %q, want only cluster create of the guest's rooket", cmds)
			}
			if n := g.closeCalls(); n != 1 {
				t.Errorf("closed the guest connection %d times, want once", n)
			}
			kc, err := kubeconfigPath("c1")
			if err != nil {
				t.Fatal(err)
			}
			if _, err := os.Stat(kc); err != nil {
				t.Errorf("the host kubeconfig of the created cluster: %v", err)
			}
			wantShape := clusterShape{Workers: 3, DiskCount: 1, IQNDate: "2003-01", IPFamily: "ipv4"}
			if s, ok := readShape("c1"); !ok || s != wantShape {
				t.Errorf("recorded shape = %+v, %v; want %+v", s, ok, wantShape)
			}
		})
	}
}

// The guest's cluster create says what it lacks, and that is what the user
// sees; the host records no cluster.
func TestClusterCreateVMGuestDevicesMissing(t *testing.T) {
	const missing = "iSCSI device for worker 0 disk 0 not found (run 'rooket block setup' first)"
	base := upGuest(t)
	g := &fakeGuest{answer: func(cmd string) fakeGuestReply {
		if isGuestRooket(cmd, "cluster", "create") {
			return fakeGuestReply{stderr: guestFailed + missing + "\n", err: &vm.ExitError{Code: 1}}
		}
		return base.answer(cmd)
	}}
	h, f := vmStepHost(t, g)
	recordedVMCluster(t, f, vm.Running, h.port)
	before, _ := readShape("c1")

	out, err := runStep(t, createCmd, "--name", "c1", "--workers", "2")
	if err == nil {
		t.Fatalf("cluster create with the guest's devices missing = nil, want an error\n%s", out)
	}
	if !strings.Contains(err.Error(), missing) {
		t.Errorf("cluster create = %v, want the guest's own %q", err, missing)
	}
	if !strings.Contains(out, missing) {
		t.Errorf("cluster create printed\n%s\nwant the guest's own %q", out, missing)
	}
	kc, kerr := kubeconfigPath("c1")
	if kerr != nil {
		t.Fatal(kerr)
	}
	requireFileGone(t, kc)
	if s, _ := readShape("c1"); s != before {
		t.Errorf("recorded shape %+v for a cluster that was not created, want %+v kept", s, before)
	}
}

// A running VM forwards the registry port it was started with, so cluster
// create refuses another one asked for, as up does, rather than ignoring it.
func TestClusterCreateVMRefusesAnotherRegistryPort(t *testing.T) {
	g := upGuest(t)
	h, f := vmStepHost(t, g)
	recordedVMCluster(t, f, vm.Running, h.port)

	_, err := runStep(t, createCmd, "--name", "c1", "--registry-port", strconv.Itoa(h.port+1))
	if want := fmt.Sprintf("cluster %q already uses registry port %d", "c1", h.port); err == nil || !strings.Contains(err.Error(), want) {
		t.Fatalf("cluster create with another registry port = %v, want %q", err, want)
	}
	// down keeps a VM cluster's registry port; only removing its VM frees it.
	if !strings.Contains(err.Error(), "rooket down --delete-disks --name c1") || strings.Contains(err.Error(), "'rooket down' first") {
		t.Errorf("cluster create with another registry port = %v, want advice that works for a VM cluster", err)
	}
	requireCalls(t, f, "preflight", "state c1", "marked c1")
	if cmds := g.commands(); len(cmds) != 0 {
		t.Errorf("guest ran %q, want nothing", cmds)
	}
}

// In the VM the API server has the port, so the registry could never start.
func TestClusterCreateVMRefusesTheAPIServersPort(t *testing.T) {
	g := upGuest(t)
	_, f := vmStepHost(t, g)

	_, err := runStep(t, createCmd, "--vm", "--name", "c1", "--registry-port", "6443")
	if err == nil || !strings.Contains(err.Error(), "--registry-port 6443 cannot be used") {
		t.Fatalf("cluster create --vm --registry-port 6443 = %v, want it refused", err)
	}
	requireCalls(t, f)
	if dir, err := stateDirPath("c1"); err != nil {
		t.Fatal(err)
	} else if _, err := os.Stat(dir); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("the refused cluster left %s: %v", dir, err)
	}
}

// guestKindNodes is a guest fit to run cluster c1 that has kind nodes for c1,
// from the start, left by a creation cut short, when nodes and otherwise once
// the guest's rooket has created the cluster, until it is taken down. It has a
// kubeconfig for c1 only while the cluster is whole.
func guestKindNodes(t *testing.T, nodes bool) *fakeGuest {
	t.Helper()
	base := upGuest(t)
	var mu sync.Mutex
	whole := false
	return &fakeGuest{answer: func(cmd string) fakeGuestReply {
		mu.Lock()
		defer mu.Unlock()
		if cmd == guestKubeconfigProbe("c1") && !whole {
			return fakeGuestReply{stdout: "missing\n"}
		}
		if cmd == guestKindProbe {
			if nodes {
				return fakeGuestReply{stdout: "3f2a9c1e0b7d\n9e8d7c6b5a40\n"}
			}
			return fakeGuestReply{}
		}
		switch {
		case isGuestRooket(cmd, "cluster", "create"):
			nodes, whole = true, true
		case isGuestRooket(cmd, "down"):
			nodes, whole = false, false
		}
		return base.answer(cmd)
	}}
}

// A VM cluster brought up step by step has what is left of an old cluster
// deleted in its guest only when there is one: not by block setup, nor by the
// cluster create that follows it, nor by block setup of the complete cluster,
// and once by the cluster create that follows a cluster delete.
func TestStepwiseVMCleansOnlyWhenDue(t *testing.T) {
	g := guestKindNodes(t, false)
	vmStepHost(t, g)

	// probe is whether the guest is asked for the cluster's kind nodes: only
	// when it has no kubeconfig for a cluster not recorded as down.
	for _, step := range []struct {
		c            *cobra.Command
		args         []string
		probe, clean bool
	}{
		{c: blockSetupCmd, args: []string{"--vm"}, probe: true},
		{c: createCmd, probe: true},
		{c: blockSetupCmd},
		{c: deleteCmd},
		{c: createCmd, clean: true},
	} {
		before := len(g.commands())
		out, err := runStep(t, step.c, append([]string{"--name", "c1"}, step.args...)...)
		if err != nil {
			t.Fatalf("%s: %v\n%s", step.c.CommandPath(), err, out)
		}
		cmds := g.commands()[before:]
		if probed := slices.Contains(cmds, guestKindProbe); probed != step.probe {
			t.Errorf("%s asked the guest for kind nodes = %v, want %v; guest ran %q", step.c.CommandPath(), probed, step.probe, cmds)
		}
		var downs []int
		for i, c := range cmds {
			if isGuestRooket(c, "down") {
				downs = append(downs, i)
			}
		}
		if !step.clean {
			if len(downs) != 0 || strings.Contains(out, "deleting what is left") {
				t.Errorf("%s cleaned the guest: it ran %q and printed\n%s", step.c.CommandPath(), cmds, out)
			}
			continue
		}
		if len(downs) != 1 || downs[0] > guestRun(t, cmds, "cluster", "create").at {
			t.Errorf("%s: guest ran %q, want rooket down once, before cluster create", step.c.CommandPath(), cmds)
		}
	}
	if r := readVMRecordOK(t, "c1"); r.Down {
		t.Error("vm.json still says the cluster is down after it was created again")
	}
}

// The VM's flags work for block setup and cluster create as they do for up:
// the size they ask for is the VM's, --vm-ignore-memory starts a VM the host
// has too little memory for, and a kind cluster refuses them all before
// anything runs. A cluster in a VM keeps its disk images in its VM.
func TestStepwiseVMFlags(t *testing.T) {
	t.Run("the size asked for", func(t *testing.T) {
		_, f := vmStepHost(t, upGuest(t))
		f.availableMiB = 1024

		out, err := runStep(t, blockSetupCmd, "--name", "c1", "--vm",
			"--vm-memory", "8", "--vm-cpus", "2", "--vm-disk", "20", "--vm-ignore-memory")
		if err != nil {
			t.Fatalf("block setup: %v\n%s", err, out)
		}
		if len(f.defined) != 1 || f.defined[0].MemoryMiB != 8192 || f.defined[0].VCPUs != 2 {
			t.Errorf("defined %+v, want one domain of 8192 MiB and 2 vCPUs", f.defined)
		}
		if len(f.disks) != 1 || f.disks[0].sizeGB != 20 {
			t.Errorf("created data disks %+v, want one of 20 GiB", f.disks)
		}
		if !slices.Contains(f.log(), "start c1") {
			t.Errorf("hypervisor calls = %q, want the VM started", f.log())
		}
	})

	// Each refusal comes before anything is asked of libvirt or the host, the
	// installed engines' listing of kind clusters included: --vm decides the
	// mode by itself, and a recorded VM cluster's record does.
	guestFlag := func(flag string) string {
		return "--" + flag + " is set by rooket for the cluster inside a VM; it does not apply to a cluster that runs in one"
	}
	const dataDir = "--data-dir does not apply to a cluster that runs in a VM: its disk images are in its VM"
	for _, tc := range []struct {
		name     string
		recorded bool // c1 is a VM cluster already
		c        *cobra.Command
		args     []string
		want     string
	}{
		{name: "block setup: a size for a kind cluster", c: blockSetupCmd, args: []string{"--vm-memory", "8"},
			want: "--vm-memory applies only to a cluster that runs in a VM; pass --vm for one"},
		{name: "cluster create: a size for a kind cluster", c: createCmd, args: []string{"--vm-ignore-memory"},
			want: "--vm-ignore-memory applies only to a cluster that runs in a VM; pass --vm for one"},
		{name: "block setup --vm: a disk image directory", c: blockSetupCmd, args: []string{"--vm", "--data-dir", "/srv/disks"},
			want: dataDir},
		{name: "block setup of a VM cluster: a disk image directory", recorded: true, c: blockSetupCmd,
			args: []string{"--data-dir", "/srv/disks"}, want: dataDir},
		{name: "cluster create --vm: the cache's address", c: createCmd, args: []string{"--vm", "--cache-addr", "10.0.0.1:5000"},
			want: guestFlag("cache-addr")},
		{name: "cluster create --vm: the API server's port", c: createCmd, args: []string{"--vm", "--api-port", "6443"},
			want: guestFlag("api-port")},
		{name: "cluster create of a VM cluster: the registry's address", recorded: true, c: createCmd,
			args: []string{"--registry-listen", "0.0.0.0"}, want: guestFlag("registry-listen")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, f := vmStepHost(t, upGuest(t))
			if tc.recorded {
				recordedVMCluster(t, f, vm.Running, h.port)
			}

			_, err := runStep(t, tc.c, append([]string{"--name", "c1"}, tc.args...)...)
			if err == nil || err.Error() != tc.want {
				t.Fatalf("%s %v = %v, want %q", tc.c.CommandPath(), tc.args, err, tc.want)
			}
			requireCalls(t, f)
			if log := h.calls(t); len(log) != 0 {
				t.Errorf("a refused %s ran on the host:\n%s", tc.c.CommandPath(), strings.Join(log, "\n"))
			}
			if dir, _ := stateDirPath("c1"); !tc.recorded && dirExists(t, dir) {
				t.Errorf("a refused %s left state directory %s", tc.c.CommandPath(), dir)
			}
			if _, err := os.Stat(clusterLockFile(t, "c1")); !tc.recorded && !errors.Is(err, fs.ErrNotExist) {
				t.Errorf("a refused %s left the cluster's lock file (stat: %v)", tc.c.CommandPath(), err)
			}
		})
	}
}

// The cluster create after a block setup, given no flags, must build the shape
// the disks were set up for, however the block setup itself ended.
func TestBlockSetupRecordsTheShape(t *testing.T) {
	for _, args := range [][]string{nil, {"--vm"}} {
		t.Run(fmt.Sprint(args), func(t *testing.T) {
			vmStepHost(t, upGuest(t))
			// The kind cluster's disks are there, so nothing waits for them.
			byPath := t.TempDir()
			keep(t, &hostByPathDir)
			hostByPathDir = func() string { return byPath }
			for _, d := range iscsiDiskList("c1", "", "2003-01", 2, 2) {
				if err := os.Symlink("/dev/null", filepath.Join(byPath, iscsiByPathPrefix+d.targetIQN+iscsiByPathSuffix)); err != nil {
					t.Fatal(err)
				}
			}
			out, err := runStep(t, blockSetupCmd, append([]string{"--name", "c1", "--workers", "2", "--disk-count", "2"}, args...)...)
			want := clusterShape{Workers: 2, DiskCount: 2, IQNDate: "2003-01", IPFamily: cluster.IPv4}
			if got, ok := readShape("c1"); !ok || got != want {
				t.Errorf("recorded shape = %+v, %v; want %+v (block setup = %v)\n%s", got, ok, want, err, out)
			}
		})
	}
}

// cluster create deletes a stopped cluster asked for in another shape, as up
// does.
func TestClusterCreateVMRefusesALostShape(t *testing.T) {
	h, f := vmStepHost(t, upGuest(t))
	files := recordedVMCluster(t, f, vm.ShutOff, h.port)
	if err := os.Remove(filepath.Join(filepath.Dir(files.dir), shapeFile)); err != nil {
		t.Fatal(err)
	}
	out, err := runStep(t, createCmd, "--name", "c1")
	if err == nil || !strings.Contains(err.Error(), "pass the --workers and --disk-count it was created with") {
		t.Fatalf("cluster create = %v, want the lost shape refused\n%s", err, out)
	}
	requireNoCalls(t, f, "start", "dial")
}

// The next up without flags would delete a stopped kind cluster whose own
// shape was recorded over, to build the other.
func TestBlockSetupKeepsTheShapeOfAKindClusterWithoutItsKubeconfig(t *testing.T) {
	h, _ := vmStepHost(t, upGuest(t))
	if err := os.WriteFile(filepath.Join(h.root, "bin", "kind"), []byte("#!/bin/sh\necho c1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	want := clusterShape{Workers: 2, DiskCount: 1, IQNDate: "2003-01", IPFamily: cluster.IPv4}
	if err := writeShape("c1", want); err != nil {
		t.Fatal(err)
	}
	out, err := runStep(t, blockSetupCmd, "--name", "c1", "--workers", "1")
	if err != nil {
		t.Fatalf("block setup: %v\n%s", err, out)
	}
	if got, ok := readShape("c1"); !ok || got != want {
		t.Errorf("recorded shape = %+v, %v; want %+v kept", got, ok, want)
	}
}

// block setup of a VM cluster with no disks makes its VM run, and says it
// has no block setup to run there.
func TestBlockSetupVMWithoutDisks(t *testing.T) {
	g := upGuest(t)
	_, f := vmStepHost(t, g)

	out, err := runStep(t, blockSetupCmd, "--name", "c1", "--vm", "--disk-count", "0")
	if err != nil {
		t.Fatalf("block setup: %v\n%s", err, out)
	}
	if !slices.Contains(f.log(), "start c1") {
		t.Errorf("hypervisor calls = %q, want the VM started", f.log())
	}
	if guestRanRooket(g.commands(), "block") {
		t.Errorf("guest ran %q, want no block setup for a cluster with no disks", g.commands())
	}
	if want := "==> block setup in the VM (skipped: --disk-count 0 gives the cluster no disks)\n"; !strings.Contains(out, want) {
		t.Errorf("block setup printed\n%s\nwant %q", out, want)
	}
}

// block setup of a VM cluster recorded as down first deletes what is left of
// the old cluster in its VM, then runs block setup there, and nothing else:
// the cluster is created by cluster create.
func TestBlockSetupVMCleansAClusterRecordedAsDown(t *testing.T) {
	g := upGuest(t)
	h, f := vmStepHost(t, g)
	recordedVMCluster(t, f, vm.ShutOff, h.port)
	r := readVMRecordOK(t, "c1")
	r.Down = true
	if err := writeVMRecord("c1", r); err != nil {
		t.Fatal(err)
	}

	out, err := runStep(t, blockSetupCmd, "--name", "c1", "--workers", "1")
	if err != nil {
		t.Fatalf("block setup: %v\n%s", err, out)
	}
	cmds := g.commands()
	down := slices.IndexFunc(cmds, func(c string) bool { return isGuestRooket(c, "down") })
	trim := slices.Index(cmds, "fstrim -a")
	block := guestRun(t, cmds, "block", "setup")
	if down < 0 || trim < down || block.at < trim {
		t.Errorf("guest ran %q, want rooket down, then fstrim -a, then block setup", cmds)
	}
	if guestRanRooket(cmds, "cluster") {
		t.Errorf("guest ran %q, want no cluster create", cmds)
	}
	if r := readVMRecordOK(t, "c1"); r.Down {
		t.Error("vm.json still says the cluster is down after what was left of it was deleted")
	}
	kc, err := kubeconfigPath("c1")
	if err != nil {
		t.Fatal(err)
	}
	requireFileGone(t, kc)
}

// A cluster whose creation in its VM was cut short, whose kind nodes
// the guest holds without a kubeconfig, is deleted in the VM
// before cluster create creates it again.
func TestClusterCreateVMCleansACutShortCreation(t *testing.T) {
	g := guestKindNodes(t, true)
	h, f := vmStepHost(t, g)
	recordedVMCluster(t, f, vm.Running, h.port)

	out, err := runStep(t, createCmd, "--name", "c1")
	if err != nil {
		t.Fatalf("cluster create: %v\n%s", err, out)
	}
	cmds := g.commands()
	down := slices.IndexFunc(cmds, func(c string) bool { return isGuestRooket(c, "down") })
	if down < 0 || down > guestRun(t, cmds, "cluster", "create").at {
		t.Errorf("guest ran %q, want rooket down before cluster create", cmds)
	}
	if !strings.Contains(out, `cluster "c1" was not completely created last time`) {
		t.Errorf("cluster create printed\n%s\nwant it to say why it deletes what is in the VM", out)
	}
	kc, err := kubeconfigPath("c1")
	if err != nil {
		t.Fatal(err)
	}
	requireFileKept(t, kc)
}

// liveKindHost is stubUpHost's host for cluster c1, which is a live kind
// cluster under podman, its nodes running, without a state directory or any
// iSCSI target.
func liveKindHost(t *testing.T) upHost {
	t.Helper()
	h := stubUpHost(t, "c1")
	bin := filepath.Join(h.root, "bin")
	stubs := map[string]string{
		"kind": `case "$1 $2" in
"get clusters") echo c1 ;;
"get nodes") printf '%s\n' "$4-control-plane" "$4-worker" ;;
esac`,
		"podman": `if [ "$1 $2" = "inspect --format" ]; then
	shift 3
	for n in "$@"; do echo running; done
	exit 0
fi
` + kindHostPodman(filepath.Join(h.root, "scripts")),
	}
	for c, body := range stubs {
		script := fmt.Sprintf("#!/bin/sh\nprintf '%%s %%s\\n' %s \"$*\" >> %q\n%s\nexit 0\n", c, h.log, body)
		if err := os.WriteFile(filepath.Join(bin, c), []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	return h
}

// $ROOKET_VM names only the mode of a cluster that does not exist yet, and a
// live kind cluster exists though it has no state directory and no iSCSI
// target: block setup and cluster create of one with $ROOKET_VM=1 exported
// stay on the host. The one thing $ROOKET_VM adds is the installed engine's
// read-only listing of kind clusters that decides it, ahead of everything
// else; what follows is what the command runs and prints without it.
func TestStepwiseKindModeOfALiveClusterWithoutState(t *testing.T) {
	for _, step := range []struct {
		c    *cobra.Command
		args []string
	}{
		{blockSetupCmd, []string{"--name", "c1", "--workers", "1"}},
		{createCmd, []string{"--name", "c1", "--workers", "1", "--disk-count", "0"}},
	} {
		t.Run(step.c.CommandPath(), func(t *testing.T) {
			runs := map[string]struct {
				log []string
				out string
			}{}
			for _, env := range []string{"", "1"} {
				t.Run("ROOKET_VM="+env, func(t *testing.T) {
					h := liveKindHost(t)
					f := newFakeHypervisor()
					useFakeHypervisor(t, f)
					t.Setenv("ROOKET_VM", env)
					normal := stepNormalizer(h)
					args := step.args
					if step.c == createCmd {
						args = append(slices.Clone(args), "--registry-port", strconv.Itoa(h.port))
					}

					out, err := runStep(t, step.c, args...)
					if err != nil {
						t.Fatalf("%s: %v\n%s", step.c.CommandPath(), err, out)
					}
					requireCalls(t, f)
					if isVM("c1") {
						t.Error("a live kind cluster was recorded as a VM cluster")
					}
					var log []string
					for _, l := range h.calls(t) {
						log = append(log, normal(l))
					}
					runs[env] = struct {
						log []string
						out string
					}{log, normal(out)}
				})
			}
			without, with := runs[""], runs["1"]
			if len(without.log) == 0 || len(with.log) == 0 {
				t.Fatal("a run did not finish")
			}
			if with.log[0] != "kind get clusters" {
				t.Errorf("with ROOKET_VM=1 the host ran %q first, want the listing of kind clusters", with.log[0])
			}
			rest, want := slices.Sorted(slices.Values(with.log[1:])), slices.Sorted(slices.Values(without.log))
			if !slices.Equal(rest, want) {
				t.Errorf("with ROOKET_VM=1 the host then ran\n%s\nwant what it ran without:\n%s",
					strings.Join(rest, "\n"), strings.Join(want, "\n"))
			}
			if with.out != without.out {
				t.Errorf("with ROOKET_VM=1 %s printed\n%s\nwant what it printed without:\n%s", step.c.CommandPath(), with.out, without.out)
			}
		})
	}
}

// A VM cluster's disks are its VM's, kept or removed with it: block teardown
// refuses one, saying so, before it asks libvirt or the host anything.
func TestBlockTeardownVMRefused(t *testing.T) {
	h, f := vmStepHost(t, upGuest(t))
	files := recordedVMCluster(t, f, vm.Running, h.port)

	_, err := runStep(t, blockTeardownCmd, "--name", "c1", "--delete-disks")
	want := `cluster "c1" runs in a VM, whose disks are kept or removed as a whole: use 'rooket down --delete-disks'`
	if err == nil || err.Error() != want {
		t.Fatalf("block teardown of a VM cluster = %v, want %q", err, want)
	}
	requireCalls(t, f)
	if log := h.calls(t); len(log) != 0 {
		t.Errorf("block teardown of a VM cluster ran on the host:\n%s", strings.Join(log, "\n"))
	}
	requireKept(t, files)
}

// cluster delete of a VM cluster is what down does to it: its VM is stopped
// and its disks kept, and what is left of the cluster is deleted in the VM
// when it is next brought up there. So --zap=false cannot be honoured, and the
// command says what it did rather than that the cluster is gone. A cluster
// that never had a VM is not asked of libvirt.
func TestClusterDeleteVM(t *testing.T) {
	stopped := `the VM of cluster "c1" is stopped and the cluster recorded as down: ` +
		`what is left of it is deleted in the VM when the cluster is next brought up there, ` +
		`or with the VM's disks by 'rooket down --delete-disks --name c1'`
	for _, tc := range []struct {
		name    string
		noVM    bool // the cluster's domain was never recorded
		args    []string
		want    string // the refusal, or "" for none
		calls   []string
		lastOut string
	}{
		{
			name:    "a running VM",
			calls:   []string{"state c1", "marked c1", "shutdown c1", "state c1"},
			lastOut: stopped,
		},
		{
			name: "--zap=false",
			args: []string{"--zap=false"},
			want: `--zap=false cannot be honoured for cluster "c1", which runs in a VM: ` +
				`its OSD disks are zapped in the VM when the cluster is next brought up there`,
		},
		{
			name:    "a cluster that never had a VM",
			noVM:    true,
			lastOut: `cluster "c1" has never had a VM; there is nothing of it to delete`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, f := vmStepHost(t, upGuest(t))
			var files testVMFiles
			if tc.noVM {
				if err := writeMode("c1", modeVM); err != nil {
					t.Fatal(err)
				}
			} else {
				files = recordedVMCluster(t, f, vm.Running, h.port)
			}
			kc, err := kubeconfigPath("c1")
			if err != nil {
				t.Fatal(err)
			}
			if !tc.noVM {
				if err := os.WriteFile(kc, []byte(hostKindKubeconfig), 0o600); err != nil {
					t.Fatal(err)
				}
			}

			out, err := runStep(t, deleteCmd, append([]string{"--name", "c1"}, tc.args...)...)
			if tc.want != "" {
				if err == nil || err.Error() != tc.want {
					t.Fatalf("cluster delete %v = %v, want %q", tc.args, err, tc.want)
				}
				requireCalls(t, f)
				if r := readVMRecordOK(t, "c1"); r.Down {
					t.Error("a refused cluster delete recorded the cluster as down")
				}
				requireFileKept(t, kc)
				return
			}
			if err != nil {
				t.Fatalf("cluster delete: %v\n%s", err, out)
			}
			requireCalls(t, f, tc.calls...)
			lines := strings.Split(strings.TrimRight(out, "\n"), "\n")
			if last := lines[len(lines)-1]; last != tc.lastOut {
				t.Errorf("cluster delete ended with\n%s\nwant\n%s", last, tc.lastOut)
			}
			if log := h.calls(t); len(log) != 0 {
				t.Errorf("cluster delete of a VM cluster ran on the host:\n%s", strings.Join(log, "\n"))
			}
			if !tc.noVM {
				requireDown(t, kc)
				requireKept(t, files)
			}
		})
	}
}
