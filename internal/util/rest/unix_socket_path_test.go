package rest

import "testing"

func TestIsUnixSocketHost(t *testing.T) {
	cases := map[string]bool{
		"":                            true, // the default socket
		"unix:///var/run/docker.sock": true,
		"unix:///run/user/1000/podman/podman.sock": true,
		"tcp://10.0.0.5:2375":                      false,
		"http://docker:2375":                       false,
		"https://docker:2376":                      false,
	}
	for host, want := range cases {
		if got := IsUnixSocketHost(host); got != want {
			t.Errorf("%q: got %v, want %v", host, got, want)
		}
	}
}

func TestUnixSocketPath(t *testing.T) {
	c, err := NewUnixSocketClient("unix:///tmp/knot-test.sock")
	if err != nil {
		t.Fatal(err)
	}
	if c.UnixSocketPath() != "/tmp/knot-test.sock" {
		t.Fatalf("path %q", c.UnixSocketPath())
	}
	c, err = NewUnixSocketClient("tcp://127.0.0.1:2375")
	if err != nil {
		t.Fatal(err)
	}
	if c.UnixSocketPath() != "" {
		t.Fatalf("tcp client has a socket path %q", c.UnixSocketPath())
	}
}
