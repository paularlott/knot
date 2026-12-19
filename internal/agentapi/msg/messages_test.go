package msg

import (
	"bytes"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"runtime"
	"testing"
	"time"
)

// lengthOnly writes a 4-byte length and then nothing more.
func lengthOnly(t *testing.T, size uint32) net.Conn {
	t.Helper()
	client, server := net.Pipe()
	go func() {
		var b [4]byte
		binary.BigEndian.PutUint32(b[:], size)
		client.Write(b[:])
		// Hold the connection open without sending the payload.
		time.Sleep(200 * time.Millisecond)
		client.Close()
	}()
	return server
}

func TestReadRefusesOversizedLength(t *testing.T) {
	conn := lengthOnly(t, 0xFFFFFFFF)
	var v map[string]interface{}
	err := ReadMessageWithTimeout(conn, &v, time.Second)
	if !errors.Is(err, ErrMessageTooLarge) {
		t.Fatalf("expected ErrMessageTooLarge for a 4 GB length, got %v", err)
	}
}

func TestPreAuthLimit(t *testing.T) {
	conn := lengthOnly(t, MaxPreAuthMessageSize+1)
	var v Register
	err := ReadMessageLimit(conn, &v, time.Second, MaxPreAuthMessageSize)
	if !errors.Is(err, ErrMessageTooLarge) {
		t.Fatalf("expected ErrMessageTooLarge over the pre-auth limit, got %v", err)
	}

	// A real Register is far below the limit.
	client, server := net.Pipe()
	go func() {
		WriteMessage(client, &Register{SpaceId: "0f5c2a64-2b9b-4b0e-9a7e-6f3f3b8d1c11", Version: "0.49.0", Nonce: "n", Proof: "p"})
	}()
	var reg Register
	if err := ReadMessageLimit(server, &reg, time.Second, MaxPreAuthMessageSize); err != nil {
		t.Fatalf("register under the pre-auth limit: %v", err)
	}
	if reg.Version != "0.49.0" {
		t.Fatalf("register decoded wrongly: %+v", reg)
	}
}

// A length within the limit must not make the reader allocate it before
// the bytes arrive.
func TestReadAllocatesAsBytesArrive(t *testing.T) {
	conn := lengthOnly(t, MaxMessageSize) // 1 GiB announced, nothing sent
	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	var v map[string]interface{}
	err := ReadMessageWithTimeout(conn, &v, time.Second)
	runtime.ReadMemStats(&after)
	if err == nil {
		t.Fatal("expected an error for a truncated payload")
	}
	if grown := after.TotalAlloc - before.TotalAlloc; grown > 16<<20 {
		t.Fatalf("reader allocated %d bytes for a payload that never arrived", grown)
	}
}

// Large legitimate payloads (file content) still round-trip, including
// when the stream delivers the length and body in small pieces.
func TestLargeMessageRoundTrip(t *testing.T) {
	content := bytes.Repeat([]byte("0123456789abcdef"), (24<<20)/16) // 24 MB
	client, server := net.Pipe()
	go func() {
		WriteMessage(&trickleConn{Conn: client}, &CopyFileResponse{Success: true, Content: content})
	}()
	var resp CopyFileResponse
	if err := ReadMessageWithTimeout(server, &resp, 30*time.Second); err != nil {
		t.Fatalf("reading a 24 MB message: %v", err)
	}
	if !bytes.Equal(resp.Content, content) {
		t.Fatal("content mismatch")
	}
}

func TestTruncatedPayload(t *testing.T) {
	client, server := net.Pipe()
	go func() {
		var b [4]byte
		binary.BigEndian.PutUint32(b[:], 100)
		client.Write(b[:])
		client.Write([]byte("short"))
		client.Close()
	}()
	var v map[string]interface{}
	if err := ReadMessageWithTimeout(server, &v, time.Second); !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("expected ErrUnexpectedEOF, got %v", err)
	}
}

// trickleConn writes the first few bytes of the stream in pieces of at most
// 3 bytes, as a TLS record boundary or yamux frame might split the length
// field, then the rest of each write in one go.
type trickleConn struct {
	net.Conn
	pieces int // small pieces written so far
}

// tricklePieces is how many small pieces start the stream: 4 of up to 3
// bytes, enough to split the 4-byte length field and the payload's start.
const tricklePieces = 4

func (c *trickleConn) Write(p []byte) (int, error) {
	n := 0
	for n < len(p) && c.pieces < tricklePieces {
		end := min(n+3, len(p))
		m, err := c.Conn.Write(p[n:end])
		n += m
		if err != nil {
			return n, err
		}
		c.pieces++
	}
	if n == len(p) {
		return n, nil
	}
	m, err := c.Conn.Write(p[n:])
	return n + m, err
}
