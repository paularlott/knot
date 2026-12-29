package kvm

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/paularlott/knot/internal/config"
	"github.com/paularlott/knot/internal/container"
	"github.com/paularlott/knot/internal/database"
	"github.com/paularlott/knot/internal/database/model"
)

// A start given up while its image is downloaded ends at once, and makes
// neither a disk nor a VM.
func TestStartGivenUp(t *testing.T) {
	dir := fakeVirsh(t, "")
	if err := os.WriteFile(filepath.Join(dir, "qemu-img"), []byte("#!/bin/sh\n: > \""+dir+"/made\"\n"), 0755); err != nil {
		t.Fatal(err)
	}
	reached, release := make(chan struct{}), make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte("half"))
		w.(http.Flusher).Flush()
		close(reached)
		<-release
		w.Write([]byte("whole"))
	}))
	defer srv.Close()
	images := t.TempDir()
	prev := config.GetServerConfig()
	config.SetServerConfig(&config.ServerConfig{
		BadgerDB: config.BadgerDBConfig{Enabled: true, Path: t.TempDir()},
		KVM:      config.KVMConfig{ImagesPath: images},
	})
	t.Cleanup(func() { config.SetServerConfig(prev) })
	db := database.GetInstance()
	id := uuid.NewString()
	space := &model.Space{Id: id, Name: id, UserId: "u", TemplateId: "t"}
	if err := db.SaveSpace(space, nil); err != nil {
		t.Fatal(err)
	}
	template := &model.Template{Id: "t", Platform: model.PlatformKvm, KvmNetworkMode: model.KvmNetworkModeNat, Job: "image: " + srv.URL + "/some.qcow2"}
	if err := NewClient().CreateSpaceJob(&model.User{Id: "u", Username: "u"}, template, space, nil); err != nil {
		t.Fatal(err)
	}
	<-reached
	underWay, gaveUp := container.GiveUpStart(id)
	close(release)
	time.Sleep(200 * time.Millisecond)
	if !underWay || !gaveUp {
		t.Errorf("under way %v, given up %v", underWay, gaveUp)
	}
	if _, err := os.Stat(filepath.Join(dir, "made")); err == nil {
		t.Error("a disk was made")
	}
	if left, _ := filepath.Glob(filepath.Join(baseImagesDir(), "*")); len(left) != 0 {
		t.Errorf("left of the download: %v", left)
	}
	if now, err := db.GetSpace(id); err != nil || !now.IsPending || now.StartFailed {
		t.Errorf("the start recorded its end: %+v, %v", now, err)
	}
}
