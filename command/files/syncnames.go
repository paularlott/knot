package command_files

import (
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"unicode"

	"golang.org/x/text/cases"
	"golang.org/x/text/unicode/norm"
)

// A file system can take two names a bucket keeps apart for one: names that
// differ in case (Readme and README), or in how they store their accents, é
// being one character or an e and an accent. macOS ignores both, unless the
// disk is made case-sensitive, Windows only case, and Linux as a rule neither.
// What the synced directory's file system does is tried out there, and names
// it takes for one share an identity: one of the two is kept here, and the
// other skipped with a warning, and left as it is in the bucket.
//
// No table of such names is sure to be that of the file system, and a folder
// below can be on another. So nothing is put at a path before looking whether
// something is there under a name other than the one expected (clashes).

// nameIdentity is what the names a file system takes for one share: fold is
// that it ignores case, full that it then takes ß and ss for one, and accents
// that it ignores how accents are stored.
func nameIdentity(name string, fold, full, accents bool) string {
	ascii := true
	for i := 0; i < len(name) && ascii; i++ {
		ascii = name[i] < 0x80
	}
	if ascii {
		if fold {
			return strings.ToLower(name)
		}
		return name
	}
	if accents {
		name = norm.NFD.String(name)
	}
	switch {
	case fold && full:
		// Lower case after folding as Fold leaves Cherokee as it is.
		name = strings.ToLower(cases.Fold().String(name))
	case fold:
		name = strings.Map(foldRune, name)
	}
	if accents {
		name = norm.NFD.String(name)
	}
	return name
}

// foldRune is one character for all that differ from r only in case. İ is not
// one with i, though that is its lower case.
func foldRune(r rune) rune {
	first := r
	for f := unicode.SimpleFold(r); f != r; f = unicode.SimpleFold(f) {
		first = min(first, f)
	}
	if first == '\u0130' {
		return first
	}
	return unicode.ToLower(first)
}

// probeNames finds out what the directory's file system ignores in names.
// When it cannot be told, a sync that writes here takes it to ignore
// everything: a file skipped is safe in the bucket, one written over is not.
func (s *syncer) probeNames() {
	probe := func(a, b string) bool {
		same, err := takesForOne(s.opt.dir, a, b)
		return same || err != nil && !os.IsNotExist(err) && s.opt.mode != modeUp
	}
	s.fold, s.foldFull, s.norm = probe("a", "A"), probe("\u00df", "ss"), probe("\u00e9", "e\u0301")
}

// prefers reports whether f, of two bucket files or folders that cannot both
// be held here, is the one to hold rather than have: the one synced before,
// else the one spelled as the file here, so that it stays the same one.
func (s *syncer) prefers(id string, f, have *remoteFile) bool {
	if b := s.base[id]; b != nil && (b.Key == f.key || b.Key == have.key) {
		return b.Key == f.key
	}
	here := func(rel string) bool {
		rel = strings.TrimSuffix(rel, "/")
		return s.spelling(rel) == rel
	}
	return here(f.rel) && !here(have.rel)
}

// warnSameName warns that file is skipped as its name is taken for other's.
func (s *syncer) warnSameName(id, file, other string) {
	kv := []any{"file", file, "other", other}
	a, b := norm.NFD.String(file), norm.NFD.String(other)
	switch {
	case a == b:
		// They look the same: show what differs.
		s.warnOnce(id, "skipped: the name looks the same as another but stores its accents differently, and this file system cannot hold both",
			append(kv, "file_stored_as", strings.Trim(strconv.QuoteToASCII(file), `"`), "other_stored_as", strings.Trim(strconv.QuoteToASCII(other), `"`))...)
	case strings.EqualFold(file, other):
		s.warnOnce(id, "skipped: the name differs only in case from another, and this file system cannot hold both", kv...)
	case strings.EqualFold(a, b):
		s.warnOnce(id, "skipped: the name differs from another only in case and in how its accents are stored, and this file system cannot hold both", kv...)
	default:
		s.warnOnce(id, "skipped: this file system takes the name for the same as another, and cannot hold both", kv...)
	}
}

// clashes reports whether what is at a path here, or at a folder on the way to
// it, has a name other than the one expected, that knot does not know the file
// system takes for the same, and warns of it. Folders are read only when
// something is there, and once a pass. The caller holds s.placing when other
// files are being put in place.
func (s *syncer) clashes(rel string) bool {
	parts := strings.Split(rel, "/")
	for i, part := range parts {
		at := strings.Join(parts[:i+1], "/")
		if ok, known := s.named[at]; ok {
			continue
		} else if known {
			return true
		}
		local := filepath.Join(s.opt.dir, filepath.FromSlash(at))
		info, err := os.Lstat(local)
		if err != nil {
			return false // nothing there
		}
		name := nameOnDisk(local, info)
		ok := s.identity(name) == s.identity(part)
		if info.IsDir() {
			s.named[at] = ok
		}
		if !ok {
			s.warnSameName("there:"+at, at, path.Join(path.Dir(at), name))
			return true
		}
	}
	return false
}

// placeTaken is clashes for a caller that does not hold s.placing.
func (s *syncer) placeTaken(rel string) bool {
	s.placing.Lock()
	defer s.placing.Unlock()
	return s.clashes(rel)
}

// nameOnDisk is the name a folder has for what is at local, info being its
// Lstat, "" if it cannot be told.
func nameOnDisk(local string, info os.FileInfo) string {
	entries, err := os.ReadDir(filepath.Dir(local))
	if err != nil {
		return ""
	}
	for _, e := range entries {
		if e.Name() == filepath.Base(local) {
			return e.Name()
		}
	}
	for _, e := range entries {
		if i, err := e.Info(); err == nil && os.SameFile(i, info) {
			return e.Name()
		}
	}
	return ""
}
