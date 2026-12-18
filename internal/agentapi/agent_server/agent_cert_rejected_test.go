package agent_server

import (
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"errors"
	"net"
	"testing"
	"time"

	"github.com/paularlott/knot/internal/agentapi/msg"
	"github.com/paularlott/knot/internal/util/crypt"
)

// pinTo returns a client TLS config that accepts only the certificate whose
// public key hashes to fingerprint, as a space's agent does.
func pinTo(fingerprint string) *tls.Config {
	return &tls.Config{
		InsecureSkipVerify: true,
		VerifyPeerCertificate: func(raw [][]byte, _ [][]*x509.Certificate) error {
			for _, der := range raw {
				cert, err := x509.ParseCertificate(der)
				if err != nil {
					continue
				}
				spki, _ := x509.MarshalPKIXPublicKey(cert.PublicKey)
				sum := sha256.Sum256(spki)
				if hex.EncodeToString(sum[:]) == fingerprint {
					return nil
				}
			}
			return errors.New("server certificate does not match the pinned fingerprint")
		},
	}
}

// readRegisterWith serves the agent certificate of serverKey to a client
// pinned to clientKey's, and returns the server's error reading the
// register message.
func readRegisterWith(t *testing.T, serverKey, clientKey string) error {
	t.Helper()
	cert, err := crypt.AgentTLSCert(serverKey)
	if err != nil {
		t.Fatal(err)
	}
	fp, err := crypt.AgentTLSCertFingerprint(clientKey)
	if err != nil {
		t.Fatal(err)
	}
	srvRaw, cliRaw := net.Pipe()
	defer srvRaw.Close()
	defer cliRaw.Close()
	go func() {
		c := tls.Client(cliRaw, pinTo(fp))
		if c.Handshake() == nil {
			msg.WriteMessage(c, &msg.Register{SpaceId: "s"})
		}
		c.Close()
	}()
	srv := tls.Server(srvRaw, &tls.Config{Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS12})
	var reg msg.Register
	return msg.ReadMessageLimit(srv, &reg, 5*time.Second, msg.MaxPreAuthMessageSize)
}

func TestAgentRejectedCertificate(t *testing.T) {
	// Another server's encryption key: the agent refuses the certificate,
	// and the server recognises the refusal.
	err := readRegisterWith(t, "0123456789abcdef0123456789abcdef", "fedcba9876543210fedcba9876543210")
	if err == nil {
		t.Fatal("register read through a refused certificate")
	}
	if !agentRejectedCertificate(err) {
		t.Fatalf("refusal not recognised: %v", err)
	}

	// The same encryption key: the register message arrives.
	if err := readRegisterWith(t, "0123456789abcdef0123456789abcdef", "0123456789abcdef0123456789abcdef"); err != nil {
		t.Fatalf("same key: %v", err)
	}

	if agentRejectedCertificate(nil) || agentRejectedCertificate(errors.New("EOF")) {
		t.Fatal("unrelated error taken for a refused certificate")
	}
}
