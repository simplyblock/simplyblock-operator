#!/usr/bin/env bash
# SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
# SPDX-License-Identifier: Apache-2.0

# Releases disks that a removed ODF, Rook, or Ceph cluster left as raw BlueStore
# OSDs, so that discovery reads them as blank and proposes them.
#
# It lives beside capture-host.sh because it is that script's counterpart: one
# reads what another storage system left on a host's disks, and this one clears
# the one such format discovery refuses without the enablePartitionedDevices
# override. It is one self-contained file so that it can be streamed onto a node.
#
# A disk is a target only when every condition holds:
#   - it is a whole disk (lsblk TYPE disk), larger than --min-size (3 TB by
#     default, which selects the 3.84 TB and 15.36 TB data drives and never the
#     boot drive),
#   - its first bytes are a BlueStore label ("bluestore block device" and a
#     newline, then the OSD UUID), which is the layout of every ODF and Rook OSD,
#   - it has no partitions, no holders (device-mapper, md), and no mount,
#   - no process holds it open, which is what a running OSD does.
# Any other disk is reported and left alone.
#
# The default is a dry run that only reports. --apply wipes each target:
#   1. wipefs --all, which opens the disk exclusively and so fails on a disk the
#      kernel or a process still uses,
#   2. zeroes the first 4 KiB, which holds the label. Discovery decides blank on
#      that block, and nothing after it in a BlueStore head is a signature.
# The copies of the label Ceph from Squid on keeps at 1, 10, 100, and 1000 GiB
# are left, so a Ceph tool can still find the OSD. simplyblock overwrites them
# when it takes the disk. Without the label at 0 the OSD cannot start. Remove the OSD from Ceph first, or make sure the ODF
# StorageCluster that owned it is gone. A Local Storage Operator PV that still
# points at the disk is reported, and it should be deleted too, or LSO hands the
# disk to the next claim.
#
# Usage: release-bluestore.sh [--apply] [--min-size <bytes>]
#
# On OpenShift, run it on every node, a dry run first:
#   for n in $(oc get nodes -l node-role.kubernetes.io/worker -o name); do
#     oc debug "$n" -q --no-tty=true -- chroot /host bash -s -- < release-bluestore.sh
#   done
# then again with "bash -s -- --apply".
# --no-tty=true is what sends the script to the node: given a command, oc debug
# drops stdin unless a TTY flag is set, whatever --no-stdin says, and bash then
# runs an empty script and exits 0 without a word.

set -euo pipefail

APPLY=0
MIN_SIZE=3000000000000 # 3 TB, decimal like the drives' own labels
MAGIC='bluestore block device'

while (($#)); do
	case "$1" in
	--apply) APPLY=1 ;;
	--min-size)
		MIN_SIZE="${2:?--min-size needs a byte count}"
		shift
		;;
	-h | --help)
		sed -n '/^# Usage/,/^$/p' "$0" | sed 's/^# \{0,1\}//'
		exit 0
		;;
	*)
		echo "unknown argument: $1" >&2
		exit 2
		;;
	esac
	shift
done

if ((EUID != 0)); then
	echo "release-bluestore.sh must run as root" >&2
	exit 1
fi

host=$(hostname)
mode=$([[ $APPLY == 1 ]] && echo apply || echo dry-run)
echo "== $host ($mode, targets larger than $MIN_SIZE bytes)"

# openers prints the PIDs that hold the device, or one of its partitions, open.
openers() {
	local dev=$1 fd target
	for fd in /proc/[0-9]*/fd/*; do
		target=$(readlink "$fd" 2>/dev/null) || continue
		if [[ $target == "$dev" || $target == "$dev"p[0-9]* ]]; then
			fd=${fd#/proc/}
			echo "${fd%%/*}"
		fi
	done | sort -u | tr '\n' ' '
}

# lso_links prints the Local Storage Operator symlinks that resolve to the device.
lso_links() {
	local dev=$1 link
	[[ -d /mnt/local-storage ]] || return 0
	for link in /mnt/local-storage/*/*; do
		[[ -L $link && $(readlink -f "$link") == "$dev" ]] && echo -n "$link "
	done
	return 0
}

# bluestore_osd prints the OSD UUID when the device starts with a BlueStore
# label, and fails otherwise.
bluestore_osd() {
	local dev=$1 head
	head=$(dd if="$dev" bs=4096 count=1 iflag=direct status=none | head -c 60 | tr -c '[:print:]\n' '.')
	[[ ${head:0:23} == "$MAGIC"$'\n' ]] || return 1
	echo "${head:23:36}"
}

released=0
targets=0
while read -r name type; do
	[[ $type == disk ]] || continue
	dev=/dev/$name
	size=$(($(cat "/sys/block/$name/size") * 512))
	if ((size <= MIN_SIZE)); then
		echo "skip   $dev: $((size / 1000000000)) GB is not larger than the minimum"
		continue
	fi
	if ! osd=$(bluestore_osd "$dev"); then
		echo "skip   $dev: no BlueStore label at offset 0"
		continue
	fi

	why=()
	parts=$(lsblk -nro NAME "$dev" | tail -n +2 | tr '\n' ' ')
	[[ -n $parts ]] && why+=("has partitions or children: $parts")
	holders=$(ls "/sys/block/$name/holders")
	[[ -n $holders ]] && why+=("held by: $holders")
	# PID 1's table, because a debug pod has its own mount namespace.
	mounts=$(awk -v d="$dev" '$1 == d { printf "%s ", $2 }' /proc/1/mounts)
	[[ -n $mounts ]] && why+=("mounted at: $mounts")
	pids=$(openers "$dev")
	[[ -n $pids ]] && why+=("open by PIDs: $pids")
	if ((${#why[@]})); then
		echo "keep   $dev: BlueStore OSD $osd is in use: ${why[*]}"
		continue
	fi

	targets=$((targets + 1))
	links=$(lso_links "$dev")
	echo "target $dev: $((size / 1000000000)) GB, BlueStore OSD $osd${links:+, Local Storage Operator links: $links}"
	[[ $APPLY == 1 ]] || continue

	wipefs --all --quiet "$dev"
	dd if=/dev/zero of="$dev" bs=4096 count=1 oflag=direct,dsync status=none
	if bluestore_osd "$dev" >/dev/null; then
		echo "FAILED $dev: the BlueStore label is still there" >&2
		exit 1
	fi
	released=$((released + 1))
	echo "freed  $dev"
done < <(lsblk -dnro NAME,TYPE)

if [[ $APPLY == 1 ]]; then
	echo "== $host: released $released of $targets disk(s)"
else
	echo "== $host: $targets disk(s) would be released; run again with --apply"
fi
