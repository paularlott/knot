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
// While the directory stands empty nothing at all is written into it, nor
// noted as synced: what changes in the bucket waits too. It may be the mount
// point of a disk that is away, which, when it is back, is then as one whose
// sync was stopped, its old copies not taken for edits. Without --delete it is
// filled at once instead, as it may be a folder that starts empty every time.
//
// Once others have put files in the empty side, and nothing there has changed
// for refillQuiet, those still missing from it are copied to it as new files.
// A restore leaves alone any file changed as it runs, so sending them sooner
// could keep it from putting its own version back. A file put in the directory
// after it was downloaded is an edit, and is sent. The wait starts again when
// the sync does; files this sync copied to the bucket itself, new or changed
// here, do not count as it filled.
//
// A file held back that comes back as it was is held no more. One that comes
// back with other content is kept both ways, as the version held may be
// nowhere else: the one put back has the name, and the one held goes beside
// it, as in a conflict, on both sides. So is one that differs in a directory
// put in the place of another, as it may be an old copy.
//
// The directory filled again, by others or without --delete by the sync, may
// still be the mount point of a disk that is away. What is agreed on from then
// on, new to the state, is marked in it: a start that finds files here, and
// none of those, has the disk back, and takes the directory for another put in
// its place.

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
	waiting   bool            // the directory lacks files held: with --delete, nothing is written into it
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
// Without --delete only another version in a directory put in the place of
// another is held: what one side lacks is copied to it at once.
func (s *syncer) holds(h *heldSide, b *baseEntry) bool {
	return *h.mark(b) && (s.opt.del || h == &s.there) && !s.opt.allowMassDelete
}

// waits reports whether a file or folder the directory lacks is left as it is
// for now, b being its state, nil for one new in the bucket. One put back and
// deleted again is a deletion as any.
func (s *syncer) waits(b *baseEntry) bool {
	return s.opt.del && s.there.waiting && !s.there.release && (b == nil || b.HeldThere)
}

// standEmpty has the first pass hold back everything a directory lacks, when it
// stands empty or was put in the place of another, and in the latter what
// differs. The one file of a folder may go, or be brought down when it changed
// in the bucket, unless it was held. Without --delete nothing it lacks is held.
func (s *syncer) standEmpty() {
	if s.opt.mode != modeTwoWay || s.opt.allowMassDelete {
		return
	}
	empty := len(s.local) == 0
	if empty && !s.opt.del {
		s.filling = len(s.base) > 0
		return
	}
	s.opt.replaced = s.diskBack() || s.opt.replaced
	if !empty && !s.opt.replaced {
		return
	}
	s.filling = false
	deleted, changed, held := 0, 0, false
	var hold []*baseEntry
	for id, b := range s.base {
		l, r := s.local[id], s.remote[id]
		same := r != nil && r.sha == b.SHA
		s.baseDirt = s.baseDirt || b.Filled
		b.Filled = false
		switch {
		case l == nil && !s.opt.del:
			continue
		case isDirId(id):
			if s.dirs[id] == nil {
				hold = append(hold, b)
			}
			continue
		case l != nil:
			if !same || !s.opt.replaced || s.matchesBase(l, b) {
				continue
			}
			changed++
		case same:
			deleted++
		case r != nil && empty:
			changed++
		}
		hold = append(hold, b)
		held = held || b.HeldThere
	}
	if one := deleted+changed == 1 && !held && !s.opt.replaced; one || deleted+changed == 0 {
		s.filling = one // by this sync itself
		return
	}
	for _, b := range hold {
		b.Held, b.HeldThere, b.Refilled = false, true, !empty
	}
	s.baseDirt = true
	s.there.waiting, s.there.refilled, s.there.release = true, !empty, false
}

// diskBack reports whether none of what was agreed on since the directory was
// filled again is here: it was a mount point, and its disk is back.
func (s *syncer) diskBack() bool {
	for id, b := range s.base {
		if !b.Filled || b.HeldThere {
			continue
		}
		if l := s.local[id]; l != nil && s.matchesBase(l, b) {
			s.filling = true
			return false
		}
		s.filling = true
	}
	return s.filling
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

// hold holds back the first pass's deletions here, the bucket being empty.
// The one file of a folder may go, unless it was held already.
func (s *syncer) hold(plan []action) {
	h := &s.heldSide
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
	h.refilled = false
	for i, a := range plan {
		if a.kind == h.del {
			a.b.Held, a.b.HeldThere, a.b.Refilled = true, false, false
			plan[i].kind = actHold
			s.baseDirt = true
		}
	}
}

// noteHeld notes what a pass is to hold back or, released, copy. The error,
// nil when no file is held, says what is held and why.
func (s *syncer) noteHeld(h *heldSide, plan []action) error {
	h.holding = make(map[string]bool)
	files, news := 0, 0
	for _, a := range plan {
		if a.b == nil && (h != &s.there || a.kind != actHold) || a.b != nil && !*h.mark(a.b) || (a.kind != actHold && !(h.release && a.kind == h.back)) {
			continue
		}
		h.holding[a.id] = true
		switch {
		case a.kind != actHold || a.dir:
		case h == &s.there && (a.b == nil || a.r == nil || a.r.sha != a.b.SHA):
			if a.r != nil {
				news++ // new or changed in the bucket
			}
		default:
			files++
		}
	}
	empty, where, lacks := remoteName(s.opt.bucket, s.opt.prefix), s.opt.dir, "that it lacks"
	if h == &s.there {
		empty, where, lacks = where, empty, "that it lacks, or has other versions of,"
	}
	switch {
	case h == &s.there && len(h.holding) > 0 && !h.refilled && !h.release:
		if files > 0 {
			return &massDeleteError{refuseDeletes(empty+" is empty", files, where).Error() + ". Nothing is downloaded until it has files again"}
		}
		return &massDeleteError{fmt.Sprintf("%s is empty: nothing is downloaded until it has files again, as its disk may not be mounted; run with --allow-mass-delete (allow_mass_delete in a sync project) if it is meant to be empty", empty)}
	case files+news == 0:
		return nil
	case h.refilled:
		if files == 0 {
			files = news
		}
		return &massDeleteError{fmt.Sprintf("%s has files again: %d files in %s %s are kept, and %s once nothing there has changed for %s", empty, files, where, lacks, h.copied, refillQuiet)}
	}
	return refuseDeletes(empty+" is empty", files, where)
}

// filled reports whether the side that was empty has files others put there,
// or any, once it is known to have been refilled. One this sync copied to the
// bucket is in the state as it is there; it copies none to an empty directory.
func (s *syncer) filled(h *heldSide) bool {
	if h == &s.there {
		return len(s.local) > 0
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
	h.release, h.waiting = false, false
	if len(h.holding) == 0 {
		return
	}
	refilled := s.filled(h)
	if refilled && !h.refilled {
		s.log.Info(fmt.Sprintf("the %s has files again: those held back %s that it lacks are %s once nothing there has changed for a while", h.empty, h.kept, h.copied), "wait", refillQuiet)
	}
	h.refilled = refilled
	for id := range h.holding {
		b := s.base[id]
		if b == nil || !*h.mark(b) {
			continue
		}
		if b.Refilled != refilled {
			b.Refilled = refilled
			s.baseDirt = true
		}
		if h == &s.there && !isDirId(id) && s.local[id] == nil && (s.remote[id] != nil || !refilled) {
			h.waiting = true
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
