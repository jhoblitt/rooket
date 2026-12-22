# VM mode: a cluster inside one rootless VM

Date: 2026-12-08
Status: approved, not yet implemented

Code citations are against commit
[`fe3752a`](https://github.com/jhoblitt/rooket/tree/fe3752a876d79166697749bc535d7903e725c478).
Every measurement is recorded in
[VM mode: what was run](2026-12-08-vm-mode-evidence.md), which also lists what
was not run.

## Problem

rooket's nodes are kind nodes: privileged containers that share the host's
kernel. Everything kernel-level that a Rook cluster does therefore happens in
the workstation's kernel.

- Every host block device is visible in every node, so node prep prunes each
  node's `/dev` down to an allowlist
  ([internal/cluster/cluster.go:545-560](https://github.com/jhoblitt/rooket/blob/fe3752a876d79166697749bc535d7903e725c478/internal/cluster/cluster.go#L545-L560),
  applied at
  [:636-639](https://github.com/jhoblitt/rooket/blob/fe3752a876d79166697749bc535d7903e725c478/internal/cluster/cluster.go#L636-L639)).
  The protection is that prune, not a boundary.
- RBD volumes are mapped by the host kernel. `docs/design/krbd-device-nodes.md`
  describes the workarounds this needs and the host-wide limit on mappings.
- The OSD disks are iSCSI LUNs served by the host's LIO target and logged into
  by the host's initiator. Setting them up needs root.

Rook developers have said they are uneasy running tests that can set up rbd
devices on, or otherwise damage, the machine they work on. A spike showed the
concern is real: with an RBD volume mounted, `rooket down` killed the node's
processes, the OSD among them, while the volume was still mounted. The kernel
then hung unmounting it and the node container could not be removed. That
happened inside a VM, where a reset cleared it in 10 seconds. On a kind
cluster today the same sequence would leave the stuck device in the
workstation's kernel. That last sentence is an inference: it was deliberately
not tried on the host.

## Goals

In the owner's order:

1. **Isolation from the host kernel.** A VM-mode cluster puts no rbd, ceph,
   nbd, iSCSI or LIO state into the host kernel, and nothing running in the
   cluster can open a host block device.
2. **As fast as possible relative to kind.** A VM will cost something; the
   design keeps that to the VM's boot.
3. **The same shared zot cache.** One `rooket-cache` per workstation serves
   kind clusters and VM clusters alike, so an image is still downloaded once.

And one constraint that is not negotiable:

4. **kind mode is unchanged** for anyone who does not ask for a VM. "What kind
   mode must keep" lists every shared path this design touches.

## Non-goals

- **A kernel per node.** All nodes of a VM cluster share the guest's kernel,
  as they share the host's today. The goals need a boundary between the host
  and the cluster, not between nodes.
- **A defence against a hostile guest.** The threat is an accident: a test
  that maps a device, formats a disk or wedges the kernel. See "What the
  boundary covers".
- **The `host-network` profile and `rooket ceph-config`.** Both need the host
  to route to node IPs, which user-mode networking does not provide. VM mode
  refuses them with an error that says why.
- **Removing the host's container engine.** The host still runs the shared
  cache and still builds rook, so rooket's requirement of a rootful podman or
  docker stands
  ([cmd/root.go:57-68](https://github.com/jhoblitt/rooket/blob/fe3752a876d79166697749bc535d7903e725c478/cmd/root.go#L57-L68)).
- **virtio disks as OSDs.** The OSD disks stay iSCSI LUNs, now served and
  consumed inside the guest. See call 6 under "The author's calls".
- **Hosts other than Linux with KVM**, and a VM shared between clusters.

## Anti-goals

These would make the feature a failure even if it worked:

- Falling back to kind silently when a VM cannot be started.
- Touching a libvirt domain rooket did not create.
- Sharing a host directory into the guest, which would reopen a path from a
  test to the owner's files.
- Adding a need for root on the host. The VM itself needs none; the rootful
  engine rooket already requires is unchanged.

## Evidence in brief

Time from the first command to a Rook cluster ready for clients (Rook v1.20.7,
one worker, one OSD, images through the host cache, one clock per row):

| Setup | Seconds |
|---|---|
| kind on the host, as today | 334 |
| kind inside a plain rootless VM | 284 |
| kind inside a VM on KubeVirt on kind | 522 |

The host was loaded and the guest quiet, so this supports "no penalty
measured", not "faster". The VM answered SSH 10 to 11 s after it was created.

Run and recorded:

- A cluster's rbd device, its iSCSI session and its LIO target were all in the
  guest; the host kernel held nothing for that cluster.
- The split this design proposes: the guest ran only block setup and cluster
  creation, with the registry on the port number the host chose, and `rooket
  k`, an image push, `rooket deploy` and `rooket wait` ran on the host against
  it. Ceph came up healthy. On that run `rooket wait` timed out, for a reason
  unrelated to the split; see "Found along the way".
- The port forwarding this design proposes, with plain kind and a stand-in
  registry in the guest, including a guest API port that differs from the
  host's and a certificate that covers 127.0.0.1.
- The default shape, three workers, in a 16 GiB guest: 4.0 GiB used.
- A hard power-off of a live cluster, then cleanup and a second bring-up; and
  a graceful shutdown of a VM with a live kind cluster, which took 11 s.
- A guest firewall that blocks new connections to the host and to private
  addresses, except to the cache and DNS.
- A prepared image baked once and used as the base of a cluster's VM, which
  then needed no preparation of its own.
- The mechanism for attaching the cache to the `kind` network late.

Not run, and so design rather than fact: a source build; `rooket load`;
rooket's own cluster creation given a cache address, a listen address beyond
loopback or a fixed API port; a domain defined by rooket itself; a guest
command ended by its host command dying; a stopped VM resumed with its cluster
intact; more than three workers; discard on the VM's disks; a host with
SELinux enforcing; a host whose DNS resolvers are arranged differently from
the test host's; a dual-stack cluster; docker as the host engine; arm64; CI.

## Approaches

**A. All of rooket in the guest.** The host starts a VM, copies rooket in and
runs `rooket up` there. It is the least code, and two of the spikes did
exactly this with a released Rook. It fails on source builds, which are
rooket's main use: deploy reads the charts from the rook clone and the values
and profiles from the configuration home, so both would have to exist in the
guest. Sharing them in breaks an anti-goal; copying them splits a cluster's
state between two machines.

**B. Split at the kernel (chosen).** The guest runs the steps that touch the
kernel: block setup and cluster creation. Everything that reads the owner's
files or talks to the Kubernetes API stays on the host and reaches the guest
through forwarded ports. This matches a line the code already draws. `up`
builds its kernel-facing work as two functions, the block-and-node-image unit
and cluster creation
([cmd/up.go:161-185](https://github.com/jhoblitt/rooket/blob/fe3752a876d79166697749bc535d7903e725c478/cmd/up.go#L161-L185)),
and `deploy`, `wait`, `helm`, `values` and the kubectl passthrough never call
the engine or kind (verified by search at the cited commit). The cost is the
seams described under "What crosses the boundary".

**C. The host drives the guest's engine remotely.** kind and podman both work
against a remote engine, so the host's rooket could create node containers in
the guest directly. It founders on block setup, which reads and writes local
kernel state, and on rooket having one engine variable where this needs two,
one to build with and one to run the cluster. It is the full provider
refactor, which the research behind this design estimated, by analogy, at 1.5
to 2.5 thousand lines before any VM code.

**D. A VM per node**, hand-rolled or through minikube or Talos. It isolates
more than the goals ask for, costs a boot and a memory reservation per node,
and each ready-made tool gives up something rooket promises today.

**E. A VM on KubeVirt.** Measured at 522 s against 284 s, because KubeVirt
itself takes about 170 s to install. It also needs rooket's device prune
worked around.

The owner chose "rooket inside one plain rootless VM" over E. Choosing B over
A is the author's refinement of that choice.

## Design

### Shape

A VM-mode cluster is one libvirt domain, created in the user's session
(`qemu:///session`) with user-mode networking through passt. On the test host
QEMU and passt ran as the invoking user, who is in neither the `kvm` nor the
`libvirt` group.

One VM serves one cluster. That keeps teardown a matter of deleting the VM,
gives each cluster its own rbd device numbering, and lets clusters come and go
independently.

VM mode is chosen when a cluster begins, with `--vm` on the three commands
that can begin one: `up`, `block setup` and `cluster create`. The choice is
recorded with the cluster before anything else is created, so no later command
needs the flag and every later command can tell which side of the boundary its
work belongs on.

- A cluster that has any state but no recorded mode is a kind cluster. That
  covers every cluster created before this feature existed: a state directory,
  a live kind cluster or host iSCSI targets under the name all count.
- `$ROOKET_VM` sets the default for a cluster that has no state at all. It is
  ignored otherwise, so setting it never changes how an existing kind cluster
  is handled.
- An explicit `--vm` for a kind-mode cluster is refused, as is the reverse,
  with the instruction to tear the cluster down first. A cluster's mode
  changes only by `down --delete-disks` and `up`.

### What runs where

| In the guest, as root | On the host, as today |
|---|---|
| block setup (LIO target, initiator, disk images) | finding the rook source, the build |
| the node-image pull | pushing images to `localhost:<port>` |
| cluster creation, node prep, the registry container | deploy, wait |
| cluster deletion, disk zap | `k`, `helm`, `values`, the toolbox |

The host runs the guest's half by executing the same rooket binary in the
guest over SSH. The host copies its own executable in, so both sides are the
same build by construction.

- That binary must be statically linked, which rooket's released binaries
  are. rooket checks this on the host before it creates anything, since a
  binary that needs the host's libraries may not run in the guest.
- The guest's rooket always drives the guest's own podman. The host's
  `--engine` choice and the environment it exports for its children
  ([cmd/root.go:70-75](https://github.com/jhoblitt/rooket/blob/fe3752a876d79166697749bc535d7903e725c478/cmd/root.go#L70-L75))
  are never passed into the guest.

In `up`, the guest's half replaces the two functions cited above, so the
overlap that hides cluster creation behind `make` is kept: the VM boots and
the guest builds its cluster while the host compiles.

### Commands for a VM cluster

Once a cluster is recorded as a VM cluster, each command follows the record.
None of the kernel-facing commands ever acts on the host.

| Command | For a VM cluster |
|---|---|
| `up` | the whole sequence under "Lifecycle" |
| `block setup` | on the host: make sure the VM exists and is running; then block setup in the guest |
| `cluster create` | on the host: make sure the VM is running, allocate ports, make sure the cache is up; then cluster creation in the guest; then write the host's records and kubeconfig |
| `cluster delete` | what `down` does |
| `block teardown` | refused, pointing at `down --delete-disks`: the VM's disks are the unit that is kept or removed |
| `down`, `list`, `prune` | on the host, driving the VM; see "Lifecycle" |
| `build`, `load`, `deploy`, `wait`, `k`, `helm`, `values`, `kubeconfig` | on the host, as today |
| `ceph-config`, the `host-network` profile | refused |

The first rows matter for safety as well as tidiness. The guest's rooket
prints the same advice it prints today, such as "run 'rooket block setup'
first". Followed on the host for a kind cluster, that creates iSCSI targets in
the host kernel, which is what VM mode exists to avoid. Because the mode is
recorded first and these commands follow it, the advice is safe to follow.

### What crosses the boundary

**The host tells the guest** its ports, its shape (the IP family included)
and where the cache is.

- The host stays the owner of a cluster's records: its mode, its shape, its
  ports, its source. Today cluster creation picks and records the registry
  port and records the shape itself
  ([cmd/create.go:108-114](https://github.com/jhoblitt/rooket/blob/fe3752a876d79166697749bc535d7903e725c478/cmd/create.go#L108-L114),
  [:173](https://github.com/jhoblitt/rooket/blob/fe3752a876d79166697749bc535d7903e725c478/cmd/create.go#L173)).
  For a VM cluster the host allocates first, under the existing ports lock,
  and the guest is told; the guest never chooses.
- Cluster creation today starts the cache
  ([cmd/create.go:236](https://github.com/jhoblitt/rooket/blob/fe3752a876d79166697749bc535d7903e725c478/cmd/create.go#L236))
  and wires nodes to it by container name
  ([:256-257](https://github.com/jhoblitt/rooket/blob/fe3752a876d79166697749bc535d7903e725c478/cmd/create.go#L256-L257)).
  It gains a way to be given a cache address instead, in which case it starts
  no cache of its own.
- Cluster creation gains a way to make the API server listen beyond loopback
  on a fixed port, with a certificate that also covers 127.0.0.1, and to
  publish the registry beyond loopback. rooket's kind configuration has a
  networking section only to carry the cluster's IP family
  ([internal/cluster/cluster.go:123-160](https://github.com/jhoblitt/rooket/blob/fe3752a876d79166697749bc535d7903e725c478/internal/cluster/cluster.go#L123-L160)),
  and in kind mode it gains nothing.

**The guest tells the host** two things.

- **The kubeconfig.** The host does not trust the file as written. It reads
  the cluster's certificate authority and client credentials out of it and
  writes its own kubeconfig, naming the host port it allocated, into the
  cluster's state directory where every host command already looks.
- **The OSD device paths.** Deploy pins each OSD to a device path it resolves
  on the local machine, through a function that is already injectable for
  tests
  ([cmd/deploy.go:542-559](https://github.com/jhoblitt/rooket/blob/fe3752a876d79166697749bc535d7903e725c478/cmd/deploy.go#L542-L559)).
  For a VM cluster that function asks the guest, every time deploy runs. The
  answer is never recorded: iSCSI devices are renumbered when the initiator
  logs in again, which in VM mode is every time the VM starts, so a recorded
  `/dev/sda` could later name a different disk.

**The host asks about liveness.** Several host-side paths ask the host's
container engine about the cluster. For a VM cluster neither question goes to
an engine.

- **Is the cluster live?** `list`, `down`, `down --all` and `prune` ask kind
  through the host's engines
  ([cmd/state.go:476](https://github.com/jhoblitt/rooket/blob/fe3752a876d79166697749bc535d7903e725c478/cmd/state.go#L476)).
  For a VM cluster the answer is the state of its libvirt domain. That needs
  no SSH and works for a stopped VM.
- **Is its registry running on the expected port?** This gates the build's
  skip check
  ([cmd/buildstamp.go:320-327](https://github.com/jhoblitt/rooket/blob/fe3752a876d79166697749bc535d7903e725c478/cmd/buildstamp.go#L320-L327)),
  `rooket load`
  ([cmd/load.go:59-79](https://github.com/jhoblitt/rooket/blob/fe3752a876d79166697749bc535d7903e725c478/cmd/load.go#L59-L79))
  and the registry-port repair
  ([cmd/create.go:289-317](https://github.com/jhoblitt/rooket/blob/fe3752a876d79166697749bc535d7903e725c478/cmd/create.go#L289-L317)).
  For a VM cluster the answer is that its domain is running and its registry
  answers on its forwarded port. While the VM runs, passt holds that port for
  that VM alone, so nothing else can be answering there. Left as they are, the
  build would push every image again on every run and `load` would refuse
  every VM cluster.

**Finding domains.** `prune` today removes the state directory of any cluster
that is not live and whose owner is gone
([cmd/prune.go:350-372](https://github.com/jhoblitt/rooket/blob/fe3752a876d79166697749bc535d7903e725c478/cmd/prune.go#L350-L372)).
A VM cluster's mode is recorded in that directory, so a domain whose directory
has been removed could never be found through it. rooket therefore keeps a
host-wide record of the domains it has defined, outside any cluster's
directory, and each domain carries rooket's marker.

- The record has a lock of its own, as port allocation does. A domain is
  written to it before the domain is defined, so a crash between the two
  leaves an entry with no domain, which the next reader drops, and never a
  domain with no entry.
- `list`, `down`, `down --all` and `prune` treat a marked domain as a leftover
  in its own right, with or without a state directory.
- A domain without the marker is never listed, stopped or deleted, whatever
  its name.
- libvirt is consulted only when that record is non-empty, so a host that has
  never used VM mode never starts a libvirt session daemon because of rooket.

**A guest command lives only as long as the host command that started it.**
The per-cluster lock on the host is released when its process dies
([cmd/lock.go:110-112](https://github.com/jhoblitt/rooket/blob/fe3752a876d79166697749bc535d7903e725c478/cmd/lock.go#L110-L112)).
If the guest's half kept running after that, the next command would race a
half-created cluster. Three things together prevent it:

- rooket speaks SSH itself, in-process. It starts no helper process that could
  outlive it and keep the connection open, which a multiplexed `ssh` would.
  One connection also serves every guest command within a rooket command, with
  output and errors kept apart.
- The guest's rooket is started with its input held open by the host. When
  that closes, it stops itself and everything it started.
- The guest's rooket takes its own per-cluster lock in the guest, as it does
  on any host. If a guest command did survive, the next one is refused by that
  lock and does not race it.

### The guest

**The prepared image.** A cluster's VM boots from an image that already
contains everything it needs. rooket builds that image once per host, the
first time one is needed: it boots a short-lived VM from a stock Fedora Cloud
image, installs the iSCSI and LVM tools, `kind`, `kubectl` and `helm`, and the
guard described under "What the boundary covers", clears the machine's
identity, and shuts it down. That took 25 s. A cluster's VM made as an overlay
on the result answered SSH in 10 s with nothing left to install: its data disk
was formatted and mounted on first boot, and it had an identity of its own.

- The prepared image is named by the stock image's checksum and the version of
  the recipe, so a change to either builds a new one beside the old.
- The stock image is pinned by release and checksum in the code, as the node
  image is. Fedora because it is what was tested, it ships podman, its stock
  kernel carries the rbd, ceph, nbd, iSCSI and LIO modules, and it boots in
  under 10 s by its own measure. It is fetched from a location that outlives
  the release's support window.
- `kind`, `kubectl` and `helm` are fetched once on the host, at pinned
  versions with verified checksums, and copied in during the build. A cluster
  VM needs nothing from the network to become usable.
- Nothing in the image cache is replaced in place. A cluster's root disk is an
  overlay on the image it was created from and is unusable without it.
  Fetching, building, creating an overlay and removing an image all take one
  host-wide lock, and images are removed only by `prune`, and only when no
  cluster uses them.

**Disks.** A root disk that is a thin overlay on the prepared image, and a
data disk for the guest's container storage and rooket's guest-side state,
including the OSD disk images. Both live in the cluster's state directory on
the host and survive `down`. They are attached so that space the guest frees
is returned to the host, and the guest trims after it zaps; without that, a
zapped OSD image keeps its blocks on the host. Neither was tested.

**Login.** A key pair per cluster, kept in the state directory with owner-only
permissions, and a record of the guest's host key kept beside it. The host key
is not trusted on first use: the forwarded port is on loopback, where another
user of the host could be listening while the VM is not. The guest prints its
public host key on its serial console before sshd listens, and the host takes
the key from that log, which only the user can write. The user's own SSH
configuration plays no part.

**Size.** 8 vCPU and 16 GiB by default, both flags. At rooket's default of
three workers
([cmd/up.go:549](https://github.com/jhoblitt/rooket/blob/fe3752a876d79166697749bc535d7903e725c478/cmd/up.go#L549))
an idle cluster used 4.0 GiB; at one worker, 3.2 GiB. The default is higher
than that because each OSD is entitled to grow well beyond its idle size under
load, and no loaded cluster was measured. The VM's process grew to the full
16 GiB on the host regardless, because the guest fills spare memory with page
cache and nothing returns it.

Before starting a VM, rooket checks the host's available memory against the
VM's size, counting what other rooket VMs are sized for but have not yet used.
If there is not enough it refuses with the numbers, and a flag overrides the
refusal.

### Networking

passt gives the guest outbound access and gives the host no route in, apart
from port forwards that passt itself holds for as long as the VM runs. The
host allocates three loopback ports per cluster before the VM is defined, and
they are part of the VM's definition. All three are recorded with the cluster
and are excluded when ports are allocated for any other cluster; today only
the registry port is
([cmd/state.go:391-407](https://github.com/jhoblitt/rooket/blob/fe3752a876d79166697749bc535d7903e725c478/cmd/state.go#L391-L407)).

- **SSH**, for running commands in the guest. Nothing else travels over it.
- **The API server.** In the guest it listens on a fixed port. The host's
  kubeconfig names `127.0.0.1` and the allocated host port, and the forward
  joins the two. The certificate kind issues does not cover 127.0.0.1 when the
  API server listens on all addresses, so cluster creation adds it; with that
  added, the host reached a guest API server through a host port that differed
  from the guest's. Naming `localhost` instead would need no addition, but a
  name can resolve to `::1`, where rooket's check that a port is free does not
  look
  ([cmd/state.go:438](https://github.com/jhoblitt/rooket/blob/fe3752a876d79166697749bc535d7903e725c478/cmd/state.go#L438)).
- **The registry.** The guest publishes it on the same port number the host
  allocated. Cluster creation uses one port for three things: what the
  registry is published on, the name of the nodes' mirror file, and the
  registry ConfigMap
  ([cmd/create.go:198-203](https://github.com/jhoblitt/rooket/blob/fe3752a876d79166697749bc535d7903e725c478/cmd/create.go#L198-L203),
  [:222](https://github.com/jhoblitt/rooket/blob/fe3752a876d79166697749bc535d7903e725c478/cmd/create.go#L222),
  [:256-257](https://github.com/jhoblitt/rooket/blob/fe3752a876d79166697749bc535d7903e725c478/cmd/create.go#L256-L257)).
  Giving the guest the host's number keeps it one value there too. Image
  references are `localhost:<port>/...` on both sides, and nothing that
  builds, loads or deploys has to translate them.

Listening on all of the guest's addresses is not exposure: nothing can reach
the guest except through these forwards, and they are bound to the host's
loopback, explicitly.

Because passt holds the forwards, they live exactly as long as the VM. There
is no process for rooket to keep alive, and someone using `KUBECONFIG`
directly is served for as long as the VM is up. The cost is that a forward is
part of the VM's definition: it can be changed only while the VM is stopped.

Forwarded ports can collide. The test host had about a hundred other loopback
listeners, and one spike's first choice of port was taken. Allocation checks
that a port is free. If a recorded port has been taken while its VM was
stopped, starting the VM allocates another and updates the VM's definition.
A new API port also means a new kubeconfig. A new registry port follows the
repair rooket already has for a recorded port that is no longer free, which
re-creates the registry and wires the nodes to the new number.

**The cache** is reached the other way: nodes pull from the guest's default
gateway address, which passt maps to the host's loopback, where
`rooket-cache` already listens
([internal/cache/cache.go:133](https://github.com/jhoblitt/rooket/blob/fe3752a876d79166697749bc535d7903e725c478/internal/cache/cache.go#L133)).
The mirror files keep their existing form, with no `server` line, so a cache
that is down still costs speed and not a failed bring-up
([internal/cluster/cluster.go:788-802](https://github.com/jhoblitt/rooket/blob/fe3752a876d79166697749bc535d7903e725c478/internal/cluster/cluster.go#L788-L802)).

That address belongs to the network the host was on when the VM started, and
it holds for as long as that VM runs. It is read in the guest each time the VM
starts and never stored, so a host that has moved to another network gets the
right address at the next start.

The guest's own container network keeps podman's default subnet. On the test
host that is the same subnet as the host's `kind` network. It does no harm
here, because nothing in the guest addresses the host by a container-network
address: a three-worker cluster came up that way.

### The cache and the `kind` network

The cache is attached to the `kind` network when it is created
([cmd/cache.go:66-70](https://github.com/jhoblitt/rooket/blob/fe3752a876d79166697749bc535d7903e725c478/cmd/cache.go#L66-L70)),
and kind nodes reach it by container name on that network. That network
exists only once a kind cluster has been created. A host whose first cluster
is a VM cluster has none, so the cache starts without it.

Left there, the next kind cluster would be worse off than today, silently.
When the cache already exists, rooket only starts it
([internal/cache/cache.go:173-208](https://github.com/jhoblitt/rooket/blob/fe3752a876d79166697749bc535d7903e725c478/internal/cache/cache.go#L173-L208));
it does not check which networks it is on. The kind cluster would report the
cache ready, fail to resolve its name, and pull every image from upstream.
The reverse also has to hold: rooket re-creates the cache when its generated
configuration or its image changes
([cmd/cache.go:38-64](https://github.com/jhoblitt/rooket/blob/fe3752a876d79166697749bc535d7903e725c478/cmd/cache.go#L38-L64)),
and a VM cluster doing that must not take the cache away from kind clusters
that are running.

So the rule does not depend on which mode asked. Whenever rooket creates or
ensures the cache, the cache ends up on the `kind` network if that network
exists. With throwaway containers under podman, a container attached to a
network after it was created resolved by name there and stayed running. This
is the one behaviour of kind mode the design changes, and it changes it only
on a host where the cache was first created by a VM cluster.

### Lifecycle

**`up`, first time.** Build the prepared image if this host has none, create
the disks, define and start the VM, wait for SSH, run block setup and cluster
creation in the guest, write the host's kubeconfig, then build, deploy and
wait as today.

**Every later start of the VM** runs the guest's half again in full: block
setup, then cluster creation. Block setup is not optional. The guest's iSCSI
targets and sessions do not survive a power-off, and cluster creation fails
without its devices.

**`down`** stops the VM and records that the cluster is down. It does not
delete the cluster first: deleting a live cluster is where the unmount hang
came from. It asks the guest to shut down, which took 11 s with a kind cluster
running, and forces the VM off if that has not finished within a limit set a
little above that. The disks are kept, the VM's memory is freed, and the
host's kubeconfig is removed, as it is for a kind cluster
([cmd/delete.go:84-90](https://github.com/jhoblitt/rooket/blob/fe3752a876d79166697749bc535d7903e725c478/cmd/delete.go#L84-L90)),
so that `rooket k` says the cluster is down. `down`'s flags for skipping one
of its two steps have no meaning for a VM cluster and are refused.

**`up` or `cluster create` after `down`.** Start the VM. In the guest, delete
what is left of the old cluster and zap its disks, which cannot hang now
because nothing is mounted; then block setup and cluster creation. The record
that the cluster is down is cleared only when that cleanup has finished, so a
run interrupted during cleanup cleans again, and one interrupted after it
resumes what it had begun. This sequence was run after a forced power-off of
a three-worker cluster: the cleanup took 7 s.

**`up` after the VM stopped some other way**, such as a host reboot. The
cluster was not taken down, so the guest's half resumes it, as cluster
creation already does for a kind cluster whose nodes are stopped. This was not
run.

**`down --delete-disks`.** Destroy the VM, and remove its definition, its
disks, the state directory and its entry in the record of domains. It needs
nothing from the guest and no root.

**`down --all` and `prune`** apply the same two operations to VM clusters:
stop the VM, or with `--delete-disks` remove it. They never run kind or iSCSI
teardown against a VM cluster, and `prune` removes a domain before it removes
the state directory the domain's disks are in.

**`list`** shows `vm` where it shows an engine today, for a VM that is
running.

A VM lives in the user's libvirt session. A host shutdown stops it, and
logging out may too, depending on how the session is configured; that was not
tested. In either case the next `up` starts it again.

Locking is unchanged: it is host-side and keyed by cluster name.

### What the boundary covers

**Covered.** The host kernel holds nothing for a VM cluster beyond KVM. The
guest sees only its own virtual disks. Kernel state a test wedges is cleared
by resetting the VM. No host directory is visible in the guest; files cross
only as the rooket binary going in, the kubeconfig coming out, and image
pushes.

**Not covered without the guard.** The guest reaches the cache because passt
maps one address to the host's loopback. passt also lets the guest connect to
the host's other addresses, and to the network the host is on. Unguarded, that
reaches:

- **The host's iSCSI portal**, if the host also runs kind clusters. It listens
  on all addresses, its targets authorise by initiator name
  ([cmd/block.go:746-751](https://github.com/jhoblitt/rooket/blob/fe3752a876d79166697749bc535d7903e725c478/cmd/block.go#L746-L751)),
  and every rooket cluster uses the same initiator name
  ([cmd/block.go:150](https://github.com/jhoblitt/rooket/blob/fe3752a876d79166697749bc535d7903e725c478/cmd/block.go#L150)).
  A guest is therefore already authorised to log into another cluster's OSD
  disks.
- **Other clusters' registries**, which accept pushes, and the cache itself.
- **Other VM clusters' forwarded ports**, and other clusters' API servers.
- **The host's sshd**, and anything else a workstation has listening: a
  database that trusts loopback, a debugger, a proxy.
- **Other machines** on the host's network.

The spike confirmed the iSCSI portal and sshd were reachable from the guest
and from inside a node, both at the mapped address and at another of the
host's addresses.

**The guard** is a firewall in the guest, part of the prepared image and
applied at every boot. It concerns only connections that leave through the
guest's network interface, so traffic between pods, nodes and the guest is
untouched.

- Connections the host opened are answered. This rule has to come first: a
  guard without it cut the SSH session, because passt presents connections the
  host opens as coming from the address the guard is closing.
- New connections are allowed to the cache, and to DNS.
- New connections to private, link-local and carrier-grade-NAT addresses are
  dropped, in IPv4 and IPv6.
- Everything else, which is the public internet, is allowed. Nodes still pull
  from upstream registries when the cache is down.

With it in place the portal and sshd were blocked from the guest and from a
node at both addresses, while a kind cluster came up, its DNS worked, a pod
pulled an image, and the SSH session held.

The guard stops accidents. Root in the guest can remove it, which is why this
is not a defence against a hostile guest. It also blocks a registry or mirror
that lives on the user's own network; allowing named addresses through is left
for when someone needs it.

### What kind mode must keep

Each row is a shared path this design touches. Each needs a regression test
that runs without `--vm`.

| Path | What must stay true in kind mode |
|---|---|
| Mode selection | A cluster with state and no recorded mode is a kind cluster. `$ROOKET_VM` never changes an existing cluster. |
| `up` | Its block-and-node-image unit and cluster creation run on the host, overlapping the build as today, including the case where block setup must prompt. |
| `block` and `cluster` subcommands | Act on the host. |
| Cluster creation | It starts the cache itself, publishes the registry on loopback only, and its kind configuration's networking section holds nothing but the IP family. |
| Registry-port repair | Asks the host's engine about the registry, as today. |
| Resuming a stopped cluster | Keeps the cluster and its disks, as today. New: the engine may give its nodes other addresses when they start, so the control plane's kubelet and the cluster's network are corrected, and a resume that did not finish is done again. |
| The cache | Created and started as today. New: it is attached to the `kind` network if it is found off it. |
| Port allocation | As today, and it now also avoids the ports VM clusters have recorded. |
| Liveness | Asked of kind through the host's engines, as today. libvirt is not consulted on a host with no rooket domains. |
| Deploy's device paths | Resolved on the host, as today. |
| Build's skip check, `load` | Ask the host's engine about the registry, as today. |
| `k`, `helm`, `wait`, `deploy` | Their failures read as today and none of them consults libvirt. |
| `host-network`, `ceph-config` | Work as today. |
| `list` | Its output for kind clusters is unchanged. |
| `down`, `prune`, `down --all` | Unchanged for kind clusters; a rooket domain is an additional kind of leftover. |

### Refusals

VM mode refuses, with a reason:

- **Host networking.** The check is on the values rooket is about to deploy,
  not on the profile's name, and it runs in both `up` and `deploy`. Host
  networking can be asked for by the profile, by the configuration home's
  sticky list or by a values file, and `deploy` resolves all three on its own
  ([cmd/deploy.go:263-274](https://github.com/jhoblitt/rooket/blob/fe3752a876d79166697749bc535d7903e725c478/cmd/deploy.go#L263-L274)).
- **`rooket ceph-config`**, which already refuses clusters that are not
  host-networked
  ([cmd/cephconfig.go:174-195](https://github.com/jhoblitt/rooket/blob/fe3752a876d79166697749bc535d7903e725c478/cmd/cephconfig.go#L174-L195)).
- **A mode that disagrees with the cluster's record.**
- **`block teardown`**, and `down`'s skip flags.
- **A host where VM mode's prerequisites are missing.**

### Host prerequisites

In addition to today's: the libvirt client and session daemon, QEMU with
access to `/dev/kvm`, passt and `qemu-img`. `up --vm` checks them first and
names what is missing.

## Failure modes

- **No KVM, no libvirt session, no passt.** Preflight error naming the missing
  piece. Never a fallback to kind.
- **rooket's own binary is not statically linked.** Refused before anything is
  created.
- **Not enough available memory on the host.** Refused before the VM starts,
  unless overridden.
- **A download fails or a checksum does not match.** Error; nothing is
  created.
- **Building the prepared image fails**, for example a package mirror is
  down. Error with the guest's output; nothing is left in the image cache, and
  the next `up` builds again.
- **The first boot is interrupted before the guest accepts the key.** Nothing
  in the VM is worth keeping, so the next `up` discards it and creates it
  again.
- **The VM does not answer SSH in time.** Error that includes the end of the
  guest's console log.
- **A recorded host port is taken when a stopped VM is started.** Another is
  allocated, as described under "Networking".
- **A command against the guest or its API server fails.** rooket checks the
  domain's state before reporting, so a VM that libvirt has paused, for
  example because the host's disk is full, is reported as that and not as a
  timeout.
- **The host's rooket is interrupted or killed.** What it started in the
  guest ends with it.
- **The guest runs out of disk or memory.** Reported as the guest reports it;
  the sizes are flags.
- **rooket is upgraded while a VM cluster exists.** The guest's binary is
  replaced on the next command, since the host always sends its own. The image
  the cluster was created from is kept, and the cluster keeps using it.
- **An older rooket meets a VM cluster.** It does not know the record and
  would treat the name as a kind cluster. Running an older rooket against a VM
  cluster's name is unsupported, and the release notes say so.
- **The cache is down.** Nodes pull from upstream, as today.

## Testing

- **Unit tests**, in the style the repository already uses, with stand-ins for
  the external commands on `PATH`: the domain definition as golden output, the
  recipe for the prepared image, the guard's rules, the recorded mode, the
  port records, the record of domains, the kubeconfig the host writes, and the
  ownership rule for domains.
- **A regression test for each row of "What kind mode must keep".**
- **An end-to-end lane with `--vm`** that mirrors the existing up/down and
  health specs, and adds: an RBD volume whose device is in the guest and not
  on the host; `down` with that volume mounted, then `up`; a source build; and
  a host command killed while its guest half is running, after which the next
  command succeeds.
- **CI.** GitHub's x64 hosted runners are expected to expose `/dev/kvm`,
  though GitHub does not officially support nested virtualization there, and
  neither that nor whether a VM cluster fits the runner has been checked. If
  it does not work, the VM lane runs outside hosted CI and the pull request
  says so plainly.

## Left to the builder

- How the login key reaches the guest: a cloud-init seed (tested) or a
  firmware-passed systemd credential (untested, no seed image needed).
- Whether rooket writes the domain definition itself or calls `virt-install`
  as the spikes did. Writing it removes a dependency and makes it testable as
  golden output; it must first be shown to produce an equivalent VM.
- The form of the recorded mode and of the record of domains.
- Flag names beyond `--vm`.
- The exact recipe for the prepared image and its pinned tool versions.
- What `down` does when the VM is already stopped, and whether a VM's size can
  change after creation.

## To measure before the defaults are fixed

- Guest memory at eleven workers, the largest shape in use, and under load.
- Whether libvirt's free-page reporting returns the guest's page cache to the
  host, and whether discard and trimming return freed disk space.
- Resuming a cluster after its VM stopped without `down`.
- A source build: the size and time of the push through the forward.
- How long a graceful shutdown takes with a Rook cluster running, and with an
  RBD volume mounted, to set `down`'s limit.
- The guest's name resolution on hosts whose resolvers are arranged
  differently. passt redirects the gateway address, and the guest was given
  that address as its resolver; on the test host, which lists two loopback
  resolvers and its gateway, names resolved.
- A host with SELinux enforcing. The guest was enforcing throughout.

## The author's calls, for the owner to check

1. Approach B, the split, over all of rooket in the guest.
2. Port forwards held by passt for the VM's life, with the guest's API server
   and registry listening beyond loopback. The alternative is SSH port
   forwards held by a background connection per cluster: no change to how the
   guest's services listen, and a forward can be repaired while the VM runs,
   but there is a process to keep alive, restart and lock. Both worked in
   spikes.
3. Host networking and `ceph-config` refused in VM mode.
4. The host engine requirement kept.
5. A prepared image built once per host, with clusters as overlays on it. The
   alternative is to prepare each cluster's VM when it is first created, which
   needs no image to keep but repeats a package install against live mirrors
   for every new cluster. Both worked in spikes.
6. iSCSI kept, inside the guest. The alternative is to attach the OSD disks as
   virtio disks. That would remove the device-path question, the guest's part
   in zapping, and the iSCSI tools from the image. It would also give cluster
   creation and deploy a second way of finding disks, and OSDs on virtio disks
   inside a kind node have not been tried. Kept because the guest's half then
   runs code that exists and was tested.
7. The accident-only threat model, with the guard, which also blocks the
   user's own network.
8. One VM per cluster.
9. `down` stops the VM without deleting the cluster, and the next `up` cleans
   up.
10. rooket speaks SSH itself, which adds a dependency, where everything else
    it drives is an external command.

## Found along the way, not part of this design

Three defects surfaced during the spikes. None depends on VMs; each deserves
its own issue.

- With `--with rbd`, the profile's volume claim sometimes stays pending: the
  CSI provisioner tries it before its configuration is mounted and does not
  retry. Seen on the host and in the guest.
- `rooket down` does not unmap rbd devices before it kills the nodes, which is
  what wedged the teardown described under "Problem".
- The toolbox can start with an empty `mon_host` and never correct it, which
  makes `rooket wait` time out against a healthy cluster. Seen once in ten
  bring-ups.

Separately, the node image rooket pins was built for kind v0.29, and kind
v0.33.0 no longer lists it.
