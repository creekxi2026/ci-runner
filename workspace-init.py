#!/usr/bin/env python3
"""Root-only immutable runner templates; jobs receive private CoW files.

FICLONE is an explicit request to the filesystem. Unsupported filesystems copy
bytes and report that fallback; identical bytes alone do not imply deduplication.
"""
import argparse
import errno
import fcntl
import hashlib
import json
import os
from pathlib import Path
import re
import shutil
import stat
import time

FICLONE = 0x40049409
KEY = re.compile(r"^[a-f0-9]{64}$")
FALLBACK = {errno.EXDEV, errno.EOPNOTSUPP, errno.ENOTTY, errno.EINVAL}
TEMPLATE_MAX_AGE_SECONDS = 7 * 86400


def key(value):
    if not KEY.fullmatch(value):
        raise ValueError("expected a SHA256 template identity")
    return value


def clone_tree(source, dest, uid, counts, require_clone=False, link_root=None):
    dest.mkdir(mode=0o700)
    for p in sorted(source.iterdir()):
        st = p.lstat()
        target = dest / p.name
        if stat.S_ISDIR(st.st_mode):
            clone_tree(p, target, uid, counts, require_clone, link_root)
        elif stat.S_ISLNK(st.st_mode) and link_root is not None:
            link = os.readlink(p)
            if os.path.isabs(link) or not p.resolve().is_relative_to(link_root.resolve()):
                raise ValueError("runner link escapes template")
            target.symlink_to(link)
            os.chown(target, uid, uid, follow_symlinks=False)
        elif stat.S_ISREG(st.st_mode):
            fd = os.open(p, os.O_RDONLY | os.O_NOFOLLOW)
            try:
                with os.fdopen(fd, "rb") as src, target.open("xb") as dst:
                    try:
                        fcntl.ioctl(dst.fileno(), FICLONE, src.fileno())
                        counts["cloned_bytes"] += st.st_size
                    except OSError as e:
                        if require_clone or e.errno not in FALLBACK:
                            raise
                        shutil.copyfileobj(src, dst, 1024 * 1024)
                        counts["copied_bytes"] += st.st_size
                    dst.flush()
                target.chmod((st.st_mode & 0o111) | 0o600)
                os.chown(target, uid, uid)
            except Exception:
                target.unlink(missing_ok=True)
                raise
        else:
            raise ValueError("template contains unsupported file type")
    os.chown(dest, uid, uid)


def manifest(path):
    files = {}
    for p in sorted(path.rglob("*")):
        if p.is_symlink():
            files[str(p.relative_to(path))] = {"link": os.readlink(p)}
            continue
        if p.is_file() and not p.is_symlink():
            with p.open("rb") as f:
                digest = hashlib.file_digest(f, "sha256").hexdigest()
            files[str(p.relative_to(path))] = {"sha256": digest, "bytes": p.stat().st_size}
    return files


def durable_manifest(directory, data):
    for p in directory.rglob("*"):
        if p.is_file():
            with p.open("rb") as f:
                os.fsync(f.fileno())
    with (directory / "manifest.json").open("x") as f:
        json.dump(data, f, sort_keys=True)
        f.flush()
        os.fsync(f.fileno())


def publish(root, kind, identity, build):
    parent = root / kind
    parent.mkdir(mode=0o700, exist_ok=True)
    target = parent / key(identity)
    if target.exists():
        info = json.loads((target / "manifest.json").read_text())
        if info["identity"] != identity or info["kind"] != kind:
            raise ValueError("template identity mismatch")
        return target
    staging = parent / (identity + ".staging")
    if staging.exists():
        shutil.rmtree(staging)
    staging.mkdir(mode=0o700)
    try:
        data = build(staging)
        durable_manifest(staging, {"identity": identity, "kind": kind, **data})
        staging.rename(target)
        fd = os.open(parent, os.O_RDONLY | os.O_DIRECTORY)
        try:
            os.fsync(fd)
        finally:
            os.close(fd)
    except BaseException:
        shutil.rmtree(staging, ignore_errors=True)
        raise
    return target


def prune_old_templates(root, keep_identity, max_age_seconds=TEMPLATE_MAX_AGE_SECONDS, now=None):
    parent = root / "runner"
    if not parent.is_dir():
        return []
    cutoff = (time.time() if now is None else now) - max_age_seconds
    removed = []
    for entry in sorted(parent.iterdir()):
        if entry.name == keep_identity or entry.is_symlink():
            continue
        if not KEY.fullmatch(entry.name) or not entry.is_dir():
            continue
        if entry.lstat().st_mtime < cutoff:
            shutil.rmtree(entry)
            removed.append(entry.name)
    return removed


def prepare(args, root, counts):
    def runner(staging):
        source = Path(args.runner_source)
        clone_tree(source, staging / "files", 0, counts, link_root=source)
        return {"source": "immutable runner image", "files": manifest(staging / "files")}
    template = publish(root, "runner", args.image_id, runner)
    os.utime(template, None)
    prune_old_templates(root, args.image_id)
    home = Path(args.home)
    if any(home.iterdir()):
        raise ValueError("job home must be empty before initialization")
    private = home / ".runner-staging"
    clone_tree(template / "files", private, 1001, counts, args.require_reflink, template / "files")
    for p in private.iterdir():
        p.rename(home / p.name)
    private.rmdir()
    (home / ".ci-workspace-ready").write_text(args.image_id + "\n")
    os.chown(home / ".ci-workspace-ready", 1001, 1001)
    os.chown(home, 1001, 1001)
    home.chmod(0o700)


def main():
    p = argparse.ArgumentParser(description=__doc__)
    p.add_argument("--templates", default="/templates")
    sub = p.add_subparsers(dest="mode", required=True)
    a = sub.add_parser("prepare")
    a.add_argument("--image-id", required=True, type=key)
    a.add_argument("--home", default="/job-home")
    a.add_argument("--runner-source", default="/opt/actions-runner")
    a.add_argument("--require-reflink", action="store_true")
    args = p.parse_args()
    if os.getuid() != 0:
        raise ValueError("administrator initializer required")
    root = Path(args.templates)
    if root.is_symlink() or root.stat().st_uid != 0 or root.stat().st_mode & 0o077:
        raise ValueError("templates root must be root-owned 0700")
    counts = {"cloned_bytes": 0, "copied_bytes": 0}
    with (root / "template.lock").open("a") as lock:
        fcntl.flock(lock, fcntl.LOCK_EX)
        prepare(args, root, counts)
        print(json.dumps({"prepared": True, **counts}), flush=True)


if __name__ == "__main__":
    main()
