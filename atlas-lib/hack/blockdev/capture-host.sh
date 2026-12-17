#!/usr/bin/env bash
# SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
# SPDX-License-Identifier: Apache-2.0

# Captures what every disk of a host carries at the offsets atlas-lib/blockdev
# reads, into one archive to copy off the host and turn into fixtures.
#
# It is the field counterpart of capture-image.sh. That script makes its images
# with local tools on loop devices; this one reads disks some other system
# wrote, such as Ceph, ODF, and Rook OSDs or disks taken out of a vSAN cluster,
# because no local tool writes those. It is a separate file so that it can be
# copied onto a production host alone, and it only ever reads: it opens no
# device for writing, attaches nothing, and runs LVM with --readonly.
#
# Every disk becomes one directory in the layout capture-image.sh writes and
# testdata/images holds: head.bin.gz and tail.bin.gz (the prober's regions, 1
# MiB each by default) and manifest.json. The manifest's provenance fields are
# placeholders, to be edited by hand when a directory is adopted as a fixture.
# Next to those it keeps what a fixture does not need but a reader of one does:
#   - blkid.txt and partitions.txt, what libblkid and the kernel make of the disk
#   - part<N>-head.bin.gz, the first 3 MiB of each partition, which holds the
#     VMFS volume and filesystem headers at 1 and 2 MiB into the partition
#   - bluestore-<N>G.bin.gz, the 4 KiB at each offset where Ceph from Squid on
#     keeps a copy of the BlueStore label (1, 10, 100, and 1000 GiB)
# The archive root holds host.txt: the OS, the kernel, lsblk, and the LVM view.
#
# Disks with something mounted or swapped on are skipped unless named or
# --include-mounted is given: that is the boot disk, which is not the subject
# and whose head can hold host data. The captured regions are raw disk bytes,
# so the archive can carry data of whatever the disk belonged to; treat it as
# customer data until it has been looked at.
#
# Usage: capture-host.sh [--region <bytes>] [--include-mounted] [--output <file> | --stdout] [device ...]
#
# On OpenShift, run it on a node and stream the archive back in one step:
#   oc debug node/<node> -q --no-tty=true -- chroot /host bash -s -- --stdout < capture-host.sh > <node>.tar.gz
# --no-tty=true is what sends the script to the node: given a command, oc debug
# drops stdin unless a TTY flag is set, whatever --no-stdin says, and bash then
# runs an empty script and exits 0, which leaves an empty archive and no error.

set -euo pipefail

REGION=$((1024 * 1024)) # the prober's default region size
PART_HEAD=$((3 * 1024 * 1024))
LABEL_SIZE=4096
INCLUDE_MOUNTED=
OUTPUT=
STDOUT=

while [ $# -gt 0 ]; do
    case $1 in
    --region)
        REGION=${2:?--region needs a size in bytes}
        shift 2
        ;;
    --include-mounted)
        INCLUDE_MOUNTED=1
        shift
        ;;
    --output)
        OUTPUT=${2:?--output needs a file name}
        shift 2
        ;;
    --stdout)
        STDOUT=1
        shift
        ;;
    -h | --help)
        sed -n '5,/^set -euo/p' "$0" | sed '$d; s/^# \{0,1\}//'
        exit 0
        ;;
    --)
        shift
        break
        ;;
    -*)
        echo "unknown option $1" >&2
        exit 2
        ;;
    *) break ;;
    esac
done

# Everything but the archive goes to stderr, so that --stdout can carry it.
log() { echo "$@" >&2; }

[ "$(id -u)" -eq 0 ] || {
    log "capture-host.sh reads block devices and needs root"
    exit 1
}
for tool in lsblk blockdev dd gzip sha256sum tar; do
    command -v "$tool" >/dev/null || {
        log "$tool is missing on this host"
        exit 1
    }
done

HOST=$(hostname -s 2>/dev/null || hostname)
STAMP=$(date -u +%Y%m%dT%H%M%SZ)
NAME="blockdev-capture-$HOST-$STAMP"
WORK=$(mktemp -d /var/tmp/blockdev-capture.XXXXXX)
trap 'rm -rf "$WORK"' EXIT
OUT="$WORK/$NAME"
mkdir -p "$OUT"

# json escapes a value for a string in manifest.json. blkid escapes spaces with
# a backslash, so backslashes are doubled before quotes are escaped.
json() { printf '%s' "$1" | tr '\n\t' '  ' | sed 's/\\/\\\\/g; s/"/\\"/g'; }

# in_use reports, on stdout, the first device in the disk's tree that is
# mounted or swapped on, and nothing when there is none. lsblk walks the holders
# as well as the partitions, so a root filesystem on LVM is found on its disk.
in_use() {
    lsblk -nrpo NAME,MOUNTPOINT "$1" 2>/dev/null |
        awk 'NF > 1 { print $1 " is mounted at " $2; exit }'
}

# read_at copies count bytes at offset off of dev into a gzipped file. Direct
# I/O keeps the page cache out of it, so the bytes are what is on the disk.
read_at() {
    local dev=$1 off=$2 count=$3 out=$4
    dd if="$dev" of="$out" bs="$count" count=1 iflag=direct,skip_bytes skip="$off" status=none
    gzip -9 -f "$out"
}

capture() {
    local dev=$1 kname size lbs pbs dir probe part n pos
    kname=$(basename "$dev")
    dir="$OUT/$HOST-$kname"
    mkdir -p "$dir"

    blockdev --flushbufs "$dev" 2>/dev/null || true
    size=$(blockdev --getsize64 "$dev")
    lbs=$(blockdev --getss "$dev")
    pbs=$(blockdev --getpbsz "$dev")

    # A device smaller than one region is read whole, and its tail is the same
    # bytes again. Between one and two regions the two overlap, as they do in
    # capture-image.sh.
    local region=$REGION
    [ "$size" -lt "$region" ] && region=$size
    dd if="$dev" of="$dir/head.bin" bs="$region" count=1 iflag=direct status=none
    dd if="$dev" of="$dir/tail.bin" bs="$region" count=1 iflag=direct,skip_bytes \
        skip=$((size - region)) status=none
    local head_sum tail_sum
    head_sum=$(sha256sum <"$dir/head.bin" | cut -d' ' -f1)
    tail_sum=$(sha256sum <"$dir/tail.bin" | cut -d' ' -f1)
    gzip -9 -f "$dir/head.bin" "$dir/tail.bin"

    probe=$(blkid -p -o export "$dev" 2>/dev/null | tr '\n' ' ' | sed 's/ *$//' || true)
    {
        echo "# blkid -p -o export, the disk and then each partition"
        for part in $(lsblk -nrpo NAME "$dev"); do
            echo "## $part"
            blkid -p -o export "$part" 2>&1 || true
        done
    } >"$dir/blkid.txt"

    {
        echo "# lsblk"
        lsblk -b -o NAME,KNAME,TYPE,SIZE,LOG-SEC,PHY-SEC,PTTYPE,PARTTYPE,PARTTYPENAME,PARTLABEL,FSTYPE,MODEL,SERIAL "$dev" 2>/dev/null ||
            lsblk -b -o NAME,KNAME,TYPE,SIZE,LOG-SEC,PHY-SEC,PTTYPE,PARTTYPE,PARTLABEL,FSTYPE,MODEL "$dev"
        if command -v sgdisk >/dev/null; then
            echo
            echo "# sgdisk -p"
            sgdisk -p "$dev" 2>&1 || true
        fi
    } >"$dir/partitions.txt"

    # Each partition's head, far enough in to reach the VMFS headers.
    n=0
    for part in $(lsblk -nrpo NAME,TYPE "$dev" | awk '$2 == "part" { print $1 }'); do
        n=$(cat "/sys/class/block/$(basename "$part")/partition" 2>/dev/null || echo $((n + 1)))
        local psize count
        psize=$(blockdev --getsize64 "$part")
        count=$PART_HEAD
        [ "$psize" -lt "$count" ] && count=$psize
        read_at "$part" 0 "$count" "$dir/part$n-head.bin"
    done

    # The offsets of the BlueStore label copies, where the disk reaches them.
    for pos in 1 10 100 1000; do
        local off=$((pos * 1024 * 1024 * 1024))
        [ $((off + LABEL_SIZE)) -le "$size" ] || continue
        read_at "$dev" "$off" "$LABEL_SIZE" "$dir/bluestore-${pos}G.bin"
    done

    cat >"$dir/manifest.json" <<EOF
{
  "name": "$HOST-$kname",
  "tool": "(unknown: captured from a device in service)",
  "tool_version": "unknown",
  "command": "(not reproducible locally: this device was read, not written)",
  "device_size": $size,
  "logical_block_size": $lbs,
  "physical_block_size": $pbs,
  "region_size": $region,
  "captured": "$(date -u +%Y-%m-%dT%H:%M:%SZ)",
  "captured_on": "$(json "$( (. /etc/os-release && echo "$PRETTY_NAME") 2>/dev/null)"), kernel $(uname -r)",
  "blkid": "$(json "$probe")",
  "head_sha256": "$head_sum",
  "tail_sha256": "$tail_sum",
  "filled": false,
  "note": "captured by capture-host.sh from $(json "$dev") on $(json "$HOST")"
}
EOF
    log "$(printf '  %-12s %14s bytes  %s' "$kname" "$size" "${probe:-no signature blkid knows}")"
}

# The host's own view, once: what the disks are, and what LVM says about them.
{
    echo "# $NAME"
    (. /etc/os-release && echo "$PRETTY_NAME") 2>/dev/null || true
    uname -a
    echo
    echo "# lsblk"
    lsblk -b -o NAME,KNAME,TYPE,SIZE,LOG-SEC,PHY-SEC,PTTYPE,PARTTYPE,FSTYPE,MOUNTPOINT,MODEL,SERIAL,TRAN 2>&1 || true
    if command -v pvs >/dev/null; then
        echo
        echo "# pvs --readonly"
        pvs --readonly -o pv_name,vg_name,pv_size,pv_tags 2>&1 || true
        echo
        echo "# lvs --readonly"
        lvs --readonly -o lv_name,vg_name,lv_size,lv_tags,devices 2>&1 || true
    fi
} >"$OUT/host.txt"

if [ $# -gt 0 ]; then
    DEVICES=("$@")
else
    mapfile -t DEVICES < <(lsblk -dnrpo NAME,TYPE | awk '$2 == "disk" { print $1 }')
fi

log "capturing ${#DEVICES[@]} device(s) on $HOST"
for dev in "${DEVICES[@]}"; do
    if [ ! -b "$dev" ]; then
        log "  $dev is not a block device, skipped"
        continue
    fi
    # A device named on the command line is captured whatever is on it.
    if [ $# -eq 0 ] && [ -z "$INCLUDE_MOUNTED" ]; then
        busy=$(in_use "$dev")
        if [ -n "$busy" ]; then
            log "  $(basename "$dev") skipped: $busy (--include-mounted captures it)"
            continue
        fi
    fi
    capture "$dev" || log "  $(basename "$dev") failed, continuing with the rest"
done

if [ -n "$STDOUT" ]; then
    tar -C "$WORK" -czf - "$NAME"
    log "archive written to stdout"
else
    ARCHIVE=${OUTPUT:-/var/tmp/$NAME.tar.gz}
    tar -C "$WORK" -czf "$ARCHIVE" "$NAME"
    log "archive: $ARCHIVE ($(du -h "$ARCHIVE" | cut -f1))"
fi
