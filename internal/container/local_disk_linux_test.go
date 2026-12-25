package container

import (
	"slices"
	"testing"

	"golang.org/x/sys/unix"
)

func TestLocalKind(t *testing.T) {
	for name, kind := range map[string]int64{
		"ext4": 0xef53, "xfs": 0x58465342, "btrfs": 0x9123683e, "zfs": 0x2fc12fc1, "f2fs": 0xf2f52010, "bcachefs": 0xca451a4e, "tmpfs": 0x01021994, "overlay": 0x794c7630,
	} {
		if !localKind(kind) || !localKind(int64(int32(uint32(kind)))) {
			t.Errorf("%s isn't local", name)
		}
	}
	for name, kind := range map[string]int64{
		"nfs": unix.NFS_SUPER_MAGIC, "smb": unix.SMB_SUPER_MAGIC, "smb2": 0xfe534d42, "cifs": 0xff534d42, "fuse": unix.FUSE_SUPER_MAGIC, "ceph": unix.CEPH_SUPER_MAGIC,
		"9p": unix.V9FS_MAGIC, "gfs2": 0x01161970, "ocfs2": unix.OCFS2_SUPER_MAGIC, "lustre": 0x0bd00bd0, "gpfs": 0x47504653, "unknown": 0x12345678, "none": 0,
	} {
		if localKind(kind) || localKind(int64(int32(uint32(kind)))) {
			t.Errorf("%s is local", name)
		}
	}
}

func TestParseMountPoints(t *testing.T) {
	got := parseMountPoints("22 1 8:1 / / rw - ext4 /dev/sda1 rw\n" +
		"40 22 0:35 / /srv/my\\040data\\134x rw,relatime shared:1 - nfs4 host:/x rw\n" +
		"41 22 8:1 /home /srv/bind rw - ext4 /dev/sda1 rw\n\nshort line\n")
	if want := []string{"/", `/srv/my data\x`, "/srv/bind"}; !slices.Equal(got, want) {
		t.Errorf("got %q, want %q", got, want)
	}
}
