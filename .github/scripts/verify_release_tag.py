#!/usr/bin/env python3
"""Verify HEAD is checked out at an exact v* SemVer tag (G-0011 R1-R2, G-0012 R1)."""

from __future__ import annotations

import os
import re
import subprocess
import sys
from collections.abc import Mapping

SEMVER_TAG_RE = re.compile(
    r"^v(0|[1-9]\d*)\.(0|[1-9]\d*)\.(0|[1-9]\d*)(?:-[0-9A-Za-z.-]+)?$"
)


def parse_release_tag(tag: str) -> tuple[str, bool]:
    """Validate a v* SemVer tag and return (version_without_v, is_prerelease)."""
    cleaned = tag.strip()
    match = SEMVER_TAG_RE.match(cleaned)
    if not match:
        raise ValueError(
            f"release tag {cleaned!r} is not valid SemVer (expected vMAJOR.MINOR.PATCH[-prerelease])"
        )
    major = int(match.group(1))
    version = cleaned[1:]
    is_prerelease = major == 0 or "-" in version
    return version, is_prerelease


def resolve_exact_tag() -> str:
    """Return the exact git tag pointing at HEAD or raise ValueError."""
    result = subprocess.run(
        ["git", "describe", "--tags", "--exact-match"],
        text=True,
        capture_output=True,
    )
    if result.returncode != 0:
        sha = subprocess.run(
            ["git", "rev-parse", "--short", "HEAD"],
            text=True,
            capture_output=True,
        ).stdout.strip()
        raise ValueError(
            f"release must run on a v* tag ref (got {sha or 'unknown'}); run the 'tag' workflow to cut one"
        )
    return result.stdout.strip()


def write_github_output(output_path: str | None, values: Mapping[str, str]) -> None:
    """Append key=value pairs to GITHUB_OUTPUT when configured."""
    if not output_path:
        return
    with open(output_path, "a", encoding="utf-8") as handle:
        for key, value in values.items():
            handle.write(f"{key}={value}\n")


def main() -> int:
    try:
        tag = resolve_exact_tag()
        version, is_prerelease = parse_release_tag(tag)
        print(f"Verified release tag: {tag} (version={version}, prerelease={str(is_prerelease).lower()})")
        write_github_output(
            os.environ.get("GITHUB_OUTPUT"),
            {
                "tag": tag,
                "version": version,
                "prerelease": "true" if is_prerelease else "false",
            },
        )
    except ValueError as exc:
        print(f"::error::{exc}")
        return 1
    return 0


if __name__ == "__main__":
    sys.exit(main())
