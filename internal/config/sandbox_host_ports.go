package config

import (
	"fmt"
	"strconv"
	"strings"

	"gopkg.in/yaml.v3"
)

// errSandboxHostPortsShape is reported for any value that is not a list of
// integer port numbers, so every malformed value names the setting.
var errSandboxHostPortsShape = fmt.Errorf("sandbox_host_ports must be a list of port numbers")

// ValidateSandboxHostPorts accepts TCP ports from 1 to 65535, each listed once.
func ValidateSandboxHostPorts(ports []int) error {
	seen := make(map[int]bool, len(ports))
	for _, port := range ports {
		if port < 1 || port > 65535 {
			return fmt.Errorf("sandbox_host_ports: port %d is outside 1-65535", port)
		}
		if seen[port] {
			return fmt.Errorf("sandbox_host_ports: port %d is listed twice", port)
		}
		seen[port] = true
	}
	return nil
}

// validateSandboxHostPortsSandbox refuses ports with a sandbox that cannot
// forward them. Only docker is refused: podman forwards them and the worktree
// sandbox runs agents on the host, where the ports are already reachable.
func validateSandboxHostPortsSandbox(sandbox string, ports []int) error {
	if len(ports) > 0 && strings.TrimSpace(sandbox) == "docker" {
		return fmt.Errorf("sandbox_host_ports requires the podman sandbox; the docker sandbox cannot forward host loopback ports")
	}
	return nil
}

// parseSandboxHostPortsNode decodes the YAML value of sandbox_host_ports.
// An absent or null value forwards nothing.
func parseSandboxHostPortsNode(node yaml.Node) ([]int, error) {
	if node.Kind == 0 || node.Tag == "!!null" {
		return nil, nil
	}
	if node.Kind != yaml.SequenceNode {
		return nil, errSandboxHostPortsShape
	}
	ports := make([]int, 0, len(node.Content))
	for _, item := range node.Content {
		if item.Kind != yaml.ScalarNode || item.Tag != "!!int" {
			return nil, errSandboxHostPortsShape
		}
		// Validate the value YAML decodes, not its spelling: 01234 is the
		// octal 668 and 0x4650 is 18000.
		var port int
		if err := item.Decode(&port); err != nil {
			return nil, errSandboxHostPortsShape
		}
		ports = append(ports, port)
	}
	if len(ports) == 0 {
		return nil, nil
	}
	return ports, ValidateSandboxHostPorts(ports)
}

// parseSandboxHostPortsValue parses the comma-separated form used by
// `sandman config set`. An empty value clears the setting.
func parseSandboxHostPortsValue(value string) ([]int, error) {
	if strings.TrimSpace(value) == "" {
		return nil, nil
	}
	fields := strings.Split(value, ",")
	ports := make([]int, 0, len(fields))
	for _, field := range fields {
		port, err := strconv.Atoi(strings.TrimSpace(field))
		if err != nil {
			return nil, fmt.Errorf("%w (comma-separated, for example 18080,11435)", errSandboxHostPortsShape)
		}
		ports = append(ports, port)
	}
	return ports, ValidateSandboxHostPorts(ports)
}

// formatSandboxHostPorts renders ports in the comma-separated form.
func formatSandboxHostPorts(ports []int) string {
	parts := make([]string, len(ports))
	for i, port := range ports {
		parts[i] = strconv.Itoa(port)
	}
	return strings.Join(parts, ",")
}
