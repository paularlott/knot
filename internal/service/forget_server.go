package service

import "errors"

// LostServer is a server that a zone still counts, though it has been offline for so long
// that it is not in the list of nodes any more.
type LostServer struct {
	Id       string
	Hostname string // empty when it was gone before this server started
}

// Why Transport.ForgetServer refuses.
var (
	ErrServerUnknown    = errors.New("no such server in the cluster")
	ErrServerNotOffline = errors.New("only a server that is offline can be forgotten, its state must be Dead")
)
