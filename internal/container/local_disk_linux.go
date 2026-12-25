package container

import (
	"os"
	"slices"
	"strings"

	"golang.org/x/sys/unix"
)

// localDisks are the file systems only one machine uses. Any other may be
// shared: NFS, SMB, Ceph, 9p, virtiofs, GFS2, OCFS2, and FUSE, which can be
// anything.
var localDisks = []int64{
	unix.EXT4_SUPER_MAGIC, // ext2 and ext3 too
	unix.XFS_SUPER_MAGIC,
	unix.BTRFS_SUPER_MAGIC,
	unix.F2FS_SUPER_MAGIC,
	unix.TMPFS_MAGIC,
	unix.OVERLAYFS_SUPER_MAGIC,
	0x2fc12fc1, // ZFS
	0xca451a4e, // bcachefs
}

func localDisk(path string) (bool, error) {
	var stat unix.Statfs_t
	if err := unix.Statfs(path, &stat); err != nil {
		return false, err
	}
	return localKind(int64(stat.Type)), nil
}

// localKind takes the type as the kernel gives it, which on 32-bit systems is
// signed.
func localKind(kind int64) bool {
	return slices.Contains(localDisks, kind&0xffffffff)
}

func mountPoints() ([]string, error) {
	data, err := os.ReadFile("/proc/self/mountinfo")
	if err != nil {
		return nil, err
	}
	return parseMountPoints(string(data)), nil
}

// parseMountPoints returns the fifth field of each line of a mountinfo file.
func parseMountPoints(mountinfo string) (points []string) {
	unescape := strings.NewReplacer(`\040`, " ", `\011`, "\t", `\012`, "\n", `\134`, `\`)
	for line := range strings.Lines(mountinfo) {
		if fields := strings.Fields(line); len(fields) > 4 {
			points = append(points, unescape.Replace(fields[4]))
		}
	}
	return points
}
