package sandbox

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"golang.org/x/sys/unix"

	"github.com/rafaelromao/sandman/internal/atomicfs"
)

// SnapshotDirName is the directory a config snapshot has in the folder of the
// batch or Run it belongs to.
const SnapshotDirName = "config"

// snapshotOwnerFile is the file in a config snapshot that the process using
// the snapshot keeps locked. The kernel drops the lock when that process ends,
// however it ends, so a free lock proves that nobody uses the snapshot.
const snapshotOwnerFile = ".sandman-owner.lock"

// SnapshotOwner says what is known about the process that uses a snapshot.
type SnapshotOwner int

const (
	// SnapshotOwnerUnknown means that nothing in the snapshot tells, as in
	// one from a release without the owner file.
	SnapshotOwnerUnknown SnapshotOwner = iota
	// SnapshotInUse means that the owner still runs.
	SnapshotInUse
	// SnapshotAbandoned means that the owner is gone.
	SnapshotAbandoned
)

func (o SnapshotOwner) String() string {
	switch o {
	case SnapshotInUse:
		return "in use"
	case SnapshotAbandoned:
		return "abandoned"
	default:
		return "unknown"
	}
}

// holdSnapshot creates the owner file in dir and locks it for this process.
// The lock lasts as long as the returned file is open and reachable. The file
// is nil where the file system has no locks: the snapshot then has no owner
// file, because one that is never locked would call it abandoned.
func holdSnapshot(dir string) (*os.File, error) {
	path := filepath.Join(dir, snapshotOwnerFile)
	file, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return nil, err
	}
	if err := unix.Flock(int(file.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		_ = file.Close()
		return nil, os.Remove(path)
	}
	return file, nil
}

// ProbeSnapshotOwner reports whether the process that made the snapshot still
// uses it. An abandoned snapshot stays claimed for the caller until it calls
// release, so that no one else removes it meanwhile. The probe never waits and
// never creates the owner file.
func ProbeSnapshotOwner(snapshot *os.Root) (owner SnapshotOwner, release func()) {
	unknown := func() (SnapshotOwner, func()) { return SnapshotOwnerUnknown, func() {} }
	listed, err := snapshot.Lstat(snapshotOwnerFile)
	if err != nil || !listed.Mode().IsRegular() {
		return unknown()
	}
	// O_NONBLOCK: a pipe that replaced the file must not block the open.
	file, err := snapshot.OpenFile(snapshotOwnerFile, os.O_RDWR|unix.O_NONBLOCK, 0)
	if err != nil {
		return unknown()
	}
	if opened, err := file.Stat(); err != nil || !os.SameFile(listed, opened) {
		_ = file.Close()
		return unknown()
	}
	switch err := unix.Flock(int(file.Fd()), unix.LOCK_EX|unix.LOCK_NB); {
	case err == nil:
		return SnapshotAbandoned, func() { _ = file.Close() }
	case errors.Is(err, unix.EWOULDBLOCK):
		_ = file.Close()
		return SnapshotInUse, func() {}
	default:
		_ = file.Close()
		return unknown()
	}
}

// RemoveSnapshot deletes snapshot, which is the SnapshotDirName directory of
// parent, without following any link in it. The owner file goes last: what a
// failed or interrupted removal leaves behind can still be proved abandoned.
func RemoveSnapshot(parent, snapshot *os.Root) error {
	dir, err := snapshot.Open(".")
	if err != nil {
		return err
	}
	names, err := dir.Readdirnames(-1)
	_ = dir.Close()
	if err != nil {
		return err
	}
	var errs []error
	for _, name := range names {
		if name == snapshotOwnerFile {
			continue
		}
		if err := snapshot.RemoveAll(name); err != nil {
			errs = append(errs, err)
		}
	}
	if len(errs) > 0 {
		return errors.Join(errs...)
	}
	if err := snapshot.RemoveAll(snapshotOwnerFile); err != nil {
		return err
	}
	return removeEmptySnapshot(parent, snapshot)
}

// removeEmptySnapshot removes the directory entry of snapshot, unless something
// else has taken its name.
func removeEmptySnapshot(parent, snapshot *os.Root) error {
	listed, err := parent.Lstat(SnapshotDirName)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	emptied, err := snapshot.Stat(".")
	if err != nil {
		return err
	}
	if !os.SameFile(listed, emptied) {
		return errors.New("it was replaced while it was being removed")
	}
	if err := parent.Remove(SnapshotDirName); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

// removeSnapshotIn deletes the snapshot of the batch or Run folder parentDir,
// if there is one. Anything else with that name is unlinked, not followed.
func removeSnapshotIn(parentDir string) error {
	parent, err := os.OpenRoot(parentDir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	defer parent.Close()
	snapshot, err := atomicfs.OpenDirIn(parent, SnapshotDirName)
	if err != nil {
		if errors.Is(err, atomicfs.ErrNotDir) {
			return parent.Remove(SnapshotDirName)
		}
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return fmt.Errorf("open config snapshot: %w", err)
	}
	defer snapshot.Close()
	return RemoveSnapshot(parent, snapshot)
}
