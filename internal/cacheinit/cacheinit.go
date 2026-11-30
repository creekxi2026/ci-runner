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
	DefaultUID           = 1001
	DefaultGID           = 1001
	DefaultMaxBytes      = 10 * 1024 * 1024 * 1024 // 10 GiB
	DefaultTargetBytes   = 8 * 1024 * 1024 * 1024  // 8 GiB
	DefaultMaxAge        = 30 * 24 * time.Hour
	cacheSchema          = "ci-cache-v1"
	dirOpenFlags         = syscall.O_RDONLY | syscall.O_DIRECTORY | syscall.O_NOFOLLOW
	fileNoFollowReadOnly = os.O_RDONLY | syscall.O_NOFOLLOW
)

var fixedNames = []string{"npm", "pip", "gomod", "go-build", "jest"}

// pruneOrder lists rebuildable cache subtrees first and gomod last.
// Unmanaged paths such as data/tools and data/ready.json are intentionally excluded
// from both traversal and the size-eviction watermark.
var pruneOrder = []string{
	"go-build",
	"jest",
	"pip",
	"npm/_cacache",
	"gomod",
}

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

// openDirNoFollow verifies path itself is a real directory (never following a trailing symlink)
// and returns a confined *os.Root rooted at that directory.
func openRootNoFollow(dir string) (*os.Root, error) {
	fd, err := syscall.Open(dir, dirOpenFlags, 0)
	if err != nil {
		return nil, err
	}
	_ = syscall.Close(fd)
	return os.OpenRoot(dir)
}

func statUID(info os.FileInfo) (int, error) {
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return 0, fmt.Errorf("unsupported stat metadata")
	}
	return int(st.Uid), nil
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

	lockFile, err := vol.OpenFile(".initialize.lock", os.O_CREATE|os.O_RDWR|syscall.O_NOFOLLOW, 0o600)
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
	if err := vol.Mkdir("data", 0o755); err != nil && !errors.Is(err, os.ErrExist) {
		return err
	}
	dataRoot, err := vol.OpenRoot("data")
	if err != nil {
		return err
	}
	defer dataRoot.Close()

	dataDir, err := vol.Open("data")
	if err != nil {
		return err
	}
	dataInfo, err := dataDir.Stat()
	_ = dataDir.Close()
	if err != nil {
		return err
	}
	if !dataInfo.IsDir() {
		return fmt.Errorf("cache data root must be a directory")
	}
	ownerUID, err := statUID(dataInfo)
	if err != nil {
		return err
	}
	if ownerUID != os.Getuid() || dataInfo.Mode().Perm()&0o022 != 0 {
		return fmt.Errorf("cache data root must be initializer-owned and not group/world writable")
	}

	if err := dataRoot.Mkdir("tools", 0o755); err != nil && !errors.Is(err, os.ErrExist) {
		return err
	}
	toolsDir, err := dataRoot.Open("tools")
	if err != nil {
		return err
	}
	toolsInfo, err := toolsDir.Stat()
	_ = toolsDir.Close()
	if err != nil {
		return err
	}
	if !toolsInfo.IsDir() {
		return fmt.Errorf("tools must be a directory")
	}
	toolsUID, err := statUID(toolsInfo)
	if err != nil {
		return err
	}
	if toolsUID != os.Getuid() || toolsInfo.Mode().Perm()&0o022 != 0 {
		return fmt.Errorf("tools must be initializer-owned and not group/world writable")
	}

	// Validate ready.json before mutating any cache directories.
	markerExists := false
	markerInfo, err := dataRoot.Lstat("ready.json")
	if err == nil {
		if markerInfo.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("cache marker cannot be a symlink")
		}
		if !markerInfo.Mode().IsRegular() {
			return fmt.Errorf("cache marker must be a regular file")
		}
		f, err := dataRoot.OpenFile("ready.json", fileNoFollowReadOnly, 0)
		if err != nil {
			return err
		}
		raw, readErr := io.ReadAll(io.LimitReader(f, 64*1024))
		_ = f.Close()
		if readErr != nil {
			return readErr
		}
		var marker struct {
			Schema string `json:"schema"`
		}
		if err := json.Unmarshal(raw, &marker); err != nil || marker.Schema != cacheSchema {
			return fmt.Errorf("unsupported cache data schema")
		}
		markerExists = true
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}

	if err := initializeDataRoot(dataRoot, opts); err != nil {
		return err
	}

	// Ensure npm/_cacache exists with worker ownership and 0700 permissions.
	if err := dataRoot.Mkdir("npm/_cacache", 0o700); err != nil && !errors.Is(err, os.ErrExist) {
		return err
	}
	npmCache, err := dataRoot.Open("npm/_cacache")
	if err != nil {
		return err
	}
	npmInfo, err := npmCache.Stat()
	if err != nil {
		_ = npmCache.Close()
		return err
	}
	if !npmInfo.IsDir() {
		_ = npmCache.Close()
		return fmt.Errorf("npm/_cacache must be a directory")
	}
	if err := npmCache.Chown(opts.UID, opts.GID); err != nil {
		_ = npmCache.Close()
		return err
	}
	if err := npmCache.Chmod(0o700); err != nil {
		_ = npmCache.Close()
		return err
	}
	_ = npmCache.Close()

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
		if cerr != nil {
			return cerr
		}
	}
	return nil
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
		info, err := root.Lstat(name)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
		}
		if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
			return &os.PathError{Op: "open", Path: name, Err: syscall.ENOTDIR}
		}
		f, err := root.Open(name)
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
		info, err := root.Lstat(name)
		if err != nil {
			return err
		}
		if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
			return &os.PathError{Op: "open", Path: name, Err: syscall.ENOTDIR}
		}
		f, err := root.Open(name)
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

// pruneCache scans ONLY managed pruneOrder subtrees (never data/tools or ready.json).
// Pass 1 expires old (>MaxAge) files in rebuildable caches directly during traversal so
// expired entries never consume heap before Pass 2 size-based eviction.
func pruneCache(root *os.Root, opts Options) {
	cutoff := opts.Now.Add(-opts.MaxAge).Unix()
	buckets := make([][]cacheFile, len(pruneOrder))
	var total int64
	removedAny := false

	for idx, prefix := range pruneOrder {
		expireDuringWalk := idx < len(pruneOrder)-1 // Everything except gomod.
		var walk func(relDir string)
		walk = func(relDir string) {
			d, err := root.Open(relDir)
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
				if err != nil {
					continue // Atomic replacement by a concurrent writer or vanished entry.
				}
				if info.Mode()&os.ModeSymlink != 0 {
					continue
				}
				if info.IsDir() {
					walk(rel)
					continue
				}
				if !info.Mode().IsRegular() {
					continue
				}
				mtime := info.ModTime().Unix()
				size := info.Size()
				if expireDuringWalk && mtime < cutoff {
					if unlinkRegular(root, rel) {
						removedAny = true
						continue
					}
				}
				total += size
				buckets[idx] = append(buckets[idx], cacheFile{
					mtime: mtime,
					size:  size,
					rel:   rel,
				})
			}
		}
		info, err := root.Lstat(prefix)
		if err != nil || info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
			continue
		}
		walk(prefix)
	}

	// Pass 2: if prunable cache bytes exceed MaxBytes, evict oldest files by priority down to TargetBytes.
	if total > opts.MaxBytes {
		for _, bucket := range buckets {
			if total <= opts.TargetBytes {
				break
			}
			sort.Slice(bucket, func(i, j int) bool {
				return bucket[i].mtime < bucket[j].mtime
			})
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
			removeEmptySubdirs(root, prefix)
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

func removeEmptySubdirs(root *os.Root, prefix string) {
	info, err := root.Lstat(prefix)
	if err != nil || info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return
	}
	var clean func(relDir string)
	clean = func(relDir string) {
		d, err := root.Open(relDir)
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
			st, err := root.Lstat(rel)
			if err != nil || st.Mode()&os.ModeSymlink != 0 || !st.IsDir() {
				continue
			}
			clean(rel)
			_ = root.Remove(rel) // Fails harmlessly if non-empty.
		}
	}
	clean(prefix)
}
