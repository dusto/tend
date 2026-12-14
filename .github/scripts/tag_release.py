#!/usr/bin/env python3
"""Compute, push, and dispatch the next SemVer release tag (G-0011 R2, G-0012 R1)."""

from __future__ import annotations

import argparse
import json
import os
import re
import subprocess
import sys
from collections.abc import Iterable, Mapping, Sequence

BUMP_LEVELS = ("patch", "minor", "major")
STABLE_SEMVER_RE = re.compile(r"^v(0|[1-9]\d*)\.(0|[1-9]\d*)\.(0|[1-9]\d*)$")


def determine_bump(
    event_name: str,
    input_bump: str,
    pr_labels: Sequence[str],
) -> str:
    """Resolve bump level from workflow_dispatch input or merged PR labels."""
    if event_name == "workflow_dispatch":
        bump = input_bump.strip()
        if bump not in BUMP_LEVELS:
            raise ValueError(f"invalid workflow_dispatch bump level: {input_bump!r}")
        return bump

    label_set = {label.strip() for label in pr_labels}
    if "release:major" in label_set:
        return "major"
    if "release:minor" in label_set:
        return "minor"
    if "release:patch" in label_set:
        return "patch"
    raise ValueError("merged PR does not carry a release:patch|minor|major label")


def parse_stable_semver(tag: str) -> tuple[int, int, int] | None:
    """Parse a strict vMAJOR.MINOR.PATCH tag or return None."""
    match = STABLE_SEMVER_RE.match(tag.strip())
    if not match:
        return None
    return int(match.group(1)), int(match.group(2)), int(match.group(3))


def compute_next_tag(existing_tags: Iterable[str], bump: str) -> tuple[str, str]:
    """Return (latest_tag, next_tag) for the requested bump level."""
    if bump not in BUMP_LEVELS:
        raise ValueError(f"unknown bump level: {bump!r}")

    tag_list = [t.strip() for t in existing_tags if t.strip()]
    parsed = [
        (ver, tag)
        for tag in tag_list
        if (ver := parse_stable_semver(tag)) is not None
    ]
    if parsed:
        (major, minor, patch), latest = max(parsed, key=lambda item: item[0])
    else:
        major, minor, patch, latest = 0, 0, 0, "v0.0.0"

    if bump == "major":
        major, minor, patch = major + 1, 0, 0
    elif bump == "minor":
        minor, patch = minor + 1, 0
    else:
        patch += 1

    next_tag = f"v{major}.{minor}.{patch}"
    if next_tag in set(tag_list):
        raise ValueError(f"tag {next_tag} already exists")
    return latest, next_tag


def write_github_output(output_path: str | None, values: Mapping[str, str]) -> None:
    """Append key=value pairs to GITHUB_OUTPUT when configured."""
    if not output_path:
        return
    with open(output_path, "a", encoding="utf-8") as handle:
        for key, value in values.items():
            handle.write(f"{key}={value}\n")


def run_cmd(args: Sequence[str]) -> str:
    """Run a subprocess command and return stdout, raising on non-zero exit."""
    result = subprocess.run(args, check=True, text=True, capture_output=True)
    return result.stdout


def list_git_tags() -> list[str]:
    """Return all v* git tags in the local repository."""
    out = run_cmd(["git", "tag", "-l", "v*"])
    return [line.strip() for line in out.splitlines() if line.strip()]


def tag_exists_in_git(tag: str) -> bool:
    """Return True if refs/tags/<tag> already exists."""
    result = subprocess.run(
        ["git", "rev-parse", "-q", "--verify", f"refs/tags/{tag}"],
        text=True,
        capture_output=True,
    )
    return result.returncode == 0


def create_push_and_dispatch(tag: str, workflow: str) -> None:
    """Create annotated tag, push to origin, and dispatch the release workflow."""
    if tag_exists_in_git(tag):
        raise ValueError(f"tag {tag} already exists")
    run_cmd(["git", "config", "user.name", "github-actions[bot]"])
    run_cmd(["git", "config", "user.email", "github-actions[bot]@users.noreply.github.com"])
    run_cmd(["git", "tag", "-a", tag, "-m", f"Release {tag}"])
    run_cmd(["git", "push", "origin", tag])
    run_cmd(["gh", "workflow", "run", workflow, "--ref", tag])


def parse_labels_json(raw: str) -> list[str]:
    """Parse PR_LABELS_JSON environment variable into a list of label strings."""
    text = raw.strip()
    if not text:
        return []
    parsed = json.loads(text)
    if not isinstance(parsed, list) or not all(isinstance(x, str) for x in parsed):
        raise ValueError("PR_LABELS_JSON must be a JSON array of strings")
    return parsed


def main(argv: list[str] | None = None) -> int:
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument(
        "--workflow",
        default="release.yml",
        help="Release workflow filename to dispatch (default: release.yml)",
    )
    parser.add_argument(
        "--dry-run",
        action="store_true",
        help="Compute and print the next tag without pushing or dispatching",
    )
    args = parser.parse_args(argv)

    try:
        event_name = os.environ.get("EVENT_NAME", "")
        input_bump = os.environ.get("INPUT_BUMP", "")
        pr_labels = parse_labels_json(os.environ.get("PR_LABELS_JSON", ""))
        bump = determine_bump(event_name, input_bump, pr_labels)
        latest, next_tag = compute_next_tag(list_git_tags(), bump)
        print(f"Next tag: {next_tag} (from {latest}, {bump} bump)")
        write_github_output(
            os.environ.get("GITHUB_OUTPUT"),
            {"bump": bump, "tag": next_tag},
        )
        if not args.dry_run:
            create_push_and_dispatch(next_tag, args.workflow)
    except (ValueError, json.JSONDecodeError, subprocess.CalledProcessError) as exc:
        detail = exc.stderr.strip() if isinstance(exc, subprocess.CalledProcessError) and exc.stderr else str(exc)
        print(f"::error::{detail}")
        return 1
    return 0


if __name__ == "__main__":
    sys.exit(main())
