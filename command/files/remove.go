package command_files

import (
	"context"
	"fmt"
	"regexp"
	"strings"

	"github.com/paularlott/knot/apiclient"
)

// snapshotNameRe is the name of a snapshot's own folder, as the server makes
// them: the first in a key below .snapshots/ ends the snapshot's id.
var snapshotNameRe = regexp.MustCompile(`^\d{4}-\d{2}-\d{2}T\d{6}Z-[usr][0-9a-f]{6}$`)

// snapshotOf returns the id of the snapshot a key is of, "" if none, and
// whether the key is one below the snapshot's folder rather than that folder.
func snapshotOf(key string) (id string, inside bool) {
	rest, ok := strings.CutPrefix(key, apiclient.FileSnapshotsFolder)
	if !ok {
		return "", false
	}
	segs := strings.Split(rest, "/")
	for i, s := range segs {
		if snapshotNameRe.MatchString(s) {
			return strings.Join(segs[:i+1], "/"), i < len(segs)-1
		}
	}
	return "", false
}

// runRemove deletes the files, and snapshots, that paths name.
func runRemove(ctx context.Context, client *apiclient.ApiClient, args []string, recursive bool) error {
	// Find everything first, so a path that matches nothing deletes nothing.
	var snaps []location
	var files []source
	for _, arg := range args {
		loc, err := requireRemote(arg)
		if err != nil {
			return err
		}
		var s []location
		var f []source
		if apiclient.InFileSnapshots(loc.key) {
			s, f, err = snapshotSources(ctx, client, loc, recursive)
		} else {
			f, _, err = remoteSources(ctx, client, loc, recursive, true)
		}
		if err != nil {
			return namedError(loc.String(), err)
		}
		snaps, files = append(snaps, s...), append(files, f...)
	}

	// Snapshots go first: not everyone who can delete files can delete them.
	snapCount := 0
	for _, s := range snaps {
		err := client.DeleteFileSnapshot(ctx, s.bucket, s.key)
		if apiclient.IsNotFound(err) {
			continue // gone since it was listed
		}
		if err != nil {
			return fmt.Errorf("snapshot %s: %w", s, apiError(err))
		}
		fmt.Printf("deleted snapshot %s\n", s)
		snapCount++
	}
	count := 0
	for _, f := range files {
		if err := client.DeleteFileObject(ctx, f.bucket, f.key); err != nil {
			if apiclient.InFileSnapshots(f.key) && apiclient.IsNotFound(err) {
				continue
			}
			return fmt.Errorf("%s: %w", f, apiError(err))
		}
		fmt.Printf("deleted %s\n", f)
		if !strings.HasSuffix(f.key, "/") {
			count++
		}
	}
	switch {
	case len(snaps) > 0 && len(files) > 0:
		fmt.Printf("%s and %s deleted\n", counted(snapCount, "snapshot"), counted(count, "file"))
	case len(snaps) > 1:
		fmt.Printf("%s deleted\n", counted(snapCount, "snapshot"))
	case len(files) > 1:
		fmt.Printf("%d files deleted\n", count)
	}
	return nil
}

func counted(n int, what string) string {
	if n != 1 {
		what += "s"
	}
	return fmt.Sprintf("%d %s", n, what)
}

// snapshotSources expands a path in a bucket's .snapshots folder, for a
// delete: into the snapshots below it, each deleted as a whole, and the files
// there from before the folder was set aside for them.
func snapshotSources(ctx context.Context, client *apiclient.ApiClient, loc location, recursive bool) (snaps []location, files []source, err error) {
	id, inside := snapshotOf(strings.TrimSuffix(loc.key, "/"))
	if inside {
		return nil, nil, fmt.Errorf("%s is inside a snapshot, which can only be deleted whole: knot file snapshot delete %s", loc, remoteName(loc.bucket, id))
	}

	if hasGlob(loc.key) {
		files, _, err = remoteSources(ctx, client, loc, recursive, true)
		for _, f := range files {
			if id, inside := snapshotOf(f.key); inside {
				return nil, nil, fmt.Errorf("%s matches files inside snapshots, which can only be deleted whole: knot file snapshot delete %s", loc, remoteName(loc.bucket, id))
			}
		}
		return nil, files, err
	}

	info, err := statRemote(ctx, client, loc.bucket, loc.key)
	if err != nil {
		return nil, nil, err
	}
	if !info.folder || !recursive {
		// One file, or nothing that can be deleted.
		files, _, err = remoteSources(ctx, client, loc, recursive, true)
		return nil, files, err
	}

	if id != "" {
		return []location{{remote: true, bucket: loc.bucket, key: id}}, nil, nil
	}
	prefix := dirPrefix(loc.key)
	_, list, err := listSnapshots(ctx, client, remoteName(loc.bucket, strings.TrimPrefix(prefix, apiclient.FileSnapshotsFolder)))
	if err != nil {
		return nil, nil, err
	}
	for _, s := range list {
		snaps = append(snaps, location{remote: true, bucket: loc.bucket, key: s.Id})
	}

	for after := ""; ; {
		page, err := client.ListFileObjects(ctx, loc.bucket, prefix, "", after, 1000)
		if err != nil {
			return nil, nil, apiError(err)
		}
		for _, o := range page.Objects {
			if _, inside := snapshotOf(o.Key); !inside {
				files = append(files, remoteSource(loc.bucket, o, strings.TrimPrefix(o.Key, prefix)))
			}
		}
		if !page.IsTruncated {
			return snaps, files, nil
		}
		if page.Next == "" || page.Next <= after {
			return nil, nil, fmt.Errorf("listing %s did not advance", loc.bucket)
		}
		after = page.Next
		if id, inside := snapshotOf(after); inside {
			after = apiclient.FileSnapshotsFolder + id + "/\U0010FFFF" // past the rest of it
		}
	}
}
