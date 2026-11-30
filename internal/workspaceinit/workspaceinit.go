package workspaceinit

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"syscall"
	"time"
)

const (
	DefaultTemplatesDir = "/templates"
	DefaultHomeDir      = "/job-home"
	DefaultRunnerSource = "/opt/actions-runner"
	DefaultWorkerUID    = 1001
	DefaultWorkerGID    = 1001
	TemplateMaxAge      = 7 * 24 * time.Hour
)

var keyPattern = regexp.MustCompile(`^[a-f0-9]{64}$`)

// Counts tracks reflink-cloned vs byte-copied bytes during workspace preparation.
type Counts struct {
	ClonedBytes int64 `json:"cloned_bytes"`
	CopiedBytes int64 `json:"copied_bytes"`
}

// PrepareOptions configures Prepare.
type PrepareOptions struct {
	TemplatesDir   string
	ImageID        string
	HomeDir        string
	RunnerSource   string
	RequireReflink bool
	TemplateUID    int
	TemplateGID    int
	WorkerUID      int
	WorkerGID      int
}

// ValidateKey ensures value is a 64-char lowercase hex SHA256 digest.
func ValidateKey(value string) error {
	if !keyPattern.MatchString(value) {
		return fmt.Errorf("expected a SHA256 template identity")
	}
	return nil
}

func isReflinkFallback(err error) bool {
	return errors.Is(err, syscall.EXDEV) ||
		errors.Is(err, syscall.EOPNOTSUPP) ||
		errors.Is(err, syscall.ENOTTY) ||
		errors.Is(err, syscall.EINVAL)
}

func isRelativeTo(target, root string) bool {
	rel, err := filepath.Rel(root, target)
	if err != nil {
		return false
	}
	return rel == "." || (rel != ".." && !strings.HasPrefix(rel, ".."+string(os.PathSeparator)))
}

// CloneTree recursively clones regular files (via Linux FICLONE with byte-copy fallback),
// directories, and optional template-internal symlinks into dest, setting ownership to uid:gid.
func CloneTree(source, dest string, uid, gid int, counts *Counts, requireClone bool, linkRoot string) error {
	if counts == nil {
		counts = &Counts{}
	}
	var resolvedLinkRoot string
	if linkRoot != "" {
		var err error
		resolvedLinkRoot, err = filepath.EvalSymlinks(linkRoot)
		if err != nil {
			return err
		}
	}
	return cloneTreeRec(source, dest, uid, gid, counts, requireClone, resolvedLinkRoot)
}

func cloneTreeRec(source, dest string, uid, gid int, counts *Counts, requireClone bool, resolvedLinkRoot string) error {
	if err := os.Mkdir(dest, 0o700); err != nil {
		return err
	}
	entries, err := os.ReadDir(source)
	if err != nil {
		return err
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].Name() < entries[j].Name() })
	buf := make([]byte, 1024*1024)

	for _, entry := range entries {
		srcPath := filepath.Join(source, entry.Name())
		dstPath := filepath.Join(dest, entry.Name())
		st, err := os.Lstat(srcPath)
		if err != nil {
			return err
		}
		mode := st.Mode()
		switch {
		case mode.IsDir():
			if err := cloneTreeRec(srcPath, dstPath, uid, gid, counts, requireClone, resolvedLinkRoot); err != nil {
				return err
			}
		case mode&os.ModeSymlink != 0 && resolvedLinkRoot != "":
			link, err := os.Readlink(srcPath)
			if err != nil {
				return err
			}
			if filepath.IsAbs(link) {
				return fmt.Errorf("runner link escapes template")
			}
			resolvedTarget, err := filepath.EvalSymlinks(srcPath)
			if err != nil || !isRelativeTo(resolvedTarget, resolvedLinkRoot) {
				return fmt.Errorf("runner link escapes template")
			}
			if err := os.Symlink(link, dstPath); err != nil {
				return err
			}
			if err := os.Lchown(dstPath, uid, gid); err != nil {
				return err
			}
		case mode.IsRegular():
			if err := cloneRegularFile(srcPath, dstPath, st, uid, gid, counts, requireClone, buf); err != nil {
				return err
			}
		default:
			return fmt.Errorf("template contains unsupported file type")
		}
	}
	return os.Chown(dest, uid, gid)
}

func cloneRegularFile(srcPath, dstPath string, st os.FileInfo, uid, gid int, counts *Counts, requireClone bool, buf []byte) error {
	src, err := os.OpenFile(srcPath, os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return err
	}
	defer src.Close()

	dst, err := os.OpenFile(dstPath, os.O_WRONLY|os.O_CREATE|os.O_EXCL|syscall.O_NOFOLLOW, 0o600)
	if err != nil {
		return err
	}

	cleanup := true
	defer func() {
		_ = dst.Close()
		if cleanup {
			_ = os.Remove(dstPath)
		}
	}()

	if err := tryReflink(dst, src); err == nil {
		counts.ClonedBytes += st.Size()
	} else {
		if requireClone || !isReflinkFallback(err) {
			return err
		}
		if _, err := io.CopyBuffer(dst, src, buf); err != nil {
			return err
		}
		counts.CopiedBytes += st.Size()
	}
	if err := dst.Chmod((st.Mode().Perm() & 0o111) | 0o600); err != nil {
		return err
	}
	if err := dst.Chown(uid, gid); err != nil {
		return err
	}
	if err := dst.Close(); err != nil {
		return err
	}
	cleanup = false
	return nil
}

// Manifest builds a deterministic file/symlink digest map for path without following symlinks.
func Manifest(root string) (map[string]any, error) {
	files := map[string]any{}
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if p == root {
			return nil
		}
		rel, err := filepath.Rel(root, p)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		if d.Type()&os.ModeSymlink != 0 {
			link, err := os.Readlink(p)
			if err != nil {
				return err
			}
			files[rel] = map[string]any{"link": link}
			return nil
		}
		if d.Type().IsRegular() {
			f, err := os.OpenFile(p, os.O_RDONLY|syscall.O_NOFOLLOW, 0)
			if err != nil {
				return err
			}
			h := sha256.New()
			n, copyErr := io.Copy(h, f)
			_ = f.Close()
			if copyErr != nil {
				return copyErr
			}
			files[rel] = map[string]any{
				"sha256": hex.EncodeToString(h.Sum(nil)),
				"bytes":  n,
			}
		}
		return nil
	})
	return files, err
}

// DurableManifest fsyncs all regular files inside directory (never following symlinks)
// and atomically writes and fsyncs manifest.json.
func DurableManifest(directory string, data map[string]any) error {
	err := filepath.WalkDir(directory, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		// Never follow symlinks when fsyncing template files.
		if d.Type()&os.ModeSymlink != 0 || !d.Type().IsRegular() {
			return nil
		}
		f, err := os.OpenFile(p, os.O_RDONLY|syscall.O_NOFOLLOW, 0)
		if err != nil {
			return err
		}
		syncErr := f.Sync()
		_ = f.Close()
		return syncErr
	})
	if err != nil {
		return err
	}

	encoded, err := json.Marshal(data)
	if err != nil {
		return err
	}
	mf, err := os.OpenFile(filepath.Join(directory, "manifest.json"), os.O_WRONLY|os.O_CREATE|os.O_EXCL|syscall.O_NOFOLLOW, 0o644)
	if err != nil {
		return err
	}
	_, werr := mf.Write(encoded)
	if werr == nil {
		werr = mf.Sync()
	}
	cerr := mf.Close()
	if werr != nil {
		return werr
	}
	return cerr
}

// Publish atomically publishes an immutable template under <root>/<kind>/<identity>.
func Publish(root, kind, identity string, build func(staging string) (map[string]any, error)) (string, error) {
	if err := ValidateKey(identity); err != nil {
		return "", err
	}
	parent := filepath.Join(root, kind)
	if err := os.MkdirAll(parent, 0o700); err != nil {
		return "", err
	}
	target := filepath.Join(parent, identity)
	if st, err := os.Lstat(target); err == nil {
		if st.Mode()&os.ModeSymlink != 0 || !st.IsDir() {
			return "", fmt.Errorf("template target must be a directory")
		}
		mf, err := os.OpenFile(filepath.Join(target, "manifest.json"), os.O_RDONLY|syscall.O_NOFOLLOW, 0)
		if err != nil {
			return "", err
		}
		raw, readErr := io.ReadAll(mf)
		_ = mf.Close()
		if readErr != nil {
			return "", readErr
		}
		var info struct {
			Identity string `json:"identity"`
			Kind     string `json:"kind"`
		}
		if err := json.Unmarshal(raw, &info); err != nil || info.Identity != identity || info.Kind != kind {
			return "", fmt.Errorf("template identity mismatch")
		}
		return target, nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return "", err
	}

	staging := filepath.Join(parent, identity+".staging")
	if err := os.RemoveAll(staging); err != nil {
		return "", err
	}
	if err := os.Mkdir(staging, 0o700); err != nil {
		return "", err
	}
	success := false
	defer func() {
		if !success {
			_ = os.RemoveAll(staging)
		}
	}()

	extra, err := build(staging)
	if err != nil {
		return "", err
	}
	payload := map[string]any{
		"identity": identity,
		"kind":     kind,
	}
	for k, v := range extra {
		payload[k] = v
	}
	if err := DurableManifest(staging, payload); err != nil {
		return "", err
	}
	if err := os.Rename(staging, target); err != nil {
		return "", err
	}
	dirFD, err := os.Open(parent)
	if err != nil {
		return "", err
	}
	syncErr := dirFD.Sync()
	_ = dirFD.Close()
	if syncErr != nil {
		return "", syncErr
	}
	success = true
	return target, nil
}

// PruneOldTemplates removes runner template directories older than maxAge except keepIdentity.
func PruneOldTemplates(root, keepIdentity string, maxAge time.Duration, now time.Time) ([]string, error) {
	if now.IsZero() {
		now = time.Now()
	}
	parent := filepath.Join(root, "runner")
	st, err := os.Lstat(parent)
	if errors.Is(err, os.ErrNotExist) || (err == nil && !st.IsDir()) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	entries, err := os.ReadDir(parent)
	if err != nil {
		return nil, err
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].Name() < entries[j].Name() })
	cutoff := now.Add(-maxAge)
	var removed []string
	for _, entry := range entries {
		name := entry.Name()
		if name == keepIdentity || !keyPattern.MatchString(name) {
			continue
		}
		full := filepath.Join(parent, name)
		info, err := os.Lstat(full)
		if err != nil || info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
			continue
		}
		if info.ModTime().Before(cutoff) {
			if err := os.RemoveAll(full); err != nil {
				return removed, err
			}
			removed = append(removed, name)
		}
	}
	return removed, nil
}

// Prepare publishes/reuses the runner template, prunes stale templates, and clones a private job home.
func Prepare(opts PrepareOptions) (Counts, error) {
	var counts Counts
	if err := ValidateKey(opts.ImageID); err != nil {
		return counts, err
	}
	if opts.TemplatesDir == "" {
		opts.TemplatesDir = DefaultTemplatesDir
	}
	if opts.HomeDir == "" {
		opts.HomeDir = DefaultHomeDir
	}
	if opts.RunnerSource == "" {
		opts.RunnerSource = DefaultRunnerSource
	}

	template, err := Publish(opts.TemplatesDir, "runner", opts.ImageID, func(staging string) (map[string]any, error) {
		filesDir := filepath.Join(staging, "files")
		if err := CloneTree(opts.RunnerSource, filesDir, opts.TemplateUID, opts.TemplateGID, &counts, false, opts.RunnerSource); err != nil {
			return nil, err
		}
		files, err := Manifest(filesDir)
		if err != nil {
			return nil, err
		}
		return map[string]any{
			"source": "immutable runner image",
			"files":  files,
		}, nil
	})
	if err != nil {
		return counts, err
	}

	now := time.Now()
	if err := os.Chtimes(template, now, now); err != nil {
		return counts, err
	}
	if _, err := PruneOldTemplates(opts.TemplatesDir, opts.ImageID, TemplateMaxAge, now); err != nil {
		return counts, err
	}

	existing, err := os.ReadDir(opts.HomeDir)
	if err != nil {
		return counts, err
	}
	if len(existing) > 0 {
		return counts, fmt.Errorf("job home must be empty before initialization")
	}

	private := filepath.Join(opts.HomeDir, ".runner-staging")
	templateFiles := filepath.Join(template, "files")
	if err := CloneTree(templateFiles, private, opts.WorkerUID, opts.WorkerGID, &counts, opts.RequireReflink, templateFiles); err != nil {
		return counts, err
	}
	stagedEntries, err := os.ReadDir(private)
	if err != nil {
		return counts, err
	}
	for _, entry := range stagedEntries {
		if err := os.Rename(filepath.Join(private, entry.Name()), filepath.Join(opts.HomeDir, entry.Name())); err != nil {
			return counts, err
		}
	}
	if err := os.Remove(private); err != nil {
		return counts, err
	}

	readyPath := filepath.Join(opts.HomeDir, ".ci-workspace-ready")
	if err := os.WriteFile(readyPath, []byte(opts.ImageID+"\n"), 0o644); err != nil {
		return counts, err
	}
	if err := os.Chown(readyPath, opts.WorkerUID, opts.WorkerGID); err != nil {
		return counts, err
	}
	if err := os.Chown(opts.HomeDir, opts.WorkerUID, opts.WorkerGID); err != nil {
		return counts, err
	}
	if err := os.Chmod(opts.HomeDir, 0o700); err != nil {
		return counts, err
	}
	return counts, nil
}

// RunPreparedCLI enforces root-only ownership on templatesDir, locks template.lock, and executes Prepare.
func RunPreparedCLI(opts PrepareOptions) (Counts, error) {
	if os.Getuid() != 0 {
		return Counts{}, fmt.Errorf("administrator initializer required")
	}
	if opts.TemplatesDir == "" {
		opts.TemplatesDir = DefaultTemplatesDir
	}
	st, err := os.Lstat(opts.TemplatesDir)
	if err != nil {
		return Counts{}, err
	}
	if st.Mode()&os.ModeSymlink != 0 || !st.IsDir() {
		return Counts{}, fmt.Errorf("templates root must be root-owned 0700")
	}
	sys, ok := st.Sys().(*syscall.Stat_t)
	if !ok || sys.Uid != 0 || st.Mode().Perm()&0o077 != 0 {
		return Counts{}, fmt.Errorf("templates root must be root-owned 0700")
	}

	lockPath := filepath.Join(opts.TemplatesDir, "template.lock")
	lockFile, err := os.OpenFile(lockPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND|syscall.O_NOFOLLOW, 0o600)
	if err != nil {
		return Counts{}, err
	}
	defer lockFile.Close()
	if err := syscall.Flock(int(lockFile.Fd()), syscall.LOCK_EX); err != nil {
		return Counts{}, err
	}

	opts.TemplateUID = 0
	opts.TemplateGID = 0
	opts.WorkerUID = DefaultWorkerUID
	opts.WorkerGID = DefaultWorkerGID
	return Prepare(opts)
}
