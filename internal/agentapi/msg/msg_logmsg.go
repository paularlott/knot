package msg

import (
	"fmt"
	"net"
	"sort"
	"strconv"
	"time"
	"unicode/utf8"

	"github.com/paularlott/knot/internal/log"
	"github.com/shamaton/msgpack/v3"
)

type LogLevel byte

const (
	LogLevelDebug LogLevel = iota
	LogLevelInfo
	LogLevelError
)

type LogMessage struct {
	Level   LogLevel
	Service string
	Message string
	Date    time.Time

	// Fields carries optional structured key/values from structured ingest
	// formats (e.g. VictoriaLogs jsonline) through to log sinks and space
	// log forwarding. Nil for unstructured sources.
	Fields map[string]string `msgpack:"fields"`
}

// Log message size limits. The server reads a log message with
// MaxLogMessageSize and skips a larger one; the agent trims what it sends
// (TrimLogMessage) so an encoded message stays well under it: the text to
// MaxLogText, the service name to maxLogService, and the fields together to
// about maxLogFieldsBytes, at most about 2 MiB in all.
const (
	MaxLogMessageSize = 4 << 20 // 4 MiB
	MaxLogText        = 1 << 20 // 1 MiB

	maxLogService     = 256
	maxLogFieldsBytes = 1 << 20
	maxLogFieldValue  = 64 << 10
	maxLogFieldKey    = 256

	// logFieldOverhead is charged to the fields budget for each field, for
	// its msgpack headers, so many empty fields cannot slip past it.
	logFieldOverhead = 16

	// LogFieldsDroppedKey names the field TrimLogMessage adds with the
	// number of fields it dropped.
	LogFieldsDroppedKey = "knot_fields_dropped"
)

// TruncateLogText cuts s to at most max bytes, on a UTF-8 boundary, and
// marks how much was cut. A string within max is returned unchanged.
func TruncateLogText(s string, max int) string {
	if len(s) <= max {
		return s
	}
	n := max
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n] + "… [truncated " + strconv.Itoa(len(s)-n) + " bytes]"
}

// TrimLogMessage cuts a log message's text, service name and fields so its
// encoding stays well under MaxLogMessageSize. Fields are kept in key order
// until their budget runs out; the rest are dropped and counted in a
// LogFieldsDroppedKey field.
func TrimLogMessage(m *LogMessage) {
	m.Message = TruncateLogText(m.Message, MaxLogText)
	m.Service = TruncateLogText(m.Service, maxLogService)
	if len(m.Fields) == 0 {
		return
	}

	size := 0
	for k, v := range m.Fields {
		size += logFieldOverhead + len(k) + len(v)
	}
	if size <= maxLogFieldsBytes {
		fits := true
		for k, v := range m.Fields {
			if len(k) > maxLogFieldKey || len(v) > maxLogFieldValue {
				fits = false
				break
			}
		}
		if fits {
			return
		}
	}

	keys := make([]string, 0, len(m.Fields))
	for k := range m.Fields {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	trimmed := make(map[string]string, len(keys))
	budget := maxLogFieldsBytes - logFieldOverhead - len(LogFieldsDroppedKey) - 10
	dropped := 0
	for _, k := range keys {
		tk := TruncateLogText(k, maxLogFieldKey)
		tv := TruncateLogText(m.Fields[k], maxLogFieldValue)
		cost := logFieldOverhead + len(tk) + len(tv)
		if _, dup := trimmed[tk]; dup || cost > budget {
			dropped++
			continue
		}
		trimmed[tk] = tv
		budget -= cost
	}
	if dropped > 0 {
		trimmed[LogFieldsDroppedKey] = strconv.Itoa(dropped)
	}
	m.Fields = trimmed
}

// SendLogMessage writes a log message. One that encodes to more than
// MaxLogMessageSize, which the server would skip, is not written at all:
// the error matches ErrMessageTooLarge and the stream is untouched.
func SendLogMessage(conn net.Conn, message *LogMessage) error {
	logger := log.WithGroup("agent")

	encoded, err := msgpack.Marshal(message)
	if err != nil {
		return err
	}
	if len(encoded) > MaxLogMessageSize {
		return fmt.Errorf("%w: log message of %d bytes, the limit is %d", ErrMessageTooLarge, len(encoded), MaxLogMessageSize)
	}

	// Write the command
	err = WriteCommand(conn, CmdLogMessage)
	if err != nil {
		logger.WithError(err).Error("writing log command")
		return err
	}

	// Write the message
	err = writeEncoded(conn, encoded)
	if err != nil {
		logger.WithError(err).Error("writing log message")
		return err
	}

	return nil
}
