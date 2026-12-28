package nfs

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"runtime/debug"
	"sync"
	"time"

	xdr2 "github.com/rasky/go-xdr/xdr2"
	"github.com/willscott/go-nfs-client/nfs/rpc"
	"github.com/willscott/go-nfs-client/nfs/xdr"
)

var (
	// ErrInputInvalid is returned when input cannot be parsed
	ErrInputInvalid = errors.New("invalid input")
	// ErrAlreadySent is returned when writing a header/status multiple times
	ErrAlreadySent = errors.New("response already started")
)

// ResponseCode is a combination of accept_stat and reject_stat.
type ResponseCode uint32

// ResponseCode Codes
const (
	ResponseCodeSuccess ResponseCode = iota
	ResponseCodeProgUnavailable
	ResponseCodeProgMismatch
	ResponseCodeProcUnavailable
	ResponseCodeGarbageArgs
	ResponseCodeSystemErr
	ResponseCodeRPCMismatch
	ResponseCodeAuthError
)

type conn struct {
	*Server
	net.Conn
	// cancel ends the connection: it cancels the context its requests are
	// handled with, which closes the network connection.
	cancel context.CancelFunc

	// idleMu guards idle, which is true while the connection waits for its
	// next request, so Shutdown can interrupt the read without cutting off
	// a request.
	idleMu sync.Mutex
	idle   bool

	// knot: replies are written by the handler that made them, one at a
	// time under writeMu, rather than handed to a goroutine that wrote
	// them: that hand-off was a goroutine wake-up per reply.
	writeMu sync.Mutex
	out     *bufio.Writer

	// knot: requests handled concurrently can be made out of the order the
	// client sent them. A client writes a file and renames it without
	// waiting between (a save to a temporary name, renamed over the real
	// one), so the rename could move the file before the writes reached it,
	// and others read it without them. A rename or remove waits for the
	// requests read before it on the connection (see waitEarlier).
	orderMu  sync.Mutex
	ordered  *sync.Cond
	nextSeq  uint64
	inflight map[uint64]struct{}
}

// knot: earlierWait bounds how long a request waits for those before it.
const earlierWait = 10 * time.Second

// startRequest numbers a request as it is read and notes it in flight.
func (c *conn) startRequest() uint64 {
	c.orderMu.Lock()
	defer c.orderMu.Unlock()
	if c.inflight == nil {
		c.inflight = map[uint64]struct{}{}
		c.ordered = sync.NewCond(&c.orderMu)
	}
	c.nextSeq++
	c.inflight[c.nextSeq] = struct{}{}
	return c.nextSeq
}

// endRequest notes a request handled.
func (c *conn) endRequest(seq uint64) {
	c.orderMu.Lock()
	delete(c.inflight, seq)
	c.orderMu.Unlock()
	c.ordered.Broadcast()
}

// earlierLocked reports whether a request read before seq is still being
// handled; c.orderMu is held.
func (c *conn) earlierLocked(seq uint64) bool {
	for s := range c.inflight {
		if s < seq {
			return true
		}
	}
	return false
}

// waitEarlier waits, for up to earlierWait, until the requests read before
// this one on its connection are handled. A no-op for requests not handled
// concurrently.
func (w *response) waitEarlier() {
	if w == nil || w.conn == nil || w.seq == 0 {
		return
	}
	c := w.conn
	c.orderMu.Lock()
	defer c.orderMu.Unlock()
	if !c.earlierLocked(w.seq) {
		return
	}
	timer := time.AfterFunc(earlierWait, c.ordered.Broadcast)
	defer timer.Stop()
	deadline := time.Now().Add(earlierWait)
	for c.earlierLocked(w.seq) && time.Now().Before(deadline) {
		c.ordered.Wait()
	}
}

// Close closes the network connection. Server and net.Conn both have a
// Close method; this one keeps conn a net.Conn for Handler.Mount.
func (c *conn) Close() error {
	return c.Conn.Close()
}

// maxRequestFragmentBytes rejects implausible record-marking lengths before a
// request body is buffered for concurrent handling. Linux caps rsize and
// wsize at 1 MiB, so real requests stay well under this.
const maxRequestFragmentBytes = 16 << 20

// RFC 5531 section 8.2 limits each opaque_auth body to 400 bytes.
const maxAuthBytes = 400

// serve handles requests from the connection until it closes, the server
// shuts down, or ctx ends.
//
// When the client closes the connection or the server shuts down
// gracefully, the requests already read are still answered before the
// connection is closed. Any other failure cancels them and closes the
// connection at once. Either way, serve returns only after every goroutine
// it started has finished.
func (c *conn) serve(ctx context.Context) {
	defer c.cancel()
	// Closing the connection is what unblocks reads and writes, so do it as
	// soon as ctx ends.
	closeConn := sync.OnceFunc(func() { _ = c.Conn.Close() })
	stop := context.AfterFunc(ctx, closeConn)
	defer func() {
		stop()
		closeConn()
	}()

	c.out = bufio.NewWriter(c.Conn)
	var handlers sync.WaitGroup
	var graceful bool
	if limit := c.Server.ConcurrentHandlers; limit > 1 {
		graceful = c.readConcurrently(ctx, &handlers, limit)
	} else {
		graceful = c.readSequentially(ctx)
	}
	if !graceful {
		c.cancel()
	}
	handlers.Wait()
}

// readSequentially handles requests one at a time, in order. It reports
// whether the connection ended gracefully, so replies still to be made
// should be sent.
func (c *conn) readSequentially(ctx context.Context) bool {
	bio := bufio.NewReader(c.Conn)
	for {
		w, ok, graceful := c.nextRequest(ctx, bio)
		if !ok {
			return graceful
		}
		err := c.handle(ctx, w)
		respErr := w.finish(ctx)
		if err != nil {
			Log.Errorf("error handling req: %v", err)
			// failure to handle at a level needing to close the connection.
			return false
		}
		if respErr != nil {
			if respErr != context.Canceled {
				Log.Errorf("error sending response: %v", respErr)
			}
			return false
		}
	}
}

// readConcurrently handles up to limit requests from the connection at once.
// Linux clients multiplex every process's I/O on a mount over one TCP
// connection, so handling requests one at a time lets a single slow
// operation stall the whole mount. RPC replies carry the request's XID, so
// completing them out of order is legal.
//
// Each request body is read into memory (by nextRequest) before its handler
// starts, so the loop can read the next request while earlier ones are still
// running.
// Handlers run in handlers; the caller waits for them.
func (c *conn) readConcurrently(ctx context.Context, handlers *sync.WaitGroup, limit int) bool {
	sem := make(chan struct{}, limit)
	bio := bufio.NewReader(c.Conn)
	for {
		w, ok, graceful := c.nextRequest(ctx, bio)
		if !ok {
			return graceful
		}
		select {
		case sem <- struct{}{}:
		case <-ctx.Done():
			return false
		}
		w.seq = c.startRequest() // knot: see waitEarlier
		handlers.Go(func() {
			defer func() { <-sem }()
			defer c.endRequest(w.seq)

			err := c.handle(ctx, w)
			respErr := w.finish(ctx)
			if err != nil {
				Log.Errorf("error handling req: %v", err)
				// failure to handle at a level needing to close the connection.
				c.cancel()
				return
			}
			if respErr != nil && respErr != context.Canceled {
				Log.Errorf("error sending response: %v", respErr)
				c.cancel()
			}
		})
	}
}

// nextRequest reads the header of the next request. When there is none, ok
// is false, and graceful reports whether the connection ended cleanly: the
// client closed it, or the server is shutting down.
func (c *conn) nextRequest(ctx context.Context, bio *bufio.Reader) (w *response, ok, graceful bool) {
	if !c.setIdle(true) {
		return nil, false, true
	}
	w, err := c.readRequestHeader(ctx, bio)
	c.setIdle(false)
	if err != nil {
		// A clean close, or a request that can't be framed: either way
		// nothing more can be read from this connection.
		return nil, false, err == io.EOF || c.Server.inShutdown.Load()
	}
	if err := w.bufferBody(); err != nil {
		Log.Errorf("error reading request body: %v", err)
		return nil, false, false
	}
	Log.Tracef("request: %v", w.req)
	return w, true, false
}

// setIdle marks whether the connection is waiting for its next request.
// Marking it idle fails once the server is shutting down: the connection
// should take no new requests.
func (c *conn) setIdle(idle bool) bool {
	c.idleMu.Lock()
	defer c.idleMu.Unlock()
	if idle && c.Server.inShutdown.Load() {
		return false
	}
	c.idle = idle
	if !idle && c.Server.inShutdown.Load() {
		// Shutdown may have interrupted the read just as a request arrived.
		// Let the rest of it be read.
		_ = c.Conn.SetReadDeadline(time.Time{})
	}
	return true
}

// interruptIdleRead ends the wait for the next request if the connection is
// waiting for one, for Shutdown. A connection handling a request is left to
// finish it; it then sees the shutdown and takes no more.
func (c *conn) interruptIdleRead() {
	c.idleMu.Lock()
	defer c.idleMu.Unlock()
	if c.idle {
		// A deadline in the past fails the pending read without closing
		// the connection, so replies can still be written.
		_ = c.Conn.SetReadDeadline(time.Unix(1, 0))
	}
}

// writeReply writes one reply, with its record-marking header, and sends it.
func (c *conn) writeReply(msg []byte) error {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	var mark [4]byte
	binary.BigEndian.PutUint32(mark[:], uint32(len(msg))|1<<31)
	if _, err := c.out.Write(mark[:]); err != nil {
		return err
	}
	if _, err := c.out.Write(msg); err != nil {
		return err
	}
	return c.out.Flush()
}

// Handle a request. errors from this method indicate a failure to read or
// write on the network stream, and trigger a disconnection of the connection.
func (c *conn) handle(ctx context.Context, w *response) error {
	handler, rpcErr := c.Server.handlerFor(w.req.Header.Prog, w.req.Header.Vers, w.req.Header.Proc)
	if handler == nil {
		Log.Debugf("No handler for %d.%d.%d", w.req.Header.Prog, w.req.Header.Vers, w.req.Header.Proc)
		if err := w.drain(ctx); err != nil {
			return err
		}
		return c.err(ctx, w, rpcErr)
	}
	if !w.authorized() { // knot: see Server.Authorize
		handler = onRefused
	}
	appError := c.callHandler(ctx, w, handler)
	if drainErr := w.drain(ctx); drainErr != nil {
		return drainErr
	}
	if appError != nil && !w.responded {
		if err := c.err(ctx, w, appError); err != nil {
			return err
		}
	}
	if !w.responded {
		Log.Errorf("Handler did not indicate response status via writing or erroring")
		if err := c.err(ctx, w, &ResponseCodeSystemError{}); err != nil {
			return err
		}
	}
	return nil
}

// callHandler runs a request's handler, answering a panic in it with a system
// error, logged with its stack, as net/http does.
//
// knot: added; upstream let a panic in a handler end the process, taking
// every mount with it.
func (c *conn) callHandler(ctx context.Context, w *response, handler HandleFunc) (err error) {
	defer func() {
		if r := recover(); r != nil {
			Log.Errorf("panic handling %v: %v\n%s", w.req, r, debug.Stack())
			err = &ResponseCodeSystemError{}
		}
	}()
	return handler(ctx, w, c.Server.Handler)
}

func (c *conn) err(ctx context.Context, w *response, err error) error {
	select {
	case <-ctx.Done():
		return nil
	default:
	}

	if w.err == nil {
		w.err = err
	}

	if w.responded {
		return nil
	}

	rpcErr := w.errorFmt(err)
	if writeErr := w.writeHeader(rpcErr.Code()); writeErr != nil {
		return writeErr
	}

	body, _ := rpcErr.MarshalBinary()
	return w.Write(body)
}

type request struct {
	xid uint32
	rpc.Header
	Body io.Reader
}

func (r *request) String() string {
	if r.Header.Prog == nfsServiceID {
		if r.Header.Vers == nfs4Version {
			switch r.Header.Proc {
			case nfs4ProcNull:
				return fmt.Sprintf("RPC #%d (nfs4.Null)", r.xid)
			case nfs4ProcCompound:
				return fmt.Sprintf("RPC #%d (nfs4.Compound)", r.xid)
			default:
				return fmt.Sprintf("RPC #%d (nfs4.%d)", r.xid, r.Header.Proc)
			}
		}
		return fmt.Sprintf("RPC #%d (nfs.%s)", r.xid, NFSProcedure(r.Header.Proc))
	} else if r.Header.Prog == mountServiceID {
		return fmt.Sprintf("RPC #%d (mount.%s)", r.xid, MountProcedure(r.Header.Proc))
	}
	return fmt.Sprintf("RPC #%d (%d.%d)", r.xid, r.Header.Prog, r.Header.Proc)
}

type response struct {
	*conn
	writer    *bytes.Buffer
	responded bool
	err       error
	errorFmt  func(error) RPCError
	req       *request
	seq       uint64 // knot: the order the request was read in, see waitEarlier
	refused   bool   // knot: set for a COMPOUND that Server.Authorize refuses
}

func (w *response) writeXdrHeader() error {
	err := xdr.Write(w.writer, &w.req.xid)
	if err != nil {
		return err
	}
	respType := uint32(1)
	err = xdr.Write(w.writer, &respType)
	if err != nil {
		return err
	}
	return nil
}

func (w *response) writeHeader(code ResponseCode) error {
	if w.responded {
		return ErrAlreadySent
	}
	w.responded = true
	if err := w.writeXdrHeader(); err != nil {
		return err
	}

	status := rpc.MsgAccepted
	if code == ResponseCodeAuthError || code == ResponseCodeRPCMismatch {
		status = rpc.MsgDenied
	}

	err := xdr.Write(w.writer, &status)
	if err != nil {
		return err
	}

	if status == rpc.MsgAccepted {
		// Write opaque_auth header.
		err = xdr.Write(w.writer, &rpc.AuthNull)
		if err != nil {
			return err
		}
	} else {
		// knot: a denied call is answered with a reject_stat, which
		// ResponseCode numbers differently. Upstream wrote the code.
		rejectStat := uint32(0) // RPC_MISMATCH
		if code == ResponseCodeAuthError {
			rejectStat = 1 // AUTH_ERROR
		}
		return xdr.Write(w.writer, rejectStat)
	}

	return xdr.Write(w.writer, &code)
}

// Write a response to an xdr message
func (w *response) Write(dat []byte) error {
	if !w.responded {
		if err := w.writeHeader(ResponseCodeSuccess); err != nil {
			return err
		}
	}

	acc := 0
	for acc < len(dat) {
		n, err := w.writer.Write(dat[acc:])
		if err != nil {
			return err
		}
		acc += n
	}
	return nil
}

// bufferBody reads the rest of the request frame into memory, so handlers
// decode from bytes that have actually arrived rather than from the socket,
// and (with concurrent handlers) the connection can go on to read the next
// request while this one is handled. The buffer grows as data is received:
// the length the record marker claims is never allocated up front, so a
// client that declares a large record and then stalls holds only what it
// sent. The handler sees an io.LimitedReader, so xdrRead and xdrReadOpaque
// can bound decoded lengths by the bytes that remain.
func (w *response) bufferBody() error {
	lr, ok := w.req.Body.(*io.LimitedReader)
	if !ok {
		return io.ErrUnexpectedEOF
	}
	want := lr.N
	buf, err := io.ReadAll(lr)
	if err != nil {
		return err
	}
	if int64(len(buf)) != want {
		return io.ErrUnexpectedEOF
	}
	w.req.Body = &io.LimitedReader{R: bytes.NewReader(buf), N: int64(len(buf))}
	return nil
}

// bodyLimit is the most bytes any single variable-length XDR item read from r
// can hold: what remains of the request record. Bounding decoded lengths by
// it keeps a malformed length (say 0xffffffff) from making the decoder
// allocate memory the request cannot fill, or panic on 32-bit platforms.
func bodyLimit(r io.Reader) uint {
	if lr, ok := r.(*io.LimitedReader); ok {
		// UnmarshalLimited treats 0 as unlimited; 1 still refuses any
		// non-empty item, which could not be read anyway.
		return uint(max(lr.N, 1))
	}
	return maxRequestFragmentBytes
}

// xdrRead decodes v from a request body like xdr.Read, but refuses any
// variable-length item longer than the rest of the request.
func xdrRead(r io.Reader, v interface{}) error {
	_, err := xdr2.UnmarshalLimited(r, v, bodyLimit(r))
	return err
}

// xdrReadOpaque reads variable-length opaque data from a request body like
// xdr.ReadOpaque, but refuses lengths longer than the rest of the request,
// reads the data in full, and consumes its padding.
func xdrReadOpaque(r io.Reader) ([]byte, error) {
	buf, _, err := xdr2.NewDecoderLimited(r, bodyLimit(r)).DecodeOpaque()
	return buf, err
}

// drain reads the rest of the request frame if not consumed by the handler.
func (w *response) drain(ctx context.Context) error {
	if reader, ok := w.req.Body.(*io.LimitedReader); ok {
		if reader.N == 0 {
			return nil
		}
		// Ending the connection's context closes the connection, which
		// unblocks this read.
		_, err := io.CopyN(io.Discard, w.req.Body, reader.N)
		if err == nil || err == io.EOF {
			return nil
		}
		return err
	}
	return io.ErrUnexpectedEOF
}

func (w *response) finish(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return w.conn.writeReply(w.writer.Bytes())
}

func (c *conn) readRequestHeader(ctx context.Context, reader *bufio.Reader) (w *response, err error) {
	fragment, err := xdr.ReadUint32(reader)
	if err != nil {
		if xdrErr, ok := err.(*xdr2.UnmarshalError); ok {
			if xdrErr.Err == io.EOF {
				return nil, io.EOF
			}
		}
		return nil, err
	}
	if fragment&(1<<31) == 0 {
		Log.Warnf("Warning: haven't implemented fragment reconstruction.\n")
		return nil, ErrInputInvalid
	}
	reqLen := fragment - uint32(1<<31)
	if reqLen < 40 || reqLen > maxRequestFragmentBytes {
		return nil, ErrInputInvalid
	}

	r := io.LimitedReader{R: reader, N: int64(reqLen)}

	xid, err := xdr.ReadUint32(&r)
	if err != nil {
		return nil, err
	}
	reqType, err := xdr.ReadUint32(&r)
	if err != nil {
		return nil, err
	}
	if reqType != 0 { // 0 = request, 1 = response
		return nil, ErrInputInvalid
	}

	req := request{
		xid,
		rpc.Header{},
		&r,
	}
	// Limit authentication lengths before the decoder allocates their bodies.
	// The record's LimitedReader bounds reads, but not XDR allocations.
	if _, err = xdr2.UnmarshalLimited(&r, &req.Header, maxAuthBytes); err != nil {
		return nil, err
	}

	w = &response{
		conn:     c,
		req:      &req,
		errorFmt: basicErrorFormatter,
		// TODO: use a pool for these.
		writer: bytes.NewBuffer([]byte{}),
	}
	return w, nil
}
