package command_files

import (
	"context"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"time"

	"github.com/paularlott/cli"
	"github.com/paularlott/knot/apiclient"
	"github.com/paularlott/knot/command/cmdutil"
	"github.com/paularlott/knot/internal/util/rest"
)

var copyCmd = &cli.Command{
	Name:    "copy",
	Aliases: []string{"cp"},
	Usage:   "Copy files between your machine and buckets, or between buckets",
	Description: `Copy files, giving a bucket's files as bucket:path. The direction follows from which side is a bucket path.

Upload: knot file copy abc.py b1:abc.py

Download: knot file copy b1:dir/abc.py ./test.py

Between buckets, on the server and moving no data: knot file copy b1:dir/abc.py b2:dir2/

Name several sources before the destination, which is then a folder: a local directory, or a bucket path ending in / (or just bucket:, the whole bucket). -r copies directories and bucket folders, and their contents go into the destination folder.

A bucket path with a wildcard (*, ?, [...], and ** for any number of folders) must be quoted: 'b1:logs/*.log'. A wildcard that matches a folder takes everything below it with -r.

Use - as the source to copy stdin, or as the destination to write a single file to stdout. Files already at the destination are replaced. A local path with a colon in its name is written with a leading ./ so it is not read as a bucket.`,
	Flags: []cli.Flag{
		&cli.BoolFlag{Name: "recursive", Aliases: []string{"r"}, Usage: "Copy folders and directories, with everything below them."},
	},
	MinArgs: 2,
	MaxArgs: cli.UnlimitedArgs,
	Run: func(ctx context.Context, cmd *cli.Command) error {
		client, err := getClient(cmd)
		if err != nil {
			return err
		}
		return runCopy(ctx, client, cmd.GetArgs(), cmd.GetBool("recursive"))
	},
}

func contentType(name string) string {
	if t := mime.TypeByExtension(filepath.Ext(name)); t != "" {
		return t
	}
	return "application/octet-stream"
}

// runCopy copies the files named by args, the last being the destination.
func runCopy(ctx context.Context, client *apiclient.ApiClient, args []string, recursive bool) error {
	if len(args) < 2 {
		return fmt.Errorf("copy needs a source and a destination, e.g. knot file copy abc.py bucket1:abc.py")
	}
	dst, err := parseLocation(args[len(args)-1])
	if err != nil {
		return err
	}
	srcLocs := make([]location, len(args)-1)
	for i, a := range args[:len(args)-1] {
		if srcLocs[i], err = parseLocation(a); err != nil {
			return err
		}
	}

	for _, l := range srcLocs {
		if l.stdio && len(srcLocs) > 1 {
			return fmt.Errorf("- can only be the one source")
		}
	}
	switch {
	case dst.stdio && srcLocs[0].stdio:
		return fmt.Errorf("- cannot be both the source and the destination")
	case dst.stdio:
		return copyToStdout(ctx, client, srcLocs, recursive)
	case srcLocs[0].stdio:
		return copyFromStdin(ctx, client, dst, recursive)
	}

	if !dst.remote {
		for _, l := range srcLocs {
			if !l.remote {
				return fmt.Errorf("%s and %s are both local: one side must be a bucket path, written bucket:path", l, dst)
			}
		}
	}

	// Expand every source into the files it names.
	var plan []source
	needFolder := len(srcLocs) > 1
	for _, l := range srcLocs {
		var files []source
		var folder bool
		if l.remote {
			files, folder, err = remoteSources(ctx, client, l, recursive, false)
			err = namedError(l.String(), err)
		} else {
			files, folder, err = localSources(l.raw, recursive)
		}
		if err != nil {
			return err
		}
		plan = append(plan, files...)
		needFolder = needFolder || folder
	}

	// Work out where each file goes.
	isFolder, err := destinationIsFolder(dst, needFolder)
	if err != nil {
		return err
	}
	type target struct {
		src source
		key string      // remote destination
		dir string      // local destination
		was os.FileInfo // what was there before the copy, in a local folder
	}
	targets := make([]target, 0, len(plan))
	seen := make(map[string]string)
	for _, s := range plan {
		t := target{src: s}
		var id string
		switch {
		case dst.remote && isFolder:
			t.key = dst.key + s.rel
			id = t.key
		case dst.remote:
			t.key = dst.key
			id = t.key
		case isFolder:
			if t.dir, err = within(dst.raw, s.rel); err != nil {
				return err
			}
			id = t.dir
			if info, err := os.Lstat(t.dir); err == nil {
				t.was = info
				os.SameFile(info, info) // Windows reads its identity when first compared
			}
		default:
			t.dir = dst.raw
			id = t.dir
		}
		if prev, dup := seen[id]; dup {
			return fmt.Errorf("%s and %s would both be copied to %s", prev, s, id)
		}
		seen[id] = s.String()
		targets = append(targets, t)
	}

	// Links are made after every file, so that a file below a link's name
	// lands in a real folder and never where the link points.
	sort.SliceStable(targets, func(i, j int) bool {
		return !(targets[i].src.link && !dst.remote) && targets[j].src.link && !dst.remote
	})
	count := 0
	// Folders' modes are set once everything is in them, a folder's
	// contents first, so a read-only folder is read-only only once filled.
	type dirMode struct {
		dir  string
		mode os.FileMode
	}
	var modes []dirMode
	for _, t := range targets {
		s := t.src
		if !dst.remote && isFolder {
			if link := linkOnPath(dst.raw, s.rel); link != "" {
				return fmt.Errorf("refusing to write %s through %s, a symbolic link", s.rel, link)
			}
			// A file this copy made, under a name the disk takes for the same.
			if info, err := os.Lstat(t.dir); err == nil && !s.marker && (t.was == nil || !os.SameFile(t.was, info)) {
				fmt.Fprintf(os.Stderr, "%s: skipped: this file system takes the name for that of a file just copied to %s, and cannot hold both (names can differ only in case, or in how their accents are stored)\n", s, filepath.Dir(t.dir))
				continue
			}
		}
		switch {
		case dst.remote && s.marker && s.local != "":
			err = uploadFolder(ctx, client, s.local, dst.bucket, t.key)
		case dst.remote && s.link && s.local != "":
			err = uploadLink(ctx, client, s.local, dst.bucket, t.key)
		case dst.remote && s.local != "":
			err = uploadFile(ctx, client, s.local, dst.bucket, t.key)
		case dst.remote:
			err = serverCopy(ctx, client, s, dst.bucket, t.key)
		case s.marker:
			// A bucket folder becomes a directory, with the folder's mode.
			if err = os.MkdirAll(t.dir, 0755); err == nil {
				if s.mode != 0 {
					modes = append(modes, dirMode{t.dir, s.mode})
				}
				continue
			}
		default:
			err = downloadFile(ctx, client, s.bucket, s.key, t.dir)
		}
		if err != nil {
			return err
		}
		if !s.marker {
			count++
		}
	}
	sort.Slice(modes, func(i, j int) bool { return modes[i].dir > modes[j].dir })
	for _, m := range modes {
		if err := os.Chmod(m.dir, m.mode); err != nil {
			return err
		}
	}
	if count != 1 {
		fmt.Printf("%d files copied\n", count)
	}
	return nil
}

// destinationIsFolder decides whether the destination is a folder the files
// go into, rather than the name of a single file. Several files, or any
// folder or wildcard source, need a folder: the destination is made when it
// is local and does not exist.
func destinationIsFolder(dst location, needFolder bool) (bool, error) {
	if dst.remote {
		if isFolderKey(dst.key) {
			return true, nil
		}
		if needFolder {
			return false, fmt.Errorf("the destination %s must be a folder to copy more than one file: end it with /", dst)
		}
		return false, nil
	}

	trailing := strings.HasSuffix(dst.raw, "/") || strings.HasSuffix(dst.raw, string(filepath.Separator))
	info, err := os.Stat(dst.raw)
	exists := err == nil
	if exists && info.IsDir() {
		return true, nil
	}
	if trailing || needFolder {
		if exists {
			return false, fmt.Errorf("%s exists and is not a directory", dst.raw)
		}
		return true, nil
	}
	return false, nil
}

// namedError puts path before an error that is the server's answer: those
// the client makes say what they are about themselves.
func namedError(path string, err error) error {
	if apiclient.AsHTTPError(err) == nil {
		return err
	}
	return fmt.Errorf("%s: %w", path, err)
}

// copyError names the end of a copy between buckets that failed, the source
// having just been listed: a refusal is then the destination's, and any other
// failure may be either's.
func copyError(from, to string, err error) error {
	name := to
	if !rest.IsStatus(err, http.StatusForbidden) {
		name = from + " -> " + to
	}
	return fmt.Errorf("%s: %w", name, cmdutil.CleanErr(err))
}

// uploadError names what an upload of local to bucket/key failed on: the
// bucket path when the server refused it, else the local file.
func uploadError(local, bucket, key string, err error) error {
	name := local
	if apiclient.AsHTTPError(err) != nil {
		name = remoteName(bucket, key)
	}
	return fmt.Errorf("%s: %w", name, cmdutil.CleanErr(err))
}

// uploadFile copies a local file to a bucket.
func uploadFile(ctx context.Context, client *apiclient.ApiClient, local, bucket, key string) error {
	f, err := os.Open(local)
	if err != nil {
		return err
	}
	defer f.Close()

	info, err := f.Stat()
	if err != nil {
		return err
	}
	if info.Size() >= partedAt {
		// A large file goes in parts, carrying on from any sent before.
		_, reused, err := uploadInParts(ctx, client, f, info, bucket, key, contentType(local), apiclient.LocalFileAttrs(info), "", false)
		if err != nil {
			return uploadError(local, bucket, key, err)
		}
		note := ""
		if reused > 0 {
			note = ", carried on: " + formatBytes(reused) + " already sent"
		}
		fmt.Printf("%s -> %s (%s%s)\n", local, remoteName(bucket, key), formatBytes(info.Size()), note)
		return nil
	}
	if _, err := client.PutFileObject(ctx, bucket, key, f, info.Size(), contentType(local), apiclient.LocalFileAttrs(info)); err != nil {
		return uploadError(local, bucket, key, err)
	}
	fmt.Printf("%s -> %s (%s)\n", local, remoteName(bucket, key), formatBytes(info.Size()))
	return nil
}

// uploadFolder copies a local directory to a bucket as a folder marker, with
// the directory's mode, as the NFS server keeps a folder.
func uploadFolder(ctx context.Context, client *apiclient.ApiClient, local, bucket, key string) error {
	info, err := os.Lstat(local)
	if err != nil {
		return err
	}
	attrs := apiclient.LocalFileAttrs(info)
	if attrs.Mode != 0 {
		attrs.Mode |= os.ModeDir
	}
	// A folder the bucket has already is left as it is, or has just its
	// mode changed: its marker's other attributes, the inode number the NFS
	// server gave it among them, are kept.
	if have, err := client.HeadFileObject(ctx, bucket, key); err == nil {
		mode := apiclient.FormatFileMode(attrs.Mode)
		if attrs.Mode == 0 || have.Meta[apiclient.FileModeMeta] == mode {
			return nil
		}
		meta := make(map[string]string, len(have.Meta)+1)
		for k, v := range have.Meta {
			meta[k] = v
		}
		meta[apiclient.FileModeMeta] = mode
		if _, err := client.CopyFileObject(ctx, apiclient.FileCopyRequest{
			SourceBucket: bucket, SourceKey: key, DestBucket: bucket, DestKey: key, IfMatch: have.ETag, Meta: meta,
		}); err != nil {
			return uploadError(local, bucket, key, err)
		}
		fmt.Printf("%s -> %s (folder mode %04o)\n", local, remoteName(bucket, key), attrs.Mode.Perm())
		return nil
	}
	if _, err := client.PutFileObject(ctx, bucket, key, strings.NewReader(""), 0, "", attrs); err != nil {
		return uploadError(local, bucket, key, err)
	}
	fmt.Printf("%s -> %s (folder)\n", local, remoteName(bucket, key))
	return nil
}

// uploadLink copies a local symbolic link to a bucket as a link, its target
// the content, as the NFS server stores one.
func uploadLink(ctx context.Context, client *apiclient.ApiClient, local, bucket, key string) error {
	info, err := os.Lstat(local)
	if err != nil {
		return err
	}
	target, err := os.Readlink(local)
	if err != nil {
		return err
	}
	attrs := apiclient.FileAttrs{Mtime: info.ModTime(), Mode: linkMode}
	if _, err := client.PutFileObject(ctx, bucket, key, strings.NewReader(target), int64(len(target)), "", attrs); err != nil {
		return uploadError(local, bucket, key, err)
	}
	fmt.Printf("%s -> %s (link to %s)\n", local, remoteName(bucket, key), target)
	return nil
}

// serverCopy copies a file already in a bucket, on the server.
func serverCopy(ctx context.Context, client *apiclient.ApiClient, s source, bucket, key string) error {
	info, err := client.CopyFileObject(ctx, apiclient.FileCopyRequest{SourceBucket: s.bucket, SourceKey: s.key, DestBucket: bucket, DestKey: key})
	if err != nil {
		return copyError(s.String(), remoteName(bucket, key), err)
	}
	fmt.Printf("%s -> %s (%s)\n", s, remoteName(bucket, key), formatBytes(info.Size))
	return nil
}

// downloadFile writes a bucket's file to local via a temporary file, or to
// stdout for -.
func downloadFile(ctx context.Context, client *apiclient.ApiClient, bucket, key, local string) error {
	n, err := fetchFile(ctx, client, bucket, key, local, nil)
	if err == nil && local != "-" {
		fmt.Printf("%s -> %s (%s)\n", remoteName(bucket, key), local, formatBytes(n))
	}
	return err
}

// errChangedHere is a download not put in place, as the file here changed.
var errChangedHere = errors.New("changed here meanwhile")

// fetchFile is downloadFile without the report: it returns the bytes written.
// ready, if given, is asked just before the file is put in place whether it
// still may be, and told what came, which can be newer than what was last seen
// in the bucket.
func fetchFile(ctx context.Context, client *apiclient.ApiClient, bucket, key, local string, ready func(got *apiclient.FileObjectInfo) bool) (int64, error) {
	resp, err := client.GetFileObject(ctx, bucket, key)
	if err != nil {
		return 0, fmt.Errorf("%s: %w", remoteName(bucket, key), cmdutil.CleanErr(err))
	}
	defer resp.Body.Close()
	got := apiclient.ObjectInfoFromHeaders(key, resp.Header, resp.ContentLength)

	if local == "-" {
		return io.Copy(os.Stdout, resp.Body)
	}

	// A symbolic link, as the NFS server and the knot command store one: its
	// target is the content.
	if mode, ok := apiclient.ParseFileMode(map[string]string{apiclient.FileModeMeta: resp.Header.Get(apiclient.FileMetaHeaderPrefix + apiclient.FileModeMeta)}); ok && mode&os.ModeSymlink != 0 {
		target, err := io.ReadAll(io.LimitReader(resp.Body, maxLinkTarget+1))
		if err != nil {
			return 0, err
		}
		if len(target) == 0 || len(target) > maxLinkTarget {
			return 0, fmt.Errorf("%s: not a valid symbolic link", remoteName(bucket, key))
		}
		if ready != nil && !ready(got) {
			return 0, errChangedHere
		}
		if err := makeLink(string(target), local); err != nil {
			return 0, err
		}
		return int64(len(target)), nil
	}

	if dir := filepath.Dir(local); dir != "" {
		if err := os.MkdirAll(dir, 0755); err != nil {
			return 0, err
		}
	}
	tmp, err := os.CreateTemp(filepath.Dir(local), ".knot-download-*")
	if err != nil {
		return 0, err
	}
	n, err := io.Copy(tmp, resp.Body)
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		os.Remove(tmp.Name())
		return 0, err
	}
	// The temporary file is private (0600); give the download the mode kept
	// with the file, else that of the file it replaces, or the usual 0644.
	mode := os.FileMode(0644)
	if info, err := os.Stat(local); err == nil {
		mode = info.Mode().Perm()
	}
	if m, ok := storedMode(map[string]string{apiclient.FileModeMeta: resp.Header.Get(apiclient.FileMetaHeaderPrefix + apiclient.FileModeMeta)}); ok {
		mode = m
	}
	os.Chmod(tmp.Name(), mode)
	if mtime, ok := apiclient.ParseMtime(resp.Header.Get(apiclient.FileMtimeHeader)); ok {
		os.Chtimes(tmp.Name(), mtime, mtime)
	}
	if ready != nil && !ready(got) {
		os.Remove(tmp.Name())
		return 0, errChangedHere
	}
	if err := os.Rename(tmp.Name(), local); err != nil {
		os.Remove(tmp.Name())
		return 0, err
	}
	return n, nil
}

// storedMode is the permission bits kept with a bucket file, where the
// platform has them.
func storedMode(meta map[string]string) (os.FileMode, bool) {
	if runtime.GOOS == "windows" {
		return 0, false
	}
	mode, ok := apiclient.ParseFileMode(meta)
	if !ok || mode&os.ModeSymlink != 0 {
		return 0, false
	}
	return mode.Perm(), true
}

// copyFromStdin uploads stdin to a single bucket file.
func copyFromStdin(ctx context.Context, client *apiclient.ApiClient, dst location, recursive bool) error {
	if recursive {
		return fmt.Errorf("-r cannot be used with stdin (-)")
	}
	if !dst.remote {
		return fmt.Errorf("stdin (-) can only be copied to a bucket path, written bucket:path")
	}
	if isFolderKey(dst.key) || hasGlob(dst.key) {
		return fmt.Errorf("a file name is required when copying stdin: %s", dst)
	}
	if _, err := client.PutFileObject(ctx, dst.bucket, dst.key, os.Stdin, -1, contentType(dst.key), apiclient.FileAttrs{Mtime: time.Now()}); err != nil {
		return fmt.Errorf("%s: %w", dst, apiError(err))
	}
	fmt.Printf("stdin -> %s\n", dst)
	return nil
}

// copyToStdout writes one bucket file to stdout.
func copyToStdout(ctx context.Context, client *apiclient.ApiClient, srcs []location, recursive bool) error {
	if recursive {
		return fmt.Errorf("-r cannot be used with stdout (-); give a directory")
	}
	if len(srcs) != 1 || !srcs[0].remote {
		return fmt.Errorf("stdout (-) takes a single bucket file, written bucket:path")
	}
	files, _, err := remoteSources(ctx, client, srcs[0], false, false)
	if err != nil {
		return namedError(srcs[0].String(), err)
	}
	if len(files) != 1 || files[0].marker {
		return fmt.Errorf("stdout (-) takes a single file, but %s names %d", srcs[0], len(files))
	}
	return downloadFile(ctx, client, files[0].bucket, files[0].key, "-")
}
