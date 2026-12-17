#!/usr/bin/env python3
# SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
# SPDX-License-Identifier: Apache-2.0

"""Fails when a workflow action or a Dockerfile base image is not pinned.

A tag such as actions/checkout@v4 or golang:1.27 can be moved by whoever
publishes it, so two builds of the same commit can run different code. Every
third-party action is pinned to a full commit SHA with its version as a
trailing comment (uses: owner/repo@<sha> # v1.2.3), and every base image to a
digest with its tag kept for readability (FROM image:tag@sha256:...).
Dependabot (.github/dependabot.yml) moves both forward. This check lives
beside the workflows because the workflows are most of what it reads.

Not checked, because no digest applies: local actions (uses: ./...), FROM
scratch, FROM a stage of the same Dockerfile, and FROM ${ARG}, whose value is
the build's input rather than the file's.

Regression: #202 - actions and base images were pinned to mutable tags.

Usage: check-pinned-refs.py [repository root]
"""

import pathlib
import re
import sys

USES = re.compile(r"^\s*(?:-\s+)?uses:\s*['\"]?([^'\"\s#]+)['\"]?\s*(#.*)?$")
PINNED_ACTION = re.compile(r"^[^/@\s]+/[^@\s]+@[0-9a-f]{40}$")
PINNED_DOCKER_ACTION = re.compile(r"^docker://\S+@sha256:[0-9a-f]{64}$")

FROM = re.compile(r"^\s*FROM\s+(?:--platform=\S+\s+)?(\S+)(?:\s+AS\s+(\S+))?\s*$", re.IGNORECASE)
PINNED_IMAGE = re.compile(r"@sha256:[0-9a-f]{64}$")


def action_findings(path, rel):
    """Yields a finding for every uses: line in path that is not pinned to a commit SHA."""
    for number, line in enumerate(path.read_text(encoding="utf-8").splitlines(), 1):
        match = USES.match(line)
        if not match:
            continue
        ref, comment = match.group(1), match.group(2)
        if ref.startswith("./"):
            continue
        if ref.startswith("docker://"):
            if not PINNED_DOCKER_ACTION.match(ref):
                yield f"{rel}:{number}: {ref} is not pinned to a digest"
            continue
        if not PINNED_ACTION.match(ref):
            yield f"{rel}:{number}: {ref} is not pinned to a commit SHA"
        elif not (comment or "").strip("# "):
            yield f"{rel}:{number}: {ref} has no '# <version>' comment"


def image_findings(path, rel):
    """Yields a finding for every FROM line in path whose image is not pinned to a digest."""
    stages = set()
    for number, line in enumerate(path.read_text(encoding="utf-8").splitlines(), 1):
        match = FROM.match(line)
        if not match:
            continue
        image, stage = match.group(1), match.group(2)
        if stage:
            stages.add(stage.lower())
        if image == "scratch" or image.lower() in stages or image.startswith("$"):
            continue
        if not PINNED_IMAGE.search(image):
            yield f"{rel}:{number}: FROM {image} is not pinned to a digest"


def dockerfiles(root):
    """Every Dockerfile in the repository, skipping vendored and generated trees."""
    skip = {".git", "node_modules", "vendor", "bin", "dist"}
    for path in sorted(root.rglob("*")):
        if not path.is_file() or skip.intersection(path.relative_to(root).parts):
            continue
        name = path.name.lower()
        if name.startswith("dockerfile") or name.endswith(".dockerfile") or name == "containerfile":
            yield path


def main():
    root = pathlib.Path(sys.argv[1] if len(sys.argv) > 1 else ".")
    workflows = sorted((root / ".github" / "workflows").glob("*.y*ml"))
    workflows += sorted((root / ".github" / "actions").glob("*/action.y*ml"))
    images = list(dockerfiles(root))
    findings = []
    for path in workflows:
        findings.extend(action_findings(path, path.relative_to(root).as_posix()))
    for path in images:
        findings.extend(image_findings(path, path.relative_to(root).as_posix()))
    for finding in findings:
        print(finding)
    if findings:
        print(f"{len(findings)} unpinned reference(s); pin actions to a commit SHA and images to a digest")
        return 1
    print(f"pinned-refs: {len(workflows)} workflow files and {len(images)} Dockerfiles, every reference pinned")
    return 0


if __name__ == "__main__":
    sys.exit(main())
