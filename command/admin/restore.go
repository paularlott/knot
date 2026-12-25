package commands_admin

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"
	"sync"

	"github.com/paularlott/cli"
	"github.com/paularlott/knot/apiclient"
	"github.com/paularlott/knot/command/cmdutil"
	"github.com/paularlott/knot/internal/backupfile"
	"github.com/paularlott/knot/internal/config"
	"github.com/paularlott/knot/internal/filestore"
)

var RestoreCmd = &cli.Command{
	Name:  "restore",
	Usage: "Restore a backup into a server",
	Description: `Restore a backup folder made by knot admin backup into a running server, which is how a lost server is rebuilt: install knot, start a new server, and restore into it.

Restoring needs a token from a user holding the Backup Server permission. To rebuild a lost server, start a new one, create its first user (it takes the Admin and Backup User roles), and restore with that user's token. Use a username and email the backup doesn't contain, as the backup's own users are restored over it, and delete that user afterwards. The users come last, so a failed restore can simply be run again.

Records are saved over any the server already holds; file records keep their timestamps, so a newer version of a bucket or file already on the server is kept. File content is uploaded for files whose content the server doesn't hold. Use --no-content to restore the records only.

To get back a single file or folder, rather than the whole backup, use knot admin file restore.`,
	Arguments: []cli.Argument{
		&cli.StringArg{Name: "backupdir", Usage: "The backup folder", Required: true},
	},
	MaxArgs: cli.NoArgs,
	Flags: []cli.Flag{
		&cli.StringFlag{Name: "encrypt-key", Aliases: []string{"e"}, Usage: "The key the backup was encrypted with.", EnvVars: []string{config.CONFIG_ENV_PREFIX + "_RESTORE_ENCRYPT_KEY"}},
		&cli.BoolFlag{Name: "no-content", Usage: "Restore the records of buckets and files but not their content."},
	},
	Run: func(ctx context.Context, cmd *cli.Command) error {
		dir := cmd.GetStringArg("backupdir")
		key := cmd.GetString("encrypt-key")

		manifest, err := backupfile.ReadManifest(dir)
		if err != nil {
			return err
		}
		if manifest.Encrypted && key == "" {
			return errors.New("the backup is encrypted: give the key with --encrypt-key")
		}
		client, err := adminClient(cmd)
		if err != nil {
			return err
		}

		fmt.Printf("Restoring the backup of %s (knot %s) from %s\n", manifest.Created.Local().Format("2006-01-02 15:04:05"), manifest.Server, dir)
		summary := &apiclient.BackupSummary{Counts: map[string]int{}}
		problems := 0

		for _, kind := range apiclient.BackupKinds {
			if _, ok := manifest.Counts[kind]; !ok {
				continue
			}
			var res *apiclient.RestoreResult
			var sent int
			err := retry(ctx, func() error {
				var err error
				res, sent, err = restoreKind(ctx, client, dir, kind, key)
				return err
			})
			if err != nil {
				return fmt.Errorf("couldn't restore the %s records: %w", kind, err)
			}
			summary.Counts[kind] = res.Restored
			fmt.Printf("  %-14s %d restored", kind, res.Restored)
			if res.Skipped > 0 {
				fmt.Printf(", %d could not be", res.Skipped)
				problems += res.Skipped
			}
			fmt.Println()
			for _, e := range res.Errors {
				fmt.Println("   ", e)
			}
			if sent != manifest.Counts[kind] {
				fmt.Printf("    the backup lists %d records, %d were read: the file may be damaged\n", manifest.Counts[kind], sent)
				problems++
			}

			if kind == "file-objects" && manifest.Content && !cmd.GetBool("no-content") {
				c := restoreContent(ctx, client, dir, key)
				fmt.Printf("  %-14s %d uploaded, %d already held%s\n", "file content", c.uploaded, c.held, c.failures())
				lines := c.report(dir, key)
				problems += len(lines)
				for i, l := range lines {
					if i == 10 {
						fmt.Printf("    and %d more\n", len(lines)-10)
						break
					}
					fmt.Println("   ", l)
				}
			}
		}

		summary.Warnings = problems
		// Recording the end is best effort; the restore itself is done.
		client.PostRestoreComplete(ctx, summary)

		if problems > 0 {
			return fmt.Errorf("the restore finished with %d problems", problems)
		}
		fmt.Println("Restore completed successfully.")
		return nil
	},
}

// errBackupRecords is a record file of the backup that can't be opened.
var errBackupRecords = errors.New("the backup can't be read")

// restoreKind sends the records of a kind to the server, returning what it
// did and how many records it sent.
func restoreKind(ctx context.Context, client *apiclient.ApiClient, dir, kind, key string) (*apiclient.RestoreResult, int, error) {
	r, err := backupfile.Open(dir, kind, key)
	if err != nil {
		return nil, 0, fmt.Errorf("%w: %w", errBackupRecords, err)
	}
	defer r.Close()

	pr, pw := io.Pipe()
	defer pr.Close()
	sent := make(chan int, 1)
	go func() {
		n := 0
		err := r.Each(func(line []byte) error {
			n++
			_, err := pw.Write(append(line, '\n'))
			return err
		})
		sent <- n
		pw.CloseWithError(err)
	}()

	res, err := client.RestoreStream(ctx, kind, pr)
	if err != nil {
		return nil, 0, cmdutil.CleanErr(err)
	}
	return res, <-sent, nil
}

// restoreBatch is how many checksums are asked about at once.
const restoreBatch = 1000

// restoredContent is what came of restoring content, each counted once
// however many files share it.
type restoredContent struct {
	uploaded, held int
	failed         map[string]error // why, by checksum
	errs           []string         // failures of no one content
}

const (
	contentMissing = "missing from the backup"
	contentDamaged = "damaged in the backup"
)

// contentFailure says why content wasn't restored.
func contentFailure(err error) string {
	switch {
	case errors.Is(err, os.ErrNotExist):
		return contentMissing
	case errors.Is(err, backupfile.ErrDamaged), strings.Contains(err.Error(), filestore.ErrContentMismatch.Error()):
		return contentDamaged // the server finds it so when it isn't encrypted
	}
	return err.Error()
}

// failures counts what failed, to follow what was restored.
func (c *restoredContent) failures() string {
	missing, damaged, other := 0, 0, len(c.errs)
	for _, err := range c.failed {
		switch contentFailure(err) {
		case contentMissing:
			missing++
		case contentDamaged:
			damaged++
		default:
			other++
		}
	}
	out := ""
	if missing > 0 {
		out += fmt.Sprintf(", %d %s", missing, contentMissing)
	}
	if damaged > 0 {
		out += fmt.Sprintf(", %d %s", damaged, contentDamaged)
	}
	if other > 0 {
		out += fmt.Sprintf(", %d failed", other)
	}
	return out
}

// report has a line for each failure: the files that use the content, the
// first few by name, and why.
func (c *restoredContent) report(dir, key string) []string {
	const named = 3
	names, more := map[string][]string{}, map[string]int{}
	if len(c.failed) > 0 {
		eachFileOf(dir, key, c.failed, func(file, sha string) {
			if len(names[sha]) < named {
				names[sha] = append(names[sha], file)
			} else {
				more[sha]++
			}
		})
	}
	var out []string
	for sha, err := range c.failed {
		files := strings.Join(names[sha], ", ")
		if files == "" { // its record couldn't be read again
			files = sha[:12]
		}
		if more[sha] > 0 {
			files += fmt.Sprintf(" and %d more", more[sha])
		}
		out = append(out, files+": "+contentFailure(err))
	}
	slices.Sort(out)
	return append(out, c.errs...)
}

// restoreContent uploads the content the server lacks.
func restoreContent(ctx context.Context, client *apiclient.ApiClient, dir, key string) *restoredContent {
	out := &restoredContent{failed: map[string]error{}}
	content, err := backupContentOf(dir, key)
	if err != nil {
		out.errs = []string{err.Error()}
		return out
	}
	r, err := backupfile.Open(dir, "file-objects", key)
	if err != nil {
		out.errs = []string{err.Error()}
		return out
	}
	defer r.Close()

	var mu sync.Mutex
	jobs := make(chan string, contentWorkers*2)
	var wg sync.WaitGroup
	for i := 0; i < contentWorkers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for sha := range jobs {
				err := uploadContent(ctx, client, content, sha)
				mu.Lock()
				if err != nil {
					out.failed[sha] = err
				} else {
					out.uploaded++
				}
				mu.Unlock()
			}
		}()
	}

	batch := map[string]bool{}
	flush := func() {
		if len(batch) == 0 {
			return
		}
		shas := make([]string, 0, len(batch))
		for sha := range batch {
			shas = append(shas, sha)
		}
		batch = map[string]bool{}
		need, err := client.RestoreMissingContent(ctx, shas)
		if err != nil {
			mu.Lock()
			out.errs = append(out.errs, "asking the server what it lacks: "+cmdutil.CleanAPIError(err))
			mu.Unlock()
			return
		}
		mu.Lock()
		out.held += len(shas) - len(need)
		mu.Unlock()
		for _, sha := range need {
			jobs <- sha
		}
	}
	_ = r.Each(func(line []byte) error {
		var o struct {
			SHA256 string `json:"sha256" msgpack:"sha256"`
		}
		if json.Unmarshal(line, &o) == nil && len(o.SHA256) == 64 {
			batch[o.SHA256] = true
			if len(batch) >= restoreBatch {
				flush()
			}
		}
		return ctx.Err()
	})
	flush()
	close(jobs)
	wg.Wait()
	return out
}

func uploadContent(ctx context.Context, client *apiclient.ApiClient, content *backupfile.Content, sha string) error {
	return retry(ctx, func() error { return uploadContentOnce(ctx, client, content, sha) })
}

func uploadContentOnce(ctx context.Context, client *apiclient.ApiClient, content *backupfile.Content, sha string) error {
	f, size, err := content.Open(sha)
	if err != nil {
		return err
	}
	defer f.Close()
	if err := client.RestoreContent(ctx, sha, f, size); err != nil {
		return cmdutil.CleanErr(err)
	}
	return nil
}

// backupContentOf is the content of the backup in dir, encrypted with key if
// its manifest says it is.
func backupContentOf(dir, key string) (*backupfile.Content, error) {
	m, err := backupfile.ReadManifest(dir)
	if err != nil {
		return nil, err
	}
	if m.ContentEncrypted && key == "" {
		return nil, errors.New("the backup is encrypted: give the key with --encrypt-key")
	}
	return backupfile.NewContent(dir, key, m.ContentEncrypted)
}
