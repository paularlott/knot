package container

import "testing"

func TestVolumeTargetAndMountCovers(t *testing.T) {
	for v, want := range map[string]string{"a:/b/": "/b", "/c": "/c", "/h:/d//e:ro": "/d/e"} {
		if got := VolumeTarget(v); got != want {
			t.Errorf("VolumeTarget(%q) = %q, want %q", v, got, want)
		}
	}
	for _, tc := range []struct {
		target, p string
		want      bool
	}{
		{"/usr/local/bin/knot", "/usr/local/bin/knot", true},
		{"/usr/local/bin", "/usr/local/bin/knot", true},
		{"/usr/", "/usr/local/bin/knot", true},
		{"/", "/etc/resolv.conf", true},
		{"/usr/local/bi", "/usr/local/bin/knot", false},
		{"/usr/local/bin/knot/x", "/usr/local/bin/knot", false},
		{"/etc/app", "/etc/resolv.conf", false},
	} {
		if got := MountCovers(tc.target, tc.p); got != tc.want {
			t.Errorf("MountCovers(%q, %q) = %v", tc.target, tc.p, got)
		}
	}
}
