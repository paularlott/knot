package msg

// EgressConnect asks the server to open an outbound TCP connection on behalf
// of a restricted space's egress proxy. The server decides against the
// space's template policy; on success the stream then carries the
// connection's bytes in both directions.
type EgressConnect struct {
	Host string `msgpack:"host"`
	Port uint16 `msgpack:"port"`
}

// EgressConnectResponse is the server's decision.
type EgressConnectResponse struct {
	Allowed bool   `msgpack:"allowed"`
	Error   string `msgpack:"error"`
}
