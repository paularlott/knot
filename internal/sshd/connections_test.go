package sshd

import (
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"fmt"
	"net"
	"net/http"
	"testing"
	"time"

	gossh "golang.org/x/crypto/ssh"
)

// A connection closes once its key is no longer authorized, and others stay,
// as they do while a person's keys can't be downloaded.
func TestRemovedKeyClosesConnections(t *testing.T) {
	prev := http.DefaultTransport
	http.DefaultTransport = roundTrip(func(*http.Request) (*http.Response, error) { return nil, errors.New("no route to host") })
	t.Cleanup(func() {
		http.DefaultTransport = prev
		UpdateAuthorizedKeys(nil, nil)
	})

	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := l.Addr().(*net.TCPAddr).Port
	l.Close()
	ListenAndServe(port, "")

	newKey := func() (gossh.Signer, string) {
		_, private, err := ed25519.GenerateKey(rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		signer, err := gossh.NewSignerFromKey(private)
		if err != nil {
			t.Fatal(err)
		}
		return signer, string(gossh.MarshalAuthorizedKey(signer.PublicKey()))
	}
	dial := func(signers ...gossh.Signer) (closed chan struct{}, err error) {
		var client *gossh.Client
		for range 100 { // the server may not be listening yet
			client, err = gossh.Dial("tcp", fmt.Sprintf("127.0.0.1:%d", port), &gossh.ClientConfig{
				User: "u", Auth: []gossh.AuthMethod{gossh.PublicKeys(signers...)}, HostKeyCallback: gossh.InsecureIgnoreHostKey(), Timeout: 5 * time.Second,
			})
			var refused *net.OpError
			if !errors.As(err, &refused) {
				break
			}
			time.Sleep(20 * time.Millisecond)
		}
		if err != nil {
			return nil, err
		}
		t.Cleanup(func() { client.Close() })
		closed = make(chan struct{})
		go func() {
			client.Wait()
			close(closed)
		}()
		return closed, nil
	}
	isClosed := func(c chan struct{}, wait time.Duration) bool {
		select {
		case <-c:
			return true
		case <-time.After(wait):
			return false
		}
	}

	owner, ownerKey := newKey()
	ann, annKey := newKey()
	unknown, _ := newKey()
	UpdateAuthorizedKeys([]string{ownerKey, annKey}, nil)
	ownerConn, err := dial(owner)
	if err != nil {
		t.Fatal(err)
	}
	annConn, err := dial(unknown, ann)
	if err != nil {
		t.Fatal(err)
	}

	UpdateAuthorizedKeys([]string{ownerKey}, []string{"unreachable"})
	if isClosed(annConn, 100*time.Millisecond) {
		t.Error("closed though its key may be one that couldn't be downloaded")
	}
	UpdateAuthorizedKeys([]string{ownerKey}, nil)
	if !isClosed(annConn, 3*time.Second) {
		t.Error("still open after its key was removed")
	}
	if isClosed(ownerConn, 100*time.Millisecond) {
		t.Error("the connection of a key still authorized was closed")
	}
	if _, err := dial(ann); err == nil {
		t.Error("the removed key signs in again")
	}
}
