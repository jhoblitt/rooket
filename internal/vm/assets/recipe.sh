#!/bin/bash
# The recipe for rooket's prepared guest image, and so the definition of what
# a VM-mode guest holds beyond the stock Fedora Cloud image. rooket runs it
# once per host, as root, in a throwaway VM booted from an overlay on the
# stock image, after copying kind, kubectl, helm and the files beside this one
# into the directory below. Every cluster's VM boots from an overlay on the
# result.
#
# The guest runs SELinux enforcing. Files are put in place with install, which
# gives each the label of where it lands; mv would keep the label of /root,
# and systemd neither loads a unit nor runs a script labelled that way.

# A step that fails fails the build, which then keeps nothing.
set -euo pipefail

bake=/root/rooket-bake

# The data disk holds the container storage and rooket's guest-side state. It
# is found by the serial the host gives it and formatted on a VM's first boot.
# nofail keeps a VM without it bootable, after the device timeout.
fstab_line='/dev/disk/by-id/virtio-rooketdata /var/lib/containers xfs defaults,nofail,x-systemd.makefs,x-systemd.device-timeout=10s 0 0'
if ! grep -qxF -- "$fstab_line" /etc/fstab; then
	printf '%s\n' "$fstab_line" >>/etc/fstab
fi
mkdir -p /var/lib/containers

# targetcli, the iSCSI initiator and LVM are what rooket's iSCSI disks need on
# any host. The guard needs nft, kind needs podman, and the data disk's first
# boot needs mkfs.xfs; the stock image may carry them, and naming them keeps
# the image from depending on that. Weak dependencies would only grow it.
dnf install -y --setopt=install_weak_deps=False \
	targetcli iscsi-initiator-utils lvm2 nftables podman xfsprogs

# The socket starts iscsid when iscsiadm first needs it.
systemctl enable iscsid.socket
# rooket logs in to its disks itself, one at a time, so that they have the same
# names after every boot. Left to it, iscsi.service logs in to all of them at
# once as soon as rooket has made their targets.
sed -i 's/^node\.startup *=.*/node.startup = manual/' /etc/iscsi/iscsid.conf
grep -qx 'node.startup = manual' /etc/iscsi/iscsid.conf

# Every kind node, and every pod in it, counts against one kernel's limits as
# one user. The stock 128 inotify instances run out with three workers and
# Ceph, and kube-proxy and the registry then fail to start.
cat >/etc/sysctl.d/90-rooket.conf <<'EOF'
fs.inotify.max_user_instances = 8192
fs.inotify.max_user_watches = 524288
EOF
# kube-proxy serves IPv6 Services through these, which nothing in a container
# can load. Without them it serves IPv4 alone, or does not start.
printf '%s\n' ip6table_filter ip6table_mangle ip6table_nat >/etc/modules-load.d/90-rooket.conf
# containerd and podman record an image as pulled without waiting for its files
# to reach the disk, and never look at them again. A VM cut off before they do
# comes back with an image of empty files, whose pods then never start. The
# stock kernel takes over 30 s to write them; this one takes a few. The nodes'
# containerd and the registry flush theirs at once.
cat >/etc/sysctl.d/91-rooket-writeback.conf <<'EOF'
vm.dirty_expire_centisecs = 100
vm.dirty_writeback_centisecs = 100
EOF

# podman keeps its networks, kind's among them, on the root disk unless told
# otherwise. The data disk holds the containers that are on them, and outlives
# a root disk made anew.
mkdir -p /etc/containers/containers.conf.d
cat >/etc/containers/containers.conf.d/90-rooket.conf <<'EOF'
[network]
network_config_dir = "/var/lib/containers/networks"
EOF

install -m 0755 "$bake/kind" "$bake/kubectl" "$bake/helm" /usr/local/bin/

install -m 0755 "$bake/rooket-guard" /usr/local/sbin/rooket-guard
install -m 0644 "$bake/rooket-guard.service" /etc/systemd/system/rooket-guard.service
systemctl enable rooket-guard.service
install -m 0644 "$bake/rooket-guard-follow.service" /etc/systemd/system/rooket-guard-follow.service
systemctl enable rooket-guard-follow.service

# rooket keeps each cluster's state, OSD disk images included, under
# ~/.local/share/rooket; in a guest that belongs on the data disk.
# rooket-state.service makes the link's target there at every boot.
install -m 0644 "$bake/rooket-state.service" /etc/systemd/system/rooket-state.service
systemctl enable rooket-state.service
mkdir -p /root/.local/share
ln -sfT /var/lib/containers/rooket-state /root/.local/share/rooket

# The repositories' metadata dnf kept would otherwise be in every VM's image.
dnf clean all

# The machine's identity goes last, so that nothing above can bring it back.
# An empty machine-id has systemd make a new one at a VM's first boot and keep
# it. A missing or "uninitialized" one would make that boot a first boot, which
# re-applies presets and can undo the units enabled above.
truncate -s 0 /etc/machine-id
# Each VM makes host keys of its own at its first boot.
rm -f /etc/ssh/ssh_host_*
# The login key reaches a VM as a systemd credential, which is written to
# authorized_keys only when that file does not exist. Left here, the build's
# key would be the only one any cluster's VM accepted.
rm -f /root/.ssh/authorized_keys

rm -rf -- "$bake"
# Hands the blocks freed above back to the host, keeping the image small.
fstrim -av || echo "rooket recipe: fstrim failed; the image is larger than it needs to be" >&2
# The host may have to force the VM off if it does not power off in time.
sync
