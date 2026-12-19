package kvm

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/paularlott/knot/internal/container/runtime"
	"github.com/paularlott/knot/internal/database/model"
	"github.com/paularlott/knot/internal/egress"
)

// Restricted KVM spaces. The VM has no NIC: virt-install gets --network none
// and a vsock device, the agent dials the server's relay on the host
// (KNOT_AGENT_DIAL=vsock:2:<port>), and everything else leaves through the
// agent's egress proxy, whose policy the server enforces. The agent cannot
// be downloaded, so it rides on the cloud-init seed ISO.

// checkRestriction decides whether the VM runs restricted (see
// egress.StartRestrictions) and refuses what contradicts having no network,
// or what this node cannot run. It sets spec.netRestricted.
func checkRestriction(job string, template *model.Template, spec *jobSpec) error {
	restrictions, err := egress.StartRestrictions(template, job)
	if err != nil {
		return err
	}
	if restrictions == nil {
		if template.IsKvmNoNetwork() {
			// The template was saved restricted but no longer is: a VM
			// with no network and no restriction is never what was meant.
			return fmt.Errorf("the template has no network but is not restricted")
		}
		return nil
	}
	// Host devices are passed through as the template asks: they are the
	// template author's choice.
	spec.netRestricted = true
	if template.KvmNetworkMode != "" && !template.IsKvmNoNetwork() {
		return fmt.Errorf("a restricted virtual machine cannot have a network block")
	}
	if reason := runtime.NetRestrictionUnavailableReason(model.PlatformKvm); reason != "" {
		return errors.New(reason)
	}
	return nil
}

// waitOnlineDropin makes systemd-networkd-wait-online succeed at once. A
// VM without a NIC otherwise waits out its whole timeout (two minutes on
// Ubuntu) before network-online.target, which cloud-init's final stage,
// the one that enables the agent on first boot, is ordered after. It is
// handed to the guest's systemd (v256 and later) as a system credential in
// an SMBIOS OEM string, so it applies from the very first boot; guests
// whose systemd ignores it just boot slower. cloud-init's bootcmd can't do
// this: its presence makes cloud-init itself wait for the network.
const waitOnlineDropin = "[Service]\nExecStart=\nExecStart=/bin/true\n"

// networkArgs are the virt-install options for the VM's network: the NIC
// and the guest-agent channel, or for a restricted VM (attach nil) no NIC,
// a vsock device with a CID libvirt picks, and the network wait disabled.
func networkArgs(attach *attachment) []string {
	if attach == nil {
		return []string{
			"--network", "none",
			"--vsock", "cid.auto=yes",
			"--sysinfo", "oemStrings.entry0=io.systemd.credential.binary:systemd.unit-dropin.systemd-networkd-wait-online.service=" +
				base64.StdEncoding.EncodeToString([]byte(waitOnlineDropin)),
		}
	}
	return []string{
		"--network", attach.arg(),
		// The guest-agent channel is what qemu-guest-agent (installed by
		// cloud-init) talks over; without it 'virsh domifaddr --source
		// agent' can never see the VM's static address.
		"--channel", "unix,target_type=virtio,name=org.qemu.guest_agent.0",
	}
}

// cloudInitFor builds the VM's seed content, with the agent archive on it
// when the VM is restricted.
func (c *KVMClient) cloudInitFor(template *model.Template, space *model.Space, user *model.User, spec *jobSpec, plan *networkPlan) (*cloudInitData, error) {
	data := buildCloudInit(template, space, user, spec, plan)
	if !spec.netRestricted {
		return data, nil
	}
	return withAgentArchive(data)
}

// vsockCIDPattern finds the guest CID libvirt assigned in a domain's XML,
// e.g. <cid auto='yes' address='3'/>.
var vsockCIDPattern = regexp.MustCompile(`<cid\b[^>]*\baddress=['"](\d+)['"]`)

func parseVsockCID(domainXML string) (uint32, error) {
	m := vsockCIDPattern.FindStringSubmatch(domainXML)
	if m == nil {
		return 0, fmt.Errorf("no vsock device")
	}
	cid, err := strconv.ParseUint(m[1], 10, 32)
	if err != nil {
		return 0, err
	}
	return uint32(cid), nil
}

// domainCID returns the vsock CID of a running domain.
func (c *KVMClient) domainCID(ctx context.Context, domain string) (uint32, error) {
	xml, err := c.runVirsh(ctx, "dumpxml", domain)
	if err != nil {
		return 0, err
	}
	return parseVsockCID(xml)
}

var (
	cidMu      sync.Mutex
	cidDomains = map[uint32]string{}
	// scanMu serialises scans of the running domains; cidScanned is when
	// the last one ran.
	scanMu     sync.Mutex
	cidScanned time.Time
)

func rememberCID(cid uint32, domain string) {
	cidMu.Lock()
	cidDomains[cid] = domain
	cidMu.Unlock()
}

func lookupCID(cid uint32) (string, bool) {
	cidMu.Lock()
	defer cidMu.Unlock()
	name, ok := cidDomains[cid]
	return name, ok
}

// DomainForCID names the local domain a vsock peer CID belongs to, for the
// relay's log. A CID not seen yet (the domain started before this server)
// triggers a scan of the running domains, at most every 30 seconds;
// lookups during a scan wait for it.
func DomainForCID(cid uint32) string {
	if name, ok := lookupCID(cid); ok {
		return name
	}
	scanMu.Lock()
	defer scanMu.Unlock()
	if name, ok := lookupCID(cid); ok || time.Since(cidScanned) < 30*time.Second {
		return name
	}
	cidScanned = time.Now()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	c := NewClient()
	out, err := c.runVirsh(ctx, "list", "--state-running", "--name")
	if err != nil {
		return ""
	}
	for _, domain := range strings.Split(out, "\n") {
		if domain = strings.TrimSpace(domain); domain == "" {
			continue
		}
		if id, err := c.domainCID(ctx, domain); err == nil {
			rememberCID(id, domain)
		}
	}
	name, _ := lookupCID(cid)
	return name
}

// restrictedDomainNeedsRedefine reports whether an existing domain must be
// redefined before a restricted space boots in it: it has a NIC, a host
// device the template doesn't pass through, or no vsock device. The template hash normally catches a change
// to restriction, but a domain from the space's earlier life may differ;
// redefining makes it again from the current template, over the same
// disk. A domain that cannot be read is redefined.
func (c *KVMClient) restrictedDomainNeedsRedefine(ctx context.Context, domain string, spec *jobSpec) bool {
	if !spec.netRestricted {
		return false
	}
	xml, err := c.runVirsh(ctx, "dumpxml", domain)
	if err != nil {
		return true
	}
	strayHostdev := len(spec.Devices) == 0 && strings.Contains(xml, "<hostdev")
	if strings.Contains(xml, "<interface") || strayHostdev || !strings.Contains(xml, "<vsock") {
		c.logger.Info("existing domain is not restricted, redefining it", "domain", domain)
		return true
	}
	return false
}
