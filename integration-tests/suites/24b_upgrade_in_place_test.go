//go:build integration

package suites

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/paularlott/knot/apiclient"
	"github.com/paularlott/knot/build"
	"github.com/paularlott/knot/integration-tests/harness"
	"github.com/paularlott/knot/internal/database/model"
)

// TestUpgradeInPlace fills an earlier release's server, stops it, cleanly or
// with SIGKILL, and starts this build on the same data, with one space
// running across the upgrade and one stopped before it. Nothing is lost or
// changed, both spaces keep their files, and the running one comes back with
// this build's agent. KNOT_TEST_PREV_BIN names the earlier release's knot
// binary; without it the test is skipped.
func TestUpgradeInPlace(t *testing.T) {
	harness.Feature(t, "admin")
	prev := previousRelease(t)
	t.Run("clean stop", func(t *testing.T) { upgradeInPlace(t, prev, "upgrade-stop", false, false) })
	t.Run("hard kill", func(t *testing.T) { upgradeInPlace(t, prev, "upgrade-kill", true, false) })
}

// TestUpgradeInPlaceKVM is TestUpgradeInPlace with KVM spaces, for a clean
// stop. It also needs KNOT_TEST_KVM_IMAGE.
func TestUpgradeInPlaceKVM(t *testing.T) {
	harness.Feature(t, "admin")
	prev := previousRelease(t)
	if runtime.GOOS != "linux" {
		t.Skip("KVM spaces need a Linux host")
	}
	if os.Getenv("KNOT_TEST_KVM_IMAGE") == "" {
		t.Skip("set KNOT_TEST_KVM_IMAGE to the path of a cloud image (qcow2)")
	}
	restoreDefaultNetwork(t)
	upgradeInPlace(t, prev, "upgrade-kvm", false, true)
}

func upgradeInPlace(t *testing.T, prev, serverName string, kill, kvm bool) {
	ctx, cancel := testCtx(3600)
	defer cancel()
	const (
		domain   = "upgrade.test"
		owner    = "upowner" // not admin: v0.48.3 fails KVM spaces of a user named like an account in the image
		password = "AdminPassw0rd!"
	)
	spacePrefix := uniqueName("it-upg")

	// With a wildcard domain the server answers only for the host in its URL,
	// so that must be a known address that spaces reach too.
	serverCfg := *cfg
	if kvm || serverCfg.ContainerHost == "" {
		serverCfg.ContainerHost = harness.LanIP()
	}
	args := []string{"--files-path", t.TempDir(), "--wildcard-domain", "*." + domain}
	kvmDir := ""
	if kvm {
		serverCfg.Runtime = model.PlatformKvm
		kvmDir = upgradeKVMDir(t)
		args = append(args, "--kvm-images-path", filepath.Join(kvmDir, "vms"))
	}
	spaces := map[string]string{} // the name of each space's container or VM, by space id
	t.Cleanup(func() { removeUpgradeLeftovers(t, spaces, kvmDir) })

	s, err := harness.StartServer(&serverCfg, &harness.Binaries{Server: prev, Previous: true}, serverName, args...)
	if err != nil {
		t.Fatalf("boot the earlier release: %v", err)
	}
	t.Cleanup(s.Stop)
	front := versionMaskingFront(t, s, serverCfg.ContainerHost)
	admin, err := harness.ProvisionAdmin(front, owner, password)
	if err != nil {
		t.Fatalf("provision the earlier release's admin: %v", err)
	}
	// One more user only: Knot Pro without a licence allows two.
	user, err := harness.CreateUser(front, admin, "upguser", harness.TesterPermissions())
	if err != nil {
		t.Fatal(err)
	}
	session := harness.NewAnonClient(front)
	auth, _, err := session.Login(ctx, admin.Email, password, "")
	if err != nil {
		t.Fatal(err)
	}
	session.SetAuthToken(auth.Token)
	if who, err := session.WhoAmI(ctx); err != nil || who.Username != owner {
		t.Fatalf("the browser session on the earlier release: %+v %v", who, err)
	}
	ping, err := admin.Client.Ping(ctx)
	if err != nil {
		t.Fatal(err)
	}
	// knot restarts a running space when its agent is another major.minor.
	agentRestarts := !build.SameMajorMinor(ping.Version, build.Version)
	t.Logf("upgrading %s to %s", ping.Version, build.Version)

	// Something of each kind, whose API paths are compared afterwards.
	paths := []string{"/api/users/" + admin.Id, "/api/users/" + user.Id}
	add := func(kind, id string, err error) string {
		t.Helper()
		if err != nil || id == "" {
			t.Fatalf("create in %s: id %q, %v", kind, id, err)
		}
		paths = append(paths, "/api/"+kind+"/"+id)
		return id
	}
	id, _, err := admin.Client.CreateGroup(ctx, &apiclient.GroupRequest{Name: "devs", MaxSpaces: 3, ComputeUnits: 5})
	group := add("groups", id, err)
	id, _, err = admin.Client.CreateRole(ctx, &apiclient.RoleRequest{Name: "helpers", Permissions: []uint16{model.PermissionManageFiles}})
	add("roles", id, err)
	id, _, err = admin.Client.CreateTemplateVar(ctx, &apiclient.TemplateVarValue{Name: "plain", Value: "plain-value"})
	add("templatevars", id, err)
	id, _, err = admin.Client.CreateTemplateVar(ctx, &apiclient.TemplateVarValue{Name: "secret", Value: "secret-value", Protected: true})
	add("templatevars", id, err)
	script, err := admin.Client.CreateScript(ctx, apiclient.ScriptCreateRequest{Name: "hello", Content: "print('hello')", Active: true, ScriptType: "script", Groups: []string{group}})
	if err != nil {
		t.Fatalf("create script: %v", err)
	}
	add("scripts", script.Id, nil)
	skill, err := admin.Client.CreateSkill(ctx, &apiclient.SkillCreateRequest{Content: "---\nname: kept-skill\ndescription: kept over the upgrade\n---\n\nbody", Active: true})
	if err != nil {
		t.Fatalf("create skill: %v", err)
	}
	add("skill", skill.Id, nil)
	sink, err := admin.Client.CreateEventSink(ctx, apiclient.EventSinkCreateRequest{
		UserId: admin.Id, Name: "hook", Events: []string{"space.*"}, SinkType: "webhook",
		Webhook: &apiclient.WebhookConfig{URL: "http://127.0.0.1:9/hook", Secret: "hook-secret"},
	})
	if err != nil {
		t.Fatalf("create webhook: %v", err)
	}
	add("event-sinks", sink.Id, nil)

	template := &apiclient.TemplateCreateRequest{
		Name: "upgrade-template", Active: true, WithTerminal: true, WithSSH: true, WithRunCommand: true,
		ComputeUnits: 2, StorageUnits: 2, MaxUptimeUnit: "disabled", HealthCheckType: "none",
		Ports:        []model.TemplatePort{{Name: "web", Port: 8080, Protocol: "http"}},
		Jobs:         []model.SpaceJob{{Name: "nightly", Command: "true", Schedule: "0 3 * * *", Enabled: true}},
		CustomFields: []apiclient.CustomFieldDef{{Name: "colour", Default: "red"}},
	}
	if kvm {
		template.Platform = model.PlatformKvm
		template.Job = fmt.Sprintf("image: %q\nmemory: 2G\ncpus: 2\ndisk: 12G\nnetwork:\n  mode: nat\n  bridge: default\n", filepath.Join(kvmDir, "image.qcow2"))
	} else {
		template.Platform = "container"
		template.Volumes = "volumes:\n  ${{ .space.id }}-it-home:\n"
		template.Job = harness.TemplateJobYAML(&serverCfg, harness.TemplateOptions{
			Port:     8080,
			Mounts:   []string{"${{ .space.id }}-it-home:/home"},
			ExtraEnv: []string{"PLAIN=${{ .var.plain }}", "SECRET=${{ .var.secret }}", "COLOUR=${{ .custom.colour }}"},
		})
	}
	templateId, _, err := admin.Client.CreateTemplate(ctx, template)
	add("templates", templateId, err)
	id, _, err = admin.Client.CreateStackDefinition(ctx, &apiclient.StackDefinitionRequest{
		Name: "upgrade-stack", Active: true, Scope: "personal", Spaces: []apiclient.StackDefSpace{{Name: "web", TemplateId: templateId}},
	})
	add("stack-definitions", id, err)

	newSpace := func(u *harness.User, name string, altNames ...model.AltNameEntry) (string, error) {
		id, _, err := u.Client.CreateSpace(ctx, &apiclient.SpaceRequest{
			Name: name, TemplateId: templateId, UserId: u.Id, Shell: "bash", AltNames: altNames,
			CustomFields: []apiclient.CustomFieldValue{{Name: "colour", Value: "blue"}},
		})
		if err != nil {
			return "", err
		}
		spaces[id] = u.Username + "-" + name
		t.Cleanup(func() {
			ctx, cancel := testCtx(30)
			defer cancel()
			if _, err := admin.Client.Ping(ctx); err != nil {
				return // no server to delete it: removeUpgradeLeftovers does
			}
			harness.DeleteSpaceAndWaitGone(t, admin.Client, id)
		})
		return id, nil
	}
	start := func(id string) {
		t.Helper()
		if code, err := admin.Client.StartSpace(ctx, id); err != nil {
			t.Fatalf("start space: %v (status %d)", err, code)
		}
		harness.WaitForSpaceReady(t, front, admin.Client, id)
	}
	run := func(id, command string) string {
		t.Helper()
		return strings.TrimSpace(harness.RunCommand(t, admin.Client, id, 60, command))
	}

	runningName := spacePrefix + "-run"
	running, err := newSpace(admin, runningName, model.AltNameEntry{Name: "shop", Port: 8080})
	add("spaces", running, err)
	stopped, err := newSpace(admin, spacePrefix+"-stop")
	add("spaces", stopped, err)
	shared, err := newSpace(user, spacePrefix+"-shared")
	add("spaces", shared, err)
	if code, err := user.Client.AddShare(ctx, shared, admin.Id); err != nil {
		t.Fatalf("share space: %v (status %d)", err, code)
	}
	// Names differing only by case, which v0.48.3 allows on PostgreSQL.
	upper, err := newSpace(admin, "App")
	if err != nil {
		t.Fatal(err)
	}
	lower, lowerErr := newSpace(admin, "app")

	start(running)
	run(running, "echo running-data > ~/kept && sync")
	start(stopped)
	run(stopped, "echo stopped-data > ~/kept && sync")
	harness.StopSpaceAndWait(t, admin.Client, stopped)

	// webPort serves a page in the running space and gets it at its host
	// under the wildcard domain.
	webPort := func(when string) {
		t.Helper()
		if kvm {
			return
		}
		run(running, "mkdir -p ~/www && echo web-ok > ~/www/index.html && cd ~/www && (nohup python3 -m http.server 8080 >/dev/null 2>&1 &)")
		client := &http.Client{Timeout: 10 * time.Second}
		var got string
		if !waitForCond(60, func() bool {
			req, _ := http.NewRequest("GET", s.BaseURL+"/", nil)
			req.Host = owner + "--" + runningName + "--8080." + domain
			resp, err := client.Do(req)
			if err != nil {
				got = err.Error()
				return false
			}
			defer resp.Body.Close()
			body, _ := io.ReadAll(resp.Body)
			got = resp.Status + " " + string(body)
			return resp.StatusCode == http.StatusOK && strings.TrimSpace(string(body)) == "web-ok"
		}) {
			t.Errorf("web port %s the upgrade: %s", when, got)
		}
	}
	webPort("before")

	files := map[string][]byte{"dir/large.bin": bytes.Repeat([]byte("0123456789abcdef"), 300000)}
	for i := range 10 {
		files[fmt.Sprintf("dir/small-%d.txt", i)] = fmt.Appendf(nil, "file %d", i)
	}
	if _, err := admin.Client.CreateFileBucket(ctx, "data"); err != nil {
		t.Fatalf("create bucket: %v", err)
	}
	for key, data := range files {
		if _, err := admin.Client.PutFileObject(ctx, "data", key, bytes.NewReader(data), int64(len(data)), "", apiclient.FileAttrs{}); err != nil {
			t.Fatalf("put %s: %v", key, err)
		}
	}

	// unchanged fails the test when a value in before is lost or changed.
	unchanged := func(when string, before map[string]string, paths []string) {
		t.Helper()
		var diff []string
		if !waitForCond(30, func() bool {
			diff = lostOrChanged(before, apiValues(t, front, admin.Token, paths))
			return len(diff) == 0
		}) {
			t.Errorf("%s:\n%s", when, strings.Join(diff, "\n"))
		}
	}
	healthy := func() {
		t.Helper()
		ping, err := admin.Client.Ping(ctx) // with the earlier release's token
		if err != nil {
			t.Fatalf("ping: %v\n%s", err, s.LogTail(40))
		}
		mustEqual(t, "server version", ping.Version, build.Version)
	}
	// waitAgent waits for a space's agent to answer, when upgraded only this
	// build's.
	waitAgent := func(id string, upgraded bool) {
		t.Helper()
		want := "knot version "
		if upgraded {
			want += build.Version + " "
		}
		var out string
		var err error
		if !waitForCond(serverCfg.SpaceReadyTimeoutSeconds, func() bool {
			out, err = harness.TryRunCommand(admin.Client, id, 10, "knot --version")
			return err == nil && strings.Contains(out, want)
		}) {
			t.Fatalf("no agent answering %q, last: %q %v\n%s", want, out, err, s.LogTail(60))
		}
	}

	before := apiValues(t, front, admin.Token, paths)
	for _, path := range paths {
		mustEqual(t, "GET "+path, before[path+" status"], "200 OK")
	}

	// The upgrade.
	if err := s.RestartWith(bins, kill); err != nil {
		t.Fatalf("start this build on the earlier release's data: %v", err)
	}
	healthy()
	// BadgerDB and MySQL servers keep sessions in memory.
	if cfg.PostgresDSN != "" || cfg.MySQLDSN == "" && cfg.RedisDSN != "" {
		if who, err := session.WhoAmI(ctx); err != nil || who.Username != owner {
			t.Errorf("the browser session from before the upgrade: %+v %v", who, err)
		}
	}
	waitAgent(running, agentRestarts)
	mustEqual(t, "file in the space running across the upgrade", run(running, "cat ~/kept"), "running-data")
	unchanged("lost or changed by the upgrade", before, paths)

	if lowerErr == nil {
		names := make([]string, 2)
		for i, id := range []string{upper, lower} {
			space, _, err := admin.Client.GetSpace(ctx, id)
			if err != nil {
				t.Fatalf("space with a clashing name: %v", err)
			}
			names[i] = space.Name
		}
		if !slices.Equal(names, []string{"App-1", "app"}) && !slices.Equal(names, []string{"App", "app-1"}) {
			t.Errorf("spaces App and app are now %v, want one of them renamed", names)
		}
	}
	for key, data := range files {
		if got := fetchFile(t, admin.Client, "data", key); !bytes.Equal(got, data) {
			t.Errorf("%s reads back as %d bytes, not the %d written", key, len(got), len(data))
		}
	}
	webPort("after")

	// Both spaces start on this build, and so with its agent.
	start(stopped)
	waitAgent(stopped, true)
	mustEqual(t, "file in the space stopped before the upgrade", run(stopped, "cat ~/kept"), "stopped-data")
	harness.StopSpaceAndWait(t, admin.Client, running)
	start(running)
	waitAgent(running, true)
	mustEqual(t, "file after a stop and start", run(running, "cat ~/kept"), "running-data")
	if !kvm {
		mustEqual(t, "variables and custom field in the space", run(running, "echo $PLAIN $SECRET $COLOUR"), "plain-value secret-value blue")
	}

	// The template still makes spaces, and saves as it is.
	fresh, err := newSpace(admin, spacePrefix+"-new")
	if err != nil {
		t.Fatalf("new space from the earlier release's template: %v", err)
	}
	start(fresh)
	templatePath := []string{"/api/templates/" + templateId}
	before = apiValues(t, front, admin.Token, templatePath)
	if kvm {
		// v0.48.3 hashes a new KVM template before filling in its network
		// fields, which are part of the hash, so its first save changes it.
		delete(before, templatePath[0]+".hash")
	}
	details, _, err := admin.Client.GetTemplate(ctx, templateId)
	if err != nil {
		t.Fatal(err)
	}
	var update apiclient.TemplateUpdateRequest
	if data, err := json.Marshal(details); err != nil {
		t.Fatal(err)
	} else if err := json.Unmarshal(data, &update); err != nil {
		t.Fatal(err)
	}
	if code, err := admin.Client.UpdateTemplate(ctx, templateId, &update); err != nil {
		t.Errorf("save the earlier release's template: %v (status %d)", err, code)
	}
	unchanged("lost or changed by saving the template", before, templatePath)

	if out, err := runBin(bins.Server, s.DataDir, "admin", "file", "fsck", "--server", front.BaseURL, "--token", admin.Token); err != nil {
		t.Errorf("fsck: %v\n%s", err, out)
	}

	// Another restart changes nothing more, the renamed space included.
	paths = append(paths, "/api/spaces/"+upper)
	if lowerErr == nil {
		paths = append(paths, "/api/spaces/"+lower)
	}
	before = apiValues(t, front, admin.Token, paths)
	if err := s.Restart(); err != nil {
		t.Fatalf("second start of this build: %v", err)
	}
	healthy()
	waitAgent(running, true)
	unchanged("lost or changed by a second restart", before, paths)
}

// upgradeIgnored are the fields an upgrade may change.
var upgradeIgnored = map[string]bool{
	// Set again when knot restarts the running space for its new agent.
	"started_at": true,
	// When knot last wrote the record, not something the user set.
	"updated_at": true,
	// v0.48.3 says "Offline Remote Node" for a server without a cluster.
	"node_hostname": true,
	// What the space's agent last reported, not stored: it depends on when
	// the agent connected.
	"has_state": true, "healthy": true, "health_known": true, "resource_usage": true,
	"has_ssh": true, "has_terminal": true, "has_code_server": true, "has_http_vnc": true,
	"has_vscode_tunnel": true, "vscode_tunnel_name": true, "tcp_ports": true, "http_ports": true,
	"http_urls": true, "default_http_port": true, "default_url": true,
}

// apiValues GETs each path and returns every value in the replies by where it
// is, with each reply's status.
func apiValues(t *testing.T, s *harness.Server, token string, paths []string) map[string]string {
	t.Helper()
	values := map[string]string{}
	// Null and empty lists give no value, so one may become the other.
	var walk func(at string, v any)
	walk = func(at string, v any) {
		switch v := v.(type) {
		case nil:
		case map[string]any:
			for name, field := range v {
				if !upgradeIgnored[name] {
					walk(at+"."+name, field)
				}
			}
		case []any:
			for i, item := range v {
				walk(fmt.Sprintf("%s[%d]", at, i), item)
			}
		default:
			values[at] = fmt.Sprint(v)
		}
	}
	for _, path := range paths {
		resp, err := rawGet(s.BaseURL+path, token)
		if err != nil {
			t.Fatalf("GET %s: %v", path, err)
		}
		body := readBody(t, resp)
		resp.Body.Close()
		values[path+" status"] = resp.Status
		var v any
		if err := json.Unmarshal([]byte(body), &v); err != nil {
			t.Fatalf("GET %s: %v: %s", path, err, body)
		}
		walk(path, v)
	}
	return values
}

// lostOrChanged lists the values of before that after lacks or has
// different. Values only in after are fields added since.
func lostOrChanged(before, after map[string]string) []string {
	var diff []string
	for at, was := range before {
		if now, ok := after[at]; !ok {
			diff = append(diff, fmt.Sprintf("%s: %q is gone", at, was))
		} else if now != was {
			diff = append(diff, fmt.Sprintf("%s: %q became %q", at, was, now))
		}
	}
	slices.Sort(diff)
	return diff
}

// upgradeKVMDir makes a folder holding a copy of the cloud image. It is under
// /tmp as libvirt's qemu user must reach it, and a copy as libvirt can change
// the owner of the files a VM uses. removeUpgradeLeftovers removes it.
func upgradeKVMDir(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "knot-it-upgrade-")
	if err != nil {
		t.Fatal(err)
	}
	image := filepath.Join(dir, "image.qcow2")
	out, err := exec.Command("cp", "--reflink=auto", os.Getenv("KNOT_TEST_KVM_IMAGE"), image).CombinedOutput()
	if err == nil {
		err = os.Chmod(image, 0o644)
	}
	if err == nil {
		err = os.Chmod(dir, 0o755)
	}
	if err != nil {
		os.RemoveAll(dir)
		t.Fatalf("copy KNOT_TEST_KVM_IMAGE: %v %s", err, out)
	}
	return dir
}

// removeUpgradeLeftovers removes what deleting the spaces left behind, once
// the server has stopped, and fails the test for a volume or VM. It is all
// that cleans up when the upgraded server doesn't start.
func removeUpgradeLeftovers(t *testing.T, spaces map[string]string, kvmDir string) {
	if kvmDir == "" {
		command, remove := cfg.Runtime, []string{"rm", "-f", "-v"}
		if command == "apple" {
			command, remove = "container", []string{"rm", "-f"}
		}
		for id, name := range spaces {
			exec.Command(command, append(remove, name)...).Run()
			for _, volume := range runtimeVolumes(t, id) {
				t.Errorf("volume %s was left behind", volume)
				exec.Command(command, "volume", "rm", volume).Run()
			}
		}
		return
	}

	virsh := func(args ...string) string {
		out, _ := exec.Command("virsh", append([]string{"--connect", "qemu:///system"}, args...)...).Output()
		return string(out)
	}
	domains := strings.Fields(virsh("list", "--all", "--name"))
	for _, name := range spaces {
		if slices.Contains(domains, name) {
			t.Errorf("libvirt domain %s was left behind", name)
			virsh("destroy", name)
			virsh("undefine", name)
		}
	}
	// virt-install makes storage pools for the folders it uses.
	for _, pool := range strings.Fields(virsh("pool-list", "--all", "--name")) {
		if xml := virsh("pool-dumpxml", pool); strings.Contains(xml, "<path>"+kvmDir+"/") || strings.Contains(xml, "<path>"+kvmDir+"<") {
			virsh("pool-destroy", pool)
			virsh("pool-undefine", pool)
		}
	}
	if err := os.RemoveAll(kvmDir); err != nil {
		t.Errorf("remove %s: %v", kvmDir, err)
	}
}
