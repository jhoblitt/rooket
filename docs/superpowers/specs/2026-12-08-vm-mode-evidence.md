# VM mode: what was run

Date: 2026-12-08

This is the record behind
[the VM mode design](2026-12-08-vm-mode-design.md). Every figure in that
document comes from one of the runs below. The scripts were throwaway and are
not in the repository.

## Environment

- **Host:** Fedora 44, kernel 7.3.6, 32 threads, 124 GiB, rootful podman
  through its system socket, SELinux disabled. `/dev/kvm`, `/dev/vhost-net`
  and `/dev/net/tun` are mode 0666. The user is in neither the `kvm` nor the
  `libvirt` group.
- **Tools:** libvirt 12.0.0, QEMU 10.2.2, virt-install 5.1.0, passt, kind
  v0.33.0, rooket v0.1.1 at `daacd9d`.
- **Guest:** Fedora 45 Cloud, kernel 7.2.11, SELinux enforcing, podman 6.1.3
  preinstalled. Defined with `virt-install` in libvirt's session mode
  (`qemu:///session`) with passt networking, one qcow2 overlay root disk and a
  data disk with a serial. 8 vCPU and 16 GiB unless stated.
- **Load:** four to seven other rooket clusters were live during every run,
  with a load average between 5 and 10. Most figures are one or two runs.
- **Rook:** v1.20.7 from the released charts, `rooket up --rook-version`.

## 1. kind inside a KubeVirt VM on kind

An outer cluster from `rooket cluster create` (one worker, no disks,
Kubernetes 1.37.0), KubeVirt v1.10.0, and the guest as a KubeVirt VM. rooket's
node prep removes `/dev/kvm` and `/dev/vhost-net`; both were recreated by hand.
Plain kind, one control plane and three workers, inside the guest.

| Step, seconds | Cold cache | Warm cache | Outer cluster already running |
|---|---|---|---|
| Outer `rooket cluster create` | 55.8 | 55.2 | — |
| KubeVirt install to available | about 300 | 171.5 | — |
| VM created to SSH answering | 146.8 | about 35 | 17.2 |
| Inner kind, all four nodes Ready | 32-37 | 40.7 | 33.8-35.4 |

The same kind cluster on the host: 28.9, 33.4, 33.2 s.

## 2. kind and unmodified rooket inside a plain rootless VM

Plain kind first, then rooket run as root in the guest:
`rooket up --rook-version v1.20.7 --workers 1 --with rbd --wait`.

| Measurement | Seconds |
|---|---|
| VM created to SSH answering | 10.4, 10.4, 9.8 |
| Hard reset to SSH answering | 9.6 |
| Guest boot by `systemd-analyze` | 7.3-9.5 |
| Installing targetcli, iscsi-initiator-utils and lvm2 with dnf | 10.9 |
| kind, four nodes, all Ready, in the guest | 38.6, 33.6, 35.3 |
| The same on the host, same day | 29.2, 33.8, 33.0 |
| `rooket up --wait` on the host | 362.1, 337.3 |
| `rooket up --wait` in the guest, its own cache empty | 390.8 |
| The same, its own cache filled | 230.2, 216.8 |
| The same, nodes pulling through the host's cache | 235.6 |

- With the RBD test volume bound, `/sys/bus/rbd/devices/0` existed in the
  guest with the guest cluster's fsid. The host's only rbd device belonged to
  another cluster, and no host iSCSI session named the guest's cluster.
- With that volume mounted, `rooket down` in the guest failed. `podman rm`
  could not stop the worker node; the kernel log showed the mon and OSD
  sockets closing and then `EXT4-fs (rbd0): unmounting filesystem`; one
  process sat in uninterruptible sleep; the container stayed "Stopping". A
  hard reset cleared it, after which `rooket down` took 4.0 s.
- A 265 MB layer downloaded from the host's cache into the guest in 0.1 s.
- The QEMU process reached 16.1 GiB resident.

Not run: the same teardown on the host.

## 3. One clock, three setups

From the first command to `rooket wait` succeeding; one worker, one OSD, nodes
pulling through the host's cache; run back to back.

| Setup | Seconds | Of which |
|---|---|---|
| kind on the host | 333.8 | create 60.5, deploy 4.7, wait 266.7 |
| kind in a plain VM | 284.3 | SSH 10.7, guest preparation 11.7, create 80.1, deploy 6.2, wait 175.1 |
| kind in a KubeVirt VM | 522.0 | outer cluster 60.8, KubeVirt 169.1, VM to SSH 36.6, preparation 12.1, create 40.3, deploy 6.0, wait 197.1 |

Both VM rows ran all of rooket in the guest, not the split the design
proposes.

## 4. The split, with SSH port forwards

In the guest only `rooket block setup --workers 1` and
`rooket cluster create --workers 1 --registry-port 5055`. The nodes' mirror
files were rewritten by hand to the guest's default gateway, 10.0.0.1:5000,
and the guest's own cache was stopped. On the host: a state directory holding
the guest's kubeconfig, the registry port and a shape with no disks; one
`ssh -fN -M` connection forwarding the API server port and port 5055; a values
file pinning the OSD to `/dev/sda`, the path the guest reported.

| Step, seconds from VM creation | |
|---|---|
| SSH answering | 11.1 |
| Guest block setup and cluster create done | 65.1 |
| Host `rooket k get nodes` | 65.6 |
| Host image push through the forward, pod running from it | 68.7 |
| Host `rooket deploy` done | 73.6 |

- The CephCluster reached Ready: one mon, one OSD up and in, 265 PGs
  active+clean.
- The host's cache logged 46 requests for rook, ceph and cephcsi images during
  the run.
- **`rooket wait` on the host timed out at 20 minutes** with `ceph status`
  failing in the toolbox. The toolbox's `ceph.conf` had an empty `mon_host`:
  it was written 0.35 s before the populated mon-endpoints file appeared and
  was never rewritten. After restarting the toolbox, `rooket wait` passed in
  0.6 s. One occurrence in ten Rook bring-ups.

Not run: deploy getting the device path from the guest by itself; `rooket
load`; a source build.

## 5. passt port forwards, no SSH forward

A VM defined with three passt forwards bound to the host's loopback: 2223 to
guest 22, 26443 to 26443, 5056 to 5056. In the guest, plain kind with
`apiServerAddress: "0.0.0.0"` and `apiServerPort: 26443`, and a stand-in
registry published on `0.0.0.0:5056`.

| Check | Result |
|---|---|
| Host `rooket k get nodes`, kubeconfig naming `0.0.0.0:26443` or `localhost:26443` | worked |
| The same, kubeconfig naming `127.0.0.1:26443` | failed: the certificate covered 10.96.0.1, 10.89.0.2 and 0.0.0.0 |
| Host `podman push` to `localhost:5056`, then the registry's catalog | the image was listed |

The first attempt chose host port 36443, which another process already held;
the host had about a hundred loopback listeners between 33000 and 47000.

Not run: rooket's own cluster creation in this arrangement; a large push;
changing a forward on a defined domain; a certificate that covers 127.0.0.1.

## 6. Three workers, the host's loopback, and power-off first

rooket in the guest with `--workers 3`, nodes pulling through the gateway
address, the guest's kind network left on podman's default 10.89.0.0/24, which
is also the host's kind network.

| Measurement | Result |
|---|---|
| Guest preparation, with the data disk in fstab | 15.5 s |
| First bring-up, guest clock | 384.6 s: 3 mons, 3 OSDs up and in |
| Guest memory after it | 3981 MiB used, 11303 MiB cache, of 15977 MiB |
| QEMU resident size | 16.1 GiB |
| VM disks on the host after two bring-ups | root 429 MB, data 20 GB |

**Reachability of the host from the guest**, at the gateway address, by TCP
connect only:

| From | iSCSI portal :3260 | sshd :22 | cache :5000 |
|---|---|---|---|
| The guest, no rules | open | open | open |
| A node, no rules | open | — | open |
| The guest, stateful rules | blocked | blocked | open |
| A node, stateful rules | blocked | — | open |

The stateful rules accept established connections, accept new connections to
the gateway on TCP 5000 and on port 53, and drop other traffic to it, on both
the output and forward hooks. With them in place the guest and a node still
resolved names, the guest still reached the internet, a node pulled an image
through the cache, and the SSH session stayed up. A first attempt without the
established rule cut the SSH session: passt presents connections the host
opens as coming from the gateway address. No iSCSI discovery or login was run
against the host.

**Power-off first.** With the three-worker cluster live, the VM was destroyed
and started: SSH answered in 9.6 s, the data disk was mounted, and there were
no rbd devices and no iSCSI sessions. `rooket down` in the guest then took
7.1 s, and a second bring-up reached Ready 303 s later with 265 PGs
active+clean.

**The cache's network.** With throwaway containers under podman: a container
created off a network did not resolve by name from it; after
`podman network connect` it did, and stayed running on both networks. Not run
under docker.

## 7. A prepared image, a wider guard, and a fixed guest API port

**The prepared image.** A short-lived VM was booted from an overlay on the
stock image. In it: an fstab line for the data disk by its serial, with
`x-systemd.makefs` and `nofail`; the iSCSI and LVM packages from dnf; `kind`,
`kubectl` and `helm` copied in from the host; the SSH host keys removed; and
`cloud-init clean --logs --machine-id --seed`. It was then shut down.

| Measurement | Result |
|---|---|
| Building the prepared image, start to powered off | 24.8 s |
| Its size on top of the stock image | 231 MB |
| A cluster VM as an overlay on it, created to SSH answering | 10.3 s |
| That VM's identity | its own machine ID, three new SSH host keys, cloud-init done |
| Its data disk | formatted as xfs and mounted with nothing run by hand |
| Its tools | the packages, kind, kubectl and helm all present |

**A wider guard.** The rules of run 6 only closed the gateway address. Here
the guard accepts established connections, accepts anything not leaving
through the guest's network interface, accepts port 53, accepts the gateway on
TCP 5000, then drops 10.0.0.0/8, 172.16.0.0/12, 192.168.0.0/16, 100.64.0.0/10
and 169.254.0.0/16, and in IPv6 fc00::/7 and fe80::/10, on both the output and
forward hooks. The host's other address in the test was 100.74.235.3.

| From | Gateway :3260 | Gateway :22 | Gateway :5000 | Other address :22 | Other address :3260 |
|---|---|---|---|---|---|
| The guest, no rules | open | open | open | open | open |
| The guest, guard on | blocked | blocked | open | blocked | blocked |
| A node, guard on | blocked | — | open | blocked | — |

With the guard on, the guest resolved names and reached the internet; a
two-node kind cluster was created and became Ready in 34.2 s; CoreDNS became
ready; and a pod pulled an image and ran. The guest's DNS server was the
gateway address.

**A fixed guest API port.** kind in that guest was given
`apiServerAddress: "0.0.0.0"`, `apiServerPort: 6443` and a kubeadm patch
adding `127.0.0.1` and `localhost` to the API server's certificate names. The
VM's passt forward was host 26444 to guest 6443. With the host's kubeconfig
naming `https://127.0.0.1:26444`, `rooket k get nodes` on the host listed both
nodes. The certificate's addresses were 10.96.0.1, 10.89.0.3, 0.0.0.0 and
127.0.0.1.

**Graceful shutdown.** With the two-node kind cluster running, `virsh
shutdown` reached "shut off" in 10.9 s.

Not run: the guard as a unit applied at boot; a graceful shutdown with Rook
running or an RBD volume mounted.

## 8. A hand-written domain and a key passed through firmware

A domain was defined with `virsh define` from XML written by hand, not by
`virt-install`, and booted from an overlay on the stock image with no
cloud-init seed. The public key was passed as the systemd credential
`ssh.authorized_keys.root` in an SMBIOS OEM string.

| Check | Result |
|---|---|
| Define and start to an SSH login as root | 9.5 s |
| Guest boot by `systemd-analyze` | 6.7 s |
| cloud-init | disabled, having found no data source |
| The credential, by `systemd-creds --system list` | present |
| Disks with `discard='unmap'` | both reported a discard granularity; the data disk kept its serial |
| `memballoon` with `freePageReporting='on'` | accepted; the balloon device was present |
| A serial console logged to a file | 86 KB written during boot |
| `virsh metadata` with rooket's namespace | returned the cluster name stored in the domain |
| `virsh define` of changed XML while the domain ran | accepted |

Not run: whether discard or free-page reporting return anything to the host.

## Not run at all

A source build; `rooket load`; rooket's own cluster creation with a given
cache address, a listen address beyond loopback, or a fixed API port; a domain
defined by rooket's own code; a guest command ended by its host
command dying; a stopped VM resumed with its cluster intact; more than three
workers; discard on the VM's disks; a host with SELinux enforcing; a host
with a different resolver arrangement (the test host's `resolv.conf` listed
two loopback resolvers and its gateway, and the guest was given the gateway
address as its resolver); a dual-stack cluster, which rooket gained after
these runs; docker as the host engine; arm64; CI.
