"""Offline regression coverage for audit dashboard synchronization."""

import json
import os
import subprocess
import tempfile
import textwrap
import unittest
import urllib.error
import urllib.parse
from pathlib import Path
from unittest.mock import patch

import sync_audit_dashboard as sync

COMMIT = "cce8a0b67bf97bd81da0e9e26d54325a66b6fcb3"
SOURCE = (
    "apiVersion: perses.dev/v1alpha2\nkind: PersesDashboard\n"
    "expr: " + sync.OLD_QUERY + "\n"
    'legend: "{{.user_username}} ${exclude_sa}"\n'
    "name: loki-datasource\n"
)


class SyncAuditDashboardTest(unittest.TestCase):
    def test_workflow_refreshes_stale_base_and_preserves_unchanged_branch(self):
        workflow = (
            Path(__file__).resolve().parents[1]
            / ".github/workflows/update-audit-dashboard.yml"
        ).read_text()
        publish = textwrap.dedent(workflow.rsplit("        run: |\n", 1)[1])
        mock_gh = """
gh() {
  case "$1 $2" in
    "api "*) echo 123 ;;
    "pr list") echo 1 ;;
    *) echo "Unexpected gh call: $*" >&2; return 1 ;;
  esac
}
"""
        branch = "auto/update-audit-dashboard"
        asset = "assets/active/logging/ocp-audit-log-viewer.upstream.yaml"
        cases = ((False, False), (False, True), (True, False))
        for stale_base, changed_snapshot in cases:
            with self.subTest(stale_base=stale_base, changed_snapshot=changed_snapshot):
                with tempfile.TemporaryDirectory() as directory:
                    root = Path(directory)
                    remote = root / "remote"
                    seed = root / "seed"
                    checkout = root / "checkout"
                    env = {
                        **os.environ,
                        "GIT_CONFIG_GLOBAL": os.devnull,
                        "GIT_CONFIG_NOSYSTEM": "1",
                        "APP_SLUG": "test-sync",
                    }

                    def git(*args, cwd=seed):
                        result = subprocess.run(
                            ["git", *args], cwd=cwd, env=env,
                            capture_output=True, text=True,
                        )
                        self.assertEqual(
                            result.returncode, 0, result.stdout + result.stderr
                        )
                        return result.stdout.strip()

                    git("init", "--quiet", "--bare", str(remote), cwd=root)
                    git("init", "--quiet", "--initial-branch=main", str(seed), cwd=root)
                    git("config", "user.name", "Test")
                    git("config", "user.email", "test@example.com")
                    git("remote", "add", "origin", str(remote))
                    source = seed / asset
                    source.parent.mkdir(parents=True)
                    source.write_text("original\n")
                    git("add", asset)
                    git("commit", "--quiet", "-m", "Initial main")
                    git("push", "--quiet", "origin", "main")
                    git("switch", "--quiet", "--create", branch)
                    source.write_text("upstream\n")
                    git("commit", "--quiet", "-am", "Previous sync")
                    git("push", "--quiet", "origin", branch)
                    previous = git("rev-parse", "HEAD")
                    git("switch", "--quiet", "main")
                    if stale_base:
                        source.write_text("overlapping main change\n")
                        git("commit", "--quiet", "-am", "Advance main")
                        git("push", "--quiet", "origin", "main")
                    base = git("rev-parse", "HEAD")
                    git(
                        "clone", "--quiet", "--no-local", "--depth=1",
                        "--single-branch", "--branch=main", str(remote), str(checkout),
                        cwd=root,
                    )
                    snapshot = "new upstream\n" if changed_snapshot else "upstream\n"
                    (checkout / asset).write_text(snapshot)
                    result = subprocess.run(
                        ["bash", "--noprofile", "--norc", "-e", "-o", "pipefail",
                         "-c", mock_gh + publish],
                        cwd=checkout, env=env, capture_output=True, text=True,
                    )
                    self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
                    current = git("--git-dir", str(remote), "rev-parse", branch)
                    self.assertEqual(
                        git("--git-dir", str(remote), "show", f"{current}:{asset}"),
                        snapshot.strip(),
                    )
                    self.assertEqual(
                        git(
                            "--git-dir", str(remote), "show",
                            "-s", "--format=%P", current,
                        ),
                        base,
                    )
                    if stale_base or changed_snapshot:
                        self.assertNotEqual(current, previous)
                    else:
                        self.assertEqual(current, previous)

    def test_transform_preserves_dashboard_and_corrects_resource_query(self):
        result = sync.transform(SOURCE, COMMIT)
        self.assertTrue(result.startswith(f"# Source: {sync.UPSTREAM}@{COMMIT}\n"))
        self.assertTrue(
            result.endswith(SOURCE.replace(sync.OLD_QUERY, sync.FIXED_QUERY))
        )
        self.assertIn("# Local fix:", result)

    def test_upstream_correction_is_accepted_without_local_fix(self):
        corrected = SOURCE.replace(sync.OLD_QUERY, sync.FIXED_QUERY)
        result = sync.transform(corrected, COMMIT)
        self.assertTrue(result.endswith(corrected))
        self.assertNotIn("# Local fix:", result)

    def test_changed_or_ambiguous_query_requires_review(self):
        for source in (SOURCE.replace(sync.OLD_QUERY, "new query"), SOURCE * 2):
            with self.subTest(source=source):
                with self.assertRaisesRegex(
                    ValueError, "Upstream Resource query changed"
                ):
                    sync.transform(source, COMMIT)

    def test_latest_sync_resolves_once_and_fetches_immutable_source(self):
        with tempfile.TemporaryDirectory() as directory:
            destination = Path(directory) / "dashboard.yaml"
            with patch.object(
                sync, "fetch", side_effect=[json.dumps([{"sha": COMMIT}]), SOURCE]
            ) as fetch:
                sync.sync_dashboard(destination)
            self.assertIn("sha=main", fetch.call_args_list[0].args[0])
            self.assertIn(
                urllib.parse.quote(sync.SOURCE_PATH, safe=""),
                fetch.call_args_list[0].args[0],
            )
            self.assertEqual(
                fetch.call_args_list[1].args[0],
                f"https://raw.githubusercontent.com/{sync.UPSTREAM}/"
                f"{COMMIT}/{sync.SOURCE_PATH}",
            )
            self.assertEqual(destination.read_text(), sync.transform(SOURCE, COMMIT))

    def test_verify_uses_pin_and_never_rewrites_snapshot(self):
        with tempfile.TemporaryDirectory() as directory:
            destination = Path(directory) / "dashboard.yaml"
            expected = sync.transform(SOURCE, COMMIT)
            for content in (expected, expected + "# unexpected local edit\n"):
                destination.write_text(content)
                with patch.object(sync, "fetch", return_value=SOURCE) as fetch:
                    if content == expected:
                        sync.sync_dashboard(destination, verify=True)
                    else:
                        with self.assertRaisesRegex(ValueError, "Dashboard differs"):
                            sync.sync_dashboard(destination, verify=True)
                self.assertEqual(
                    fetch.call_args.args[0],
                    f"https://raw.githubusercontent.com/{sync.UPSTREAM}/"
                    f"{COMMIT}/{sync.SOURCE_PATH}",
                )
                self.assertEqual(destination.read_text(), content)

    def test_fetch_or_transform_failure_leaves_snapshot_untouched(self):
        with tempfile.TemporaryDirectory() as directory:
            destination = Path(directory) / "dashboard.yaml"
            destination.write_text("original")
            for failure in (
                urllib.error.URLError("network unavailable"),
                SOURCE.replace(sync.OLD_QUERY, "new query"),
            ):
                with self.subTest(failure=failure):
                    kwargs = (
                        {"side_effect": failure}
                        if isinstance(failure, Exception)
                        else {"return_value": failure}
                    )
                    with patch.object(sync, "fetch", **kwargs):
                        with self.assertRaises((OSError, ValueError)):
                            sync.sync_dashboard(destination, ref=COMMIT)
                    self.assertEqual(destination.read_text(), "original")

    def test_invalid_pin_and_commit_fail_before_fetch(self):
        with tempfile.TemporaryDirectory() as directory:
            destination = Path(directory) / "dashboard.yaml"
            destination.write_text("# no upstream pin\n")
            with patch.object(sync, "fetch") as fetch:
                with self.assertRaisesRegex(ValueError, "missing its upstream commit"):
                    sync.sync_dashboard(destination, verify=True)
                for ref in ("main", ""):
                    with self.assertRaisesRegex(
                        ValueError, "Expected a full upstream commit SHA"
                    ):
                        sync.sync_dashboard(destination, ref=ref)
                fetch.assert_not_called()
