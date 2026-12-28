package nfsserver

import (
	"bytes"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/paularlott/knot/internal/filestore"
	nfs "github.com/willscott/go-nfs"
	nfsc "github.com/willscott/go-nfs-client/nfs"
	"github.com/willscott/go-nfs-client/nfs/rpc"
	"github.com/willscott/go-nfs-client/nfs/xdr"
)

// authSys is an AUTH_SYS credential of a user on the client "box01".
func authSys(uid uint32, gids ...uint32) rpc.Auth {
	b := binary.BigEndian.AppendUint32(nil, 12345) // stamp
	b = binary.BigEndian.AppendUint32(b, 5)
	b = append(b, "box01\x00\x00\x00"...)
	b = binary.BigEndian.AppendUint32(b, uid)
	b = binary.BigEndian.AppendUint32(b, 20) // gid
	b = binary.BigEndian.AppendUint32(b, uint32(len(gids)))
	for _, g := range gids {
		b = binary.BigEndian.AppendUint32(b, g)
	}
	return rpc.Auth{Flavor: uint32(nfs.AuthFlavorUnix), Body: b}
}

func TestAuthSysUid(t *testing.T) {
	full := authSys(501, 20, 501).Body
	if uid, ok := authSysUid(full); !ok || uid != 501 {
		t.Fatalf("a good credential read as %d, %v", uid, ok)
	}
	for n := range full {
		if uid, ok := authSysUid(full[:n]); ok {
			t.Errorf("cut to %d bytes it read as %d", n, uid)
		}
	}
	name := func(n uint32) []byte {
		b := bytes.Clone(full)
		binary.BigEndian.PutUint32(b[4:], n)
		return b
	}
	for what, body := range map[string][]byte{
		"more after it":            append(bytes.Clone(full), 0, 0, 0, 0),
		"a name longer than it":    name(200),
		"a name past the limit":    name(256),
		"a name of 4GB":            name(1<<32 - 1),
		"17 groups":                authSys(501, make([]uint32, 17)...).Body,
		"groups that do not match": append(bytes.Clone(full[:24]), 0xff, 0xff, 0xff, 0xff),
	} {
		if uid, ok := authSysUid(body); ok {
			t.Errorf("with %s it read as %d", what, uid)
		}
	}
}

// ownerTest serves a bucket, "data", holding one file, "f", as the user
// 501, and connects to it.
func ownerTest(t *testing.T, onlyOwner bool) *nfsc.Mount {
	t.Helper()
	store, err := filestore.Open(filestore.Config{Dir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	p := &filestore.Principal{UserId: "u1", Username: "alice", CanOwn: true}
	if _, err := store.CreateBucket(p, "alice--data"); err != nil {
		t.Fatal(err)
	}
	backend := &storeBackend{store: store, p: p}
	if _, err := backend.Put(t.Context(), "data", "f", strings.NewReader("content"), 7, "", nil); err != nil {
		t.Fatal(err)
	}
	srv, err := Start(backend, Config{Listen: "127.0.0.1:0", StagingDir: t.TempDir(), FlushDelay: time.Hour, Uid: 501, Gid: 20, OnlyOwner: onlyOwner})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { srv.Close() })
	for attempt := 1; ; attempt++ {
		client, err := nfsc.DialServiceAtPort("127.0.0.1", srv.Addr().(*net.TCPAddr).Port)
		if err == nil {
			t.Cleanup(client.Close)
			return &nfsc.Mount{Client: client}
		}
		if !errors.Is(err, syscall.EADDRINUSE) || attempt == 10 { // see mountTest
			t.Fatal(err)
		}
	}
}

// ownerCall makes an NFS call as cred, giving its status.
func ownerCall(t *testing.T, m *nfsc.Mount, vers, proc uint32, cred rpc.Auth, args any) nfs.NFSStatus {
	t.Helper()
	r, err := m.Call(&struct {
		rpc.Header
		Args any
	}{rpc.Header{Rpcvers: 2, Prog: nfsc.Nfs3Prog, Vers: vers, Proc: proc, Cred: cred, Verf: rpc.AuthNull}, args})
	if err != nil {
		t.Fatal(err)
	}
	status, err := xdr.ReadUint32(r)
	if err != nil {
		t.Fatal(err)
	}
	return nfs.NFSStatus(status)
}

// With OnlyOwner the owner and root are served and nobody else is, for
// anything, on the one connection a client has for all its users. Without
// it everybody is.
func TestOnlyOwner(t *testing.T) {
	type op struct {
		Num  uint32
		Name []byte
	}
	callers := []struct {
		name  string
		cred  rpc.Auth
		owner bool
	}{
		{"the owner", authSys(501, 20), true},
		{"another user", authSys(502, 20), false},
		{"root", authSys(0), true},
		{"another user in the owner's groups and root's", authSys(502, 0, 20, 501), false},
		{"nobody named", rpc.AuthNull, false},
		{"AUTH_NONE with the owner's body", rpc.Auth{Flavor: 0, Body: authSys(501).Body}, false},
		{"another flavour", rpc.Auth{Flavor: 6, Body: authSys(501).Body}, false},
		{"a credential cut short", rpc.Auth{Flavor: 1, Body: authSys(501).Body[:20]}, false},
		{"an empty credential", rpc.Auth{Flavor: 1}, false},
		{"the owner again", authSys(501), true},
	}
	for _, on := range []bool{true, false} {
		m := ownerTest(t, on)
		target, err := m.Mount("/", authSys(501))
		if err != nil {
			t.Fatal(err)
		}
		_, dir, err := target.Lookup("data")
		if err != nil {
			t.Fatal(err)
		}
		_, file, err := target.Lookup("data/f")
		if err != nil {
			t.Fatal(err)
		}
		for _, c := range callers {
			want := nfs.NFSStatusOk
			if on && !c.owner {
				want = nfs.NFSStatusAccess
			}
			for name, call := range map[string]struct {
				vers uint32
				proc nfs.NFSProcedure
				args any
			}{
				"GETATTR": {3, nfs.NFSProcedureGetAttr, file},
				"READ": {3, nfs.NFSProcedureRead, struct {
					File   []byte
					Offset uint64
					Count  uint32
				}{file, 0, 7}},
				"WRITE": {3, nfs.NFSProcedureWrite, struct {
					File          []byte
					Offset        uint64
					Count, Stable uint32
					Data          []byte
				}{file, 0, 7, 0, []byte("written")}},
				"READDIR": {3, nfs.NFSProcedureReadDir, struct {
					Dir          []byte
					Cookie, Verf uint64
					Count        uint32
				}{dir, 0, 0, 4096}},
				// Tag, minor version and operations: PUTROOTFH, LOOKUP data,
				// LOOKUP f, GETFH.
				"NFSv4 lookup": {4, 1, struct {
					Tag        []byte
					Minor, Ops uint32
					Root       uint32
					Data, F    op
					GetFH      uint32
				}{nil, 0, 4, 24, op{15, []byte("data")}, op{15, []byte("f")}, 10}},
				// PUTFH, then READ with the anonymous stateid.
				"NFSv4 read": {4, 1, struct {
					Tag        []byte
					Minor, Ops uint32
					File       op
					Read       uint32
					StateID    [16]byte
					Offset     uint64
					Count      uint32
				}{nil, 0, 2, op{22, file}, 25, [16]byte{}, 0, 7}},
				// The same with WRITE.
				"NFSv4 write": {4, 1, struct {
					Tag        []byte
					Minor, Ops uint32
					File       op
					Write      uint32
					StateID    [16]byte
					Offset     uint64
					Stable     uint32
					Data       []byte
				}{nil, 0, 2, op{22, file}, 38, [16]byte{}, 0, 0, []byte("written")}},
				// PUTFH and READDIR, asking for no attributes.
				"NFSv4 listing": {4, 1, struct {
					Tag          []byte
					Minor, Ops   uint32
					Dir          op
					ReadDir      uint32
					Cookie, Verf uint64
					Count, Max   uint32
					Attrs        []uint32
				}{nil, 0, 2, op{22, dir}, 26, 0, 0, 4096, 4096, nil}},
			} {
				if got := ownerCall(t, m, call.vers, uint32(call.proc), c.cred, call.args); got != want {
					t.Errorf("only owner %v, %s from %s: %d, want %d", on, name, c.name, got, want)
				}
			}
			_, err := m.Mount("/data", c.cred)
			if want == nfs.NFSStatusOk && err != nil {
				t.Errorf("only owner %v, MNT from %s: %v", on, c.name, err)
			} else if want != nfs.NFSStatusOk && (err == nil || err.Error() != "MNT3ERR_ACCES") {
				t.Errorf("only owner %v, MNT from %s: %v, want MNT3ERR_ACCES", on, c.name, err)
			}
			// Whether a path exists is not told either.
			if _, err := m.Mount("/none", c.cred); err == nil || (want == nfs.NFSStatusOk) != (err.Error() == "MNT3ERR_NOENT") {
				t.Errorf("only owner %v, MNT of a missing path from %s: %v", on, c.name, err)
			}
		}
	}
}

// A refused write changes nothing.
func TestOnlyOwnerRefusedWriteIsNotMade(t *testing.T) {
	m := ownerTest(t, true)
	target, err := m.Mount("/", authSys(501))
	if err != nil {
		t.Fatal(err)
	}
	_, file, err := target.Lookup("data/f")
	if err != nil {
		t.Fatal(err)
	}
	write := struct {
		File          []byte
		Offset        uint64
		Count, Stable uint32
		Data          []byte
	}{file, 0, 7, 2, []byte("written")}
	if got := ownerCall(t, m, 3, uint32(nfs.NFSProcedureWrite), authSys(502), write); got != nfs.NFSStatusAccess {
		t.Fatalf("another user's write answered %d", got)
	}
	f, err := target.Open("data/f")
	if err != nil {
		t.Fatal(err)
	}
	if got, _ := io.ReadAll(f); string(got) != "content" {
		t.Fatalf("after a refused write the file holds %q", got)
	}
}

// MNT tells clients which credentials to send: those OnlyOwner looks at,
// when it does.
func TestMountFlavor(t *testing.T) {
	for on, want := range map[bool]nfs.AuthFlavor{true: nfs.AuthFlavorUnix, false: nfs.AuthFlavorNull} {
		m := ownerTest(t, on)
		for _, dir := range []string{"/", "/data"} {
			r, err := m.Call(&struct {
				rpc.Header
				Dir string
			}{rpc.Header{Rpcvers: 2, Prog: nfsc.MountProg, Vers: nfsc.MountVers, Proc: nfsc.MountProc3MNT, Cred: authSys(501), Verf: rpc.AuthNull}, dir})
			if err != nil {
				t.Fatal(err)
			}
			var reply struct {
				Status  uint32
				Handle  []byte
				Flavors []nfs.AuthFlavor
			}
			if err := xdr.Read(r, &reply); err != nil {
				t.Fatal(err)
			}
			if len(reply.Flavors) != 1 || reply.Flavors[0] != want {
				t.Errorf("only owner %v, %s offers %v, want %v", on, dir, reply.Flavors, want)
			}
		}
	}
}

type fakeConn struct {
	net.Conn
	remote string
	closed bool
}

func (c *fakeConn) RemoteAddr() net.Addr {
	a, err := net.ResolveTCPAddr("tcp", c.remote)
	if err != nil {
		panic(err)
	}
	return a
}
func (c *fakeConn) Close() error { c.closed = true; return nil }

type fakeListener struct {
	net.Listener
	conns []net.Conn
}

func (l *fakeListener) Accept() (net.Conn, error) {
	if len(l.conns) == 0 {
		return nil, net.ErrClosed
	}
	c := l.conns[0]
	l.conns = l.conns[1:]
	return c, nil
}

func TestLowPorts(t *testing.T) {
	allow, err := parseAllow(nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, tt := range []struct {
		remote    string
		low, high bool // let in with the check, and without
	}{
		{"127.0.0.1:1023", true, true},
		{"127.0.0.1:1", true, true},
		{"[::1]:700", true, true},
		{"[::ffff:127.0.0.1]:700", true, true},
		{"127.0.0.1:1024", false, true},
		{"127.0.0.1:50000", false, true},
		{"[::1]:50000", false, true},
		{"10.0.0.1:700", false, false}, // a low port does not get past the addresses
	} {
		for check, want := range map[bool]bool{true: tt.low, false: tt.high} {
			c := &fakeConn{remote: tt.remote}
			l := &allowListener{Listener: &fakeListener{conns: []net.Conn{c}}, allow: allow, lowPortsOnly: check}
			_, err := l.Accept()
			if got := err == nil; got != want || c.closed == want {
				t.Errorf("%s with the port check %v: let in %v, closed %v; want let in %v", tt.remote, check, got, c.closed, want)
			}
		}
	}
}

// The port check is OnlyOwner's: it does nothing without it.
func TestLowPortsNeedOnlyOwner(t *testing.T) {
	for _, tt := range []struct{ owner, low, want bool }{{true, true, true}, {true, false, false}, {false, true, false}, {false, false, false}} {
		srv, err := Start(&storeBackend{}, Config{Listen: "127.0.0.1:0", StagingDir: t.TempDir(), OnlyOwner: tt.owner, LowPortsOnly: tt.low})
		if err != nil {
			t.Fatal(err)
		}
		got := srv.listener.(*allowListener).lowPortsOnly
		srv.Close()
		if got != tt.want {
			t.Errorf("OnlyOwner %v, LowPortsOnly %v: ports checked %v", tt.owner, tt.low, got)
		}
	}
}
