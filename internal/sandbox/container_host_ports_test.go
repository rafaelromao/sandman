package sandbox

import (
	"os/exec"
	"slices"
	"strings"
	"testing"
)

func captureStartArgs(t *testing.T, runtimeName string, opts StartOptions) []string {
	t.Helper()
	rt := NewContainerRuntime(runtimeName)
	var captured []string
	rt.execFn = func(name string, arg ...string) *exec.Cmd {
		captured = append([]string{name}, arg...)
		return exec.Command("echo", "abc123")
	}
	if _, err := rt.Start(t.Context(), "alpine", ".", opts); err != nil {
		t.Fatalf("start %s: %v", runtimeName, err)
	}
	return captured
}

func TestContainerRuntime_Start_ForwardsHostPortsThroughPasta(t *testing.T) {
	args := captureStartArgs(t, "podman", StartOptions{HostPorts: []int{18080, 11435}})

	var network []string
	for _, arg := range args {
		if strings.HasPrefix(arg, "--network") {
			network = append(network, arg)
		}
	}
	if want := []string{"--network=pasta:-T,18080,-T,11435"}; !slices.Equal(network, want) {
		t.Fatalf("network options = %v, want %v (args %v)", network, want, args)
	}
	if slices.Index(args, network[0]) > slices.Index(args, "alpine") {
		t.Fatalf("network option must precede the image: %v", args)
	}
	without := slices.DeleteFunc(slices.Clone(args), func(arg string) bool { return arg == network[0] })
	if baseline := captureStartArgs(t, "podman", StartOptions{}); !sameStartArgs(without, baseline) {
		t.Fatalf("host ports changed other arguments:\n got %v\nwant %v", without, baseline)
	}
}

func TestContainerRuntime_Start_LeavesNetworkUnchangedWithoutHostPorts(t *testing.T) {
	for _, runtimeName := range []string{"podman", "docker"} {
		t.Run(runtimeName, func(t *testing.T) {
			for _, arg := range captureStartArgs(t, runtimeName, StartOptions{}) {
				if strings.HasPrefix(arg, "--network") {
					t.Fatalf("unexpected network option %q", arg)
				}
			}
		})
	}
}

func TestContainerRuntime_Start_RefusesHostPortsOnDocker(t *testing.T) {
	rt := NewContainerRuntime("docker")
	called := false
	rt.execFn = func(name string, arg ...string) *exec.Cmd {
		called = true
		return exec.Command("echo", "abc123")
	}

	_, err := rt.Start(t.Context(), "alpine", ".", StartOptions{HostPorts: []int{18080}})
	if err == nil || !strings.Contains(err.Error(), "sandbox_host_ports") {
		t.Fatalf("error = %v, want a refusal naming sandbox_host_ports", err)
	}
	if called {
		t.Fatal("docker must not be invoked when host ports cannot be forwarded")
	}
}

// sameStartArgs compares start arguments, ignoring the random container name.
func sameStartArgs(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if i > 0 && a[i-1] == "--name" {
			continue
		}
		if a[i] != b[i] {
			return false
		}
	}
	return true
}
