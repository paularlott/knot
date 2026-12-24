//go:build integration

package suites

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/paularlott/knot/apiclient"
	"github.com/paularlott/knot/integration-tests/harness"
	"github.com/paularlott/knot/internal/database/model"
	"github.com/paularlott/knot/internal/util/vsock"
)

// TestRestrictedKVMSpace checks the network of a restricted KVM space, on a
// server of its own with only the KVM backend.
func TestRestrictedKVMSpace(t *testing.T) {
	harness.Feature(t, "restricted-spaces")
	if runtime.GOOS != "linux" {
		t.Skip("KVM spaces need a Linux host")
	}
	if cfg.KVMImage == "" {
		t.Skip("set KNOT_TEST_KVM_IMAGE to the path of a cloud image (qcow2)")
	}

	// libvirt's qemu user must reach the image and the VM's disk, which it
	// may not under a home folder or t.TempDir(). The image is copied, as
	// libvirt can change the owner of the files a VM uses.
	dir, err := os.MkdirTemp("/tmp", "knot-it-kvm-")
	if err != nil {
		t.Fatal(err)
	}
	// The folder's random name names the space, and so its libvirt domain.
	name := strings.TrimPrefix(filepath.Base(dir), "knot-")
	// Runs last, once the server has stopped.
	t.Cleanup(func() { removeKVMLeftovers(t, dir, "admin-"+name) })
	if err := os.Chmod(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	image := filepath.Join(dir, "image.qcow2")
	if out, err := exec.Command("cp", "--reflink=auto", cfg.KVMImage, image).CombinedOutput(); err != nil {
		t.Fatalf("copy KNOT_TEST_KVM_IMAGE: %v %s", err, out)
	}
	if err := os.Chmod(image, 0o644); err != nil {
		t.Fatal(err)
	}

	kvmCfg := *cfg
	kvmCfg.Runtime = model.PlatformKvm
	kvmCfg.ContainerHost = harness.LanIP()
	s, err := harness.StartServer(&kvmCfg, bins, "restricted-kvm",
		"--restricted-vsock-port", fmt.Sprint(freeVsockPort(t)), "--kvm-images-path", filepath.Join(dir, "vms"))
	if err != nil {
		t.Fatalf("boot restricted-kvm server: %v", err)
	}
	t.Cleanup(s.Stop)
	admin, err := harness.ProvisionAdmin(s, "admin", "AdminPassw0rd!")
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := testCtx(30)
	defer cancel()
	tpl, _, err := admin.Client.CreateTemplate(ctx, &apiclient.TemplateCreateRequest{
		Name: uniqueName("it_iso_kvm"), Platform: model.PlatformKvm, Active: true, WithRunCommand: true,
		Job: fmt.Sprintf("image: %q\nmemory: 2G\ncpus: 2\ndisk: 12G\nrestrictions:\n  network:\n    allow:\n      - %q\n",
			image, allowedSite+":443"),
		MaxUptimeUnit: "disabled", HealthCheckType: "none",
	})
	if err != nil {
		t.Fatalf("create KVM template: %v", err)
	}
	id := harness.CreateSpace(t, admin.Client, name, tpl, admin.Id)
	// Waits until the VM and its files are gone, before the server stops.
	t.Cleanup(func() { harness.DeleteSpaceAndWaitGone(t, admin.Client, id) })
	harness.WaitForSpaceReady(t, s, admin.Client, id)

	links := harness.RunCommand(t, admin.Client, id, 30, "ls /sys/class/net")
	if strings.TrimSpace(links) != "lo" {
		t.Fatalf("restricted KVM space has network devices: %q", links)
	}
	checkAllowedSite(t, admin.Client, id)
	out := harness.RunCommand(t, admin.Client, id, 60,
		"curl -s -o /dev/null -w 'direct=%{http_code}\n' --noproxy '*' --max-time 5 https://1.1.1.1/ || true; "+
			"curl -s -o /dev/null -w 'knot=%{http_code}\n' --max-time 20 "+s.ContainerBaseURL+"/health || true")
	mustContain(t, "no direct route", out, "direct=000")
	mustContain(t, "knot server through the proxy", out, "knot=200")
}

// freeVsockPort returns a vsock port nothing on this host listens on.
func freeVsockPort(t *testing.T) int {
	t.Helper()
	var err error
	for range 20 {
		var port int
		if port, err = harness.FreePort(); err != nil {
			break
		}
		l, lerr := vsock.Listen(uint32(port))
		if lerr == nil {
			l.Close()
			return port
		}
		err = lerr
	}
	t.Fatalf("no free vsock port: %v", err)
	return 0
}

// removeKVMLeftovers removes dir and fails the test if knot left a domain,
// or a storage pool inside dir, in libvirt, removing them too. Nothing else
// in libvirt is touched.
func removeKVMLeftovers(t *testing.T, dir string, domains ...string) {
	virsh := func(args ...string) string {
		out, err := exec.Command("virsh", append([]string{"--connect", "qemu:///system"}, args...)...).CombinedOutput()
		if err != nil {
			t.Logf("virsh %s: %v %s", strings.Join(args, " "), err, out)
		}
		return string(out)
	}
	found := strings.Fields(virsh("list", "--all", "--name"))
	for _, domain := range domains {
		if slices.Contains(found, domain) {
			t.Errorf("libvirt domain %s was left behind", domain)
			virsh("destroy", domain)
			virsh("undefine", domain)
		}
	}
	for _, pool := range strings.Split(virsh("pool-list", "--all", "--name"), "\n") {
		if pool = strings.TrimSpace(pool); pool == "" {
			continue
		}
		if xml := virsh("pool-dumpxml", pool); strings.Contains(xml, "<path>"+dir+"/") || strings.Contains(xml, "<path>"+dir+"<") {
			t.Errorf("libvirt storage pool %s was left behind", pool)
			virsh("pool-destroy", pool)
			virsh("pool-undefine", pool)
		}
	}
	if err := os.RemoveAll(dir); err != nil {
		t.Errorf("remove %s: %v", dir, err)
	}
}
