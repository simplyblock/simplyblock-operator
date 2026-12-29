# SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
# SPDX-License-Identifier: Apache-2.0

# Prepares OpenShift Virtualization for a run that clones golden images into the
# class under test, for the Level 2 and Level 3 runners, which source this
# file. Both the KubeVirt storage checkup and the Level 3 harness clone VMs from
# the golden images, and both fail when those live on another class: the
# checkup tests the wrong class, and the harness cannot snapshot a source whose
# provisioner is not the snapshot class's driver.

VIRT_DEFAULT="storageclass.kubevirt.io/is-default-virt-class"

# ensure_virt_default makes <class> the default virtualization class, which is
# where CDI imports the golden images, and prints what it found or did. It
# refuses when another class holds the annotation, since moving it would change
# what the cluster's own VMs are provisioned on.
ensure_virt_default() {
  local class="$1" defaults
  defaults="$(oc get storageclass \
    -o jsonpath="{range .items[?(@.metadata.annotations.storageclass\.kubevirt\.io/is-default-virt-class==\"true\")]}{.metadata.name}{\"\\n\"}{end}")"
  case "$defaults" in
    "")
      oc annotate storageclass "$class" "$VIRT_DEFAULT=true" >/dev/null
      echo "set on $class by this run"
      ;;
    "$class")
      echo "$class, already"
      ;;
    *)
      echo "the default virtualization class is $(tr '\n' ' ' <<<"$defaults")rather than $class;" >&2
      echo "golden images would be imported there. Move the $VIRT_DEFAULT annotation first." >&2
      return 1
      ;;
  esac
}

# stale_golden_images prints every DataImportCron that is not up to date on
# <class>: not UpToDate, or imported to another class, which is what a cron
# imported before the class became the default reports until CDI imports again.
# No DataImportCron at all is not "all up to date": without a golden image
# neither the checkup nor the harness tests a VM.
stale_golden_images() {
  local class="$1" crons
  crons="$(oc get dataimportcron -A \
    -o jsonpath='{range .items[*]}{.metadata.namespace}/{.metadata.name} {.status.conditions[?(@.type=="UpToDate")].status} {.metadata.annotations.cdi\.kubevirt\.io/storage\.import\.storageClass}{"\n"}{end}')"
  if [[ -z "$crons" ]]; then
    echo "(no DataImportCron yet)"
    return 0
  fi
  awk -v class="$class" '$2 != "True" || $3 != class {print $1 " (" ($3 == "" ? "no class" : $3) ")"}' <<<"$crons"
}

# wait_golden_images waits up to <seconds> for every golden image to be up to
# date on <class>, polling every <poll> seconds, and returns 1 at the deadline.
wait_golden_images() {
  local class="$1" wait="$2" poll="$3" deadline stale
  deadline=$((SECONDS + wait))
  stale="$(stale_golden_images "$class")"
  while [[ -n "$stale" && $SECONDS -lt $deadline ]]; do
    echo "waiting for golden images on $class: $(tr '\n' ' ' <<<"$stale")"
    sleep "$poll"
    stale="$(stale_golden_images "$class")"
  done
  if [[ -n "$stale" ]]; then
    echo "golden images not up to date on $class after ${wait}s: $(tr '\n' ' ' <<<"$stale")" >&2
    return 1
  fi
}
