#!/usr/bin/env python3
# SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
# SPDX-License-Identifier: Apache-2.0

"""Fails when a workflow's run: script expands a ref name or an input in place.

GitHub substitutes ${{ ... }} into a run: script before the shell parses it, so
a branch or tag name that carries $(...), backticks, or a quote becomes shell
code. Those values reach the script through env: and are read as "$VAR"
instead. This check covers every workflow under .github/workflows and every
composite action under .github/actions, and lives beside them because it
checks nothing else.

Regression: #197 - ref names were interpolated into run scripts.

Usage: check-run-expressions.py [repository root]
"""

import pathlib
import re
import sys

import yaml

EXPRESSION = re.compile(r"\$\{\{(.*?)\}\}", re.DOTALL)

# The contexts a person who can push a branch, cut a tag, or start a run
# chooses the value of. A step output named branch carries a raw branch name.
FORBIDDEN = re.compile(
    r"\bgithub\.(ref|ref_name|head_ref|base_ref)\b"
    r"|\bgithub\.event\."
    r"|\binputs\."
    r"|\bsteps\.[\w-]+\.outputs\.branch\b"
)


def steps_of(steps, where):
    """Yields (location, script) for every step in steps that has a run: script."""
    for index, step in enumerate(steps or []):
        if isinstance(step, dict) and isinstance(step.get("run"), str):
            yield f"{where} step {step.get('name') or step.get('id') or index!r}", step["run"]


def run_scripts(document):
    """Yields (location, script) for every run: script of a workflow or a composite action."""
    for job_id, job in (document.get("jobs") or {}).items():
        yield from steps_of(job.get("steps"), f"jobs.{job_id}")
    runs = document.get("runs")
    if isinstance(runs, dict):
        yield from steps_of(runs.get("steps"), "runs")


def main():
    root = pathlib.Path(sys.argv[1] if len(sys.argv) > 1 else ".")
    files = sorted((root / ".github" / "workflows").glob("*.y*ml"))
    files += sorted((root / ".github" / "actions").glob("*/action.y*ml"))
    findings = []
    for path in files:
        document = yaml.safe_load(path.read_text(encoding="utf-8"))
        for where, script in run_scripts(document):
            for expression in EXPRESSION.findall(script):
                if FORBIDDEN.search(expression):
                    findings.append(f"{path.relative_to(root).as_posix()} {where}: ${{{{{expression}}}}}")
    for finding in findings:
        print(finding)
    if findings:
        print(f"{len(findings)} run: script(s) expand a ref name or an input in place; pass it through env:")
        return 1
    print(f"run-expressions: {len(files)} files, no ref name or input expanded in a run: script")
    return 0


if __name__ == "__main__":
    sys.exit(main())
