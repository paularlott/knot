//go:build integration

package suites

import (
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/paularlott/knot/integration-tests/harness"
)

// zoneQuiet is how long the other zone is watched after a server is killed: it is
// found dead some 10 seconds later, and may count for the size of a zone until 40
// seconds after that.
const zoneQuiet = 70 * time.Second

// zoneMember is a server of one of the zones, with a space of its own.
type zoneMember struct {
	*harness.Server
	u         *harness.User
	id, space string
	from      int // where its log was at the kill
}

// TestClusterTwoZones has one cluster of two zones, of three and of two servers,
// each of which needs two for a leader. The leader of the first is killed. The two
// left elect another. The second zone, which can't spare a server, goes on under
// the same leader without noticing, and starts and stops spaces all the while.
func TestClusterTwoZones(t *testing.T) {
	harness.Feature(t, "cluster-gossip")
	t.Setenv("KNOT_TEST_LOG_TIMES", "1")
	z := newLostZone(t)
	names := []string{"zonesonea", "zonesoneb", "zonesonec", "zonestwoa", "zonestwob"}
	t.Cleanup(func() { // after the servers have stopped
		for _, name := range names {
			harness.RemoveSpaceContainer(cfg, "admin-"+name)
		}
	})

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
		// Each server has a URL of its own, and so each zone has.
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
	first := servers[0]
	for i, s := range servers {
		s.id = z.nodeId(first.u, ports[i])
	}
	one, two := servers[:3], servers[3:]

	// leader waits for one server of a zone, and no other of it, to lead.
	leader := func(zone []*zoneMember) (*zoneMember, error) {
		var leading []*zoneMember
		if !waitForCond(60, func() bool {
			leading = nil
			for _, s := range zone {
				if leads(serverLog(s.Server, s.from)) {
					leading = append(leading, s)
				}
			}
			return len(leading) == 1
		}) {
			return nil, fmt.Errorf("%d servers lead a zone, want 1", len(leading))
		}
		return leading[0], nil
	}

	template, err := harness.CreateTemplate(first.Server, first.u.Client, uniqueName("it_zones"), harness.TemplateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	for i, s := range servers {
		if !waitForCond(60, func() bool { _, _, err := s.u.Client.GetTemplate(z.ctx, template); return err == nil }) {
			t.Fatalf("the template never reached %s", s.Name)
		}
		s.space = z.space(s.Server, s.u, names[i], template, s.id)
		if code, err := s.u.Client.StopSpace(z.ctx, s.space); err != nil {
			t.Fatalf("stop the space of %s: %v (status %d)", s.Name, err, code)
		}
		if err := z.waitState(s.u, s.space, false); err != nil {
			t.Fatalf("%s: %v", s.Name, err)
		}
	}

	killed, err := leader(one)
	if err != nil {
		t.Fatalf("the first zone: %v", err)
	}
	leaderTwo, err := leader(two)
	if err != nil {
		t.Fatalf("the second zone: %v", err)
	}
	// Every server shows both zones' leaders, the ones that lead by their logs.
	show := func(when string, by []*zoneMember, leaderOne *zoneMember) {
		t.Helper()
		for _, s := range by {
			if err := z.waitLeaders(s.u, map[string]string{cfg.Zone + "-one": leaderOne.id, cfg.Zone + "-two": leaderTwo.id}); err != nil {
				t.Errorf("%s, on %s: %v", when, s.Name, err)
			}
		}
	}
	show("before the kill", servers, killed)
	left := slices.DeleteFunc(slices.Clone(one), func(s *zoneMember) bool { return s == killed })
	for _, s := range servers {
		s.from = len(serverLog(s.Server, 0))
	}

	// The second zone's servers start and stop their spaces from the kill on.
	began := time.Now()
	killed.Kill()
	done := make(chan struct{})
	var wg sync.WaitGroup
	var mu sync.Mutex
	worked, failed := map[string]int{}, []string{}
	asked := time.Now()
	for _, s := range two {
		wg.Go(func() {
			for {
				at := time.Since(began).Round(time.Second)
				err := z.startStop(s.u, s.space, false)
				mu.Lock()
				if err != nil {
					failed = append(failed, fmt.Sprintf("%s, %v after the kill: %v", s.Name, at, err))
				} else {
					worked[s.Name]++
				}
				mu.Unlock()
				select {
				case <-done:
					return
				default:
				}
			}
		})
	}
	newLeader, errOne := leader(left)
	if errOne == nil {
		for _, s := range left {
			if err := z.startStop(s.u, s.space, true); err != nil {
				errOne = fmt.Errorf("on %s, with %s leading: %w", s.Name, newLeader.Name, err)
				break
			}
		}
	}
	time.Sleep(time.Until(began.Add(zoneQuiet)))
	close(done)
	wg.Wait()

	// The first zone: its leader is gone, and it has another.
	if errOne != nil {
		t.Errorf("the first zone, after its leader was killed: %v", errOne)
	} else {
		for _, s := range left {
			if log := serverLog(s.Server, s.from); !strings.Contains(log, "lost leader") && !strings.Contains(log, "Leader node is down") {
				t.Errorf("%s never lost the leader %s: the wrong server was killed", s.Name, killed.Name)
			}
		}
		led, err := loggedAt(serverLog(newLeader.Server, newLeader.from), "became leader", asked)
		if err != nil {
			t.Error(err)
		} else if !asked.Before(led) {
			t.Error("the second zone was asked for nothing while the first had no leader: too late for this to test anything")
		}
		t.Logf("%s was killed; %s led %v later", killed.Name, newLeader.Name, led.Sub(began).Round(time.Millisecond))
	}

	if errOne == nil {
		show("after the kill", slices.Concat(left, two), newLeader)
	}

	// The second zone: it saw the server go, and nothing changed.
	for _, f := range failed {
		t.Errorf("the second zone: %s", f)
	}
	t.Logf("the second zone's starts and stops that worked: %v", worked)
	for _, s := range two {
		if worked[s.Name] < 2 {
			t.Errorf("%s started and stopped its space %d times, want at least 2", s.Name, worked[s.Name])
		}
		nodes, _, err := s.u.Client.GetClusterInfo(z.ctx)
		if err != nil {
			t.Errorf("%s: %v", s.Name, err)
			continue
		}
		for _, n := range *nodes {
			if n.Id == killed.id && strings.EqualFold(n.State, "alive") {
				t.Errorf("%s still has %s alive %v after it was killed", s.Name, killed.Name, zoneQuiet)
			}
		}
		for line := range strings.Lines(serverLog(s.Server, s.from)) {
			for _, bad := range []string{
				"stepping down as leader", "became leader", "elected leader", "following leader", "lost leader", "leader node is down",
				"no locks can be taken yet", "failed to lock", "failed to release resource lock",
			} {
				if strings.Contains(strings.ToLower(line), bad) {
					t.Errorf("%s logged since the first zone's leader was killed: %s", s.Name, strings.TrimSpace(line))
				}
			}
		}
		if got := leads(serverLog(s.Server, 0)); got != (s == leaderTwo) {
			t.Errorf("%s leads the second zone: %v, before the kill: %v", s.Name, got, s == leaderTwo)
		}
		if err := z.startStop(s.u, s.space, true); err != nil {
			t.Errorf("the second zone, at the end, on %s: %v", s.Name, err)
		}
	}
}
