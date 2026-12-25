package command_files

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/paularlott/cli"
	"github.com/paularlott/knot/apiclient"
	"github.com/paularlott/knot/command/cmdutil"
	"github.com/paularlott/knot/internal/log"
	"github.com/paularlott/knot/internal/util/dirwatch"
	"github.com/paularlott/knot/internal/util/excludes"
	"github.com/paularlott/logger"
)

var syncFlags = []cli.Flag{
	&cli.BoolFlag{Name: "delete", Usage: "Delete files at the destination that are not in the source; two ways, pass deletions on to the other side."},
	&cli.BoolFlag{Name: "dry-run", Aliases: []string{"n"}, Usage: "Show what would change without changing anything."},
	&cli.BoolFlag{Name: "watch", Aliases: []string{"w"}, Usage: "Keep running, syncing changes as they are made, until interrupted."},
	&cli.BoolFlag{Name: "two-way", Usage: "Sync both ways: changes on either side are made on the other."},
	&cli.StringSliceFlag{Name: "exclude", Aliases: []string{"x"}, Usage: "Leave out paths matching a pattern, such as node_modules/ or *.log (a trailing / matches folders only). Repeatable."},
	&cli.BoolFlag{Name: "no-default-excludes", Usage: "With --watch or --two-way, sync version control folders and editor scratch files too."},
	&cli.BoolFlag{Name: "allow-mass-delete", Usage: "Delete even when the other side is empty."},
	&cli.StringFlag{Name: "state-file", Usage: "Two ways, where to keep the sync's state (default: in the user's configuration directory)."},
	&cli.StringFlag{Name: "hash-file", Usage: "Where to keep the checksums of the local files between runs (default: in the user's configuration directory), such as ~/.notes-hashes beside ~/notes."},
}

var syncCmd = &cli.Command{
	Name:  "sync",
	Usage: "Make a bucket folder and a local directory, or two bucket folders, match",
	Description: `Copy only what differs from the source to the destination. Either side is a local directory or a bucket folder, bucket:folder (bucket: is a whole bucket), and the direction follows from which is which.

Upload: knot file sync ./site b1:site

Download: knot file sync b1:site ./site

Between buckets, on the server: knot file sync b1:site b2:backup (a snapshot's manifest is left out)

A whole bucket's snapshots, in its .snapshots folder, are left out, as is a local folder of that name at the top. A folder in .snapshots can be synced from, but not to or two ways.

Files are compared by size and SHA-256 checksum, so unchanged files are never transferred; modification times are kept. With --delete, files at the destination that are not in the source are removed. A file renamed or copied within a bucket is not sent again: its content is copied, or reused if the bucket held it until moments ago.

With --watch the sync keeps running and makes each change as it happens: local changes are seen as they are made, and the bucket's through the server's live updates.

With --two-way, between a directory and a bucket folder, changes on either side are made on the other: knot file sync --two-way --watch ./notes b1:notes. A file changed on both sides since they last matched is kept both ways, the local version renamed to name.conflict-<host>-<time>. Deletions pass to the other side only with --delete; without it a file deleted on one side is put back from the other. The state the two sides last agreed on is kept between runs, in the user's configuration directory or --state-file.

Continual and two-way syncs leave out version control folders (.git, .hg, .svn) and editor and system scratch files unless --no-default-excludes is given; --exclude adds more. A sync that starts with one side empty, as when a disk is not mounted, refuses to delete the other side's files unless --allow-mass-delete is given; with --watch it holds those deletions back until the files return, and does the same when the directory is unmounted or replaced as it runs. Deletions made while it watches are passed on, however many.

On a file system that ignores case, two bucket files whose names differ only in case cannot both be held: the second is skipped with a warning. The same goes for names that look the same but store their accents differently, on a file system that takes them for one, as macOS does.

The checksums of the local files are kept between runs, so unchanged files are not read again, in knot's sync folder in the user's configuration directory (~/.config/knot/sync on Linux, ~/Library/Application Support/knot/sync on macOS, %AppData%\knot\sync on Windows), or where --hash-file says. Checksums and states there unused for 90 days are removed; any of them can be deleted by hand when no sync is running. Files of 256 MiB or more are sent in parts, and an upload stopped part way carries on from the parts already sent when run again.`,
	Arguments: []cli.Argument{
		&cli.StringArg{Name: "source", Usage: "Local directory or bucket:folder", Required: true},
		&cli.StringArg{Name: "destination", Usage: "Local directory or bucket:folder", Required: true},
	},
	Flags:   syncFlags,
	MaxArgs: cli.NoArgs,
	Run: func(ctx context.Context, cmd *cli.Command) error {
		client, err := getClient(cmd)
		if err != nil {
			return err
		}
		return runSyncRequest(ctx, client, cmd.GetStringArg("source"), cmd.GetStringArg("destination"), syncRequest{
			del:               cmd.GetBool("delete"),
			dryRun:            cmd.GetBool("dry-run"),
			watch:             cmd.GetBool("watch"),
			twoWay:            cmd.GetBool("two-way"),
			excludes:          cmd.GetStringSlice("exclude"),
			noDefaultExcludes: cmd.GetBool("no-default-excludes"),
			allowMassDelete:   cmd.GetBool("allow-mass-delete"),
			statePath:         cmd.GetString("state-file"),
			hashPath:          cmd.GetString("hash-file"),
		})
	},
}

// syncRequest is what a sync was asked to do.
type syncRequest struct {
	del, dryRun, watch, twoWay bool
	excludes                   []string
	noDefaultExcludes          bool
	allowMassDelete            bool
	statePath                  string
	hashPath                   string
	follow                     eventFollower // the event stream; nil for the server's
	log                        logger.Logger // where the sync reports; the knot logger when nil
}

// runSync makes the destination match the source, in the direction the two
// paths imply.
func runSync(ctx context.Context, client *apiclient.ApiClient, srcArg, dstArg string, del, dryRun bool) error {
	return runSyncRequest(ctx, client, srcArg, dstArg, syncRequest{del: del, dryRun: dryRun})
}

func runSyncRequest(ctx context.Context, client *apiclient.ApiClient, srcArg, dstArg string, req syncRequest) error {
	src, err := parseLocation(srcArg)
	if err != nil {
		return err
	}
	dst, err := parseLocation(dstArg)
	if err != nil {
		return err
	}
	for _, l := range []location{src, dst} {
		if l.stdio {
			return fmt.Errorf("sync works on directories and folders, not stdin or stdout")
		}
		if l.remote && hasGlob(l.key) {
			return fmt.Errorf("sync takes a folder, not a pattern: %s", l)
		}
	}
	if req.dryRun && req.watch {
		return fmt.Errorf("--dry-run shows a single pass: it cannot be combined with --watch")
	}
	if req.statePath != "" && !req.twoWay {
		return fmt.Errorf("--state-file is for --two-way")
	}
	for _, p := range []*string{&req.statePath, &req.hashPath} {
		if *p == "" {
			continue
		}
		abs, err := filepath.Abs(expandHome(*p))
		if err != nil {
			return err
		}
		*p = abs
	}

	switch {
	case src.remote && dst.remote:
		if req.watch || req.twoWay {
			return fmt.Errorf("--watch and --two-way sync a local directory and a bucket folder, not two bucket folders")
		}
		return syncBuckets(ctx, client, src.bucket, dirPrefix(src.key), dst.bucket, dirPrefix(dst.key), req)
	case !src.remote && !dst.remote:
		return fmt.Errorf("%s and %s are both local: one side must be a bucket path, written bucket:folder", src, dst)
	}

	opt := syncOptions{
		mode:            modeUp,
		del:             req.del,
		dryRun:          req.dryRun,
		allowMassDelete: req.allowMassDelete,
		statePath:       req.statePath,
		hashCachePath:   req.hashPath,
		watching:        req.watch,
		log:             req.log,
	}
	local, remote := src, dst
	if src.remote {
		opt.mode, local, remote = modeDown, dst, src
	}
	if req.twoWay {
		opt.mode = modeTwoWay
	}
	opt.dir, err = filepath.Abs(local.raw)
	if err != nil {
		return err
	}
	opt.bucket, opt.prefix = remote.bucket, dirPrefix(remote.key)
	patterns := req.excludes
	if (req.watch || req.twoWay) && !req.noDefaultExcludes {
		patterns = append(append([]string{}, excludes.Defaults...), patterns...)
	}
	opt.excludes = excludes.Compile(patterns)

	return runEngine(ctx, client, opt, req.follow)
}

// runEngine runs a sync between a directory and a bucket folder: one pass,
// or, watching, a pass and then one for each change, from the start again
// when the directory is unmounted or replaced.
func runEngine(ctx context.Context, client *apiclient.ApiClient, opt syncOptions, follow eventFollower) error {
	for {
		err := runEngineOnce(ctx, client, opt, follow)
		if !opt.watching || !errors.Is(err, errRootChanged) {
			return err
		}
		opt.replaced = true
	}
}

func runEngineOnce(ctx context.Context, client *apiclient.ApiClient, opt syncOptions, follow eventFollower) error {
	s := newSyncer(client, opt)
	if err := s.prepare(ctx); err != nil {
		return err
	}
	// The change feed gives a cursor to follow the bucket by; a single pass
	// lists it, unless it has files held back.
	if err := s.loadRemote(ctx, opt.watching || len(s.holding)+len(s.there.holding) > 0); err != nil {
		return err
	}
	// A directory a dry run down would make does not exist yet.
	var w dirwatch.Watcher
	if _, err := os.Stat(s.opt.dir); err == nil {
		// Watching starts before the first look at the directory, so a
		// change made while that pass runs is not missed.
		if opt.watching && opt.mode != modeDown {
			if w, err = s.newDirWatcher(); err != nil {
				return fmt.Errorf("watch %s: %w", s.opt.dir, err)
			}
			w.Add(s.opt.dir)
		}
		if err := s.scanLocal(); err != nil {
			if w != nil {
				w.Close()
			}
			return err
		}
	} else if !os.IsNotExist(err) {
		return err
	}
	if !opt.watching && !opt.dryRun {
		if err := s.waitQuiet(ctx); err != nil {
			return err
		}
	}
	err := s.pass(ctx, nil)
	s.passed(s.report(), err)
	if !opt.watching {
		return err
	}
	if err != nil {
		s.log.WithError(err).Warn("sync pass incomplete")
	}
	if follow == nil {
		follow = client.FollowEvents
	}
	return s.watch(ctx, w, err, follow)
}

// syncUp and syncDown are single passes up and down.
func syncUp(ctx context.Context, client *apiclient.ApiClient, dir, bucket, prefix string, del, dryRun bool) error {
	return runEngine(ctx, client, syncOptions{mode: modeUp, dir: dir, bucket: bucket, prefix: prefix, del: del, dryRun: dryRun}, nil)
}

func syncDown(ctx context.Context, client *apiclient.ApiClient, bucket, prefix, dir string, del, dryRun bool) error {
	return runEngine(ctx, client, syncOptions{mode: modeDown, dir: dir, bucket: bucket, prefix: prefix, del: del, dryRun: dryRun}, nil)
}

// fileSHA256 returns the hex SHA-256 of a local file.
func fileSHA256(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

type syncCounts struct {
	copied, unchanged, deleted int
}

func (c syncCounts) report(l logger.Logger, dryRun bool) {
	msg := "synced"
	if dryRun {
		msg = "dry run: nothing changed"
	}
	l.Info(msg, "copied", c.copied, "unchanged", c.unchanged, "deleted", c.deleted)
}

// remoteIndex is the files and folder markers below prefix, by path, and how
// many are files, without those left out: the excluded, the folder's own
// marker and a snapshot's manifest, which is of that folder only.
func remoteIndex(ctx context.Context, client *apiclient.ApiClient, bucket, prefix string, excluded func(rel string, isDir bool) bool) (map[string]apiclient.FileObjectInfo, int, error) {
	objects, err := listFiles(ctx, client, bucket, prefix)
	if err != nil {
		return nil, 0, err
	}
	index := make(map[string]apiclient.FileObjectInfo, len(objects))
	files := 0
	for _, o := range objects {
		rel := strings.TrimPrefix(o.Key, prefix)
		if rel == "" || rel == snapshotManifest || excluded(strings.TrimSuffix(rel, "/"), isDirId(rel)) {
			continue
		}
		index[rel] = o
		if !isDirId(rel) {
			files++
		}
	}
	return index, files, nil
}

// sameMode reports whether two files keep the same mode, or both none.
func sameMode(a, b map[string]string) bool {
	ma, oka := apiclient.ParseFileMode(a)
	mb, okb := apiclient.ParseFileMode(b)
	return oka == okb && ma == mb
}

// syncBuckets makes one bucket folder match another on the server, copying
// only the files whose content differs, so no data is transferred.
func syncBuckets(ctx context.Context, client *apiclient.ApiClient, srcBucket, srcPrefix, dstBucket, dstPrefix string, req syncRequest) error {
	// The two may name one bucket in short and full form, so compare the
	// full names, and refuse a sync of a folder into itself or its own contents.
	sb, err := client.GetFileBucket(ctx, srcBucket)
	if err != nil {
		return namedError(remoteName(srcBucket, srcPrefix), apiError(err))
	}
	db, err := client.GetFileBucket(ctx, dstBucket)
	if err != nil {
		return namedError(remoteName(dstBucket, dstPrefix), apiError(err))
	}
	if err := checkNotSnapshots(dstBucket, dstPrefix); err != nil {
		return err
	}
	// A snapshot is no part of the whole bucket it is in.
	restoring := dstPrefix == "" && apiclient.InFileSnapshots(srcPrefix)
	if sb.Name == db.Name && !restoring && (strings.HasPrefix(srcPrefix, dstPrefix) || strings.HasPrefix(dstPrefix, srcPrefix)) {
		return fmt.Errorf("%s and %s overlap", remoteName(srcBucket, srcPrefix), remoteName(dstBucket, dstPrefix))
	}

	patterns := excludes.Compile(req.excludes)
	excluded := func(rel string, isDir bool) bool {
		// As with a directory, a whole bucket's snapshots are left out, and
		// what has their name on the other side.
		return (srcPrefix == "" || dstPrefix == "") && apiclient.InFileSnapshots(rel) || patterns(rel, isDir)
	}
	src, srcFiles, err := remoteIndex(ctx, client, srcBucket, srcPrefix, excluded)
	if err != nil {
		return namedError(remoteName(srcBucket, srcPrefix), err)
	}
	dst, dstFiles, err := remoteIndex(ctx, client, dstBucket, dstPrefix, excluded)
	if err != nil {
		return namedError(remoteName(dstBucket, dstPrefix), err)
	}
	var guardErr error
	if req.del && !req.allowMassDelete && srcFiles == 0 && dstFiles > 1 {
		guardErr = refuseDeletes(remoteName(srcBucket, srcPrefix)+" is empty", dstFiles, remoteName(dstBucket, dstPrefix))
		if !req.dryRun {
			return guardErr
		}
	}

	l := log.WithGroup("sync")
	var counts syncCounts
	for rel, o := range src {
		// A server copy brings the content and its mode, so a file whose
		// mode alone differs is copied too.
		if d, ok := dst[rel]; ok && d.SHA256 == o.SHA256 && d.Size == o.Size && sameMode(d.Meta, o.Meta) {
			counts.unchanged++
			continue
		}
		counts.copied++
		from, to := remoteName(srcBucket, o.Key), remoteName(dstBucket, dstPrefix+rel)
		if req.dryRun {
			l.Info("would copy", "file", from, "to", to)
			continue
		}
		info, err := client.CopyFileObject(ctx, apiclient.FileCopyRequest{SourceBucket: srcBucket, SourceKey: o.Key, DestBucket: dstBucket, DestKey: dstPrefix + rel})
		if err != nil {
			return copyError(from, to, err)
		}
		l.Info("copied", "file", from, "to", to, "size", formatBytes(info.Size))
	}

	if req.del && guardErr == nil {
		for rel := range dst {
			if _, ok := src[rel]; ok {
				continue
			}
			counts.deleted++
			if req.dryRun {
				l.Info("would delete", "file", remoteName(dstBucket, dstPrefix+rel))
				continue
			}
			if err := client.DeleteFileObject(ctx, dstBucket, dstPrefix+rel); err != nil {
				return fmt.Errorf("%s: %w", remoteName(dstBucket, dstPrefix+rel), cmdutil.CleanErr(err))
			}
			l.Info("deleted", "file", remoteName(dstBucket, dstPrefix+rel))
		}
	}

	counts.report(l, req.dryRun)
	return guardErr
}
