//go:build integration

package suites

import (
	"bytes"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/paularlott/knot/apiclient"
	"github.com/paularlott/knot/integration-tests/harness"
)

// crossings counts the files, by checksum, that servers logged as fetched from
// another zone.
func crossings(servers []*zoneMember) map[string]int {
	times := map[string]int{}
	for _, s := range servers {
		for line := range strings.Lines(serverLog(s.Server, 0)) {
			if !strings.Contains(line, "content fetched from another zone") {
				continue
			}
			for _, word := range strings.FieldsFunc(line, func(r rune) bool { return !strings.ContainsRune("0123456789abcdef", r) }) {
				if len(word) == 64 {
					times[word]++
				}
			}
		}
	}
	return times
}

// TestClusterZonesFiles has two zones of three servers. Files written in one
// reach every server of both, each crossing between the zones once. With a
// server of the second zone killed, new files still reach the two left.
func TestClusterZonesFiles(t *testing.T) {
	harness.Feature(t, "file-storage")
	z := newLostZone(t)
	names := []string{"zfilesonea", "zfilesoneb", "zfilesonec", "zfilestwoa", "zfilestwob", "zfilestwoc"}
	var ports []int
	for range names {
		port, err := harness.FreePort()
		if err != nil {
			t.Fatal(err)
		}
		ports = append(ports, port)
	}
	var servers []*zoneMember
	for i, name := range names {
		zone := cfg.Zone + "-one"
		if i >= 3 {
			zone = cfg.Zone + "-two"
		}
		args := []string{"--zone", zone, "--min-cluster-size", "2", "--log-level", "debug"}
		peers := slices.Concat(ports[i+1:], ports[:i])
		for _, peer := range peers[1:] {
			args = append(args, "--cluster-peer", fmt.Sprintf("127.0.0.1:%d", peer))
		}
		s := &zoneMember{Server: z.boot(name, ports[i], peers[0], args...)}
		servers = append(servers, s)
		if i > 0 {
			s.u = z.login(s.Server)
			continue
		}
		var err error
		if s.u, err = harness.ProvisionAdmin(s.Server, "admin", "AdminPassw0rd!"); err != nil {
			t.Fatal(err)
		}
	}
	one, two := servers[:3], servers[3:]
	for _, s := range servers {
		if !waitForCond(60, func() bool {
			nodes, _, err := s.u.Client.GetClusterInfo(z.ctx)
			if err != nil {
				return false
			}
			alive := 0
			for _, n := range *nodes {
				if strings.EqualFold(n.State, "alive") && n.Metadata["zone"] != "" {
					alive++
				}
			}
			return alive == len(servers)
		}) {
			t.Fatalf("%s never saw every server alive", s.Name)
		}
	}

	const bucket = "zonedocs"
	if _, err := one[0].u.Client.CreateFileBucket(z.ctx, bucket); err != nil {
		t.Fatal(err)
	}
	for _, s := range servers {
		if !waitForCond(60, func() bool { _, err := s.u.Client.ListFileObjects(z.ctx, bucket, "", "", "", 1); return err == nil }) {
			t.Fatalf("the bucket never reached %s", s.Name)
		}
	}

	// write puts files in the first zone, by each of its servers in turn, and
	// returns their checksums by key.
	write := func(prefix string, small, large int) map[string]string {
		t.Helper()
		files := map[string]string{}
		for i := range small + large {
			size := 1 + i*200
			if i >= small {
				size = 1<<20 + (i-small)*(3<<20)
			}
			data := seeded(uint64(len(prefix)*1000+i), size)
			key := fmt.Sprintf("%s/%03d", prefix, i)
			if _, err := one[i%len(one)].u.Client.PutFileObject(z.ctx, bucket, key, bytes.NewReader(data), int64(size), "", apiclient.FileAttrs{}); err != nil {
				t.Fatalf("write %s: %v", key, err)
			}
			files[key] = shaOf(data)
		}
		return files
	}
	// held waits until servers hold the content of files. They aren't read
	// meanwhile, as a read has a server fetch a file at once.
	held := func(files map[string]string, by []*zoneMember) {
		t.Helper()
		var shas []string
		for _, sha := range files {
			shas = append(shas, sha)
		}
		began := time.Now()
		for _, s := range by {
			var missing []string
			var err error
			if !waitForCond(90, func() bool {
				missing, err = s.u.Client.RestoreMissingContent(z.ctx, shas)
				return err == nil && len(missing) == 0
			}) {
				t.Fatalf("%s lacks %d of %d files (%v)\nserver log tail:\n%s", s.Name, len(missing), len(shas), err, s.LogTail(20))
			}
		}
		t.Logf("%d files on %d servers after %v", len(files), len(by), time.Since(began).Round(time.Millisecond))
	}
	serve := func(files map[string]string, by []*zoneMember) {
		t.Helper()
		for _, s := range by {
			for key, sha := range files {
				if got := shaOf(fetchFile(t, s.u.Client, bucket, key)); got != sha {
					t.Errorf("%s serves %s with checksum %s, want %s", s.Name, key, got, sha)
				}
			}
		}
	}

	files := write("all", 200, 6)
	held(files, servers)
	times := crossings(two)
	for key, sha := range files {
		if times[sha] != 1 {
			t.Errorf("%s crossed to the second zone %d times, want 1", key, times[sha])
		}
	}
	if back := crossings(one); len(back) != 0 {
		t.Errorf("%d files were fetched from the second zone by the first, where they were written", len(back))
	}
	serve(files, servers)

	// The files the killed server would have fetched are fetched by the others.
	two[0].Kill()
	left := slices.Concat(one, two[1:])
	files = write("killed", 60, 3)
	held(files, left)
	serve(files, left)
	times, again := crossings(two[1:]), 0
	for key, sha := range files {
		if times[sha] == 0 {
			t.Errorf("%s reached the second zone with no server logging that it fetched it", key)
		}
		again += times[sha] - 1
	}
	t.Logf("after the kill, %d of %d files crossed more than once", again, len(files))
}
