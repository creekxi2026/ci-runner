//go:build linux

package cacheinit

import (
	"os"
	"path"
	"strings"
	"syscall"
)

const dirOpenFlags = syscall.O_RDONLY | syscall.O_DIRECTORY | syscall.O_NOFOLLOW | syscall.O_CLOEXEC

// openDirNoFollow opens rel beneath root component-by-component using kernel openat(O_NOFOLLOW|O_DIRECTORY),
// rejecting BOTH escaping and intra-root symlinks with zero TOCTOU window.
func openDirNoFollow(root *os.Root, rel string) (*os.File, error) {
	cleaned := path.Clean(rel)
	if cleaned == "." || cleaned == "" || strings.HasPrefix(cleaned, "/") || strings.HasPrefix(cleaned, "..") {
		return nil, &os.PathError{Op: "openat", Path: rel, Err: syscall.EINVAL}
	}
	rootFile, err := root.Open(".")
	if err != nil {
		return nil, err
	}
	curFD := int(rootFile.Fd())
	defer rootFile.Close()

	segments := strings.Split(cleaned, "/")
	ownedFD := -1
	for _, seg := range segments {
		nextFD, err := syscall.Openat(curFD, seg, dirOpenFlags, 0)
		if ownedFD >= 0 {
			_ = syscall.Close(ownedFD)
		}
		if err != nil {
			return nil, &os.PathError{Op: "openat", Path: rel, Err: err}
		}
		ownedFD = nextFD
		curFD = nextFD
	}
	return os.NewFile(uintptr(ownedFD), path.Join(root.Name(), cleaned)), nil
}

// openFileNoFollow opens an existing regular file rel beneath root without following any symlinks.
func openFileNoFollow(root *os.Root, rel string, flag int, perm os.FileMode) (*os.File, error) {
	cleaned := path.Clean(rel)
	if cleaned == "." || cleaned == "" || strings.HasPrefix(cleaned, "/") || strings.HasPrefix(cleaned, "..") {
		return nil, &os.PathError{Op: "openat", Path: rel, Err: syscall.EINVAL}
	}
	dir, base := path.Split(cleaned)
	var parent *os.File
	var err error
	if dir == "" {
		parent, err = root.Open(".")
	} else {
		parent, err = openDirNoFollow(root, strings.TrimSuffix(dir, "/"))
	}
	if err != nil {
		return nil, err
	}
	defer parent.Close()

	fd, err := syscall.Openat(int(parent.Fd()), base, flag|syscall.O_NOFOLLOW|syscall.O_CLOEXEC, uint32(perm))
	if err != nil {
		return nil, &os.PathError{Op: "openat", Path: rel, Err: err}
	}
	return os.NewFile(uintptr(fd), path.Join(root.Name(), cleaned)), nil
}
