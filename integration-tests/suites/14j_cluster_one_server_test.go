//go:build integration

package suites

import (
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/paularlott/knot/apiclient"
	"github.com/paularlott/knot/integration-tests/harness"
)

// serverLog returns what a server has logged since its log was from bytes long.
func serverLog(s *harness.Server, from int) string {
	log := s.LogTail(1 << 30)
	return log[min(from, len(log)):]
}

// leads reports whether a log says that its server leads the zone at its end.
func leads(log string) bool {
	return strings.LastIndex(log, "became leader") > strings.LastIndex(log, "stepping down as leader")
}

// loggedAt returns when a text was first logged, by a server started with
// KNOT_TEST_LOG_TIMES set, within a few hours of near.
func loggedAt(log, text string, near time.Time) (time.Time, error) {
	for line := range strings.Lines(log) {
		if !strings.Contains(line, text) {
			continue
		}
		clock, _, _ := strings.Cut(line, " ")
		at, err := time.ParseInLocation("2006-01-02 15:04:05.000", near.Format("2006-01-02 ")+clock, time.Local)
		if err != nil {
			return at, err
		}
		if at.Before(near.Add(-12 * time.Hour)) {
			at = at.AddDate(0, 0, 1) // past midnight
		}
		return at, nil
	}
	return time.Time{}, fmt.Errorf("%q was never logged", text)
}

// shownLeaders returns the ids of the servers that u's shows as leaders, by zone.
func (z *lostZone) shownLeaders(u *harness.User) (map[string]string, error) {
	nodes, code, err := u.Client.GetClusterInfo(z.ctx)
	if err != nil {
		return nil, fmt.Errorf("cluster info: %w (status %d)", err, code)
	}
	leaders := map[string]string{}
	for _, n := range *nodes {
		if !n.Leader {
			continue
		}
		zone := n.Metadata["zone"]
		if other := leaders[zone]; other != "" {
			return nil, fmt.Errorf("%s and %s are both shown as the leader of %s", other, n.Id, zone)
		}
		if n.State != "Alive" {
			return nil, fmt.Errorf("the leader of %s is shown as %s", zone, n.State)
		}
		leaders[zone] = n.Id
	}
	return leaders, nil
}

// waitLeaders waits for u's server to show the leaders given, by zone. It never
// shows two in one zone meanwhile.
func (z *lostZone) waitLeaders(u *harness.User, want map[string]string) error {
	for end := time.Now().Add(20 * time.Second); ; time.Sleep(250 * time.Millisecond) {
		got, err := z.shownLeaders(u)
		if err != nil {
			return err
		}
		if maps.Equal(got, want) {
			return nil
		}
		if time.Now().After(end) {
			return fmt.Errorf("the leaders shown are %v, want %v", got, want)
		}
	}
}

// waitState waits for a space to run, or to have stopped.
func (z *lostZone) waitState(u *harness.User, space string, running bool) error {
	for end := time.Now().Add(time.Minute); ; time.Sleep(250 * time.Millisecond) {
		s, _, err := u.Client.GetSpace(z.ctx, space)
		if err == nil && s.IsDeployed == running && !s.IsPending {
			return nil
		}
		if time.Now().After(end) {
			return fmt.Errorf("the space isn't running %v after a minute: %+v, %v", running, s, err)
		}
	}
}

// startStop starts a space, asking once, and stops it again, having had it
// answer a command in between if answer is set.
func (z *lostZone) startStop(u *harness.User, space string, answer bool) error {
	if code, err := u.Client.StartSpace(z.ctx, space); err != nil {
		return fmt.Errorf("start refused: %w (status %d)", err, code)
	}
	return z.startedStop(u, space, answer)
}

// startedStop is startStop for a space whose start was asked for.
func (z *lostZone) startedStop(u *harness.User, space string, answer bool) error {
	if err := z.waitState(u, space, true); err != nil {
		return fmt.Errorf("start: %w", err)
	}
	if answer && !waitForCond(cfg.SpaceReadyTimeoutSeconds, func() bool { return answers(u, space) }) {
		return errors.New("the space started and never answered")
	}
	if code, err := u.Client.StopSpace(z.ctx, space); err != nil {
		return fmt.Errorf("stop refused: %w (status %d)", err, code)
	}
	if err := z.waitState(u, space, false); err != nil {
		return fmt.Errorf("stop: %w", err)
	}
	return nil
}

// TestClusterOneServer runs a clustered server that is the only one of its zone.
// A space starts though that is asked for before the zone has a leader, which
// takes the server 3 seconds at least each time it starts: when new, after a
// restart and after a kill.
func TestClusterOneServer(t *testing.T) {
	for _, c := range []struct {
		name string
		peer string // the one it is told of
		args []string
	}{
		{name: "nopeers"},
		{name: "expected", args: []string{"--expected-cluster-size", "1"}},
		{name: "ownaddress", peer: "itself"},
		{name: "absentpeer", peer: "a server that isn't there"},
	} {
		t.Run(c.name, func(t *testing.T) { testClusterOneServer(t, "one"+c.name, c.peer, c.args) })
	}
}

func testClusterOneServer(t *testing.T, name, peer string, args []string) {
	harness.Feature(t, "cluster-gossip")
	t.Cleanup(func() { harness.RemoveSpaceContainer(cfg, "admin-"+name) }) // after the server has stopped
	t.Setenv("KNOT_TEST_LOG_TIMES", "1")
	z := newLostZone(t)
	port, listed := freePorts(t, 2)
	switch peer {
	case "":
		listed = 0
	case "itself":
		listed = port
	}
	s := z.boot(name, port, listed, append([]string{"--min-cluster-size", "1"}, args...)...)
	from := 0
	fail := func(what string, err error) {
		t.Helper()
		t.Fatalf("%s: %v\nserver log tail:\n%s", what, err, s.LogTail(15))
	}

	u, err := harness.ProvisionAdmin(s, "admin", "AdminPassw0rd!")
	if err != nil {
		fail("create the admin", err)
	}
	template, err := harness.CreateTemplate(s, u.Client, uniqueName("it_one"), harness.TemplateOptions{})
	if err != nil {
		fail("create the template", err)
	}
	space, _, err := u.Client.CreateSpace(z.ctx, &apiclient.SpaceRequest{Name: name, TemplateId: template, UserId: u.Id, Shell: "bash"})
	if err != nil {
		fail("create the space", err)
	}

	early := func(when string) {
		t.Helper()
		asked := time.Now()
		code, err := u.Client.StartSpace(z.ctx, space)
		answered := time.Now()
		if err != nil {
			fail(fmt.Sprintf("%s, a start was refused after %v with status %d", when, answered.Sub(asked).Round(time.Millisecond), code), err)
		}
		harness.WaitForSpaceReady(t, s, u.Client, space)
		led, err := loggedAt(serverLog(s, from), "became leader", asked)
		if err != nil {
			fail(when+", a space started with no leader", err)
		}
		// Half a second is ample for the request to have reached the server.
		if led.Sub(asked) < 500*time.Millisecond {
			t.Fatalf("%s, the start was asked for at %s and the zone had a leader at %s: too late for this to test anything", when, asked.Format("15:04:05.000"), led.Format("15:04:05.000"))
		}
		if answered.Before(led) {
			t.Errorf("%s, the start was granted at %s, before the zone had a leader at %s", when, answered.Format("15:04:05.000"), led.Format("15:04:05.000"))
		}
		t.Logf("%s: asked %v before there was a leader, answered %v after", when, led.Sub(asked).Round(time.Millisecond), answered.Sub(led).Round(time.Millisecond))
		if err := z.waitLeaders(u, map[string]string{cfg.Zone: z.nodeId(u, port)}); err != nil {
			fail(when, err)
		}
		if code, err := u.Client.StopSpace(z.ctx, space); err != nil {
			fail(fmt.Sprintf("%s, a stop was refused with status %d", when, code), err)
		}
		if err := z.waitState(u, space, false); err != nil {
			fail(when+", after a stop", err)
		}
	}

	early("when new")
	if err := z.startStop(u, space, true); err != nil {
		fail("with a leader", err)
	}
	from = len(serverLog(s, 0))
	if err := s.Restart(); err != nil {
		t.Fatal(err)
	}
	early("after a restart")
	from = len(serverLog(s, 0))
	if err := s.Crash(); err != nil {
		t.Fatal(err)
	}
	early("after a kill")
}

// follows reports whether a log, at debug level, says at its end that its server
// follows the one with an id.
func follows(log, id string) bool {
	at := strings.LastIndex(log, "following leader")
	if at < 0 || at < strings.LastIndex(log, "became leader") || at < strings.LastIndex(log, "lost leader") || at < strings.LastIndex(log, "Leader node is down") {
		return false
	}
	line, _, _ := strings.Cut(log[at:], "\n")
	return strings.Contains(line, id)
}

// TestClusterGrows grows a zone from one server, which lists no peers, to two, by
// a second that lists the first. They are one cluster, and are again once the first
// has restarted, though it has nobody to look for and first leads alone.
func TestClusterGrows(t *testing.T) {
	harness.Feature(t, "cluster-gossip")
	t.Cleanup(func() { // after the servers have stopped
		harness.RemoveSpaceContainer(cfg, "admin-growsa")
		harness.RemoveSpaceContainer(cfg, "admin-growsb")
	})
	z := newLostZone(t)
	portA, portB := freePorts(t, 2)
	args := []string{"--min-cluster-size", "1", "--log-level", "debug"}
	A := z.boot("growsa", portA, 0, args...)
	a, err := harness.ProvisionAdmin(A, "admin", "AdminPassw0rd!")
	if err != nil {
		t.Fatalf("%v\nserver log tail:\n%s", err, A.LogTail(15))
	}
	idA := z.nodeId(a, portA)
	template, err := harness.CreateTemplate(A, a.Client, uniqueName("it_grows"), harness.TemplateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	create := func(u *harness.User, name, node string) string {
		t.Helper()
		id, code, err := u.Client.CreateSpace(z.ctx, &apiclient.SpaceRequest{Name: name, TemplateId: template, UserId: u.Id, Shell: "bash", SelectedNodeId: node})
		if err != nil {
			t.Fatalf("create %s: %v (status %d)", name, err, code)
		}
		return id
	}
	spaceA := create(a, "growsa", idA)
	if err := z.startStop(a, spaceA, true); err != nil {
		t.Fatalf("on the first server, alone: %v", err)
	}

	B := z.boot("growsb", portB, portA, args...)
	b := z.login(B)
	idB := z.nodeId(b, portB)
	if !waitForCond(60, func() bool { _, _, err := b.Client.GetTemplate(z.ctx, template); return err == nil }) {
		t.Fatal("the template never reached the second server")
	}
	spaceB := create(b, "growsb", idB)

	fromA := 0
	alive := func(u *harness.User, id string) bool {
		nodes, _, err := u.Client.GetClusterInfo(z.ctx)
		return err == nil && slices.ContainsFunc(*nodes, func(n apiclient.ClusterNodeInfo) bool {
			return n.Id == id && strings.EqualFold(n.State, "alive")
		})
	}
	whole := func(when string) {
		t.Helper()
		began := time.Now()
		if !waitForCond(90, func() bool {
			logA, logB := serverLog(A, fromA), serverLog(B, 0)
			return alive(a, idB) && alive(b, idA) &&
				(leads(logA) && !leads(logB) && follows(logB, idA) || leads(logB) && !leads(logA) && follows(logA, idB))
		}) {
			logA, logB := serverLog(A, fromA), serverLog(B, 0)
			t.Fatalf("%s, not one cluster: the first server sees the second %v, leads %v, follows it %v; the second sees the first %v, leads %v, follows it %v\nfirst's log tail:\n%s\nsecond's:\n%s",
				when, alive(a, idB), leads(logA), follows(logA, idB), alive(b, idA), leads(logB), follows(logB, idA), A.LogTail(20), B.LogTail(20))
		}
		t.Logf("%s, one cluster after %v", when, time.Since(began).Round(time.Second))
		// The one that leads may give no locks for up to 20 seconds after it met the
		// other: it isn't sure until then that there is no third.
		if err := z.startOnceLocked(a, spaceA, 30*time.Second); err != nil {
			t.Fatalf("%s, on the first server: %v", when, err)
		}
		if err := z.startedStop(a, spaceA, true); err != nil {
			t.Fatalf("%s, on the first server: %v", when, err)
		}
		if err := z.startStop(b, spaceB, true); err != nil {
			t.Fatalf("%s, on the second server: %v", when, err)
		}
	}
	whole("with a second server")
	fromA = len(serverLog(A, 0))
	if err := A.Restart(); err != nil {
		t.Fatal(err)
	}
	whole("after a restart of the first")
}
