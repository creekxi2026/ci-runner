//go:build !linux

package cacheinit

import (
	"os"
	"path"
	"strings"
	"syscall"
)

const dirOpenFlags = syscall.O_RDONLY | syscall.O_DIRECTORY | syscall.O_NOFOLLOW | syscall.O_CLOEXEC

// openDirNoFollow rejects any symlink (escaping OR intra-root) at every path component of rel
// before opening via root and verifying identity via os.SameFile.
func openDirNoFollow(root *os.Root, rel string) (*os.File, error) {
	cleaned := path.Clean(rel)
	if cleaned == "." || cleaned == "" || strings.HasPrefix(cleaned, "/") || strings.HasPrefix(cleaned, "..") {
		return nil, &os.PathError{Op: "open", Path: rel, Err: syscall.EINVAL}
	}
	var prefix string
	var lastInfo os.FileInfo
	for _, seg := range strings.Split(cleaned, "/") {
		if prefix == "" {
			prefix = seg
		} else {
			prefix = prefix + "/" + seg
		}
		info, err := root.Lstat(prefix)
		if err != nil {
			return nil, err
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return nil, &os.PathError{Op: "open", Path: prefix, Err: syscall.ELOOP}
		}
		if !info.IsDir() {
			return nil, &os.PathError{Op: "open", Path: prefix, Err: syscall.ENOTDIR}
		}
		lastInfo = info
	}
	f, err := root.OpenFile(cleaned, syscall.O_RDONLY|syscall.O_DIRECTORY, 0)
	if err != nil {
		return nil, err
	}
	fdInfo, err := f.Stat()
	if err != nil || !fdInfo.IsDir() || !os.SameFile(lastInfo, fdInfo) {
		_ = f.Close()
		if err != nil {
			return nil, err
		}
		return nil, &os.PathError{Op: "open", Path: cleaned, Err: syscall.ELOOP}
	}
	return f, nil
}

// openFileNoFollow rejects symlinks at every path component of rel before opening.
func openFileNoFollow(root *os.Root, rel string, flag int, perm os.FileMode) (*os.File, error) {
	cleaned := path.Clean(rel)
	if cleaned == "." || cleaned == "" || strings.HasPrefix(cleaned, "/") || strings.HasPrefix(cleaned, "..") {
		return nil, &os.PathError{Op: "open", Path: rel, Err: syscall.EINVAL}
	}
	parts := strings.Split(cleaned, "/")
	var prefix string
	for i, seg := range parts {
		if prefix == "" {
			prefix = seg
		} else {
			prefix = prefix + "/" + seg
		}
		info, err := root.Lstat(prefix)
		if err != nil {
			if i == len(parts)-1 && os.IsNotExist(err) && flag&os.O_CREATE != 0 {
				break
			}
			return nil, err
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return nil, &os.PathError{Op: "open", Path: prefix, Err: syscall.ELOOP}
		}
		if i < len(parts)-1 && !info.IsDir() {
			return nil, &os.PathError{Op: "open", Path: prefix, Err: syscall.ENOTDIR}
		}
	}
	return root.OpenFile(cleaned, flag, perm)
}
