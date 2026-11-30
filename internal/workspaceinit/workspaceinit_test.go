package workspaceinit

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestPrivateCopyChangesDoNotChangeSourceOrSibling(t *testing.T) {
	root := t.TempDir()
	source := filepath.Join(root, "source")
	if err := os.Mkdir(source, 0o755); err != nil {
		t.Fatal(err)
	}
	payload := bytes.Repeat([]byte("a"), 100000)
	if err := os.WriteFile(filepath.Join(source, "bytes"), payload, 0o644); err != nil {
		t.Fatal(err)
	}

	var counts Counts
	uid, gid := os.Getuid(), os.Getgid()
	for _, name := range []string{"one", "two"} {
		if err := CloneTree(source, filepath.Join(root, name), uid, gid, &counts, false, ""); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(root, "one", "bytes"), []byte("changed"), 0o600); err != nil {
		t.Fatal(err)
	}
	gotSrc, _ := os.ReadFile(filepath.Join(source, "bytes"))
	gotTwo, _ := os.ReadFile(filepath.Join(root, "two", "bytes"))
	if !bytes.Equal(gotSrc, payload) || !bytes.Equal(gotTwo, payload) {
		t.Fatal("copy mutation affected source or sibling")
	}
	if counts.ClonedBytes+counts.CopiedBytes != 200000 {
		t.Fatalf("unexpected total bytes: %+v", counts)
	}
	srcSt, _ := os.Stat(filepath.Join(source, "bytes"))
	twoSt, _ := os.Stat(filepath.Join(root, "two", "bytes"))
	if srcSt.Sys().(*syscall.Stat_t).Ino == twoSt.Sys().(*syscall.Stat_t).Ino {
		t.Fatal("cloned file shares inode with source")
	}
}

func TestEscapingLinksRejectedInternalLinksAllowed(t *testing.T) {
	root := t.TempDir()
	source := filepath.Join(root, "source")
	if err := os.Mkdir(source, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(source, "bytes"), []byte("value"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("bytes", filepath.Join(source, "link")); err != nil {
		t.Fatal(err)
	}

	var counts Counts
	uid, gid := os.Getuid(), os.Getgid()
	if err := CloneTree(source, filepath.Join(root, "bad"), uid, gid, &counts, false, ""); err == nil {
		t.Fatal("expected symlink rejection when linkRoot is empty")
	}
	if err := CloneTree(source, filepath.Join(root, "ok"), uid, gid, &counts, false, source); err != nil {
		t.Fatal(err)
	}
	st, err := os.Lstat(filepath.Join(root, "ok", "link"))
	if err != nil || st.Mode()&os.ModeSymlink == 0 {
		t.Fatal("internal symlink not preserved")
	}

	if err := os.Symlink("../../outside", filepath.Join(source, "escape")); err != nil {
		t.Fatal(err)
	}
	if err := CloneTree(source, filepath.Join(root, "escape"), uid, gid, &counts, false, source); err == nil {
		t.Fatal("expected escaping symlink rejection")
	}
}

func TestInterruptedPublicationIsNotReused(t *testing.T) {
	root := t.TempDir()
	identity := strings.Repeat("a", 64)
	stage := filepath.Join(root, "runner", identity+".staging")
	if err := os.MkdirAll(stage, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(stage, "partial"), []byte("incomplete"), 0o600); err != nil {
		t.Fatal(err)
	}

	published, err := Publish(root, "runner", identity, func(dest string) (map[string]any, error) {
		if _, err := os.Stat(filepath.Join(dest, "partial")); !os.IsNotExist(err) {
			t.Fatal("stale staging content leaked into fresh build")
		}
		if err := os.WriteFile(filepath.Join(dest, "complete"), []byte("complete"), 0o600); err != nil {
			return nil, err
		}
		return map[string]any{"tested": true}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(published, "complete")); err != nil {
		t.Fatal("published file missing")
	}
	if _, err := os.Stat(stage); !os.IsNotExist(err) {
		t.Fatal("staging directory still exists")
	}

	reused, err := Publish(root, "runner", identity, func(string) (map[string]any, error) {
		t.Fatal("immutable template unexpectedly rebuilt")
		return nil, nil
	})
	if err != nil || reused != published {
		t.Fatalf("expected template reuse: reused=%q err=%v", reused, err)
	}
}

func TestDurableManifestDoesNotFollowSymlinks(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "real.txt"), []byte("ok"), 0o600); err != nil {
		t.Fatal(err)
	}
	// Dangling symlink pointing outside dir must NOT be opened/followed by DurableManifest.
	if err := os.Symlink("/nonexistent/outside/secret", filepath.Join(dir, "dangling-link")); err != nil {
		t.Fatal(err)
	}
	if err := DurableManifest(dir, map[string]any{"identity": strings.Repeat("b", 64), "kind": "runner"}); err != nil {
		t.Fatalf("DurableManifest failed on symlink: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "manifest.json")); err != nil {
		t.Fatal("manifest.json missing")
	}
}

func TestTemplatePathEscapeRejected(t *testing.T) {
	for _, value := range []string{"..", "a/../b", "abc", strings.Repeat("A", 64)} {
		if err := ValidateKey(value); err == nil {
			t.Fatalf("accepted invalid key %q", value)
		}
	}
}

func TestPruneOldTemplatesRemovesStaleAndKeepsActiveAndRecent(t *testing.T) {
	root := t.TempDir()
	runner := filepath.Join(root, "runner")
	if err := os.Mkdir(runner, 0o700); err != nil {
		t.Fatal(err)
	}
	now := time.Unix(1_800_000_000, 0)
	active := strings.Repeat("a", 64)
	recent := strings.Repeat("b", 64)
	stale := strings.Repeat("c", 64)

	for _, tc := range []struct {
		name string
		age  time.Duration
	}{
		{active, 10 * 24 * time.Hour},
		{recent, 2 * 24 * time.Hour},
		{stale, 10 * 24 * time.Hour},
	} {
		p := filepath.Join(runner, tc.name)
		if err := os.Mkdir(p, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(p, "manifest.json"), []byte("{}"), 0o600); err != nil {
			t.Fatal(err)
		}
		ts := now.Add(-tc.age)
		if err := os.Chtimes(p, ts, ts); err != nil {
			t.Fatal(err)
		}
	}

	removed, err := PruneOldTemplates(root, active, 7*24*time.Hour, now)
	if err != nil {
		t.Fatal(err)
	}
	if len(removed) != 1 || removed[0] != stale {
		t.Fatalf("removed=%v want=[%s]", removed, stale)
	}
	if _, err := os.Stat(filepath.Join(runner, active)); err != nil {
		t.Fatal("active template removed")
	}
	if _, err := os.Stat(filepath.Join(runner, recent)); err != nil {
		t.Fatal("recent template removed")
	}
	if _, err := os.Stat(filepath.Join(runner, stale)); !os.IsNotExist(err) {
		t.Fatal("stale template not removed")
	}
}
