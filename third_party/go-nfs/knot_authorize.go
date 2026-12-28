package nfs

import (
	"context"
	"io"

	"github.com/willscott/go-nfs-client/nfs/xdr"
)

// nullProc is the procedure every RPC program has that does nothing.
const nullProc = 0

// authorized reports whether Server.Authorize lets the request in.
func (w *response) authorized() bool {
	return w.Server.Authorize == nil || w.req.Proc == nullProc ||
		w.Server.Authorize(w.req.Cred.Flavor, w.req.Cred.Body)
}

// onRefused answers a request that Server.Authorize refuses, without reading
// what it asks for. NFS calls and MOUNT's MNT have a status for it, which
// clients give the program as "permission denied"; an RPC-level error, for
// the calls that have none, is about the client's credentials as a whole, and
// some clients try again or report something else.
func onRefused(ctx context.Context, w *response, userHandle Handler) error {
	switch {
	case w.req.Prog == mountServiceID && w.req.Proc == uint32(MountProcMount):
		if err := w.writeHeader(ResponseCodeSuccess); err != nil {
			return err
		}
		return xdr.Write(w.writer, uint32(MountStatusErrAcces))
	case w.req.Prog == nfsServiceID && w.req.Vers == nfs4Version:
		w.refused = true
		return nfs4OnCompound(ctx, w, userHandle)
	case w.req.Prog == nfsServiceID:
		w.errorFmt = errFormatterWithBody(make([]byte, nfs3FailBody(NFSProcedure(w.req.Proc))))
		return &NFSStatusError{NFSStatus: NFSStatusAccess}
	}
	return &AuthError{AuthStatTooWeak}
}

// nfs3FailBody is the length of what follows the status of a failed NFSv3
// call, when it gives no attributes.
func nfs3FailBody(proc NFSProcedure) int {
	switch proc {
	case NFSProcedureGetAttr:
		return 0
	case NFSProcedureSetAttr, NFSProcedureWrite, NFSProcedureCreate, NFSProcedureMkDir, NFSProcedureSymlink,
		NFSProcedureMkNod, NFSProcedureRemove, NFSProcedureRmDir, NFSProcedureCommit:
		return 8 // wcc_data
	case NFSProcedureRename:
		return 16 // two of them
	case NFSProcedureLink:
		return 12 // post_op_attr and wcc_data
	}
	return 4 // post_op_attr
}

// nfs4Refuse answers an operation of a refused COMPOUND, so its first ends
// it: nothing it asks for is done, and no state is touched.
func nfs4Refuse(op nfs4Op) nfs4OpHandler {
	return func(_ *nfs4Compound, _ io.Reader, res io.Writer) nfs4Status {
		if op == nfs4OpSetAttr { // see nfs4OnSetAttr
			_ = nfs4Encode(res, nfs4Bitmap(nil))
		}
		return nfs4ErrAccess
	}
}
