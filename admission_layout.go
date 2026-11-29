package main

import (
	"errors"
	"fmt"
	"os"
	"syscall"
)

// The shared lock is used only to initialize/verify the on-disk schema once.
// Runtime admission and cleanup use the pool's mutex and exclusive owner lock.
func (s *sharedWork) initializeLayout() error {
	if err := syscall.Flock(int(s.lock.Fd()), syscall.LOCK_EX); err != nil {
		return err
	}
	defer syscall.Flock(int(s.lock.Fd()), syscall.LOCK_UN)
	want := sharedWorkSchema + "\n" + s.volume + "\nadmission=per-pool-v1\n"
	got, err := s.root.ReadFile("schema")
	if err == nil {
		if string(got) != want {
			return fmt.Errorf("shared work schema/volume mismatch")
		}
		return nil
	}
	if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return s.writeAtomic("schema", []byte(want))
}
