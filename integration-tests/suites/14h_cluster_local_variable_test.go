//go:build integration

package suites

import (
	"bytes"
	"encoding/json"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/dgraph-io/badger/v4"
	"github.com/paularlott/knot/apiclient"
	"github.com/paularlott/knot/integration-tests/harness"
)

// TestClusterLocalVariable has a local variable shared by the two servers of a
// zone, whichever of them changes it, and by one that replaces the second,
// while neither the server of another zone nor a leaf ever has its value.
func TestClusterLocalVariable(t *testing.T) {
	harness.Feature(t, "cluster-gossip")
	const space = "localvar"
	t.Cleanup(func() { harness.RemoveSpaceContainer(cfg, "admin-"+space) }) // after the servers have stopped
	z := newLostZone(t)
	portA, portB := freePorts(t, 2)
	portC, err := harness.FreePort()
	if err != nil {
		t.Fatal(err)
	}
	A := z.boot("vara", portA, portB, "--allow-leaf-nodes")
	a, err := harness.ProvisionAdmin(A, "admin", "AdminPassw0rd!")
	if err != nil {
		t.Fatal(err)
	}
	B := z.boot("varb", portB, portA)
	C := z.boot("varc", portC, portA, "--zone", cfg.Zone+"-other")
	token, _, err := a.Client.CreateToken(z.ctx, "leaf", nil)
	if err != nil {
		t.Fatal(err)
	}
	L, err := harness.StartServer(cfg, bins, "varleaf", "--origin-server", A.BaseURL, "--origin-token", token)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(L.Stop)
	b, c := z.login(B), z.login(C)
	leaf, err := harness.LoginLeafUser(L, "admin", "AdminPassw0rd!")
	if err != nil {
		t.Fatal(err)
	}
	idB := z.nodeId(a, portB)
	z.nodeId(b, portC)
	outside := map[string]*harness.User{"another zone's server": c, "the leaf": leaf}

	const name = "it_zonevar"
	value := func(v string) *apiclient.TemplateVarValue {
		return &apiclient.TemplateVarValue{Name: name, Value: v, Local: true}
	}
	listed := func(u *harness.User, id string) bool {
		t.Helper()
		list, _, err := u.Client.GetTemplateVars(z.ctx)
		if err != nil {
			t.Fatal(err)
		}
		for _, v := range list.TemplateVar {
			if v.Id == id {
				return true
			}
		}
		return false
	}
	has := func(who string, u *harness.User, id, want string) {
		t.Helper()
		var got *apiclient.TemplateVarValue
		if !waitForCond(60, func() bool {
			got, _, _ = u.Client.GetTemplateVar(z.ctx, id)
			return got != nil && got.Name == name && got.Value == want && listed(u, id)
		}) {
			t.Fatalf("%s has %+v, want the value %q", who, got, want)
		}
	}
	// Another zone and a leaf can't read it, nor its name. An ordinary variable
	// made after it shows that they have heard.
	withheld := func(when, id string) {
		t.Helper()
		marker, code, err := a.Client.CreateTemplateVar(z.ctx, &apiclient.TemplateVarValue{Name: uniqueVarName("it_marker"), Value: "seen"})
		if err != nil {
			t.Fatalf("create a marker: %v (status %d)", err, code)
		}
		for who, u := range outside {
			if !waitForCond(60, func() bool { return listed(u, marker) }) {
				t.Fatalf("%s, %s hasn't heard", when, who)
			}
			code := 0
			if !waitForCond(60, func() bool { _, code, _ = u.Client.GetTemplateVar(z.ctx, id); return code == 404 }) || listed(u, id) {
				t.Fatalf("%s, %s answers %d, listed %v; want it withheld", when, who, code, listed(u, id))
			}
		}
	}
	// onDisk reports whether a server's database holds a text.
	onDisk := func(s *harness.Server, text string) bool {
		found := false
		filepath.WalkDir(filepath.Join(s.DataDir, "badger"), func(path string, d fs.DirEntry, err error) error {
			if err == nil && d.Type().IsRegular() {
				data, _ := os.ReadFile(path)
				found = found || bytes.Contains(data, []byte(text))
			}
			return nil
		})
		return found
	}

	first, second := uniqueName("firstvalue"), uniqueName("secondvalue")
	id, code, err := a.Client.CreateTemplateVar(z.ctx, value(first))
	if err != nil {
		t.Fatalf("create the variable: %v (status %d)", err, code)
	}
	has("the zone's second server", b, id, first)
	withheld("created", id)

	template, err := harness.CreateTemplate(A, a.Client, uniqueName("it_var"), harness.TemplateOptions{ExtraEnv: []string{"ZONEVAR=${{ .var." + name + " }}"}})
	if err != nil {
		t.Fatal(err)
	}
	spaceId := z.space(A, a, space, template, idB)
	if out := harness.RunCommand(t, a.Client, spaceId, 20, "printenv", "ZONEVAR"); strings.TrimSpace(out) != first {
		t.Errorf("the space on the second server has %q, want the variable's value", out)
	}
	harness.StopSpaceAndWait(t, a.Client, spaceId)
	harness.DeleteSpaceAndWaitGone(t, a.Client, spaceId)

	if code, err := b.Client.UpdateTemplateVar(z.ctx, id, value(second)); err != nil {
		t.Fatalf("change it on the second server: %v (status %d)", err, code)
	}
	has("the first server, after a change on the second,", a, id, second)
	withheld("changed", id)
	badgerDB := cfg.PostgresDSN == "" && cfg.MySQLDSN == "" && cfg.RedisDSN == ""
	if badgerDB && !onDisk(B, second) {
		t.Fatal("the value can't be found in the database of a server that has it")
	}

	// No longer local, and local again: the other server of the zone has it
	// throughout.
	shared := &apiclient.TemplateVarValue{Name: name, Value: "forall"}
	if code, err := a.Client.UpdateTemplateVar(z.ctx, id, shared); err != nil {
		t.Fatalf("share it with all: %v (status %d)", err, code)
	}
	for who, u := range outside {
		has(who, u, id, "forall")
	}
	has("the zone's second server", b, id, "forall")
	done, gaps := make(chan struct{}), make(chan int)
	go func() {
		missing := 0
		for {
			select {
			case <-done:
				gaps <- missing
				return
			case <-time.After(20 * time.Millisecond):
				if v, code, err := b.Client.GetTemplateVar(z.ctx, id); code == 404 || (err == nil && v.Name != name) {
					missing++
				}
			}
		}
	}()
	code, err = a.Client.UpdateTemplateVar(z.ctx, id, value(second))
	if err == nil {
		has("the zone's second server", b, id, second)
		withheld("local again", id)
	}
	close(done)
	if missing := <-gaps; err != nil || missing > 0 {
		t.Fatalf("made local again: %v (status %d); the zone's second server was without it %d times", err, code, missing)
	}

	// A blank server in place of the second gets it.
	B.Kill()
	B2 := z.boot("varb2", portB, portA)
	b2 := z.login(B2)
	has("the replaced server", b2, id, second)

	// A server from before local variables were shared holds a deleted copy of
	// the same time.
	if badgerDB {
		var failed error
		if err := B2.CrashWith(func() {
			db, err := badger.Open(badger.DefaultOptions(filepath.Join(B2.DataDir, "badger")).WithLogger(nil))
			if err != nil {
				failed = err
				return
			}
			defer db.Close()
			failed = db.Update(func(txn *badger.Txn) error {
				key := []byte("TemplateVars:" + id)
				item, err := txn.Get(key)
				if err != nil {
					return err
				}
				data, err := item.ValueCopy(nil)
				if err != nil {
					return err
				}
				record := map[string]json.RawMessage{} // the time as it is written
				if err := json.Unmarshal(data, &record); err != nil {
					return err
				}
				record["is_deleted"], record["value"], record["name"], record["zones"] = []byte("true"), []byte(`""`), []byte(`"`+id+`"`), []byte("[]")
				if data, err = json.Marshal(record); err != nil {
					return err
				}
				return txn.Set(key, data)
			})
		}); err != nil || failed != nil {
			t.Fatalf("restart with a deleted copy: %v, %v", err, failed)
		}
		has("the upgraded server", b2, id, second)
	}

	// Deleted while the second server is down: gone there too, and it stays so.
	if err := B2.CrashWith(func() { code, err = a.Client.DeleteTemplateVar(z.ctx, id) }); err != nil {
		t.Fatal(err)
	}
	if err != nil {
		t.Fatalf("delete it: %v (status %d)", err, code)
	}
	if !waitForCond(60, func() bool { return !listed(b2, id) }) {
		t.Fatal("the server that was down keeps the deleted variable")
	}
	if err := A.Restart(); err != nil {
		t.Fatal(err)
	}
	z.nodeId(b2, portA)
	time.Sleep(12 * time.Second) // two rounds of gossip
	if listed(a, id) || listed(b2, id) || listed(c, id) || listed(leaf, id) {
		t.Errorf("the deleted variable is back: first server %v, second %v, another zone %v, leaf %v", listed(a, id), listed(b2, id), listed(c, id), listed(leaf, id))
	}
	for _, s := range []*harness.Server{C, L} {
		if badgerDB && (onDisk(s, first) || onDisk(s, second)) {
			t.Errorf("the database of %s holds a local variable's value", s.Name)
		}
	}
}
