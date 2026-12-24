package nfs

import (
	"bytes"
	"context"
	"errors"
	"io"
	"math"
	"os"
	"slices"

	"github.com/willscott/go-nfs-client/nfs/xdr"
)

type nfsReadArgs struct {
	Handle []byte
	Offset uint64
	Count  uint32
}

type nfsReadResponse struct {
	Count uint32
	EOF   uint32
	Data  []byte
}

// MaxRead is the advertised largest buffer the server is willing to read
const MaxRead = 1 << 24

func onRead(ctx context.Context, w *response, userHandle Handler) error {
	w.errorFmt = opAttrErrorFormatter
	var obj nfsReadArgs
	err := xdrRead(w.req.Body, &obj)
	if err != nil {
		return &NFSStatusError{NFSStatusInval, err}
	}
	fs, path, err := userHandle.FromHandle(obj.Handle)
	if err != nil {
		return &NFSStatusError{NFSStatusStale, err}
	}

	fh, err := fs.Open(fs.Join(path...))
	if err != nil {
		if os.IsNotExist(err) {
			return &NFSStatusError{NFSStatusNoEnt, err}
		}
		return &NFSStatusError{NFSStatusAccess, err}
	}
	defer func() { _ = fh.Close() }()

	fullPath := fs.Join(path...)
	var resp nfsReadResponse
	var info os.FileInfo
	if vr, ok := fh.(VersionedReader); ok {
		// knot: read first, then answer with the attributes of the version
		// read: taken before, they can be of a version replaced meanwhile,
		// and the client would keep these bytes as that version's.
		// At most maxTransfer, as FSINFO offers: upstream answers up to
		// MaxRead, held for each request until the client takes the reply.
		resp.Data = make([]byte, min(obj.Count, maxTransfer))
		cnt, rinfo, err := vr.ReadAtInfo(resp.Data, int64(obj.Offset))
		if err != nil && !errors.Is(err, io.EOF) {
			return &NFSStatusError{NFSStatusIO, err}
		}
		if info = rinfo; info == nil {
			if info, err = fs.Stat(fullPath); err != nil {
				return &NFSStatusError{NFSStatusAccess, err}
			}
		}
		resp.Count = uint32(cnt)
		resp.Data = resp.Data[:cnt]
		if errors.Is(err, io.EOF) || int64(obj.Offset)+int64(cnt) >= info.Size() {
			resp.EOF = 1
		}
	} else {
		if info, err = fs.Stat(fullPath); err != nil {
			return &NFSStatusError{NFSStatusAccess, err}
		}
		// The reported size only hints at where the file ends: virtual files
		// report zero and still return data. knot: maxTransfer, as above.
		data, eof, err := readUpTo(fh, obj.Offset, min(uint64(obj.Count), maxTransfer), info.Size())
		if err != nil {
			return &NFSStatusError{NFSStatusIO, err}
		}
		resp = nfsReadResponse{Count: uint32(len(data)), Data: data}
		if eof {
			resp.EOF = 1
		}
	}

	writer := bytes.NewBuffer([]byte{})
	if err := xdr.Write(writer, uint32(NFSStatusOk)); err != nil {
		return &NFSStatusError{NFSStatusServerFault, err}
	}
	if err := WritePostOpAttrs(writer, ToFileAttribute(info, fullPath)); err != nil {
		return &NFSStatusError{NFSStatusServerFault, err}
	}

	if err := xdr.Write(writer, resp); err != nil {
		return &NFSStatusError{NFSStatusServerFault, err}
	}
	if err := w.Write(writer.Bytes()); err != nil {
		return &NFSStatusError{NFSStatusServerFault, err}
	}
	return nil
}

// readChunk is the first buffer size readUpTo uses when the file's reported
// size gives no useful hint.
const readChunk = 4 << 10

// readUpTo reads at most limit bytes from r starting at off.
//
// sizeHint is the file's reported size. It sizes the first buffer and lets a
// read that reaches it stop without another call, but it is not a bound:
// virtual files such as /proc/cpuinfo report a size of zero and still return
// data. The buffer grows as data arrives, so memory follows what the file
// returns rather than what the client asked for.
//
// eof reports that the read reached the end of the file.
func readUpTo(r io.ReaderAt, off uint64, limit uint64, sizeHint int64) (data []byte, eof bool, err error) {
	if off > math.MaxInt64 {
		return nil, true, nil
	}
	size := uint64(max(sizeHint, 0))
	initial := uint64(readChunk)
	if off < size {
		initial = size - off
	}
	buf := make([]byte, 0, min(limit, initial))
	for uint64(len(buf)) < limit {
		if len(buf) == cap(buf) {
			// Double, but never past limit.
			grow := min(uint64(max(cap(buf), readChunk)), limit-uint64(len(buf)))
			buf = slices.Grow(buf, int(grow))
		}
		// Grow may round capacity up past limit; never read beyond it.
		end := len(buf) + int(min(uint64(cap(buf)-len(buf)), limit-uint64(len(buf))))
		pos := off + uint64(len(buf))
		if pos > math.MaxInt64 {
			return buf, true, nil
		}
		n, err := r.ReadAt(buf[len(buf):end], int64(pos))
		buf = buf[:len(buf)+n]
		if errors.Is(err, io.EOF) {
			return buf, true, nil
		}
		if err != nil {
			return nil, false, err
		}
		if n == 0 {
			// A ReaderAt that returns neither data nor an error would spin.
			break
		}
		if size > 0 && off+uint64(len(buf)) == size {
			// Reached the reported size; take it as the end rather than
			// growing the buffer just to be told so.
			return buf, true, nil
		}
	}
	return buf, size > 0 && off+uint64(len(buf)) >= size, nil
}
