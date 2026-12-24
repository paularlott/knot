package command_files

import (
	"context"
	"fmt"
	"time"
)

// Two ways, a sync that starts and finds the bucket folder empty does not
// delete the files here that were in both: they are held back, neither
// deleted nor sent, and marked so in the state, as whoever fills the bucket
// again, restoring a snapshot say, may put back only some of them.
//
// Once others have put files in the bucket, and nothing there has changed for
// refillQuiet, those still missing from it are sent as new files. A restore
// leaves alone any file changed as it runs, so sending them sooner could keep
// it from putting its own version back. A file that comes back meanwhile is
// synced as any other. The wait starts again when the sync does; files this
// sync sent itself, new or changed here, do not count as the bucket filled.

// refillQuiet is how long the bucket is to go without a change before the
// files held back are sent. A restore writes thousands of files a second, so
// one still running does not pause for this long. A variable for tests.
var refillQuiet = 30 * time.Second

// goneThere is what a file or folder unchanged here needs when the bucket no
// longer has it, b being its state from when both did.
func (s *syncer) goneThere(b *baseEntry) actKind {
	switch {
	case !s.opt.del:
		return actUpload // put back
	case !b.Held || s.opt.allowMassDelete:
		return actDeleteLocal
	case s.release:
		return actUpload
	}
	return actHold
}

// hold holds back the first pass's deletions here, the bucket being empty.
// The one file of a folder may go, unless it was held already.
func (s *syncer) hold(plan []action) {
	files, held := 0, false
	for _, a := range plan {
		if !a.dir && (a.kind == actDeleteLocal || a.kind == actHold) {
			files++
			held = held || a.kind == actHold
		}
	}
	if files == 0 || (files == 1 && !held && !s.opt.replaced) {
		return
	}
	for i, a := range plan {
		if a.kind == actDeleteLocal {
			a.b.Held = true
			plan[i].kind = actHold
			s.baseDirt = true
		}
	}
}

// noteHeld notes what a pass is to hold back or, released, send. The error,
// nil when no file is held, says what is held and why.
func (s *syncer) noteHeld(plan []action) error {
	s.holding = make(map[string]bool)
	files := 0
	for _, a := range plan {
		if a.kind == actHold || (s.release && a.kind == actUpload && a.b != nil && a.b.Held) {
			s.holding[a.id] = true
		}
		if a.kind == actHold && !a.dir {
			files++
		}
	}
	bucket := remoteName(s.opt.bucket, s.opt.prefix)
	switch {
	case files == 0:
		return nil
	case s.refilled:
		return &massDeleteError{fmt.Sprintf("%s has files again: %d files in %s that it lacks are kept, and uploaded once nothing there has changed for %s", bucket, files, s.opt.dir, refillQuiet)}
	}
	return refuseDeletes(bucket+" is empty", files, s.opt.dir)
}

// noteRefill notes, while files are held back, whether others have put files
// in the bucket, and whether it has gone quiet since.
func (s *syncer) noteRefill() {
	s.release = false
	if len(s.holding) == 0 {
		return
	}
	refilled := s.refilled && len(s.remote) > 0
	for id, r := range s.remote {
		if refilled {
			break
		}
		// One this sync sent is in the state as it is in the bucket.
		b := s.base[id]
		refilled = b == nil || b.Held || b.SHA != r.sha
	}
	if refilled && !s.refilled {
		s.log.Info("the bucket has files again: those held back here that it lacks are uploaded once nothing there has changed for a while", "wait", refillQuiet)
	}
	s.refilled = refilled
	for id := range s.holding {
		if b := s.base[id]; b != nil && b.Held && b.Refilled != refilled {
			b.Refilled = refilled
			s.baseDirt = true
		}
	}
	s.release = refilled && s.askedAt.Sub(s.changedAt) >= refillQuiet
}

// waitQuiet has a single pass wait, once, for a bucket with files again to go
// quiet. One that does not keeps the files held for a later run.
func (s *syncer) waitQuiet(ctx context.Context) error {
	s.noteRefill()
	if !s.refilled {
		return nil
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(refillQuiet):
	}
	_, _, err := s.pullChanges(ctx)
	return err
}

// reportReleased logs how many files held back a pass sent.
func (s *syncer) reportReleased() {
	if !s.release || s.opt.dryRun {
		return
	}
	files := 0
	for id := range s.holding {
		if b := s.base[id]; !isDirId(id) && b != nil && !b.Held {
			files++
		}
	}
	if files > 0 {
		s.log.Info("uploaded the files held back while the bucket was empty", "files", files)
	}
}
