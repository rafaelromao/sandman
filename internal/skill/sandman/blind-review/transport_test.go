package blindreview_test

import (
	"os"
	"testing"
)

func TestRetiredOpenCodeTransportIsNotShipped(t *testing.T) {
	for _, name := range []string{
		"spawn-opencode-v1.sh", "opencode-parent-v1.jq",
		"spawn-opencode-v2.sh", "opencode-parent-v2.jq",
		"permission-v1.jq", "test_transport.py",
	} {
		if _, err := os.Stat(name); !os.IsNotExist(err) {
			t.Errorf("%s must not be shipped; stat error = %v", name, err)
		}
	}
}
