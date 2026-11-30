package cacheinit

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"sort"
	"syscall"
	"time"
)

const (
	DefaultUID         = 1001
	DefaultGID         = 1001
	DefaultMaxBytes    = 10 * 1024 * 1024 * 1024 // 10 GiB
	DefaultTargetBytes = 8 * 1024 * 1024 * 1024  // 8 GiB
	DefaultMaxAge      = 30 * 24 * time.Hour
	cacheSchema        = "ci-cache-v1"
)

var (
	fixedNames = []string{"npm", "pip", "gomod", "go-build", "jest"}
	// pruneOrder lists rebuildable cache subtrees first and gomod last.
	// Unmanaged paths (data/tools, ready.json) are excluded from traversal and watermark accounting.
	pruneOrder = []string{"go-build", "jest", "pip", "npm/_cacache", "gomod"}
)

// Options configures cache initialization and pruning.
type Options struct {
	UID         int
	GID         int
	Prune       bool
	MaxBytes    int64
	TargetBytes int64
	MaxAge      time.Duration
	Now         time.Time
}

func (o Options) withDefaults() Options {
	if o.MaxBytes <= 0 {
		o.MaxBytes = DefaultMaxBytes
	}
	if o.TargetBytes <= 0 {
		o.TargetBytes = DefaultTargetBytes
	}
	if o.MaxAge <= 0 {
		o.MaxAge = DefaultMaxAge
	}
	if o.Now.IsZero() {
		o.Now = time.Now()
	}
	return o
}

type cacheFile struct {
	mtime int64
	size  int64
	rel   string
}

func openRootNoFollow(dir string) (*os.Root, error) {
	fd, err := syscall.Open(dir, dirOpenFlags, 0)
	if err != nil {
		return nil, err
	}
	_ = syscall.Close(fd)
	return os.OpenRoot(dir)
}

func verifyOwnedDir(root *os.Root, name, label string) error {
	if err := root.Mkdir(name, 0o755); err != nil && !errors.Is(err, os.ErrExist) {
		return err
	}
	f, err := openDirNoFollow(root, name)
	if err != nil {
		return err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return err
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return fmt.Errorf("unsupported stat metadata")
	}
	if int(st.Uid) != os.Getuid() || info.Mode().Perm()&0o022 != 0 {
		return fmt.Errorf("%s must be initializer-owned and not group/world writable", label)
	}
	return nil
}

func ensureOwnedCacheDir(root *os.Root, rel string, uid, gid int) error {
	if err := root.Mkdir(rel, 0o700); err != nil && !errors.Is(err, os.ErrExist) {
		return err
	}
	f, err := openDirNoFollow(root, rel)
	if err != nil {
		return err
	}
	defer f.Close()
	if err := f.Chown(uid, gid); err != nil {
		return err
	}
	return f.Chmod(0o700)
}

// InitializeVolume initializes the controller-managed cache volume at volumeRoot
// under an exclusive flock, enforcing root/initializer ownership of data/ and data/tools/,
// validating ready.json, preparing fixed cache directories, and optionally pruning stale entries.
func InitializeVolume(volumeRoot string, opts Options) error {
	opts = opts.withDefaults()
	vol, err := openRootNoFollow(volumeRoot)
	if err != nil {
		return err
	}
	defer vol.Close()

	lockFile, err := openFileNoFollow(vol, ".initialize.lock", os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return err
	}
	defer lockFile.Close()
	if err := syscall.Flock(int(lockFile.Fd()), syscall.LOCK_EX); err != nil {
		return err
	}
	return initializeVolumeLocked(vol, opts)
}

func initializeVolumeLocked(vol *os.Root, opts Options) error {
	if err := verifyOwnedDir(vol, "data", "cache data root"); err != nil {
		return err
	}
	dataRoot, err := vol.OpenRoot("data")
	if err != nil {
		return err
	}
	defer dataRoot.Close()

	if err := verifyOwnedDir(dataRoot, "tools", "tools"); err != nil {
		return err
	}

	// Validate ready.json before mutating any cache directories.
	markerExists, err := validateReadyMarker(dataRoot)
	if err != nil {
		return err
	}
	if err := initializeDataRoot(dataRoot, opts); err != nil {
		return err
	}
	if err := ensureOwnedCacheDir(dataRoot, "npm/_cacache", opts.UID, opts.GID); err != nil {
		return err
	}
	if !markerExists {
		// Exclusive create prevents concurrent helpers from truncating the marker.
		f, err := dataRoot.OpenFile("ready.json", os.O_WRONLY|os.O_CREATE|os.O_EXCL|syscall.O_NOFOLLOW, 0o644)
		if err != nil {
			if errors.Is(err, os.ErrExist) {
				return nil
			}
			return err
		}
		payload, _ := json.Marshal(map[string]any{
			"schema":       cacheSchema,
			"cache_uid":    opts.UID,
			"cache_gid":    opts.GID,
			"trust_domain": "trusted",
		})
		_, werr := f.Write(payload)
		cerr := f.Close()
		if werr != nil {
			return werr
		}
		return cerr
	}
	return nil
}

func validateReadyMarker(dataRoot *os.Root) (bool, error) {
	info, err := dataRoot.Lstat("ready.json")
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return false, fmt.Errorf("cache marker cannot be a symlink")
	}
	if !info.Mode().IsRegular() {
		return false, fmt.Errorf("cache marker must be a regular file")
	}
	f, err := openFileNoFollow(dataRoot, "ready.json", os.O_RDONLY, 0)
	if err != nil {
		return false, err
	}
	raw, readErr := io.ReadAll(io.LimitReader(f, 64*1024))
	_ = f.Close()
	if readErr != nil {
		return false, readErr
	}
	var marker struct {
		Schema string `json:"schema"`
	}
	if err := json.Unmarshal(raw, &marker); err != nil || marker.Schema != cacheSchema {
		return false, fmt.Errorf("unsupported cache data schema")
	}
	return true, nil
}

// InitializeDataDir initializes fixed cache subdirectories directly under dataDir.
func InitializeDataDir(dataDir string, opts Options) error {
	opts = opts.withDefaults()
	root, err := openRootNoFollow(dataDir)
	if err != nil {
		return err
	}
	defer root.Close()
	return initializeDataRoot(root, opts)
}

func initializeDataRoot(root *os.Root, opts Options) error {
	opened := make(map[string]*os.File, len(fixedNames))
	defer func() {
		for _, f := range opened {
			_ = f.Close()
		}
	}()

	// Preflight every existing fixed entry before any mkdir or metadata mutation.
	for _, name := range fixedNames {
		f, err := openDirNoFollow(root, name)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
		}
		opened[name] = f
	}
	for _, name := range fixedNames {
		if _, ok := opened[name]; ok {
			continue
		}
		if err := root.Mkdir(name, 0o700); err != nil && !errors.Is(err, os.ErrExist) {
			return err
		}
		f, err := openDirNoFollow(root, name)
		if err != nil {
			return err
		}
		opened[name] = f
	}
	if opts.Prune {
		pruneCache(root, opts)
	}
	for _, name := range fixedNames {
		f := opened[name]
		if err := f.Chown(opts.UID, opts.GID); err != nil {
			return err
		}
		if err := f.Chmod(0o700); err != nil {
			return err
		}
	}
	return nil
}

// walkDirNoFollow traverses real directories beneath relDir without following any symlinks.
func walkDirNoFollow(root *os.Root, relDir string, onFile func(rel string, info os.FileInfo), postDir func(rel string)) {
	d, err := openDirNoFollow(root, relDir)
	if err != nil {
		return
	}
	entries, err := d.ReadDir(-1)
	_ = d.Close()
	if err != nil {
		return
	}
	for _, entry := range entries {
		rel := path.Join(relDir, entry.Name())
		info, err := root.Lstat(rel)
		if err != nil || info.Mode()&os.ModeSymlink != 0 {
			continue
		}
		if info.IsDir() {
			walkDirNoFollow(root, rel, onFile, postDir)
			if postDir != nil {
				postDir(rel)
			}
			continue
		}
		if info.Mode().IsRegular() && onFile != nil {
			onFile(rel, info)
		}
	}
}

// pruneCache scans ONLY managed pruneOrder subtrees (never data/tools or ready.json).
// Pass 1 expires old (>MaxAge) rebuildable files during traversal before buffering Pass 2 candidates.
func pruneCache(root *os.Root, opts Options) {
	cutoff := opts.Now.Add(-opts.MaxAge).Unix()
	buckets := make([][]cacheFile, len(pruneOrder))
	var total int64
	removedAny := false

	for idx, prefix := range pruneOrder {
		expireDuringWalk := idx < len(pruneOrder)-1 // Everything except gomod.
		walkDirNoFollow(root, prefix, func(rel string, info os.FileInfo) {
			mtime := info.ModTime().Unix()
			size := info.Size()
			if expireDuringWalk && mtime < cutoff && unlinkRegular(root, rel) {
				removedAny = true
				return
			}
			total += size
			buckets[idx] = append(buckets[idx], cacheFile{mtime: mtime, size: size, rel: rel})
		}, nil)
	}

	if total > opts.MaxBytes {
		for _, bucket := range buckets {
			if total <= opts.TargetBytes {
				break
			}
			sort.Slice(bucket, func(i, j int) bool { return bucket[i].mtime < bucket[j].mtime })
			for _, item := range bucket {
				if total <= opts.TargetBytes {
					break
				}
				if unlinkRegular(root, item.rel) {
					total -= item.size
					removedAny = true
				}
			}
		}
	}

	if removedAny {
		for _, prefix := range pruneOrder {
			walkDirNoFollow(root, prefix, nil, func(rel string) {
				_ = root.Remove(rel) // Harmlessly skips non-empty directories.
			})
		}
	}
}

func unlinkRegular(root *os.Root, rel string) bool {
	info, err := root.Lstat(rel)
	if err != nil || !info.Mode().IsRegular() {
		return false
	}
	return root.Remove(rel) == nil
}
