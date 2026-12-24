import ace from "ace-builds/src-noconflict/ace";
import { sortable } from "../components/sortable.js";
import { filesSnapshots, inSnapshots } from "./filesSnapshots.js";
import "ace-builds/src-noconflict/mode-text";
import "ace-builds/src-noconflict/mode-markdown";
import "ace-builds/src-noconflict/mode-yaml";
import "ace-builds/src-noconflict/mode-toml";
import "ace-builds/src-noconflict/mode-php";
import "ace-builds/src-noconflict/mode-python";
import "ace-builds/src-noconflict/mode-sh";
import "ace-builds/src-noconflict/mode-json";
import "ace-builds/src-noconflict/mode-javascript";
import "ace-builds/src-noconflict/mode-html";
import "ace-builds/src-noconflict/mode-css";
import "ace-builds/src-noconflict/mode-xml";
import "ace-builds/src-noconflict/mode-ini";
import "ace-builds/src-noconflict/mode-properties";
import "ace-builds/src-noconflict/mode-sql";
import "ace-builds/src-noconflict/mode-golang";
import "ace-builds/src-noconflict/mode-dockerfile";
import "ace-builds/src-noconflict/mode-makefile";
import "ace-builds/src-noconflict/mode-terraform";
import "ace-builds/src-noconflict/theme-github";
import "ace-builds/src-noconflict/theme-github_dark";
import "ace-builds/src-noconflict/ext-searchbox";

// Files page: buckets, a browser for the files in a bucket, uploads,
// a small-text-file editor, sharing and (for file storage managers)
// transfers. Everything goes through the /api/files API. Snapshots are in
// filesSnapshots.js.

const TEXT_EDIT_LIMIT = 1024 * 1024;

const TEXT_EXTENSIONS = new Set([
  'txt', 'md', 'markdown', 'toml', 'yaml', 'yml', 'json', 'jsonc', 'ini', 'cfg', 'conf', 'env',
  'properties', 'xml', 'csv', 'tsv', 'log', 'sh', 'bash', 'zsh', 'fish', 'py', 'js', 'mjs', 'ts',
  'go', 'rs', 'rb', 'php', 'java', 'kt', 'c', 'h', 'cpp', 'hpp', 'cs', 'sql', 'html', 'htm', 'css',
  'scss', 'less', 'tf', 'hcl', 'nomad', 'dockerfile', 'gitignore', 'editorconfig', 'service', 'php', 'rst', 'lua', 'pl', 'makefile', 'mk', 'tpl', 'tmpl',
]);

// The editor's languages, by Ace mode. The mode is chosen from the file's
// name; anything not listed is plain text, and the dialog lets the user pick.
const EDITOR_LANGUAGES = [
  ['text', 'Plain text'], ['markdown', 'Markdown'], ['yaml', 'YAML'], ['toml', 'TOML'], ['json', 'JSON'],
  ['php', 'PHP'], ['python', 'Python'], ['sh', 'Shell'], ['javascript', 'JavaScript'], ['html', 'HTML'],
  ['css', 'CSS'], ['xml', 'XML'], ['ini', 'INI'], ['properties', 'Properties'], ['sql', 'SQL'],
  ['golang', 'Go'], ['dockerfile', 'Dockerfile'], ['makefile', 'Makefile'], ['terraform', 'HCL / Terraform'],
];

const EDITOR_MODE_BY_EXTENSION = {
  md: 'markdown', markdown: 'markdown', yaml: 'yaml', yml: 'yaml', toml: 'toml', json: 'json', jsonc: 'json',
  php: 'php', py: 'python', sh: 'sh', bash: 'sh', zsh: 'sh', fish: 'sh', js: 'javascript', mjs: 'javascript',
  html: 'html', htm: 'html', css: 'css', xml: 'xml', ini: 'ini', cfg: 'ini', conf: 'ini', properties: 'properties',
  env: 'properties', sql: 'sql', go: 'golang', dockerfile: 'dockerfile', mk: 'makefile', makefile: 'makefile',
  tf: 'terraform', hcl: 'terraform', nomad: 'terraform', service: 'ini', editorconfig: 'ini',
};

// editorModeFor picks the language for a file from its name.
function editorModeFor(key) {
  const name = (key.split('/').pop() || '').toLowerCase();
  if (name === 'dockerfile' || name.startsWith('dockerfile.')) return 'dockerfile';
  if (name === 'makefile') return 'makefile';
  const ext = name.includes('.') ? name.split('.').pop() : name.replace(/^\./, '');
  return EDITOR_MODE_BY_EXTENSION[ext] || 'text';
}

function darkTheme() {
  let dark = null;
  try { dark = JSON.parse(localStorage.getItem('_x_darkMode')); } catch (e) { /* unreadable: use the default */ }
  return dark == null ? true : dark;
}

function encodeKey(key) {
  return key.split('/').map(encodeURIComponent).join('/');
}

// request is fetch for the files API; an expired session goes to the
// login page, as on every other page.
async function request(url, opts) {
  const response = await fetch(url, opts);
  if (response.status === 401) window.location.href = '/logout';
  return response;
}

function jsonHeaders() {
  return { 'Content-Type': 'application/json', 'Accept': 'application/json' };
}

// apiError is a plain-language reason for a failed request, from the
// server's message or the status (see knotErrorMessage in live.js). With
// an action it says what failed: "Couldn't open the bucket. ...".
async function apiError(response, action = '') {
  return window.knotErrorMessage(action, response);
}

function formatBytes(n) {
  if (!n) return '0 B';
  const units = ['B', 'KiB', 'MiB', 'GiB', 'TiB'];
  let i = 0;
  let v = n;
  while (v >= 1024 && i < units.length - 1) { v /= 1024; i++; }
  return (i === 0 ? v : v.toFixed(1)) + ' ' + units[i];
}

// Buckets are named "<username>--<name>"; the API gives each a display_name,
// the short name for the caller's own buckets and the full name for others'.
// API calls always use the full name.
function shortName(name) {
  const i = name.indexOf('--');
  return i < 0 ? name : name.slice(i + 2);
}

// Fresh dialog state.
const emptyShareForm = () => ({ type: 'user', query: '', id: '', write: false, open: false, active: -1, error: '' });
const emptyTransfer = (show = false, bucket = null) => ({ show, bucket, id: '', username: '', query: '', open: false, active: -1, force: false, error: '', saving: false });
const emptyEditor = (fields = {}) => ({ show: false, key: '', content: '', original: '', etag: '', isNew: false, loading: false, saving: false, error: '', mode: 'text', ...fields });

window.filesComponent = function (canOwn, isAdmin, canShare, canTransfer) {
  return {
    canOwn,
    isAdmin,
    canShare,
    canTransfer,
    ...filesSnapshots(request),
    loading: true,
    view: 'buckets',
    announce: '',

    // Buckets
    buckets: [],
    showAll: false,
    searchTerm: '',
    bucketSort: sortable('file-buckets', {
      name: (b) => b.display_name || b.name,
      owner: (b) => b.owner_name,
      files: { value: (b) => b.count, dir: 'desc' },
      size: { value: (b) => b.size, dir: 'desc' },
    }),
    // Sorts the loaded part of a folder; folders stay above files.
    fileSort: sortable('files', {
      name: (e) => e.name,
      size: { value: (e) => e.size, dir: 'desc' },
      modified: { value: (e) => (e.modified_at ? Date.parse(e.modified_at) : null), dir: 'desc' },
    }),
    usage: null,

    // Browser
    bucket: null,
    prefix: '',
    folders: [],
    files: [],
    next: '',
    truncated: false,
    listing: false,
    dragOver: false,
    uploads: [],

    // Dialogs
    createModal: { show: false, name: '', error: '', saving: false },
    bucketQuotaModal: false,
    deleteBucketModal: { show: false, bucket: null, error: '', saving: false },
    shareModal: { show: false, bucket: null, error: '', saving: false, showAddForm: false, removeGrant: null, form: emptyShareForm() },
    transferModal: emptyTransfer(),
    deleteFileModal: { show: false, entry: null, isFolder: false, error: '', saving: false },
    editor: emptyEditor(),
    aceEditor: null,
    languages: EDITOR_LANGUAGES,
    renameModal: { show: false, entry: null, isFolder: false, name: '', error: '', saving: false },
    dropTarget: null, // the folder an entry being dragged is over, '' for the bucket's top level
    newFileModal: { show: false, name: '', error: '' },
    shareUsers: [],
    shareGroups: [],
    shareTargetsLoaded: false,

    async init() {
      window.addEventListener('popstate', () => this.loadFromLocation());
      await this.loadFromLocation();

      window.addEventListener('theme-change', (e) => {
        if (this.aceEditor) this.aceEditor.setTheme(e.detail.dark_theme ? 'ace/theme/github_dark' : 'ace/theme/github');
      });

      // Other people's changes, and other servers', arrive as they happen.
      if (window.sseClient) {
        window.sseClient.subscribe('files:changed', (payload) => this.filesChanged(payload));
        window.sseClient.subscribe('reconnected', () => this.filesChanged(null));
        // Only the last of the changes held while updates are paused arrives.
        window.addEventListener('knot:live-changed', (e) => { if (!e.detail.paused) this.filesChanged(null); });
      }
    },

    // filesChanged gathers the buckets that changed and, once they have
    // settled, refreshes what is on screen: the bucket list, or the open
    // bucket and the folder being browsed or its snapshots. Files and
    // snapshots are told apart, as one can change a lot without the other.
    changedIds: new Map(),
    changedAll: false,
    changedTimer: null,

    filesChanged(payload) {
      const ids = payload && payload.bucket_ids;
      if (ids && ids.length) {
        ids.forEach(id => {
          // A bucket with no files named changed as a whole.
          const keys = (payload.changes || []).filter(c => c.bucket_id === id).map(c => c.key);
          const was = this.changedIds.get(id) || {};
          this.changedIds.set(id, {
            files: was.files || !keys.length || keys.some(k => !inSnapshots(k)),
            snapshots: was.snapshots || !keys.length || keys.some(inSnapshots),
          });
        });
      } else {
        this.changedAll = true;
      }
      clearTimeout(this.changedTimer);
      this.changedTimer = setTimeout(() => this.applyFilesChanged(), 500);
    },

    async applyFilesChanged() {
      if (this.listing || this.loading || this.snap.loading) {
        // Something is already being loaded; look again once it has.
        this.changedTimer = setTimeout(() => this.applyFilesChanged(), 500);
        return;
      }
      const all = this.changedAll;
      const ids = this.changedIds;
      this.changedAll = false;
      this.changedIds = new Map();

      if (this.view === 'buckets') {
        await this.loadBuckets();
        return;
      }
      const changed = this.bucket && (all ? { files: true, snapshots: true } : ids.get(this.bucket.id));
      if (!changed) return;
      const shown = this.view === 'snapshots'
        ? changed.snapshots
        : changed.files || !this.prefix || inSnapshots(this.prefix);
      if (shown) {
        const b = await this.refreshBucket(this.bucket.name);
        if (!b) {
          // Deleted, or no longer shared with this user.
          this.alert('This bucket is no longer available.', 'error');
          await this.showBuckets();
          return;
        }
        await this.refreshView();
      }
    },

    say(message) {
      // Re-set so repeated identical messages are announced again.
      this.announce = '';
      this.$nextTick(() => { this.announce = message; });
    },

    // The shared alert is itself a live region, so don't announce twice.
    alert(msg, type = 'success') {
      this.$dispatch('show-alert', { msg, type });
    },

    formatBytes,

    // Focus a dialog's main field once the dialog's focus trap has taken
    // effect (it focuses the first focusable element, the close button).
    focusSoon(id) {
      setTimeout(() => document.getElementById(id)?.focus(), 250);
    },

    formatDate(value) {
      if (!value) return '';
      const d = new Date(value);
      return isNaN(d) ? '' : d.toLocaleString();
    },

    // yourAccess describes the caller's own relationship to a bucket: owner,
    // a share (and through what), or "Manager" when they reach it only as a
    // file storage manager.
    yourAccess(b) {
      if (!b.via) return 'Manager';
      if (b.via === 'owner') return 'Owner';
      const via = { user: '', group: ' · group', all: ' · all users' }[b.via] || '';
      return this.accessLabel(b.granted) + via;
    },

    yourAccessClass(b) {
      if (!b.via) return 'app-badge-purple';
      if (b.via === 'owner') return 'app-badge-success';
      return b.granted === 'write' ? 'app-badge-info' : 'app-badge-neutral';
    },

    accessLabel(access) {
      return { owner: 'Owner', write: 'Read & write', read: 'Read only' }[access] || access;
    },

    // ---------------------------------------------------------------
    // Navigation
    // ---------------------------------------------------------------

    async loadFromLocation() {
      const params = new URLSearchParams(location.search);
      const bucket = params.get('bucket');
      if (bucket && params.get('view') === 'snapshots') {
        await this.openSnapshots(bucket, params.get('path') || '', false);
      } else if (bucket) {
        await this.openBucket(bucket, params.get('prefix') || '', false);
      } else {
        this.view = 'buckets';
        this.bucket = null;
        await this.loadBuckets();
      }
      this.loading = false;
    },

    // The address of a bucket (and folder in it), so names can be real links:
    // a plain click opens in place, a modified one in a new tab.
    locationHref(bucket, prefix = '') {
      const u = new URL(location.pathname, location.origin);
      if (bucket) u.searchParams.set('bucket', bucket);
      if (prefix) u.searchParams.set('prefix', prefix);
      return u.pathname + u.search;
    },

    pushLocation() {
      const u = new URL(location.href);
      u.search = '';
      if (this.view === 'browse' && this.bucket) {
        u.searchParams.set('bucket', this.bucket.name);
        if (this.prefix) u.searchParams.set('prefix', this.prefix);
      } else if (this.view === 'snapshots' && this.bucket) {
        u.search = new URL(this.snapshotsHref(this.bucket, this.snap.path), u).search;
      }
      history.pushState(null, '', u.toString());
    },

    async showBuckets() {
      this.view = 'buckets';
      this.bucket = null;
      this.pushLocation();
      await this.loadBuckets();
      this.$nextTick(() => document.getElementById('files-heading')?.focus());
    },

    get breadcrumbs() {
      const crumbs = [];
      if (!this.prefix) return crumbs;
      let acc = '';
      for (const part of this.prefix.split('/').filter(Boolean)) {
        acc += part + '/';
        crumbs.push({ name: part, prefix: acc });
      }
      return crumbs;
    },

    // ---------------------------------------------------------------
    // Buckets
    // ---------------------------------------------------------------

    async loadBuckets() {
      const response = await request('/api/files/buckets' + (this.showAll ? '?all=true' : ''), { headers: jsonHeaders() });
      if (!response.ok) {
        this.alert(await apiError(response, 'load the buckets'), 'error');
        return;
      }
      const data = await response.json();
      this.buckets = data.buckets || [];
      await this.loadUsage();
    },

    clearBucketSearch() {
      this.searchTerm = '';
      document.getElementById('bucket-search')?.focus();
    },

    get filteredBuckets() {
      const term = this.searchTerm.trim().toLowerCase();
      if (!term) return this.buckets;
      return this.buckets.filter(b => b.name.includes(term) || (b.owner_name || '').toLowerCase().includes(term));
    },

    label(b) {
      return b ? (b.display_name || b.name) : '';
    },

    // Owners share and transfer their own buckets with the matching
    // permission; file storage administrators manage every bucket.
    canShareBucket(b) {
      return !!b && (this.isAdmin || (b.via === 'owner' && this.canShare));
    },
    canTransferBucket(b) {
      return !!b && (this.isAdmin || (b.via === 'owner' && this.canTransfer));
    },

    // The name the bucket will have once the selected user owns it.
    get transferNewName() {
      const m = this.transferModal;
      if (!m.bucket) return '';
      return (m.username ? m.username.toLowerCase() : '<new owner>') + '--' + shortName(m.bucket.name);
    },

    get usageText() {
      if (!this.usage) return '';
      const used = formatBytes(this.usage.used_bytes);
      const buckets = `${this.usage.buckets}${this.usage.max_buckets ? ' of ' + this.usage.max_buckets : ''} ${this.usage.buckets === 1 && !this.usage.max_buckets ? 'bucket' : 'buckets'}`;
      if (!this.usage.quota_bytes) return `${used} used in your buckets · ${buckets}`;
      return `${used} of ${formatBytes(this.usage.quota_bytes)} used (${this.usagePercent}%) · ${buckets}`;
    },

    get usagePercent() {
      if (!this.usage || !this.usage.quota_bytes) return 0;
      return Math.min(100, Math.round(this.usage.used_bytes * 100 / this.usage.quota_bytes));
    },

    async loadUsage() {
      const usage = await request('/api/files/usage', { headers: jsonHeaders() });
      this.usage = usage.ok ? await usage.json() : null;
    },

    get atBucketLimit() {
      return !!(this.usage && this.usage.max_buckets && this.usage.buckets >= this.usage.max_buckets);
    },

    // Check the bucket limit up front so nobody fills in the form only to
    // be refused.
    async openCreate() {
      await this.loadUsage();
      if (this.atBucketLimit) {
        this.bucketQuotaModal = true;
        return;
      }
      this.createModal = { show: true, name: '', error: '', saving: false };
      this.focusSoon('bucket-name');
    },

    async createBucket() {
      const name = this.createModal.name.trim();
      if (!/^[a-z0-9][a-z0-9-]{1,28}[a-z0-9]$/.test(name) || name.includes('--')) {
        this.createModal.error = 'Use 3-30 lowercase letters, digits and hyphens, starting and ending with a letter or digit, without --.';
        return;
      }
      this.createModal.saving = true;
      const response = await request('/api/files/buckets', { method: 'POST', headers: jsonHeaders(), body: JSON.stringify({ name }) });
      this.createModal.saving = false;
      if (!response.ok) {
        this.createModal.error = await apiError(response);
        return;
      }
      this.createModal.show = false;
      this.alert(`Bucket ${name} created`);
      await this.loadBuckets();
    },

    confirmDeleteBucket(b) {
      this.deleteBucketModal = { show: true, bucket: b, error: '', saving: false };
    },

    async deleteBucket() {
      const b = this.deleteBucketModal.bucket;
      this.deleteBucketModal.saving = true;
      const response = await request(`/api/files/buckets/${encodeURIComponent(b.name)}?force=true`, { method: 'DELETE', headers: jsonHeaders() });
      this.deleteBucketModal.saving = false;
      if (!response.ok) {
        this.deleteBucketModal.error = await apiError(response);
        return;
      }
      this.deleteBucketModal.show = false;
      this.alert(`Bucket ${this.label(b)} deleted`);
      if (this.view !== 'buckets') {
        await this.showBuckets();
      } else {
        await this.loadBuckets();
      }
    },

    // ---------------------------------------------------------------
    // Sharing and transfer
    // ---------------------------------------------------------------

    async loadShareTargets() {
      if (this.shareTargetsLoaded) return;
      const response = await request('/api/files/share-targets', { headers: jsonHeaders() });
      if (response.ok) {
        const data = await response.json();
        this.shareUsers = data.users || [];
        this.shareGroups = data.groups || [];
        this.shareTargetsLoaded = true;
      }
    },

    async refreshBucket(name) {
      const response = await request(`/api/files/buckets/${encodeURIComponent(name)}`, { headers: jsonHeaders() });
      if (!response.ok) return null;
      const b = await response.json();
      const i = this.buckets.findIndex(x => x.name === name);
      if (i >= 0) this.buckets[i] = b;
      if (this.bucket && this.bucket.name === name) this.bucket = b;
      return b;
    },

    async openShare(b) {
      await this.loadShareTargets();
      const fresh = await this.refreshBucket(b.name) || b;
      this.shareModal = { show: true, bucket: fresh, error: '', saving: false, showAddForm: false, removeGrant: null, form: emptyShareForm() };
    },

    openAddShare() {
      this.shareModal.form = emptyShareForm();
      this.shareModal.showAddForm = true;
      this.focusSoon('share-target');
    },

    setShareType(type) {
      const f = this.shareModal.form;
      f.type = type;
      f.query = '';
      f.id = '';
      f.error = '';
      f.active = -1;
      if (type !== 'all') this.focusSoon('share-target');
    },

    grantLabel(g) {
      if (g.type === 'all') return 'All users';
      return g.name || g.id;
    },

    grantTypeLabel(g) {
      return { user: 'User', group: 'Group', all: 'Everyone' }[g.type] || g.type;
    },

    // Combobox options: users or groups matching the typed text, leaving out
    // those the bucket is already shared with.
    shareOptions() {
      const f = this.shareModal.form;
      const q = f.query.trim().toLowerCase();
      const granted = new Set((this.shareModal.bucket?.grants || []).filter(g => g.type === f.type).map(g => g.id));
      const all = f.type === 'group'
        ? this.shareGroups.map(g => ({ id: g.group_id, name: g.name }))
        : this.shareUsers.filter(u => !u.self).map(u => ({ id: u.user_id, name: u.username }));
      return all.filter(o => !granted.has(o.id) && (!q || o.name.toLowerCase().includes(q))).slice(0, 50);
    },

    // Only users who may own buckets can receive one, the current owner
    // aside; an administrator can take a bucket back themselves.
    transferOptions() {
      const m = this.transferModal;
      const q = m.query.trim().toLowerCase();
      return this.shareUsers
        .filter(u => u.can_own && u.user_id !== m.bucket?.owner_id && (!q || u.username.toLowerCase().includes(q)))
        .slice(0, 50)
        .map(u => ({ id: u.user_id, name: u.username }));
    },

    // Shared keyboard handling for both comboboxes.
    comboKeydown(event, state, options, select) {
      if (event.key === 'ArrowDown' || event.key === 'ArrowUp') {
        const listbox = document.getElementById(event.target.getAttribute('aria-controls'));
        this.$nextTick(() => {
          const item = listbox && listbox.querySelectorAll('[role="option"]')[state.active];
          if (item) item.scrollIntoView({ block: 'nearest' });
        });
      }
      if (event.key === 'ArrowDown') {
        event.preventDefault();
        state.open = true;
        state.active = options.length ? (state.active + 1) % options.length : -1;
      } else if (event.key === 'ArrowUp') {
        event.preventDefault();
        state.open = true;
        state.active = options.length ? (state.active <= 0 ? options.length - 1 : state.active - 1) : -1;
      } else if (event.key === 'Enter') {
        if (state.open && state.active >= 0 && options[state.active]) {
          event.preventDefault();
          select(options[state.active]);
        }
      } else if (event.key === 'Escape' && state.open) {
        event.preventDefault();
        event.stopPropagation();
        state.open = false;
      }
    },

    comboInput(state) {
      state.id = '';
      state.open = true;
      state.active = -1;
    },

    selectShareOption(o) {
      const f = this.shareModal.form;
      f.id = o.id;
      f.query = o.name;
      f.open = false;
      f.error = '';
    },

    selectTransferOption(o) {
      const m = this.transferModal;
      m.id = o.id;
      m.username = o.name;
      m.query = o.name;
      m.open = false;
      m.error = '';
    },

    // resolveTyped accepts a name typed in full without picking it from the list.
    resolveTyped(query, options) {
      const q = query.trim().toLowerCase();
      return options.find(o => o.name.toLowerCase() === q) || null;
    },

    async addShare() {
      const m = this.shareModal;
      const f = m.form;
      let name = '';
      if (f.type !== 'all') {
        if (!f.id) {
          const match = this.resolveTyped(f.query, this.shareOptions());
          if (match) this.selectShareOption(match);
        }
        if (!f.id) {
          f.error = f.type === 'group' ? 'Choose a group from the list.' : 'Choose a user from the list.';
          return;
        }
        name = f.id;
      }
      const label = f.type === 'all' ? 'all users' : f.query;
      if (await this.sendGrant({ type: f.type, name, access: f.write ? 'write' : 'read' }, f)) {
        m.showAddForm = false;
        this.say(`Shared ${this.label(m.bucket)} with ${label}, ${f.write ? 'read and write' : 'read only'}`);
      }
    },

    async toggleGrantWrite(g) {
      const write = g.access !== 'write';
      if (await this.sendGrant({ type: g.type, name: g.id, access: write ? 'write' : 'read' }, this.shareModal)) {
        this.say(`${this.grantLabel(g)} now has ${write ? 'read and write' : 'read only'} access`);
      }
    },

    async sendGrant(req, errorTarget) {
      const m = this.shareModal;
      m.saving = true;
      errorTarget.error = '';
      const response = await request(`/api/files/buckets/${encodeURIComponent(m.bucket.name)}/share`, { method: 'POST', headers: jsonHeaders(), body: JSON.stringify(req) });
      m.saving = false;
      if (!response.ok) {
        errorTarget.error = await apiError(response);
        return false;
      }
      m.bucket = await response.json();
      await this.refreshBucket(m.bucket.name);
      return true;
    },

    async removeGrant() {
      const m = this.shareModal;
      const g = m.removeGrant;
      m.removeGrant = null;
      m.saving = true;
      m.error = '';
      const response = await request(`/api/files/buckets/${encodeURIComponent(m.bucket.name)}/unshare`, { method: 'POST', headers: jsonHeaders(), body: JSON.stringify({ type: g.type, name: g.id }) });
      m.saving = false;
      if (!response.ok) {
        m.error = await apiError(response);
        return;
      }
      m.bucket = await response.json();
      await this.refreshBucket(m.bucket.name);
      this.say(`Stopped sharing ${this.label(m.bucket)} with ${this.grantLabel(g)}`);
    },

    async openTransfer(b) {
      await this.loadShareTargets();
      this.transferModal = emptyTransfer(true, b);
      this.focusSoon('transfer-user');
    },

    async transferBucket() {
      const m = this.transferModal;
      if (!m.id) {
        const match = this.resolveTyped(m.query, this.transferOptions());
        if (match) this.selectTransferOption(match);
      }
      if (!m.id) { m.error = 'Choose the new owner from the list.'; return; }
      m.saving = true;
      const response = await request(`/api/files/buckets/${encodeURIComponent(m.bucket.name)}/transfer`, { method: 'POST', headers: jsonHeaders(), body: JSON.stringify({ user: m.id, force: this.isAdmin && m.force }) });
      m.saving = false;
      if (!response.ok) {
        m.error = await apiError(response);
        return;
      }
      m.show = false;
      this.alert(`Bucket ${this.label(m.bucket)} transferred to ${m.username} as ${this.transferNewName}`);
      await this.loadBuckets();
    },

    // ---------------------------------------------------------------
    // Browsing
    // ---------------------------------------------------------------

    // Whether files can be changed where the user is: snapshots are read-only.
    get canWrite() {
      return this.canSnapshot(this.bucket) && !inSnapshots(this.prefix);
    },

    // loadBucket makes a bucket the open one, or goes back to the list.
    async loadBucket(name) {
      const response = await request(`/api/files/buckets/${encodeURIComponent(name)}`, { headers: jsonHeaders() });
      if (!response.ok) {
        this.alert(await apiError(response, 'open the bucket'), 'error');
        this.view = 'buckets';
        await this.loadBuckets();
        return false;
      }
      this.bucket = await response.json();
      return true;
    },

    async openBucket(name, prefix = '', push = true) {
      if (!await this.loadBucket(name)) return;
      this.view = 'browse';
      await this.openPrefix(prefix, push);
    },

    async openPrefix(prefix, push = true) {
      this.prefix = prefix;
      if (push) this.pushLocation();
      await this.listFiles(false);
      this.$nextTick(() => document.getElementById('files-heading')?.focus());
    },

    async listFiles(more) {
      this.listing = true;
      const q = new URLSearchParams({ delimiter: '/', limit: '500' });
      if (this.prefix) q.set('prefix', this.prefix);
      if (more && this.next) q.set('after', this.next);
      const response = await request(`/api/files/list/${encodeURIComponent(this.bucket.name)}?${q}`, { headers: jsonHeaders() });
      this.listing = false;
      if (!response.ok) {
        this.alert(await apiError(response, 'list the files'), 'error');
        return;
      }
      const data = await response.json();
      const folders = (data.prefixes || []).map(p => ({ prefix: p, name: p.slice(this.prefix.length).replace(/\/$/, '') }));
      // The folder's own marker, the object that keeps an empty folder (as
      // NFS clients, rclone and S3 tools make), is the folder, not a file in it.
      const files = (data.objects || [])
        .filter(o => o.key !== this.prefix)
        .map(o => ({ ...o, name: o.key.slice(this.prefix.length) }));
      this.folders = more ? this.folders.concat(folders) : folders;
      this.files = more ? this.files.concat(files) : files;
      this.next = data.next || '';
      this.truncated = !!data.is_truncated;
      if (!more) await this.checkWhole();
      if (!more) {
        const count = this.folders.length + this.files.length;
        this.say(`${this.label(this.bucket)}${this.prefix ? ' / ' + this.prefix : ''}: ${count} ${count === 1 ? 'item' : 'items'}`);
      }
    },

    objectUrl(key) {
      return `/api/files/objects/${encodeURIComponent(this.bucket.name)}/${encodeKey(key)}`;
    },

    downloadUrl(f) {
      return this.objectUrl(f.key);
    },

    isEditable(f) {
      if (f.size > TEXT_EDIT_LIMIT) return false;
      const type = (f.content_type || '').toLowerCase();
      if (type.startsWith('text/') || /(json|yaml|toml|xml|javascript|x-sh)/.test(type)) return true;
      const name = f.name.toLowerCase();
      const ext = name.includes('.') ? name.split('.').pop() : name;
      return TEXT_EXTENSIONS.has(ext) || name.startsWith('.');
    },

    // ---- moving by dragging a row onto a folder, or onto the path above the list ----

    ENTRY_MIME: 'application/x-knot-file-entry',

    isEntryDrag(event) {
      return Array.from(event.dataTransfer?.types || []).includes(this.ENTRY_MIME);
    },

    dragEntry(event, entry, isFolder) {
      if (!this.canWrite) return;
      event.dataTransfer.setData(this.ENTRY_MIME, JSON.stringify({ isFolder, key: isFolder ? '' : entry.key, prefix: isFolder ? entry.prefix : '' }));
      event.dataTransfer.effectAllowed = 'move';

      // Drag a small label with the name, not a picture of the whole row (or, for
      // a folder, of the link inside it).
      const chip = document.createElement('div');
      chip.textContent = entry.name + (isFolder ? '/' : '');
      chip.style.cssText = 'position:fixed;top:-100px;left:-100px;padding:6px 12px;border-radius:8px;font:500 13px system-ui,sans-serif;'
        + 'background:#1d4ed8;color:#fff;box-shadow:0 4px 12px rgba(0,0,0,.35);max-width:260px;white-space:nowrap;overflow:hidden;text-overflow:ellipsis';
      document.body.appendChild(chip);
      event.dataTransfer.setDragImage(chip, 12, 14);
      setTimeout(() => chip.remove(), 0);
    },

    // overFolder marks a folder as the drop target while a row is dragged over it.
    overFolder(event, prefix) {
      if (!this.canWrite || inSnapshots(prefix) || !this.isEntryDrag(event)) return;
      event.dataTransfer.dropEffect = 'move';
      this.dropTarget = prefix;
    },

    async dropOnFolder(event, prefix) {
      this.dropTarget = null;
      if (!this.canWrite || inSnapshots(prefix) || !this.isEntryDrag(event)) return;
      let moved;
      try { moved = JSON.parse(event.dataTransfer.getData(this.ENTRY_MIME)); } catch (e) { return; }
      const entry = moved.isFolder
        ? { prefix: moved.prefix, name: moved.prefix.replace(/\/+$/, '').split('/').pop() }
        : { key: moved.key, name: moved.key.split('/').pop() };
      const err = await this.moveTo(entry, moved.isFolder, prefix);
      if (err) this.alert(err, 'error');
    },

    // moveTo moves a file, or a folder with everything in it, into the folder
    // dest ('' for the bucket's top level), keeping its name. It returns an
    // error message, or '' when it worked.
    async moveTo(entry, isFolder, dest) {
      const from = isFolder ? entry.prefix.replace(/\/+$/, '') : entry.key;
      const to = dest + entry.name;
      if (to === from) return '';
      if (isFolder && (dest === entry.prefix || dest.startsWith(entry.prefix))) return 'A folder cannot be moved into itself.';
      const body = { bucket: this.bucket.name, from, to, overwrite: false };
      const response = await request('/api/files/move', { method: 'POST', headers: jsonHeaders(), body: JSON.stringify(body) });
      if (response.status === 409) return `${dest || 'The top level'} already has a file or folder named ${entry.name}.`;
      if (!response.ok) return await apiError(response, `move ${entry.name}`);
      this.alert(`${entry.name} moved to ${dest ? dest.replace(/\/$/, '') : 'the top level'}`);
      await this.listFiles(false);
      return '';
    },

    // Rename also moves: the new name is a path in the bucket, so a bare name
    // stays in this folder and one with slashes goes to another. The server moves
    // the file, or the folder with everything in it, and creates folders as needed.
    openRename(entry, isFolder) {
      const key = isFolder ? entry.prefix.replace(/\/+$/, '') : entry.key;
      this.renameModal = { show: true, entry, isFolder, name: key, error: '', saving: false };
      this.focusSoon('rename-name');
    },

    async renameEntry() {
      const m = this.renameModal;
      const to = m.name.trim().replace(/^\/+/, '').replace(/\/+$/, '');
      const from = m.isFolder ? m.entry.prefix.replace(/\/+$/, '') : m.entry.key;
      if (!to || to.split('/').some(p => p === '' || p === '.' || p === '..')) {
        m.error = 'Enter a name or a path in this bucket, such as archive/report.txt.';
        return;
      }
      if (to === from) {
        m.show = false;
        return;
      }
      if (m.isFolder && to.startsWith(from + '/')) {
        m.error = 'A folder cannot be moved into itself.';
        return;
      }
      m.saving = true;
      m.error = '';
      const body = { bucket: this.bucket.name, from, to, overwrite: false };
      const response = await request('/api/files/move', { method: 'POST', headers: jsonHeaders(), body: JSON.stringify(body) });
      m.saving = false;
      if (response.status === 409) {
        m.error = `${to} already exists.`;
        return;
      }
      if (!response.ok) {
        m.error = await apiError(response);
        return;
      }
      m.show = false;
      const moved = to.includes('/') && to.slice(0, to.lastIndexOf('/') + 1) !== from.slice(0, from.lastIndexOf('/') + 1);
      this.alert(`${from} ${moved ? 'moved' : 'renamed'} to ${to}`);
      await this.listFiles(false);
    },

    confirmDeleteFile(entry, isFolder) {
      this.deleteFileModal = { show: true, entry, isFolder, error: '', saving: false };
    },

    async deleteKeys(keys) {
      for (const key of keys) {
        const response = await request(this.objectUrl(key), { method: 'DELETE', headers: jsonHeaders() });
        if (!response.ok && response.status !== 404) {
          throw new Error(await apiError(response));
        }
      }
    },

    async deleteFile() {
      const m = this.deleteFileModal;
      m.saving = true;
      m.error = '';
      try {
        let keys = [m.entry.key];
        if (m.isFolder) {
          keys = [];
          let after = '';
          for (;;) {
            const q = new URLSearchParams({ prefix: m.entry.prefix, limit: '1000' });
            if (after) q.set('after', after);
            const response = await request(`/api/files/list/${encodeURIComponent(this.bucket.name)}?${q}`, { headers: jsonHeaders() });
            if (!response.ok) throw new Error(await apiError(response));
            const data = await response.json();
            keys.push(...(data.objects || []).map(o => o.key));
            if (!data.is_truncated) break;
            after = data.next;
          }
        }
        await this.deleteKeys(keys);
      } catch (e) {
        m.saving = false;
        m.error = e.message;
        return;
      }
      m.saving = false;
      m.show = false;
      this.alert(m.isFolder ? `Folder ${m.entry.name} deleted` : `${m.entry.name} deleted`);
      await this.listFiles(false);
    },

    // ---------------------------------------------------------------
    // Uploads
    // ---------------------------------------------------------------

    chooseFiles() {
      this.$refs.fileInput.value = '';
      this.$refs.fileInput.click();
    },

    chooseFolder() {
      this.$refs.folderInput.value = '';
      this.$refs.folderInput.click();
    },

    filesPicked(event) {
      const files = Array.from(event.target.files || []).map(f => ({ file: f, path: f.webkitRelativePath || f.name }));
      this.upload(files);
    },

    async dropped(event) {
      this.dragOver = false;
      if (!this.canWrite || this.isEntryDrag(event)) return;
      const items = Array.from(event.dataTransfer.items || []);
      const collected = [];
      const entries = items.map(i => i.webkitGetAsEntry && i.webkitGetAsEntry()).filter(Boolean);
      if (entries.length) {
        for (const entry of entries) {
          await this.walkEntry(entry, '', collected);
        }
      } else {
        for (const f of Array.from(event.dataTransfer.files || [])) {
          collected.push({ file: f, path: f.name });
        }
      }
      this.upload(collected);
    },

    walkEntry(entry, base, out) {
      return new Promise((resolve) => {
        if (entry.isFile) {
          entry.file((f) => { out.push({ file: f, path: base + f.name }); resolve(); }, () => resolve());
          return;
        }
        if (!entry.isDirectory) { resolve(); return; }
        const reader = entry.createReader();
        const readBatch = () => {
          reader.readEntries(async (batch) => {
            if (!batch.length) { resolve(); return; }
            for (const child of batch) {
              await this.walkEntry(child, base + entry.name + '/', out);
            }
            readBatch();
          }, () => resolve());
        };
        readBatch();
      });
    },

    async upload(items) {
      if (!items.length) return;
      const queued = items.map(i => ({ id: Math.random().toString(36).slice(2), name: i.path, file: i.file, progress: 0, status: 'queued', error: '' }));
      this.uploads = queued.concat(this.uploads.filter(u => u.status === 'uploading' || u.status === 'queued'));
      this.say(`Uploading ${queued.length} ${queued.length === 1 ? 'file' : 'files'}`);

      let ok = 0;
      for (const u of queued) {
        const item = this.uploads.find(x => x.id === u.id);
        if (await this.uploadOne(item)) ok++;
      }
      const failed = queued.length - ok;
      this.alert(failed ? `${ok} uploaded, ${failed} failed` : `${ok} ${ok === 1 ? 'file' : 'files'} uploaded`, failed ? 'error' : 'success');
      await this.listFiles(false);
      setTimeout(() => { this.uploads = this.uploads.filter(u => u.status !== 'done'); }, 4000);
    },

    uploadOne(item) {
      return new Promise((resolve) => {
        const key = this.prefix + item.name;
        const xhr = new XMLHttpRequest();
        xhr.open('PUT', this.objectUrl(key));
        xhr.setRequestHeader('Content-Type', item.file.type || 'application/octet-stream');
        xhr.setRequestHeader('Accept', 'application/json');
        xhr.setRequestHeader('X-Knot-Mtime', String(item.file.lastModified / 1000));
        item.status = 'uploading';
        xhr.upload.onprogress = (e) => {
          if (e.lengthComputable) item.progress = Math.round(e.loaded * 100 / e.total);
        };
        xhr.onload = () => {
          if (xhr.status === 401) {
            window.location.href = '/logout';
            return;
          }
          if (xhr.status >= 200 && xhr.status < 300) {
            item.status = 'done';
            item.progress = 100;
            resolve(true);
            return;
          }
          let msg = `failed (${xhr.status})`;
          try { msg = JSON.parse(xhr.responseText).error || msg; } catch (e) { /* not JSON */ }
          item.status = 'error';
          item.error = msg;
          resolve(false);
        };
        xhr.onerror = () => {
          item.status = 'error';
          item.error = 'network error';
          resolve(false);
        };
        xhr.send(item.file);
      });
    },

    // ---------------------------------------------------------------
    // Editor
    // ---------------------------------------------------------------

    async openEditor(f) {
      this.editor = emptyEditor({ show: true, key: f.key, loading: true });
      const response = await request(this.downloadUrl(f));
      if (!response.ok) {
        this.editor.loading = false;
        this.editor.error = await apiError(response);
        return;
      }
      const text = await response.text();
      this.editor.loading = false;
      if (text.includes('\u0000')) {
        this.editor.error = 'This file is not text and cannot be edited here. Download it instead.';
        return;
      }
      this.editor.content = text;
      this.editor.original = text;
      this.editor.etag = response.headers.get('ETag') || '';
      this.editor.mode = editorModeFor(f.key);
      this.mountEditor();
    },

    // mountEditor shows the file in Ace, once its dialog is on screen.
    mountEditor() {
      this.$nextTick(() => {
        this.destroyEditor();
        const host = document.getElementById('editor-ace');
        if (!host) return;
        const editor = ace.edit(host);
        editor.setTheme(darkTheme() ? 'ace/theme/github_dark' : 'ace/theme/github');
        editor.session.setMode('ace/mode/' + this.editor.mode);
        editor.session.setValue(this.editor.content, -1);
        editor.session.on('change', () => { this.editor.content = editor.getValue(); });
        editor.setReadOnly(!this.canWrite);
        editor.setOptions({
          printMargin: false,
          newLineMode: 'unix',
          tabSize: 2,
          useSoftTabs: true,
          wrap: false,
          fontSize: 13,
          showFoldWidgets: true,
        });
        editor.commands.addCommand({
          name: 'saveFile',
          bindKey: { win: 'Ctrl-S', mac: 'Command-S' },
          exec: () => { if (this.canWrite) this.saveEditor(); },
        });
        editor.textInput.getElement().setAttribute('aria-label', 'Contents of ' + this.editor.key);
        this.aceEditor = editor;
        // The dialog may still be transitioning in, so measure again once it has.
        setTimeout(() => { editor.resize(); editor.focus(); }, 250);
      });
    },

    destroyEditor() {
      if (this.aceEditor) {
        this.aceEditor.destroy();
        this.aceEditor = null;
      }
    },

    setEditorMode() {
      if (this.aceEditor) this.aceEditor.session.setMode('ace/mode/' + this.editor.mode);
    },

    openNewFile() {
      this.newFileModal = { show: true, name: '', error: '' };
      this.focusSoon('new-file-name');
    },

    startNewFile() {
      const name = this.newFileModal.name.trim().replace(/^\/+/, '');
      if (!name || name.split('/').some(p => p === '' || p === '.' || p === '..')) {
        this.newFileModal.error = 'Enter a file name, optionally with folders, e.g. app/settings.toml.';
        return;
      }
      this.newFileModal.show = false;
      this.editor = emptyEditor({ show: true, key: this.prefix + name, isNew: true, mode: editorModeFor(name) });
      this.mountEditor();
    },

    get editorDirty() {
      return this.editor.content !== this.editor.original;
    },

    async closeEditor() {
      if (this.editorDirty && !this.editor.saving) {
        const ok = await window.knotConfirm({
          danger: true,
          icon: 'warning',
          title: 'Unsaved Changes',
          message: 'Discard your changes?',
          cancelLabel: 'Keep Editing',
          confirmLabel: 'Discard Changes',
        });
        if (!ok || !this.editor.show) return;
      }
      this.editor.show = false;
      this.destroyEditor();
    },

    async saveEditor() {
      const e = this.editor;
      e.saving = true;
      e.error = '';
      const headers = { 'Accept': 'application/json', 'Content-Type': 'text/plain; charset=utf-8', 'X-Knot-Mtime': String(Date.now() / 1000) };
      if (e.isNew) headers['If-None-Match'] = '*';
      else if (e.etag) headers['If-Match'] = e.etag;
      const response = await request(this.objectUrl(e.key), { method: 'PUT', headers, body: e.content });
      e.saving = false;
      if (response.status === 412) {
        e.error = e.isNew
          ? 'A file with this name already exists. Choose another name or edit the existing file.'
          : 'Someone else changed this file since you opened it. Copy your changes, reopen the file and apply them again.';
        return;
      }
      if (!response.ok) {
        e.error = await apiError(response);
        return;
      }
      const info = await response.json();
      e.etag = `"${info.etag}"`;
      e.original = e.content;
      e.isNew = false;
      e.show = false;
      this.destroyEditor();
      this.alert(`${e.key.slice(this.prefix.length) || e.key} saved`);
      await this.listFiles(false);
    },
  };
};
