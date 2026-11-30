package cacheinit

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestInitializeOnlyFixedDirectoryMetadata(t *testing.T) {
	root := t.TempDir()
	opts := Options{UID: os.Getuid(), GID: os.Getgid()}
	if err := InitializeDataDir(root, opts); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"npm", "pip", "gomod", "go-build", "jest"} {
		st, err := os.Stat(filepath.Join(root, name))
		if err != nil {
			t.Fatal(err)
		}
		if st.Mode().Perm() != 0o700 {
			t.Fatalf("%s mode = %o, want 0700", name, st.Mode().Perm())
		}
	}
	payload := filepath.Join(root, "npm", "payload")
	if err := os.WriteFile(payload, []byte("cached"), 0o400); err != nil {
		t.Fatal(err)
	}
	if err := InitializeDataDir(root, opts); err != nil {
		t.Fatal(err)
	}
	st, err := os.Stat(payload)
	if err != nil {
		t.Fatal(err)
	}
	if st.Mode().Perm() != 0o400 {
		t.Fatalf("payload mode mutated to %o", st.Mode().Perm())
	}
	raw, _ := os.ReadFile(payload)
	if string(raw) != "cached" {
		t.Fatalf("payload mutated: %q", raw)
	}
}

func TestPruneEvictsExpiredAndOldestByPriority(t *testing.T) {
	root := t.TempDir()
	now := time.Unix(1_800_000_000, 0)
	mustMkdir := func(rel string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Join(root, rel), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	mustWrite := func(rel string, data []byte, age time.Duration) string {
		t.Helper()
		full := filepath.Join(root, rel)
		if err := os.WriteFile(full, data, 0o600); err != nil {
			t.Fatal(err)
		}
		ts := now.Add(-age)
		if err := os.Chtimes(full, ts, ts); err != nil {
			t.Fatal(err)
		}
		return full
	}

	mustMkdir("go-build/sub")
	mustMkdir("gomod")
	expired := mustWrite("go-build/sub/expired", make([]byte, 10), 40*24*time.Hour)
	oldBuild := mustWrite("go-build/old", make([]byte, 20), 5*24*time.Hour)
	freshBuild := mustWrite("go-build/fresh", make([]byte, 20), 1*24*time.Hour)
	modFile := mustWrite("gomod/pkg", make([]byte, 20), 10*24*time.Hour)

	// After expiring (10B), total is 60B > max_bytes=50B; evicts oldest go-build (20B) down to 40B while preserving gomod.
	err := InitializeDataDir(root, Options{
		UID:         os.Getuid(),
		GID:         os.Getgid(),
		Prune:       true,
		MaxBytes:    50,
		TargetBytes: 40,
		MaxAge:      30 * 24 * time.Hour,
		Now:         now,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(expired); !os.IsNotExist(err) {
		t.Fatal("expired file not removed")
	}
	if _, err := os.Stat(filepath.Join(root, "go-build", "sub")); !os.IsNotExist(err) {
		t.Fatal("empty subdir not cleaned")
	}
	if _, err := os.Stat(oldBuild); !os.IsNotExist(err) {
		t.Fatal("oldest go-build entry not evicted")
	}
	if _, err := os.Stat(freshBuild); err != nil {
		t.Fatal("fresh go-build entry evicted")
	}
	if _, err := os.Stat(modFile); err != nil {
		t.Fatal("gomod entry evicted prematurely")
	}
}

func TestPruneDoesNotCountToolsOrMarkerTowardWatermark(t *testing.T) {
	vol := t.TempDir()
	now := time.Unix(1_800_000_000, 0)
	opts := Options{UID: os.Getuid(), GID: os.Getgid(), Now: now}
	if err := InitializeVolume(vol, opts); err != nil {
		t.Fatal(err)
	}

	// Put a huge tool binary inside data/tools (1000B) that exceeds MaxBytes=100B,
	// and a small 30B file inside data/gomod. Pruning MUST NOT count data/tools or ready.json
	// toward the watermark and MUST NOT evict data/gomod!
	toolFile := filepath.Join(vol, "data", "tools", "big-toolchain")
	if err := os.WriteFile(toolFile, make([]byte, 1000), 0o644); err != nil {
		t.Fatal(err)
	}
	gomodFile := filepath.Join(vol, "data", "gomod", "kept-mod")
	if err := os.WriteFile(gomodFile, make([]byte, 30), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(gomodFile, now.Add(-1*time.Hour), now.Add(-1*time.Hour)); err != nil {
		t.Fatal(err)
	}

	err := InitializeVolume(vol, Options{
		UID:         os.Getuid(),
		GID:         os.Getgid(),
		Prune:       true,
		MaxBytes:    100,
		TargetBytes: 50,
		MaxAge:      30 * 24 * time.Hour,
		Now:         now,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(gomodFile); err != nil {
		t.Fatal("data/tools size caused over-eviction of prunable cache")
	}
	if _, err := os.Stat(toolFile); err != nil {
		t.Fatal("data/tools file unexpectedly removed")
	}
}

func TestConcurrentInitWithoutPrunePreservesEntriesOverWatermark(t *testing.T) {
	root := t.TempDir()
	if err := os.Mkdir(filepath.Join(root, "npm"), 0o700); err != nil {
		t.Fatal(err)
	}
	payload := filepath.Join(root, "npm", "payload")
	if err := os.WriteFile(payload, []byte("12345"), 0o600); err != nil {
		t.Fatal(err)
	}
	err := InitializeDataDir(root, Options{
		UID:         os.Getuid(),
		GID:         os.Getgid(),
		MaxBytes:    5,
		TargetBytes: 2,
		Prune:       false,
	})
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := os.ReadFile(payload)
	if string(raw) != "12345" {
		t.Fatalf("payload altered: %q", raw)
	}
	if st, err := os.Stat(filepath.Join(root, "pip")); err != nil || !st.IsDir() {
		t.Fatal("pip directory missing")
	}
}

func TestSymlinkPreflightNoPartialMutations(t *testing.T) {
	root := t.TempDir()
	outside := t.TempDir()
	npmDir := filepath.Join(root, "npm")
	if err := os.Mkdir(npmDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(npmDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(root, "go-build")); err != nil {
		t.Fatal(err)
	}
	opts := Options{UID: os.Getuid(), GID: os.Getgid()}
	if err := InitializeDataDir(root, opts); err == nil {
		t.Fatal("expected symlink rejection")
	}
	st, err := os.Stat(npmDir)
	if err != nil {
		t.Fatal(err)
	}
	if st.Mode().Perm() != 0o755 {
		t.Fatalf("partial chmod happened: %o", st.Mode().Perm())
	}
	if _, err := os.Stat(filepath.Join(root, "pip")); !os.IsNotExist(err) {
		t.Fatal("partial mkdir happened before symlink check")
	}
	if err := InitializeDataDir(filepath.Join(root, "go-build"), opts); err == nil {
		t.Fatal("expected top-level symlink rejection")
	}
}

func TestControllerVolumeLayoutAndSecurityChecks(t *testing.T) {
	t.Run("preserves cache and tool permissions", func(t *testing.T) {
		vol := t.TempDir()
		opts := Options{UID: os.Getuid(), GID: os.Getgid()}
		if err := InitializeVolume(vol, opts); err != nil {
			t.Fatal(err)
		}
		payload := filepath.Join(vol, "data", "npm", "_cacache", "fixture")
		if err := os.WriteFile(payload, []byte("retained"), 0o400); err != nil {
			t.Fatal(err)
		}
		if err := InitializeVolume(vol, opts); err != nil {
			t.Fatal(err)
		}
		raw, _ := os.ReadFile(payload)
		if string(raw) != "retained" {
			t.Fatalf("payload mutated: %q", raw)
		}
		st, _ := os.Stat(payload)
		if st.Mode().Perm() != 0o400 {
			t.Fatalf("payload mode changed: %o", st.Mode().Perm())
		}
		toolsSt, _ := os.Stat(filepath.Join(vol, "data", "tools"))
		if toolsSt.Mode().Perm() != 0o755 {
			t.Fatalf("tools mode = %o, want 0755", toolsSt.Mode().Perm())
		}
		if st, err := os.Stat(filepath.Join(vol, "data", "jest")); err != nil || !st.IsDir() {
			t.Fatal("jest dir missing")
		}
	})

	t.Run("rejects tools symlink and unknown schema", func(t *testing.T) {
		vol := t.TempDir()
		outside := t.TempDir()
		if err := os.Mkdir(filepath.Join(vol, "data"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(outside, filepath.Join(vol, "data", "tools")); err != nil {
			t.Fatal(err)
		}
		opts := Options{UID: os.Getuid(), GID: os.Getgid()}
		if err := InitializeVolume(vol, opts); err == nil {
			t.Fatal("expected tools symlink rejection")
		}
		if _, err := os.Stat(filepath.Join(vol, "data", "npm")); !os.IsNotExist(err) {
			t.Fatal("npm created despite bad tools symlink")
		}
		_ = os.Remove(filepath.Join(vol, "data", "tools"))
		if err := os.WriteFile(filepath.Join(vol, "data", "ready.json"), []byte(`{"schema":"unknown"}`), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := InitializeVolume(vol, opts); err == nil {
			t.Fatal("expected unknown schema rejection")
		}
		if _, err := os.Stat(filepath.Join(vol, "data", "npm")); !os.IsNotExist(err) {
			t.Fatal("npm created despite unknown schema")
		}
	})

	t.Run("rejects intra-root relative symlinks without mutating data or tools", func(t *testing.T) {
		for _, tc := range []struct {
			name   string
			setup  func(vol string) error
			target string // directory whose 0755 mode must not be downgraded to 0700
		}{
			{
				name: "npm/_cacache->../tools",
				setup: func(vol string) error {
					if err := os.MkdirAll(filepath.Join(vol, "data", "npm"), 0o700); err != nil {
						return err
					}
					return os.Symlink("../tools", filepath.Join(vol, "data", "npm", "_cacache"))
				},
				target: "data/tools",
			},
			{
				name: "npm/_cacache->..",
				setup: func(vol string) error {
					if err := os.MkdirAll(filepath.Join(vol, "data", "npm"), 0o700); err != nil {
						return err
					}
					return os.Symlink("..", filepath.Join(vol, "data", "npm", "_cacache"))
				},
				target: "data",
			},
			{
				name: "tools->.",
				setup: func(vol string) error {
					return os.Symlink(".", filepath.Join(vol, "data", "tools"))
				},
				target: "data",
			},
			{
				name: "go-build->tools",
				setup: func(vol string) error {
					return os.Symlink("tools", filepath.Join(vol, "data", "go-build"))
				},
				target: "data/tools",
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				vol := t.TempDir()
				if err := os.MkdirAll(filepath.Join(vol, "data"), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.Chmod(filepath.Join(vol, "data"), 0o755); err != nil {
					t.Fatal(err)
				}
				if tc.name != "tools->." {
					if err := os.MkdirAll(filepath.Join(vol, "data", "tools"), 0o755); err != nil {
						t.Fatal(err)
					}
					if err := os.Chmod(filepath.Join(vol, "data", "tools"), 0o755); err != nil {
						t.Fatal(err)
					}
				}
				if err := tc.setup(vol); err != nil {
					t.Fatal(err)
				}
				opts := Options{UID: os.Getuid(), GID: os.Getgid()}
				if err := InitializeVolume(vol, opts); err == nil {
					t.Fatalf("expected intra-root symlink %s to be rejected", tc.name)
				}
				st, err := os.Stat(filepath.Join(vol, tc.target))
				if err != nil {
					t.Fatal(err)
				}
				if st.Mode().Perm() != 0o755 {
					t.Fatalf("%s mode mutated to %o (want 0755)", tc.target, st.Mode().Perm())
				}
			})
		}
	})
}
