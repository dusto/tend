"""Unit tests for .github/scripts release automation (G-0012 R2)."""

from __future__ import annotations

import os
import tempfile
import unittest
from pathlib import Path
from unittest import mock

import tag_release
import verify_release_tag


class TagReleaseTests(unittest.TestCase):
    def test_determine_bump_workflow_dispatch(self) -> None:
        for bump in ("patch", "minor", "major"):
            self.assertEqual(tag_release.determine_bump("workflow_dispatch", bump, []), bump)
        with self.assertRaises(ValueError):
            tag_release.determine_bump("workflow_dispatch", "invalid", [])

    def test_determine_bump_pr_label_precedence(self) -> None:
        self.assertEqual(
            tag_release.determine_bump("pull_request", "", ["release:patch", "release:major"]),
            "major",
        )
        self.assertEqual(
            tag_release.determine_bump("pull_request", "", ["release:patch", "release:minor"]),
            "minor",
        )
        self.assertEqual(
            tag_release.determine_bump("pull_request", "", ["docs", "release:patch"]),
            "patch",
        )
        with self.assertRaises(ValueError):
            tag_release.determine_bump("pull_request", "", ["docs"])

    def test_compute_next_tag_from_empty(self) -> None:
        self.assertEqual(tag_release.compute_next_tag([], "patch"), ("v0.0.0", "v0.0.1"))
        self.assertEqual(tag_release.compute_next_tag([], "minor"), ("v0.0.0", "v0.1.0"))
        self.assertEqual(tag_release.compute_next_tag([], "major"), ("v0.0.0", "v1.0.0"))

    def test_compute_next_tag_numeric_ordering_and_ignores_prerelease(self) -> None:
        tags = ["v0.2.0", "v0.10.1", "v0.9.9", "v0.11.0-rc.1", "not-a-tag"]
        self.assertEqual(tag_release.compute_next_tag(tags, "patch"), ("v0.10.1", "v0.10.2"))
        self.assertEqual(tag_release.compute_next_tag(tags, "minor"), ("v0.10.1", "v0.11.0"))
        self.assertEqual(tag_release.compute_next_tag(tags, "major"), ("v0.10.1", "v1.0.0"))

    def test_parse_labels_json(self) -> None:
        self.assertEqual(tag_release.parse_labels_json(""), [])
        self.assertEqual(
            tag_release.parse_labels_json('["release:minor", "ci"]'),
            ["release:minor", "ci"],
        )
        with self.assertRaises(ValueError):
            tag_release.parse_labels_json('{"not": "a list"}')

    def test_main_dry_run_writes_github_output(self) -> None:
        with tempfile.TemporaryDirectory() as tmpdir:
            out_file = Path(tmpdir) / "github_output.txt"
            env = {
                "EVENT_NAME": "pull_request",
                "INPUT_BUMP": "",
                "PR_LABELS_JSON": '["release:minor"]',
                "GITHUB_OUTPUT": str(out_file),
            }
            with mock.patch.dict(os.environ, env, clear=False), mock.patch.object(
                tag_release, "list_git_tags", return_value=["v0.1.0"]
            ), mock.patch.object(tag_release, "create_push_and_dispatch") as push_mock:
                rc = tag_release.main(["--dry-run"])
            self.assertEqual(rc, 0)
            push_mock.assert_not_called()
            content = out_file.read_text(encoding="utf-8")
            self.assertIn("bump=minor\n", content)
            self.assertIn("tag=v0.2.0\n", content)


class VerifyReleaseTagTests(unittest.TestCase):
    def test_parse_release_tag(self) -> None:
        self.assertEqual(verify_release_tag.parse_release_tag("v0.1.0"), ("0.1.0", True))
        self.assertEqual(verify_release_tag.parse_release_tag("v1.0.0-rc.1"), ("1.0.0-rc.1", True))
        self.assertEqual(verify_release_tag.parse_release_tag("v1.2.3"), ("1.2.3", False))

    def test_parse_release_tag_rejects_invalid(self) -> None:
        for bad in ("0.1.0", "v1.2", "v01.0.0", "release-1", ""):
            with self.assertRaises(ValueError):
                verify_release_tag.parse_release_tag(bad)

    def test_main_writes_outputs(self) -> None:
        with tempfile.TemporaryDirectory() as tmpdir:
            out_file = Path(tmpdir) / "github_output.txt"
            with mock.patch.dict(os.environ, {"GITHUB_OUTPUT": str(out_file)}, clear=False), mock.patch.object(
                verify_release_tag, "resolve_exact_tag", return_value="v0.2.0"
            ):
                rc = verify_release_tag.main()
            self.assertEqual(rc, 0)
            content = out_file.read_text(encoding="utf-8")
            self.assertIn("tag=v0.2.0\n", content)
            self.assertIn("version=0.2.0\n", content)
            self.assertIn("prerelease=true\n", content)

    def test_main_fails_when_not_on_tag(self) -> None:
        with mock.patch.object(
            verify_release_tag, "resolve_exact_tag", side_effect=ValueError("not a tag")
        ):
            self.assertEqual(verify_release_tag.main(), 1)


if __name__ == "__main__":
    unittest.main()
