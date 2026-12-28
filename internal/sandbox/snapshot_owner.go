package sandbox

import (
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"

	"golang.org/x/sys/unix"

	"github.com/rafaelromao/sandman/internal/atomicfs"
)

// SnapshotDirName is the directory a config snapshot has in the folder of the
// batch or Run it belongs to.
const SnapshotDirName = "config"

// snapshotOwnerFile marks a config snapshot whose directory its owner, the
// process that made it, keeps locked. The kernel drops that lock when the
// process ends, however it ends, so a marked snapshot without a lock has no
// owner any more. There is no process id in it that another process could get.
//
// The lock is on the directory and not on this file, because a container can
// write to .sandman in some setups. It could replace the file, but not the
// directory without destroying the snapshot. Nothing it writes here makes a
// locked snapshot look unused.
//
// The file names the host, because a lock is visible within one kernel only: a
// Sandman in a virtual machine or on another host that shares the repository
// would find a free one.
const snapshotOwnerFile = ".sandman-owner"

// ownerRecordOf returns the content of the owner file for a host name. It is a
// digest, because agents can read the file and need not learn the name.
func ownerRecordOf(hostname string) string {
	sum := sha256.Sum256([]byte("sandman config snapshot\x00" + runtime.GOOS + "\x00" + hostname))
	return hex.EncodeToString(sum[:]) + "\n"
}

// SnapshotOwner says what is known about the process that uses a snapshot.
type SnapshotOwner int

const (
	// SnapshotOwnerUnknown means that nobody seen from here uses the snapshot,
	// but nothing in it proves that its owner is gone. One from an earlier
	// release or from another host is like that.
	SnapshotOwnerUnknown SnapshotOwner = iota
	// SnapshotInUse means that the owner still runs.
	SnapshotInUse
	// SnapshotAbandoned means that the owner is gone, or that the snapshot is
	// the empty rest of one.
	SnapshotAbandoned
)

// holdSnapshot locks dir for this process and marks it with the owner file.
// The lock lasts as long as the returned file is open and reachable. The file
// is nil where the directory cannot be locked, as on a file system without
// locks, or the host has no name. The snapshot then has no owner file, because
// one without a lock would call it abandoned.
func holdSnapshot(dir string) (*os.File, error) {
	hostname, err := os.Hostname()
	if err != nil {
		return nil, nil
	}
	lock, err := os.Open(dir)
	if err != nil {
		return nil, err
	}
	if err := unix.Flock(int(lock.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		_ = lock.Close()
		return nil, nil
	}
	if err := os.WriteFile(filepath.Join(dir, snapshotOwnerFile), []byte(ownerRecordOf(hostname)), 0600); err != nil {
		_ = lock.Close()
		return nil, err
	}
	return lock, nil
}

// ProbeSnapshotOwner reports whether the process that made the snapshot still
// uses it. A snapshot that is not in use stays locked for the caller until it
// calls release, so that no one else removes it meanwhile. The probe never
// waits and changes nothing in the snapshot.
func ProbeSnapshotOwner(snapshot *os.Root) (owner SnapshotOwner, release func()) {
	lock, err := snapshot.Open(".")
	if err != nil {
		return SnapshotOwnerUnknown, func() {}
	}
	if err := unix.Flock(int(lock.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		_ = lock.Close()
		if errors.Is(err, unix.EWOULDBLOCK) {
			return SnapshotInUse, func() {}
		}
		return SnapshotOwnerUnknown, func() {}
	}
	release = func() { _ = lock.Close() }
	// The owner file is there before the snapshot gets its name, so an empty
	// one is what is left when a removal could not delete the directory itself.
	_, err = lock.Readdirnames(1)
	if errors.Is(err, io.EOF) || ownedByThisHost(snapshot) {
		return SnapshotAbandoned, release
	}
	return SnapshotOwnerUnknown, release
}

// ownedByThisHost reports whether the owner file of the snapshot is one that a
// process of this host wrote. Anything else with its name does not count.
func ownedByThisHost(snapshot *os.Root) bool {
	hostname, err := os.Hostname()
	if err != nil {
		return false
	}
	listed, err := snapshot.Lstat(snapshotOwnerFile)
	if err != nil || !listed.Mode().IsRegular() {
		return false
	}
	// O_NONBLOCK: a pipe that replaced the file must not block the open.
	file, err := snapshot.OpenFile(snapshotOwnerFile, os.O_RDONLY|unix.O_NONBLOCK, 0)
	if err != nil {
		return false
	}
	defer file.Close()
	if opened, err := file.Stat(); err != nil || !os.SameFile(listed, opened) {
		return false
	}
	want := ownerRecordOf(hostname)
	record, err := io.ReadAll(io.LimitReader(file, int64(len(want))+1))
	return err == nil && string(record) == want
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
	var firstErr error
	failed := 0
	for _, name := range names {
		if name == snapshotOwnerFile {
			continue
		}
		if err := snapshot.RemoveAll(name); err != nil {
			failed++
			firstErr = cmp.Or(firstErr, err)
		}
	}
	if failed > 1 {
		return fmt.Errorf("%w (and %d more)", firstErr, failed-1)
	}
	if firstErr != nil {
		return firstErr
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
