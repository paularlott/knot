package command_files

import (
	"context"
	"fmt"
	"strings"

	"github.com/paularlott/cli"
	"github.com/paularlott/knot/apiclient"
	"github.com/paularlott/knot/internal/util"
)

var snapshotCmd = &cli.Command{
	Name:  "snapshot",
	Usage: "Take, list, restore and delete snapshots of a folder or bucket",
	Description: `Take a snapshot of a bucket folder and everything below it, as it is at one moment: however much is being written to it, the snapshot holds every file as it was when it was taken, never some files older or newer than the rest.

knot file snapshot b1:src/

The whole bucket: knot file snapshot b1:

Snapshots are kept in the bucket's .snapshots folder, which is read-only: files can be copied out of it. List them with knot file snapshot list, and restore or delete one by its id, as the list gives it, with knot file snapshot restore and knot file snapshot delete.

Give a new folder, in the same bucket or another, to copy the folder there instead, as at one moment:

knot file snapshot b1:src/ b1:releases/2026-11-06/

No content is transferred, but the files count towards the bucket owner's storage, as copies do. A new folder must not already exist. The files appear over a moment; the snapshot is complete once its manifest, ` + "`.knot-snapshot.json`" + `, is there. A snapshot takes what the server holds: files still being saved, from a mount or a sync, are not in it until they have been saved.`,
	Arguments: []cli.Argument{
		&cli.StringArg{Name: "folder", Usage: "The folder to snapshot, as bucket:path (bucket: for the whole bucket)", Required: true},
		&cli.StringArg{Name: "new-folder", Usage: "A folder to make instead, as bucket:path", Required: false},
	},
	MaxArgs:  cli.NoArgs,
	Commands: []*cli.Command{snapshotListCmd, snapshotRestoreCmd, snapshotDeleteCmd},
	Run: func(ctx context.Context, cmd *cli.Command) error {
		client, err := getClient(cmd)
		if err != nil {
			return err
		}
		if cmd.GetStringArg("new-folder") == "" {
			return runTakeSnapshot(ctx, client, cmd.GetStringArg("folder"))
		}
		return runSnapshot(ctx, client, cmd.GetStringArg("folder"), cmd.GetStringArg("new-folder"))
	},
}

var snapshotListCmd = &cli.Command{
	Name:        "list",
	Aliases:     []string{"ls"},
	Usage:       "List the snapshots of a bucket or folder",
	Description: "List the snapshots of a folder and those below it, newest first: knot file snapshot list bucket:path. bucket: lists all of them.",
	Arguments: []cli.Argument{
		&cli.StringArg{Name: "folder", Usage: "bucket:path", Required: true},
	},
	Flags:   []cli.Flag{jsonFlag},
	MaxArgs: cli.NoArgs,
	Run: func(ctx context.Context, cmd *cli.Command) error {
		client, err := getClient(cmd)
		if err != nil {
			return err
		}
		return runListSnapshots(ctx, client, cmd.GetStringArg("folder"), cmd.GetBool("json"))
	},
}

func runListSnapshots(ctx context.Context, client *apiclient.ApiClient, folder string, asJSON bool) error {
	loc, list, err := listSnapshots(ctx, client, folder)
	if err != nil {
		return namedError(folder, err)
	}
	if asJSON {
		return printJSON(list)
	}
	if len(list) == 0 {
		fmt.Println("No snapshots found")
		return nil
	}
	table := [][]string{{"SNAPSHOT", "TAKEN", "BY", "FILES", "SIZE"}}
	for _, s := range list {
		by, files, size := s.Kind, fmt.Sprint(s.Files), formatBytes(s.Bytes)
		if s.TakenBy != "" {
			by = s.TakenBy
			if s.Kind == "restore" {
				by += " (before a restore)"
			}
		}
		if !s.Complete {
			files, size = "incomplete", ""
		}
		table = append(table, []string{remoteName(loc.bucket, s.Id), s.TakenAt.Local().Format("2006-01-02 15:04:05"), by, files, size})
	}
	util.PrintTable(table)
	return nil
}

var snapshotRestoreCmd = &cli.Command{
	Name:        "restore",
	Usage:       "Make a folder what it was when a snapshot was taken",
	Description: `Make the folder a snapshot is of, or the whole bucket, exactly what it was when the snapshot was taken: knot file snapshot restore bucket:id. Files added since are removed. A snapshot of the folder as it is now is taken first, so a restore can be undone by restoring that.`,
	Arguments: []cli.Argument{
		&cli.StringArg{Name: "snapshot", Usage: "bucket:id, as knot file snapshot list gives it", Required: true},
	},
	MaxArgs: cli.NoArgs,
	Run: func(ctx context.Context, cmd *cli.Command) error {
		client, err := getClient(cmd)
		if err != nil {
			return err
		}
		return runRestoreSnapshot(ctx, client, cmd.GetStringArg("snapshot"))
	},
}

var snapshotDeleteCmd = &cli.Command{
	Name:        "delete",
	Aliases:     []string{"rm"},
	Usage:       "Delete a snapshot",
	Description: "Delete a snapshot: knot file snapshot delete bucket:id. Only the bucket's owner and file storage managers may. To delete all of a bucket's or folder's: knot file rm -r bucket:.snapshots or bucket:.snapshots/path.",
	Arguments: []cli.Argument{
		&cli.StringArg{Name: "snapshot", Usage: "bucket:id, as knot file snapshot list gives it", Required: true},
	},
	MaxArgs: cli.NoArgs,
	Run: func(ctx context.Context, cmd *cli.Command) error {
		client, err := getClient(cmd)
		if err != nil {
			return err
		}
		return runDeleteSnapshot(ctx, client, cmd.GetStringArg("snapshot"))
	},
}

func runTakeSnapshot(ctx context.Context, client *apiclient.ApiClient, from string) error {
	src, err := requireRemote(from)
	if err != nil {
		return err
	}
	if hasGlob(src.key) {
		return fmt.Errorf("%s: a snapshot is of one folder, not a pattern", from)
	}
	snap, err := client.TakeFileSnapshot(ctx, src.bucket, src.key)
	if err != nil {
		return fmt.Errorf("snapshot of %s: %w", from, apiError(err))
	}
	fmt.Printf("%s -> %s: %d files in %d folders (%s), as at %s\n", from, remoteName(src.bucket, snap.Id), snap.Files, snap.Folders, formatBytes(snap.Bytes), snap.TakenAt.Local().Format("2006-01-02 15:04:05"))
	return nil
}

func listSnapshots(ctx context.Context, client *apiclient.ApiClient, folder string) (location, []apiclient.FileManagedSnapshot, error) {
	loc, err := requireRemote(folder)
	if err != nil {
		return loc, nil, err
	}
	all := []apiclient.FileManagedSnapshot{}
	for after := ""; ; {
		list, err := client.ListFileSnapshots(ctx, loc.bucket, loc.key, after, 1000)
		if err != nil {
			return loc, nil, apiError(err)
		}
		all = append(all, list.Snapshots...)
		if after = list.Next; after == "" {
			return loc, all, nil
		}
	}
}

// snapshotArg reads a snapshot written bucket:id, or as the folder it is in.
func snapshotArg(arg string) (location, error) {
	loc, err := requireRemote(arg)
	if err != nil {
		return loc, err
	}
	loc.key = strings.Trim(strings.TrimPrefix(loc.key, apiclient.FileSnapshotsFolder), "/")
	if loc.key == "" {
		return loc, fmt.Errorf("%s: give the snapshot's id, as knot file snapshot list %s: shows it", arg, loc.bucket)
	}
	return loc, nil
}

func runRestoreSnapshot(ctx context.Context, client *apiclient.ApiClient, arg string) error {
	loc, err := snapshotArg(arg)
	if err != nil {
		return err
	}
	res, err := client.RestoreFileSnapshot(ctx, loc.bucket, loc.key)
	if err != nil {
		return fmt.Errorf("%s: %w", loc, apiError(err))
	}
	fmt.Printf("restored %s from %s: %d files written, %d removed\n", remoteName(loc.bucket, res.Snapshot.Path), loc, res.Written, res.Removed)
	if res.Kept > 0 {
		fmt.Printf("%d files changed by others meanwhile were left as they are\n", res.Kept)
	}
	if res.Before != nil {
		fmt.Printf("as it was before: %s\n", remoteName(loc.bucket, res.Before.Id))
	}
	return nil
}

func runDeleteSnapshot(ctx context.Context, client *apiclient.ApiClient, arg string) error {
	loc, err := snapshotArg(arg)
	if err != nil {
		return err
	}
	if err := client.DeleteFileSnapshot(ctx, loc.bucket, loc.key); err != nil {
		return fmt.Errorf("%s: %w", loc, apiError(err))
	}
	fmt.Printf("deleted snapshot %s\n", loc)
	return nil
}

func runSnapshot(ctx context.Context, client *apiclient.ApiClient, from, to string) error {
	src, err := requireRemote(from)
	if err != nil {
		return err
	}
	dst, err := requireRemote(to)
	if err != nil {
		return err
	}
	if hasGlob(src.key) {
		return fmt.Errorf("%s: a snapshot is of one folder, not a pattern", from)
	}
	if strings.Trim(dst.key, "/") == "" {
		return fmt.Errorf("%s: give the new folder to make, e.g. %s:snapshots/today/", to, dst.bucket)
	}

	snap, err := client.SnapshotFileFolder(ctx, apiclient.FileSnapshotRequest{
		SourceBucket: src.bucket,
		Source:       src.key,
		DestBucket:   dst.bucket,
		Dest:         dst.key,
	})
	if err != nil {
		// Reading a bucket is the least one that can be seen allows, so a
		// refusal is the new folder's.
		return copyError(from, to, err)
	}
	newFolder := remoteName(dst.bucket, strings.TrimSuffix(snap.Manifest, ".knot-snapshot.json"))
	fmt.Printf("%s -> %s: %d files in %d folders (%s), as at %s\n", from, newFolder, snap.Files, snap.Folders, formatBytes(snap.Bytes), snap.TakenAt.Local().Format("2006-01-02 15:04:05"))
	return nil
}
