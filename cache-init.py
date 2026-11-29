#!/usr/bin/env python3
"""Initialize fixed cache directory metadata and optionally prune stale entries."""
import argparse
import fcntl
import json
import os
import stat
import time
from contextlib import ExitStack
from pathlib import Path

NAMES = ('npm', 'pip', 'gomod', 'go-build', 'jest')
# Prune easily rebuilt compiler/package caches first; fall back to gomod last.
PRUNE_ORDER = (
    ('go-build',),
    ('jest',),
    ('pip',),
    ('npm', '_cacache'),
    ('gomod',),
)
FLAGS = os.O_RDONLY | os.O_DIRECTORY | os.O_NOFOLLOW
DEFAULT_MAX_BYTES = 10 * 1024**3
DEFAULT_TARGET_BYTES = 8 * 1024**3
DEFAULT_MAX_AGE_SECONDS = 30 * 86400


def _collect_entries(base_fd):
    """Collect (mtime, size, relative_parts) for regular files without following links."""
    files = []

    def walk(fd, prefix):
        for name in os.listdir(fd):
            try:
                info = os.stat(name, dir_fd=fd, follow_symlinks=False)
                if stat.S_ISDIR(info.st_mode):
                    child = os.open(name, FLAGS, dir_fd=fd)
                    try:
                        walk(child, (*prefix, name))
                    finally:
                        os.close(child)
                elif stat.S_ISREG(info.st_mode):
                    files.append((info.st_mtime, info.st_size, (*prefix, name)))
            except FileNotFoundError:
                pass  # Package-native atomic replacement by an active job.

    walk(base_fd, ())
    return files


def _unlink_rel(base_fd, parts):
    """Unlink a regular file by path components without following symlinks."""
    fds = []
    cur = base_fd
    try:
        for seg in parts[:-1]:
            cur = os.open(seg, FLAGS, dir_fd=cur)
            fds.append(cur)
        info = os.stat(parts[-1], dir_fd=cur, follow_symlinks=False)
        if stat.S_ISREG(info.st_mode):
            os.unlink(parts[-1], dir_fd=cur)
            return True
    except (FileNotFoundError, NotADirectoryError, PermissionError, OSError):
        return False
    finally:
        for fd in reversed(fds):
            os.close(fd)
    return False


def _remove_empty_dirs(base_fd, subdir_parts):
    """Remove empty subdirectories beneath a fixed cache root, never the root itself."""
    fds = []
    cur = base_fd
    try:
        for seg in subdir_parts:
            cur = os.open(seg, FLAGS, dir_fd=cur)
            fds.append(cur)
    except (FileNotFoundError, NotADirectoryError, OSError):
        for fd in reversed(fds):
            os.close(fd)
        return

    def clean(fd):
        for name in list(os.listdir(fd)):
            try:
                info = os.stat(name, dir_fd=fd, follow_symlinks=False)
                if stat.S_ISDIR(info.st_mode):
                    child = os.open(name, FLAGS, dir_fd=fd)
                    try:
                        clean(child)
                    finally:
                        os.close(child)
                    try:
                        os.rmdir(name, dir_fd=fd)
                    except OSError:
                        pass
            except (FileNotFoundError, OSError):
                pass

    try:
        clean(cur)
    finally:
        for fd in reversed(fds):
            os.close(fd)


def _prune_cache(base_fd, max_bytes, target_bytes, max_age_seconds, now=None):
    """Prune stale (>max_age) rebuildable files, then oldest files down to target_bytes."""
    now = time.time() if now is None else now
    cutoff = now - max_age_seconds
    all_files = _collect_entries(base_fd)
    total = sum(size for _, size, _ in all_files)

    # Map each file to its prune bucket index (None if outside managed cache subdirs).
    buckets = [[] for _ in PRUNE_ORDER]
    for mtime, size, parts in all_files:
        for idx, prefix in enumerate(PRUNE_ORDER):
            if parts[:len(prefix)] == prefix and len(parts) > len(prefix):
                buckets[idx].append((mtime, size, parts))
                break

    removed_any = False

    # Pass 1: expire old files in rebuildable caches (everything except gomod).
    for idx in range(len(PRUNE_ORDER) - 1):
        kept = []
        for entry in buckets[idx]:
            mtime, size, parts = entry
            if mtime < cutoff:
                if _unlink_rel(base_fd, parts):
                    total -= size
                    removed_any = True
            else:
                kept.append(entry)
        buckets[idx] = kept

    # Pass 2: if still over max_bytes, evict oldest files down to target_bytes by priority.
    if total > max_bytes:
        for bucket in buckets:
            if total <= target_bytes:
                break
            bucket.sort(key=lambda item: item[0])
            for mtime, size, parts in bucket:
                if total <= target_bytes:
                    break
                if _unlink_rel(base_fd, parts):
                    total -= size
                    removed_any = True

    if removed_any:
        for prefix in PRUNE_ORDER:
            _remove_empty_dirs(base_fd, prefix)


def initialize(root='/opt/ci-cache', uid=1001, gid=1001, max_bytes=DEFAULT_MAX_BYTES,
               target_bytes=DEFAULT_TARGET_BYTES, max_age_seconds=DEFAULT_MAX_AGE_SECONDS,
               prune=False, now=None):
    with ExitStack() as stack:
        def open_dir(name, parent=None):
            fd = os.open(name, FLAGS, dir_fd=parent)
            stack.callback(os.close, fd)
            return fd

        base = open_dir(root)
        # Inspect every existing fixed entry before any metadata mutation.
        opened = {}
        for name in NAMES:
            try:
                opened[name] = open_dir(name, base)
            except FileNotFoundError:
                pass
        for name in NAMES:
            if name not in opened:
                try:
                    os.mkdir(name, mode=0o700, dir_fd=base)
                except FileExistsError:
                    pass
                opened[name] = open_dir(name, base)
        if prune:
            _prune_cache(base, max_bytes, target_bytes, max_age_seconds, now=now)
        for fd in opened.values():
            os.fchown(fd, uid, gid)
            os.fchmod(fd, 0o700)


def _initialize_volume(root, uid=1001, gid=1001, prune=False,
                       max_bytes=DEFAULT_MAX_BYTES, target_bytes=DEFAULT_TARGET_BYTES,
                       max_age_seconds=DEFAULT_MAX_AGE_SECONDS, now=None):
    """One root-owned data/tools layout for controller jobs."""
    root = Path(root)
    base = os.open(root, FLAGS)
    try:
        for name in ('data',):
            try:
                os.mkdir(name, mode=0o755, dir_fd=base)
            except FileExistsError:
                pass
        data = os.open('data', FLAGS, dir_fd=base)
        try:
            info = os.fstat(data)
            if info.st_uid != os.getuid() or info.st_mode & 0o022:
                raise ValueError('Cache data root must be initializer-owned and not group/world writable')
            try:
                os.mkdir('tools', mode=0o755, dir_fd=data)
            except FileExistsError:
                pass
            tools = os.open('tools', FLAGS, dir_fd=data)
            try:
                info = os.fstat(tools)
                if info.st_uid != os.getuid() or info.st_mode & 0o022:
                    raise ValueError('Tools must be initializer-owned and not group/world writable')
            finally:
                os.close(tools)
        finally:
            os.close(data)
    finally:
        os.close(base)
    marker = root / 'data' / 'ready.json'
    if marker.is_symlink():
        raise ValueError('Cache marker cannot be a symlink')
    if marker.exists() and json.loads(marker.read_text()).get('schema') != 'ci-cache-v1':
        raise ValueError('Unsupported cache data schema')
    initialize(str(root / 'data'), uid, gid, max_bytes=max_bytes, target_bytes=target_bytes,
               max_age_seconds=max_age_seconds, prune=prune, now=now)
    npm = root / 'data' / 'npm' / '_cacache'
    npm.mkdir(mode=0o700, exist_ok=True)
    fd = os.open(npm, FLAGS)
    try:
        os.fchown(fd, uid, gid)
        os.fchmod(fd, 0o700)
    finally:
        os.close(fd)
    if not marker.exists():
        # Exclusive create prevents concurrent helpers from truncating a marker.
        try:
            fd = os.open(marker, os.O_WRONLY | os.O_CREAT | os.O_EXCL | os.O_NOFOLLOW, 0o644)
        except FileExistsError:
            return
        with os.fdopen(fd, 'w') as f:
            json.dump({'schema': 'ci-cache-v1', 'cache_uid': uid, 'cache_gid': gid, 'trust_domain': 'trusted'}, f)


def initialize_volume(root, uid=1001, gid=1001, prune=False,
                      max_bytes=DEFAULT_MAX_BYTES, target_bytes=DEFAULT_TARGET_BYTES,
                      max_age_seconds=DEFAULT_MAX_AGE_SECONDS, now=None):
    base = os.open(root, FLAGS)
    try:
        lock = os.open('.initialize.lock', os.O_CREAT | os.O_RDWR | os.O_NOFOLLOW, 0o600, dir_fd=base)
        try:
            fcntl.flock(lock, fcntl.LOCK_EX)
            _initialize_volume(root, uid, gid, prune=prune, max_bytes=max_bytes,
                               target_bytes=target_bytes, max_age_seconds=max_age_seconds, now=now)
        finally:
            os.close(lock)
    finally:
        os.close(base)


if __name__ == '__main__':
    parser = argparse.ArgumentParser()
    parser.add_argument('--volume-root')
    parser.add_argument('--prune', action='store_true')
    args = parser.parse_args()
    if args.volume_root:
        initialize_volume(args.volume_root, prune=args.prune)
    else:
        initialize(prune=args.prune)
