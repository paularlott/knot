import { resolveOpener } from '../confirm.js';

// The Files page's snapshots: taking, listing, restoring and deleting them,
// and the schedules that take them. filesSnapshots() is spread into
// filesComponent, so it has methods only, no getters, and `this` is the page.

const SNAPSHOT_ROOT = '.snapshots/';
const SNAPSHOT_NAME = /^(\d{4}-\d{2}-\d{2}T\d{2})(\d{2})(\d{2})Z-[usr][0-9a-f]{6}$/;
const SNAPSHOT_MANIFEST = '.knot-snapshot.json'; // in each snapshot: it has the metadata knot-snapshot once whole
const PAGE = 25;
const MAX_PAGE = 1000; // the most the server lists at once
const COPIES = 4; // files restored at a time

// inSnapshots reports whether a key or folder is in the read-only folder
// snapshots are kept in, or is that folder.
export function inSnapshots(key) {
  return (key + '/').startsWith(SNAPSHOT_ROOT);
}

// snapshotFromId reads what a snapshot's id says: the folder it is of and
// when it was taken.
function snapshotFromId(id) {
  const parts = id.split('/');
  const m = SNAPSHOT_NAME.exec(parts.pop());
  return m && { id, path: parts.join('/'), taken_at: `${m[1]}:${m[2]}:${m[3]}Z` };
}

// snapshotAt is the snapshot a folder being browsed is in, or null.
function snapshotAt(prefix) {
  if (!prefix.startsWith(SNAPSHOT_ROOT)) return null;
  const parts = prefix.slice(SNAPSHOT_ROOT.length).split('/');
  const at = parts.findIndex((p) => SNAPSHOT_NAME.test(p));
  return at < 0 ? null : snapshotFromId(parts.slice(0, at + 1).join('/'));
}

// snapshotFolder is the snapshot a folder is the top of, or null.
function snapshotFolder(prefix) {
  const s = snapshotAt(prefix);
  return s && prefix === `${SNAPSHOT_ROOT}${s.id}/` ? s : null;
}

const plural = (n, one, many = one + 's') => `${n} ${n === 1 ? one : many}`;

const counts = (files, folders) => [files && plural(files, 'file'), folders && plural(folders, 'folder')].filter(Boolean).join(' and ');

const emptyList = (path = '') => ({
  path, list: [], total: 0, next: '', loading: false, loaded: false, error: '', schedules: [], schedulesError: '',
});
const emptyCopy = (fields = {}) => ({
  show: false, phase: 'look', bucket: null, snapshot: null, isFolder: false, to: '', replaced: 0, missingFiles: 0, missingFolders: 0,
  modes: 0, same: 0, total: 0, restored: 0, kept: 0, failed: [], stop: false, error: '', ...fields,
});
const emptyScheduleForm = (fields = {}) => ({
  show: false, edit: false, whole: true, path: '', every: 'daily', keep: 7, error: '', saving: false, ...fields,
});

export function filesSnapshots(request) {
  // call makes an API request, and never throws: error is why it failed, in
  // plain words, and status 0 means the server could not be reached.
  async function call(url, method = 'GET', body = undefined) {
    try {
      const response = await request(url, {
        method,
        headers: { 'Content-Type': 'application/json', 'Accept': 'application/json' },
        body: body && JSON.stringify(body),
      });
      const data = await response.clone().json().catch(() => ({}));
      return { ok: response.ok, status: response.status, data, error: response.ok ? '' : await window.knotErrorMessage('', response) };
    } catch (e) {
      return { ok: false, status: 0, data: {}, error: await window.knotErrorMessage('', e) };
    }
  }

  // listAll lists every file and folder marker below a prefix, or with only
  // just the first. stopped is asked between pages.
  async function listAll(b, prefix, { only = false, stopped = () => false } = {}) {
    const files = [];
    for (let after = ''; !stopped();) {
      const q = new URLSearchParams({ prefix, limit: only ? '1' : String(MAX_PAGE) });
      if (after) q.set('after', after);
      const r = await call(`/api/files/list/${encodeURIComponent(b.name)}?${q}`);
      if (!r.ok) return r;
      for (const o of r.data.objects || []) files.push(o);
      after = r.data.is_truncated && !only ? r.data.next : '';
      if (!after) break;
    }
    return { ok: true, files };
  }

  let copies = []; // what a restore of a file or folder is to copy
  const snapshotsUrl = (b) => `/api/files/snapshots/${encodeURIComponent(b.name)}`;
  const schedulesUrl = (b) => `/api/files/snapshot-schedules/${encodeURIComponent(b.name)}`;

  return {
    snap: emptyList(),
    snapSeq: 0, // the latest load, so an earlier one that is slower is dropped
    snapDeleting: {}, // ids being deleted
    snapTake: { show: false, busy: false, bucket: null, path: '', result: null, error: '' },
    // phase is confirm, busy, done or failed
    snapRestore: { show: false, phase: 'confirm', bucket: null, snapshot: null, result: null, error: '', stopped: false, before: null },
    // Restoring a file or folder; phase is look, confirm, busy, done or failed
    snapCopy: emptyCopy(),
    snapWhole: '', // the id of the snapshot being browsed, if it can be restored from
    scheduleForm: emptyScheduleForm(),
    scheduleRemoving: false,
    snapOpener: null,

    inSnapshots,
    snapshotAt,
    snapshotFolder,

    // Writers take and restore snapshots; owners and file storage managers,
    // who have an owner's access, also delete them and set schedules.
    canSnapshot(b) {
      return !!b && (b.access === 'owner' || b.access === 'write');
    },
    canManageSnapshots(b) {
      return !!b && b.access === 'owner';
    },

    // ---- wording ----

    snapWhat(path) {
      return path || 'Whole bucket';
    },

    // The same within a sentence.
    snapOf(path) {
      return path || 'the whole bucket';
    },

    snapHow(s) {
      if (s.kind === 'scheduled') return 'Scheduled';
      if (s.kind === 'restore') return 'Before a restore';
      return s.taken_by || 'A user';
    },

    snapTime(value, timeStyle = 'short') {
      const d = new Date(value);
      return !value || isNaN(d) ? '' : d.toLocaleString(undefined, { dateStyle: 'medium', timeStyle });
    },

    snapExactTime(value) {
      const d = new Date(value);
      return !value || isNaN(d) ? '' : `${d.toLocaleString(undefined, { dateStyle: 'full', timeStyle: 'long' })} (${d.toISOString()})`;
    },

    snapQuotaOwner(b) {
      return !b || b.via === 'owner' ? 'your' : `${b.owner_name}'s`;
    },

    snapSummary() {
      const { list, total } = this.snap;
      const bytes = list.reduce((n, s) => n + s.bytes, 0);
      const count = list.length < total ? `${list.length} of ${total} snapshots listed` : plural(total, 'snapshot');
      return `${count} · ${this.formatBytes(bytes)}`;
    },

    snapError(r, b) {
      if (r.status === 413) {
        return `There isn't enough room in ${this.snapQuotaOwner(b)} file storage quota. Delete files or snapshots that are no longer needed, then try again.`;
      }
      return r.error;
    },

    // ---- focus ----

    // A dialog's focus trap returns focus to what had it, which for an item
    // of a row's menu is hidden by then, and after a delete is gone.
    keepOpener() {
      this.snapOpener = resolveOpener();
    },

    returnFocus() {
      const opener = this.snapOpener;
      this.snapOpener = null;
      const visible = (el) => !!el && el.isConnected && el.getClientRects().length > 0;
      setTimeout(() => {
        const active = document.activeElement;
        if (active && active !== document.body && visible(active) && !active.closest('[aria-modal="true"]')) return;
        (visible(opener) ? opener : document.getElementById('files-heading'))?.focus({ preventScroll: true });
      }, 250);
    },

    // ---- the snapshots view ----

    snapshotsHref(b, path = '') {
      const q = new URLSearchParams({ bucket: b.name, view: 'snapshots' });
      if (path) q.set('path', path);
      return `${location.pathname}?${q}`;
    },

    async openSnapshots(name, path = '', push = true) {
      if (!await this.loadBucket(name)) return;
      this.snap = emptyList(path);
      this.view = 'snapshots';
      if (push) this.pushLocation();
      this.$nextTick(() => document.getElementById('files-heading')?.focus());
      await this.loadSnapshots();
      if (this.view === 'snapshots') this.say(this.snap.error || this.snapSummary());
    },

    // loadSnapshots lists the first page and the schedules, or with more the
    // next page. A refresh lists as many as are on screen.
    async loadSnapshots(more = false) {
      const s = this.snap;
      const b = this.bucket;
      const seq = ++this.snapSeq;
      s.loading = true;
      const limit = more ? PAGE : Math.min(MAX_PAGE, Math.max(PAGE, s.list.length));
      const q = new URLSearchParams({ limit: String(limit) });
      if (s.path) q.set('path', s.path);
      if (more) q.set('after', s.next);
      const [snapshots, schedules] = await Promise.all([
        call(`${snapshotsUrl(b)}?${q}`),
        more ? null : call(schedulesUrl(b)),
      ]);
      if (seq !== this.snapSeq || s !== this.snap) return;
      s.loading = false;
      s.error = snapshots.error;
      if (snapshots.ok) {
        const page = snapshots.data.snapshots || [];
        s.list = more ? s.list.concat(page) : page;
        s.total = snapshots.data.total;
        s.next = snapshots.data.next || '';
        s.loaded = true;
      }
      if (schedules) {
        s.schedulesError = schedules.error;
        if (schedules.ok) s.schedules = schedules.data.schedules || [];
      }
    },

    async loadMoreSnapshots() {
      if (this.snap.loading || !this.snap.next) return;
      const had = this.snap.list.length;
      await this.loadSnapshots(true);
      this.say(this.snapSummary());
      // The button goes with the last page: carry on from the first new row.
      if (!this.snap.next) this.$nextTick(() => document.querySelectorAll('[data-snapshot-row]')[had]?.focus());
    },

    // refreshView shows a change made here, without waiting to be told of it.
    async refreshView() {
      if (this.view === 'snapshots') await this.loadSnapshots();
      else if (this.view === 'browse') await this.listFiles(false);
      else await this.loadBuckets();
    },

    // ---- taking ----

    async takeSnapshot(b, path = '') {
      const m = this.snapTake;
      this.keepOpener();
      m.show = true;
      if (m.busy) return; // the dialog says one is still being taken
      Object.assign(m, { busy: true, bucket: b, path: path.replace(/\/+$/, ''), result: null, error: '' });
      const r = await call(snapshotsUrl(b), 'POST', { path: m.path });
      m.busy = false;
      if (r.ok) {
        m.result = r.data;
      } else if (r.status === 404 && /^nothing to snapshot/i.test(r.data.error || '')) {
        m.error = m.path ? 'This folder is empty, so there is nothing to take a snapshot of.' : 'This bucket is empty, so there is nothing to take a snapshot of.';
      } else {
        m.error = this.snapError(r, b);
      }
      if (!m.show) {
        this.alert(r.ok ? `Snapshot of ${this.snapOf(m.path)} taken` : `Couldn't take a snapshot of ${this.snapOf(m.path)}. ${m.error}`, r.ok ? 'success' : 'error');
      }
      if (r.ok) await this.refreshView();
    },

    closeTake() {
      if (!this.snapTake.show) return;
      this.snapTake.show = false;
      this.returnFocus();
    },

    async viewTaken() {
      const m = this.snapTake;
      m.show = false;
      await this.openSnapshots(m.bucket.name, m.path);
    },

    // ---- restoring ----

    confirmRestore(b, snapshot) {
      const m = this.snapRestore;
      if (this.stillCopying()) return;
      if (!m.show) this.keepOpener();
      m.show = true;
      if (m.phase === 'busy') return; // the dialog says one is still running
      Object.assign(m, { phase: 'confirm', bucket: b, snapshot, result: null, error: '', stopped: false, before: null });
      this.focusSoon('snap-restore-cancel');
    },

    async restoreSnapshot() {
      const m = this.snapRestore;
      if (m.phase === 'busy') return;
      Object.assign(m, { phase: 'busy', result: null, error: '', stopped: false, before: null });
      const r = await call(snapshotsUrl(m.bucket) + '/restore', 'POST', { id: m.snapshot.id });
      if (r.ok) {
        m.result = r.data;
        m.before = r.data.before || null;
        m.phase = 'done';
      } else {
        // A restore that had begun to change files says so, and names the
        // snapshot it took first if there was anything to take.
        m.stopped = r.status === 500 && (!!r.data.before || /^the restore stopped part way/i.test(r.data.error || ''));
        m.before = r.data.before ? snapshotFromId(r.data.before) : null;
        m.error = this.snapError(r, m.bucket);
        if (r.status === 0) m.error += ' The restore may still be running, so look at the files before you try again.';
        else if (r.status < 500) m.error += ' Nothing was changed.';
        m.phase = 'failed';
      }
      if (m.show) this.focusSoon('snap-restore-title');
      else this.alert(r.ok ? this.restoreDone() : `Couldn't restore ${this.snapOf(m.snapshot.path)}. ${m.error}`, r.ok ? 'success' : 'error');
      await this.refreshView();
    },

    // restoreSame: there was nothing to do.
    restoreSame() {
      const r = this.snapRestore.result;
      return !!r && !r.before && !r.written && !r.removed && !r.kept;
    },

    restoreDone() {
      const { result: r, snapshot: s } = this.snapRestore;
      if (!r) return '';
      const what = s.path || 'The bucket';
      if (this.restoreSame()) return `${what} is already the same as this snapshot, so nothing was changed.`;
      return `${what} is back to how it was on ${this.snapTime(s.taken_at, 'medium')}: ${plural(r.written, 'file')} put back, ${r.removed} removed.`;
    },

    restoreKept() {
      const n = this.snapRestore.result?.kept || 0;
      if (!n) return '';
      return n === 1
        ? '1 file was left alone, because someone changed it while the restore ran.'
        : `${n} files were left alone, because someone changed them while the restore ran.`;
    },

    closeRestore() {
      if (!this.snapRestore.show) return;
      this.snapRestore.show = false;
      this.returnFocus();
    },

    // ---- restoring a file or folder ----

    // checkWhole finds out whether files can be restored from the snapshot
    // being browsed: by those who can write, and not while it is incomplete.
    async checkWhole() {
      const at = this.canSnapshot(this.bucket) && snapshotAt(this.prefix);
      if (!at) {
        this.snapWhole = '';
        return;
      }
      const key = `${SNAPSHOT_ROOT}${at.id}/${SNAPSHOT_MANIFEST}`;
      const r = await listAll(this.bucket, key, { only: true });
      if (snapshotAt(this.prefix)?.id !== at.id) return;
      const manifest = r.ok && r.files.find((f) => f.key === key);
      this.snapWhole = manifest && manifest.meta?.['knot-snapshot'] ? at.id : '';
    },

    canRestore(key) {
      const folder = `${SNAPSHOT_ROOT}${this.snapWhole}/`;
      return !!this.snapWhole && key.startsWith(folder) && key !== folder + SNAPSHOT_MANIFEST;
    },

    // confirmCopy looks up what restoring a file, or a folder with everything
    // in it, would change, and asks. Only what differs is copied, and only
    // over what was looked up.
    async confirmCopy(from) {
      if (this.stillCopying()) return;
      if (this.snapRestore.phase === 'busy') { // it carries on when closed
        this.keepOpener();
        this.snapRestore.show = true;
        return;
      }
      this.keepOpener();
      const snapshot = snapshotAt(from);
      const isFolder = from.endsWith('/');
      const to = (snapshot.path && snapshot.path + '/') + from.slice(SNAPSHOT_ROOT.length + snapshot.id.length + 1);
      this.snapCopy = emptyCopy({ show: true, bucket: this.bucket, snapshot, isFolder, to });
      const m = this.snapCopy;
      this.focusSoon('snap-copy-cancel');
      const opts = { only: !isFolder, stopped: () => !m.show };
      const [source, there] = await Promise.all([listAll(m.bucket, from, opts), listAll(m.bucket, to, opts)]);
      if (!m.show) return;
      const failed = [source, there].find((r) => !r.ok);
      if (failed) {
        m.error = failed.error;
        m.phase = 'failed';
        return;
      }
      const now = new Map(there.files.map((f) => [f.key, f]));
      copies = [];
      for (const f of source.files) {
        if (!isFolder && f.key !== from) continue;
        const key = to + f.key.slice(from.length);
        const cur = now.get(key);
        if (cur && cur.sha256 === f.sha256 && cur.meta?.mode === f.meta?.mode) {
          m.same++;
          continue;
        }
        const marker = key.endsWith('/');
        if (!cur) m[marker ? 'missingFolders' : 'missingFiles']++;
        else if (marker) m.modes++;
        else m.replaced++;
        copies.push({ from: f.key, to: key, etag: cur?.etag });
      }
      m.total = copies.length;
      if (!m.total && !m.same) {
        m.error = 'It is no longer in the snapshot.';
        m.phase = 'failed';
        return;
      }
      m.phase = 'confirm';
    },

    // stillCopying shows a restore that was closed and has yet to stop, so
    // that another isn't started beside it.
    stillCopying() {
      if (this.snapCopy.phase !== 'busy') return false;
      this.keepOpener();
      this.snapCopy.show = true;
      return true;
    },

    async restoreCopy() {
      const m = this.snapCopy;
      if (m.phase !== 'confirm') return;
      m.phase = 'busy';
      const list = copies;
      let next = 0;
      const copy = async () => {
        while (!m.stop && next < list.length) {
          const c = list[next++];
          const r = await call('/api/files/copy', 'POST', {
            source_bucket: m.bucket.name, source_key: c.from, dest_bucket: m.bucket.name, dest_key: c.to,
            ...(c.etag ? { if_match: c.etag } : { if_none_match: true }),
          });
          if (r.ok) m.restored++;
          else if (r.status === 412) m.kept++;
          else this.copyFailed(this.snapError(r, m.bucket), c.to);
        }
      };
      await Promise.all(Array.from({ length: COPIES }, copy));
      m.phase = 'done';
      if (m.show) this.focusSoon('snap-copy-title');
      else this.alert(this.copyDone(), this.copyAll() ? 'success' : 'error');
    },

    // Files that failed are gathered by why.
    copyFailed(error, key) {
      const failed = this.snapCopy.failed;
      let why = failed.find((f) => f.error === error);
      if (!why) {
        failed.push({ error, count: 0, keys: [] });
        why = failed[failed.length - 1];
      }
      why.count++;
      if (why.keys.length < 5) why.keys.push(key);
    },

    copyAll() {
      return this.snapCopy.restored === this.snapCopy.total;
    },

    copyTitle() {
      const m = this.snapCopy;
      if (m.phase === 'busy') return 'Restoring';
      if (m.phase === 'confirm' && !m.total) return 'Nothing to restore';
      const what = m.isFolder ? 'folder' : 'file';
      if (m.phase === 'done') return this.copyAll() ? `Restored ${what}` : (m.restored ? 'Restored in part' : 'Not restored');
      return `Restore ${what}`;
    },

    // What is there now, and what becomes of it.
    copyChanges() {
      const m = this.snapCopy;
      const lost = 'replaced and not kept';
      if (!m.isFolder) return [m.replaced ? `The file there now is different. It is ${lost}.` : 'There is no file there now.'];
      const changes = [];
      if (m.replaced) changes.push(m.replaced === 1 ? `1 file there now is different. It is ${lost}.` : `${m.replaced} files there now are different. They are ${lost}.`);
      const missing = m.missingFiles + m.missingFolders;
      if (missing) changes.push(`${counts(m.missingFiles, m.missingFolders)} no longer there ${missing === 1 ? 'is' : 'are'} put back.`);
      if (m.modes) changes.push(`${plural(m.modes, 'folder')} ${m.modes === 1 ? 'gets' : 'get'} back the permissions ${m.modes === 1 ? 'it' : 'they'} had.`);
      changes.push('Files added since the snapshot stay.');
      return changes;
    },

    // The folder whose row has Take snapshot, to keep what is there now.
    copyKeep() {
      const { to, isFolder } = this.snapCopy;
      return isFolder ? to.slice(0, -1) : to.slice(0, Math.max(0, to.lastIndexOf('/')));
    },

    copyDone() {
      const m = this.snapCopy;
      const to = m.to.replace(/\/$/, '');
      const kept = 'left alone, because someone changed';
      if (!m.isFolder) return m.restored ? `${to} restored.` : (m.kept ? `${to} was ${kept} it meanwhile.` : `${to} was not restored.`);
      const failed = m.failed.reduce((n, f) => n + f.count, 0);
      return [
        this.copyAll() ? `${to} restored: ${counts(m.replaced + m.missingFiles, m.modes + m.missingFolders)} put back.` : `${m.restored} of ${m.total} files and folders put back in ${to}.`,
        m.kept && `${m.kept} ${kept} ${m.kept === 1 ? 'it' : 'them'} meanwhile.`,
        failed && `${failed} failed.`,
        m.stop && !this.copyAll() && 'The rest were not restored, because you stopped it.',
      ].filter(Boolean).join(' ');
    },

    // Closing stops a restore: what has been copied stays.
    closeCopy() {
      const m = this.snapCopy;
      if (!m.show) return;
      m.show = false;
      m.stop = true;
      this.returnFocus();
    },

    // ---- deleting ----

    async deleteSnapshot(b, s) {
      if (this.snapDeleting[s.id]) return;
      const ok = await window.knotConfirm({
        danger: true,
        title: 'Delete snapshot',
        message: `Delete the snapshot of {name} taken on ${this.snapTime(s.taken_at, 'medium')}?`,
        name: this.snapOf(s.path),
        detail: [
          ...(s.complete ? [] : ['It may still be being taken: delete it only if it stays incomplete.']),
          'The files in use now are not touched. The snapshot cannot be brought back.',
        ],
        confirmLabel: 'Delete snapshot',
        cancelLabel: 'Keep snapshot',
      });
      if (!ok || this.snapDeleting[s.id]) return;
      this.snapDeleting[s.id] = true;
      const r = await call(`${snapshotsUrl(b)}?id=${encodeURIComponent(s.id)}`, 'DELETE');
      delete this.snapDeleting[s.id];
      if (r.ok || r.status === 404) this.alert('Snapshot deleted');
      else this.alert(`Couldn't delete the snapshot. ${r.error}`, 'error');
      await this.refreshView();
      this.returnFocus();
    },

    // ---- schedules ----

    scheduleEvery(every) {
      return { hourly: 'Hourly', daily: 'Daily', weekly: 'Weekly' }[every] || every;
    },

    // When runs happen, which is by the clock in UTC, in the user's own time.
    scheduleRuns(every) {
      const next = new Date();
      next.setUTCMinutes(0, 0, 0);
      if (every === 'hourly') {
        const past = next.getMinutes(); // some time zones are part of an hour from UTC
        return past ? `Runs every hour, at ${past} minutes past.` : 'Runs every hour, on the hour.';
      }
      next.setUTCHours(24);
      if (every === 'weekly') next.setUTCDate(next.getUTCDate() + ((8 - next.getUTCDay()) % 7));
      const time = next.toLocaleTimeString(undefined, { hour: '2-digit', minute: '2-digit' });
      if (every === 'weekly') return `Runs every ${next.toLocaleDateString(undefined, { weekday: 'long' })} at ${time} your time (Monday 00:00 UTC).`;
      return `Runs every day at ${time} your time (00:00 UTC).`;
    },

    scheduleNext(c) {
      return new Date(c.next_run) <= new Date() ? 'Due now' : this.snapTime(c.next_run);
    },

    scheduleLast(c) {
      if (!c.last_run) return 'Not run yet';
      const what = { taken: 'Snapshot taken', unchanged: 'Nothing had changed', empty: 'Folder was empty', failed: 'Failed' }[c.last_result] || c.last_result;
      return `${what}, ${this.snapTime(c.last_run)}`;
    },

    openSchedule(c = null) {
      this.keepOpener();
      this.scheduleForm = emptyScheduleForm(c
        ? { show: true, edit: true, whole: !c.path, path: c.path, every: c.every, keep: c.keep }
        : { show: true, whole: !this.snap.path, path: this.snap.path });
      this.focusSoon(c ? 'schedule-every-' + c.every : 'schedule-what-' + this.scheduleForm.whole);
    },

    closeSchedule() {
      if (!this.scheduleForm.show) return;
      this.scheduleForm.show = false;
      this.returnFocus();
    },

    async saveSchedule() {
      const f = this.scheduleForm;
      if (f.saving) return;
      f.error = '';
      const path = f.whole ? '' : f.path.trim().replace(/^\/+|\/+$/g, '');
      const keep = Number(f.keep);
      if (!f.whole && !path) {
        f.error = 'Enter a folder in this bucket, or choose the whole bucket.';
      } else if (!Number.isInteger(keep) || keep < 1 || keep > 168) {
        f.error = 'Keep between 1 and 168 snapshots.';
      } else if (!f.edit && this.snap.schedules.some((c) => c.path === path)) {
        f.error = `There is already a schedule for ${this.snapOf(path)}. Change that one instead.`;
      }
      if (f.error) return;
      f.saving = true;
      const r = await call(schedulesUrl(this.bucket), 'PUT', { path, every: f.every, keep });
      f.saving = false;
      if (!r.ok) {
        f.error = r.error;
        return;
      }
      if (f === this.scheduleForm) this.closeSchedule();
      this.alert(`${this.scheduleEvery(f.every)} snapshots of ${this.snapOf(path)} ${f.edit ? 'changed' : 'set up'}`);
      await this.refreshView();
    },

    async removeSchedule(c) {
      if (this.scheduleRemoving) return;
      const ok = await window.knotConfirm({
        danger: true,
        title: 'Remove schedule',
        message: `Stop taking ${c.every} snapshots of {name}?`,
        name: this.snapOf(c.path),
        detail: 'The snapshots already taken are kept until someone deletes them.',
        confirmLabel: 'Remove schedule',
        cancelLabel: 'Keep schedule',
      });
      if (!ok || this.scheduleRemoving) return;
      this.scheduleRemoving = true;
      const r = await call(`${schedulesUrl(this.bucket)}?path=${encodeURIComponent(c.path)}`, 'DELETE');
      this.scheduleRemoving = false;
      if (r.ok || r.status === 404) this.alert(`Schedule for ${this.snapOf(c.path)} removed`);
      else this.alert(`Couldn't remove the schedule. ${r.error}`, 'error');
      await this.refreshView();
      this.returnFocus();
    },
  };
}
