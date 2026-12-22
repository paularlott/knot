//go:build !windows

package mcp

import (
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/paularlott/knot/internal/config"
	"github.com/paularlott/knot/internal/database"
	"github.com/paularlott/knot/internal/database/model"
)

// runningServer saves a server of the owner's that runs a command, starts
// it, and returns it with the process's ID.
func runningServer(t *testing.T, owner *model.User) (*model.MCPServer, int) {
	t.Helper()
	pidFile := filepath.Join(t.TempDir(), "pid")
	server := model.NewMCPServer("run", owner.Id, owner.Id)
	server.Command = "sh"
	server.Args = []string{"-c", "echo $$ > '" + pidFile + ".new'; mv '" + pidFile + ".new' '" + pidFile + "'; exec cat > /dev/null"}
	if err := database.GetInstance().SaveMCPServer(server, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := remoteManager.getOrCreateClient(server); err != nil {
		t.Fatalf("start: %v", err)
	}
	pid := 0
	waitFor(t, "the process to start", func() bool {
		b, err := os.ReadFile(pidFile)
		pid, _ = strconv.Atoi(strings.TrimSpace(string(b)))
		return err == nil && pid > 0
	})
	return server, pid
}

func waitFor(t *testing.T, what string, done func() bool) {
	t.Helper()
	for deadline := time.Now().Add(10 * time.Second); !done(); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
	}
}

func stopped(pid int) func() bool {
	return func() bool { return syscall.Kill(pid, 0) != nil }
}

// A server that runs a command runs only while its owner is an admin, or on
// a leaf node, and its process stops when that, or the server, changes.
func TestCommandServerRunsOnlyForAdmins(t *testing.T) {
	prev := config.GetServerConfig()
	cfg := config.ServerConfig{BadgerDB: config.BadgerDBConfig{Enabled: true, Path: t.TempDir()}}
	if prev != nil {
		cfg = *prev
		cfg.LeafNode = false
	}
	config.SetServerConfig(&cfg)
	t.Cleanup(func() { config.SetServerConfig(prev) })
	db := database.GetInstance()
	newUser := func(roles ...string) *model.User {
		name := "u" + uuid.NewString()[:8]
		user := &model.User{Id: uuid.NewString(), Username: name, Email: name + "@test.local", Active: true, Roles: roles}
		if err := db.SaveUser(user, nil); err != nil {
			t.Fatal(err)
		}
		return user
	}

	user := newUser()
	server := model.NewMCPServer("run", user.Id, user.Id)
	server.Command = "cat"
	if _, err := remoteManager.getOrCreateClient(server); !errors.Is(err, ErrCommandNeedsAdmin) {
		t.Errorf("a user's command: %v", err)
	}
	server.Command, server.URL = "", "http://127.0.0.1:1"
	if _, err := remoteManager.getOrCreateClient(server); err != nil {
		t.Errorf("a user's URL: %v", err)
	}

	for name, change := range map[string]func(*model.User, *model.MCPServer) error{
		"the owner stops being an admin": func(u *model.User, _ *model.MCPServer) error {
			u.Roles = nil
			return db.SaveUser(u, nil)
		},
		"it is disabled": func(_ *model.User, s *model.MCPServer) error {
			s.Enabled = false
			return db.SaveMCPServer(s, nil)
		},
		"it is deleted": func(_ *model.User, s *model.MCPServer) error {
			s.IsDeleted = true
			return db.SaveMCPServer(s, nil)
		},
		"it becomes a URL": func(_ *model.User, s *model.MCPServer) error {
			s.Command, s.URL = "", "http://127.0.0.1:1"
			return db.SaveMCPServer(s, nil)
		},
	} {
		owner := newUser(model.RoleAdminUUID)
		server, pid := runningServer(t, owner)
		remoteManager.prune()
		if stopped(pid)() {
			t.Fatalf("before %s: stopped", name)
		}
		if err := change(owner, server); err != nil {
			t.Fatal(err)
		}
		remoteManager.prune()
		waitFor(t, "the process to stop when "+name, stopped(pid))
	}

	// Asked for again, without waiting for a prune.
	owner := newUser(model.RoleAdminUUID)
	server, pid := runningServer(t, owner)
	owner.Roles = nil
	if err := db.SaveUser(owner, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := remoteManager.getOrCreateClient(server); !errors.Is(err, ErrCommandNeedsAdmin) {
		t.Errorf("a former admin's command: %v", err)
	}
	waitFor(t, "a former admin's process to stop", stopped(pid))

	cfg.LeafNode = true
	config.SetServerConfig(&cfg)
	_, pid = runningServer(t, user)
	remoteManager.prune()
	if stopped(pid)() {
		t.Error("stopped on a leaf node")
	}
	remoteManager.mu.Lock()
	for id := range remoteManager.clients {
		remoteManager.drop(id)
	}
	remoteManager.mu.Unlock()
	waitFor(t, "the last process to stop", stopped(pid))
}
