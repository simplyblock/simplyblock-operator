#!/usr/bin/env bash
# SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
# SPDX-License-Identifier: Apache-2.0

# Creates, prepares, and removes an OpenShift cluster on AWS for the
# certification runs of ../level1, ../level2, and ../level3: an
# installer-provisioned cluster on metal workers, OpenShift Virtualization on
# it, and simplyblock installed through OLM from Red Hat's certified catalog, or
# from this checkout's Helm chart.
#
# Every step is a separate command, so a CI job can run them in order and a
# person can resume after a failure:
#
#   ./cluster.sh create               download the tools, render the config, install OpenShift
#   ./cluster.sh wait                 wait for an install that timed out to finish
#   ./cluster.sh install-virt         OpenShift Virtualization from the Red Hat catalog
#   ./cluster.sh install-simplyblock  simplyblock, the certified operator from the marketplace or this checkout's chart
#   ./cluster.sh uninstall-simplyblock  remove simplyblock and its storage cluster, for a rebuild
#   ./cluster.sh status               the cluster's version, nodes, and operators
#   ./cluster.sh kubeconfig           print the path of the cluster's kubeconfig
#   ./cluster.sh destroy              remove the cluster and everything the installer created
#
# Every step logs to logs/<CLUSTER_NAME>/<step>-<UTC time>.log next to this
# script, and the steps that run openshift-install also keep its debug log there
# (openshift-install-<UTC time>.log). The logs outlive destroy, and the
# kubeadmin password the installer prints is redacted in them.
#
# State lives in clusters/<CLUSTER_NAME>/ next to this script: the installer's
# directory (with auth/kubeconfig and the metadata destroy needs) and a copy of
# the configuration without the pull secret. Losing that directory strands the
# cluster's AWS resources, so it is kept until destroy has run. The tools are
# downloaded once per OpenShift version, into bin/<version>/.
#
# AWS credentials come from the environment or ~/.aws, as for the AWS CLI. The
# Route 53 public zone of BASE_DOMAIN has to exist in the account, and the
# parent domain has to delegate to it: the installer reaches the new cluster's
# API by its public name, so a zone nobody delegates to ends the install at
# "no such host".
#
# Environment:
#   PULL_SECRET_FILE        Red Hat pull secret, JSON (required by create)
#   CLUSTER_NAME            default sb-cert
#   OCP_VERSION             a release (4.20.26, 5.0.1) or a channel (stable-4.22); default stable-4.22
#   BASE_DOMAIN             default api.ocp.cert.simplyblock.ai
#   REGION, ZONE            default us-east-1, us-east-1a
#   CONTROL_PLANE_TYPE      default m6i.4xlarge; the simplyblock control plane runs there
#                           too, and Level 3 asks for 8 vCPU and 32 GB
#   CONTROL_PLANE_REPLICAS  default 3
#   DEVICE_CLASS            nvme or lblk (default nvme), the storage devices of the cluster. nvme takes
#                           the metal workers' instance-store drives. lblk takes EBS volumes as Linux
#                           block devices, so the workers can be ordinary virtual machines: for
#                           testing, not for a submission, as Levels 2 and 3 need metal workers.
#                           create records it, and the later steps read it back
#   DATA_DISK_COUNT         lblk only: EBS data volumes per worker, 2 to 8 (default 2)
#   DATA_DISK_SIZE          lblk only: the size of each in GiB (default 200). Discovery takes disks of
#                           exactly this size, so it has to differ from the other EBS volumes a
#                           worker may hold
#   WORKER_TYPE             default c6id.metal (64 cores, 256 GB, 4 NVMe drives); m6id.metal has 512 GB.
#                           With DEVICE_CLASS=lblk, default m6i.4xlarge (16 vCPUs, 64 GB)
#   WORKER_REPLICAS         default 3
#   WORKER_OS               rhel9 or rhel10, the RHCOS stream of the workers (default rhel9); a full
#                           certification runs every level on both. The control plane stays on rhel9
#   DISABLE_THP             true turns transparent huge pages off on the workers (default: true on
#                           rhel9, false on rhel10)
#   DISABLE_SMT             true boots the workers with nosmt, one thread per core (default false);
#                           EC2 takes no CPU options for metal instances, so the kernel does it
#   SSH_KEY_FILE            public key for the nodes (default ~/.ssh/id_ed25519.pub)
#   OWNER                   the owner tag on every AWS resource (default $USER)
#   EXPIRES                 the expiry tag, a date (default three days from now); nothing acts on it
#   VIRT_CHANNEL            OpenShift Virtualization channel (default stable)
#   INSTALL_METHOD          olm or helm (default olm). olm installs the certified operator from the
#                           marketplace, which a submission needs; helm installs this checkout's chart
#   OLM_SOURCE              the CatalogSource in openshift-marketplace (default certified-operators)
#   OLM_CHANNEL             the package's channel (default: the package's default channel)
#   SIMPLYBLOCK_VERSION     the release to install through OLM, such as 26.4.0-beta7 (default: the
#                           channel's newest). OLM installs exactly it and no later one
#   OPERATOR_IMAGE          helm only: the operator image (default: the branch build of this checkout)
#   SIMPLYBLOCK_IMAGE       the control plane image (default: the release's own for olm,
#                           public.ecr.aws/simply-block/simplyblock:main for helm)
#   APPROVE_DRAFT           true approves the discovery draft and waits for an active
#                           storage cluster; false stops at the draft for a review (default true)
#   STORAGE_WAIT            seconds to wait for the storage cluster to go active (default 7200)
#   MAX_SUBSYSTEM_COUNT     NVMe-oF subsystems, so volumes, per storage node, set in the draft
#                           (default 128: the 260 volumes of the LUN stress test on three nodes)
#   MAX_ATTACHED_VOLUMES_PER_WORKER
#                           simplyblock volumes one worker may have attached, the
#                           SimplyblockDriver's maxAttachedVolumesPerWorker (default 256:
#                           Level 1 declares volume limits and attaches that many to one pod)
#   STORAGE_SOCKETS         the NUMA sockets that run a storage node, one each, comma-separated,
#                           or all (default all: on a c6id.metal two nodes per worker, each
#                           with its socket's two drives; the draft proposes socket 0 alone).
#                           nvme only: an lblk worker runs one storage node
#   VCPUS_PER_STORAGE_NODE  vCPUs SPDK gets per storage node (default 12; the draft's 6 per
#                           worker held Level 3's latency test to about 35,000 IOPS per worker).
#                           With DEVICE_CLASS=lblk, default 4, the operator's minimum
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REPO_ROOT="$(git -C "$SCRIPT_DIR" rev-parse --show-toplevel)"

CLUSTER_NAME="${CLUSTER_NAME:-sb-cert}"
STATE_DIR="$SCRIPT_DIR/clusters/$CLUSTER_NAME"

# The storage devices create gave the workers, as "<class> <disks> <GiB>". The
# later steps have to use the same ones: an EBS volume is an NVMe controller to
# the worker, so an nvme discovery run on an lblk cluster would look at them too.
# A cluster made before the file existed is an nvme one.
recorded_class="" recorded_count="" recorded_size=""
if [[ -r "$STATE_DIR/device-class" ]]; then
  read -r recorded_class recorded_count recorded_size <"$STATE_DIR/device-class"
fi
DEVICE_CLASS="${DEVICE_CLASS:-${recorded_class:-nvme}}"
DATA_DISK_COUNT="${DATA_DISK_COUNT:-${recorded_count:-2}}"
DATA_DISK_SIZE="${DATA_DISK_SIZE:-${recorded_size:-200}}"
if [[ "$DEVICE_CLASS" == lblk ]]; then
  WORKER_TYPE="${WORKER_TYPE:-m6i.4xlarge}"
  VCPUS_PER_STORAGE_NODE="${VCPUS_PER_STORAGE_NODE:-4}"
fi

OCP_VERSION="${OCP_VERSION:-stable-4.22}"
BASE_DOMAIN="${BASE_DOMAIN:-api.ocp.cert.simplyblock.ai}"
REGION="${REGION:-us-east-1}"
ZONE="${ZONE:-us-east-1a}"
CONTROL_PLANE_TYPE="${CONTROL_PLANE_TYPE:-m6i.4xlarge}"
CONTROL_PLANE_REPLICAS="${CONTROL_PLANE_REPLICAS:-3}"
WORKER_TYPE="${WORKER_TYPE:-c6id.metal}"
WORKER_REPLICAS="${WORKER_REPLICAS:-3}"
WORKER_OS="${WORKER_OS:-rhel9}"
SSH_KEY_FILE="${SSH_KEY_FILE:-$HOME/.ssh/id_ed25519.pub}"
OWNER="${OWNER:-${USER:-unknown}}"
VIRT_CHANNEL="${VIRT_CHANNEL:-stable}"
APPROVE_DRAFT="${APPROVE_DRAFT:-true}"
STORAGE_WAIT="${STORAGE_WAIT:-7200}"
MAX_SUBSYSTEM_COUNT="${MAX_SUBSYSTEM_COUNT:-128}"
MAX_ATTACHED_VOLUMES_PER_WORKER="${MAX_ATTACHED_VOLUMES_PER_WORKER:-256}"
STORAGE_SOCKETS="${STORAGE_SOCKETS:-all}"
VCPUS_PER_STORAGE_NODE="${VCPUS_PER_STORAGE_NODE:-12}"
INSTALL_METHOD="${INSTALL_METHOD:-olm}"
OLM_SOURCE="${OLM_SOURCE:-certified-operators}"
OLM_PACKAGE=simplyblock-operator

INSTALL_DIR="$STATE_DIR/install"
KUBECONFIG_PATH="$INSTALL_DIR/auth/kubeconfig"
LOG_DIR="$SCRIPT_DIR/logs/$CLUSTER_NAME"
POLL_SECONDS=20

die() {
  echo "$*" >&2
  exit 1
}

# The tools of the cluster's OpenShift version. A channel resolves to a release
# when it is downloaded, and the release is recorded so later steps use the
# same binaries.
tools_dir() {
  local version="$OCP_VERSION"
  [[ -r "$STATE_DIR/ocp-version" ]] && version="$(cat "$STATE_DIR/ocp-version")"
  echo "$SCRIPT_DIR/bin/$version"
}

download_tools() {
  local suffix base file_version tool archive tmp release
  case "$(uname -s)-$(uname -m)" in
    Darwin-arm64) suffix=mac-arm64 ;;
    Darwin-x86_64) suffix=mac ;;
    Linux-x86_64) suffix=linux ;;
    Linux-aarch64) suffix=linux-arm64 ;;
    *) die "unsupported platform $(uname -s)-$(uname -m)" ;;
  esac
  base="https://mirror.openshift.com/pub/openshift-v4/clients/ocp/$OCP_VERSION"
  # A channel directory names its archives without a version, a release
  # directory with one.
  file_version="-$OCP_VERSION"
  [[ "$OCP_VERSION" == stable-* || "$OCP_VERSION" == fast-* || "$OCP_VERSION" == candidate-* ]] && file_version=""

  tmp="$(mktemp -d)"
  for tool in openshift-install openshift-client; do
    archive="$tool-$suffix$file_version.tar.gz"
    echo "downloading $base/$archive"
    curl -fsSL "$base/$archive" | tar -xz -C "$tmp"
  done
  # The first line is "<path of the binary> <release>".
  release="$("$tmp/openshift-install" version | awk 'NR == 1 {print $2}')"
  if [[ -z "$release" ]]; then
    rm -rf "$tmp"
    die "could not read the release of the downloaded openshift-install"
  fi
  mkdir -p "$SCRIPT_DIR/bin/$release"
  mv "$tmp/openshift-install" "$tmp/oc" "$SCRIPT_DIR/bin/$release/"
  rm -rf "$tmp"
  mkdir -p "$STATE_DIR"
  echo "$release" >"$STATE_DIR/ocp-version"
  echo "OpenShift $release"
}

# The installer prints the kubeadmin password at the end of an install; the
# password stays in auth/kubeadmin-password and out of the logs.
redact() {
  perl -pe 'BEGIN { $| = 1 } s/(password:?\s*\\?"?)[^\s"\\]+/$1(redacted)/gi'
}

# Sends the rest of the step's output to a log file as well as the terminal.
start_log() {
  local log
  mkdir -p "$LOG_DIR"
  log="$LOG_DIR/$1-$(date -u +%Y%m%dT%H%M%SZ).log"
  exec > >(redact | tee -a "$log") 2>&1
  echo "log: $log"
}

# Copies openshift-install's own log, which is at debug level and far more
# detailed than its terminal output, next to the step logs.
keep_installer_log() {
  local src="$INSTALL_DIR/.openshift_install.log"
  [[ -r "$src" ]] || return 0
  mkdir -p "$LOG_DIR"
  redact <"$src" >"$LOG_DIR/openshift-install-$(date -u +%Y%m%dT%H%M%SZ).log"
}

installer() { "$(tools_dir)/openshift-install" "$@"; }
oc_() { KUBECONFIG="$KUBECONFIG_PATH" "$(tools_dir)/oc" "$@"; }

require_cluster() {
  [[ -r "$KUBECONFIG_PATH" ]] || die "no cluster $CLUSTER_NAME: $KUBECONFIG_PATH does not exist (run create first)"
}

# Writes install-config.yaml with the pull secret, which openshift-install
# consumes (deletes) when it creates the manifests, and a copy without it for
# the record. Neither secret is passed on a command line.
render_config() {
  : "${PULL_SECRET_FILE:?set PULL_SECRET_FILE to the Red Hat pull secret (JSON)}"
  [[ -r "$SSH_KEY_FILE" ]] || die "SSH_KEY_FILE $SSH_KEY_FILE is not readable"
  local expires="${EXPIRES:-}"
  if [[ -z "$expires" ]]; then
    expires="$(date -u -v+3d +%Y-%m-%d 2>/dev/null || date -u -d '+3 days' +%Y-%m-%d)"
  fi
  mkdir -p "$INSTALL_DIR"
  (
    umask 077
    TEMPLATE="$SCRIPT_DIR/install-config.template.yaml" OUT_DIR="$INSTALL_DIR" RECORD="$STATE_DIR/install-config.public.yaml" \
      PULL_SECRET_FILE="$PULL_SECRET_FILE" SSH_KEY_FILE="$SSH_KEY_FILE" \
      CLUSTER_NAME="$CLUSTER_NAME" BASE_DOMAIN="$BASE_DOMAIN" REGION="$REGION" ZONE="$ZONE" \
      CONTROL_PLANE_TYPE="$CONTROL_PLANE_TYPE" CONTROL_PLANE_REPLICAS="$CONTROL_PLANE_REPLICAS" \
      WORKER_TYPE="$WORKER_TYPE" WORKER_REPLICAS="$WORKER_REPLICAS" OWNER="$OWNER" EXPIRES="$expires" \
      OS_IMAGE_STREAM="$(os_image_stream)" \
      python3 -I - <<'EOF'
import json, os, sys
env = os.environ
try:
    secret = json.load(open(env["PULL_SECRET_FILE"]))
except (OSError, ValueError) as e:
    sys.exit(f"the pull secret is not readable JSON: {e.__class__.__name__}")
auths = secret.get("auths", {})
missing = [r for r in ("registry.redhat.io", "quay.io") if r not in auths]
if missing:
    sys.exit("the pull secret has no credentials for " + ", ".join(missing))
t = open(env["TEMPLATE"]).read()
if not env["OS_IMAGE_STREAM"]:
    # OpenShift 4.x: the field is behind a feature gate; the line and its
    # comment go.
    lines = t.splitlines(keepends=True)
    i = next(n for n, l in enumerate(lines) if l.startswith("osImageStream:"))
    j = i
    while j > 0 and lines[j - 1].startswith("#"):
        j -= 1
    t = "".join(lines[:j] + lines[i + 1:])
for key in ("CLUSTER_NAME", "BASE_DOMAIN", "REGION", "ZONE", "CONTROL_PLANE_TYPE", "CONTROL_PLANE_REPLICAS",
            "WORKER_TYPE", "WORKER_REPLICAS", "OWNER", "EXPIRES", "OS_IMAGE_STREAM"):
    t = t.replace(f"__{key}__", env[key])
t = t.replace("__SSH_KEY__", open(env["SSH_KEY_FILE"]).read().strip())
open(env["RECORD"], "w").write(t.replace("__PULL_SECRET__", "(not recorded)"))
open(os.path.join(env["OUT_DIR"], "install-config.yaml"), "w").write(
    t.replace("__PULL_SECRET__", json.dumps(secret, separators=(",", ":"))))
EOF
  )
}

# Refuses a base domain that public DNS does not delegate. Route 53 answers for
# a zone only through the name servers the parent's NS records name, and the
# installer finds out an hour later, as "no such host" for the API.
check_delegation() {
  if ! command -v dig >/dev/null; then
    echo "dig is not on PATH; not checking that $BASE_DOMAIN is delegated" >&2
    return 0
  fi
  [[ -n "$(dig +short NS "$BASE_DOMAIN" @1.1.1.1)" ]] ||
    die "public DNS resolves no NS records for $BASE_DOMAIN: the parent has to delegate it," \
      "and its Route 53 zone has to exist on the name servers the delegation names"
}

# Crash dumps on every worker, written into the install manifests so the
# workers boot with them and no MachineConfig rollout is needed later. A kernel
# panic on a storage node (kernel-panic-usercopy-2026-11-27.md in the report)
# otherwise leaves nothing to analyze, and kdump also reboots the worker where a
# panic would leave it hung.
add_kdump_manifest() {
  cat >"$INSTALL_DIR/openshift/99-worker-kdump.yaml" <<'EOF'
apiVersion: machineconfiguration.openshift.io/v1
kind: MachineConfig
metadata:
  name: 99-worker-kdump
  labels:
    machineconfiguration.openshift.io/role: worker
spec:
  config:
    ignition:
      version: 3.2.0
    systemd:
      units:
      - name: kdump.service
        enabled: true
  kernelArguments:
  - crashkernel=1G-4G:192M,4G-64G:256M,64G-:512M
EOF
}

# The RHCOS 10 node image of the release being installed. The release payload
# carries it beside the default RHCOS 9 image as rhel-coreos-10 (OpenShift 4.22
# and 5.0); a release without it cannot run rhel10 workers.
# os_image_stream prints the install config's osImageStream for WORKER_OS on
# OpenShift 5 and later, and nothing on 4.x, where the field is behind the
# OSStreams feature gate. On 5.x it is how the stream is chosen: it picks the
# boot image too. A worker booted from the RHCOS 10 boot image and rebased onto
# RHCOS 9 on its first boot does not come up (D-Bus fails under the /etc
# Ignition wrote for RHEL 10, so NetworkManager never starts; OpenShift 5.0.6,
# 2026-12-18).
os_image_stream() {
  local version="$OCP_VERSION" major
  [[ -r "$STATE_DIR/ocp-version" ]] && version="$(cat "$STATE_DIR/ocp-version")"
  # A release (5.0.6) or a channel (stable-5.0).
  major="${version##*-}"
  major="${major%%.*}"
  [[ "$major" =~ ^[0-9]+$ ]] || die "cannot tell the OpenShift major version of $version"
  ((major >= 5)) && echo "rhel-${WORKER_OS#rhel}"
  return 0
}

worker_os_image() {
  local release_image tag image class want
  release_image="$(installer version | awk '/^release image/ {print $3}')"
  [[ -n "$release_image" ]] || die "could not read the release image of openshift-install"
  case "$WORKER_OS" in
    rhel10) want=rhel-10 ;;
    rhel9) want=rhel-9 ;;
  esac
  # A stream's own tag where the payload has one, else the default stream,
  # which is RHCOS 9 on 4.22 and on 5.0 alike, but only when its stream class
  # says so: the default is not the same on every release.
  for tag in "rhel-coreos-${want#rhel-}" rhel-coreos; do
    image="$("$(tools_dir)/oc" adm release info "$release_image" --image-for="$tag" -a "$PULL_SECRET_FILE" 2>/dev/null)" ||
      continue
    class="$("$(tools_dir)/oc" image info --filter-by-os=linux/amd64 -a "$PULL_SECRET_FILE" -o json "$image" |
      python3 -I -c 'import json, sys; print(json.load(sys.stdin)["config"]["config"]["Labels"].get("io.openshift.os.streamclass", ""))')"
    if [[ "$class" == "$want" ]]; then
      echo "$image"
      return 0
    fi
  done
  die "release $(cat "$STATE_DIR/ocp-version") has no $want RHCOS image for WORKER_OS=$WORKER_OS"
}

# The workers' operating system, written into the install manifests so the
# workers boot into it and need no MachineConfig rollout later. Custom pools
# such as simplyblock's storage pool inherit every worker MachineConfig.
#
# Both set osImageURL to the release's RHCOS image of that stream, and each
# worker rebases onto it on its first boot. The default stream differs between
# releases (OpenShift 5.0 names RHCOS 10.2 its machine OS, 4.22 RHCOS 9.8), so
# a worker OS left to the default would follow the release, not WORKER_OS.
#
# Transparent huge pages are off on rhel9. The RHEL 9 nvme_tcp driver sends a
# multi-page buffer with one kernel_sendpage() call; over loopback, a fragment
# that spans two adjacent huge pages reaches a user-space receiver, and hardened
# usercopy panics the kernel (kernel-panic-usercopy-2026-11-27.md in the report).
# A worker whose CSI initiator connects to its own SPDK target is that case. The
# kernel fix is submitted to Red Hat; until RHCOS 9 carries it, rhel9 workers
# run without THP, as the lab's workers do. SPDK takes its memory from hugetlbfs
# and does not use THP.
add_worker_os_manifests() {
  local image="$1"
  if [[ -n "$image" ]]; then
    cat >"$INSTALL_DIR/openshift/99-worker-os-image.yaml" <<EOF
apiVersion: machineconfiguration.openshift.io/v1
kind: MachineConfig
metadata:
  name: 99-worker-os-image
  labels:
    machineconfiguration.openshift.io/role: worker
spec:
  osImageURL: $image
EOF
  fi
  # SPDK busy-polls a reactor on every CPU it is given, and the CPU manager
  # gives it both threads of each core, so two spinning reactors share one
  # core's execution units. nosmt makes every CPU a whole core, at the price of
  # half the CPUs for everything else on the worker.
  if [[ "$DISABLE_SMT" == "true" ]]; then
    cat >"$INSTALL_DIR/openshift/99-worker-nosmt.yaml" <<'EOF'
apiVersion: machineconfiguration.openshift.io/v1
kind: MachineConfig
metadata:
  name: 99-worker-nosmt
  labels:
    machineconfiguration.openshift.io/role: worker
spec:
  kernelArguments:
  - nosmt=force
EOF
  fi
  if [[ "$DISABLE_THP" == "true" ]]; then
    cat >"$INSTALL_DIR/openshift/99-worker-disable-thp.yaml" <<'EOF'
apiVersion: machineconfiguration.openshift.io/v1
kind: MachineConfig
metadata:
  name: 99-worker-disable-thp
  labels:
    machineconfiguration.openshift.io/role: worker
spec:
  kernelArguments:
  - transparent_hugepage=never
EOF
  fi
}

check_device_class() {
  case "$DEVICE_CLASS" in
    nvme) return 0 ;;
    lblk) ;;
    *) die "DEVICE_CLASS is nvme or lblk, not $DEVICE_CLASS" ;;
  esac
  [[ "$DATA_DISK_COUNT" =~ ^[2-8]$ ]] || die "DATA_DISK_COUNT is 2 to 8, not $DATA_DISK_COUNT"
  [[ "$DATA_DISK_SIZE" =~ ^[1-9][0-9]*$ ]] || die "DATA_DISK_SIZE is a number of GiB, not $DATA_DISK_SIZE"
}

# Refuses settings that differ from the ones the cluster was created with.
check_recorded_device_class() {
  local wanted="$DEVICE_CLASS" recorded="${recorded_class:-nvme}"
  check_device_class
  if [[ "$DEVICE_CLASS" == lblk && "$recorded" == lblk ]]; then
    wanted="lblk $DATA_DISK_COUNT $DATA_DISK_SIZE"
    recorded="lblk $recorded_count $recorded_size"
  fi
  [[ "$wanted" == "$recorded" ]] ||
    die "cluster $CLUSTER_NAME was created with storage devices \"$recorded\", not \"$wanted\"" \
      "(DEVICE_CLASS, DATA_DISK_COUNT, DATA_DISK_SIZE)"
}

# The EBS data volumes of an lblk cluster, added to the worker MachineSets
# beside the root volume, which is the entry without a deviceName. The Machine
# API deletes them with the instance, so destroy leaves none behind.
add_data_disks() {
  DATA_DISK_COUNT="$DATA_DISK_COUNT" DATA_DISK_SIZE="$DATA_DISK_SIZE" \
    python3 -I - "$INSTALL_DIR"/openshift/99_openshift-cluster-api_worker-machineset-*.yaml <<'EOF'
import os, re, sys
count, size = int(os.environ["DATA_DISK_COUNT"]), int(os.environ["DATA_DISK_SIZE"])
for path in sys.argv[1:]:
    try:
        text = open(path).read()
    except OSError as e:
        sys.exit(f"no worker MachineSet to add the data disks to: {e}")
    # The list's own indentation is that of its first entry.
    found = re.findall(r"^ *blockDevices:\n( *)- ", text, re.M)
    if len(found) != 1:
        sys.exit(f"{path} has {len(found)} blockDevices lists, expected 1")
    pad = found[0]
    disks = "".join(
        f"{pad}- deviceName: /dev/xvd{chr(ord('b') + i)}\n"
        f"{pad}  ebs:\n"
        f"{pad}    encrypted: true\n"
        f"{pad}    kmsKey:\n"
        f'{pad}      arn: ""\n'
        f"{pad}    volumeSize: {size}\n"
        f"{pad}    volumeType: gp3\n"
        for i in range(count))
    text = re.sub(r"^( *blockDevices:\n)", lambda m: m.group(1) + disks, text, flags=re.M)
    open(path, "w").write(text)
    print(f"{os.path.basename(path)}: {count} data disks of {size} GiB per worker")
EOF
}

cmd_create() {
  [[ -e "$INSTALL_DIR/metadata.json" ]] &&
    die "$STATE_DIR already holds cluster $CLUSTER_NAME; destroy it first, or set CLUSTER_NAME"
  case "$WORKER_OS" in
    rhel9) DISABLE_THP="${DISABLE_THP:-true}" ;;
    rhel10) DISABLE_THP="${DISABLE_THP:-false}" ;;
    *) die "WORKER_OS is rhel9 or rhel10, not $WORKER_OS" ;;
  esac
  [[ "$DISABLE_THP" == true || "$DISABLE_THP" == false ]] || die "DISABLE_THP is true or false, not $DISABLE_THP"
  DISABLE_SMT="${DISABLE_SMT:-false}"
  [[ "$DISABLE_SMT" == true || "$DISABLE_SMT" == false ]] || die "DISABLE_SMT is true or false, not $DISABLE_SMT"
  check_device_class
  check_delegation
  [[ -x "$(tools_dir)/openshift-install" ]] || download_tools
  render_config
  local os_image=""
  # On 4.x the stream is the worker MachineConfig's osImageURL; on 5.x it is
  # osImageStream, set in the install config.
  [[ -z "$(os_image_stream)" ]] && os_image="$(worker_os_image)"
  echo "creating $CLUSTER_NAME.$BASE_DOMAIN: OpenShift $(cat "$STATE_DIR/ocp-version")," \
    "$CONTROL_PLANE_REPLICAS x $CONTROL_PLANE_TYPE control plane, $WORKER_REPLICAS x $WORKER_TYPE workers ($WORKER_OS," \
    "THP $([[ "$DISABLE_THP" == true ]] && echo off || echo default)," \
    "SMT $([[ "$DISABLE_SMT" == true ]] && echo off || echo on)), $ZONE, storage on $DEVICE_CLASS devices"
  installer create manifests --dir "$INSTALL_DIR" --log-level=info
  add_kdump_manifest
  add_worker_os_manifests "$os_image"
  [[ "$DEVICE_CLASS" == lblk ]] && add_data_disks
  echo "$DEVICE_CLASS $DATA_DISK_COUNT $DATA_DISK_SIZE" >"$STATE_DIR/device-class"
  installer create cluster --dir "$INSTALL_DIR" --log-level=info
  echo "kubeconfig: $KUBECONFIG_PATH"
}

cmd_wait() {
  require_cluster
  installer wait-for install-complete --dir "$INSTALL_DIR" --log-level=info
}

# Waits until a command prints something, or gives up after a deadline.
wait_for() {
  local what="$1" seconds="$2"
  shift 2
  local deadline=$((SECONDS + seconds))
  until [[ -n "$("$@" 2>/dev/null || true)" ]]; do
    [[ $SECONDS -lt $deadline ]] || die "gave up waiting for $what after ${seconds}s"
    sleep "$POLL_SECONDS"
  done
}

# The OpenShift Virtualization operator's CSV, once it has succeeded.
hco_csv() {
  oc_ get csv -n openshift-cnv \
    -o jsonpath='{range .items[?(@.status.phase=="Succeeded")]}{.metadata.name}{"\n"}{end}' |
    grep kubevirt-hyperconverged
}

cmd_install_virt() {
  require_cluster
  oc_ apply -f - <<EOF
apiVersion: v1
kind: Namespace
metadata:
  name: openshift-cnv
---
apiVersion: operators.coreos.com/v1
kind: OperatorGroup
metadata:
  name: kubevirt-hyperconverged-group
  namespace: openshift-cnv
spec:
  targetNamespaces:
  - openshift-cnv
---
apiVersion: operators.coreos.com/v1alpha1
kind: Subscription
metadata:
  name: hco-operatorhub
  namespace: openshift-cnv
spec:
  source: redhat-operators
  sourceNamespace: openshift-marketplace
  name: kubevirt-hyperconverged
  channel: $VIRT_CHANNEL
  installPlanApproval: Automatic
EOF
  echo "waiting for the OpenShift Virtualization operator"
  wait_for "the kubevirt-hyperconverged CSV" 1200 hco_csv
  oc_ apply -f - <<EOF
apiVersion: hco.kubevirt.io/v1beta1
kind: HyperConverged
metadata:
  name: kubevirt-hyperconverged
  namespace: openshift-cnv
spec: {}
EOF
  oc_ wait hyperconverged/kubevirt-hyperconverged -n openshift-cnv --for=condition=Available --timeout=30m
  echo "OpenShift Virtualization $(oc_ get -n openshift-cnv "csv/$(hco_csv | head -1)" -o jsonpath='{.spec.version}') is available"
}

# Opens TCP between the cluster's nodes. The installer's node security group
# allows only OpenShift's own ports (the kubelet, 9000-9999, the node ports,
# the overlay), and simplyblock needs more between its nodes: the SPDK proxy
# the control plane calls on the worker's address, and the NVMe-oF listeners of
# every storage node, which other storage nodes and the clients connect to. The
# rule references the group itself, so nothing outside the cluster gains
# access, and destroy removes it with the group.
open_storage_traffic() {
  command -v aws >/dev/null || die "the AWS CLI is not on PATH"
  local infra group out
  infra="$(python3 -I -c 'import json, sys; print(json.load(open(sys.argv[1]))["infraID"])' "$INSTALL_DIR/metadata.json")"
  group="$(aws ec2 describe-security-groups --region "$REGION" \
    --filters "Name=group-name,Values=$infra-node" --query 'SecurityGroups[0].GroupId' --output text)"
  [[ "$group" == sg-* ]] || die "no security group $infra-node in $REGION"
  if out="$(aws ec2 authorize-security-group-ingress --region "$REGION" --group-id "$group" \
    --ip-permissions "IpProtocol=tcp,FromPort=0,ToPort=65535,UserIdGroupPairs=[{GroupId=$group,Description=simplyblock storage traffic between nodes}]" 2>&1)"; then
    echo "opened TCP between the nodes of $group"
  elif [[ "$out" == *InvalidPermission.Duplicate* ]]; then
    echo "TCP between the nodes of $group is open"
  else
    die "$out"
  fi
}

# Red Hat's cert-manager Operator, for the chart's TLS. The chart's default,
# mutual TLS, needs cert-manager; OpenShift's own service CA serves one-way TLS
# only, a configuration the certification runs have not used.
install_cert_manager() {
  if oc_ get crd certificates.cert-manager.io >/dev/null 2>&1; then
    echo "cert-manager is installed"
    return 0
  fi
  oc_ apply -f - <<EOF
apiVersion: v1
kind: Namespace
metadata:
  name: cert-manager-operator
---
apiVersion: operators.coreos.com/v1
kind: OperatorGroup
metadata:
  name: openshift-cert-manager-operator
  namespace: cert-manager-operator
spec:
  targetNamespaces:
  - cert-manager-operator
---
apiVersion: operators.coreos.com/v1alpha1
kind: Subscription
metadata:
  name: openshift-cert-manager-operator
  namespace: cert-manager-operator
spec:
  source: redhat-operators
  sourceNamespace: openshift-marketplace
  name: openshift-cert-manager-operator
  channel: stable-v1
  installPlanApproval: Automatic
EOF
  echo "waiting for cert-manager"
  wait_for "the cert-manager CRDs" 900 oc_ get crd certificates.cert-manager.io -o name
  wait_for "the cert-manager webhook" 900 oc_ get deployment cert-manager-webhook -n cert-manager -o name
  oc_ rollout status deployment/cert-manager-webhook -n cert-manager --timeout=10m
}

# The OpenShift prerequisites the operator's install notes list (the CSV
# description in operator/config/manifests/bases): the privileged and anyuid
# SCCs for every ServiceAccount in the namespace, and the privileged Pod
# Security level on it. Without them OpenShift refuses the operator's pod,
# which runs as a fixed user.
grant_openshift_prerequisites() {
  oc_ apply -f - <<EOF
apiVersion: v1
kind: Namespace
metadata:
  name: simplyblock
  labels:
    pod-security.kubernetes.io/enforce: privileged
    pod-security.kubernetes.io/audit: privileged
    pod-security.kubernetes.io/warn: privileged
---
apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRoleBinding
metadata:
  name: simplyblock-scc-privileged
roleRef:
  apiGroup: rbac.authorization.k8s.io
  kind: ClusterRole
  name: system:openshift:scc:privileged
subjects:
- apiGroup: rbac.authorization.k8s.io
  kind: Group
  name: system:serviceaccounts:simplyblock
---
apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRoleBinding
metadata:
  name: simplyblock-scc-anyuid
roleRef:
  apiGroup: rbac.authorization.k8s.io
  kind: ClusterRole
  name: system:openshift:scc:anyuid
subjects:
- apiGroup: rbac.authorization.k8s.io
  kind: Group
  name: system:serviceaccounts:simplyblock
EOF
}

# simplyblock, then its storage cluster. Both install methods run the same
# operator and leave the same storage cluster; they differ in where the operator
# comes from. A submission is made from the certified operator installed through
# OLM, as a customer installs it.
cmd_install_simplyblock() {
  require_cluster
  check_recorded_device_class
  open_storage_traffic
  install_cert_manager
  grant_openshift_prerequisites
  case "$INSTALL_METHOD" in
    olm) install_from_marketplace ;;
    helm) install_from_chart ;;
    *) die "INSTALL_METHOD is olm or helm, not $INSTALL_METHOD" ;;
  esac
  build_storage_cluster
}

# The class the control plane's own volumes go to: the cluster's default
# (gp3-csi on AWS). Left unnamed, the operator installs local-path for them,
# which then stands unused beside the default and fails CDI's StorageProfile
# check, the KubeVirt storage checkup included.
control_plane_class() {
  local class
  class="$(oc_ get storageclass \
    -o jsonpath='{range .items[?(@.metadata.annotations.storageclass\.kubernetes\.io/is-default-class=="true")]}{.metadata.name}{"\n"}{end}' | head -1)"
  [[ -n "$class" ]] || die "the cluster has no default StorageClass for the control plane's volumes"
  echo "$class"
}

# The certified operator from the marketplace, at one release. The
# Subscription's install plans are approved by hand, and only the one for that
# release is: a newer release published during a run would otherwise replace
# the operator under test. The operator then gets what a customer creates after
# the install (the CSV description's "Getting started"): the ControlPlane, the
# SimplyblockDriver, and a discovery run.
install_from_marketplace() {
  local channel csv plan cp_image class
  wait_for "package $OLM_PACKAGE in catalog $OLM_SOURCE" 900 marketplace_package
  channel="${OLM_CHANNEL:-$(oc_ get packagemanifest -n openshift-marketplace "$(marketplace_package)" \
    -o jsonpath='{.status.defaultChannel}')}"
  if [[ -n "${SIMPLYBLOCK_VERSION:-}" ]]; then
    csv="$OLM_PACKAGE.v${SIMPLYBLOCK_VERSION#v}"
  else
    csv="$(oc_ get packagemanifest -n openshift-marketplace "$(marketplace_package)" \
      -o jsonpath="{.status.channels[?(@.name==\"$channel\")].currentCSV}")"
  fi
  [[ -n "$csv" ]] || die "channel $channel of $OLM_PACKAGE has no current release"
  echo "simplyblock: $csv from $OLM_SOURCE, channel $channel"
  # AllNamespaces is the only install mode the bundle supports, which an
  # OperatorGroup without target namespaces selects.
  oc_ apply -f - <<EOF
apiVersion: operators.coreos.com/v1
kind: OperatorGroup
metadata:
  name: simplyblock
  namespace: simplyblock
spec: {}
---
apiVersion: operators.coreos.com/v1alpha1
kind: Subscription
metadata:
  name: $OLM_PACKAGE
  namespace: simplyblock
spec:
  source: $OLM_SOURCE
  sourceNamespace: openshift-marketplace
  name: $OLM_PACKAGE
  channel: $channel
  startingCSV: $csv
  installPlanApproval: Manual
EOF
  wait_for "the install plan of $csv" 900 install_plan_for "$csv"
  plan="$(install_plan_for "$csv")"
  if [[ "$(oc_ get installplan -n simplyblock "$plan" -o jsonpath='{.spec.approved}')" != true ]]; then
    oc_ patch installplan -n simplyblock "$plan" --type merge -p '{"spec":{"approved":true}}' >/dev/null
    echo "approved install plan $plan"
  fi
  wait_for "$csv to succeed" 1200 csv_succeeded "$csv"

  # The control plane image is the release's own, which the CSV names in the
  # ControlPlane it asks the console to create.
  cp_image="${SIMPLYBLOCK_IMAGE:-$(oc_ get csv -n simplyblock "$csv" \
    -o jsonpath='{.metadata.annotations.operatorframework\.io/initialization-resource}' |
    python3 -I -c 'import json, sys; print(json.load(sys.stdin)["spec"]["source"]["local"]["image"])')}"
  [[ -n "$cp_image" ]] || die "$csv names no control plane image; set SIMPLYBLOCK_IMAGE"
  class="$(control_plane_class)"
  echo "control plane $cp_image, its volumes on $class"
  # The control plane's TLS is the default, mutual TLS issued by cert-manager.
  # Observability stays off, as on the Helm install. The control plane runs on
  # the OpenShift control-plane nodes: building the storage cluster reboots
  # every worker about a second after draining it, before an EBS volume the
  # drain released has detached, and a FoundationDB volume caught that way
  # stays attached to the rebooting worker and never mounts again.
  oc_ apply -f - <<EOF
apiVersion: storage.simplyblock.io/v1alpha2
kind: ControlPlane
metadata:
  name: simplyblock
  namespace: simplyblock
spec:
  source:
    local:
      image: $cp_image
      nodeSelector:
        node-role.kubernetes.io/master: ""
      tolerations:
      - key: node-role.kubernetes.io/master
        operator: Exists
        effect: NoSchedule
      foundationDB:
        storageClassName: $class
EOF
  wait_for "the control plane to be available" 3600 control_plane_available
  oc_ apply -f - <<EOF
apiVersion: storage.simplyblock.io/v1alpha2
kind: SimplyblockDriver
metadata:
  name: simplyblock
  namespace: simplyblock
spec:
  driverName: csi.simplyblock.io
  enableVolumeSnapshots: true
  maxAttachedVolumesPerWorker: $MAX_ATTACHED_VOLUMES_PER_WORKER
---
apiVersion: storage.simplyblock.io/v1alpha2
kind: OperatorOps
metadata:
  name: discover-cert
  namespace: simplyblock
spec:
  action: Discover
$(discover_spec)
EOF
}

# The discovery run's settings on an lblk cluster, and nothing on an nvme one.
# The size filter keeps out the other EBS volumes of a worker, such as one the
# EBS CSI driver has attached and not mounted yet.
discover_spec() {
  [[ "$DEVICE_CLASS" == lblk ]] || return 0
  cat <<EOF
  discover:
    enableLogicalBlockDevices: true
    deviceFilter:
      driveSizeRange: ${DATA_DISK_SIZE}G-${DATA_DISK_SIZE}G
EOF
}

# Prints the package's name once the catalog serves it. A catalog that has just
# started, or refreshed, takes minutes to list its packages.
marketplace_package() {
  oc_ get packagemanifest -n openshift-marketplace \
    -o jsonpath="{range .items[?(@.status.catalogSource==\"$OLM_SOURCE\")]}{.metadata.name}{\"\n\"}{end}" |
    grep -x "$OLM_PACKAGE"
}

install_plan_for() {
  oc_ get installplan -n simplyblock \
    -o jsonpath='{range .items[*]}{.metadata.name}{" "}{.spec.clusterServiceVersionNames[*]}{"\n"}{end}' |
    awk -v csv="$1" '{for (i = 2; i <= NF; i++) if ($i == csv) {print $1; exit}}'
}

control_plane_available() {
  oc_ get controlplane simplyblock -n simplyblock -o jsonpath='{.status.phase}' | grep -x Available
}

csv_succeeded() {
  [[ "$(oc_ get csv -n simplyblock "$1" -o jsonpath='{.status.phase}' 2>/dev/null)" == Succeeded ]] && echo "$1"
}

# simplyblock from this checkout's chart, for a branch build. The chart's
# snapshot controller stays off: OpenShift runs its own, and a second one is a
# finding of the Level 1 monitor tests.
install_from_chart() {
  command -v helm >/dev/null || die "helm is not on PATH"
  local branch operator_image simplyblock_image class
  branch="$(git -C "$REPO_ROOT" rev-parse --abbrev-ref HEAD | tr '/' '-')"
  operator_image="${OPERATOR_IMAGE:-registry.simplyblock.ai/simplyblock/simplyblock-operator:$branch}"
  simplyblock_image="${SIMPLYBLOCK_IMAGE:-public.ecr.aws/simply-block/simplyblock:main}"
  class="$(control_plane_class)"
  local -a discovery=(--set "discovery.enableLogicalBlockDevices=false")
  if [[ "$DEVICE_CLASS" == lblk ]]; then
    discovery=(--set "discovery.enableLogicalBlockDevices=true"
      --set-string "discovery.deviceFilter.driveSizeRange=${DATA_DISK_SIZE}G-${DATA_DISK_SIZE}G")
  fi
  echo "simplyblock: operator $operator_image, control plane $simplyblock_image, its volumes on $class"
  # The control plane runs on the OpenShift control-plane nodes, as in
  # install_from_marketplace.
  KUBECONFIG="$KUBECONFIG_PATH" helm upgrade --install simplyblock-operator \
    "$REPO_ROOT/helm-charts/charts/simplyblock-operator" \
    --namespace simplyblock --create-namespace \
    --set deployment.profile=standalone \
    --set image.operator.repository="${operator_image%:*}" \
    --set image.operator.tag="${operator_image##*:}" \
    --set image.simplyblock.repository="${simplyblock_image%:*}" \
    --set image.simplyblock.tag="${simplyblock_image##*:}" \
    --set snapshotcontroller.create=false \
    --set controlplane.storageclass.name="$class" \
    --set driver.maxAttachedVolumesPerWorker="$MAX_ATTACHED_VOLUMES_PER_WORKER" \
    --set controlplane.nodeSelector.create=true \
    --set controlplane.nodeSelector.key=node-role.kubernetes.io/master \
    --set-string controlplane.nodeSelector.value= \
    --set controlplane.tolerations.create=true \
    --set controlplane.tolerations.list[0].operator=Exists \
    --set controlplane.tolerations.list[0].key=node-role.kubernetes.io/master \
    --set controlplane.tolerations.list[0].effect=NoSchedule \
    --set controlplane.observability.enabled=false \
    "${discovery[@]}"
}

# Prints the JSON Patch that sets an lblk draft's vCPUs. The devices stay as
# discovery named them, by their /dev/disk/by-id links, and so does the one
# storage node per worker. A group with another number of disks than create
# attached is refused, because the layout is fixed once the cluster exists.
lblk_layout_patch() {
  oc_ get -n simplyblock "$1" -o json |
    DATA_DISK_COUNT="$DATA_DISK_COUNT" VCPUS_PER_STORAGE_NODE="$VCPUS_PER_STORAGE_NODE" python3 -I -c '
import json, os, sys

count, vcpus = int(os.environ["DATA_DISK_COUNT"]), int(os.environ["VCPUS_PER_STORAGE_NODE"])
groups = [g for s in json.load(sys.stdin)["spec"]["nodeSets"] for g in s["groups"]]
for group in groups:
    disks = group.get("devices", {}).get("block", [])
    if len(disks) != count:
        sys.exit("group %s (%s) has %d block devices, expected %d: %s"
                 % (group["name"], ", ".join(group["workers"]), len(disks), count, disks))
    print("storage layout: %s: %s, %d vCPUs" % (", ".join(group["workers"]), disks, vcpus), file=sys.stderr)
print(json.dumps([{"op": "add", "path": "/spec/cluster/vcpuCount", "value": vcpus}]))
'
}

# Prints the JSON Patch that gives the draft one storage node per socket in
# STORAGE_SOCKETS on every worker, each with the drives local to its socket and
# VCPUS_PER_STORAGE_NODE vCPUs. The drives and the sockets come from the
# discovery run's node probe reports, which record every drive's PCI address
# and NUMA node. A group lists the drives its workers have in common: the
# backend hands each socket's node the listed drives local to it.
storage_layout_patch() {
  local draft="$1"
  {
    oc_ get -n simplyblock "$draft" -o json
    oc_ get configmaps -n simplyblock -l storage.simplyblock.io/component=nodeprobe -o json
  } | STORAGE_SOCKETS="$STORAGE_SOCKETS" VCPUS_PER_STORAGE_NODE="$VCPUS_PER_STORAGE_NODE" python3 -I -c '
import json, os, sys

decoder = json.JSONDecoder()
text = sys.stdin.read()
draft, end = decoder.raw_decode(text)
probes, _ = decoder.raw_decode(text[end:].lstrip())

# The newest report per worker; a worker probed by several runs has several.
reports = {}
for cm in probes["items"]:
    report = json.loads(cm["data"]["report.json"])
    if report["probedAt"] > reports.get(report["node"], {}).get("probedAt", ""):
        reports[report["node"]] = report

wanted = os.environ["STORAGE_SOCKETS"]
per_node = int(os.environ["VCPUS_PER_STORAGE_NODE"])
ops, sockets = [], None
for s, nodeset in enumerate(draft["spec"]["nodeSets"]):
    for g, group in enumerate(nodeset["groups"]):
        common = None
        for worker in group["workers"]:
            report = reports.get(worker)
            if report is None:
                sys.exit(f"no node probe report for {worker}")
            numa = [n["node"] for n in report["cpu"]["numaNodes"]]
            chosen = numa if wanted == "all" else [int(x) for x in wanted.split(",")]
            if sockets is None:
                sockets = chosen
            elif sockets != chosen:
                sys.exit(f"{worker} has NUMA nodes {numa}, other workers {sockets}")
            drives = {d["pciAddress"] for d in report["devices"]
                      if d.get("kind") == "Disk" and d.get("available") and d.get("pciAddress")
                      and d.get("numaNode") in chosen}
            # A controller the kernel presents no block device for is offered
            # when discovery would offer it: bound to no driver, which is what
            # a storage node that unbound it and went away leaves, or bound to
            # a userspace driver with nothing holding it.
            presented = {d.get("pciAddress") for d in report["devices"]}
            numa_of = {d["pciAddress"]: d.get("numaNode") for d in report["devices"] if d.get("pciAddress")}
            for c in report.get("nvmeControllers", []):
                numa_of[c["address"]] = c.get("numaNode")
                if c["address"] in presented or c.get("numaNode") not in chosen:
                    continue
                driver = c.get("driver", "")
                if not driver or (driver in ("uio_pci_generic", "vfio-pci") and c.get("inUse") is False):
                    drives.add(c["address"])
            # A socket without a drive would run a storage node with none of
            # its own; the refusals say why each drive there was left out.
            for n in chosen:
                if not any(numa_of.get(a) == n for a in drives):
                    refused = ["%s %s" % (d["name"], [r["reason"] for r in d.get("rejections", [])])
                               for d in report["devices"]
                               if d.get("kind") == "Disk" and d.get("numaNode") == n]
                    sys.exit("%s has no available drive on socket %d: %s" % (worker, n, refused))
            common = drives if common is None else common & drives
        if not common:
            sys.exit("group %s has no available drive on sockets %s" % (group["name"], sockets))
        ops.append({"op": "replace", "path": f"/spec/nodeSets/{s}/groups/{g}/devices",
                    "value": {"nvme": sorted(common)}})
ops += [
    {"op": "add", "path": "/spec/cluster/socketsToUse", "value": [str(n) for n in sockets]},
    {"op": "add", "path": "/spec/cluster/nodesPerSocket", "value": 1},
    {"op": "add", "path": "/spec/cluster/vcpuCount", "value": per_node * len(sockets)},
]
summary = ["%s/%s: %s" % (o["path"].split("/")[3], o["path"].split("/")[5], o["value"]["nvme"])
           for o in ops if o["path"].endswith("/devices")]
print("storage layout: sockets %s, %d vCPUs each; %s" % (sockets, per_node, "; ".join(summary)),
      file=sys.stderr)
print(json.dumps(ops))
'
}

# The storage cluster a standalone install builds: the chart's discovery run
# writes a draft ClusterDeploymentConfig, approving it creates the cluster and
# one storage node per worker, and the cluster is activated once every node is
# online. On OpenShift every worker reboots into the storage MachineConfig on
# the way, one at a time, so this takes most of an hour.
build_storage_cluster() {
  local draft cluster phase step active layout
  # A rerun of the step, to upgrade the chart, finds the cluster built.
  active="$(oc_ get storagecluster -n simplyblock \
    -o jsonpath='{range .items[?(@.status.status=="active")]}{.metadata.name}{"\n"}{end}' 2>/dev/null)"
  if [[ -n "$active" ]]; then
    echo "storage cluster $active is active"
    return 0
  fi
  # A rerun after the approval, before the cluster is active, finds the
  # approved document and goes on waiting for it; there is no draft to wait for.
  draft="$(oc_ get clusterdeploymentconfig -n simplyblock \
    -o jsonpath='{range .items[?(@.spec.approved==true)]}{.metadata.name}{"\n"}{end}' 2>/dev/null | head -1)"
  if [[ -n "$draft" ]]; then
    draft="clusterdeploymentconfig/$draft"
    echo "$draft is approved already"
  else
    ensure_discovery_run
    wait_for "the discovery draft" 1800 discovery_draft_ready
    draft="$(oc_ get clusterdeploymentconfig -n simplyblock -o name | head -1)"
    echo "draft: $(oc_ get -n simplyblock "$draft" -o jsonpath='{.status.message}')"
    if [[ "$APPROVE_DRAFT" != "true" ]]; then
      echo "APPROVE_DRAFT=$APPROVE_DRAFT: review $draft in namespace simplyblock and set spec.approved"
      return 0
    fi
    # The draft proposes 30 subsystems per storage node, one per volume, and the
    # Level 1 LUN stress test alone puts 260 volumes on the cluster. It also
    # proposes one storage node per worker, on socket 0 with that socket's
    # drives, and 6 vCPUs for SPDK. All of it is fixed when the cluster is
    # created, so it is set in the draft before the approval.
    if [[ "$DEVICE_CLASS" == lblk ]]; then
      layout="$(lblk_layout_patch "$draft")"
    else
      layout="$(storage_layout_patch "$draft")"
    fi
    oc_ patch -n simplyblock "$draft" --type json -p "$layout" >/dev/null
    oc_ patch -n simplyblock "$draft" --type merge \
      -p "{\"spec\":{\"approved\":true,\"cluster\":{\"maxSubsystemCount\":$MAX_SUBSYSTEM_COUNT}}}" >/dev/null
  fi
  # The draft creates the storage cluster once the control plane answers, and
  # a control plane installed together with it first builds the database's
  # secondary indices, which on these clusters takes longer than ten minutes.
  wait_for "the storage cluster of $draft" 1800 oc_ get -n simplyblock "$draft" -o jsonpath='{.status.clusterRef}'
  cluster="$(oc_ get -n simplyblock "$draft" -o jsonpath='{.status.clusterRef}')"
  echo "building storage cluster $cluster"

  local deadline=$((SECONDS + STORAGE_WAIT))
  until [[ "$(oc_ get storagecluster -n simplyblock "$cluster" -o jsonpath='{.status.status}' 2>/dev/null)" == active ]]; do
    [[ $SECONDS -lt $deadline ]] || die "storage cluster $cluster is not active after ${STORAGE_WAIT}s"
    phase="$(oc_ get -n simplyblock "$draft" -o jsonpath='{.status.phase}')"
    step="$(oc_ get -n simplyblock "$draft" -o jsonpath='{.status.step.state}')"
    if [[ "$phase" == Failed ]]; then
      # The Activating step gives every node 60 minutes to come online, which
      # three OpenShift workers rebooting one after another can exceed, and a
      # failed document is never retried. What the step would have done next is
      # ask for the activation, so that is done here once every node is online.
      [[ "$step" == Activating ]] ||
        die "$draft failed at $step: $(oc_ get -n simplyblock "$draft" -o jsonpath='{.status.message}')"
      if all_storage_nodes_online "$draft"; then
        request_activation "$cluster"
      fi
    fi
    oc_ get storagenodes -n simplyblock --no-headers \
      -o custom-columns=NAME:.metadata.name,PHASE:.status.phase,STEP:.status.step.state | sed 's/^/  /'
    sleep 60
  done
  echo "storage cluster $cluster is active"
  oc_ get storageclass
}

# The discovery run the chart's bootstrap ConfigMap carries. The operator
# applies it once; after a first install whose operator never ran, a later
# upgrade does not (the report's "Discovery after a failed first install"), so
# a run that has not appeared within five minutes is applied from the
# ConfigMap.
ensure_discovery_run() {
  local deadline=$((SECONDS + 300))
  while [[ -z "$(oc_ get operatorops,clusterdeploymentconfig -n simplyblock -o name 2>/dev/null)" ]]; do
    if [[ $SECONDS -ge $deadline ]]; then
      echo "no discovery run after five minutes; applying the chart's from its bootstrap ConfigMap"
      oc_ get configmap simplyblock-bootstrap-objects -n simplyblock \
        -o jsonpath='{.data.initial-discovery\.yaml}' | oc_ apply -f -
      return 0
    fi
    sleep "$POLL_SECONDS"
  done
}

# Prints the draft's name once it is valid and waits for approval.
discovery_draft_ready() {
  oc_ get clusterdeploymentconfig -n simplyblock \
    -o jsonpath='{range .items[?(@.status.phase=="Draft")]}{.status.message}{"\n"}{end}' |
    grep 'waiting for spec.approved'
}

all_storage_nodes_online() {
  local node
  for node in $(oc_ get -n simplyblock "$1" -o jsonpath='{.status.nodeRefs[*]}'); do
    [[ "$(oc_ get storagenode -n simplyblock "$node" -o jsonpath='{.status.phase}')" == Online ]] || return 1
  done
}

request_activation() {
  oc_ apply -f - <<EOF
apiVersion: storage.simplyblock.io/v1alpha2
kind: StorageClusterOps
metadata:
  name: $1-activate
  namespace: simplyblock
spec:
  clusterRef: $1
  action: Activate
EOF
}

# Everything simplyblock put on the cluster, through the chart's own cleanup
# script, which also removes the storage MachineConfigs of a pool with no nodes
# left. The volumes go with it.
cmd_uninstall_simplyblock() {
  require_cluster
  KUBECONFIG="$KUBECONFIG_PATH" PATH="$(tools_dir):$PATH" \
    "$REPO_ROOT/helm-charts/scripts/cleanup-simplyblock.sh" --force simplyblock
  # The cleanup script keeps a storage MachineConfigPool that still has nodes,
  # since on a shared cluster the pool may outlive the namespace on purpose.
  # Here it would hold the workers a new storage cluster's pool selects, and a
  # node in two custom pools stops the Machine Config Operator. The workers go
  # back to the worker pool, which reboots each of them once.
  #
  # The pool is emptied before it is deleted. Deleting it first also deletes
  # its rendered configuration, which the workers still report as their
  # current one, and the Machine Config Daemon then cannot compute the update
  # to the worker configuration: every worker goes Degraded, reporting that
  # the rendered configuration does not exist.
  local pools pool id
  pools="$(oc_ get machineconfigpool -o name | grep '/storage-' || true)"
  for pool in $pools; do
    oc_ patch "$pool" --type=json \
      -p '[{"op":"replace","path":"/spec/nodeSelector","value":{"matchLabels":{"simplyblock.io/released-pool":"none"}}}]'
  done
  wait_for "the worker pool to take the workers back" 5400 worker_pool_updated
  for pool in $pools; do
    id="${pool#*/storage-}"
    oc_ delete kubeletconfig "storage-kubelet-$id" --ignore-not-found
    oc_ delete machineconfig "storage-mc-$id" "99-storage-$id-generated-kubelet" --ignore-not-found
    oc_ delete "$pool"
  done
  release_instance_store
}

# Erases the signatures on every worker's instance-store drives, which the
# storage cluster partitioned. The next discovery run reads a partitioned
# drive as somebody else's and leaves it out of the draft, so without this a
# rebuilt storage cluster has fewer drives than the one before. wipefs removes
# the signatures alone, which discovery reads as a drive given up on purpose.
# A mounted drive is left alone. The drives are on the kernel's NVMe driver
# again once the workers have left the storage pool. The EBS volumes of an lblk
# cluster are not touched: discovery takes a disk whose partitions are all
# simplyblock's again as it is.
release_instance_store() {
  local node
  for node in $(oc_ get nodes -l node-role.kubernetes.io/worker -o name); do
    echo "releasing the instance-store drives of ${node#node/}"
    oc_ debug -q "$node" -- chroot /host sh -c '
      lsblk -dn -o NAME,MODEL | while read -r name model; do
        case "$model" in "Amazon EC2 NVMe Instance Storage"*) ;; *) continue ;; esac
        if lsblk -n -o MOUNTPOINTS "/dev/$name" | grep -q .; then
          echo "  /dev/$name is mounted, left alone"
          continue
        fi
        for part in $(lsblk -ln -o NAME "/dev/$name" | tail -n +2); do wipefs -a -q "/dev/$part"; done
        wipefs -a -q "/dev/$name" && echo "  /dev/$name released"
      done'
  done
}

# Prints something once the worker pool holds every worker and has rolled its
# configuration out to all of them. Right after a storage pool is deleted the
# worker pool still reads updated, with the workers not yet counted in it.
worker_pool_updated() {
  local workers state
  workers="$(oc_ get nodes -l node-role.kubernetes.io/worker -o name | wc -l | tr -d ' ')"
  state="$(oc_ get machineconfigpool worker \
    -o jsonpath='{.status.machineCount} {.status.updatedMachineCount} {.status.conditions[?(@.type=="Updated")].status}')"
  [[ "$state" == "$workers $workers True" ]] && echo updated
}

cmd_status() {
  require_cluster
  oc_ get clusterversion
  oc_ get nodes -o wide
  oc_ get clusteroperators | awk 'NR == 1 || $3 != "True" || $4 != "False" || $5 != "False"'
}

cmd_destroy() {
  [[ -e "$INSTALL_DIR/metadata.json" ]] || die "no cluster $CLUSTER_NAME in $STATE_DIR"
  # A machine other than the one that created the cluster (the cleanup job of
  # the CI workflow) has only the metadata and the recorded release, and
  # fetches that release's installer.
  if [[ ! -x "$(tools_dir)/openshift-install" ]]; then
    [[ -r "$STATE_DIR/ocp-version" ]] || die "no recorded OpenShift release in $STATE_DIR"
    OCP_VERSION="$(cat "$STATE_DIR/ocp-version")" download_tools
  fi
  installer destroy cluster --dir "$INSTALL_DIR" --log-level=info
  keep_installer_log
  trap - EXIT
  rm -rf "$STATE_DIR"
  echo "cluster $CLUSTER_NAME removed"
}

step="${1:-}"
case "$step" in
  create | wait | destroy)
    start_log "$step"
    trap keep_installer_log EXIT
    ;;
  install-virt | install-simplyblock | uninstall-simplyblock) start_log "$step" ;;
esac

case "$step" in
  create) cmd_create ;;
  wait) cmd_wait ;;
  install-virt) cmd_install_virt ;;
  install-simplyblock) cmd_install_simplyblock ;;
  uninstall-simplyblock) cmd_uninstall_simplyblock ;;
  status) cmd_status ;;
  kubeconfig) require_cluster && echo "$KUBECONFIG_PATH" ;;
  destroy) cmd_destroy ;;
  *)
    sed -n '/^#   \.\/cluster\.sh/s/^#   //p' "$0" >&2
    exit 2
    ;;
esac
