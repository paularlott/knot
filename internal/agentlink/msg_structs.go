package agentlink

import (
	"github.com/paularlott/knot/internal/methods"
	"github.com/paularlott/knot/internal/syncproject"
)

type ConnectResponse struct {
	Success bool   `msgpack:"s"`
	Server  string `msgpack:"sv"`
	Token   string `msgpack:"t"`
	SpaceID string `msgpack:"sid"`
}

type SpaceNoteRequest struct {
	Note string `json:"note" msgpack:"note"`
}

type SpaceFieldRequest struct {
	Name  string `json:"name" msgpack:"name"`
	Value string `json:"value" msgpack:"value"`
}

type SpaceGetFieldRequest struct {
	Name string `json:"name" msgpack:"name"`
}

type SpaceGetFieldResponse struct {
	Value string `json:"value" msgpack:"value"`
	// Error is why the field could not be read, the server's refusal
	// included.
	Error string `json:"error,omitempty" msgpack:"error,omitempty"`
}

type UserSecretRequest struct {
	Path string `json:"path" msgpack:"path"`
}

type UserSecretResponse struct {
	Value string `json:"value" msgpack:"value"`
	Error string `json:"error" msgpack:"error"`
}

type RunCommandRequest struct {
	Command string `json:"command" msgpack:"command"`
	Timeout int    `json:"timeout" msgpack:"timeout"`
	Workdir string `json:"workdir" msgpack:"workdir"`
}

type RunCommandResponse struct {
	Success bool   `json:"success" msgpack:"success"`
	Error   string `json:"error" msgpack:"error"`
}

type ForwardPortRequest struct {
	LocalPort  uint16 `json:"local_port" msgpack:"local_port"`
	Space      string `json:"space" msgpack:"space"`
	RemotePort uint16 `json:"remote_port" msgpack:"remote_port"`
	Persistent bool   `json:"persistent" msgpack:"persistent"`
	Force      bool   `json:"force" msgpack:"force"`
}

type PortForwardInfo struct {
	LocalPort   uint16 `json:"local_port" msgpack:"local_port"`
	Space       string `json:"space" msgpack:"space"`
	RemotePort  uint16 `json:"remote_port" msgpack:"remote_port"`
	Persistent  bool   `json:"persistent" msgpack:"persistent"`
	Mode        string `json:"mode" msgpack:"mode"`
	LatencyMs   int    `json:"latency_ms" msgpack:"latency_ms"`
	JitterMs    int    `json:"jitter_ms" msgpack:"jitter_ms"`
	BandwidthKB int    `json:"bandwidth_kb" msgpack:"bandwidth_kb"`
	TimeoutMs   int    `json:"timeout_ms" msgpack:"timeout_ms"`
	Down        bool   `json:"down" msgpack:"down"`
}

type ListPortForwardsResponse struct {
	Forwards []PortForwardInfo `json:"forwards" msgpack:"forwards"`
}

type StopPortForwardRequest struct {
	LocalPort uint16 `json:"local_port" msgpack:"local_port"`
}

type ThrottlePortRequest struct {
	LocalPort   uint16 `json:"local_port" msgpack:"local_port"`
	LatencyMs   int    `json:"latency_ms" msgpack:"latency_ms"`
	JitterMs    int    `json:"jitter_ms" msgpack:"jitter_ms"`
	BandwidthKB int    `json:"bandwidth_kb" msgpack:"bandwidth_kb"`
	TimeoutMs   int    `json:"timeout_ms" msgpack:"timeout_ms"`
	Down        bool   `json:"down" msgpack:"down"`
	Reset       bool   `json:"reset" msgpack:"reset"`
}

type RegisterMethodsRequest struct {
	Registration methods.Registration `json:"registration" msgpack:"registration"`
}

type RegisterMethodsResponse struct {
	Success bool   `json:"success" msgpack:"success"`
	Error   string `json:"error,omitempty" msgpack:"error,omitempty"`
}

// RegisterMethodsFileRequest ships a raw file from the CLI to the agent daemon
// for processing. Content is the file body. Args is optional and only used by
// the script variant (passed in as sys.argv).
type RegisterMethodsFileRequest struct {
	Content string   `json:"content" msgpack:"content"`
	Args    []string `json:"args,omitempty" msgpack:"args,omitempty"`
}

// LogRequest carries a single log line from a CLI sub-process (e.g.
// `knot run-script`) to the agent daemon, which forwards it upstream via the
// agent client's log channel. Level is a msg.LogLevel byte value.
type LogRequest struct {
	Service string `json:"service" msgpack:"service"`
	Level   byte   `json:"level" msgpack:"level"`
	Message string `json:"message" msgpack:"message"`
}

type StartTunnelRequest struct {
	Protocol      string `json:"protocol" msgpack:"protocol"`
	Port          uint16 `json:"port" msgpack:"port"`
	Name          string `json:"name" msgpack:"name"`
	TlsName       string `json:"tls_name,omitempty" msgpack:"tls_name,omitempty"`
	TlsSkipVerify bool   `json:"tls_skip_verify,omitempty" msgpack:"tls_skip_verify,omitempty"`

	// Server/Token target a knot server other than the one that owns the
	// space; both must be given together, and both empty means the agent's
	// own server. ServerTlsSkipVerify carries the requester's
	// --tls-skip-verify for the connection to that server (always encoded so
	// an explicit --tls-skip-verify=false survives the omitempty rules).
	Server              string `json:"server,omitempty" msgpack:"server,omitempty"`
	Token               string `json:"token,omitempty" msgpack:"token,omitempty"`
	ServerTlsSkipVerify bool   `json:"server_tls_skip_verify" msgpack:"server_tls_skip_verify"`
}

type StartTunnelResponse struct {
	Success bool   `json:"success" msgpack:"success"`
	Error   string `json:"error,omitempty" msgpack:"error,omitempty"`
	URL     string `json:"url,omitempty" msgpack:"url,omitempty"`
}

type TunnelInfo struct {
	Port     uint16 `json:"port" msgpack:"port"`
	Protocol string `json:"protocol" msgpack:"protocol"`
	Name     string `json:"name" msgpack:"name"`
	URL      string `json:"url" msgpack:"url"`
}

type ListTunnelsResponse struct {
	Tunnels []TunnelInfo `json:"tunnels" msgpack:"tunnels"`
}

type StopTunnelRequest struct {
	Name string `json:"name" msgpack:"name"`
}

// JobsRunRequest triggers a job by name via the agent daemon.
type JobsRunRequest struct {
	Name string `json:"name" msgpack:"name"`
}

// JobsResponse carries the outcome of a run request.
type JobsResponse struct {
	Success bool   `json:"success" msgpack:"success"`
	Error   string `json:"error,omitempty" msgpack:"error,omitempty"`
}

// SyncProjectStartRequest has the agent run a sync project, replacing one
// of the same name: the project file's content, and the name it has when
// it gives none.
type SyncProjectStartRequest struct {
	Content string `json:"content" msgpack:"content"`
	Name    string `json:"name" msgpack:"name"`
}

// SyncProjectStopRequest stops a sync project the agent runs.
type SyncProjectStopRequest struct {
	Name string `json:"name" msgpack:"name"`
}

// SyncProjectResponse is the outcome of a sync project request, and the
// projects running.
type SyncProjectResponse struct {
	Success  bool                        `json:"success" msgpack:"success"`
	Error    string                      `json:"error,omitempty" msgpack:"error,omitempty"`
	Name     string                      `json:"name,omitempty" msgpack:"name,omitempty"` // the project started
	Projects []syncproject.ProjectStatus `json:"projects,omitempty" msgpack:"projects,omitempty"`
}
