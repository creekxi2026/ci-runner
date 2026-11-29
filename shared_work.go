package main

// One disk volume is shared by controllers, never by job roots.
// Each pool has an exclusive owner and independent durable admission records.
import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"syscall"
	"time"
)

const sharedWorkSchema = "shared-disk-v2"
const defaultPoolJobLimit = 3

var errCapacity = errors.New("pool job capacity full")

type workLease struct {
	Owner   string
	Created time.Time
	Shared  bool
}
type sharedWork struct {
	root            *os.Root
	lock, ownerLock *os.File
	mu              sync.Mutex
	volume, owner   string
	limit           int
	leaseDir        string
}

func openSharedWork(path, volume, owner string, limits ...int) (*sharedWork, error) {
	if path == "" || volume == "" || owner == "" || filepath.Base(owner) != owner || owner == "." || owner == ".." {
		return nil, fmt.Errorf("shared work path, volume and safe deployment owner required")
	}
	root, err := os.OpenRoot(path)
	if err != nil {
		return nil, err
	}
	limit := defaultPoolJobLimit
	if len(limits) > 0 {
		limit = limits[0]
	}
	if limit < 1 || limit > 3 {
		root.Close()
		return nil, fmt.Errorf("pool job limit must be 1..3")
	}
	s := &sharedWork{root: root, volume: volume, owner: owner, limit: limit, leaseDir: "pool-leases/" + owner}
	fail := func(e error) (*sharedWork, error) { s.Close(); return nil, e }
	// Controllers run as root. Jobs cannot see these root-owned directories.
	for _, p := range []string{"leases", "pool-leases", "owners", "jobs", "templates"} {
		if err = root.Mkdir(p, 0700); err != nil && !errors.Is(err, os.ErrExist) {
			return fail(err)
		}
	}
	s.lock, err = root.OpenFile("admission.lock", os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return fail(err)
	}
	s.ownerLock, err = root.OpenFile("owners/"+owner, os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return fail(err)
	}
	if err = syscall.Flock(int(s.ownerLock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		return fail(fmt.Errorf("controller owner already active: %w", err))
	}
	err = s.initializeLayout()
	if err == nil {
		err = root.Mkdir(s.leaseDir, 0700)
		if errors.Is(err, os.ErrExist) {
			err = nil
		}
	}

	if err != nil {
		return fail(err)
	}
	return s, nil
}
func (s *sharedWork) Close() {
	if s.ownerLock != nil {
		s.ownerLock.Close()
	}
	if s.lock != nil {
		s.lock.Close()
	}
	if s.root != nil {
		s.root.Close()
	}
}
func (s *sharedWork) locked(fn func() error) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return fn()
}
func (s *sharedWork) writeAtomic(p string, b []byte) error {
	f, e := s.root.OpenFile(p+".new", os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0600)
	if e != nil {
		return e
	}
	_, e = f.Write(b)
	if e == nil {
		e = f.Sync()
	}
	c := f.Close()
	if e != nil {
		return e
	}
	if c != nil {
		return c
	}
	if e = s.root.Rename(p+".new", p); e != nil {
		return e
	}
	d, e := s.root.Open(filepath.Dir(p))
	if e != nil {
		return e
	}
	defer d.Close()
	return d.Sync()
}
func (s *sharedWork) leases() (map[string]workLease, error) {
	d, e := s.root.Open(s.leaseDir)
	if e != nil {
		return nil, e
	}
	defer d.Close()
	entries, e := d.ReadDir(-1)
	if e != nil {
		return nil, e
	}
	result := map[string]workLease{}
	for _, entry := range entries {
		n := entry.Name()
		if filepath.Ext(n) == ".new" {
			continue
		} // uncommitted journal: no resources created yet
		if !validJobName.MatchString(n) || !entry.Type().IsRegular() {
			return nil, fmt.Errorf("invalid admission record")
		}
		b, e := s.root.ReadFile(s.leaseDir + "/" + n)
		if e != nil {
			return nil, e
		}
		var l workLease
		if e = json.Unmarshal(b, &l); e != nil || l.Owner != s.owner || l.Created.IsZero() {
			return nil, fmt.Errorf("invalid admission lease")
		}
		result[n] = l
	}
	return result, nil
}
func (s *sharedWork) reserve(n string, adopt bool) error {
	if !validJobName.MatchString(n) {
		return fmt.Errorf("invalid job name")
	}
	return s.locked(func() error {
		all, e := s.leases()
		if e != nil {
			return e
		}
		if l, ok := all[n]; ok {
			if l.Owner != s.owner {
				return fmt.Errorf("foreign job lease")
			}
			if adopt {
				return nil
			}
			return fmt.Errorf("job lease already exists")
		}
		if !adopt && len(all) >= s.limit {
			return errCapacity
		}
		b, _ := json.Marshal(workLease{s.owner, time.Now().UTC(), !adopt})
		return s.writeAtomic(s.leaseDir+"/"+n, b)
	})
}
func (s *sharedWork) owned() (map[string]workLease, error) {
	result := map[string]workLease{}
	e := s.locked(func() error {
		all, e := s.leases()
		if e != nil {
			return e
		}
		for n, l := range all {
			if l.Owner == s.owner {
				result[n] = l
			}
		}
		return nil
	})
	return result, e
}
func (s *sharedWork) checkOwner(n string) error {
	b, e := s.root.ReadFile(s.leaseDir + "/" + n)
	if e != nil {
		return e
	}
	var l workLease
	if json.Unmarshal(b, &l) != nil || l.Owner != s.owner {
		return fmt.Errorf("foreign lease")
	}
	return nil
}
func (s *sharedWork) prepare(n string) error {
	if !validJobName.MatchString(n) {
		return fmt.Errorf("invalid job name")
	}
	if e := s.checkOwner(n); e != nil {
		return e
	}
	var usage syscall.Statfs_t
	if e := syscall.Statfs(s.root.Name(), &usage); e != nil {
		return e
	}
	if uint64(usage.Bavail)*uint64(usage.Bsize) < 5*1024*1024*1024 {
		return fmt.Errorf("less than 5 GiB free on work filesystem")
	}
	// Write the lease before any directory or Docker resource: crash recovery can
	// always identify the owner, even if initialization is interrupted.
	if e := s.root.Mkdir("jobs/"+n, 0700); e != nil {
		return e
	}
	for _, d := range []struct {
		name string
		uid  int
		mode os.FileMode
	}{{"home", 1001, 0700}, {"tmp", 1001, 01777}} {
		p := "jobs/" + n + "/" + d.name
		if e := s.root.Mkdir(p, 0700); e != nil {
			return e
		}
		if e := s.root.Chown(p, d.uid, d.uid); e != nil {
			return e
		}
		mode := d.mode
		if d.name == "tmp" {
			mode = 0777 | os.ModeSticky
		}
		if e := s.root.Chmod(p, mode); e != nil {
			return e
		}
	}
	return nil
}
func (s *sharedWork) removeData(n string) error {
	if !validJobName.MatchString(n) {
		return fmt.Errorf("invalid job name")
	}
	if e := s.checkOwner(n); e != nil {
		return e
	}
	// Root.RemoveAll confines traversal, including hostile symlinks from a job.
	return s.root.RemoveAll("jobs/" + n)
}
func (s *sharedWork) release(n string) error {
	return s.locked(func() error {
		if e := s.checkOwner(n); e != nil {
			return e
		}
		if _, e := s.root.Lstat("jobs/" + n); !errors.Is(e, os.ErrNotExist) {
			return fmt.Errorf("job data must be removed before release")
		}
		if e := s.root.Remove(s.leaseDir + "/" + n); e != nil {
			return e
		}
		d, e := s.root.Open(s.leaseDir)
		if e != nil {
			return e
		}
		defer d.Close()
		return d.Sync()
	})
}
type diskVolume struct {
	Name, Driver string
	Labels       map[string]string
	Options      map[string]string
}

func (f *fleet) diskMount(n, sub, target string) obj {
	return obj{"Type": "volume", "Source": f.work.volume, "Target": target, "VolumeOptions": obj{"NoCopy": true, "Subpath": "jobs/" + n + "/" + sub}}
}

func (f *fleet) prepareJobDisk(_ context.Context, n string, host obj) error {
	if f.work == nil {
		return nil
	}
	if err := f.work.prepare(n); err != nil {
		return err
	}
	host["Mounts"] = []obj{f.diskMount(n, "home", "/home/runner"), f.diskMount(n, "tmp", "/tmp")}
	return nil
}

func (f *fleet) removeJobDisk(n string) error {
	if f.work == nil {
		return nil
	}
	return f.work.removeData(n)
}
