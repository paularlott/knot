package command_files

import (
	"context"
	"os"
	"path/filepath"
	"testing"
)

func TestNameIdentity(t *testing.T) {
	type is struct{ fold, full, accents bool }
	none, simple, full := is{}, is{fold: true}, is{fold: true, full: true}
	accents, mac, usb := is{accents: true}, is{true, true, true}, is{fold: true, accents: true}
	all := []is{none, simple, full, accents, mac, usb}
	for _, c := range []struct {
		a, b string
		same []is
	}{
		{"Readme", "README", []is{simple, full, mac, usb}},
		{composed, decomposed, []is{accents, mac, usb}},
		{"CAF\u00c9", decomposed, []is{mac, usb}},
		{"a\u0323\u0301", "a\u0301\u0323", []is{accents, mac, usb}},                // marks in another order
		{"\uac00", "\u1100\u1161", []is{accents, mac, usb}},                        // Hangul
		{"stra\u00dfe", "STRASSE", []is{full, mac}},                                // ß
		{"\u03c3\u03bf\u03c2", "\u03a3\u039f\u03a3", []is{simple, full, mac, usb}}, // final sigma
		{"\u0130", "i\u0307", []is{full, mac, usb}},                                // İ
		{"\u0130", "i", nil},
		{"\u0131", "I", nil}, // ı
		{"\u1fb3", "\u03b1\u03b9", []is{full, mac, usb}},
		{"\u13a0", "\uab70", []is{simple, full, mac, usb}}, // Cherokee
		{"\u2460", "1", nil},
		{"a", "b", nil},
	} {
		for _, k := range all {
			want := false
			for _, s := range c.same {
				want = want || s == k
			}
			if got := nameIdentity(c.a, k.fold, k.full, k.accents) == nameIdentity(c.b, k.fold, k.full, k.accents); got != want {
				t.Errorf("%+q and %+q with %+v: the same %v, want %v", c.a, c.b, k, got, want)
			}
		}
	}
}

// Of two bucket files that cannot both be held here, the one synced before is
// held, else the one spelled as the file here, else the first, whatever order
// they come in.
func TestSyncPrefersTheSameLookAlike(t *testing.T) {
	one, two := &remoteFile{key: "p/" + decomposed, rel: decomposed}, &remoteFile{key: "p/" + composed, rel: composed}
	pick := func(s *syncer, files ...*remoteFile) string {
		remote := make(map[string]*remoteFile)
		for _, f := range files {
			s.addRemote(remote, f)
		}
		if len(remote) != 1 || !s.twins[s.identity(one.rel)] {
			t.Fatalf("held %v, twins %v", remote, s.twins)
		}
		return remote[s.identity(one.rel)].key
	}
	newS := func() *syncer {
		s := newSyncer(nil, syncOptions{mode: modeTwoWay, dir: t.TempDir(), prefix: "p/", log: (&logBuf{}).logger()})
		s.norm = true
		return s
	}
	if s := newS(); pick(s, one, two) != one.key {
		t.Error("the first is not held")
	}
	for _, f := range []*remoteFile{one, two} {
		s := newS()
		writeFile(t, filepath.Join(s.opt.dir, f.rel), "")
		if pick(s, one, two) != f.key || pick(s, two, one) != f.key {
			t.Errorf("the one here, %+q, is not held", f.rel)
		}
		s = newS()
		s.base[s.identity(f.rel)] = &baseEntry{Key: f.key}
		if pick(s, one, two) != f.key || pick(s, two, one) != f.key {
			t.Errorf("the one synced before, %+q, is not held", f.rel)
		}
	}
}

// Two files here that knot takes for one, though the disk they are on does
// not: neither is sent over the other.
func TestSyncTwoHereTakenForOne(t *testing.T) {
	dir := t.TempDir()
	const a, b = "README", "Readme"
	writeFile(t, filepath.Join(dir, a), "one")
	writeFile(t, filepath.Join(dir, b), "two")
	if entries, _ := os.ReadDir(dir); len(entries) != 2 {
		t.Skip("the file system takes the two for one")
	}
	client, _ := newFilesServer(t)
	putRemote(t, client, "sync-test", "th/"+b, "two")
	ctx := context.Background()
	for i, mode := range []syncMode{modeUp, modeTwoWay, modeTwoWay, modeDown} {
		var out logBuf
		s := newSyncer(client, syncOptions{mode: mode, dir: dir, bucket: "sync-test", prefix: "th/", del: true, statePath: filepath.Join(t.TempDir(), "s"), log: out.logger()})
		if err := s.prepare(ctx); err != nil {
			t.Fatal(err)
		}
		s.fold = true
		if err := s.loadRemote(ctx, false); err != nil {
			t.Fatal(err)
		}
		if err := s.scanLocal(); err != nil {
			t.Fatal(err)
		}
		if err := s.pass(ctx, nil); err != nil {
			t.Fatal(err)
		}
		if i == 0 {
			putRemote(t, client, "sync-test", "th/"+a, "one") // not sent, and there from now on
		}
		if !logged(out.String(), "skipped: ") {
			t.Errorf("no warning:\n%s", out.String())
		}
		for name, c := range map[string]string{a: "one", b: "two"} {
			expectRemote(t, client, "th/"+name, c)
			if got := readLocal(t, filepath.Join(dir, name)); got != c {
				t.Errorf("%+q here holds %q", name, got)
			}
		}
	}
}

// Where it cannot be tried what the disk ignores, a sync that writes here takes
// it to ignore everything, and one that only sends takes each file for its own.
func TestSyncProbeNamesCannotTell(t *testing.T) {
	dir := t.TempDir()
	os.Chmod(dir, 0555)
	defer os.Chmod(dir, 0755)
	if _, err := takesForOne(dir, "a", "A"); err == nil {
		t.Skip("the directory can be written to all the same")
	}
	for mode, want := range map[syncMode]bool{modeUp: false, modeDown: true, modeTwoWay: true} {
		s := newSyncer(nil, syncOptions{mode: mode, dir: dir})
		s.probeNames()
		if s.fold != want || s.foldFull != want || s.norm != want {
			t.Errorf("mode %d: %v %v %v, want %v", mode, s.fold, s.foldFull, s.norm, want)
		}
	}
}
