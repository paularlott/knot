package container

import (
	"slices"

	"golang.org/x/sys/unix"
)

func localDisk(path string) (bool, error) {
	var stat unix.Statfs_t
	if err := unix.Statfs(path, &stat); err != nil {
		return false, err
	}
	return localKind(unix.ByteSliceToString(stat.Fstypename[:]), stat.Flags), nil
}

// localKind goes by the type as well as the flag, which FUSE can set.
func localKind(kind string, flags uint32) bool {
	return flags&unix.MNT_LOCAL != 0 && slices.Contains([]string{"apfs", "hfs"}, kind)
}

func mountPoints() ([]string, error) {
	count, err := unix.Getfsstat(nil, unix.MNT_NOWAIT)
	if err != nil {
		return nil, err
	}
	stats := make([]unix.Statfs_t, count+16)
	if count, err = unix.Getfsstat(stats, unix.MNT_NOWAIT); err != nil {
		return nil, err
	}
	var points []string
	for _, stat := range stats[:count] {
		points = append(points, unix.ByteSliceToString(stat.Mntonname[:]))
	}
	return points, nil
}
