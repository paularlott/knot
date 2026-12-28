package nfsserver

import (
	"encoding/binary"

	"github.com/paularlott/knot/internal/log"
	nfs "github.com/willscott/go-nfs"
)

// onlyOwner is the nfs.Server.Authorize that lets in requests made as uid or
// root, by the user id in their AUTH_SYS credential. The client vouches for
// that: it keeps out the other users of a machine whose own NFS client makes
// the requests, not a program that makes them itself.
func onlyOwner(uid uint32) func(flavor uint32, body []byte) bool {
	return func(flavor uint32, body []byte) bool {
		if nfs.AuthFlavor(flavor) == nfs.AuthFlavorUnix {
			if got, ok := authSysUid(body); ok {
				if got == uid || got == 0 {
					return true
				}
				log.WithGroup("nfs").Debug("refused request from another user", "uid", got)
				return false
			}
		}
		log.WithGroup("nfs").Debug("refused request that doesn't say which user it is from", "flavor", flavor)
		return false
	}
}

const (
	maxMachineName = 255 // RFC 5531 appendix A
	maxGids        = 16
)

// authSysUid reads the user id from the body of an AUTH_SYS credential: a
// stamp, the client's name, the user id, the group id and more group ids. It
// is not ok unless the body is exactly that.
func authSysUid(body []byte) (uid uint32, ok bool) {
	word := func() (n uint32) {
		if len(body) < 4 {
			ok = false
			return 0
		}
		n = binary.BigEndian.Uint32(body)
		body = body[4:]
		return n
	}
	ok = true
	word() // stamp
	name := word()
	padded := (int64(name) + 3) &^ 3
	if !ok || name > maxMachineName || padded > int64(len(body)) {
		return 0, false
	}
	body = body[padded:]
	uid = word()
	word() // gid
	gids := word()
	if !ok || gids > maxGids || len(body) != int(gids)*4 {
		return 0, false
	}
	return uid, true
}
