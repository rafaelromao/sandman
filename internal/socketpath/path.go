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
	"strings"
)

// SunPathLimit is the maximum number of bytes a Unix socket path may
// occupy on the most restrictive host sandman supports. Paths longer
// than this are mapped to a short deterministic address under /tmp, on
// every host. Daemons bind the address Path returns; clients look it up
// with ClientPath.
const SunPathLimit = 103

// userDirPrefix plus a user id names that user's socket directory.
const userDirPrefix = "sandman-"

// host is what the address of a socket depends on besides its logical path.
type host struct {
	sharedDir string // the directory that every user can create entries in
	uid       int    // the effective user of this process
}

func thisHost() host { return host{sharedDir: "/tmp", uid: os.Geteuid()} }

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
func Path(logicalPath string) string { return thisHost().path(logicalPath) }

func (h host) path(logicalPath string) string {
	if len(logicalPath) <= SunPathLimit {
		return logicalPath
	}
	return h.addressFor(h.uid, logicalPath)
}

func (h host) addressFor(uid int, logicalPath string) string {
	return filepath.Join(h.sharedDir, userDirPrefix+strconv.Itoa(uid), digest(logicalPath)+".sock")
}

func digest(logicalPath string) string {
	hash := sha256.Sum256([]byte(logicalPath))
	return hex.EncodeToString(hash[:12])
}

// directoryUID returns the user whose socket directory holds the address, and
// whether the address is in such a directory at all.
func (h host) directoryUID(address string) (int, bool) {
	dir := filepath.Dir(address)
	digits, ok := strings.CutPrefix(filepath.Base(dir), userDirPrefix)
	if !ok || filepath.Dir(dir) != h.sharedDir {
		return 0, false
	}
	uid, err := strconv.ParseUint(digits, 10, 32)
	if err != nil {
		return 0, false
	}
	return int(uid), true
}
