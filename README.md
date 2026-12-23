# rooket

rooket stands up a complete [Rook](https://rook.io) development environment on
[kind](https://kind.sigs.k8s.io): a multi-node cluster with a local OCI
registry, iSCSI-backed block devices for real (loop-free) OSDs, and the
rook-ceph + rook-ceph-cluster helm charts built and deployed from a rook
source checkout.

## Prerequisites

- A container engine: **podman** (rootful, with the system socket running) or
  **docker**. By default rooket probes podman and falls back to docker if
  podman is rootless or unusable; select explicitly with `--engine` or
  `$ROOKET_ENGINE`.
- `kind`, `kubectl`, `helm` on `PATH`.
- iSCSI tooling for the OSD disks: `targetcli`, `iscsiadm` (package
  `open-iscsi`/`iscsi-initiator-utils`), and `lvm2`. Only configuring and
  removing targets needs root: the first `rooket block setup` and a
  `rooket down --delete-disks`. See "Passwordless iSCSI setup" below for how
  that privilege is obtained. Day-to-day `up`/`down` cycles reuse the existing
  targets and never prompt.
- Unless you deploy a released Rook (see below), a Go toolchain and a
  [rook](https://github.com/rook/rook) source checkout.

### Passwordless iSCSI setup

Creating and removing iSCSI targets needs root. By default rooket asks for it
once per privileged run via `pkexec`. To remove the prompt, install a sudoers
rule scoped to the commands rooket runs:

```console
$ rooket sudoers print      # inspect the rule first
$ rooket sudoers install    # authenticate once
$ rooket sudoers status     # "up to date"; exits non-zero if absent or stale
$ rooket sudoers uninstall
```

The grant is **root-equivalent**: `targetcli` can expose any file as a fileio
backstore and the disk images are user-writable, so anyone holding it can
obtain root. It is a convenience for a single-user development workstation, not
a privilege boundary. rooket works without it.

Independently, `sudo systemctl enable target.service` makes LIO restore its
configuration at boot, so targets survive a reboot and setup needs root far
less often. The trade-off is that targets belonging to deleted clusters also
survive until `rooket down --all --delete-disks` clears them.

## Installation

Each [release](https://github.com/jhoblitt/rooket/releases) publishes a
linux/amd64 and a linux/arm64 archive with `rooket` at its root, a
`checksums.txt` over them, and a cosign keyless signature of that file:

```console
$ v=0.1.0 arch=amd64
$ curl -fsSLO "https://github.com/jhoblitt/rooket/releases/download/v$v/rooket_${v}_linux_$arch.tar.gz"
$ curl -fsSLO "https://github.com/jhoblitt/rooket/releases/download/v$v/checksums.txt"
$ sha256sum --ignore-missing -c checksums.txt
$ tar -xzf "rooket_${v}_linux_$arch.tar.gz" rooket && install -m 0755 rooket ~/bin/rooket
```

Or install from source with the Go toolchain — no clone needed:

```console
$ go install github.com/jhoblitt/rooket@latest
```

This drops a `rooket` binary in `$(go env GOBIN)`, or `$(go env GOPATH)/bin`
(usually `~/go/bin`) when `GOBIN` is unset; make sure that directory is on your
`PATH`. `@latest` resolves to the newest release; `@main` builds the newest
commit, which may not be released yet.

To hack on rooket itself, build from a checkout instead:

```console
$ git clone https://github.com/jhoblitt/rooket && cd rooket
$ go build -o ~/bin/rooket .
```

## Quick start

```console
$ cd ~/github/rook            # any directory inside a rook clone
$ rooket up                   # block setup → kind cluster → build → deploy
$ rooket k get pods -n rook-ceph
$ rooket k -n rook-ceph exec deploy/rook-ceph-tools -- ceph -s
$ rooket down                 # cluster gone, disks kept for the next up (no root)
$ rooket down --delete-disks  # full teardown: targets, images, state (needs root)
```

To free the whole machine in one shot, `rooket down --all` tears down every
**rooket** cluster — all state dirs (orphans included) plus the live kind
clusters rooket owns — after showing the plan and prompting (`--force` skips,
`--dry-run` stops at the plan). A live cluster counts as rooket's only if it
has a state dir or a rooket registry container, so a foreign `kind create
cluster` is left alone unless you pass `--include-unmanaged`. Add
`--delete-disks` to also remove every cluster's iSCSI targets, disk images, and
state dir; all target teardowns are batched into one privileged run, so the
sweep costs at most a single prompt (or none, with rooket's sudoers rule
installed).

### Shared OCI image cache

The CSI node plugins are DaemonSets, so every worker independently pulls the
same images. On an 11-node cluster that meant ~7.6 GB downloaded to deliver
~0.9 GB of distinct images — `quay.io/cephcsi/cephcsi` alone was fetched ten
times at 725 MB a copy, 2–3 minutes per node.

`rooket up` therefore starts **one** [zot](https://zotregistry.dev) container,
`rooket-cache`, on the kind network and points every node's containerd at it.
kind gives all clusters the same network, so a single cache serves every rooket
cluster on the host: an image is downloaded once per workstation, and the next
`up` — in this clone or any other — reuses it.

The cache is an optimisation, never a dependency. Its mirrors set no containerd
`server`, so if the cache is down or an image comes from a registry it does not
proxy, containerd pulls straight from upstream and the cluster comes up as it
always did — just slower.

Proxied registries are `quay.io`, `registry.k8s.io`, `docker.io`, `ghcr.io`,
and `gcr.io`. zot resolves an upstream from the repository prefix rather than
from containerd's `ns` parameter, so upstreams are enumerated rather than
matched by wildcard; one that is missing simply is not cached.

No teardown touches the cache unless asked, since surviving `down` is the whole
point:

```console
$ rooket down                  # cache preserved
$ rooket down --all            # cache preserved
$ rooket down --delete-cache   # cache container and its volume removed
```

`--delete-cache` is separate from `--delete-disks` because they reclaim
different things: `--delete-disks` removes one cluster's iSCSI targets and disk
images, while `--delete-cache` discards images shared by every cluster on the
host.

`rooket up` finds the rook source via `--dir`, `$ROOK_DIR`, or by walking up
from the current directory to the enclosing rook clone.

## Released Rook

To use rooket as a test harness for something that consumes Rook rather than
develops it, deploy a published release. No rook checkout is needed and
nothing is built:

```console
$ export ROOKET_NAME=rgw-test
$ rooket up --rook-version v1.20.7 --workers 1
```

The charts are pulled from `https://charts.rook.io/release` once per version
into `~/.cache/rooket/charts/` and reused by every cluster after that; the
images are the ones the release pins. The version is an exact tag, never a
range, and is recorded with the cluster, so a later `rooket deploy` or
`rooket values show` needs no `--rook-version` or `--config-dir` flag.
Passing a different `--rook-version` to `up` or `deploy` upgrades the
cluster to it.

Outside a rook clone the cluster name still comes from `--name` (on the
commands that take it) or `$ROOKET_NAME` — `values` has no `--name` flag, so
`$ROOKET_NAME` is its only way to reach such a cluster. Sticky configuration
lives in any directory laid out like `.rooket/` (`values/<chart>.yaml`,
`templates/`, `config.yaml`), named with `--config-dir` or
`$ROOKET_CONFIG_DIR` and recorded with the cluster; it must already exist,
since rooket refuses a missing one and never creates a named directory.
rooket never writes a `.gitignore` into it, so it can live in your own
repository.

A released cluster made outside a clone with no `--config-dir` records no
owner, so `rooket prune` always keeps it; remove it with `rooket down
--delete-disks`.

## VM mode

A kind cluster's nodes are containers on the host's kernel: its OSD disks are
iSCSI LUNs the host serves and logs in to, and its rbd volumes are mapped by
the host, so whatever a test does to them it does to the workstation's
kernel. `rooket up --vm` runs the cluster inside a VM of its own instead, one
rootless libvirt VM per cluster in your `qemu:///session`, so that nothing a
test does reaches the host's kernel or block devices. Block setup and the kind
cluster are in the VM. The build, `deploy`, `wait`, `k` and `helm` run on the
host as before, through ports the VM forwards on the host's loopback.

```console
$ export ROOKET_NAME=vm-test
$ rooket up --vm --rook-version v1.20.7 --workers 1 --wait
$ rooket k -n rook-ceph exec deploy/rook-ceph-tools -- ceph -s
$ rooket down                  # VM shut down, its disks kept for the next up
$ rooket down --delete-disks   # VM, its disks and the state dir removed (no root)
```

A VM cluster needs no root and none of the host's iSCSI tooling. The host's
container engine is still used, to run the shared image cache and to build
rook, and must be one rooket accepts for a kind cluster, rootful podman or a
docker you can use: rooket checks it before any command that acts on a
cluster, VM clusters included. VM mode needs in addition:

- an amd64 Linux host with KVM, and `/dev/kvm` readable and writable by you;
- `virsh` with a working `qemu:///session`, `qemu-img` and `passt`;
- a statically linked rooket, because the same binary runs inside the VM: a
  released binary, or one built (or `go install`ed) with `CGO_ENABLED=0`.
  rooket refuses one that is not.

The first `up --vm` on a host downloads the Fedora Cloud image (about 600 MB)
and `kind`, `kubectl` and `helm`, checks each against the checksum rooket
pins, and builds from them a prepared image that every later VM cluster
starts from. They are kept in `~/.cache/rooket/vm/`, or in
`$XDG_CACHE_HOME/rooket/vm/` when `$XDG_CACHE_HOME` is set. Each VM cluster
keeps the image it was created from: a rooket whose guard or image recipe has
changed builds a new prepared image, which only clusters created after it
use. A cluster gets it by being removed with `rooket down --delete-disks` and
brought up again. Clearing that directory while VMs are shut off costs only
time: the next `up` of each cluster makes its VM a new system disk from a new
image, and the cluster is on the other disk.

| Flag | |
|---|---|
| `--vm` | run the cluster in a VM |
| `--vm-memory` | the VM's memory in GiB, 16 by default |
| `--vm-cpus` | the VM's vCPUs, 8 by default |
| `--vm-disk` | the size in GiB of the VM's data disk, which holds the container images and every OSD disk, 100 by default |
| `--vm-ignore-memory` | start the VM even when the host has less memory available than it is sized for |

`up`, `block setup` and `cluster create`, the commands that can begin a
cluster, take these flags. A VM's size is fixed once it has a disk: a size
flag that then disagrees with it is refused, and a new VM smaller than 4 GiB or
2 vCPUs, the least a one-worker cluster without Ceph has been seen to come up
in, draws a warning, as does a data disk too small for the images and the OSD
disks when full. Ceph as the default charts size it asks for about 12 GiB with
one worker: in a smaller VM some of its pods, the CephFS MDS first, may stay
`Pending`, which `--wait` does not look for, and `up` warns of that too. Every `--vm-*` flag is refused for a
kind cluster. A cluster in a VM may not be named `bake-` followed by digits,
the name rooket gives the throwaway VM it builds the prepared image in.
Before it starts a VM that is not running, rooket compares the VM's size with
the memory the host has available, less what the other running rooket VMs
are sized for and do not yet hold, and refuses, with the numbers, when that
is too little; when the host's available memory cannot be read, it warns and
starts the VM.

`ROOKET_VM=1` makes VM mode the default for a cluster name that has nothing
yet: no state directory, no kind cluster and no iSCSI targets. A cluster
keeps the mode it was created with, and later commands follow it without
`--vm`. `--vm` for a kind cluster is refused, as is `--vm=false` for a VM
cluster: `rooket down --delete-disks` and a new `up` is the only way from one
to the other.

`rooket down` shuts the VM down and keeps its disks, and so does `rooket
cluster delete`. Whichever of `up`, `block setup` and `cluster create` next
runs for the cluster starts the VM and first deletes what is left of the old
cluster inside it, zapping its OSD disks, as it does what a run cut short
while creating the cluster left; `up` then creates the cluster again. After
`cluster delete`, run `block setup` before `cluster create`, as for a new
cluster. A VM that has never answered since it was created holds nothing,
and the next of those commands creates it again unless it is running and
answers within a short wait. `rooket down --delete-disks` forces the VM off,
without waiting for its guest, and removes it, its disks and the cluster's
state directory. `rooket list` shows a cluster as `vm` while its VM runs, and
as `vm(paused)` while libvirt holds it paused, which keeps its memory in use.

A VM that stops any other way, as when the host reboots or loses power, keeps
its cluster: the next `up` starts the VM and resumes the cluster in it. One
that something other than rooket shuts down can take minutes to go off while
Ceph runs in it. `rooket k`, `helm`, `deploy` and `wait` say so when the VM is
off, except after a `rooket down`, which left no cluster to reach.
Logging out stops the VM the same way unless lingering is on for your user
(`loginctl enable-linger`), since it runs in your systemd user session.
libvirt can save a running VM's memory when the host shuts down, and may
resume the VM from it at the next boot. A VM it has not resumed reads as shut
off, and the next `up` resumes it. `down --delete-disks` discards the saved
memory with the VM.

A guest whose kernel has crashed still counts as running to libvirt. `rooket
k`, `helm` and `deploy` then say that the API server does not answer, as they
do of a guest that restarted by itself, which starts none of the cluster; `up`
resumes it. A
command at work in one fails within about a minute of the guest's last answer,
with the end of the guest's console and how to restart the VM. A guest that
can restart itself does so 10 s after the crash; if `up` still finds no
answer, force the VM off. Forcing it off
with `virsh -c qemu:///session destroy rooket-<name>` keeps its cluster for
the next `up` to resume; `rooket down` does not.

`rooket down --all` shuts every VM cluster's VM down. With `--delete-disks`,
and without `--skip-block`, it forces each one off and removes it with its
disks instead, and removes the VMs rooket made for clusters that no longer
have a state directory; otherwise it leaves those VMs as they are, running or
not. `rooket prune` judges a VM cluster as it judges a kind cluster, counting
it live while its VM exists and is anything but shut off, and while its VM is
shut off but the cluster was never taken down, as it can be after a host reboot: a kind
cluster whose nodes have exited is live too. A VM cluster whose VM is gone is
not live. It removes an abandoned one's VM
with its disks; it also removes the VMs rooket made for clusters that no
longer have a state directory, and the images in the VM image cache that no
cluster uses and this rooket would not start a new VM from. Neither touches
a VM rooket did not create.

Inside the VM a firewall, the guard, keeps the cluster from reaching the
host's loopback services and private-address networks. New connections from
the guest, its kind nodes and their pods to private, carrier-grade NAT and
link-local IPv4 addresses, to unique-local and link-local IPv6 addresses, and
to anything at the guest's IPv4 gateway, which is how the guest sees the
host's loopback, are dropped, except DNS and the shared image cache. The
guest's IPv6 gateway is the host's loopback too. It is normally a link-local
address, which those ranges cover; one with a global address is closed within
a few seconds of the guest learning it, shortly after it boots. The shared
image cache accepts pushes from whatever reaches it, a VM cluster included, so
an image put there by one cluster can be pulled by another. Every address
the guard does not name is reachable, public IPv4 and global IPv6 among them:
a host, or a network it is on, that uses such addresses is not shielded from
the guest. A registry or mirror at a private address on your own network is
out of reach. Each time `up`, `block setup` or `cluster create` brings a VM
into use, rooket checks that the guard is loaded before it runs anything of
the cluster there. The guard stops accidents: root in the guest can remove
it.

For a VM cluster rooket refuses:

- host networking, since the host cannot reach a VM cluster's nodes: values,
  from any layer or profile, that set the operator chart's
  `enforceHostNetwork` true, or the cluster chart's
  `cephClusterSpec.network.provider: host`, as the `host-network` profile
  does, or its `hostNetwork: true` with no provider. `up` refuses them before
  it creates anything (with `--skip-deploy`, the `deploy` that follows does),
  `deploy` and `deploy cluster` refuse them, and `deploy operator` refuses
  `enforceHostNetwork`;
- `rooket ceph-config`, for the same reason;
- `rooket block teardown`, since a VM's disks go with it by `rooket down
  --delete-disks`, and `--data-dir` on `block setup`, since a VM keeps its
  disk images inside it;
- `--cache-addr`, `--api-port` and `--registry-listen` on `cluster create`,
  which rooket itself gives the cluster create it runs in the VM;
- `--skip-block` on `up` and `down`, `--skip-cluster` on `down`, and
  `--zap=false` on `cluster delete`: the VM's disks and its cluster are set up
  and taken down together, inside it.

VM mode runs only on amd64 hosts. It has been run on one workstation, with
podman, a guest with SELinux enforcing and a host without; no hosted CI lane
runs its end-to-end specs yet. Never run for real: `down --all` and `prune`
with VM clusters, a docker engine, attaching a running cache to the kind
network, a host without libvirt, a
VM that libvirt pauses by itself (one suspended by hand in the middle of a
command has been), a host with SELinux enforcing, and a host whose gateway is
a public address. A rooket from before VM mode does not know a VM
cluster's record and would take its name for a kind cluster's: do not run one
against a VM cluster.

### A full data disk

`up` and `cluster create` say when the VM's data disk is full, which stops a
cluster from working or from resuming. The cluster is not lost. rooket sets
1 GiB aside on the disk to give up then. Delete it, with the `sshPort` that
`~/.local/share/rooket/<name>/vm.json` holds, restart the VM, and the cluster
resumes. `sync` matters: what is deleted just before a VM is forced off can
come back.

```sh
ssh -i ~/.local/share/rooket/<name>/vm/id_ed25519 -p <sshPort> root@127.0.0.1 \
  'rm -f /var/lib/containers/rooket-reserve; sync'
virsh -c qemu:///session destroy rooket-<name>
rooket up
```

Then free more: delete what fills the volumes with `rooket k`, or, logged in to
the VM as above, remove the images no pod uses with
`podman exec <name>-worker crictl rmi --prune`, on each node. An `up` that
finds room again sets the 1 GiB aside anew. The disk keeps its size for as long
as the cluster has it; `--vm-disk` sets that of a new one.

### Trying VM mode

This walkthrough tests VM mode by hand, on a workstation that may have other
rooket clusters, in about fifteen minutes; the first `up --vm` on a host adds
its downloads. It needs no root and no rook checkout, and touches only the
cluster it names. Do not use `down --all`, `prune`, `--delete-cache` or the
end-to-end suite for this: they reach other clusters on the host.

Build the rooket to test, statically, from its checkout, and pick a name that
`rooket list` does not show. Every command below needs these two variables,
in each new shell:

```console
$ export ROOKET=$HOME/bin/rooket-vm ROOKET_NAME=vm-try
$ mkdir -p "$HOME/bin"
$ CGO_ENABLED=0 go build -o "$ROOKET" .
$ "$ROOKET" list
```

Check the host. `/dev/kvm` must be writable, `virsh` must answer without a
password, and the VM takes 16 GiB of the memory `free` shows as available
unless `--vm-memory` says otherwise:

```console
$ test -w /dev/kvm && echo kvm ok
$ virsh -c qemu:///session list --all
$ command -v qemu-img passt kind kubectl helm curl python3
$ free -g
```

Bring the cluster up, then deploy a pod that mounts an rbd volume:

```console
$ "$ROOKET" up --vm --rook-version v1.20.7 --workers 1 --wait
$ "$ROOKET" deploy --with-only rbd
$ "$ROOKET" k wait --for=condition=Ready pod/rooket-rbd-smoke --timeout=5m
```

`up` ends with the cluster `ready for clients`. While it waits it prints `not
ready` lines, which are normal until its 20-minute timeout. A `targetcli …
failed, continuing` warning and, on a later `up`, an `iscsiadm` message
saying `session exists` are normal too. Then check each of these; a result
other than the one given is a finding.

1. **The cluster is a VM's.** `list` shows it as `vm`, and the nodes'
   `KERNEL-VERSION` is the guest's, Fedora's, not the host's. Should the two
   be the same version, `list` alone decides:

   ```console
   $ "$ROOKET" list
   $ "$ROOKET" k get nodes -o wide; uname -r
   ```

2. **The rbd volume is mapped in the guest's kernel only.** The first two
   commands print the same ID; the third, on the host, must not print it. IDs
   it does print, or its finding no such file, are not this cluster's doing:

   ```console
   $ "$ROOKET" k -n rook-ceph exec deploy/rook-ceph-tools -- ceph fsid
   $ "$ROOKET" k exec rooket-rbd-smoke -- sh -c 'cat /sys/bus/rbd/devices/*/cluster_fsid'
   $ cat /sys/bus/rbd/devices/*/cluster_fsid
   ```

3. **So are its iSCSI disks.** The first command prints one target,
   `…rooket:vm-try-worker0-disk0`; the second, on the host, prints nothing:

   ```console
   $ "$ROOKET" k exec rooket-rbd-smoke -- sh -c 'cat /sys/class/iscsi_session/*/targetname'
   $ grep -hs "rooket:$ROOKET_NAME-" /sys/class/iscsi_session/*/targetname
   ```

4. **The guard closes the host's loopback.** The guest's gateway has the
   address of the host's own, and leads to the host's loopback. With a
   listener there, `curl` on the host prints `200`, and in the pod the first
   `wget` times out. The second must succeed: it shows that the pod has a
   network and only the host is closed to it. Run the block in one shell:

   ```console
   $ gw=$(ip -4 route show default | awk '{print $3; exit}')
   $ dir=$(mktemp -d)
   $ python3 -m http.server --bind 127.0.0.1 --directory "$dir" 18099 & srv=$!
   $ sleep 1
   $ curl -s -o /dev/null -w '%{http_code}\n' http://127.0.0.1:18099/
   $ "$ROOKET" k exec rooket-rbd-smoke -- wget -T 5 -q -O- "http://$gw:18099/"
   $ "$ROOKET" k exec rooket-rbd-smoke -- wget -T 10 -q -O /dev/null http://quay.io/
   $ kill "$srv"; rmdir "$dir"
   ```

5. **What a VM cluster cannot do is refused.** The first three exit non-zero,
   saying why, and `list` still shows the cluster as `vm`:

   ```console
   $ "$ROOKET" up --vm=false
   $ "$ROOKET" up --vm --vm-memory 8
   $ "$ROOKET" ceph-config --out ./ceph-config
   $ "$ROOKET" list
   ```

6. **`down` keeps the VM's disks and `up` starts a new cluster on them.**
   `down` takes at most 90 seconds with the volume mounted, and leaves the VM
   `shut off`. It gives the guest 30 seconds to shut down and then says it is
   forcing it off, which is normal with a volume mounted. An `up` run since
   the pod was deployed, without `--with-only rbd`, removed the pod: deploy it
   again first, or no volume is mounted. The next `up` needs
   no flags but `--wait`, and says it is deleting what is left of the old
   cluster. That cluster's data is gone: `ceph fsid` prints another ID than
   in step 2, and the last command does not find the pod:

   ```console
   $ "$ROOKET" down
   $ virsh -c qemu:///session domstate "rooket-$ROOKET_NAME"
   $ "$ROOKET" up --wait
   $ "$ROOKET" k -n rook-ceph exec deploy/rook-ceph-tools -- ceph fsid
   $ "$ROOKET" k get pod rooket-rbd-smoke
   ```

7. **`down --delete-disks` leaves nothing of the cluster.** Afterwards
   neither command finds it. The guest image in `~/.cache/rooket/vm/` and the
   shared image cache stay, for the next cluster:

   ```console
   $ "$ROOKET" down --delete-disks
   $ virsh -c qemu:///session list --all --name | grep -x "rooket-$ROOKET_NAME"
   $ "$ROOKET" list | grep -w "$ROOKET_NAME"
   ```

Always finish with step 7, also after a failure, once you have what you need
from it, and then `rm "$ROOKET"`. When `up` fails before the cluster answers,
or prints nothing for minutes, the guest's boot is logged in `~/.local/share/rooket/<name>/vm/console.log`,
which goes with the cluster. A report needs `"$ROOKET" version`, the command,
its whole output, and the host's distribution and container engine.

## Using rooket as a test harness

A consumer's test suite usually runs its client — librados, an S3 SDK — on
the host, against a cluster it pins and waits for. A configuration directory
holds the pins, and is recorded with the cluster, so later commands keep them:

```yaml
# harness/config.yaml
profiles: [host-network]
```

```yaml
# harness/values/rook-ceph-cluster.yaml
cephImage:
  tag: v19.2.5
```

```console
$ export ROOKET_NAME=rgw-test
$ rooket up --rook-version v1.20.7 --workers 1 --config-dir ./harness --wait
$ rooket ceph-config --out ./ceph     # the client reads ./ceph/ceph.conf
$ rooket k -n rook-ceph exec deploy/rook-ceph-tools -- \
    radosgw-admin user create --uid=test --display-name=test \
    --rgw-realm=ceph-objectstore --rgw-zonegroup=ceph-objectstore \
    --rgw-zone=ceph-objectstore
```

The `host-network` profile sets `cephClusterSpec.network.provider: host`, so
the mons, OSDs, and RGW listen on the kind nodes' IPs rather than on the pod
network; the object store's RGW follows the cluster unless its own
`gateway.hostNetwork` says otherwise. Keep the profile in the configuration
directory's `config.yaml`, as above, from the first `up`:
`--with host-network` selects it for one run only, and a later `up` or
`deploy` without it would move the running cluster off host networking, which
Rook does not support. A cluster brought up without the profile has to be
recreated (`rooket down`, then `up`, naming the same cluster) to gain it.

Pin the Ceph version with `cephImage.tag` in the configuration directory's
`values/rook-ceph-cluster.yaml`. A release newer than the deployed Rook
supports also needs `cephImage.allowUnsupported: true`; one below Rook's
minimum is refused either way. Set both under `cephImage`, not
`cephClusterSpec.cephVersion`: the chart renders the CephCluster's
`cephVersion` from `cephImage`, and its values file says not to set both. The
toolbox runs the same image, so its `ceph` and `radosgw-admin` match the
daemons.

With one worker, the generated base fits the chart's pools to it, including
those of its `ceph-objectstore` object store (see "Chart values and
profiles"), so the store deploys with no values of your own. Rook names the
store's realm, zonegroup, and zone after the store, and the example names all
three; without them, `radosgw-admin` works in a `default` zone the RGW never
reads.

Rook's operator creates the store's realm, zonegroup, zone, and period by
running `radosgw-admin` in its own container, so they are encoded by the
operator image's Ceph, not by `cephImage`'s. (With Multus networking, which
rooket's clusters do not use, Rook runs it in the mgr pod's command-proxy
container instead, on the cluster's Ceph image.) Rook v1.20.7's operator
image, like v1.19.9's, is built on Ceph v20.2.4, which encodes the zone
(`zone_info.<id>` in `.rgw.root`) as `RGWZoneParams` struct version 18; every
Squid release writes 15. A client that decodes the zone itself meets version
18 even on a cluster pinned to Squid, and must skip the trailing fields it
does not know, as Ceph's own decoders do.

The cluster adds users and a bucket of its own to the zone, which a client
listing them will find:

- `dashboard-admin`, a system user Rook's operator creates for the Ceph
  dashboard while `cephClusterSpec.dashboard.enabled` is true, the chart's
  default, unless the store's `gateway.dashboardEnabled` is false.
- With the `rgw` profile, `rooket-rgw-user` from its CephObjectStoreUser, and
  from its ObjectBucketClaim the user
  `obc-rook-ceph-rooket-rgw-bucket-<claim UID>` and a bucket `rooket-<UUID>`.
  Rook's operator creates `rgw-admin-ops-user` to provision both.

From the host, reach the RGW at its node's IP on the gateway port, 80 by the
chart's default. The Service name in the CephObjectStore's status is where the
RGW serves inside the cluster, and what `rooket wait` probes, but it does not
resolve from the host. The first command below lists the RGW's pods, and
since a host-networked pod's IP is its node's, their `IP` column holds the
address. The second exits 0 if the host can reach the RGW there; it assumes
the chart's default port 80, so add `:<port>` for another. rooket itself
never checks whether the host can.

```console
$ rooket k -n rook-ceph get pods -l app=rook-ceph-rgw -o wide
$ curl -sS --max-time 10 -o /dev/null http://<IP>/
```

`rooket ceph-config --out <dir>` writes a `ceph.conf` and the admin keyring
it names into `<dir>`, so `<dir>/ceph.conf` is the only path a librados client
needs. Run it again whenever the cluster is recreated: a new cluster has a
new admin key and possibly new mon addresses. It refuses a cluster that is not
host-networked, and warns when the admin key is not AES: an AES256KRB5 key,
for one, cannot be parsed by librados older than 19.2.6 / 20.2.4. See
`rooket ceph-config --help` for the rest.

`rooket wait` blocks until the cluster is ready for clients, and exits
non-zero with diagnostics once `--timeout` passes. Ready means the
CephCluster's phase is `Ready`; there are OSDs, all up and in; there are PGs,
all active and clean with their IO flowing; and every CephObjectStore in the
`rook-ceph` namespace is `Ready`, with an RGW that answers HTTP from inside
the cluster. HEALTH_OK is not required, since a single-worker cluster settles
at HEALTH_WARN. `rooket up --wait` runs the same wait after deploying, with
`--wait-timeout` in place of `--timeout`. See `rooket wait --help` for the
exact rules.

### Testing a custom Ceph image

To test a modified Ceph — a patched `radosgw`, a debug build, extra tools —
build an image on a Ceph release image and point `cephImage` at it. The nodes
pull it from the cluster's own registry, which exists only once the cluster
does, so bring the cluster up without deploying, load the image, then deploy:

```dockerfile
# ceph-custom/Containerfile
FROM quay.io/ceph/ceph:v20.2.4
# built from the v20.2.4 source, on CentOS Stream 9 like the image
COPY radosgw /usr/bin/radosgw
```

```yaml
# harness/values/rook-ceph-cluster.yaml
cephImage:
  repository: localhost:5099/ceph-custom
  tag: dev1
```

```console
$ export ROOKET_NAME=ceph-dev
$ rooket up --rook-version v1.20.7 --workers 1 --config-dir ./harness \
    --registry-port 5099 --skip-deploy
$ podman build -t localhost/ceph-custom:dev1 ./ceph-custom
$ rooket load localhost/ceph-custom:dev1   # pushes localhost:5099/ceph-custom:dev1
$ rooket deploy
$ rooket wait
```

`--registry-port` asks for the registry's host port, which the values file has
to name; without it, rooket picks one from 5001 up. If the port asked for is
taken, `up` picks another and says so, and the reference `rooket load` prints
is the one to use: the nodes reach the registry as `localhost:<port>`, so it
goes into `cephImage` as it is. A cluster keeps the port it was created with,
which is why the example creates a new one, `ceph-dev`. It also records the
Rook version and the configuration directory, so `deploy` needs none of them
again. `load` tags and pushes with the container engine rooket runs on (see
"Prerequisites"), so build the image with that one.

The Ceph daemons and the toolbox all run the image, so the toolbox's `ceph`
and `radosgw-admin` are the custom ones. The object store's realm, zonegroup,
and zone are still written by the operator image's Ceph, as described above.

Rook takes the Ceph version from the image's `ceph --version`, not from its
tag, and deploys no daemons from an image whose output does not read
`ceph version <major>.<minor>.<patch>`. The version rules above apply to what
it reads.

To try another build, load it under a new tag, set that tag in the values
file, and run `rooket deploy` again:

```console
$ podman build -t localhost/ceph-custom:dev2 ./ceph-custom
$ rooket load localhost/ceph-custom:dev2
$ $EDITOR harness/values/rook-ceph-cluster.yaml   # tag: dev2
$ rooket deploy
$ rooket k -n rook-ceph get pods \
    -o 'custom-columns=NAME:.metadata.name,IMAGE:.spec.containers[0].image'
```

Rook then restarts the daemons on the new image, even with the Ceph version
unchanged, but `rooket wait` does not wait for that: it checks that the
cluster is ready, not which image it runs, so it can return before any daemon
has moved. Repeat the last command until every Ceph pod shows the new tag and
none shows the old one, then run `rooket wait` again.

Loading a new build over the tag the cluster already runs does not work: the
values do not change, so nothing restarts, and a pod that restarts anyway
keeps its node's copy of the old build, since the Ceph pods pull
`IfNotPresent` by default. Only a pod that lands on a node without the tag
gets the new build, so a cluster with several workers can end up running
both.

## Dual-stack clusters

`--ip-family`, on `rooket up` and `rooket cluster create`, sets the IP
families of the cluster's nodes, pods, and Services:

| `--ip-family` | Families | Primary |
|---|---|---|
| `ipv4` (default) | IPv4 | IPv4 |
| `dual` | IPv4 and IPv6 | IPv4 |
| `dual-ipv6` | IPv4 and IPv6 | IPv6 |

The primary family is the one a pod's `status.podIP` and a single-stack
Service's cluster IP are drawn from. Single-stack IPv6 is not offered.

```console
$ rooket up --ip-family dual-ipv6
$ rooket k -n rook-ceph get pods \
    -o 'custom-columns=NAME:.metadata.name,IPS:.status.podIPs[*].ip'
```

kind fixes the families when it creates the nodes, so they are part of the
cluster's recorded shape: a later `up` needs no `--ip-family`, one naming
another family rebuilds a stopped cluster and is refused by a running one, and
`rooket down` followed by `rooket up --ip-family ...` is how a cluster changes
family.

Ceph binds the primary family alone. Rook takes that family for IPv4 unless
the CephCluster says otherwise, so for a `dual-ipv6` cluster the generated
base sets `cephClusterSpec.network.ipFamily: IPv6`.

To have Ceph bind both families, enable the `dual-stack` profile, which sets
the CephCluster's `network.dualStack` in place of a single family. As with
`host-network`, list it in the configuration home's `config.yaml` from the
first `up` rather than passing `--with` on one run, since a later `up` or
`deploy` without it would change the network settings of a running cluster.
Whether such a cluster comes up is Rook's and Ceph's affair: with Rook v1.21.3
and Ceph v20.2.4 it did on a `dual-ipv6` cluster, and on a `dual` one the OSDs
never joined.

## Clusters and state

Each rook clone gets its own cluster. The cluster name is derived from the
clone's absolute path (`/home/me/github/rook3` → `home-me-github-rook3`), so
several clusters — one per checkout — can run concurrently; override with
`--name` or `$ROOKET_NAME`. Run outside a rook clone, a command pointed at
one — with `--dir`, or for `up` and `values` also `$ROOK_DIR` — names the
cluster after that clone, as it would inside it, unless `--rook-version` has
it use released Rook instead; with none of these, a command that works on a
cluster refuses to run rather than guess which one you mean.

Per-cluster state lives in `~/.local/share/rooket/<name>/`:

- the OSD disk images (`*.img`, exported as iSCSI targets),
- the cluster's **kubeconfig** — rooket never touches `~/.kube/config`,
- the local registry's host port (auto-picked from 5001 up, persisted),
- the shape the cluster was created with or, before that, `block setup` set
  its disks up for (worker count, disks per worker, IQN date, IP family). Any
  of `--workers`, `--disk-count`, `--iqn-date`, and `--ip-family` you leave
  unset takes the recorded value. A flag you set that contradicts it is
  refused by `deploy`, `down`, and `block teardown`, and
  taken as the new shape by `up`, `cluster create`, and `block setup`. Only
  `up` and `cluster create` take `--ip-family`,
- the Rook version it deploys, when released, and the configuration directory
  it was given, so later commands need neither flag.

Use the cluster from outside rooket with:

```console
$ rooket k <kubectl args>                            # kubectl wrapper ('k' = 'kubectl')
$ export KUBECONFIG="$(rooket kubeconfig --path)"    # or point your own tools at it
```

## Chart values and profiles

rooket composes the Helm values for each chart from layers, lowest first:

1. the chart's own `values.yaml`
2. rooket's generated base (image refs when built from a clone, OSD device
   pinning, dev-host cpu trims, the IP family of an IPv6-first cluster)
3. the configuration home's `values/<chart>.yaml` — sticky; a named
   `--config-dir` when one is recorded, else `<rook clone>/.rooket`
4. active profiles, in selection order

Nothing is locked: a values file can retarget the operator image or add to the
storage topology. Named lists such as `cephClusterSpec.storage.nodes` merge by
each entry's `name` rather than replacing the list, so naming an existing node
adds to its devices rather than swapping them, and naming a new one adds a
node alongside rooket's iSCSI-pinned ones. To actually replace such a list, set
it to `null` in a lower-priority layer and re-add it in a higher one — that
needs two layers, so it can't be done within a single sticky file.

The rook-ceph-cluster chart assumes three hosts. For a cluster of one or two
workers, the generated base also sets one mon and carries the chart's
`cephBlockPools`, `cephFileSystems`, and `cephObjectStores` whole, with every
pool fitted to the workers: replicated to at most the worker count, and
replicated rather than erasure-coded. Higher layers still merge onto those
entries by name, and `osd_pool_default_size` fits the pools Ceph creates on
its own, such as `.mgr`.

Every cluster's base sets `configOverride` to turn off the mon's free-space
check (`mon_data_avail_crit = 0`), since a kind node's `/var/lib/rook` sits on
the host's root filesystem. A `configOverride` in a higher layer replaces that
string rather than adding to it.

```console
$ rooket values show cluster              # what would be deployed
$ rooket values show cluster --layers     # ...and which layer set each key
$ rooket values show cluster --workers 1  # ...for a one-worker cluster not up yet
$ rooket values edit cluster              # $EDITOR, seeded with the generated base
$ rooket values profiles                  # available profiles, active ones marked *
$ rooket values profiles fork rgw         # copy a built-in to hack on
```

Profiles bundle values overrides with Kubernetes resources the rook charts do
not template. Built-ins: `rbd` (PVC + pod on the default `ceph-block` class),
`rgw` (object store user, OBC, s3 client pod), `nfs` (enables the NFS CSI
driver, a CephNFS server, and a pod mounting an export), `host-network`
(Ceph on the nodes' IPs, for clients on the host; see "Using rooket as a test
harness"), and `dual-stack` (Ceph binding IPv4 and IPv6; see "Dual-stack
clusters").

```console
$ rooket up --with rgw                # sticky list plus rgw
$ rooket up --with-only rbd           # rbd alone, this run
```

Enable profiles for a clone by listing them in `.rooket/config.yaml`; later
entries win when two profiles set the same key.

```yaml
profiles: [rbd, rgw]
```

Drop any manifest into `.rooket/templates/` and it is installed alongside the
active profiles' resources — and pruned when you delete the file. Both live in
a generated `rooket-profiles` Helm release, so removing a source removes its
resources.

Switching off the `nfs` profile removes its CephNFS server at the same time as
its pod, so the pod can be left `Terminating` (and its PVC with it) until
kubelet gives up on the now-unreachable unmount — this is expected, not a bug.

A profile can also carry a values overlay for the operator or
ceph-csi-drivers chart, not just the cluster chart — `nfs` does, setting
`csi.nfs.enabled` for rook refs older than v1.20. `rooket deploy cluster`
only refreshes the cluster chart, so enabling or disabling such a profile
needs a full `rooket deploy` or `rooket up` to reach those other releases.

### Per-run chart values (integration tests)

A program that drives rooket, such as an integration test, can give it values
for each chart without editing the clone's `.rooket/` overrides or
`~/.config/rooket`: pass a profile directory by path to `--with` or
`--with-only`. A value containing `/` (or exactly `.` or `..`) is a path; a
relative one resolves against the directory rooket runs in.

```text
mytest/
├── profile.yaml                  # description: my integration test
├── values/
│   ├── rook-ceph.yaml            # the rook-ceph (operator) chart only
│   └── rook-ceph-cluster.yaml    # the rook-ceph-cluster chart only
└── templates/                    # optional extra manifests
```

```yaml
# mytest/values/rook-ceph.yaml
logLevel: DEBUG
```

```yaml
# mytest/values/rook-ceph-cluster.yaml
cephClusterSpec:
  dashboard:
    enabled: false
```

```console
$ rooket values show cluster --with-only ./mytest --layers   # preview
$ rooket up --with-only ./mytest
```

Each file reaches only the chart it is named for, so no key can leak into
another chart. These are errors: a values file named for no chart
(`values/cluster.yaml`) or not ending in `.yaml`/`.yml` (JSON content is
fine in a `.yaml` file); two different profiles with the same name, such as
`./rbd` alongside the built-in `rbd`, or two directories both named
`mytest`; a profile directory whose name starts with `_`; and a path in
`.rooket/config.yaml`'s `profiles:` list. `--with-only` replaces the
configuration home's sticky profile list, so that list is not read, but its
`values/` still applies.

## Commands

| Command | Purpose |
|---|---|
| `rooket up` / `rooket down` | full bring-up / teardown; `up --rook-version` deploys a released Rook with no checkout; `down --delete-disks` also removes targets, images, and state; `down --all` sweeps every cluster |
| `rooket block setup` / `teardown` | create/remove the iSCSI disk images and targets |
| `rooket cluster create` / `delete` | create/delete the kind cluster + registry |
| `rooket build` | `make` in the rook source, tag + push the image to the registry |
| `rooket deploy` | install the rook-ceph and rook-ceph-cluster charts |
| `rooket wait` | block until the cluster is ready for clients, without requiring HEALTH_OK; `up --wait` does the same after deploying |
| `rooket load <image>` | push any local image into the cluster's registry |
| `rooket kubectl` (`k`) | run kubectl with `KUBECONFIG` set for the cluster |
| `rooket helm` | run helm with the cluster's kubeconfig and isolated per-cluster helm config |
| `rooket kubeconfig` | print the cluster's kubeconfig (`--path` for its path) |
| `rooket ceph-config` | write a `ceph.conf` and admin keyring into `--out <dir>` for a librados client on the host; host-networked clusters only |
| `rooket list` | list clusters: live status, registry port, state dir |
| `rooket prune` | remove state dirs of clusters that no longer exist |
| `rooket config` | print the kind config that `create` would use |
| `rooket version` | print the version, commit, build time, and Go toolchain |

## Design

A standing design goal is that **every command exploits all available
concurrency to minimize wallclock time** — independent work runs in parallel,
and sequencing is used only where a real dependency, shared resource, or
terminal/prompt constraint requires it. For example, `rooket up` overlaps block
setup, the kind node-image pre-pull, and cluster create with the (long-pole)
rook `make` build. See [docs/design/concurrency.md](docs/design/concurrency.md)
for the dependency graph, the primitives, and the invariants that bound it.

## Tests

Unit tests: `go test ./...`. The end-to-end suite
(`go test -tags e2e ./test/e2e/ -timeout 60m`) needs existing block devices,
and either `ROOK_DIR` (a rook checkout) or `ROOKET_ROOK_VERSION` (a released
version, no checkout; specs that build or edit a checkout skip themselves in
that mode). It drives a real `rooket up`/`down` and asserts one OSD per
worker, no loop device attached along the way, a settled healthy cluster,
RADOS I/O, CSI block-PVC
provisioning and reclaim, krbd-mounted RBD I/O, CephFS-PVC I/O, the
`list`/`kubectl`/`kubeconfig`/`prune` surfaces,
registry-port reuse across re-ups, `down --all` ownership scoping against a
foreign kind cluster, and clean teardown. CI runs the suite under docker on
every PR, and before every release, against rook master, release-1.21, and
release-1.20, all of which deploy CSI through the ceph-csi-drivers chart. A
released Rook v1.21.1 entry also runs with no checkout, on one worker, and two
more do the same on dual-stack clusters (`ROOKET_IP_FAMILY=dual` and
`dual-ipv6`, which the suite passes to `up` as `--ip-family` and checks the
nodes', pods', and Services' addresses against), alongside a fast unit + vet
job.

With `ROOKET_VM=1` and `ROOKET_ROOK_VERSION`, the suite brings its cluster up
in a VM and adds specs for VM mode: an rbd volume mapped in the guest's
kernel and not the host's, a VM cut off without a `down` whose cluster the
next `up` resumes, a `down` with that volume mounted followed by a new `up`,
and a `rooket up` killed while the VM creates its cluster that
leaves nothing of rooket's running there. The up/down specs run against the
VM cluster too: where they probe the host for a kind cluster, they check
instead that the guest holds the cluster's iSCSI sessions and the host none,
that `list` shows it as `vm`, and that `down` shuts the VM off. No CI lane
runs this mode.

Do not run the whole suite under `ROOKET_VM=1` on a workstation. Its up/down
spec for `prune` runs `rooket prune --force`, which acts on the whole host:
it removes every orphaned cluster, kind and VM alike, with its disks and
iSCSI targets, every VM rooket made for a cluster that no longer has a state
directory, and every VM guest image no cluster uses. Under `ROOKET_VM` that
spec skips unless `ROOKET_E2E_DISPOSABLE_HOST=1` says the host may lose all
of that. On a workstation, only the VM container has been run, with one
worker. The suite brings up, and at its end takes down, the cluster
`ROOKET_NAME` names, `rook` when it is unset: give it a name no cluster of
yours has.

```console
$ ROOKET_VM=1 ROOKET_ROOK_VERSION=v1.20.7 ROOKET_NAME=vm-e2e ROOKET_WORKERS=1 go test -tags e2e ./test/e2e/ -timeout 60m -ginkgo.focus 'rooket VM mode'
```

The up/down, krbd and profiles containers have not been run under
`ROOKET_VM=1` anywhere, nor with `ROOKET_VM=1` and only `ROOK_DIR` set, where
the VM specs skip and those containers run against a VM cluster.

## Upgrading from older rooket

Older versions used the fixed cluster name `rook` and wrote its context into
`~/.kube/config`. Such a cluster is reached only by naming it: `--name rook`,
or `ROOKET_NAME=rook` for `kubectl`, `helm`, and `values`, which take no
`--name`. Tear it down with `rooket down --name rook` before switching to
per-clone names, and remove the stale `kind-rook` context/cluster/user entries
from `~/.kube/config` if kind left them behind.
