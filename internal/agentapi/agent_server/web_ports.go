package agent_server

import "strconv"

// dropInvalidPorts removes the web ports that aren't port numbers: the agent
// chooses them, and they become part of the host names of the space's links.
func dropInvalidPorts(ports map[string]string) {
	for port := range ports {
		if n, err := strconv.ParseUint(port, 10, 16); err != nil || n == 0 {
			delete(ports, port)
		}
	}
}
