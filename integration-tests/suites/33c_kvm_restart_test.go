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
	"time"

	"github.com/paularlott/knot/apiclient"
	"github.com/paularlott/knot/integration-tests/harness"
	"github.com/paularlott/knot/internal/database/model"
)

// TestKVMSpacesRestart checks that after a restart of the host, which leaves
// every VM off, the server starts the KVM spaces that were running, a
// restricted one with its network limits, and leaves alone the one that was
// stopped and the one still running. The restart is played by killing the
// server and switching two VMs off while it is down.
func TestKVMSpacesRestart(t *testing.T) {
	harness.Feature(t, "restricted-spaces")
	if runtime.GOOS != "linux" {
		t.Skip("KVM spaces need a Linux host")
	}
	if cfg.KVMImage == "" {
		t.Skip("set KNOT_TEST_KVM_IMAGE to the path of a cloud image (qcow2)")
	}

	networkFound := restoreDefaultNetwork(t)
	dir := upgradeKVMDir(t)
	prefix := uniqueName("it-kvm")
	kinds := []string{"nat", "stopped", "iso", "isorun"}
	domain := map[string]string{}
	var domains []string
	for _, kind := range kinds {
		domain[kind] = "admin-" + prefix + "-" + kind
		domains = append(domains, domain[kind])
	}
	// Runs once the server has stopped, and before the network is put back.
	t.Cleanup(func() { removeKVMLeftovers(t, dir, domains...) })

	kvmCfg := *cfg
	kvmCfg.Runtime = model.PlatformKvm
	kvmCfg.ContainerHost = harness.LanIP()
	s, err := harness.StartServer(&kvmCfg, bins, "kvm-restart",
		"--restricted-vsock-port", fmt.Sprint(freeVsockPort(t)), "--kvm-images-path", filepath.Join(dir, "vms"))
	if err != nil {
		t.Fatalf("boot kvm-restart server: %v", err)
	}
	t.Cleanup(s.Stop)
	admin, err := harness.ProvisionAdmin(s, "admin", "AdminPassw0rd!")
	if err != nil {
		t.Fatal(err)
	}

	createTemplate := func(name, network string) string {
		t.Helper()
		ctx, cancel := testCtx(30)
		defer cancel()
		id, _, err := admin.Client.CreateTemplate(ctx, &apiclient.TemplateCreateRequest{
			Name: uniqueName(name), Platform: model.PlatformKvm, Active: true, WithRunCommand: true,
			Job:           fmt.Sprintf("image: %q\nmemory: 2G\ncpus: 2\ndisk: 12G\n%s", filepath.Join(dir, "image.qcow2"), network),
			MaxUptimeUnit: "disabled", HealthCheckType: "none",
		})
		if err != nil {
			t.Fatalf("create KVM template %s: %v", name, err)
		}
		return id
	}
	nat := createTemplate("it_kvm_nat", "network:\n  mode: nat\n  bridge: default\n")
	iso := createTemplate("it_kvm_iso", fmt.Sprintf("restrictions:\n  network:\n    allow:\n      - %q\n", allowedSite+":443"))
	template := map[string]string{"nat": nat, "stopped": nat, "iso": iso, "isorun": iso}

	id := map[string]string{}
	for _, kind := range kinds {
		spaceId := harness.CreateSpace(t, admin.Client, prefix+"-"+kind, template[kind], admin.Id)
		id[kind] = spaceId
		// Waits until the VM and its files are gone, before the server stops.
		t.Cleanup(func() { harness.DeleteSpaceAndWaitGone(t, admin.Client, spaceId) })
	}
	const bootIdCommand = "cat /proc/sys/kernel/random/boot_id"
	bootId := map[string]string{}
	for _, kind := range kinds {
		harness.WaitForSpaceReady(t, s, admin.Client, id[kind])
		harness.RunCommand(t, admin.Client, id[kind], 60, "echo marker-"+kind+" > ~/marker && sync")
		if bootId[kind] = strings.TrimSpace(harness.RunCommand(t, admin.Client, id[kind], 30, bootIdCommand)); bootId[kind] == "" {
			t.Fatalf("space %s has no boot id", kind)
		}
	}

	domainState := func(kind string) string {
		out, err := virshRun("domstate", domain[kind])
		if err != nil {
			return err.Error()
		}
		return strings.TrimSpace(out)
	}
	harness.StopSpaceAndWait(t, admin.Client, id["stopped"])
	// Shutting a VM down can take longer than that waits.
	if !waitForCond(120, func() bool {
		ctx, cancel := testCtx(15)
		defer cancel()
		space, _, err := admin.Client.GetSpace(ctx, id["stopped"])
		return err == nil && !space.IsDeployed && !space.IsPending && domainState("stopped") == "shut off"
	}) {
		t.Fatalf("space not stopped, its VM is %q", domainState("stopped"))
	}

	networkStopped := false
	err = s.CrashWith(func() {
		for _, kind := range []string{"nat", "iso"} {
			if _, err := virshRun("destroy", domain[kind]); err != nil {
				t.Error(err)
			}
			if state := domainState(kind); state != "shut off" {
				t.Errorf("VM of space %s is %q after it was switched off", kind, state)
			}
		}
		// A restart of the host leaves the network off too, unless it is set
		// to start by itself.
		if !networkFound {
			networkStopped = stopDefaultNetwork(t, domain["isorun"])
		}
	})
	started := time.Now()
	if err != nil {
		t.Fatal(err)
	}
	if t.Failed() {
		return
	}
	if !networkStopped {
		t.Log("the libvirt network default was left alone: not checked that knot starts it")
	}

	// waitBoot returns the space's boot id once its agent answers.
	waitBoot := func(kind string, until time.Time) string {
		t.Helper()
		var out string
		var err error
		if !waitForCond(int(time.Until(until).Seconds()), func() bool {
			out, err = harness.TryRunCommand(admin.Client, id[kind], 10, bootIdCommand)
			out = strings.TrimSpace(out)
			return err == nil && out != ""
		}) {
			t.Fatalf("space %s doesn't answer after the restart: %v, its VM is %q\nserver log tail:\n%s", kind, err, domainState(kind), s.LogTail(60))
		}
		return out
	}
	for _, kind := range []string{"nat", "iso"} {
		if got := waitBoot(kind, started.Add(5*time.Minute)); got == bootId[kind] {
			t.Errorf("space %s has the boot id it had before its VM was switched off", kind)
		}
		mustContain(t, "marker in space "+kind, harness.RunCommand(t, admin.Client, id[kind], 30, "cat ~/marker"), "marker-"+kind)
		t.Logf("space %s is back %.0fs after the server's start", kind, time.Since(started).Seconds())
	}
	if networkStopped {
		if active, err := defaultNetworkActive(); err != nil || !active {
			t.Errorf("libvirt network default was not started again (error %v)", err)
		}
	}

	if links := harness.RunCommand(t, admin.Client, id["iso"], 30, "ls /sys/class/net"); strings.TrimSpace(links) != "lo" {
		t.Errorf("restricted KVM space has network devices after the restart: %q", links)
	}
	checkAllowedSite(t, admin.Client, id["iso"])
	mustContain(t, "no direct route", harness.RunCommand(t, admin.Client, id["iso"], 30,
		"curl -s -o /dev/null -w 'direct=%{http_code}\n' --noproxy '*' --max-time 5 https://1.1.1.1/ || true"), "direct=000")
	mustContain(t, "site fetched by the nat space", harness.RunCommand(t, admin.Client, id["nat"], 60,
		"curl -sS -o /dev/null -w 'status=%{http_code}\n' --max-time 40 https://"+allowedSite+"/ 2>&1 || true"), "status=200")

	// The server waits before it starts a VM it finds off, so one started
	// wrongly may only show now.
	time.Sleep(time.Until(started.Add(40 * time.Second)))
	if got := waitBoot("isorun", time.Now().Add(time.Minute)); got != bootId["isorun"] {
		t.Errorf("the space that was still running was restarted: boot id %s, was %s", got, bootId["isorun"])
	}
	if state := domainState("stopped"); state != "shut off" {
		t.Errorf("VM of the stopped space is %q after the restart, want shut off", state)
	}
}

// virshRun runs virsh on the system's libvirt and returns its output.
func virshRun(args ...string) (string, error) {
	cmd := exec.Command("virsh", append([]string{"--connect", "qemu:///system"}, args...)...)
	cmd.Env = append(os.Environ(), "LC_ALL=C")
	out, err := cmd.CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("virsh %s: %w %s", strings.Join(args, " "), err, out)
	}
	return string(out), nil
}

// defaultNetworkActive reports whether the libvirt network "default" is on.
func defaultNetworkActive() (bool, error) {
	out, err := virshRun("net-list", "--name")
	return slices.Contains(strings.Fields(out), "default"), err
}

// restoreDefaultNetwork has the libvirt network "default", which knot starts
// for a NAT space, stopped again at the end of the test if it is off now. It
// reports whether it is on, or that can't be told. Call it before
// registering the clean-up of the test's VMs, which must run first.
func restoreDefaultNetwork(t *testing.T) (found bool) {
	t.Helper()
	active, err := defaultNetworkActive()
	if err != nil {
		t.Logf("leaving the libvirt network default as it ends: %v", err)
		return true
	}
	if !active {
		t.Cleanup(func() { stopDefaultNetwork(t) })
	}
	return active
}

// stopDefaultNetwork stops the libvirt network "default", unless a VM other
// than the test's own is on, which may be using it, and reports whether it
// did. Only for a test that found the network off.
func stopDefaultNetwork(t *testing.T, own ...string) bool {
	t.Helper()
	out, err := virshRun("list", "--name")
	if err != nil {
		t.Errorf("libvirt network default left as it is: %v", err)
		return false
	}
	for _, name := range strings.Split(out, "\n") {
		if name = strings.TrimSpace(name); name != "" && !slices.Contains(own, name) {
			t.Logf("libvirt network default left as it is: VM %s is on", name)
			return false
		}
	}
	if active, err := defaultNetworkActive(); err != nil || !active {
		return false
	}
	if _, err := virshRun("net-destroy", "default"); err != nil {
		t.Error(err)
		return false
	}
	return true
}
