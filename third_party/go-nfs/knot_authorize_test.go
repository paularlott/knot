package nfs

import (
	"bytes"
	"encoding/binary"
	"io"
	"net"
	"testing"
	"time"

	"github.com/willscott/go-nfs-client/nfs/rpc"
	"github.com/willscott/go-nfs-client/nfs/xdr"
)

// rawCall sends one call and returns the whole reply after its xid.
func rawCall(t *testing.T, c net.Conn, prog, vers, proc uint32, cred rpc.Auth, args []byte) []byte {
	t.Helper()
	var msg bytes.Buffer
	if err := xdr.Write(&msg, struct {
		Xid, Type uint32
		Header    rpc.Header
	}{77, 0, rpc.Header{Rpcvers: 2, Prog: prog, Vers: vers, Proc: proc, Cred: cred}}); err != nil {
		t.Fatal(err)
	}
	msg.Write(args)
	record := binary.BigEndian.AppendUint32(nil, uint32(msg.Len())|1<<31)
	if _, err := c.Write(append(record, msg.Bytes()...)); err != nil {
		t.Fatal(err)
	}
	if err := c.SetReadDeadline(time.Now().Add(10 * time.Second)); err != nil {
		t.Fatal(err)
	}
	var head [8]byte
	if _, err := io.ReadFull(c, head[:]); err != nil {
		t.Fatalf("no reply to %d.%d.%d: %v", prog, vers, proc, err)
	}
	if xid := binary.BigEndian.Uint32(head[4:]); xid != 77 {
		t.Fatalf("reply to call %d", xid)
	}
	reply := make([]byte, binary.BigEndian.Uint32(head[:])&^(1<<31)-4)
	if _, err := io.ReadFull(c, reply); err != nil {
		t.Fatal(err)
	}
	return reply
}

// words encodes 32-bit numbers as XDR has them.
func words(n ...uint32) []byte {
	var b []byte
	for _, v := range n {
		b = binary.BigEndian.AppendUint32(b, v)
	}
	return b
}

// accepted is the start of a reply to a call that was accepted and answered:
// REPLY, MSG_ACCEPTED, an empty verifier and SUCCESS.
var accepted = words(1, 0, 0, 0, 0)

// A call that Server.Authorize refuses is answered with the access error of
// its protocol, as long as its reply must be, and the connection goes on
// serving those it lets in.
func TestAuthorizeRefuses(t *testing.T) {
	srv, _, fs := newNFS4TestServer(t)
	srv.Authorize = func(flavor uint32, body []byte) bool { return flavor == 1 && string(body) == "good" }
	c := startTestServer(t, srv)
	good, bad := rpc.Auth{Flavor: 1, Body: []byte("good")}, rpc.Auth{Flavor: 1, Body: []byte("bad!")}

	check := func(what string, prog, vers, proc uint32, args, want []byte) {
		t.Helper()
		if got := rawCall(t, c, prog, vers, proc, bad, args); !bytes.Equal(got, want) {
			t.Errorf("%s refused with %x, want %x", what, got, want)
		}
		if got := rawCall(t, c, nfsServiceID, 4, 1, good, nfs4CompoundRequest(t, nfs4TestOp{nfs4OpPutRootFH, nil})); !bytes.HasPrefix(got, append(accepted, 0, 0, 0, 0)) {
			t.Fatalf("after %s was refused, an allowed call was answered %x", what, got)
		}
	}
	junk := bytes.Repeat([]byte{0xff}, 100) // arguments are not looked at

	for proc, zeros := range map[NFSProcedure]int{
		NFSProcedureGetAttr: 0, NFSProcedureSetAttr: 2, NFSProcedureLookup: 1, NFSProcedureAccess: 1,
		NFSProcedureReadlink: 1, NFSProcedureRead: 1, NFSProcedureWrite: 2, NFSProcedureCreate: 2,
		NFSProcedureMkDir: 2, NFSProcedureSymlink: 2, NFSProcedureMkNod: 2, NFSProcedureRemove: 2,
		NFSProcedureRmDir: 2, NFSProcedureRename: 4, NFSProcedureLink: 3, NFSProcedureReadDir: 1,
		NFSProcedureReadDirPlus: 1, NFSProcedureFSStat: 1, NFSProcedureFSInfo: 1, NFSProcedurePathConf: 1,
		NFSProcedureCommit: 2,
	} {
		want := append(append(bytes.Clone(accepted), words(13)...), make([]byte, 4*zeros)...)
		check(proc.String(), nfsServiceID, 3, uint32(proc), junk, want)
	}

	check("MNT", mountServiceID, 3, uint32(MountProcMount), junk, append(bytes.Clone(accepted), words(13)...))
	// REPLY, MSG_DENIED, AUTH_ERROR, AUTH_TOOWEAK
	for _, proc := range []MountProcedure{MountProcUmnt, MountProcUmntAll, MountProcExport} {
		check(proc.String(), mountServiceID, 3, uint32(proc), junk, words(1, 1, 1, 5))
	}

	compound := func(op nfs4Op) []byte {
		want := append(append(append(bytes.Clone(accepted), words(13, 4)...), "test"...), words(1, uint32(op), 13)...)
		if op == nfs4OpSetAttr {
			want = append(want, words(0)...) // attrsset
		}
		return want
	}
	mkdir := nfs4CompoundRequest(t, nfs4TestOp{nfs4OpPutRootFH, nil}, nfs4TestOp{nfs4OpCreate, nil})
	check("COMPOUND", nfsServiceID, 4, 1, append(mkdir, junk...), compound(nfs4OpPutRootFH))
	for op := range nfs4OpHandlers {
		check("COMPOUND", nfsServiceID, 4, 1, append(nfs4CompoundRequest(t, nfs4TestOp{op, nil}), junk...), compound(op))
	}

	// The NULL procedures touch nothing and are for anyone.
	for _, p := range [][2]uint32{{nfsServiceID, 3}, {nfsServiceID, 4}, {mountServiceID, 3}} {
		if got := rawCall(t, c, p[0], p[1], 0, rpc.AuthNull, nil); !bytes.Equal(got, accepted) {
			t.Errorf("NULL of %d version %d answered %x", p[0], p[1], got)
		}
	}
	if entries, err := fs.ReadDir("/"); err != nil || len(entries) != 0 {
		t.Errorf("a refused call left %v, %v", entries, err)
	}
}

// A refused caller sending what the owner's client would, its client ID and
// all, does not end the owner's NFSv4 state.
func TestAuthorizeKeepsNFS4State(t *testing.T) {
	srv, handler, _ := newNFS4TestServer(t)
	srv.Authorize = func(flavor uint32, _ []byte) bool { return flavor == 1 }
	clientID := nfs4TestCompoundClient(t, srv, handler, "owner")
	c := startTestServer(t, srv)

	restart := nfs4CompoundRequest(t, nfs4TestOp{nfs4OpSetClientID, nfs4SetClientIDArgs{Verifier: [8]byte{2}, ID: []byte("owner")}})
	if got := rawCall(t, c, nfsServiceID, 4, 1, rpc.AuthNull, restart); !bytes.HasPrefix(got, append(bytes.Clone(accepted), words(13)...)) {
		t.Fatalf("SETCLIENTID answered %x", got)
	}
	renew := nfs4CompoundRequest(t, nfs4TestOp{nfs4OpRenew, clientID})
	if got := rawCall(t, c, nfsServiceID, 4, 1, rpc.Auth{Flavor: 1}, renew); !bytes.HasPrefix(got, append(bytes.Clone(accepted), words(0)...)) {
		t.Fatalf("the owner's RENEW answered %x", got)
	}
}

// The two ways of denying a call, as RFC 5531 section 9 lays them out.
func TestDeniedReplies(t *testing.T) {
	for _, tt := range []struct {
		err  error
		want []byte
	}{
		{&AuthError{AuthStatTooWeak}, words(7, 1, 1, 1, 5)},
		{&RPCMismatchError{2, 2}, words(7, 1, 1, 0, 2, 2)},
	} {
		w := &response{conn: &conn{Server: &Server{}}, req: &request{xid: 7}, errorFmt: basicErrorFormatter, writer: &bytes.Buffer{}}
		if err := w.conn.err(t.Context(), w, tt.err); err != nil {
			t.Fatal(err)
		}
		if got := w.writer.Bytes(); !bytes.Equal(got, tt.want) {
			t.Errorf("%v sent as %x, want %x", tt.err, got, tt.want)
		}
	}
}
