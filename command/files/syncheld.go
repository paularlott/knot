package command_files

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/paularlott/knot/apiclient"
	"github.com/paularlott/knot/command/cmdutil"
)

// Two ways, a sync that starts and finds one side empty, the bucket folder or
// the directory (its disk not mounted, say), does not delete the other side's
// files that were in both: they are held back, neither deleted nor copied,
// and marked so in the state, as whoever fills the empty side again, restoring
// a snapshot or a backup, may put back only some of them. The same goes for
// the bucket's files when the directory was replaced while watching.
//
// Once others have put files in the empty side, and nothing there has changed
// for refillQuiet, those still missing from it are copied to it as new files.
// A restore leaves alone any file changed as it runs, so sending them sooner
// could keep it from putting its own version back. A file put in the directory
// after it was downloaded is an edit, and is sent. The wait starts again when
// the sync does; files this sync copied itself, new or changed on the other
// side, do not count as the empty side filled.
//
// A file held back that comes back as it was is held no more. One that comes
// back with other content is kept both ways, as the version held may be
// nowhere else: the one put back has the name, and the one held goes beside
// it, as in a conflict, on both sides.

// refillQuiet is how long the side that was empty is to go without a change
// before the files held back are copied to it. A restore writes thousands of
// files a second, so one still running does not pause for this long. A
// variable for tests.
var refillQuiet = 30 * time.Second

// heldSide is the files of one side held back as the other was empty.
type heldSide struct {
	del, back actKind // deletes a file held, and copies it to the empty side
	// How the log names the empty side, where the files are and the copying.
	empty, kept, copied string

	holding   map[string]bool // by identity
	refilled  bool            // others have put files in the empty side since
	release   bool            // it has gone quiet: the files are copied to it
	changedAt time.Time       // when others' changes to it were last seen
	askedAt   time.Time       // when it was last looked at for changes
}

// mark is a state entry's mark of being held on this side.
func (h *heldSide) mark(b *baseEntry) *bool {
	if h.del == actDeleteLocal {
		return &b.Held
	}
	return &b.HeldThere
}

// quiet reports whether files held back may be due: a last look is needed.
func (h *heldSide) quiet() bool {
	return h.refilled && len(h.holding) > 0 && time.Since(h.changedAt) >= refillQuiet
}

// holds reports whether b is held on a side, unless deletions are not guarded.
func (s *syncer) holds(h *heldSide, b *baseEntry) bool {
	return *h.mark(b) && s.opt.del && !s.opt.allowMassDelete
}

// gone is what a file or folder unchanged on one side needs when the other no
// longer has it, b being its state from when both did.
func (s *syncer) gone(h *heldSide, b *baseEntry) actKind {
	switch {
	case !s.opt.del:
		return h.back // put back
	case !s.holds(h, b):
		return h.del
	case h.release:
		return h.back
	}
	return actHold
}

// hold holds back the first pass's deletions on one side, the other being
// empty or replaced. The one file of a folder may go, unless it was held
// already.
func (s *syncer) hold(h *heldSide, plan []action) {
	files, held := 0, false
	for _, a := range plan {
		if was := a.kind == actHold && *h.mark(a.b); !a.dir && (a.kind == h.del || was) {
			files++
			held = held || was
		}
	}
	if files == 0 || (files == 1 && !held && !s.opt.replaced) {
		return
	}
	// A directory put in the place of another can have files already.
	h.refilled = h == &s.there && len(s.local) > 0
	for i, a := range plan {
		if a.kind == h.del {
			a.b.Held, a.b.HeldThere, a.b.Refilled = false, false, h.refilled
			*h.mark(a.b) = true
			plan[i].kind = actHold
			s.baseDirt = true
		}
	}
}

// noteHeld notes what a pass is to hold back or, released, copy. The error,
// nil when no file is held, says what is held and why.
func (s *syncer) noteHeld(h *heldSide, plan []action) error {
	h.holding = make(map[string]bool)
	files := 0
	for _, a := range plan {
		if a.b == nil || !*h.mark(a.b) || (a.kind != actHold && !(h.release && a.kind == h.back)) {
			continue
		}
		h.holding[a.id] = true
		if a.kind == actHold && !a.dir {
			files++
		}
	}
	empty, where, lacks := remoteName(s.opt.bucket, s.opt.prefix), s.opt.dir, "that it lacks"
	if h == &s.there {
		empty, where, lacks = where, empty, "that it lacks, or has other versions of,"
	}
	switch {
	case files == 0:
		return nil
	case h.refilled:
		return &massDeleteError{fmt.Sprintf("%s has files again: %d files in %s %s are kept, and %s once nothing there has changed for %s", empty, files, where, lacks, h.copied, refillQuiet)}
	}
	return refuseDeletes(empty+" is empty", files, where)
}

// filled reports whether the side that was empty has files others put there,
// or any, once it is known to have been refilled. One this sync copied there
// is in the state as it is on that side.
func (s *syncer) filled(h *heldSide) bool {
	if h == &s.there {
		for id, l := range s.local {
			if b := s.base[id]; h.refilled || b == nil || b.HeldThere || !s.matchesBase(l, b) {
				return true
			}
		}
		return false
	}
	for id, r := range s.remote {
		if b := s.base[id]; h.refilled || b == nil || b.Held || b.SHA != r.sha {
			return true
		}
	}
	return false
}

// noteRefill notes, while files are held back, whether others have put files
// in the side that was empty, and whether it has gone quiet since.
func (s *syncer) noteRefill(h *heldSide) {
	h.release = false
	if len(h.holding) == 0 {
		return
	}
	refilled := s.filled(h)
	if refilled && !h.refilled {
		s.log.Info(fmt.Sprintf("the %s has files again: those held back %s that it lacks are %s once nothing there has changed for a while", h.empty, h.kept, h.copied), "wait", refillQuiet)
	}
	h.refilled = refilled
	for id := range h.holding {
		if b := s.base[id]; b != nil && *h.mark(b) && b.Refilled != refilled {
			b.Refilled = refilled
			s.baseDirt = true
		}
	}
	h.release = refilled && h.askedAt.Sub(h.changedAt) >= refillQuiet
}

// waitQuiet has a single pass wait, once, for a side with files again to go
// quiet, if files are still held. One that does not go quiet keeps them held
// for a later run.
func (s *syncer) waitQuiet(ctx context.Context) error {
	s.noteRefill(&s.heldSide)
	s.noteRefill(&s.there)
	due := false
	for _, h := range []*heldSide{&s.heldSide, &s.there} {
		if h.refilled {
			for _, a := range s.planAll(slices.Collect(maps.Keys(h.holding))) {
				due = due || a.kind == actHold
			}
		}
	}
	if !due {
		return nil
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(refillQuiet):
	}
	_, _, err := s.gather(ctx, nil, true, true)
	return err
}

// reportHeld logs how many files held back a pass kept beside another version
// put back, and how many it copied.
func (s *syncer) reportHeld() {
	if s.kept > 0 {
		s.log.Info("kept the files held back beside the other versions put back", "files", s.kept)
		s.kept = 0
	}
	s.reportReleased(&s.heldSide)
	s.reportReleased(&s.there)
}

func (s *syncer) reportReleased(h *heldSide) {
	if !h.release || s.opt.dryRun {
		return
	}
	files := 0
	for id := range h.holding {
		if b := s.base[id]; !isDirId(id) && b != nil && !*h.mark(b) {
			files++
		}
	}
	if files > 0 {
		s.log.Info(fmt.Sprintf("%s the files held back while the %s was empty", h.copied, h.empty), "files", files)
	}
}

// conflictThere keeps both versions of a file held in the bucket, another
// having been put here: that one has the name, and the bucket's goes beside it
// on both sides. It is copied before it is replaced, and then held no more, so
// it is not copied again if what follows is made by a later pass.
func (s *syncer) conflictThere(ctx context.Context, a action) error {
	l, r := a.l, a.r
	s.count(func(c *passCounts) { c.conflicts++ })
	aside := conflictName(r.rel, time.Now())
	const msg = "held back, and another version was put here: the bucket's version is kept beside it"
	if s.opt.dryRun {
		s.log.Warn(msg, "file", l.rel, "bucket_version", aside)
		return nil
	}
	if !s.unchangedSince(l.rel, l) {
		return nil
	}
	// One a pass cut short copied is not copied again.
	var beside *remoteFile
	names := aside[:strings.LastIndex(aside, ".conflict-")+len(".conflict-")]
	s.mu.Lock()
	for _, f := range s.remote {
		if f.sha == r.sha && strings.HasPrefix(f.rel, names) {
			beside = f
		}
	}
	s.mu.Unlock()
	if beside == nil {
		info, err := s.client.CopyFileObject(ctx, apiclient.FileCopyRequest{
			SourceBucket: s.opt.bucket, SourceKey: r.key, DestBucket: s.opt.bucket, DestKey: s.opt.prefix + aside, IfNoneMatch: true,
		})
		if err != nil {
			return fmt.Errorf("%s: %w", remoteName(s.opt.bucket, r.key), cmdutil.CleanErr(err))
		}
		beside = fromInfo(*info, s.opt.prefix)
	}
	s.log.Warn(msg, "file", l.rel, "bucket_version", beside.rel)
	id := s.identity(beside.rel)
	s.mu.Lock()
	s.remote[id] = beside
	b := *a.b
	b.HeldThere, b.Refilled = false, false
	s.base[a.id], s.baseDirt = &b, true
	s.kept++
	s.mu.Unlock()
	if err := s.upload(ctx, a); err != nil {
		return err
	}
	return s.download(ctx, action{kind: actDownload, id: id, r: beside})
}
