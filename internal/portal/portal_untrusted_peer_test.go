package portal

import (
	"errors"
	"testing"

	"github.com/rafaelromao/sandman/internal/socketpath"
	"github.com/rafaelromao/sandman/internal/testenv"
)

// The Portal neither shows output from, nor trusts the process id of, a
// socket that is not served by a daemon of the expected user.
func TestPortal_RefusesSocketOfAnotherUser(t *testing.T) {
	socket := testenv.ForeignSocket(t, "batch.sock", "forged output")
	view := &portalRunsView{}

	if view.isSocketAlive(socket) {
		t.Error("isSocketAlive() = true")
	}
	if got := view.readPortalSocketOutput(socket); got != "" {
		t.Errorf("readPortalSocketOutput() = %q, want nothing", got)
	}
	if portalAbortSupported() {
		if pid, err := resolvePortalPeerPID(socket); !errors.Is(err, socketpath.ErrUntrustedPeer) {
			t.Errorf("resolvePortalPeerPID() = %d, %v, want ErrUntrustedPeer", pid, err)
		}
	}
}
