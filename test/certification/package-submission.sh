#!/usr/bin/env bash
# SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
# SPDX-License-Identifier: Apache-2.0

# Builds the Level 1 and Level 2 submission packages from collected runs, one
# per worker operating system, the way Red Hat asks for them:
#
#   Level 1  the test output (results.txt), the JUnit results, the cluster's
#            version object, and the identity of the tests image, for the
#            main and block-multinode profiles, and the performance profile
#            when there is a run of it
#   Level 2  the KubeVirt storage checkup's result ConfigMap, with the cluster
#            and OpenShift Virtualization versions
#
# It lives beside the level runners because it reads their run directories as
# they write them. The runs are expected under <results>/<os>/, in any
# subdirectory, named as the runners name them (level1-main-*,
# level1-block-multinode-*, level2-*); the newest of each is taken. A run that
# is not a submission run stops the packaging: a rehearsal, a lowered LUN stress
# count, a failed exit, or Level 1 and Level 2 from different clusters.
#
# Red Hat's procedure runs the suite from registry.redhat.io/openshift<major>/
# ose-tests-rhel9:v<minor> (openshift4/ for 4.x, openshift5/ for 5.x) and asks for that image's identity. The runner takes
# the tests image from the cluster's release payload instead, which is the same
# image: with PULL_SECRET_FILE set, tests-image.txt shows Red Hat's tag resolving
# to the digest the run used.
#
# Usage:
#   [PULL_SECRET_FILE=...] ./package-submission.sh [results dir]
#                                             (default: results/ next to this script)
#
# Output: <results>/submission/<os>/{level1,level2}/, SUMMARY.md beside them,
# and <results>/submission/simplyblock-ocp<minor>-<os>-level{1,2}.tar.gz, named
# for the OpenShift minor version the runs certify.
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
RESULTS="$(cd "${1:-$SCRIPT_DIR/results}" && pwd)"
OUT="$RESULTS/submission"

die() {
  echo "$*" >&2
  exit 1
}

# newest_run prints the newest run directory below <dir> whose name starts
# with <prefix>; the runners name them <prefix><UTC time>, so the name sorts.
newest_run() {
  find "$1" -mindepth 1 -maxdepth 3 -type d -name "$2*" ! -path "$OUT/*" | sort | tail -n 1
}

# field prints the value of one "name: value" line of a run-info.txt.
field() {
  sed -n "s/^$2: *//p" "$1/run-info.txt" | head -n 1
}

# check_level1 refuses a Level 1 run that is not one to submit.
check_level1() {
  local run="$1"
  [[ -f "$run/run-info.txt" && -f "$run/openshift-tests.log" ]] || die "$run: not a Level 1 run directory"
  # openshift-tests also fails a run on its monitor tests, which watch the
  # whole cluster: on OpenShift 5.0.6 the platform's own workloads fail 76 of
  # them. A run counts when no storage test failed and no failed monitor
  # names simplyblock, its namespace, or a test namespace; the monitor
  # failures are listed in the summary.
  if [[ "$(cat "$run/exit-code" 2>/dev/null)" != 0 ]]; then
    python3 -I - "$run" <<'PY' || die "$run: openshift-tests did not exit 0, and not for the platform's monitor tests alone"
import glob, re, sys
import xml.etree.ElementTree as ET
run = sys.argv[1]
storage = ET.parse(glob.glob(run + "/junit/junit_e2e_*.xml")[0]).getroot()
suite = storage[0] if storage.tag == "testsuites" else storage
if int(suite.get("failures", 0)):
    sys.exit("storage tests failed")
for path in glob.glob(run + "/junit/e2e-monitor-tests_*.xml"):
    for case in ET.parse(path).getroot().iter("testcase"):
        failure = case.find("failure")
        text = case.get("name", "") + " " + ((failure.get("message") or failure.text or "") if failure is not None else "")
        if failure is not None and re.search(r"simplyblock|ns/e2e-|namespace=\"?e2e-", text, re.I):
            sys.exit("a monitor failure names simplyblock or a test namespace: " + case.get("name", ""))
PY
  fi
  grep -q 'rehearsal' "$run/run-info.txt" && die "$run: a rehearsal, not a submission run"
  [[ "$(field "$run" 'LUN stress')" == "260 pods" ]] || die "$run: the LUN stress test did not run with 260 pods"
  compgen -G "$run/junit/junit_e2e_*.xml" >/dev/null || die "$run: no junit_e2e file"
}

package_os() {
  local os="$1" src="$RESULTS/$1" main multi perf level2 dest version l2version profile run profiles
  main="$(newest_run "$src" level1-main-)"
  multi="$(newest_run "$src" level1-block-multinode-)"
  perf="$(newest_run "$src" level1-performance-)"
  level2="$(newest_run "$src" level2-)"
  [[ -n "$main" && -n "$multi" && -n "$level2" ]] ||
    die "$src: needs a level1-main-, a level1-block-multinode-, and a level2- run"
  check_level1 "$main"
  check_level1 "$multi"
  [[ -z "$perf" ]] || check_level1 "$perf"
  grep -q 'status.succeeded: "true"' "$level2/storage-checkup-config.yaml" ||
    die "$level2: the checkup did not succeed"

  # Level 1 and Level 2 run on one cluster, so they report one version, one
  # worker image, and one simplyblock release.
  version="$(field "$main" OpenShift)"
  l2version="$(field "$level2" OpenShift)"
  for run in "$multi" ${perf:+"$perf"} "$level2"; do
    for f in OpenShift workers simplyblock; do
      [[ "$(field "$run" "$f")" == "$(field "$main" "$f")" ]] ||
        die "$run: $f differs from $main: $(field "$run" "$f")"
    done
  done
  [[ "$version" == "$l2version" ]] || die "$level2: OpenShift $l2version, Level 1 ran on $version"

  dest="$OUT/$os"
  rm -rf "$dest"
  mkdir -p "$dest/level1" "$dest/level2"
  profiles="main block-multinode${perf:+ performance}"
  for profile in $profiles; do
    case "$profile" in
      main) run="$main" ;;
      block-multinode) run="$multi" ;;
      performance) run="$perf" ;;
    esac
    mkdir -p "$dest/level1/$profile/junit"
    cp "$run/openshift-tests.log" "$dest/level1/$profile/results.txt"
    cp "$run"/junit/junit_e2e_*.xml "$dest/level1/$profile/junit/"
    cp "$run"/junit/e2e-monitor-tests_*.xml "$dest/level1/$profile/junit/" 2>/dev/null || true
    cp "$run/run-info.txt" "$run/manifest.yaml" "$run/ocp-manifest.yaml" "$dest/level1/$profile/"
    [[ -f "$run/tests.txt" ]] && cp "$run/tests.txt" "$dest/level1/$profile/"
  done
  tests_image "$main" >"$dest/level1/tests-image.txt"
  # The Level 1 runner records the version object since 2026-12-09; earlier
  # runs take it from the Level 2 run on the same cluster, checked above.
  if [[ -f "$main/clusterversion.yaml" ]]; then
    cp "$main/clusterversion.yaml" "$dest/level1/"
  else
    cp "$level2/clusterversion.yaml" "$dest/level1/"
  fi
  cp "$level2"/{storage-checkup-config.yaml,run-info.txt,clusterversion.yaml,virtualization-csv.yaml,storageprofiles.yaml,checkup.log} "$dest/level2/"

  summarize "$os" "$main" "$multi" "$level2" "$perf" >"$dest/SUMMARY.md"
  local name="simplyblock-ocp$(cut -d. -f1,2 <<<"$version")-$os"
  tar -czf "$OUT/$name-level1.tar.gz" -C "$dest" level1 SUMMARY.md
  tar -czf "$OUT/$name-level2.tar.gz" -C "$dest" level2 SUMMARY.md
  echo "$os: $dest, $OUT/$name-level1.tar.gz, $OUT/$name-level2.tar.gz"
}

# tests_image prints the identity of the tests image a Level 1 run used, and
# with PULL_SECRET_FILE the digest Red Hat's ose-tests-rhel9 tag for the
# cluster's minor version resolves to, which is the image Red Hat's procedure
# runs.
tests_image() {
  local run="$1" image minor redhat oc
  image="$(field "$run" 'tests image')"
  minor="$(field "$run" OpenShift | cut -d. -f1,2)"
  # The tag follows the newest z-stream of the minor version, so it matches the
  # run only when the cluster runs a release that carries the same tests image.
  redhat="registry.redhat.io/openshift${minor%%.*}/ose-tests-rhel9:v$minor"
  echo "tests image of the run (the cluster's release payload): $image"
  # A run made since the runner records the comparison carries it; it was
  # taken when the tag pointed where it did during the run.
  if [[ -n "$(field "$run" 'Red Hat image')" ]]; then
    echo "Red Hat's tests image when the run started: $(field "$run" 'Red Hat image')"
    return 0
  fi
  oc="$(command -v oc || ls "$SCRIPT_DIR"/aws/bin/*/oc 2>/dev/null | head -n 1 || true)"
  if [[ -z "${PULL_SECRET_FILE:-}" || -z "$oc" ]]; then
    echo "$redhat: not resolved (run with PULL_SECRET_FILE to compare)"
    return 0
  fi
  echo
  echo "\$ oc image info --filter-by-os=linux/amd64 $redhat"
  "$oc" image info --filter-by-os=linux/amd64 -a "$PULL_SECRET_FILE" "$redhat" 2>&1 |
    grep -E '^(Name|Digest|Media Type|Created|OS|Arch)|io.openshift.build.commit.id|version=' || true
  if [[ "$("$oc" image info --filter-by-os=linux/amd64 -a "$PULL_SECRET_FILE" "$redhat" -o json 2>/dev/null |
    python3 -I -c 'import json, sys; print(json.load(sys.stdin)["digest"])' 2>/dev/null)" == "${image##*@}" ]]; then
    echo
    echo "$redhat is the image the run used (digest ${image##*@})."
  else
    echo
    echo "$redhat does not resolve to the run's digest ${image##*@}."
  fi
}

# summarize writes the summary a reviewer reads first: what ran on what, and
# the counts the JUnit files and the checkup's ConfigMap report.
summarize() {
  local os="$1" main="$2" multi="$3" level2="$4" perf="${5:-}"
  python3 -I - "$os" "$main" "$multi" "$level2" "$perf" <<'PY'
import glob, re, sys
import xml.etree.ElementTree as ET

os_name, main, multi, level2, perf = sys.argv[1:]
profiles = [("main", main), ("block-multinode", multi)] + ([("performance", perf)] if perf else [])

def info(run):
    out = {}
    for line in open(f"{run}/run-info.txt"):
        name, _, value = line.partition(":")
        out.setdefault(name.strip(), value.strip())
    return out

def counts(run):
    suite = ET.parse(glob.glob(f"{run}/junit/junit_e2e_*.xml")[0]).getroot()
    if suite.tag == "testsuites":
        suite = suite[0]
    tests, skipped, failures = (int(suite.get(k, 0)) for k in ("tests", "skipped", "failures"))
    log = open(f"{run}/openshift-tests.log").read()
    storage = re.findall(r"^(\d+) pass, (\d+) flaky, (\d+) skip", log, re.M)
    if storage:
        return tests, skipped, failures, "%s pass, %s flaky, %s skip" % storage[-1]
    # OpenShift 5 no longer prints that line; every test still gets one of its
    # own, which are counted instead.
    lines = re.findall(r"^(passed|failed|skipped): ", log, re.M)
    if lines:
        return tests, skipped, failures, "%d pass, %d fail, %d skip (counted per test)" % (
            lines.count("passed"), lines.count("failed"), lines.count("skipped"))
    return tests, skipped, failures, None

def checkup(run):
    # The ConfigMap's data, read without a YAML library: one key per line,
    # quoted or not, and a "|-" block for a value of several lines.
    values, key = {}, None
    for line in open(f"{run}/storage-checkup-config.yaml"):
        m = re.match(r"  (status\.[\w.]+):(?: (.*))?$", line.rstrip("\n"))
        if m:
            key, value = m.group(1), (m.group(2) or "").strip()
            if value in ("|-", "|"):
                values[key] = []
            else:
                values[key] = value[1:-1] if value[:1] in "'\"" and value[-1:] == value[:1] else value
                key = None
        elif key and line.startswith("    "):
            values[key].append(line.strip())
        else:
            key = None
    return {k: "; ".join(v) if isinstance(v, list) else v for k, v in values.items()}

m, b, l2 = info(main), info(multi), info(level2)
print(f"# simplyblock: OpenShift CSI certification, {os_name}\n")
print("| Item | Value |")
print("|---|---|")
for label, key in (("OpenShift", "OpenShift"), ("Workers", "workers"), ("Transparent huge pages", "THP"),
                   ("simplyblock", "simplyblock"), ("Storage class", "storage class"),
                   ("Snapshot class", "snapshot class"), ("Level 1 tests image", "tests image")):
    print(f"| {label} | {m.get(key, '')} |")
print(f"| OpenShift Virtualization | {l2.get('Virtualization', '')} |")
print(f"| Level 2 checkup image | {l2.get('checkup image', '')} |")

print("\n## Level 1: OpenShift CSI Certified\n")
print("| Profile | Run (UTC) | JUnit tests | Passed | Skipped | Failed | openshift-tests summary |")
print("|---|---|---|---|---|---|---|")
for profile, run in profiles:
    tests, skipped, failures, storage = counts(run)
    stamp = run.rstrip("/").rsplit("-", 1)[-1]
    summary = storage or "none: the log ends before openshift-tests printed it"
    print(f"| {profile} | {stamp} | {tests} | {tests - skipped - failures} | {skipped} | {failures} | {summary} |")
print(f"\nThe main profile includes the SCSI LUN overflow test with {m.get('LUN stress', '')}.")
left_out = b.get("left out")
if left_out:
    print(f"The block-multinode profile leaves out {left_out}.")
print("The JUnit counts include openshift-tests' own checks beside the storage tests, which is why")
print("they are higher than the summary openshift-tests prints for the storage tests alone.")
print("Each profile's directory holds `results.txt` (the openshift-tests output), the JUnit results,")
print("the TestDriver manifests, and `run-info.txt`; `clusterversion.yaml` is the cluster's version object.")

# Why the suite skipped what it skipped, from the JUnit skip messages. Red Hat
# asks for an explanation of every test that does not apply.
WHY = [
    (r'volume type "PreprovisionedPV"|volume type "InlineVolume"',
     "Not run for any external driver: the suite's TestDriver manifest harness runs dynamically provisioned and ephemeral patterns only (test/e2e/storage/external)"),
    (r'volume type "CSIInlineVolume"',
     "CSI ephemeral inline volumes are not offered: their parameters come from the pod spec, outside StorageClass policy and claim quotas; generic ephemeral volumes are supported and tested"),
    (r"doesn't support ntfs|doesn't support extN", "Filesystems the driver does not serve; ext4 and xfs are declared and tested"),
    (r"VolumeAttributesClass|volume modify stress", "No ControllerModifyVolume: a volume's QoS is set at creation"),
    (r"does not support topology", "Topology was not declared in this run's manifest; the driver reports the zone and places volumes by it, and later manifests declare it"),
    (r"doesn't support RWX", "ReadWriteMany is declared in the block-multinode profile (raw block); filesystem ReadWriteMany is served only by a pNFS class, not under test"),
    (r"does not support ROX", "ReadOnlyMany is declared in the block-multinode profile (raw block); for a filesystem it is refused (see the product documentation)"),
    (r"SELinuxMount", "seLinuxMount is not enabled on the CSIDriver; volumes are relabeled by the container runtime"),
    (r"volume limits|volumeLimits", "NodeGetInfo reports no per-node volume limit"),
    (r"storage capacity", "No GetCapacity: storage capacity tracking is not implemented"),
    (r"group snapshots", "OpenShift 4.22 serves no groupsnapshot.storage.k8s.io API; group snapshots are optional from 4.23"),
    (r"performance test options", "Performance tests belong to the enterprise-grade performance tier (Level 3)"),
    (r"mount option", "Mount options were not declared in this run's manifest; the driver passes them to the mount, and later manifests declare them"),
]

def skips(run):
    suite = ET.parse(glob.glob(f"{run}/junit/junit_e2e_*.xml")[0]).getroot()
    reasons = {}
    for case in suite.iter("testcase"):
        skip = case.find("skipped")
        if skip is None:
            continue
        msg = re.sub(r"\s+", " ", (skip.get("message") or skip.text or "")).strip()
        msg = re.sub(r"^skip \[[^\]]+\]: ", "", msg)
        why = next((w for pattern, w in WHY if re.search(pattern, msg)),
                   "Not applicable to the test pattern (the suite's own condition)")
        reasons.setdefault(why, [0, msg])[0] += 1
    return reasons

print("\n### Skipped tests\n")
print("Undeclared capabilities are skipped rather than failed. Every skip, grouped by reason:\n")
print("| Profile | Tests | Reason | Example skip message |")
print("|---|---|---|---|")
for profile, run in profiles:
    for why, (n, msg) in sorted(skips(run).items(), key=lambda kv: -kv[1][0]):
        print(f"| {profile} | {n} | {why} | {msg[:120].replace('|', '/')} |")

def monitor_failures(run):
    out = {}
    for path in glob.glob(f"{run}/junit/e2e-monitor-tests_*.xml"):
        for case in ET.parse(path).getroot().iter("testcase"):
            if case.find("failure") is not None:
                m = re.search(r"ns/([a-z0-9-]+)", case.get("name", ""))
                out.setdefault(m.group(1) if m else "(cluster-wide)", []).append(case.get("name", ""))
    return out

shown = False
for profile, run in profiles:
    fails = monitor_failures(run)
    if not fails:
        continue
    if not shown:
        print("\n### Monitor tests\n")
        print("openshift-tests also runs monitor tests, which watch the whole cluster during the run, and")
        print("fails the run when one fails. The ones that failed concern the platform's own components;")
        print("none names simplyblock, its namespace, or a test namespace. The full list is in")
        print("`junit/e2e-monitor-tests_*.xml`.\n")
        print("| Profile | Failed | Namespaces (failures) |")
        print("|---|---|---|")
        shown = True
    total = sum(len(v) for v in fails.values())
    spread = ", ".join("%s (%d)" % (ns, len(v)) for ns, v in sorted(fails.items(), key=lambda kv: -len(kv[1])))
    print(f"| {profile} | {total} | {spread} |")

print("\n### Environment notes\n")
print("- Storage protocol: NVMe/TCP, the only one the driver serves. Architecture: x86_64.")
print("- The tests image is the cluster's release payload `tests` image; `tests-image.txt` relates it to")
print("  `registry.redhat.io/openshift%s/ose-tests-rhel9`, which Red Hat's procedure runs." % m.get("OpenShift", "4").split(".")[0])
thp = m.get("THP", "")
if thp.startswith("off"):
    print("- Transparent huge pages are off on the workers, the workaround for a RHEL 9 kernel defect in")
    print("  hardened usercopy (reported to Red Hat); RHCOS 10 workers run with the kernel default.")

c = checkup(level2)
print("\n## Level 2: OpenShift Virtualization CSI Certified\n")
print("| Item | Value |")
print("|---|---|")
print(f"| Run (UTC) | {level2.rstrip('/').rsplit('-', 1)[-1]} |")
for key in sorted(c):
    print(f"| `{key}` | {c[key]} |")
print("\n`storage-checkup-config.yaml` is the checkup's result ConfigMap.")
PY
}

found=""
for dir in "$RESULTS"/*/; do
  os="$(basename "$dir")"
  [[ "$os" == submission ]] && continue
  package_os "$os"
  found=yes
done
[[ -n "$found" ]] || die "$RESULTS holds no <os>/ directory of runs"
