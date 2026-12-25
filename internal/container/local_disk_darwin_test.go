package container

import (
	"testing"

	"golang.org/x/sys/unix"
)

func TestLocalKind(t *testing.T) {
	for _, test := range []struct {
		kind  string
		flags uint32
		want  bool
	}{
		{"apfs", unix.MNT_LOCAL, true}, {"hfs", unix.MNT_LOCAL, true},
		{"apfs", 0, false}, {"nfs", 0, false}, {"smbfs", 0, false}, {"macfuse", unix.MNT_LOCAL, false}, {"", unix.MNT_LOCAL, false},
	} {
		if got := localKind(test.kind, test.flags); got != test.want {
			t.Errorf("%s with %x: %v", test.kind, test.flags, got)
		}
	}
}
