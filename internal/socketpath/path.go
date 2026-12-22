// Package socketpath owns the Unix sockets that Sandman processes talk over:
// the address a socket gets, how a daemon binds it and how a client reaches
// it. Production code dials and listens on Unix sockets only through here.
package socketpath

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"strconv"
)

// SunPathLimit is the maximum number of bytes a Unix socket path may
// occupy on the most restrictive host sandman supports. Paths longer
// than this are mapped to a short deterministic address under /tmp so
// the bind always succeeds and every consumer (bind, dial, os.Stat,
// liveness probes, attach, portal discovery) sees the same effective
// path on every host.
const SunPathLimit = 103

// Tests replace these: the directory every user shares, and who runs the
// process.
var (
	sharedDir    = "/tmp"
	effectiveUID = os.Geteuid
)

// userDirPrefix plus a user id names that user's socket directory.
const userDirPrefix = "sandman-"

// Path returns the address a daemon of the current user binds for a Unix
// socket. When the logical filesystem path fits inside SunPathLimit, it is
// returned verbatim so existing on-disk locations and permissions are
// preserved. A longer path maps to `/tmp/sandman-<uid>/<hash>.sock`, in a
// directory that only the current user can enter (Listen creates it). The
// same contract applies on every host; the resolver has no platform branch.
//
// The hash is a 12-byte (24-hex-char) prefix of the SHA-256 of the full
// logical path, so different long paths do not collide on the same address.
// The result is well under any host's sun_path limit.
func Path(logicalPath string) string {
	if len(logicalPath) <= SunPathLimit {
		return logicalPath
	}
	return addressFor(effectiveUID(), logicalPath)
}

func addressFor(uid int, logicalPath string) string {
	return filepath.Join(sharedDir, userDirPrefix+strconv.Itoa(uid), digest(logicalPath)+".sock")
}

func digest(logicalPath string) string {
	hash := sha256.Sum256([]byte(logicalPath))
	return hex.EncodeToString(hash[:12])
}

// directoryUID returns the user whose socket directory holds the address, and
// whether the address is in such a directory at all.
func directoryUID(address string) (int, bool) {
	dir := filepath.Dir(address)
	name := filepath.Base(dir)
	if filepath.Dir(dir) != sharedDir || len(name) <= len(userDirPrefix) || name[:len(userDirPrefix)] != userDirPrefix {
		return 0, false
	}
	uid, err := strconv.ParseUint(name[len(userDirPrefix):], 10, 32)
	if err != nil {
		return 0, false
	}
	return int(uid), true
}
