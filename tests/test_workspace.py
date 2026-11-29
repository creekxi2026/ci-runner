import importlib.util
import os
from pathlib import Path
import tempfile
import unittest

spec = importlib.util.spec_from_file_location("workspace", Path(__file__).resolve().parents[1] / "workspace-init.py")
workspace = importlib.util.module_from_spec(spec)
spec.loader.exec_module(workspace)


class WorkspaceTest(unittest.TestCase):
    def test_private_copy_changes_do_not_change_source_or_sibling(self):
        with tempfile.TemporaryDirectory() as d:
            root = Path(d)
            source = root / "source"
            source.mkdir()
            (source / "bytes").write_bytes(b"a" * 100000)
            counts = {"cloned_bytes": 0, "copied_bytes": 0}
            for name in ["one", "two"]:
                workspace.clone_tree(source, root / name, os.getuid(), counts)
            (root / "one/bytes").write_bytes(b"changed")
            self.assertEqual((source / "bytes").read_bytes(), b"a" * 100000)
            self.assertEqual((root / "two/bytes").read_bytes(), b"a" * 100000)
            self.assertEqual(sum(counts.values()), 200000)
            self.assertNotEqual((source / "bytes").stat().st_ino, (root / "two/bytes").stat().st_ino)

    def test_escaping_links_rejected_internal_links_allowed(self):
        with tempfile.TemporaryDirectory() as d:
            root = Path(d)
            source = root / "source"
            source.mkdir()
            (source / "bytes").write_text("value")
            (source / "link").symlink_to("bytes")
            counts = {"cloned_bytes": 0, "copied_bytes": 0}
            with self.assertRaises(ValueError):
                workspace.clone_tree(source, root / "bad", os.getuid(), counts)
            workspace.clone_tree(source, root / "ok", os.getuid(), counts, link_root=source)
            self.assertTrue((root / "ok/link").is_symlink())
            (source / "escape").symlink_to("../../outside")
            with self.assertRaises(ValueError):
                workspace.clone_tree(source, root / "escape", os.getuid(), counts, link_root=source)

    def test_interrupted_publication_is_not_reused(self):
        with tempfile.TemporaryDirectory() as d:
            root = Path(d)
            identity = "a" * 64
            stage = root / "runner" / (identity + ".staging")
            stage.mkdir(parents=True)
            (stage / "partial").write_text("incomplete")
            def build(dest):
                self.assertFalse((dest / "partial").exists())
                (dest / "complete").write_text("complete")
                return {"tested": True}
            path = workspace.publish(root, "runner", identity, build)
            self.assertTrue((path / "complete").exists())
            self.assertFalse(stage.exists())
            def never(_):
                raise AssertionError("immutable template unexpectedly rebuilt")
            self.assertEqual(workspace.publish(root, "runner", identity, never), path)

    def test_template_path_escape_rejected(self):
        for value in ["..", "a/../b", "abc", "A" * 64]:
            with self.assertRaises(ValueError):
                workspace.key(value)

    def test_prune_old_templates_removes_stale_and_keeps_active_and_recent(self):
        with tempfile.TemporaryDirectory() as d:
            root = Path(d)
            runner = root / "runner"
            runner.mkdir()
            now = 1_800_000_000.0
            active = "a" * 64
            recent = "b" * 64
            stale = "c" * 64
            for name, age in [(active, 10 * 86400), (recent, 2 * 86400), (stale, 10 * 86400)]:
                p = runner / name
                p.mkdir()
                (p / "manifest.json").write_text("{}")
                os.utime(p, (now - age, now - age))
            removed = workspace.prune_old_templates(root, active, max_age_seconds=7 * 86400, now=now)
            self.assertEqual(removed, [stale])
            self.assertTrue((runner / active).is_dir())
            self.assertTrue((runner / recent).is_dir())
            self.assertFalse((runner / stale).exists())
