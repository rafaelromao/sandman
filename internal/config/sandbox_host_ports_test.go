package config

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestLoad_SandboxHostPorts(t *testing.T) {
	for _, tc := range []struct {
		name, yaml string
		want       []int
		err        string
	}{
		{name: "unset forwards nothing", yaml: ""},
		{name: "null forwards nothing", yaml: "sandbox_host_ports:\n"},
		{name: "empty list", yaml: "sandbox_host_ports: []\n"},
		{name: "ports keep their order", yaml: "sandbox_host_ports: [18080, 11435]\n", want: []int{18080, 11435}},
		{name: "block list", yaml: "sandbox_host_ports:\n  - 1\n  - 65535\n", want: []int{1, 65535}},
		{name: "worktree sandbox accepts ports", yaml: "sandbox: worktree\nsandbox_host_ports: [18080]\n", want: []int{18080}},
		{name: "podman sandbox accepts ports", yaml: "sandbox: podman\nsandbox_host_ports: [18080]\n", want: []int{18080}},
		{name: "hex spelling uses its value", yaml: "sandbox_host_ports: [0x4650]\n", want: []int{18000}},
		{name: "octal spelling uses its value", yaml: "sandbox_host_ports: [01234]\n", want: []int{668}},
		{name: "duplicate through another spelling", yaml: "sandbox_host_ports: [01234, 668]\n", err: "sandbox_host_ports: port 668 is listed twice"},
		{name: "spelling out of range", yaml: "sandbox_host_ports: [0x10000]\n", err: "sandbox_host_ports: port 65536 is outside 1-65535"},
		{name: "scalar", yaml: "sandbox_host_ports: 18080\n", err: "sandbox_host_ports must be a list of port numbers"},
		{name: "quoted port", yaml: "sandbox_host_ports: [\"18080\"]\n", err: "sandbox_host_ports must be a list of port numbers"},
		{name: "float", yaml: "sandbox_host_ports: [18080.5]\n", err: "sandbox_host_ports must be a list of port numbers"},
		{name: "word", yaml: "sandbox_host_ports: [abc]\n", err: "sandbox_host_ports must be a list of port numbers"},
		{name: "null element", yaml: "sandbox_host_ports: [~]\n", err: "sandbox_host_ports must be a list of port numbers"},
		{name: "nested list", yaml: "sandbox_host_ports: [[18080]]\n", err: "sandbox_host_ports must be a list of port numbers"},
		{name: "zero", yaml: "sandbox_host_ports: [0]\n", err: "sandbox_host_ports: port 0 is outside 1-65535"},
		{name: "too large", yaml: "sandbox_host_ports: [65536]\n", err: "sandbox_host_ports: port 65536 is outside 1-65535"},
		{name: "duplicate", yaml: "sandbox_host_ports: [18080, 18080]\n", err: "sandbox_host_ports: port 18080 is listed twice"},
		{name: "docker sandbox", yaml: "sandbox: docker\nsandbox_host_ports: [18080]\n", err: "sandbox_host_ports requires the podman sandbox"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg, err := loadConfigText(t, "agent: opencode\n"+tc.yaml)
			if tc.err != "" {
				requireErrorMentions(t, err, tc.err)
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(cfg.SandboxHostPorts, tc.want) {
				t.Fatalf("SandboxHostPorts = %v, want %v", cfg.SandboxHostPorts, tc.want)
			}
		})
	}
}

func TestConfigSet_SandboxHostPorts(t *testing.T) {
	cfg := &Config{}
	if got, err := cfg.GetValue("sandbox_host_ports"); err != nil || got != "" {
		t.Fatalf("unset = %q, %v", got, err)
	}
	if err := cfg.SetValue("sandbox_host_ports", " 18080, 11435 "); err != nil {
		t.Fatal(err)
	}
	if got, _ := cfg.GetValue("sandbox_host_ports"); got != "18080,11435" {
		t.Fatalf("after set = %q", got)
	}
	for _, bad := range []string{"abc", "18080,", "0", "65536", "18080,18080", "18080.5"} {
		if err := cfg.SetValue("sandbox_host_ports", bad); err == nil || !strings.Contains(err.Error(), "sandbox_host_ports") {
			t.Errorf("set %q: error = %v, want a refusal naming sandbox_host_ports", bad, err)
		}
	}
	if got, _ := cfg.GetValue("sandbox_host_ports"); got != "18080,11435" {
		t.Fatalf("a refused set changed the value to %q", got)
	}
	if err := cfg.SetValue("sandbox_host_ports", " "); err != nil {
		t.Fatal(err)
	}
	if cfg.SandboxHostPorts != nil {
		t.Fatalf("an empty value must clear the setting, got %v", cfg.SandboxHostPorts)
	}
	if !slices.Contains(SupportedKeys(), "sandbox_host_ports") {
		t.Fatal("sandbox_host_ports is not a supported key")
	}
}

func TestConfigSet_RefusesHostPortsWithDockerSandbox(t *testing.T) {
	cfg := &Config{SandboxHostPorts: []int{18080}}
	if err := cfg.SetValue("sandbox", "docker"); err == nil || !strings.Contains(err.Error(), "sandbox_host_ports") {
		t.Fatalf("set sandbox docker with ports: error = %v", err)
	}
	if cfg.Sandbox != "" {
		t.Fatalf("a refused set changed the sandbox to %q", cfg.Sandbox)
	}

	cfg = &Config{Sandbox: "docker"}
	if err := cfg.SetValue("sandbox_host_ports", "18080"); err == nil || !strings.Contains(err.Error(), "sandbox_host_ports") {
		t.Fatalf("set ports with docker sandbox: error = %v", err)
	}
	if cfg.SandboxHostPorts != nil {
		t.Fatalf("a refused set stored ports %v", cfg.SandboxHostPorts)
	}
	if err := cfg.SetValue("sandbox_host_ports", ""); err != nil {
		t.Fatalf("clearing ports with docker sandbox: %v", err)
	}
}

func TestConfigSave_SandboxHostPortsRoundTrip(t *testing.T) {
	for _, ports := range [][]int{nil, {18080, 11435}} {
		cfg, err := loadConfigText(t, "agent: opencode\n")
		if err != nil {
			t.Fatal(err)
		}
		cfg.SandboxHostPorts = ports
		path := filepath.Join(t.TempDir(), "config.yaml")
		if err := Save(path, cfg); err != nil {
			t.Fatal(err)
		}
		reloaded, err := Load(path)
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(reloaded.SandboxHostPorts, ports) {
			t.Errorf("reloaded %v, want %v", reloaded.SandboxHostPorts, ports)
		}
		if raw, _ := os.ReadFile(path); ports == nil && strings.Contains(string(raw), "sandbox_host_ports") {
			t.Errorf("an unset value was written:\n%s", raw)
		}
	}
}
