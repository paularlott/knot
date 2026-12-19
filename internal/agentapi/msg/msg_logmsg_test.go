package msg

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"net"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/shamaton/msgpack/v3"
)

// An oversized message is read and thrown away, and the message after it
// is still read: the stream stays in step.
func TestReadMessageOrSkip(t *testing.T) {
	client, server := net.Pipe()
	defer client.Close()
	defer server.Close()

	const limit = 1024
	go func() {
		var b [4]byte
		binary.BigEndian.PutUint32(b[:], limit*5)
		client.Write(b[:])
		client.Write(bytes.Repeat([]byte{0xc1}, limit*5))
		WriteMessage(client, &LogMessage{Message: "next"})
	}()

	var v LogMessage
	err := ReadMessageOrSkip(server, &v, 5*time.Second, limit)
	if !errors.Is(err, ErrMessageSkipped) || !errors.Is(err, ErrMessageTooLarge) {
		t.Fatalf("expected a skipped too-large message, got %v", err)
	}
	if err := ReadMessageOrSkip(server, &v, 5*time.Second, limit); err != nil {
		t.Fatalf("reading the next message: %v", err)
	}
	if v.Message != "next" {
		t.Fatalf("got %q, want next", v.Message)
	}
}

// A peer that announces more than it sends gets a read error, not a skip.
func TestReadMessageOrSkipShortPayload(t *testing.T) {
	conn := lengthOnly(t, 1<<20)
	var v LogMessage
	err := ReadMessageOrSkip(conn, &v, time.Second, 1024)
	if err == nil || errors.Is(err, ErrMessageSkipped) {
		t.Fatalf("expected a read error, got %v", err)
	}
}

func TestTruncateLogText(t *testing.T) {
	if got := TruncateLogText("short", 10); got != "short" {
		t.Fatalf("got %q", got)
	}
	got := TruncateLogText(strings.Repeat("é", 10), 5) // 2 bytes a rune
	if !strings.HasPrefix(got, "éé… [truncated 16 bytes]") || !utf8.ValidString(got) {
		t.Fatalf("got %q", got)
	}
}

// A message trimmed by TrimLogMessage always encodes well under the
// server's limit, however large its text and fields.
func TestTrimLogMessage(t *testing.T) {
	fields := map[string]string{}
	for i := range 5000 {
		fields[fmt.Sprintf("k%05d", i)] = strings.Repeat("v", 1024)
	}
	fields["big"] = strings.Repeat("x", 3<<20)
	m := &LogMessage{
		Service: strings.Repeat("s", 10000),
		Message: strings.Repeat("m", 5<<20),
		Fields:  fields,
	}
	TrimLogMessage(m)

	if len(m.Message) > MaxLogText+64 || !strings.Contains(m.Message, "[truncated ") {
		t.Fatalf("message not truncated: %d bytes", len(m.Message))
	}
	if len(m.Service) > maxLogService+64 {
		t.Fatalf("service not truncated: %d bytes", len(m.Service))
	}
	if m.Fields[LogFieldsDroppedKey] == "" {
		t.Fatal("expected dropped fields to be counted")
	}
	if v := m.Fields["big"]; len(v) > maxLogFieldValue+64 {
		t.Fatalf("field value not truncated: %d bytes", len(v))
	}
	enc, err := msgpack.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	if len(enc) > MaxLogMessageSize/2+64<<10 {
		t.Fatalf("trimmed message encodes to %d bytes", len(enc))
	}

	// A small message is left alone.
	small := &LogMessage{Service: "svc", Message: "hello", Fields: map[string]string{"a": "b"}}
	TrimLogMessage(small)
	if small.Message != "hello" || small.Service != "svc" || len(small.Fields) != 1 {
		t.Fatalf("small message changed: %+v", small)
	}
}

// SendLogMessage writes nothing for a message the server would skip.
func TestSendLogMessageRefusesOversized(t *testing.T) {
	client, server := net.Pipe()
	defer client.Close()
	defer server.Close()

	err := SendLogMessage(client, &LogMessage{Message: strings.Repeat("x", MaxLogMessageSize)})
	if !errors.Is(err, ErrMessageTooLarge) {
		t.Fatalf("expected ErrMessageTooLarge, got %v", err)
	}

	// Nothing was written: the next message is the first on the stream.
	go SendLogMessage(client, &LogMessage{Message: "ok"})
	server.SetReadDeadline(time.Now().Add(5 * time.Second))
	cmd, err := ReadCommand(server)
	if err != nil || cmd != byte(CmdLogMessage) {
		t.Fatalf("command %d, %v", cmd, err)
	}
	var v LogMessage
	if err := ReadMessage(server, &v); err != nil || v.Message != "ok" {
		t.Fatalf("got %q, %v", v.Message, err)
	}
}
