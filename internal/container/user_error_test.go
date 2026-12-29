package container

import (
	"errors"
	"fmt"
	"net/url"
	"testing"
)

func TestUserError(t *testing.T) {
	const signed = "https://bob:pw@images.example.com/a/b.qcow2?X-Signature=abc&key=def"
	command := &CommandError{Name: "virt-install", Args: []string{"--disk", "path=/secret/disk"}, Err: errors.New("exit status 1"), Output: "ERROR no network 'x'"}
	silent := &CommandError{Name: "virsh", Args: []string{"start", "vm"}, Err: errors.New("exit status 1")}

	for _, tc := range []struct {
		err  error
		env  []string
		want string
	}{
		{fmt.Errorf("creating disk overlay: %w", command), nil, "creating disk overlay: virt-install: ERROR no network 'x'"},
		{silent, nil, "virsh: exit status 1"},
		{fmt.Errorf("downloading %s: unexpected status 403", signed), nil, "downloading https://images.example.com/a/b.qcow2: unexpected status 403"},
		{fmt.Errorf("downloading %s: %w", signed, &url.Error{Op: "Get", URL: signed, Err: errors.New("no route")}), nil,
			`downloading https://images.example.com/a/b.qcow2: Get "https://images.example.com/a/b.qcow2": no route`},
		{errors.New(`{"message":"Get \"https://r.example.com/v2/?account=bob\": denied"}`), nil, `{"message":"Get \"https://r.example.com/v2/\": denied"}`},
		{errors.New("mount :/x:/y, data: addr=10.0.0.1,username=bob,password=pw: refused"), nil, "mount :/x:/y, data: addr=10.0.0.1,username=***,password=*** refused"},
		{errors.New("bad value 'A=1' and token-longer, token-long, 1"), []string{"A=1", "B=token-long", "C=token-longer"}, "bad value 'A=***' and ***, ***, 1"},
		{errors.New("no space left on device"), nil, "no space left on device"},
	} {
		if got := UserError(tc.err, tc.env...); got != tc.want {
			t.Errorf("got  %s\nwant %s", got, tc.want)
		}
	}
}
