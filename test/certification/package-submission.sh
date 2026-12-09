#!/usr/bin/env bash
# SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
# SPDX-License-Identifier: Apache-2.0

# Builds the Level 1 and Level 2 submission packages from collected runs, one
# per worker operating system, the way Red Hat asks for them:
#
#   Level 1  the test output (results.txt), the JUnit results, the cluster's
#            version object, and the identity of the tests image, for both
#            profiles (main and block-multinode)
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
# Usage:
#   ./package-submission.sh [results dir]     (default: results/ next to this script)
#
# Output: <results>/submission/<os>/{level1,level2}/, SUMMARY.md beside them,
# and <results>/submission/simplyblock-<os>-level{1,2}.tar.gz.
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
  [[ "$(cat "$run/exit-code" 2>/dev/null)" == 0 ]] || die "$run: openshift-tests did not exit 0"
  grep -q 'rehearsal' "$run/run-info.txt" && die "$run: a rehearsal, not a submission run"
  [[ "$(field "$run" 'LUN stress')" == "260 pods" ]] || die "$run: the LUN stress test did not run with 260 pods"
  compgen -G "$run/junit/junit_e2e_*.xml" >/dev/null || die "$run: no junit_e2e file"
}

package_os() {
  local os="$1" src="$RESULTS/$1" main multi level2 dest version l2version profile run
  main="$(newest_run "$src" level1-main-)"
  multi="$(newest_run "$src" level1-block-multinode-)"
  level2="$(newest_run "$src" level2-)"
  [[ -n "$main" && -n "$multi" && -n "$level2" ]] ||
    die "$src: needs a level1-main-, a level1-block-multinode-, and a level2- run"
  check_level1 "$main"
  check_level1 "$multi"
  grep -q 'status.succeeded: "true"' "$level2/storage-checkup-config.yaml" ||
    die "$level2: the checkup did not succeed"

  # Level 1 and Level 2 run on one cluster, so they report one version, one
  # worker image, and one simplyblock release.
  version="$(field "$main" OpenShift)"
  l2version="$(field "$level2" OpenShift)"
  for run in "$multi" "$level2"; do
    for f in OpenShift workers simplyblock; do
      [[ "$(field "$run" "$f")" == "$(field "$main" "$f")" ]] ||
        die "$run: $f differs from $main: $(field "$run" "$f")"
    done
  done
  [[ "$version" == "$l2version" ]] || die "$level2: OpenShift $l2version, Level 1 ran on $version"

  dest="$OUT/$os"
  rm -rf "$dest"
  mkdir -p "$dest/level1" "$dest/level2"
  for profile in main block-multinode; do
    run="$main"
    [[ "$profile" == block-multinode ]] && run="$multi"
    mkdir -p "$dest/level1/$profile/junit"
    cp "$run/openshift-tests.log" "$dest/level1/$profile/results.txt"
    cp "$run"/junit/junit_e2e_*.xml "$dest/level1/$profile/junit/"
    cp "$run/run-info.txt" "$run/manifest.yaml" "$run/ocp-manifest.yaml" "$dest/level1/$profile/"
    [[ -f "$run/tests.txt" ]] && cp "$run/tests.txt" "$dest/level1/$profile/"
  done
  # The Level 1 runner records the version object since 2026-12-09; earlier
  # runs take it from the Level 2 run on the same cluster, checked above.
  if [[ -f "$main/clusterversion.yaml" ]]; then
    cp "$main/clusterversion.yaml" "$dest/level1/"
  else
    cp "$level2/clusterversion.yaml" "$dest/level1/"
  fi
  cp "$level2"/{storage-checkup-config.yaml,run-info.txt,clusterversion.yaml,virtualization-csv.yaml,storageprofiles.yaml,checkup.log} "$dest/level2/"

  summarize "$os" "$main" "$multi" "$level2" >"$dest/SUMMARY.md"
  tar -czf "$OUT/simplyblock-$os-level1.tar.gz" -C "$dest" level1 SUMMARY.md
  tar -czf "$OUT/simplyblock-$os-level2.tar.gz" -C "$dest" level2 SUMMARY.md
  echo "$os: $dest, $OUT/simplyblock-$os-level1.tar.gz, $OUT/simplyblock-$os-level2.tar.gz"
}

# summarize writes the summary a reviewer reads first: what ran on what, and
# the counts the JUnit files and the checkup's ConfigMap report.
summarize() {
  local os="$1" main="$2" multi="$3" level2="$4"
  python3 -I - "$os" "$main" "$multi" "$level2" <<'PY'
import glob, re, sys
import xml.etree.ElementTree as ET

os_name, main, multi, level2 = sys.argv[1:]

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
    storage = re.findall(r"^(\d+) pass, (\d+) flaky, (\d+) skip", open(f"{run}/openshift-tests.log").read(), re.M)
    return tests, skipped, failures, storage[-1] if storage else None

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
for profile, run in (("main", main), ("block-multinode", multi)):
    tests, skipped, failures, storage = counts(run)
    stamp = run.rstrip("/").rsplit("-", 1)[-1]
    summary = (f"{storage[0]} pass, {storage[1]} flaky, {storage[2]} skip" if storage
               else "none: the log ends before openshift-tests printed it")
    print(f"| {profile} | {stamp} | {tests} | {tests - skipped - failures} | {skipped} | {failures} | {summary} |")
print(f"\nThe main profile includes the SCSI LUN overflow test with {m.get('LUN stress', '')}.")
left_out = b.get("left out")
if left_out:
    print(f"The block-multinode profile leaves out {left_out}.")
print("The JUnit counts include openshift-tests' own checks beside the storage tests, which is why")
print("they are higher than the summary openshift-tests prints for the storage tests alone.")
print("Each profile's directory holds `results.txt` (the openshift-tests output), the JUnit results,")
print("the TestDriver manifests, and `run-info.txt`; `clusterversion.yaml` is the cluster's version object.")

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
