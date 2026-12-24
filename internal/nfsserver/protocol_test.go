package nfsserver

import (
	"bytes"
	"errors"
	"io"
	"net"
	"strconv"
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

// mountTest serves a store over NFS and mounts it with an NFS client.
func mountTest(t *testing.T) (*nfsc.Target, *storeBackend) {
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

	srv, err := Start(backend, Config{Listen: "127.0.0.1:0", StagingDir: t.TempDir(), FlushDelay: time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { srv.Close() })

	_, port, _ := net.SplitHostPort(srv.Addr().String())
	n, _ := strconv.Atoi(port)
	// The NFS client picks its local port at random and, unless run as root,
	// gives up if that port is taken, as it can be by another test's
	// connection: try again with another.
	for attempt := 1; ; attempt++ {
		target, err := mountAt(t, n)
		if err == nil {
			return target, backend
		}
		if !errors.Is(err, syscall.EADDRINUSE) || attempt == 10 {
			t.Fatal(err)
		}
	}
}

// mountAt connects to the NFS server on port and mounts its root.
func mountAt(t *testing.T, port int) (*nfsc.Target, error) {
	client, err := nfsc.DialServiceAtPort("127.0.0.1", port)
	if err != nil {
		return nil, err
	}
	m := &nfsc.Mount{Client: client}
	target, err := m.Mount("/", rpc.AuthNull)
	if err != nil {
		client.Close()
		return nil, err
	}
	t.Cleanup(func() { client.Close() })
	return target, nil
}

// An open with O_CREAT of a file that exists, by a client without it cached,
// is an UNCHECKED create: it must not empty the file.
func TestCreateOfExistingFileKeepsIt(t *testing.T) {
	target, backend := mountTest(t)
	content := "precious content"
	if _, err := backend.Put(t.Context(), "data", "keep.txt", strings.NewReader(content), int64(len(content)), "", nil); err != nil {
		t.Fatal(err)
	}

	if _, err := target.Create("data/keep.txt", 0644); err != nil {
		t.Fatal(err)
	}

	f, err := target.Open("data/keep.txt")
	if err != nil {
		t.Fatal(err)
	}
	got, _ := io.ReadAll(f)
	if string(got) != content {
		t.Fatalf("after an unchecked create: %q, want %q", got, content)
	}
}

// Writing through the protocol, and reading back, end to end.
func TestProtocolWriteRead(t *testing.T) {
	target, _ := mountTest(t)
	f, err := target.OpenFile("data/new.txt", 0644)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.Write([]byte("written over NFS")); err != nil {
		t.Fatal(err)
	}
	f.Close()
	r, err := target.Open("data/new.txt")
	if err != nil {
		t.Fatal(err)
	}
	if got, _ := io.ReadAll(r); string(got) != "written over NFS" {
		t.Fatalf("read back %q", got)
	}
}

// File storage has no hard links: clients are told so, and a LINK is
// refused as not supported, not as an error of the file or the server.
func TestHardLinksNotSupported(t *testing.T) {
	target, _ := mountTest(t)
	f, err := target.OpenFile("data/source", 0644)
	if err != nil {
		t.Fatal(err)
	}
	f.Close()
	_, source, err := target.Lookup("data/source")
	if err != nil {
		t.Fatal(err)
	}
	_, dir, err := target.Lookup("data")
	if err != nil {
		t.Fatal(err)
	}
	info, err := target.FSInfo()
	if err != nil {
		t.Fatal(err)
	}
	if info.Properties&nfs.FSInfoPropertyLink != 0 {
		t.Error("FSINFO says hard links work")
	}

	r, err := target.Call(&struct {
		rpc.Header
		File, Dir []byte
		Name      string
	}{rpc.Header{Rpcvers: 2, Vers: nfsc.Nfs3Vers, Prog: nfsc.Nfs3Prog, Proc: uint32(nfs.NFSProcedureLink), Cred: rpc.AuthNull, Verf: rpc.AuthNull}, source, dir, "alias"})
	if err != nil {
		t.Fatal(err)
	}
	var reply struct {
		Status nfs.NFSStatus
		File   nfsc.PostOpAttr
		Dir    nfsc.WccData
	}
	if err := xdr.Read(r, &reply); err != nil {
		t.Fatalf("LINK's reply cannot be read: %v", err)
	}
	if reply.Status != nfs.NFSStatusNotSupp {
		t.Errorf("LINK answered %d, want NOTSUPP", reply.Status)
	}
	if rest, _ := io.ReadAll(r); len(rest) != 0 {
		t.Errorf("%d bytes after LINK's reply", len(rest))
	}
}

// An NFSv3 READ is answered with at most the 1MB FSINFO offers, however much
// it asks for: a client asking for more, and slow to take the replies, had
// the server hold 16MB for each. It says where the file ends only when it
// gets there, so a client reading on has the whole file.
func TestReadCapped(t *testing.T) {
	target, backend := mountTest(t)
	content := make([]byte, 2<<20+1234)
	for i := range content {
		content[i] = byte(i * 7 >> 3)
	}
	if _, err := backend.Put(t.Context(), "data", "big", bytes.NewReader(content), int64(len(content)), "", nil); err != nil {
		t.Fatal(err)
	}
	_, fh, err := target.Lookup("data/big")
	if err != nil {
		t.Fatal(err)
	}
	info, err := target.FSInfo()
	if err != nil {
		t.Fatal(err)
	}

	read := func(off int, count uint32) ([]byte, bool) {
		t.Helper()
		r, err := target.Call(&struct {
			rpc.Header
			File   []byte
			Offset uint64
			Count  uint32
		}{rpc.Header{Rpcvers: 2, Vers: nfsc.Nfs3Vers, Prog: nfsc.Nfs3Prog, Proc: uint32(nfs.NFSProcedureRead), Cred: rpc.AuthNull, Verf: rpc.AuthNull}, fh, uint64(off), count})
		if err != nil {
			t.Fatal(err)
		}
		var reply struct {
			Status nfs.NFSStatus
			Attr   nfsc.PostOpAttr
			Count  uint32
			EOF    uint32
			Data   []byte
		}
		if err := xdr.Read(r, &reply); err != nil {
			t.Fatal(err)
		}
		if reply.Status != nfs.NFSStatusOk || int(reply.Count) != len(reply.Data) {
			t.Fatalf("READ at %d answered %d, count %d with %d bytes", off, reply.Status, reply.Count, len(reply.Data))
		}
		return reply.Data, reply.EOF != 0
	}

	var got []byte
	for eof := false; !eof; {
		var data []byte
		data, eof = read(len(got), 16<<20)
		if len(data) > int(info.RTMax) || len(data) == 0 {
			t.Fatalf("a READ of 16MB at %d was answered with %d bytes, FSINFO offers %d", len(got), len(data), info.RTMax)
		}
		got = append(got, data...)
		if eof != (len(got) == len(content)) {
			t.Fatalf("end of file %v after %d bytes of %d", eof, len(got), len(content))
		}
	}
	if !bytes.Equal(got, content) {
		t.Fatal("reading on did not give the file")
	}
	// Short reads, in the middle and at the end.
	if data, eof := read(100, 10); eof || !bytes.Equal(data, content[100:110]) {
		t.Errorf("a short read: %d bytes, end of file %v", len(data), eof)
	}
	if data, eof := read(len(content)-10, 10); !eof || !bytes.Equal(data, content[len(content)-10:]) {
		t.Errorf("a short read of the end: %d bytes, end of file %v", len(data), eof)
	}
}

// showmount -e, which needs no credentials, is told the root alone: never
// the names of the user's buckets.
func TestExportsNameNoBuckets(t *testing.T) {
	target, _ := mountTest(t)
	call := func(proc uint32) []byte {
		t.Helper()
		r, err := target.Call(&rpc.Header{Rpcvers: 2, Prog: nfsc.MountProg, Vers: nfsc.MountVers, Proc: proc, Cred: rpc.AuthNull, Verf: rpc.AuthNull})
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(r)
		return b
	}
	// One export, "/" (its length, then padded to 4 bytes), with no groups.
	want := "\x00\x00\x00\x01" + "\x00\x00\x00\x01/\x00\x00\x00" + "\x00\x00\x00\x00" + "\x00\x00\x00\x00"
	if got := call(uint32(nfs.MountProcExport)); string(got) != want {
		t.Errorf("EXPORT answered %q, want / alone", got)
	}
	if got := call(uint32(nfs.MountProcUmntAll)); len(got) != 0 {
		t.Errorf("UMNTALL answered %q", got)
	}
}
