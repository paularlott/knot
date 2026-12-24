package filestore

import (
	"errors"
	"sort"
	"strings"
	"time"

	badger "github.com/dgraph-io/badger/v4"
)

// Snapshot schedules are kept in the bucket's record, so they replicate with
// it, follow it when it is renamed or transferred, and go when it is deleted.
//
// Runs fall on the hour, at midnight or at Monday's midnight, UTC. Only the
// latest of the runs due is made, so a server that was down makes one, not all
// it missed. One server makes them: of those with file storage that are up, in
// any zone, the one with the lowest id, which each works out for itself. (The
// cluster's leader would not do: each zone has its own, and it need not have
// file storage.) Servers that can't see each other may each make a run. That
// leaves two snapshots, each whole, as they never share a folder; both say
// which run they are for, and pruning keeps one.

// How often a schedule runs.
const (
	EveryHour = "hourly"
	EveryDay  = "daily"
	EveryWeek = "weekly"
)

// Limits on schedules. A bucket's record, with these and its grants, must
// leave a gossip message room for a hundred of them.
const (
	MaxSchedules        = 10  // per bucket
	MaxScheduleKeep     = 168 // a week of hourly snapshots
	DefaultScheduleKeep = 7
	maxRunError         = 300
)

// What came of a schedule's last run.
const (
	RunTaken     = "taken"
	RunUnchanged = "unchanged" // nothing changed since the newest snapshot
	RunEmpty     = "empty"     // the folder is empty or missing
	RunFailed    = "failed"
)

var (
	ErrInvalidSchedule  = errors.New("invalid snapshot schedule: every must be hourly, daily or weekly, and keep from 1 to 168")
	ErrTooManySchedules = errors.New("a bucket can have at most 10 snapshot schedules")
	ErrNoSuchSchedule   = errors.New("snapshot schedule not found")
)

// SnapshotSchedule takes snapshots of a folder by the clock.
type SnapshotSchedule struct {
	Path  string    `json:"path" msgpack:"path"` // "" for the whole bucket
	Every string    `json:"every" msgpack:"every"`
	Keep  int       `json:"keep" msgpack:"keep"` // scheduled snapshots kept
	SetBy string    `json:"set_by,omitempty" msgpack:"set_by"`
	SetAt time.Time `json:"set_at" msgpack:"set_at"`

	// The last run: the time it was due, when it was made and what came of it.
	LastSlot     time.Time `json:"last_slot,omitzero" msgpack:"last_slot"`
	LastRun      time.Time `json:"last_run,omitzero" msgpack:"last_run"`
	LastResult   string    `json:"last_result,omitempty" msgpack:"last_result"`
	LastError    string    `json:"last_error,omitempty" msgpack:"last_error"`
	LastSnapshot string    `json:"last_snapshot,omitempty" msgpack:"last_snapshot"` // id of the last one taken
}

// slot is the latest time at or before t that the schedule falls on.
func (c *SnapshotSchedule) slot(t time.Time) time.Time {
	t = t.UTC()
	switch c.Every {
	case EveryHour:
		return t.Truncate(time.Hour)
	case EveryWeek:
		day := time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, time.UTC)
		return day.AddDate(0, 0, -(int(day.Weekday())+6)%7)
	}
	return time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, time.UTC)
}

// due returns the run that is due at now, if one is.
func (c *SnapshotSchedule) due(now time.Time) (time.Time, bool) {
	slot := c.slot(now)
	return slot, slot.After(c.LastSlot) && slot.After(c.SetAt)
}

// NextRun is when the schedule next runs, now if a run is due.
func (c *SnapshotSchedule) NextRun(now time.Time) time.Time {
	slot, due := c.due(now)
	switch {
	case due:
		return now.UTC()
	case c.Every == EveryHour:
		return slot.Add(time.Hour)
	case c.Every == EveryWeek:
		return slot.AddDate(0, 0, 7)
	}
	return slot.AddDate(0, 0, 1)
}

// SnapshotSchedules returns a bucket's schedules, by path.
func (s *Store) SnapshotSchedules(p *Principal, bucket string) ([]SnapshotSchedule, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	b, err := s.bucketForLocked(p, bucket, AccessRead)
	if err != nil {
		return nil, err
	}
	out := b.clone().Schedules
	sort.Slice(out, func(i, j int) bool { return out[i].Path < out[j].Path })
	return out, nil
}

// SetSnapshotSchedule sets how often a folder, "" for the whole bucket, is
// snapshotted and how many of those are kept, in place of any schedule it
// has. The first run is at the next time it falls on.
func (s *Store) SetSnapshotSchedule(p *Principal, bucket, path, every string, keep int) (*SnapshotSchedule, error) {
	if every == "" {
		every = EveryDay
	}
	if keep == 0 {
		keep = DefaultScheduleKeep
	}
	path, err := snapshotPath(path)
	if err != nil {
		return nil, err
	}
	if (every != EveryHour && every != EveryDay && every != EveryWeek) || keep < 1 || keep > MaxScheduleKeep {
		return nil, ErrInvalidSchedule
	}
	var out SnapshotSchedule
	_, err = s.updateBucket(p, bucket, AccessOwner, func(b *Bucket) error {
		c := findSchedule(b, path)
		if c == nil {
			if len(b.Schedules) >= MaxSchedules {
				return ErrTooManySchedules
			}
			b.Schedules = append(b.Schedules, SnapshotSchedule{Path: path})
			c = &b.Schedules[len(b.Schedules)-1]
		}
		c.Every, c.Keep, c.SetBy, c.SetAt = every, keep, p.UserId, s.now().UTC()
		out = *c
		return nil
	})
	if err != nil {
		return nil, err
	}
	return &out, nil
}

// RemoveSnapshotSchedule ends a folder's schedule. The snapshots it took stay.
func (s *Store) RemoveSnapshotSchedule(p *Principal, bucket, path string) error {
	path, err := snapshotPath(path)
	if err != nil {
		return err
	}
	_, err = s.updateBucket(p, bucket, AccessOwner, func(b *Bucket) error {
		for i := range b.Schedules {
			if b.Schedules[i].Path == path {
				b.Schedules = append(b.Schedules[:i], b.Schedules[i+1:]...)
				return nil
			}
		}
		return ErrNoSuchSchedule
	})
	return err
}

func findSchedule(b *Bucket, path string) *SnapshotSchedule {
	for i := range b.Schedules {
		if b.Schedules[i].Path == path {
			return &b.Schedules[i]
		}
	}
	return nil
}

// ---------------------------------------------------------------------------
// Running
// ---------------------------------------------------------------------------

const (
	// scheduleDelay is how long after start-up runs begin: time to join the
	// cluster and learn of those the other servers made meanwhile.
	scheduleDelay    = 2 * time.Minute
	scheduleInterval = time.Minute

	// abandonedAfter is how old a scheduled snapshot without a manifest is
	// before it is taken for one whose making was cut short.
	abandonedAfter = 24 * time.Hour
)

func (s *Store) snapshotScheduler() {
	defer s.wg.Done()
	timer := time.NewTimer(scheduleDelay)
	defer timer.Stop()
	// Runs made, by bucket and path, in case noting one in the bucket's record
	// fails or is overtaken by another change to it: a run is never repeated.
	made := map[[2]string]time.Time{}
	for {
		select {
		case <-s.stop:
			return
		case <-timer.C:
		}
		s.runSchedules(made)
		timer.Reset(scheduleInterval)
	}
}

// runsSchedules reports whether this is the server that makes scheduled runs.
func (s *Store) runsSchedules() bool {
	if r := s.replicator(); r != nil {
		for _, id := range r.FileNodes() {
			if id < s.nodeId {
				return false
			}
		}
	}
	return true
}

// runSchedules makes the runs that are due.
func (s *Store) runSchedules(made map[[2]string]time.Time) {
	if !s.runsSchedules() {
		return
	}
	now := s.now()
	type run struct {
		bucketId string
		sch      SnapshotSchedule
		slot     time.Time
	}
	var runs []run
	s.mu.RLock()
	for id, b := range s.buckets {
		if !live(b) {
			continue
		}
		for _, c := range b.Schedules {
			if slot, due := c.due(now); due && !made[[2]string{id, c.Path}].Equal(slot) {
				runs = append(runs, run{id, c, slot})
			}
		}
	}
	s.mu.RUnlock()

	for _, r := range runs {
		select {
		case <-s.stop:
			return
		default:
		}
		made[[2]string{r.bucketId, r.sch.Path}] = r.slot
		result, snapshot, err := s.runSchedule(r.bucketId, r.sch, r.slot)
		if err != nil {
			name, _ := s.BucketName(r.bucketId)
			s.logger.Warn("scheduled snapshot failed; it is tried again at its next time", "bucket", name, "path", r.sch.Path, "error", err)
		}
		s.noteRun(r.bucketId, r.sch, r.slot, result, snapshot, err)
	}
}

// runSchedule makes one run. It acts for the bucket rather than for a user.
func (s *Store) runSchedule(bucketId string, sch SnapshotSchedule, slot time.Time) (result, snapshot string, err error) {
	defer s.lockSnapshots(bucketId)()
	name, ok := s.BucketName(bucketId)
	if !ok {
		return RunFailed, "", ErrNoSuchBucket
	}

	s.mu.RLock()
	unchanged := false
	have, err := s.snapshotsLocked(bucketId, sch.Path, false)
	if err == nil {
		for _, i := range have {
			if i.Complete && i.Kind == SnapshotScheduled && i.Slot.Equal(slot) {
				snapshot = i.Id // made by another server
			}
		}
		for _, i := range have {
			if i.Complete {
				unchanged, err = s.unchangedSince(bucketId, i)
				break
			}
		}
	}
	s.mu.RUnlock()

	switch {
	case err != nil:
		return RunFailed, "", err
	case snapshot != "":
		result = RunTaken
	case unchanged:
		result = RunUnchanged
	default:
		info, _, err := s.takeSnapshot(&Principal{IsAdmin: true}, name, sch.Path, &Snapshot{Kind: SnapshotScheduled, Slot: slot})
		if errors.Is(err, ErrSnapshotEmpty) {
			result = RunEmpty
			break
		}
		if err != nil {
			return RunFailed, "", err
		}
		result, snapshot = RunTaken, info.Id
	}
	s.pruneSnapshots(bucketId, sch)
	return result, snapshot, nil
}

// unchangedSince reports whether the folder a snapshot is of is still as it
// was. The caller holds s.mu.
func (s *Store) unchangedSince(bucketId string, i *SnapshotInfo) (same bool, err error) {
	err = s.db.View(func(txn *badger.Txn) error {
		then, err := s.readFolder(txn, bucketId, i.Folder())
		if err != nil {
			return err
		}
		now, err := s.readFolder(txn, bucketId, folderPrefix(i.Path))
		if err != nil {
			return err
		}
		same = sameFiles(then, now, i.Folder(), folderPrefix(i.Path))
		return nil
	})
	return same, err
}

// pruneSnapshots deletes a schedule's snapshots past the number it keeps, all
// but one of those made for the same run, and those whose making was cut
// short. Snapshots users or restores took are never touched. The caller holds
// the bucket's snapshot lock.
func (s *Store) pruneSnapshots(bucketId string, sch SnapshotSchedule) {
	s.mu.RLock()
	have, err := s.snapshotsLocked(bucketId, sch.Path, false)
	s.mu.RUnlock()
	if err != nil {
		s.logger.Error("file storage: looking for old scheduled snapshots", "error", err)
		return
	}

	// Of those for one run every server keeps the same one, the least id.
	first := map[int64]string{}
	for _, i := range have {
		if i.Kind == SnapshotScheduled && i.Complete {
			if id, ok := first[i.Slot.Unix()]; !ok || i.Id < id {
				first[i.Slot.Unix()] = i.Id
			}
		}
	}
	kept := 0
	for _, i := range have {
		if i.Kind != SnapshotScheduled {
			continue
		}
		if !i.Complete {
			if s.now().Sub(i.TakenAt) < abandonedAfter {
				continue
			}
		} else if first[i.Slot.Unix()] == i.Id && kept < sch.Keep {
			kept++
			continue
		}
		if _, err := s.removeSnapshot(bucketId, i.Id, ""); err != nil {
			s.logger.Error("file storage: deleting an old scheduled snapshot", "snapshot", i.Id, "error", err)
		}
	}
}

// noteRun records what came of a run in the schedule. It is a change the
// server makes by itself, stamped as in DeleteUser just after the version it
// was made from: it never undoes a change someone made to the bucket, such as
// ending a share, that has yet to arrive here.
func (s *Store) noteRun(bucketId string, sch SnapshotSchedule, slot time.Time, result, snapshot string, runErr error) {
	s.mu.Lock()
	b := s.buckets[bucketId]
	if !live(b) {
		s.mu.Unlock()
		return
	}
	nb := b.clone()
	c := findSchedule(nb, sch.Path)
	if c == nil || !c.SetAt.Equal(sch.SetAt) {
		s.mu.Unlock()
		return // removed or set again meanwhile
	}
	c.LastSlot, c.LastRun, c.LastResult, c.LastError = slot, s.now().UTC(), result, ""
	if runErr != nil {
		c.LastError = runErr.Error()
		if len(c.LastError) > maxRunError {
			c.LastError = strings.ToValidUTF8(c.LastError[:maxRunError], "")
		}
	}
	if snapshot != "" {
		c.LastSnapshot = snapshot
	}
	nb.UpdatedAt = b.UpdatedAt + 1
	_, _, err := s.applyBucketLocked(nb)
	s.mu.Unlock()
	if err != nil {
		s.fail("failed to update bucket", err)
		return
	}
	s.commit([]*Bucket{nb}, nil)
}
