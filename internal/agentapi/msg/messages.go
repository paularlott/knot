package msg

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"time"

	"github.com/shamaton/msgpack/v3"
)

type CmdType byte

const (
	CmdNone CmdType = iota
	CmdPing
	CmdUpdateState
	CmdUpdateAuthorizedKeys
	CmdTerminal
	CmdCodeServer
	CmdProxyTCPPort
	CmdProxyVNC
	CmdProxyHTTP
	CmdVSCodeTunnelTerminal
	CmdLogMessage
	CmdUpdateShell
	CmdUpdateSpaceNote
	CmdUpdateSpaceVar
	CmdGetSpaceVar
	CmdTunnelPort
	CmdTunnelPortConnection
	CmdSpaceStop
	CmdSpaceRestart
	CmdRunCommand
	CmdCopyFile
	CmdPortForward
	CmdPortList
	CmdPortStop
	CmdExecuteScript
	CmdExecuteScriptStream
	CmdAddPortForward
	CmdRemovePortForward
	CmdRegisterMethods
	CmdCallMethod
	CmdCallMethodBatch
	CmdUnregisterMethods
	CmdUpdateHealthConfig
	CmdEvent
	CmdTunnelStart
	CmdTunnelStop
	CmdTunnelList
	CmdGrep
	CmdFind
	CmdSed
	CmdEditFile
	CmdDeleteFile
	CmdPeerIntroduce
	CmdPeerRequestIntro
	CmdThrottlePort
	CmdPortForwardNotify
	CmdMirrorLog
	CmdSSHPortAuthResult
	CmdScriptLibsChanged
	CmdJobsList
	CmdJobsRun
	CmdUpdateJobs
	CmdResolveUserSecret
	CmdUpdateRestrictions
	CmdSyncFlush     // the server asks the agent's sync projects to send their local changes, as the space is about to stop
	CmdEgressConnect // a restricted space's agent asks the server to open an outbound connection for its egress proxy
)

func WriteCommand(conn net.Conn, cmdType CmdType) error {
	_, err := conn.Write([]byte{byte(cmdType)})
	return err
}

func ReadCommand(conn net.Conn) (byte, error) {
	cmdTypeBuf := make([]byte, 1)
	_, err := conn.Read(cmdTypeBuf)
	return cmdTypeBuf[0], err
}

// Message size limits. A message is a 4-byte big-endian length followed by
// that many bytes of MessagePack.
//
// The largest legitimate messages carry file content: a whole-file copy
// into or out of a space (CmdCopyFile without a byte range, as older
// clients and server-side scripts still send) holds the entire file, and
// the API puts no limit on its size. Ranged reads are 4 MB (apiclient) to
// 8 MB (the agent's cap), script runs carry a script and its libraries,
// and find/grep results can run to tens of megabytes on a large tree.
// Everything else is well under a megabyte.
const (
	// MaxMessageSize caps any message. Larger file transfers must use
	// ranged reads; a whole-file copy beyond it fails with
	// ErrMessageTooLarge rather than having the reader allocate it.
	MaxMessageSize = 1 << 30 // 1 GiB

	// MaxPreAuthMessageSize caps the messages a server reads from an agent
	// connection before the agent has proved its registration key (the
	// Register message and its proof). They hold a space id, a version
	// and two nonces.
	MaxPreAuthMessageSize = 64 << 10

	// MaxSmallMessageSize caps the messages an agent sends a server that
	// hold only a few names, ports or flags: an egress connect (a host
	// name of at most 253 bytes and a port), an SSH auth result, a port
	// forward, a peer introduction request, a user secret reference. The
	// agent is untrusted, so these are read with this rather than
	// MaxMessageSize; 64 KiB leaves ample headroom.
	MaxSmallMessageSize = 64 << 10

	// initialReadBuffer is the most a reader allocates up front; beyond
	// it the buffer grows only as bytes arrive, so a length field alone
	// cannot make the reader allocate.
	initialReadBuffer = 1 << 20
)

// ErrMessageTooLarge is returned for a message over the reader's or the
// writer's limit.
var ErrMessageTooLarge = errors.New("agent protocol message too large")

// ErrMessageSkipped is returned by ReadMessageOrSkip for a message over its
// limit whose payload it read and threw away: the stream is still in step
// and the next message can be read. It also matches ErrMessageTooLarge.
var ErrMessageSkipped = errors.New("agent protocol message skipped")

func WriteMessage(conn net.Conn, payload interface{}) error {
	// Serialize the payload using MessagePack
	encodedPayload, err := msgpack.Marshal(payload)
	if err != nil {
		return err
	}
	if len(encodedPayload) > MaxMessageSize {
		return fmt.Errorf("%w: %d bytes, the limit is %d", ErrMessageTooLarge, len(encodedPayload), MaxMessageSize)
	}
	return writeEncoded(conn, encodedPayload)
}

// writeEncoded writes an already encoded payload with its length prefix.
func writeEncoded(conn net.Conn, encodedPayload []byte) error {
	// Write the size of the payload using binary.BigEndian
	payloadSize := uint32(len(encodedPayload))
	sizeBytes := make([]byte, 4)
	binary.BigEndian.PutUint32(sizeBytes, payloadSize)
	if _, err := conn.Write(sizeBytes); err != nil {
		return err
	}

	// Write the encoded payload
	if _, err := conn.Write(encodedPayload); err != nil {
		return err
	}

	return nil
}

func ReadMessage(conn net.Conn, v interface{}) error {
	return ReadMessageWithTimeout(conn, v, 5*time.Second)
}

func ReadMessageWithTimeout(conn net.Conn, v interface{}, timeout time.Duration) error {
	return ReadMessageLimit(conn, v, timeout, MaxMessageSize)
}

// ReadMessageLimit reads a message of at most maxSize bytes. Use it with
// MaxPreAuthMessageSize for anything read from a peer that has not
// authenticated yet.
func ReadMessageLimit(conn net.Conn, v interface{}, timeout time.Duration, maxSize uint32) error {
	payloadBuf, err := readPayloadLimit(conn, timeout, maxSize)
	if err != nil {
		return err
	}

	// Deserialize the payload into v
	if err := msgpack.Unmarshal(payloadBuf, v); err != nil {
		return err
	}

	return nil
}

// ReadMessageOrSkip reads a message of at most maxSize bytes like
// ReadMessageLimit, but a larger one is not fatal to the stream: its
// payload is read and discarded, within the same timeout, and the error
// matches ErrMessageSkipped (and ErrMessageTooLarge). Use it where the
// peer's next message should still be read, as for log messages; a peer
// that cannot deliver the announced bytes in time gets the read error and
// the stream is out of step.
func ReadMessageOrSkip(conn net.Conn, v interface{}, timeout time.Duration, maxSize uint32) error {
	payloadBuf, err := readPayloadSkip(conn, timeout, maxSize, true)
	if err != nil {
		return err
	}
	return msgpack.Unmarshal(payloadBuf, v)
}

func readPayload(conn net.Conn, timeout time.Duration) ([]byte, error) {
	return readPayloadLimit(conn, timeout, MaxMessageSize)
}

func readPayloadLimit(conn net.Conn, timeout time.Duration, maxSize uint32) ([]byte, error) {
	return readPayloadSkip(conn, timeout, maxSize, false)
}

// readPayloadSkip reads one length-prefixed payload of at most maxSize
// bytes. The buffer starts at no more than initialReadBuffer and grows as
// bytes actually arrive, so a peer has to send the bytes it announces
// before the reader holds memory for them. With skip, a payload over
// maxSize is read into io.Discard and ErrMessageSkipped returned.
func readPayloadSkip(conn net.Conn, timeout time.Duration, maxSize uint32, skip bool) ([]byte, error) {
	// Set a read deadline
	conn.SetReadDeadline(time.Now().Add(timeout))
	defer conn.SetReadDeadline(time.Time{})

	// Read the size of the payload; a stream may deliver it in pieces.
	var sizeBytes [4]byte
	if _, err := io.ReadFull(conn, sizeBytes[:]); err != nil {
		return nil, err
	}
	payloadSize := binary.BigEndian.Uint32(sizeBytes[:])
	if payloadSize > maxSize {
		if !skip {
			return nil, fmt.Errorf("%w: %d bytes announced, the limit is %d", ErrMessageTooLarge, payloadSize, maxSize)
		}
		n, err := io.CopyN(io.Discard, conn, int64(payloadSize))
		if err != nil {
			if errors.Is(err, io.EOF) && n < int64(payloadSize) {
				return nil, io.ErrUnexpectedEOF
			}
			return nil, err
		}
		return nil, fmt.Errorf("%w (%w): %d bytes, the limit is %d", ErrMessageSkipped, ErrMessageTooLarge, payloadSize, maxSize)
	}

	initial := payloadSize
	if initial > initialReadBuffer {
		initial = initialReadBuffer
	}
	buf := bytes.NewBuffer(make([]byte, 0, initial))
	n, err := io.CopyN(buf, conn, int64(payloadSize))
	if err != nil {
		if errors.Is(err, io.EOF) && n < int64(payloadSize) {
			return nil, io.ErrUnexpectedEOF
		}
		return nil, err
	}
	return buf.Bytes(), nil
}

// RegistrationReplyTimeout is how long an agent waits for the server to
// answer its registration: the server looks the space up in its database
// before it answers, which a busy database may slow.
const RegistrationReplyTimeout = 30 * time.Second

// ReadRegistrationReply reads the next message after a Register and returns
// whichever arrives: a RegisterChallenge from a key-checking server, or the
// final RegisterResponse — including one sent directly by a pre-handshake
// server during a rolling upgrade. The two are told apart by their shape
// (a challenge carries ServerNonce and no Success).
func ReadRegistrationReply(conn net.Conn) (*RegisterChallenge, *RegisterResponse, error) {
	payload, err := readPayload(conn, RegistrationReplyTimeout)
	if err != nil {
		return nil, nil, err
	}

	var shape map[string]interface{}
	if err := msgpack.Unmarshal(payload, &shape); err != nil {
		return nil, nil, err
	}
	if _, isChallenge := shape["ServerNonce"]; isChallenge {
		if _, hasSuccess := shape["Success"]; !hasSuccess {
			challenge := &RegisterChallenge{}
			if err := msgpack.Unmarshal(payload, challenge); err != nil {
				return nil, nil, err
			}
			return challenge, nil, nil
		}
	}

	response := &RegisterResponse{}
	if err := msgpack.Unmarshal(payload, response); err != nil {
		return nil, nil, err
	}
	return nil, response, nil
}
