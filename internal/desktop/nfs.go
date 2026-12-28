//go:build !server

package desktop

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/paularlott/cli"
	"github.com/paularlott/knot/apiclient"
	"github.com/paularlott/knot/command/cmdutil"
	"github.com/paularlott/knot/internal/config"
	"github.com/paularlott/knot/internal/log"
	"github.com/paularlott/knot/internal/nfsserver"
)

// NFSServerCmd serves a knot server's file storage over NFS, as the user of
// the API token it connects with. It is a client of the server, so as many
// can run as are wanted, on any machine, each as its own user.
var NFSServerCmd = &cli.Command{
	Name:  "nfs-server",
	Usage: "Serve file storage over NFS, to mount buckets as local folders",
	Description: `Serve the buckets of a knot server over NFS (NFSv4.0 and NFSv3), acting as the user of the API token it connects with (--server and --token, or --alias), so they can be mounted without FUSE. The top level of the export holds the buckets; mkdir there makes a new bucket. Mount it whole at /, or a single bucket or folder by its path.

NFS has no authentication: anyone who can connect reaches every file the user can, so only loopback clients are accepted unless --nfs-allow says otherwise.

On a machine with other users, --only-owner serves only requests made as the user running the server (or the one given with --uid) and root; anyone else is told permission denied. The client says which user a request is from, so this is only as good as the machines allowed to connect. On Linux it also refuses connections from port 1024 and up, which a program run by any user can make, claiming to be anyone; --allow-high-ports lets them in. Elsewhere there is no such check.

NFSv4.0 and NFSv3 are both served, on the one port. NFSv4 needs no separate mount port and its locks work across clients of this server; NFSv3 suits older clients.

Docker or Podman volume (from a Docker Desktop or OrbStack VM, use host.docker.internal as the address):

  docker volume create --driver local --opt type=nfs \
    --opt o=addr=127.0.0.1,port=2049,vers=4.0 --opt device=:/ knot-files

macOS:

  mount_nfs -o vers=4,tcp,port=2049 127.0.0.1:/ ~/mnt

Linux:

  mount -t nfs4 -o vers=4.0,port=2049 127.0.0.1:/ /mnt/knot

NFSv3, for a single bucket or folder by its path:

  mount -t nfs -o vers=3,tcp,port=2049,mountport=2049,nolock 127.0.0.1:/mybucket /mnt/knot`,
	MaxArgs: cli.NoArgs,
	Flags: append(cmdutil.ClientFlags(false),
		&cli.StringFlag{
			Name:         "nfs-listen",
			Usage:        "The address to serve NFS on, or just a port for loopback.",
			EnvVars:      []string{config.CONFIG_ENV_PREFIX + "_NFS_LISTEN"},
			DefaultValue: "127.0.0.1:2049",
		},
		&cli.IntFlag{
			Name:         "uid",
			Usage:        "Show every file as owned by this user id, e.g. 0 for containers running as root. Without it, files show the owner stored on them, else the user running the server.",
			DefaultValue: -1,
		},
		&cli.IntFlag{
			Name:         "gid",
			Usage:        "Show every file as in this group id. Without it, files show the group stored on them, else the group running the server.",
			DefaultValue: -1,
		},
		&cli.StringFlag{
			Name:    "cache-dir",
			Usage:   "Keep files read and written in this directory, so they need not be fetched again. No cache when not set.",
			EnvVars: []string{config.CONFIG_ENV_PREFIX + "_NFS_CACHE_DIR"},
		},
		&cli.StringFlag{
			Name:         "cache-size",
			Usage:        "The most the cache may hold, e.g. 512MB or 10GB.",
			EnvVars:      []string{config.CONFIG_ENV_PREFIX + "_NFS_CACHE_SIZE"},
			DefaultValue: "1GB",
		},
		&cli.StringFlag{
			Name:    "staging-dir",
			Usage:   "Where files written wait to be saved to the server. Writes not yet saved when the nfs-server stops or is killed are saved from here when it starts again. Defaults to a folder in the cache directory (--cache-dir, else the user's cache folder) for this server, user and address.",
			EnvVars: []string{config.CONFIG_ENV_PREFIX + "_NFS_STAGING_DIR"},
		},
		&cli.StringSliceFlag{
			Name:    "nfs-allow",
			Usage:   "Addresses or CIDRs allowed to connect (default loopback only). NFS has no authentication: anyone allowed can reach every file the user can, unless --only-owner is set.",
			EnvVars: []string{config.CONFIG_ENV_PREFIX + "_NFS_ALLOW"},
		},
		&cli.BoolFlag{
			Name:    "only-owner",
			Usage:   "Serve only requests made as the user running the server (or the user id given with --uid) and root. Other users are told permission denied.",
			EnvVars: []string{config.CONFIG_ENV_PREFIX + "_NFS_ONLY_OWNER"},
		},
		&cli.BoolFlag{
			Name:    "allow-high-ports",
			Usage:   "With --only-owner on Linux, also accept connections from port 1024 and up, e.g. for mounts made with noresvport. Any user can make those, claiming to be any other.",
			EnvVars: []string{config.CONFIG_ENV_PREFIX + "_NFS_ALLOW_HIGH_PORTS"},
		},
	),
	Run: runNFSServer,
}

func runNFSServer(ctx context.Context, cmd *cli.Command) error {
	client, err := cmdutil.GetClient(cmd)
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
	defer stop()
	logger := log.WithGroup("nfs")

	// A server that cannot be reached, or is failing, is waited for: one
	// restarting, or not yet started when this is, would otherwise leave
	// the mounts with nothing to answer them. One that refuses the token
	// will not change its mind.
	user, err := client.WhoAmI(ctx)
	for waited := false; err != nil && waitForServer(err); waited = true {
		if !waited {
			logger.Warn("can't reach the knot server, waiting for it", "error", cmdutil.CleanErr(err))
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("couldn't reach the knot server: %w", cmdutil.CleanErr(err))
		case <-time.After(2 * time.Second):
		}
		user, err = client.WhoAmI(ctx)
	}
	if err != nil {
		return fmt.Errorf("couldn't reach the knot server: %w", cmdutil.CleanErr(err))
	}

	listen := cmd.GetString("nfs-listen")
	if _, err := strconv.Atoi(listen); err == nil {
		listen = net.JoinHostPort("127.0.0.1", listen)
	}
	cacheSize, err := parseSize(cmd.GetString("cache-size"))
	if err != nil {
		return fmt.Errorf("--cache-size: %w", err)
	}

	// The changes this server makes are named as its own in change
	// events, so it passes over them.
	writer := newWriterId()
	client.SetWriter(writer)

	// Staged writes are kept where the next nfs-server for this server,
	// user and address finds them, so those not saved when this one stops
	// or dies are saved then.
	staging := cmd.GetString("staging-dir")
	if staging == "" {
		staging = defaultStagingDir(cmd.GetString("cache-dir"), client.GetBaseURL(), user.Id, listen)
		if staging == "" {
			logger.Warn("no user cache folder: writes not yet saved when the nfs-server stops are lost; set --staging-dir to keep them")
		}
	}

	srv, err := nfsserver.Start(nfsserver.NewAPIBackend(client), nfsserver.Config{
		Listen:       listen,
		Allow:        cmd.GetStringSlice("nfs-allow"),
		Uid:          ownerId(cmd.GetInt("uid"), os.Getuid()),
		Gid:          ownerId(cmd.GetInt("gid"), os.Getgid()),
		ForceUid:     cmd.GetInt("uid") >= 0,
		ForceGid:     cmd.GetInt("gid") >= 0,
		OnlyOwner:    cmd.GetBool("only-owner"),
		LowPortsOnly: lowPortsOnly(runtime.GOOS, cmd.GetBool("allow-high-ports")),
		CacheDir:     cmd.GetString("cache-dir"),
		CacheSize:    cacheSize,
		StagingDir:   staging,
		Writer:       writer,
	})
	if err != nil {
		return err
	}
	logger.Info("serving file storage over NFS", "listen", srv.Addr().String(), "user", user.Username)

	// The server says when files change, here or anywhere, so what is
	// known of them can be kept until they do.
	go func() {
		err := client.FollowEvents(ctx, func(ev apiclient.Event) {
			if ev.Type != "files:changed" {
				return
			}
			var p apiclient.FilesChangedPayload
			json.Unmarshal(ev.Payload, &p)
			files := make([]nfsserver.FileChanged, len(p.Changes))
			for i, c := range p.Changes {
				files[i] = nfsserver.FileChanged{BucketId: c.BucketId, Key: c.Key, Writer: c.Writer}
			}
			srv.Changed(p.BucketIds, files)
		}, func(connected bool) {
			if connected {
				logger.Debug("live updates connected")
			} else if ctx.Err() == nil {
				logger.Debug("live updates lost: keeping what is known of files only briefly until they are back")
			}
			srv.Live(connected)
		})
		if errors.Is(err, apiclient.ErrEventsRefused) {
			logger.Warn("the server refused live updates: keeping what is known of files only briefly")
		}
	}()

	<-ctx.Done()

	// Save what clients have written but not yet committed.
	return srv.Close()
}

// waitForServer reports whether a request failed for the server being
// unreachable or failing, which can pass, rather than refusing it.
func waitForServer(err error) bool {
	code := apiclient.StatusCode(err)
	return code == 0 || code >= 500 || code == http.StatusTooManyRequests
}

// lowPortsOnly says whether --only-owner refuses connections from high ports:
// on Linux, whose NFS client uses low ones, kept for root, unless asked not to.
// The Mac's client uses high ports, and there any user can use a low one.
func lowPortsOnly(goos string, allowHigh bool) bool {
	return goos == "linux" && !allowHigh
}

// ownerId is the id given, else this process's, else root's where there is
// no such thing (Windows).
func ownerId(given, own int) uint32 {
	switch {
	case given >= 0:
		return uint32(given)
	case own >= 0:
		return uint32(own)
	}
	return 0
}

// parseSize reads a size such as 1GB, 512MB or 10G; a bare number is bytes.
func parseSize(s string) (int64, error) {
	s = strings.ToUpper(strings.TrimSpace(s))
	mult := int64(1)
	for _, u := range []struct {
		suffix string
		mult   int64
	}{{"TB", 1 << 40}, {"GB", 1 << 30}, {"MB", 1 << 20}, {"KB", 1 << 10}, {"T", 1 << 40}, {"G", 1 << 30}, {"M", 1 << 20}, {"K", 1 << 10}, {"B", 1}} {
		if strings.HasSuffix(s, u.suffix) {
			s, mult = strings.TrimSpace(strings.TrimSuffix(s, u.suffix)), u.mult
			break
		}
	}
	n, err := strconv.ParseFloat(s, 64)
	if err != nil || n <= 0 {
		return 0, fmt.Errorf("%q is not a size, e.g. 1GB", s)
	}
	return int64(n * float64(mult)), nil
}

// newWriterId is a name for this server's changes, unique to this run.
func newWriterId() string {
	var b [12]byte
	rand.Read(b[:])
	return "nfs-" + hex.EncodeToString(b[:])
}

// defaultStagingDir is the staging folder of the nfs-server for a knot
// server, user and listen address: in cacheDir when there is one (beside
// the cache, which takes saved files from it), else in the user's cache
// folder; empty when there is neither.
func defaultStagingDir(cacheDir, server, userId, listen string) string {
	sum := sha256.Sum256([]byte(server + "\x00" + userId + "\x00" + listen))
	name := hex.EncodeToString(sum[:8])
	if cacheDir != "" {
		return filepath.Join(cacheDir, "staging", name)
	}
	base, err := os.UserCacheDir()
	if err != nil {
		return ""
	}
	return filepath.Join(base, "knot", "nfs-staging", name)
}
