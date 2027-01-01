import Alpine from "alpinejs";
import { popup } from "../popup.js";
import { validate, sanitize } from "../validators.js";
import { sortable } from "../components/sortable.js";
import { focus } from "../focus.js";

// Display order of space states when sorting by status: the ones needing
// attention first, then running, then stopped.
const STATUS_RANK = {
  offline: 0,
  unhealthy: 0,
  starting: 1,
  stopping: 2,
  deleting: 3,
  running: 4,
  stopped: 5,
};

// Milliseconds since the epoch for an API time, or 0 when unset (the zero
// time "0001-01-01T00:00:00Z" means the space has never started).
// Custom field state of the pool form: the template's field definitions
// and the pool's values keyed by field name.
function poolCustomFieldFormDefaults() {
  return {
    customFieldDefs: [],
    customFieldValues: {},
    customFieldsLoaded: false,
  };
}

function timeMs(value) {
  const ms = Date.parse(value || "");
  return Number.isFinite(ms) && ms > 0 ? ms : 0;
}

// The one state a space row shows. Text and icon go with it in the template,
// so the state never depends on colour alone.
function spaceStatusKey(s) {
  if (!s) return "stopped";
  if (s.is_deleting) return "deleting";
  if (s.node_offline && (s.is_pending || s.is_deployed)) return "offline";
  if (s.is_pending) return s.is_deployed ? "stopping" : "starting";
  if (s.is_deployed) return s.health_known && !s.healthy ? "unhealthy" : "running";
  return "stopped";
}

// Collect the ids passed in rapid calls, then call func once with all of them,
// wait ms after the first
function collectIds(func, wait) {
  const ids = new Set();
  return function collectId(id) {
    if (!ids.size) {
      setTimeout(() => {
        const collected = [...ids];
        ids.clear();
        func.call(this, collected);
      }, wait);
    }
    ids.add(id);
  };
}

window.spacesListComponent = function (
  userId,
  username,
  forUserId,
  canManageSpaces,
  wildcardDomain,
  userDomain,
  zone,
  canTransferSpaces,
  canShareSpaces,
  canUsePools,
  permissionManageStackDefinitions,
  permissionManageOwnStackDefinitions,
  permissionUseStackDefinitions,
  permissionEditSpaceJobs,
  isLeafNode,
) {
  return {
    ...sortable("spaces", {
      name: (s) => s.name,
      // By state, then the most recently started first within a state.
      status: (s) => (STATUS_RANK[spaceStatusKey(s)] ?? 9) * 1e13 + (1e13 - timeMs(s.started_at)),
      template: (s) => s.template_name,
    }, { key: "name", dir: "asc" }),
    loading: true,
    // Clock for the start-up elapsed timers, ticked every second while a
    // space is starting (and live updates aren't paused).
    now: Date.now(),
    // Recent start/stop/restart clicks by space id, so the change they cause
    // is not announced to screen readers a second time.
    userActions: {},
    spaces: [],
    pools: [],
    poolsLoading: true,
    poolBusy: {},
    scriptList: [],
    visibleSpaces: 0,
    refreshHandle: null,
    uptimeHandle: null,
    // Refresh the spaces changed by SSE events (collected for 500ms): one by
    // one for a handful, else the list
    queueGetSpace: collectIds(function (spaceIds) {
      if (spaceIds.length > 5) {
        this.getSpaces();
      } else {
        spaceIds.forEach((spaceId) => this.getSpaces(spaceId));
      }
    }, 500),
    chooseUser: {
      toUserId: "",
      toUserUsername: "",
      invalidUser: false,
      show: false,
      isShare: false,
      space: {
        space_id: "",
        name: "",
      },
    },
    spaceDesc: {
      show: false,
      space: {
        name: "",
        description: "",
        note: "",
      },
    },
    spaceRestrictions: {
      show: false,
      loading: false,
      clearing: false,
      isOwner: false, // only the owner may lift restrictions
      spaceId: "",
      spaceName: "",
      data: null,
    },
    spaceUsageModal: {
      show: false,
      spaceId: "",
      spaceName: "",
    },
    jobsModal: {
      show: false,
      spaceId: "",
      spaceName: "",
      jobs: [],          // live status from the agent (empty when not running)
      definitions: [],   // persisted definitions from the space record
      enabled: true,     // persisted runner state
      // Add/edit job form, stacked over the list like the port editor.
      showJobForm: false,
      jobFormIsEdit: false,
      editingJobName: "",
      jobForm: { name: "", command: "", schedule: "", enabled: true },
      jobFormTouched: {},
      savingJob: false,
      togglingJob: "",   // name of the job being toggled in the list
      togglingRunner: false,
      loading: false,
      error: "",
      liveUnavailable: false,
      runningJob: "",
    },

    showingSpecificUser: userId !== forUserId,
    // Persisted filter state is keyed by the logged-in account: fast user
    // switching reuses the tab's sessionStorage, and a shared key would
    // load one account's filters (and user scope) into another's session.
    forUserId:
      userId === forUserId && canManageSpaces
        ? Alpine.$persist(forUserId).as(`forUserId:${userId}`).using(sessionStorage)
        : forUserId,
    forUsername: "",
    canManageSpaces,
    canTransferSpaces,
    canShareSpaces,
    canUsePools,
    permissionManageStackDefinitions: permissionManageStackDefinitions || false,
    permissionManageOwnStackDefinitions: permissionManageOwnStackDefinitions || false,
    permissionUseStackDefinitions: permissionUseStackDefinitions || false,
    permissionEditSpaceJobs: permissionEditSpaceJobs || false,
    users: [],
    forUsersList: [],
    shareUsers: [],
    searchTerm: Alpine.$persist("")
      .as(`spaces-search-term:${userId}`)
      .using(sessionStorage),
    quotaComputeLimit: {
      show: false,
      isShared: false,
    },
    quotaStorageLimit: {
      show: false,
      isShared: false,
    },
    badScheduleShow: false,
    showRunningOnly: Alpine.$persist(false)
      .as(`spaceFilterRunningOnly:${userId}`)
      .using(sessionStorage),
    showLocalOnly: Alpine.$persist(true)
      .as(`spaceFilterLocalOnly:${userId}`)
      .using(sessionStorage),
    showSharedOnly: Alpine.$persist(false)
      .as(`spaceFilterSharedOnly:${userId}`)
      .using(sessionStorage),
    showSharedWithMeOnly: Alpine.$persist(false)
      .as(`spaceFilterSharedWithMeOnly:${userId}`)
      .using(sessionStorage),
    action: "stop", // 'stop' or 'restart'
    collapsedStacks: {}, // tracks which stacks are collapsed
    collapsedPools: {}, // tracks which pools are collapsed (default: collapsed)
    stackBusy: {}, // tracks which stacks have an in-progress action
    leaseBusy: {}, // tracks pool members with an in-progress lease release
    poolFormModal: {
      show: false,
      isEdit: false,
      poolId: "",
      name: "",
      templateId: "",
      startupScriptId: "",
      desiredCount: 1,
      active: true,
      leaseEnabled: false,
      leaseMaxTimeValue: 30,
      leaseMaxTimeUnit: "minute",
      leaseNoLimit: false,
      leaseMaxExtensions: 0,
      leaseExtensionsUnlimited: false,
      ...poolCustomFieldFormDefaults(),
      error: "",
      submitting: false,
    },
    poolNameValid: true,
    templateSelector: {
      show: false,
      templates: [],
      groups: [],
      searchTerm: "",
      intent: "space", // "space" or "pool"
    },
    // Quota of the user the new space will belong to (self, or the user an
    // admin is creating for). Drives the template picker's tinting and the
    // out-of-quota fallback; leaf nodes never check quotas.
    quota: null,
    quotaLimitShow: false,
    stackDefSelector: {
      show: false,
      definitions: [],
      searchTerm: "",
      loading: false,
    },
    createStackModal: {
      show: false,
      def: null,
      prefix: "",
      name: "",
      error: "",
      creating: false,
    },
    spaceFormModal: {
      show: false,
      isEdit: false,
      spaceId: "",
      templateId: "",
      forUserId: "",
      forUserUsername: "",
    },
    shareUserIds(space) {
      if (!Array.isArray(space?.shares)) {
        return [];
      }

      return space.shares.filter(
        (shareUserId) => typeof shareUserId === "string" && shareUserId.length,
      );
    },
    firstShareUserId(space) {
      return this.shareUserIds(space)[0] || "";
    },
    isSharedWithViewer(space) {
      return this.shareUserIds(space).includes(this.forUserId);
    },
    isSharedWithCurrentUser(space) {
      return this.shareUserIds(space).includes(userId);
    },
    hasShare(space) {
      return this.shareUserIds(space).length > 0;
    },
    hasSpaceAccessForCurrentUser(space) {
      return space.user_id === userId || this.isSharedWithCurrentUser(space);
    },
    usernameForUserId(id) {
      const user = (this.users || []).find((u) => u.user_id === id);
      return user ? user.username : "";
    },
    shareUsernames(space) {
      return this.shareUserIds(space)
        .map((id) => this.usernameForUserId(id))
        .filter(Boolean);
    },
    shareBadgeText(space) {
      const shareCount = this.shareUserIds(space).length;
      if (!shareCount) {
        return "";
      }
      if (this.isSharedWithCurrentUser(space)) {
        return `Shared By: ${space.username}`;
      }
      // Mirror the recipient's "Shared By: <owner>": name who the space is
      // shared with. The users list is only loaded for viewers with
      // manage/transfer/share permission; without it fall back to the
      // count-only badge rather than showing bare ids.
      const names = this.shareUsernames(space);
      if (names.length) {
        return shareCount === 1
          ? `Shared With: ${names[0]}`
          : `Shared With: ${names[0]} +${shareCount - 1}`;
      }
      if (shareCount === 1) {
        return "Shared";
      }
      return `Shared (${shareCount})`;
    },
    shareBadgeTitle(space) {
      const names = this.shareUsernames(space);
      return names.length > 1 ? names.join(", ") : "";
    },

    async init() {
      if (
        this.canManageSpaces ||
        this.canTransferSpaces ||
        this.canShareSpaces
      ) {
        this.forUsersList = [
          { user_id: "", username: "[All Users]" },
          { user_id: userId, username: "[My Spaces]", email: "" },
        ];

        let usersResponse = await fetch("/api/users?state=active", {
          headers: {
            "Content-Type": "application/json",
          },
        });
        if (usersResponse.status === 401) {
          window.location.href = "/logout";
          return;
        }
        if (usersResponse.ok) {
          const usersList = await usersResponse.json();
          this.users = usersList.users || [];
          this.forUsersList = [...this.forUsersList, ...this.users];
        }

        setTimeout(async () => {
          usersResponse = await fetch("/api/users?state=active&local=true", {
            headers: {
              "Content-Type": "application/json",
            },
          });
          if (usersResponse.status === 401) {
            window.location.href = "/logout";
            return;
          }
          if (usersResponse.ok) {
            const usersList = await usersResponse.json();
            this.shareUsers = usersList.users || [];
          }

          this.$dispatch("refresh-user-autocompleter");
        }, 0);

        this.$dispatch("refresh-user-autocompleter");
      }

      this.getSpaces();
      this.getPools();

      // Listen for space-created event
      window.addEventListener("space-created", (e) => {
        this.getSpaces(e.detail.space_id);
      });

      // Subscribe to SSE for real-time updates
      if (window.sseClient) {
        window.sseClient.subscribe("space:changed", (payload) => {
          const sharedWithUserIds = payload?.shared_with_user_ids || [];
          const previousUserIds = payload?.previous_user_ids || [];
          const removedFromCurrentView =
            this.forUserId !== "" &&
            previousUserIds.includes(this.forUserId) &&
            !sharedWithUserIds.includes(this.forUserId) &&
            payload?.user_id !== this.forUserId;

          // Check if space was unshared or transferred away from the user we're viewing
          if (removedFromCurrentView) {
            // Remove the space from the list
            this.spaces = this.spaces.filter((s) => s.space_id !== payload?.id);
            this.searchChanged();
            return;
          }
          // Check if we should fetch/update the space
          if (
            this.forUserId === "" ||
            this.forUserId === payload?.user_id ||
            payload?.user_id === userId ||
            sharedWithUserIds.includes(this.forUserId) ||
            previousUserIds.includes(this.forUserId)
          ) {
            this.queueGetSpace(payload?.id);
          }
        });

        window.sseClient.subscribe("space:deleted", (payload) => {
          if (
            this.forUserId === "" ||
            this.forUserId === payload?.user_id ||
            payload?.user_id === userId
          ) {
            this.spaces = this.spaces.filter((s) => s.space_id !== payload?.id);
            this.searchChanged();
          }
        });

        window.sseClient.subscribe("templates:changed", () => {
          this.getSpaces();
          this.getPools();
        });

        window.sseClient.subscribe("pool:changed", () => {
          this.getPools();
        });

        window.sseClient.subscribe("pool:deleted", () => {
          this.getPools();
        });

        window.sseClient.subscribe("reconnected", () => {
          this.getSpaces();
        });
      }

      // Timers skip their tick while live updates are paused from the
      // header; SSE events are held centrally and replayed on resume.
      this.refreshHandle = setInterval(() => {
        if (window.knotLive?.paused) return;
        this.getSpaces();
        this.getPools();
      }, 10000);

      // Elapsed start-up timers every second, uptime every 5s.
      let ticks = 0;
      this.uptimeHandle = setInterval(() => {
        if (window.knotLive?.paused) return;
        ticks++;
        if (this.spaces.some((s) => spaceStatusKey(s) === "starting")) {
          this.now = Date.now();
        }
        if (ticks % 5 === 0) {
          this.spaces.forEach((space) => {
            space.uptime = this.formatTimeDiff(space.started_at);
          });
        }
      }, 1000);

      if (window.knotLive?.onResume) {
        this.offResume = window.knotLive.onResume(() => {
          this.now = Date.now();
          this.getSpaces();
          this.getPools();
        });
      }
    },
    destroy() {
      if (this.refreshHandle) {
        clearInterval(this.refreshHandle);
        this.refreshHandle = null;
      }

      if (this.uptimeHandle) {
        clearInterval(this.uptimeHandle);
        this.uptimeHandle = null;
      }

      if (this.offResume) {
        this.offResume();
        this.offResume = null;
      }
    },
    userSearchReset() {
      this.forUserId = userId;
      this.forUsername = "[My Spaces]";
      this.$dispatch("refresh-user-autocompleter");
      this.userChanged();
    },
    userChanged() {
      this.loading = true;

      if (this.forUserId.length === 0) {
        this.forUsername = "";
      } else {
        const user = this.users.find((u) => u.user_id === this.forUserId);
        this.forUsername = user.username;
      }

      this.spaces = [];
      this.getSpaces();
    },
    async getSpaces(spaceId) {
      const url = spaceId
        ? `/api/spaces/${spaceId}`
        : `/api/spaces?user_id=${this.forUserId}${this.showLocalOnly ? "" : "&all_zones=true"}`;
      await fetch(url, {
        headers: {
          "Content-Type": "application/json",
        },
      })
        .then((response) => {
          if (response.status === 404 && spaceId) {
            // Space not found (deleted), remove from list
            this.spaces = this.spaces.filter((s) => s.space_id !== spaceId);
            this.searchChanged();
          } else if (response.status === 503 && spaceId) {
            // Space temporarily unavailable, ignore (will be updated via SSE)
          } else if (response.status === 200) {
            let spacesAdded = false;

            response.json().then((data) => {
              const spacesList = spaceId ? [data] : data.spaces;
              spacesList.forEach((space) => {
                // Skip spaces that are deleting and have id = name (already deleted)
                if (space.is_deleting && space.space_id === space.name) {
                  return;
                }

                // If this space isn't in this.spaces then add it
                const existing = this.spaces.find(
                  (s) => s.space_id === space.space_id,
                );
                if (!existing) {
                  this.applySpaceState(space);

                  this.spaces.push(space);
                  spacesAdded = true;
                }
                // Else update the sharing information
                else {
                  // If space is now deleted (is_deleting && id === name), remove it
                  if (space.is_deleting && space.space_id === space.name) {
                    this.spaces = this.spaces.filter(
                      (s) => s.space_id !== space.space_id,
                    );
                    this.searchChanged();
                    return;
                  }

                  this.applySpaceState(existing, space);
                }
              });

              // If spaces added then sort them by name
              if (spacesAdded) {
                this.spaces.sort((a, b) => a.name.localeCompare(b.name));
              }

              // Only remove spaces when fetching all (not single space)
              if (!spaceId) {
                this.spaces.forEach((space, index) => {
                  if (!spacesList.find((s) => s.space_id === space.space_id)) {
                    this.spaces.splice(index, 1);
                  }
                });
              }

              // Apply search filter
              this.searchChanged();

              this.loading = false;
            });
          } else if (response.status === 401) {
            window.location.href = "/logout";
          }
        })
        .catch(() => {
          // Don't logout on network errors - Safari closes connections aggressively
        });
    },
    async loadScriptList() {
      try {
        const response = await fetch("/api/scripts", {
          headers: { "Content-Type": "application/json" },
        });
        if (response.status === 200) {
          const data = await response.json();
          this.scriptList = (data.scripts || []).filter(
            (s) => s.script_type === "script" && s.active,
          );
        }
      } catch (e) {
        // Non-fatal — autocompleter just won't show suggestions
      }
    },
    async getPools() {
      await fetch("/api/pools", {
        headers: {
          "Content-Type": "application/json",
        },
      })
        .then((response) => {
          if (response.status === 200) {
            response.json().then((data) => {
              const pools = data.pools || [];
              pools.forEach((pool) => {
                pool.searchHide = this.poolHiddenBySearch(pool);
              });
              this.pools = pools.sort((a, b) => a.name.localeCompare(b.name));
              this.poolsLoading = false;
            });
          } else if (response.status === 401) {
            window.location.href = "/logout";
          } else {
            this.poolsLoading = false;
          }
        })
        .catch(() => {
          this.poolsLoading = false;
        });
    },
    poolHiddenBySearch(pool) {
      const term = this.searchTerm.toLowerCase();
      if (!term.length) {
        return false;
      }
      return !(
        (pool.name || "").toLowerCase().includes(term) ||
        (pool.template_id || "").toLowerCase().includes(term)
      );
    },
    visiblePools() {
      return this.pools.filter((pool) => !pool.searchHide);
    },
    // Count of a pool group's spaces currently held by an active lease.
    leasedCount(spaces) {
      if (!Array.isArray(spaces)) {
        return 0;
      }
      const now = new Date();
      return spaces.filter(
        (s) =>
          s.lease_id && (!s.lease_expires_at || new Date(s.lease_expires_at) > now),
      ).length;
    },
    // Count of a pool group's spaces whose lease ended but is still draining.
    drainingCount(spaces) {
      if (!Array.isArray(spaces)) {
        return 0;
      }
      const now = new Date();
      return spaces.filter(
        (s) => s.lease_id && s.lease_expires_at && new Date(s.lease_expires_at) <= now,
      ).length;
    },
    // Release the exclusive lease held on a pool member space.
    async releaseLease(space) {
      if (!space?.lease_id || !space.pool_id || !this.canUsePools) {
        return;
      }
      this.leaseBusy[space.space_id] = true;
      try {
        const response = await fetch(
          `/api/pools/${space.pool_id}/leases/${space.lease_id}`,
          {
            method: "DELETE",
            headers: {
              "Content-Type": "application/json",
            },
          },
        );
        if (response.status === 200) {
          this.$dispatch("show-alert", {
            msg: `Lease on ${space.name} released; the member returns to the pool once in-flight work drains`,
            type: "success",
          });
          space.lease_id = "";
          space.lease_expires_at = null;
        } else if (response.status === 401) {
          window.location.href = "/logout";
        } else {
          const data = await response.json().catch(() => ({}));
          window.knotError(`release the lease on ${space.name}`, {status: response.status, error: data.error});
        }
      } finally {
        this.leaseBusy[space.space_id] = false;
      }
    },
    async poolAction(pool, action) {      if (!pool?.pool_id || !this.canUsePools) {
        return;
      }
      this.poolBusy[pool.pool_id] = true;
      try {
        const response = await fetch(`/api/pools/${pool.pool_id}/${action}`, {
          method: "POST",
          headers: {
            "Content-Type": "application/json",
          },
        });
        if (response.status === 200) {
          const labels = { start: "starting", stop: "stopping" };
          window.knotAnnounce?.(`Pool ${pool.name} ${labels[action] || action}`);
          const data = await response.json().catch(() => ({}));
          if (data.message) {
            this.$dispatch("show-alert", { msg: data.message, type: "warning" });
          }
          await this.getPools();
        } else {
          const data = await response.json().catch(() => ({}));
          window.knotError(`${action} the pool ${pool.name}`, {status: response.status, error: data.error});
        }
      } finally {
        this.poolBusy[pool.pool_id] = false;
      }
    },
    async setPoolSize(pool, value) {
      if (!pool?.pool_id || !this.canUsePools) {
        return;
      }
      const desired = Number.parseInt(value, 10);
      if (!Number.isFinite(desired)) {
        return;
      }
      this.poolBusy[pool.pool_id] = true;
      try {
        const response = await fetch(`/api/pools/${pool.pool_id}/size`, {
          method: "POST",
          headers: {
            "Content-Type": "application/json",
          },
          body: JSON.stringify({ desired_count: desired }),
        });
        if (response.status === 200) {
          const data = await response.json().catch(() => ({}));
          this.$dispatch("show-alert", {
            msg: data.message || "Pool size target updated",
            type: data.message ? "warning" : "success",
          });
          await this.getPools();
        } else {
          const data = await response.json().catch(() => ({}));
          window.knotError("update the pool size", {status: response.status, error: data.error});
        }
      } finally {
        this.poolBusy[pool.pool_id] = false;
      }
    },
    async deletePool(pool) {
      if (!pool?.pool_id || !this.canUsePools) {
        return;
      }
      this.poolBusy[pool.pool_id] = true;
      try {
        const response = await fetch(`/api/pools/${pool.pool_id}`, {
          method: "DELETE",
          headers: {
            "Content-Type": "application/json",
          },
        });
        if (response.status === 200) {
          window.knotAnnounce?.(`Deleting pool ${pool.name}`);
          await this.getPools();
        } else {
          const data = await response.json().catch(() => ({}));
          window.knotError(`delete the pool ${pool.name}`, {status: response.status, error: data.error});
        }
      } finally {
        this.poolBusy[pool.pool_id] = false;
      }
    },
    checkPoolName() {
      const name = (this.poolFormModal.name || "").trim();
      this.poolNameValid = validate.name(name);
      return this.poolNameValid;
    },
    sanitizeName(value) {
      return sanitize.name(value);
    },
    resetPoolForm() {
      this.poolFormModal = {
        show: true,
        isEdit: false,
        poolId: "",
        name: "",
        templateId: "",
        startupScriptId: "",
        desiredCount: 1,
        active: true,
        ...this.poolLeaseFormDefaults(),
        ...poolCustomFieldFormDefaults(),
        error: "",
        submitting: false,
      };
      this.poolNameValid = true;
    },
    // Default lease form fields: disabled, and when enabled the simple
    // allocate → use → release model — no timeout, no extension cap. The
    // time-boxed options are opt-in for shared pools and CI.
    poolLeaseFormDefaults() {
      return {
        leaseEnabled: false,
        leaseMaxTimeValue: 30,
        leaseMaxTimeUnit: "minute",
        leaseNoLimit: true,
        leaseMaxExtensions: 0,
        leaseExtensionsUnlimited: true,
      };
    },
    // Convert the API's lease_max_time (seconds; 0 off, -1 no limit) into
    // the form's value/unit/no-limit representation.
    poolLeaseFormFromSeconds(seconds) {
      const form = this.poolLeaseFormDefaults();
      if (!seconds) {
        return form;
      }
      form.leaseEnabled = true;
      if (seconds < 0) {
        form.leaseNoLimit = true;
        return form;
      }
      if (seconds >= 3600 && seconds % 3600 === 0) {
        form.leaseMaxTimeValue = seconds / 3600;
        form.leaseMaxTimeUnit = "hour";
      } else {
        form.leaseMaxTimeValue = Math.max(1, Math.round(seconds / 60));
        form.leaseMaxTimeUnit = "minute";
      }
      return form;
    },
    // Convert the form's lease fields back to the API representation:
    // lease_max_time seconds (0 off, -1 no limit) and lease_max_extensions
    // (0 forbidden, -1 unlimited).
    poolLeaseFormToSeconds() {
      const modal = this.poolFormModal;
      if (!modal.leaseEnabled) {
        return { lease_max_time: 0, lease_max_extensions: 0 };
      }
      const seconds = modal.leaseNoLimit
        ? -1
        : modal.leaseMaxTimeValue *
          (modal.leaseMaxTimeUnit === "hour" ? 3600 : 60);
      const extensions = modal.leaseExtensionsUnlimited
        ? -1
        : Number.parseInt(modal.leaseMaxExtensions, 10) || 0;
      return { lease_max_time: seconds, lease_max_extensions: extensions };
    },
    async openCreatePool() {
      this.templateSelector.intent = "pool";
      this.resetPoolForm();
      await this.getTemplatesForSelector();
      this.poolFormModal.templateId =
        this.templateSelector.templates.find(
          (template) =>
            template.active &&
            !template.searchHide &&
            !this.templateBlocked(template),
        )?.template_id || "";
      this.loadPoolCustomFields(this.poolFormModal.templateId, []);
      this.$nextTick(() => {
        this.$refs.poolNameInput?.focus();
      });
    },
    async openEditPool(pool) {
      this.templateSelector.intent = "pool";
      await this.getTemplatesForSelector();
      await this.loadScriptList();

      // Always fetch the latest definition from the server so the form reflects
      // changes made elsewhere (e.g. on another server) instead of the possibly
      // stale cached entry from the pool list.
      let current = pool;
      try {
        const response = await fetch(`/api/pools/${pool.pool_id}`, {
          headers: { "Content-Type": "application/json" },
        });
        if (response.status === 200) {
          current = await response.json();
        } else if (response.status === 401) {
          window.location.href = "/logout";
          return;
        }
      } catch (e) {
        // Fall back to the cached entry if the single-pool fetch fails.
      }

      this.poolFormModal = {
        show: true,
        isEdit: true,
        poolId: current.pool_id,
        name: current.name || "",
        templateId: current.template_id || "",
        startupScriptId: current.startup_script_id || "",
        desiredCount: current.desired_count || 1,
        active: current.active === true,
        ...this.poolLeaseFormFromSeconds(current.lease_max_time || 0),
        leaseMaxExtensions:
          current.lease_max_extensions > 0
            ? current.lease_max_extensions
            : 0,
        leaseExtensionsUnlimited: current.lease_max_extensions < 0,
        ...poolCustomFieldFormDefaults(),
        error: "",
        submitting: false,
      };
      this.poolNameValid = true;
      this.loadPoolCustomFields(current.template_id, current.custom_fields);
      this.$nextTick(() => {
        this.$refs.poolNameInput?.focus();
      });
    },
    // Load the template's custom field definitions into the pool form. The
    // form holds the pool's own values only; a field left blank (or a bool
    // left at its default) is not stored, so members get the template
    // default, including a later change to it.
    async loadPoolCustomFields(templateId, stored) {
      const modal = this.poolFormModal;
      if (!templateId) {
        return;
      }
      try {
        const response = await fetch(
          `/api/templates/${encodeURIComponent(templateId)}`,
        );
        if (!response.ok || this.poolFormModal !== modal) {
          return;
        }
        const template = await response.json();
        const values = {};
        for (const field of stored || []) {
          values[field.name] = field.value;
        }
        const defs = template.custom_fields || [];
        modal.customFieldValues = Object.fromEntries(
          defs.map((field) => [
            field.name,
            field.name in values
              ? values[field.name]
              : field.type === "bool"
                ? field.default || "false"
                : "",
          ]),
        );
        modal.customFieldDefs = defs;
        modal.customFieldsLoaded = true;
      } catch (e) {
        // Leave the fields unloaded; the pool's values are kept on save.
      }
    },
    // The pool's custom field values as sent to the API, or undefined when
    // the definitions did not load (an edit then leaves them unchanged).
    poolCustomFieldsPayload() {
      const modal = this.poolFormModal;
      if (!modal.customFieldsLoaded) {
        return undefined;
      }
      const fields = [];
      for (const field of modal.customFieldDefs) {
        const value = String(modal.customFieldValues[field.name] ?? "");
        const keep =
          field.type === "bool"
            ? value !== (field.default || "false")
            : value.trim() !== "";
        if (keep) {
          fields.push({ name: field.name, value });
        }
      }
      return fields;
    },
    // Required fields the form leaves blank with no template default.
    poolMissingCustomFields() {
      const modal = this.poolFormModal;
      return modal.customFieldDefs
        .filter(
          (field) =>
            field.required &&
            field.type !== "bool" &&
            !field.default &&
            !String(modal.customFieldValues[field.name] ?? "").trim(),
        )
        .map((field) => field.description || field.name);
    },
    async submitPoolForm() {
      const modal = this.poolFormModal;
      modal.error = "";
      if (!modal.isEdit && !this.checkPoolName()) {
        window.knotToast?.("Some fields need attention.", "error");
        focus.firstInvalid(this.$root);
        return;
      }
      if (!modal.templateId) {
        modal.error = "Template is required";
        return;
      }
      if (
        modal.leaseEnabled &&
        !modal.leaseNoLimit &&
        !(Number.parseInt(modal.leaseMaxTimeValue, 10) >= 1)
      ) {
        modal.error = "Max lease time must be at least 1 minute";
        return;
      }
      const missingFields = this.poolMissingCustomFields();
      if (missingFields.length) {
        modal.error = `Required: ${missingFields.join(", ")}`;
        return;
      }
      modal.submitting = true;
      try {
        const body = {
          name: modal.name.trim(),
          template_id: modal.templateId,
          startup_script_id: modal.startupScriptId.trim(),
          desired_count: Number.parseInt(modal.desiredCount, 10),
          active: modal.active === true,
          ...this.poolLeaseFormToSeconds(),
          custom_fields: this.poolCustomFieldsPayload(),
        };
        const response = await fetch(
          modal.isEdit ? `/api/pools/${modal.poolId}` : "/api/pools",
          {
            method: modal.isEdit ? "PUT" : "POST",
            headers: {
              "Content-Type": "application/json",
            },
            body: JSON.stringify(body),
          },
        );
        if (response.status === 200 || response.status === 201) {
          const data = await response.json().catch(() => ({}));
          modal.show = false;
          if (data.message) {
            this.$dispatch("show-alert", { msg: data.message, type: "warning" });
          } else {
            this.$dispatch("show-alert", {
              msg: modal.isEdit ? "Pool updated" : "Pool created",
              type: "success",
            });
          }
          await this.getPools();
        } else {
          const data = await response.json().catch(() => ({}));
          modal.error = data.error || "Pool could not be saved";
        }
      } finally {
        modal.submitting = false;
      }
    },
    async imageExists(url) {
      if (!url.length) {
        return false;
      }

      try {
        const response = await fetch(url, { method: "HEAD" });
        return response.ok;
      } catch {
        return false;
      }
    },
    applySpaceState(target, source = null) {
      const space = source || target;
      const previousStatus = source ? spaceStatusKey(target) : null;
      const previousStartedAt = target.started_at;
      const previousStartFailed = target.start_failed;

      target.shares = space.shares || [];
      if (!space.is_deleting) {
        target.name = space.name;
      }
      target.description = space.description;
      target.platform = space.platform;
      target.note = space.note;
      target.zone = space.zone;
      target.node_hostname = space.node_hostname;
      target.node_offline = space.node_offline === true;
      target.has_code_server = space.has_code_server;
      target.has_ssh = space.has_ssh;
      target.has_terminal = space.has_terminal;
      target.has_jobs = space.has_jobs === true;
      target.jobs_enabled = space.jobs_enabled === true;
      target.restricted = space.restricted === true;
      target.network_restricted = space.network_restricted === true;
      target.is_deployed = space.is_deployed;
      target.is_pending = space.is_pending;
      target.is_deleting = space.is_deleting;
      target.lease_id = space.lease_id || "";
      target.lease_expires_at = space.lease_expires_at || null;
      target.update_available = space.update_available;
      target.healthy = space.healthy;
      target.health_known = space.health_known === true;
      target.tcp_ports = space.tcp_ports;
      target.http_ports = space.http_ports;
      target.default_http_port = space.default_http_port || "";
      target.user_subdomains = space.user_subdomains === true;
      target.alt_names = space.alt_names || [];
      target.has_http_vnc = space.has_http_vnc;
      target.has_vscode_tunnel = space.has_vscode_tunnel;
      target.vscode_tunnel_name = space.vscode_tunnel_name;
      target.sshCmd = `ssh -o ProxyCommand='knot forward ssh ${space.name}' -o StrictHostKeyChecking=no ${username}@knot.${space.name}`;
      target.is_local = space.zone === "" || zone === space.zone;
      target.has_state = space.has_state;
      target.started_at = space.started_at;
      target.has_ever_started = space.has_ever_started === true;
      target.template_name = space.template_name;
      target.stack = space.stack || "";
      target.uptime = this.formatTimeDiff(space.started_at);
      target.resource_usage = space.is_deployed ? space.resource_usage || null : null;

      // When the current start began, for the elapsed timer. The drivers
      // stamp started_at as the deploy begins; until that arrives (or for a
      // space already starting when the page loaded) fall back sensibly.
      const status = spaceStatusKey(target);
      if (status === "starting") {
        const startedMs = timeMs(space.started_at);
        if (!target.pending_since) {
          target.pending_since =
            !source && startedMs && startedMs <= Date.now() ? startedMs : Date.now();
        } else if (source && space.started_at !== previousStartedAt && startedMs && startedMs <= Date.now()) {
          target.pending_since = startedMs;
        }
      } else {
        target.pending_since = null;
      }

      target.start_failed = status === "stopped" && space.start_failed === true;
      // A start can fail too fast for the row to have shown it starting.
      if (
        previousStatus &&
        previousStatus !== "deleting" &&
        target.start_failed &&
        (previousStatus !== "stopped" || !previousStartFailed || space.started_at !== previousStartedAt)
      ) {
        window.knotAnnounce?.(`${target.name} failed to start`, { assertive: true });
      } else if (previousStatus && previousStatus !== status) {
        this.announceStatusChange(target, previousStatus, status);
      }

      if (!source || target.icon_url !== space.icon_url) {
        target.icon_url = space.icon_url;
        target.icon_url_exists = this.imageExists(space.icon_url);
      }
    },
    spaceStatus(s) {
      return spaceStatusKey(s);
    },
    statusClass(s) {
      switch (spaceStatusKey(s)) {
        case "running": return "text-green-700 dark:text-green-400";
        case "offline":
        case "unhealthy":
        case "deleting": return "text-red-700 dark:text-red-300";
        case "starting":
        case "stopping": return "text-amber-700 dark:text-amber-300";
        default: return "text-gray-600 dark:text-gray-300";
      }
    },
    platformBadge(s) {
      if (!s.is_local) return { label: `Remote: ${s.zone}`, cls: "app-badge-warning" };
      const labels = { manual: "Manual", docker: "Docker", podman: "Podman", apple: "Apple", container: "Container", kvm: "KVM", nomad: "Nomad" };
      const label = labels[s.platform] || s.platform || "";
      const cls = s.platform === "manual" ? "app-badge-warning" : s.platform === "nomad" ? "app-badge-success" : "app-badge-info";
      return { label, cls: label ? cls : "hidden" };
    },
    spaceDescText(s) {
      const description = (s.description || "").trim();
      const note = (s.note || "").trim();
      return description + (description && note ? "\n" : "") + note;
    },
    // What the Connect column says when there is nothing to connect to.
    connectHint(s) {
      if (!this.hasSpaceAccessForCurrentUser(s)) return "—";
      if (!s.is_local) return `Runs in zone ${s.zone}`;
      switch (spaceStatusKey(s)) {
        case "stopping": return "Stopping…";
        case "deleting": return "Being deleted";
        case "stopped":
          if (s.platform === "manual") return "Run its agent to connect";
          if (s.pool_id) return "Started by its pool";
          return "Start to connect";
        default: return "—";
      }
    },
    // Row tooltips: open on hover and focus, stay open while the pointer is
    // over the tooltip itself (it is inside the wrapper), close on leave,
    // blur and Escape (Escape is handled for every floating panel by
    // disclosure.js). A tooltip is not a disclosure, so the aria-expanded the
    // floating-ui plugin puts on its trigger is removed again — except on a
    // button that also opens a menu (data-disclosure), which keeps its own.
    tipParts(wrapper) {
      const tip = wrapper && wrapper.querySelector(':scope > [role="tooltip"]');
      const btn = wrapper && wrapper.querySelector(":scope > button");
      return tip && btn && typeof tip.open === "function" ? { tip, btn } : null;
    },
    tipTidy(btn, expanded) {
      if (btn.hasAttribute("data-disclosure")) {
        btn.setAttribute("aria-expanded", expanded === "true" ? "true" : "false");
      } else {
        btn.removeAttribute("aria-expanded");
      }
    },
    tipShow(wrapper) {
      const parts = this.tipParts(wrapper);
      if (!parts) return;
      clearTimeout(wrapper._tipTimer);
      if (parts.tip._x_isShown) return;
      const expanded = parts.btn.getAttribute("aria-expanded");
      parts.tip.open(parts.btn);
      this.tipTidy(parts.btn, expanded);
    },
    tipHide(wrapper, delay = 0) {
      const parts = this.tipParts(wrapper);
      if (!parts) return;
      clearTimeout(wrapper._tipTimer);
      const close = () => {
        const expanded = parts.btn.getAttribute("aria-expanded");
        if (parts.tip._x_isShown) parts.tip.close();
        this.tipTidy(parts.btn, expanded);
      };
      if (delay) wrapper._tipTimer = setTimeout(close, delay);
      else close();
    },
    statusLabel(s) {
      switch (spaceStatusKey(s)) {
        case "deleting": return "Deleting";
        case "stopping": return "Stopping";
        case "starting": return "Starting";
        case "unhealthy": return "Unhealthy";
        case "offline": return "Host offline";
        case "running": return "Running";
        default: return s && s.platform === "manual" ? "Not connected" : "Stopped";
      }
    },
    // One line of details under a space's name, holding what the columns
    // hidden at its width would show: "Running, up 2h 14m · Docker ·
    // node-dev · node-1". The host is always included.
    spaceMeta(s, { status = false, platform = false, template = false } = {}) {
      const parts = [];
      if (status) {
        const key = spaceStatusKey(s);
        let text = this.statusLabel(s);
        if (key === "starting" && s.pending_since) text += ` ${this.startingElapsed(s)}`;
        else if ((key === "running" || key === "unhealthy") && s.uptime) text += `, up ${s.uptime}`;
        else if (key === "stopped" && this.lastStartedText(s)) text += `, started ${this.lastStartedText(s)}`;
        parts.push(text);
      }
      if (platform && this.platformBadge(s).label) parts.push(this.platformBadge(s).label);
      if (template && s.template_name) parts.push(s.template_name);
      if (s.node_hostname) parts.push(this.hostText(s));
      return parts.join(" · ");
    },
    hostText(s) {
      // A node that has left the cluster is named "Offline Remote Node".
      const known = s.node_hostname !== "Offline Remote Node";
      return s.node_hostname + (s.node_offline && known ? " (offline)" : "");
    },
    // "1m 05s" since the current start began.
    startingElapsed(s) {
      if (!s || !s.pending_since) return "";
      const secs = Math.max(0, Math.floor((this.now - s.pending_since) / 1000));
      if (secs < 60) return `${secs}s`;
      const m = Math.floor(secs / 60);
      if (m < 60) return `${m}m ${String(secs % 60).padStart(2, "0")}s`;
      return `${Math.floor(m / 60)}h ${String(m % 60).padStart(2, "0")}m`;
    },
    // "3d ago" for a stopped space that has run before, else "": started_at is
    // then the time it was created.
    lastStartedText(s) {
      return s && s.has_ever_started && timeMs(s.started_at) ? `${this.formatTimeDiff(s.started_at)} ago` : "";
    },
    canStartStop(s) {
      return !s.pool_id && s.is_local && s.platform !== "manual";
    },
    // Remember that the user just asked for this, so the state change it
    // causes is not announced again (the toast or announcement at the click
    // covers it).
    noteUserAction(spaceId, action) {
      this.userActions[spaceId] = { at: Date.now(), action };
    },
    announceStatusChange(space, from, to) {
      const name = space.name;
      const recent = this.userActions[space.space_id];
      const byUser = !!recent && Date.now() - recent.at < 30000;
      // The immediate result of a click (stopped → starting, running →
      // stopping) is the user's own doing; outcomes that arrive later
      // (running, stopped) are announced.
      if (byUser && (to === "starting" || to === "stopping" || to === "deleting")) return;
      // A restart passes through stopped on its way back up.
      if (byUser && recent.action === "restart" && to === "stopped") return;
      switch (to) {
        case "running":
          window.knotAnnounce?.(from === "unhealthy" ? `${name} is healthy again` : `${name} is running`);
          break;
        case "unhealthy":
          window.knotAnnounce?.(`${name} is unhealthy`, { assertive: true });
          break;
        case "stopped":
          window.knotAnnounce?.(`${name} has stopped`);
          break;
        case "starting":
          window.knotAnnounce?.(`${name} is starting`);
          break;
        case "stopping":
          window.knotAnnounce?.(`${name} is stopping`);
          break;
        default:
          break;
      }
    },
    usagePercent(used, limit = 100) {
      if (!limit) {
        return 0;
      }

      return Math.max(0, Math.min(100, (used / limit) * 100));
    },
    formatPercent(value) {
      return `${Number(value || 0).toFixed(1)}%`;
    },
    // CPU as a share of what the space may use, with the cores in use when
    // the agent reports them: "6.7% · 1.0 cores".
    formatCpu(usage) {
      const percent = this.formatPercent(usage?.cpu_percent || 0);
      if (typeof usage?.cpu_cores !== "number") {
        return percent;
      }
      const cores = usage.cpu_cores;
      return `${percent} · ${cores >= 1 ? cores.toFixed(1) : cores.toFixed(2)} cores`;
    },
    formatBytes(value) {
      if (!value) {
        return "0 B";
      }

      const units = ["B", "KB", "MB", "GB", "TB"];
      let current = value;
      let unitIndex = 0;

      while (current >= 1024 && unitIndex < units.length - 1) {
        current /= 1024;
        unitIndex++;
      }

      return `${current.toFixed(current >= 10 || unitIndex === 0 ? 0 : 1)} ${units[unitIndex]}`;
    },
    formatUsage(used, limit) {
      if (!limit) {
        return this.formatBytes(used);
      }

      return `${this.formatBytes(used)} / ${this.formatBytes(limit)}`;
    },
    spaceName(spaceId) {
      return this.spaces.find((s) => s.space_id === spaceId)?.name || "the space";
    },
    // Start/stop/restart: the row shows the new state at once; screen readers
    // hear what was asked for, and later hear the outcome (running, stopped,
    // failed) from applySpaceState.
    async startSpace(spaceId) {
      const space = this.spaces.find((s) => s.space_id === spaceId);
      const name = space?.name || "the space";
      this.noteUserAction(spaceId, "start");
      if (space) space.is_pending = true;
      let failed = false;
      try {
        const response = await fetch(`/api/spaces/${spaceId}/start`, {
          method: "POST",
          headers: { "Content-Type": "application/json" },
        });
        if (response.ok) {
          window.knotAnnounce?.(`Starting ${name}`);
          return;
        }
        if (response.status === 401) {
          window.location.href = "/logout";
          return;
        }
        failed = true;
        const data = await response.clone().json().catch(() => ({}));
        if (response.status === 503 && data.error === "outside of schedule") {
          this.badScheduleShow = true;
        } else if (response.status === 507 && data.error === "compute unit quota exceeded") {
          this.quotaComputeLimit.isShared = this.isSharedWithViewer(space);
          this.quotaComputeLimit.show = true;
        } else if (response.status === 507 && data.error === "storage unit quota exceeded") {
          this.quotaStorageLimit.isShared = this.isSharedWithViewer(space);
          this.quotaStorageLimit.show = true;
        } else if (response.status === 507) {
          window.knotError(`start ${name}`, "Starting it would go over the quota limits");
        } else {
          window.knotError(`start ${name}`, response);
        }
      } catch (error) {
        failed = true;
        window.knotError(`start ${name}`, error);
      } finally {
        // Undo the optimistic state so the failure isn't also announced as
        // "failed to start" — the error above already says so.
        if (failed && space) space.is_pending = false;
        this.getSpaces(spaceId);
      }
    },
    async stopSpace(spaceId) {
      const space = this.spaces.find((s) => s.space_id === spaceId);
      const name = space?.name || "the space";
      this.noteUserAction(spaceId, "stop");
      try {
        const response = await fetch(`/api/spaces/${spaceId}/stop`, {
          method: "POST",
          headers: { "Content-Type": "application/json" },
        });
        if (response.ok) {
          window.knotAnnounce?.(`Stopping ${name}`);
        } else if (response.status === 401) {
          window.location.href = "/logout";
        } else {
          window.knotError(`stop ${name}`, response);
        }
      } catch (error) {
        window.knotError(`stop ${name}`, error);
      } finally {
        this.getSpaces();
      }
    },
    async openRestrictions(s) {
      const m = this.spaceRestrictions;
      Object.assign(m, { show: true, loading: true, spaceId: s.space_id, spaceName: s.name, isOwner: s.user_id === userId, data: null });
      try {
        const response = await fetch(`/api/spaces/${s.space_id}/restrictions`);
        if (response.status === 401) {
          window.location.href = "/logout";
        } else if (response.ok) {
          m.data = await response.json();
        } else {
          m.show = false;
          window.knotError(`get the restrictions on ${s.name}`, response);
        }
      } catch (error) {
        m.show = false;
        window.knotError(`get the restrictions on ${s.name}`, error);
      } finally {
        m.loading = false;
      }
    },
    // What the space can reach in file storage, in words.
    restrictionsFiles(r) {
      if (!r) return "";
      if (r.template_no_files) return "Off, by its template";
      if (r.files === "none") return "Off";
      let text = "All buckets";
      if (r.limit_buckets) text = r.buckets.length ? "Only these buckets" : "No buckets";
      else if (r.template_restrictions) text = "No buckets unless granted";
      return r.files === "ro" ? `${text}, read-only` : text;
    },
    async clearRestrictions() {
      const m = this.spaceRestrictions;
      m.clearing = true;
      try {
        const response = await fetch(`/api/spaces/${m.spaceId}/restrictions`, { method: "DELETE" });
        if (response.status === 401) {
          window.location.href = "/logout";
        } else if (response.ok) {
          m.show = false;
          window.knotAnnounce?.(`Lifted the restrictions on ${m.spaceName}`);
        } else {
          window.knotError(`lift the restrictions on ${m.spaceName}`, response);
        }
      } catch (error) {
        window.knotError(`lift the restrictions on ${m.spaceName}`, error);
      } finally {
        m.clearing = false;
        this.getSpaces();
      }
    },
    async restartSpace(spaceId) {
      const name = this.spaceName(spaceId);
      this.noteUserAction(spaceId, "restart");
      try {
        const response = await fetch(`/api/spaces/${spaceId}/restart`, {
          method: "POST",
          headers: { "Content-Type": "application/json" },
        });
        if (response.ok) {
          window.knotAnnounce?.(`Restarting ${name}`);
        } else if (response.status === 401) {
          window.location.href = "/logout";
        } else {
          window.knotError(`restart ${name}`, response);
        }
      } catch (error) {
        window.knotError(`restart ${name}`, error);
      } finally {
        this.getSpaces(spaceId);
      }
    },
    async deleteSpace(spaceId) {
      const name = this.spaceName(spaceId);
      this.noteUserAction(spaceId, "delete");
      try {
        const response = await fetch(`/api/spaces/${spaceId}`, {
          method: "DELETE",
          headers: { "Content-Type": "application/json" },
        });
        if (response.ok) {
          window.knotAnnounce?.(`Deleting ${name}`);
        } else if (response.status === 401) {
          window.location.href = "/logout";
        } else {
          window.knotError(`delete ${name}`, response);
          this.getSpaces(spaceId);
        }
      } catch (error) {
        window.knotError(`delete ${name}`, error);
        this.getSpaces(spaceId);
      }
    },
    confirmDeleteSpace(space) {
      window.knotConfirm({
        danger: true,
        message: 'Are you sure you want to delete the space {name}?',
        name: space.name,
        detail: 'Deleting the space will also delete any template volumes and the data they contain.',
        confirmLabel: 'Delete Space',
        cancelLabel: 'Keep Space',
      }).then((ok) => {
        if (!ok) return;
        this.deleteSpace(space.space_id);
        space.is_deleting = true;
      });
    },
    confirmDeleteStack(stack, count) {
      window.knotConfirm({
        danger: true,
        message: `Are you sure you want to delete the stack {name} and its ${count} space${count !== 1 ? '(s)' : ''}?`,
        name: stack,
        detail: 'Deleting the stack will delete every space in it, along with any volumes and the data they contain.',
        confirmLabel: 'Delete Stack',
        cancelLabel: 'Keep Stack',
      }).then((ok) => ok && this.deleteStack(stack));
    },
    confirmDeletePool(pool) {
      window.knotConfirm({
        danger: true,
        message: 'Are you sure you want to delete the pool {name}?',
        name: pool?.name,
        detail: 'All spaces in this pool will be permanently deleted.',
        confirmLabel: 'Delete Pool',
        cancelLabel: 'Keep Pool',
      }).then((ok) => ok && this.deletePool(pool));
    },
    openCeaseShareConfirm(space, targetUserId = "") {
      if (!targetUserId && space?.user_id !== userId) {
        targetUserId = userId;
      }
      const isOwner = space?.user_id === userId;
      window.knotConfirm({
        danger: true,
        icon: 'stop',
        title: isOwner ? 'Stop Sharing' : 'Leave Share',
        message: isOwner
          ? 'Are you sure you want to stop sharing the space {name}?'
          : 'Are you sure you want to leave the shared space {name}?',
        name: space?.name,
        detail: isOwner
          ? 'Stopping sharing the space will revoke access for everyone the space is currently shared with.'
          : 'You will no longer be able to access the space without requesting access from the owner of the space.',
        confirmLabel: isOwner ? 'Stop Sharing' : 'Leave Share',
        cancelLabel: isOwner ? 'Keep Share' : 'Keep Access',
      }).then((ok) => ok && this.ceaseSharing(space.space_id, targetUserId, space));
    },
    async ceaseSharing(spaceId, shareUserId = "", space = null) {
      const self = this;
      const query = shareUserId
        ? `?user_id=${encodeURIComponent(shareUserId)}`
        : "";
      const spaceName = space?.name || "the space";
      const shareAction =
        space?.user_id === userId ? `stop sharing ${spaceName}` : `leave the shared space ${spaceName}`;

      await fetch(`/api/spaces/${spaceId}/share${query}`, {
        method: "DELETE",
        headers: {
          "Content-Type": "application/json",
        },
      })
        .then((response) => {
          if (response.status === 200) {
            const leavingOwnShare =
              space?.user_id !== userId &&
              (!shareUserId || shareUserId === userId);

            if (leavingOwnShare) {
              self.spaces = self.spaces.filter((s) => s.space_id !== spaceId);
              self.searchChanged();
            } else {
              self.getSpaces(spaceId);
            }

            self.$dispatch("show-alert", {
              msg: space?.user_id === userId ? `Stopped sharing ${spaceName}` : `You left the shared space ${spaceName}`,
              type: "success",
            });
          } else {
            response
              .json()
              .then((data) => {
                window.knotError(shareAction, {status: response.status, error: data.error});
              })
              .catch(() => {
                window.knotError(shareAction, response);
              });
          }
        })
        .catch((error) => {
          window.knotError(shareAction, error);
        });
    },
    editSpace(spaceId) {
      const space = this.spaces.find((s) => s.space_id === spaceId);
      this.spaceFormModal.isEdit = true;
      this.spaceFormModal.spaceId = spaceId;
      this.spaceFormModal.templateId = space.template_id;
      this.spaceFormModal.forUserId = space.user_id;
      this.spaceFormModal.forUserUsername = space.username;
      this.spaceFormModal.show = true;
    },
    openWindowForPort(spaceUsername, spaceId, spaceName, port, perUser) {
      popup.openPortWindow(
        spaceId,
        perUser === true ? userDomain : wildcardDomain,
        spaceUsername === "" ? username : spaceUsername,
        spaceName,
        port,
        perUser === true,
      );
    },
    // The entry of http_ports the space's web button opens: the default web
    // port when it is one of them, else the first.
    primaryHttpKey(space) {
      const ports = space.http_ports || {};
      return ports[space.default_http_port] !== undefined
        ? space.default_http_port
        : Object.keys(ports)[0] || "";
    },
    // The port to open for the web button, "" being the default web host,
    // which has no port.
    primaryHttpPort(space) {
      const key = this.primaryHttpKey(space);
      return key === space.default_http_port ? "" : key;
    },
    // The web entries of a space's ports menu: the ports the web button
    // doesn't open, then the alt names.
    getHttpPortEntries(space) {
      const entries = [];
      const routeName = space.pool_name || space.name;
      if (space.http_ports) {
        const primary = this.primaryHttpKey(space);
        for (const [key, value] of Object.entries(space.http_ports)) {
          if (key === primary) {
            continue;
          }
          entries.push({ key, value, name: routeName, label: key == value ? key : value + ' (' + key + ')' });
        }
        if (space.alt_names) {
          for (const altName of space.alt_names) {
            const altNameStr = typeof altName === 'string' ? altName : altName.name;
            const altPort = typeof altName === 'string' ? '' : (altName.port || 0);
            const portStr = String(altPort);
            if (altPort > 0 && space.http_ports[portStr]) {
              const portValue = space.http_ports[portStr];
              entries.push({ key: portStr, value: portValue, name: altNameStr, label: altNameStr + ' (' + portValue + ')' });
            }
          }
        }
      }
      return entries;
    },
    // Whether the space has a web button, and whether it has other ports to
    // list in a menu; with both, the two are shown as one control.
    hasWebPort(space) {
      return Object.keys(space.http_ports || {}).length > 0;
    },
    hasPortsMenu(space) {
      return this.getHttpPortEntries(space).length > 0 || Object.keys(space.tcp_ports || {}).length > 0;
    },
    openWindowForVNC(spaceUsername, spaceId, spaceName) {
      popup.openVNC(
        spaceId,
        wildcardDomain,
        spaceUsername === "" ? username : spaceUsername,
        spaceName,
      );
    },
    openCodeServer(spaceUsername, spaceId, spaceName) {
      popup.openCodeServer(
        spaceId,
        wildcardDomain,
        spaceUsername === "" ? username : spaceUsername,
        spaceName,
      );
    },
    openTerminalTunnel(spaceId) {
      popup.openTerminalTunnel(spaceId);
    },
    openVSCodeDev(tunnelName) {
      popup.openVSCodeDev(tunnelName);
    },
    openTerminal(spaceId) {
      popup.openTerminal(spaceId);
    },
    openConsole(spaceId) {
      popup.openConsole(spaceId);
    },
    openVMDisplay(spaceId) {
      popup.openVMDisplay(spaceId);
    },
    openLogWindow(spaceId) {
      popup.openLogWindow(spaceId);
    },
    openSpaceUsage(spaceId) {
      const space = this.spaces.find((item) => item.space_id === spaceId);
      this.spaceUsageModal.spaceId = spaceId;
      this.spaceUsageModal.spaceName = space?.name || "Space Usage";
      this.spaceUsageModal.show = true;
    },
    closeSpaceUsage() {
      this.spaceUsageModal.show = false;
      this.spaceUsageModal.spaceId = "";
      this.spaceUsageModal.spaceName = "";
    },
    openJobs(spaceId) {
      const space = this.spaces.find((s) => s.space_id === spaceId);
      this.jobsModal.spaceId = spaceId;
      this.jobsModal.spaceName = space?.name || "";
      this.jobsModal.show = true;
      this.jobsModal.showJobForm = false;
      this.jobsModal.jobForm = { name: "", command: "", schedule: "", enabled: true };
      this.jobsModal.jobFormTouched = {};
      this.loadJobs(spaceId);
      this.startJobsPolling(spaceId);
    },
    closeJobs() {
      this.stopJobsPolling();
      this.jobsModal.show = false;
      this.jobsModal.spaceId = "";
      this.jobsModal.spaceName = "";
      this.jobsModal.jobs = [];
      this.jobsModal.definitions = [];
      this.jobsModal.enabled = true;
      this.jobsModal.showJobForm = false;
      this.jobsModal.jobForm = { name: "", command: "", schedule: "", enabled: true };
      this.jobsModal.jobFormTouched = {};
      this.jobsModal.togglingJob = "";
      this.jobsModal.error = "";
      this.jobsModal.liveUnavailable = false;
      this.jobsModal.runningJob = "";
    },
    canEditJobs() {
      const space = this.spaces.find((s) => s.space_id === this.jobsModal.spaceId);
      return !!space && (space.user_id === forUserId || this.isSharedWithCurrentUser(space)) && this.permissionEditSpaceJobs;
    },
    // The SSE space stream only carries space-level flags (has_jobs,
    // jobs_enabled — the icon colour); the live job status is polled while
    // the popup is open so history and running badges stay current.
    startJobsPolling(spaceId) {
      this.stopJobsPolling();
      this.jobsPollTimer = setInterval(() => {
        if (this.jobsModal.show && this.jobsModal.spaceId === spaceId && !this.jobsModal.loading && !this.jobsModal.showJobForm) {
          // Silent: a background refresh must not flash the loading state.
          this.loadJobs(spaceId, true);
        }
      }, 5000);
    },
    stopJobsPolling() {
      if (this.jobsPollTimer) {
        clearInterval(this.jobsPollTimer);
        this.jobsPollTimer = null;
      }
    },
    // The display list: live status from the agent when the space is running,
    // otherwise the persisted definitions alone.
    jobViewList() {
      if (!this.jobsModal.liveUnavailable) {
        return this.jobsModal.jobs;
      }
      return this.jobsModal.definitions.map((job) => ({
        name: job.name,
        command: job.command,
        schedule: job.schedule || "",
        manual_only: !job.schedule,
        enabled: job.enabled,
        running: false,
      }));
    },
    async loadJobs(spaceId, silent = false) {
      const self = this;
      if (!silent) {
        self.jobsModal.loading = true;
      }
      self.jobsModal.error = "";
      try {
        // Definitions live on the space record and are always available.
        const defResponse = await fetch(`/api/spaces/${spaceId}/jobs`);
        if (defResponse.status === 401) {
          window.location.href = "/logout";
          return;
        }
        if (!defResponse.ok) {
          const body = await defResponse.json().catch(() => ({}));
          self.jobsModal.error = await window.knotErrorMessage("load the jobs", { status: defResponse.status, error: body.error });
          self.jobsModal.definitions = [];
          self.jobsModal.jobs = [];
          return;
        }
        const defs = await defResponse.json();
        self.jobsModal.definitions = defs.jobs || [];
        self.jobsModal.enabled = defs.enabled !== false;

        // Live status needs a running agent; a 409 just means stopped.
        const response = await fetch(`/space-io/${spaceId}/jobs/list`);
        if (response.status === 401) {
          window.location.href = "/logout";
          return;
        }
        if (response.status === 409) {
          self.jobsModal.liveUnavailable = true;
          self.jobsModal.jobs = [];
          return;
        }
        if (!response.ok) {
          const body = await response.json().catch(() => ({}));
          self.jobsModal.error = await window.knotErrorMessage("load the jobs' status", { status: response.status, error: body.error });
          self.jobsModal.jobs = [];
          return;
        }
        const data = await response.json();
        self.jobsModal.liveUnavailable = false;
        self.jobsModal.jobs = data.jobs || [];
      } catch (error) {
        self.jobsModal.error = await window.knotErrorMessage("load the jobs", error);
      } finally {
        if (!silent) {
          self.jobsModal.loading = false;
        }
      }
    },
    async toggleJobRunner() {
      const self = this;
      const spaceId = this.jobsModal.spaceId;
      if (!spaceId || self.jobsModal.togglingRunner) return;
      self.jobsModal.togglingRunner = true;
      const enabled = !self.jobsModal.enabled;
      try {
        const response = await fetch(`/api/spaces/${spaceId}/jobs`, {
          method: "PUT",
          headers: { "Content-Type": "application/json" },
          body: JSON.stringify({ jobs: self.jobsModal.definitions, enabled }),
        });
        if (response.status === 401) {
          window.location.href = "/logout";
          return;
        }
        const body = await response.json().catch(() => ({}));
        if (!response.ok) {
          window.knotError(`${enabled ? "turn on" : "turn off"} the job runner`, {status: response.status, error: body.error});
        } else {
          self.$dispatch("show-alert", {
            msg: `Job runner ${enabled ? "enabled" : "disabled"}`,
            type: "success",
          });
        }
      } catch (error) {
        window.knotError("update the job runner", error);
      } finally {
        self.jobsModal.togglingRunner = false;
        if (self.jobsModal.show && self.jobsModal.spaceId === spaceId) {
          self.loadJobs(spaceId, true);
        }
      }
    },
    addJob() {
      this.jobsModal.jobFormIsEdit = false;
      this.jobsModal.editingJobName = "";
      this.jobsModal.jobForm = { name: "", command: "", schedule: "", enabled: true };
      this.jobsModal.jobFormTouched = {};
      this.jobsModal.showJobForm = true;
    },
    // Close the add/edit form, confirming first when there are unsaved
    // changes (the panel carries data-dirty-form, so Esc and the X close
    // button are intercepted by the shared dirty-form guard).
    cancelJobForm() {
      const panel = this.$refs.jobFormPanel;
      if (panel && panel.hasAttribute("data-dirty")) {
        Alpine.store("discardDialog").ask(() => {
          this.jobsModal.showJobForm = false;
        });
        return;
      }
      this.jobsModal.showJobForm = false;
    },
    editJob(name) {
      const job = this.jobsModal.definitions.find((j) => j.name === name);
      if (!job) return;
      this.jobsModal.jobFormIsEdit = true;
      this.jobsModal.editingJobName = name;
      this.jobsModal.jobForm = { ...job };
      this.jobsModal.jobFormTouched = {};
      this.jobsModal.showJobForm = true;
    },
    // Field validation, mirroring the server's rules. Errors only show once a
    // field has been touched (blur) or a save has been attempted.
    jobFormNameValid() {
      const name = this.jobsModal.jobForm.name.trim();
      if (!name) {
        return false;
      }
      return !this.jobsModal.definitions.some((job) => job.name === name && job.name !== this.jobsModal.editingJobName);
    },
    jobFormCommandValid() {
      return !!this.jobsModal.jobForm.command.trim();
    },
    jobFormScheduleValid() {
      const schedule = this.jobsModal.jobForm.schedule.trim();
      return !schedule || validate.cron(schedule);
    },
    jobFormFieldShowError(field) {
      if (!this.jobsModal.jobFormTouched[field]) {
        return false;
      }
      if (field === "name") return !this.jobFormNameValid();
      if (field === "command") return !this.jobFormCommandValid();
      if (field === "schedule") return !this.jobFormScheduleValid();
      return false;
    },
    touchJobFormField(field) {
      this.jobsModal.jobFormTouched[field] = true;
    },
    jobFormValid() {
      return this.jobFormNameValid() && this.jobFormCommandValid() && this.jobFormScheduleValid();
    },
    async saveJob() {
      const self = this;
      const spaceId = this.jobsModal.spaceId;
      if (!spaceId || self.jobsModal.savingJob) return;
      ["name", "command", "schedule"].forEach((field) => {
        self.jobsModal.jobFormTouched[field] = true;
      });
      if (!self.jobFormValid()) {
        window.knotToast?.("Some fields need attention.", "error");
        focus.firstInvalid(self.$refs.jobFormPanel);
        return;
      }
      self.jobsModal.savingJob = true;
      const form = { ...self.jobsModal.jobForm };
      const jobs = self.jobsModal.definitions
        .filter((job) => job.name !== self.jobsModal.editingJobName)
        .map((job) => ({ ...job }));
      jobs.push(form);
      try {
        const response = await fetch(`/api/spaces/${spaceId}/jobs`, {
          method: "PUT",
          headers: { "Content-Type": "application/json" },
          body: JSON.stringify({ jobs, enabled: self.jobsModal.enabled }),
        });
        if (response.status === 401) {
          window.location.href = "/logout";
          return;
        }
        const body = await response.json().catch(() => ({}));
        if (!response.ok) {
          window.knotError("save the job", {status: response.status, error: body.error});
        } else {
          self.jobsModal.showJobForm = false;
          self.$dispatch("show-alert", { msg: self.jobsModal.jobFormIsEdit ? "Job updated" : "Job added", type: "success" });
        }
      } catch (error) {
        window.knotError("save the job", error);
      } finally {
        self.jobsModal.savingJob = false;
        if (self.jobsModal.show && self.jobsModal.spaceId === spaceId) {
          self.loadJobs(spaceId, true);
        }
      }
    },
    confirmDeleteJob(name) {
      window.knotConfirm({
        danger: true,
        message: 'Are you sure you want to delete this job?',
        detail: name,
        confirmLabel: 'Delete Job',
        cancelLabel: 'Keep Job',
      }).then((ok) => ok && this.deleteJob(name));
    },
    async deleteJob(name) {
      const self = this;
      const spaceId = this.jobsModal.spaceId;
      if (!spaceId) return;
      const jobs = self.jobsModal.definitions.filter((job) => job.name !== name).map((job) => ({ ...job }));
      try {
        const response = await fetch(`/api/spaces/${spaceId}/jobs`, {
          method: "PUT",
          headers: { "Content-Type": "application/json" },
          body: JSON.stringify({ jobs, enabled: self.jobsModal.enabled }),
        });
        if (response.status === 401) {
          window.location.href = "/logout";
          return;
        }
        const body = await response.json().catch(() => ({}));
        if (!response.ok) {
          window.knotError(`remove the job ${name}`, {status: response.status, error: body.error});
        } else {
          self.$dispatch("show-alert", { msg: `Job '${name}' removed`, type: "success" });
        }
      } catch (error) {
        window.knotError(`remove the job ${name}`, error);
      } finally {
        if (self.jobsModal.show && self.jobsModal.spaceId === spaceId) {
          self.loadJobs(spaceId, true);
        }
      }
    },
    // Flip one job's enabled flag from the view list: PUT the definitions
    // with that job toggled, keeping everything else as-is.
    async toggleJobEnabled(name) {
      const self = this;
      const spaceId = this.jobsModal.spaceId;
      if (!spaceId || self.jobsModal.togglingJob) return;
      self.jobsModal.togglingJob = name;
      const jobs = self.jobsModal.definitions.map((job) =>
        job.name === name ? { ...job, enabled: !job.enabled } : { ...job },
      );
      try {
        const response = await fetch(`/api/spaces/${spaceId}/jobs`, {
          method: "PUT",
          headers: { "Content-Type": "application/json" },
          body: JSON.stringify({ jobs, enabled: self.jobsModal.enabled }),
        });
        if (response.status === 401) {
          window.location.href = "/logout";
          return;
        }
        const body = await response.json().catch(() => ({}));
        if (!response.ok) {
          window.knotError(`update the job ${name}`, {status: response.status, error: body.error});
        } else {
          self.$dispatch("show-alert", {
            msg: `Job '${name}' ${jobs.find((j) => j.name === name)?.enabled ? "enabled" : "disabled"}`,
            type: "success",
          });
        }
      } catch (error) {
        window.knotError(`update the job ${name}`, error);
      } finally {
        self.jobsModal.togglingJob = "";
        if (self.jobsModal.show && self.jobsModal.spaceId === spaceId) {
          self.loadJobs(spaceId, true);
        }
      }
    },
    async runJobNow(name) {
      const self = this;
      const spaceId = this.jobsModal.spaceId;
      if (!spaceId) return;
      self.jobsModal.runningJob = name;
      try {
        const response = await fetch(`/space-io/${spaceId}/jobs/run`, {
          method: "POST",
          headers: { "Content-Type": "application/json" },
          body: JSON.stringify({ name }),
        });
        if (response.status === 401) {
          window.location.href = "/logout";
          return;
        }
        const body = await response.json().catch(() => ({}));
        if (!response.ok || body.success === false) {
          window.knotError(`run the job ${name}`, {status: response.status, error: body.error});
        } else {
          self.$dispatch("show-alert", {
            msg: `Job '${name}' started`,
            type: "success",
          });
        }
      } catch (error) {
        window.knotError(`run the job ${name}`, error);
      } finally {
        self.jobsModal.runningJob = "";
      }
    },
    formatJobDuration(ms) {
      const seconds = Math.round(ms / 1000);
      if (seconds < 60) return `${seconds}s`;
      const minutes = Math.floor(seconds / 60);
      if (minutes < 60) return `${minutes}m ${seconds % 60}s`;
      return `${Math.floor(minutes / 60)}h ${minutes % 60}m`;
    },
    formatJobTime(value) {
      if (!value) return "";
      const date = new Date(value);
      if (Number.isNaN(date.getTime())) return value;
      return date.toLocaleString();
    },
    searchChanged() {
      const term = this.searchTerm.toLowerCase();

      // Collect stack names that match the search term
      const matchingStacks = term.length
        ? new Set(
            this.spaces
              .filter((s) => s.stack && s.stack.toLowerCase().includes(term))
              .map((s) => s.stack),
          )
        : new Set();

      this.visibleSpaces = 0;
      this.pools.forEach((pool) => {
        pool.searchHide = this.poolHiddenBySearch(pool);
      });
      this.spaces.forEach((space) => {
        const filterHide =
          (this.showLocalOnly && !space.is_local) ||
          (this.showRunningOnly && !space.is_deployed) ||
          (this.showSharedOnly &&
            (!this.hasShare(space) || this.isSharedWithViewer(space))) ||
          (this.showSharedWithMeOnly &&
            (!this.hasShare(space) || !this.isSharedWithViewer(space)));

        const termHide = term.length
          ? !(
              space.name.toLowerCase().includes(term) ||
              space.template_name.toLowerCase().includes(term) ||
              space.zone.toLowerCase().includes(term) ||
              (space.stack && matchingStacks.has(space.stack))
            )
          : false;

        space.searchHide = filterHide || termHide;

        if (!space.searchHide) {
          this.visibleSpaces++;
        }
      });
    },
    async copyToClipboard(text) {
      try {
        await navigator.clipboard.writeText(text);
      } catch (error) {
        window.knotError("copy to the clipboard", "The browser didn't allow it. Select the text and copy it instead");
        return;
      }
      this.$dispatch("show-alert", {
        msg: "Copied to clipboard",
        type: "success",
      });
    },
    async transferSpaceTo() {
      const self = this;

      if (this.chooseUser.toUserId === "") {
        this.chooseUser.invalidUser = true;
        return;
      }

      this.chooseUser.invalidUser = false;

      // Transfer the space to the new user
      await fetch(
        this.chooseUser.isShare
          ? `/api/spaces/${this.chooseUser.space.space_id}/share`
          : `/api/spaces/${this.chooseUser.space.space_id}/transfer`,
        {
          method: "POST",
          headers: {
            "Content-Type": "application/json",
          },
          body: JSON.stringify({
            shares: self.chooseUser.isShare
              ? [this.chooseUser.toUserId]
              : undefined,
            user_id: this.chooseUser.toUserId,
          }),
        },
      )
        .then((response) => {
          if (response.status === 200) {
            if (!self.chooseUser.isShare) {
              // Remove the space from the array
              self.spaces = self.spaces.filter(
                (s) => s.space_id !== self.chooseUser.space.space_id,
              );
            }

            if (self.chooseUser.isShare) {
              self.$dispatch("show-alert", {
                msg: "Space shared",
                type: "success",
              });
            } else {
              self.$dispatch("show-alert", {
                msg: "Space transferred",
                type: "success",
              });
            }
            self.chooseUser.show = false;
            self.getSpaces();
          } else if (response.status === 507) {
            if (self.chooseUser.isShare) {
              window.knotError(`share ${self.chooseUser.space.name}`, "It would put the user over their quota");
            } else {
              window.knotError(`transfer ${self.chooseUser.space.name}`, "It would put the user over their quota");
            }
          } else if (response.status === 403) {
            if (self.chooseUser.isShare) {
              window.knotError(`share ${self.chooseUser.space.name}`, "The user isn't allowed to use its template");
            } else {
              window.knotError(`transfer ${self.chooseUser.space.name}`, "The user isn't allowed to use its template");
            }
          } else {
            response.json().then((data) => {
              if (self.chooseUser.isShare) {
                window.knotError(`share ${self.chooseUser.space.name}`, {status: response.status, error: data.error});
              } else {
                window.knotError(`transfer ${self.chooseUser.space.name}`, {status: response.status, error: data.error});
              }
            });
          }
        })
        .catch((error) => {
          if (self.chooseUser.isShare) {
            window.knotError(`share ${self.chooseUser.space.name}`, error);
          } else {
            window.knotError(`transfer ${self.chooseUser.space.name}`, error);
          }
        });
    },

    toggleStack(stackName) {
      this.collapsedStacks[stackName] = !this.collapsedStacks[stackName];
    },
    togglePool(poolId) {
      // Pools default to collapsed (undefined = collapsed).
      // First click expands (set to false), second collapses (set to true).
      this.collapsedPools[poolId] = this.collapsedPools[poolId] === false ? true : false;
    },
    // Stack actions are for the user being viewed, not always the current one.
    stackOwner() {
      return this.forUserId || userId;
    },
    stackUserQuery() {
      return this.stackOwner() === userId ? "" : `?user_id=${encodeURIComponent(this.stackOwner())}`;
    },
    async _stackAction(stackName, action) {
      const controller = new AbortController();
      const timer = setTimeout(() => controller.abort(), 10 * 60 * 1000);
      try {
        while (true) {
          try {
            const res = await fetch(
              `/api/spaces/stacks/${encodeURIComponent(stackName)}/${action}${this.stackUserQuery()}`,
              {
                method: "POST",
                headers: { "Content-Type": "application/json" },
                signal: controller.signal,
              },
            );
            if (res.status === 202) {
              return null;
            }
            const data = await res.json().catch(() => ({}));
            return { status: res.status, error: data.error };
          } catch (e) {
            if (e.name === "AbortError") {
              return "The server took too long to respond";
            }
            await new Promise((resolve) => setTimeout(resolve, 2000));
          }
        }
      } finally {
        clearTimeout(timer);
      }
    },
    async startStack(stackName) {
      this.stackBusy[stackName] = true;
      try {
        const err = await this._stackAction(stackName, "start");
        if (err) {
          window.knotError(`start the stack ${stackName}`, err);
        } else {
          window.knotAnnounce?.(`Stack ${stackName} started`);
        }
      } finally {
        this.stackBusy[stackName] = false;
        this.getSpaces();
      }
    },
    async stopStack(stackName) {
      this.stackBusy[stackName] = true;
      try {
        const err = await this._stackAction(stackName, "stop");
        if (err) {
          window.knotError(`stop the stack ${stackName}`, err);
        } else {
          window.knotAnnounce?.(`Stack ${stackName} stopped`);
        }
      } finally {
        this.stackBusy[stackName] = false;
        this.getSpaces();
      }
    },
    async restartStack(stackName) {
      this.stackBusy[stackName] = true;
      try {
        const err = await this._stackAction(stackName, "restart");
        if (err) {
          window.knotError(`restart the stack ${stackName}`, err);
        } else {
          window.knotAnnounce?.(`Stack ${stackName} restarted`);
        }
      } finally {
        this.stackBusy[stackName] = false;
        this.getSpaces();
      }
    },
    async deleteStack(stackName) {
      this.stackBusy[stackName] = true;
      try {
        const controller = new AbortController();
        const timer = setTimeout(() => controller.abort(), 10 * 60 * 1000);
        try {
          while (true) {
            try {
              const res = await fetch(
                `/api/stacks/${encodeURIComponent(stackName)}${this.stackUserQuery()}`,
                {
                  method: "DELETE",
                  headers: { "Content-Type": "application/json" },
                  signal: controller.signal,
                },
              );
              if (res.status === 202) {
                window.knotAnnounce?.(`Deleting stack ${stackName}`);
                return;
              }
              const data = await res.json().catch(() => ({}));
              window.knotError(`delete the stack ${stackName}`, {status: res.status, error: data.error});
              return;
            } catch (e) {
              if (e.name === "AbortError") {
                window.knotError(`delete the stack ${stackName}`, "The server took too long to respond");
                return;
              }
              await new Promise((resolve) => setTimeout(resolve, 2000));
            }
          }
        } finally {
          clearTimeout(timer);
        }
      } finally {
        this.stackBusy[stackName] = false;
        this.getSpaces();
      }
    },
    hasStacks() {
      return this.spaces.some((s) => s.stack && !s.pool_id && !s.searchHide);
    },
    poolSpaceGroups() {
      // Group pool member spaces by pool_id, matching them to pool definitions
      const visiblePoolIds = new Set(this.visiblePools().map((p) => p.pool_id));
      const result = [];
      for (const pool of this.visiblePools()) {
        const spaces = this.spaces.filter(
          (s) => s.pool_id === pool.pool_id && !s.searchHide,
        );
        result.push({ pool, spaces: this.sorted(spaces) });
      }
      return result;
    },
    unstackedVisibleSpaces() {
      return this.sorted(this.spaces.filter((s) => !s.stack && !s.pool_id && !s.searchHide));
    },
    stackedGroups() {
      const groups = new Map();
      for (const space of this.spaces) {
        if (!space.stack || space.pool_id || space.searchHide) continue;
        if (!groups.has(space.stack)) {
          groups.set(space.stack, []);
        }
        groups.get(space.stack).push(space);
      }

      return [...groups.entries()]
        .sort((a, b) => a[0].localeCompare(b[0]))
        .map(([name, spaces]) => ({
          name,
          spaces: this.sorted(spaces),
          count: spaces.length,
          // What the stack's buttons act on: leaves out spaces shared by other
          // users, and has those hidden by the search and filters.
          own: this.spaces.filter((s) => s.stack === name && !s.pool_id && s.user_id === this.stackOwner()),
        }));
    },
    // Search or filters hide every space (and no pool matches either).
    noSpacesMatch() {
      return this.spaces.length > 0 && this.visibleSpaces === 0 && this.poolSpaceGroups().length === 0;
    },
    filtersActive() {
      return this.showRunningOnly || !this.showLocalOnly || this.showSharedOnly ||
        this.showSharedWithMeOnly || (this.canManageSpaces && this.forUserId !== userId && !this.showingSpecificUser);
    },
    clearFilters() {
      const reload = !this.showLocalOnly;
      const resetUser = this.canManageSpaces && !this.showingSpecificUser && this.forUserId !== userId;
      this.searchTerm = "";
      this.showRunningOnly = false;
      this.showSharedOnly = false;
      this.showSharedWithMeOnly = false;
      this.showLocalOnly = true;
      if (resetUser) {
        this.userSearchReset();
      } else if (reload) {
        this.getSpaces();
      }
      this.searchChanged();
      document.getElementById("search")?.focus();
    },
    formatTimeDiff(utcTime) {
      // Convert input to Date if not already
      const givenTime = utcTime instanceof Date ? utcTime : new Date(utcTime);
      const currentTime = new Date();

      // Calculate difference in seconds
      const diffSeconds = Math.abs(
        Math.floor((currentTime - givenTime) / 1000),
      );

      // Format based on magnitude
      if (diffSeconds < 60) {
        // Less than a minute: show "<1m"
        return "<1m";
      } else if (diffSeconds < 3600) {
        // Less than an hour: show minutes
        const minutes = Math.floor(diffSeconds / 60);
        return `${minutes}m`;
      } else if (diffSeconds < 86400) {
        // Less than a day: show hours
        const hours = Math.floor(diffSeconds / 3600);
        return `${hours}h`;
      } else {
        // More than a day: show days
        const days = Math.floor(diffSeconds / 86400);
        return `${days}d`;
      }
    },
    isLocalContainer(platform) {
      return platform === "docker";
    },
    doAction(space_id) {
      if (this.action === "stop") {
        this.stopSpace(space_id);
      } else {
        this.restartSpace(space_id);
      }
      this.is_pending = true;
    },
    setAction(act) {
      this.action = act;
    },
    async openTemplateSelector() {
      this.templateSelector.intent = "space";
      this.templateSelector.searchTerm = "";
      await this.getTemplatesForSelector();
      // Quota blocks every available template: show the out-of-quota popup
      // instead of a picker where every card is tinted out. (No templates
      // at all still opens the selector — different problem, different
      // message.)
      const anyVisible = this.templateSelector.templates.some(
        (t) => !t.searchHide,
      );
      if (anyVisible && !this.anyUsableTemplate()) {
        this.quotaLimitShow = true;
        return;
      }
      // Only one template to choose from: there is no choice to make, so go
      // straight to the form.
      const offered = this.templateSelector.templates.filter((t) => !t.searchHide);
      if (offered.length === 1 && !this.templateBlocked(offered[0])) {
        this.createSpaceFromTemplate(offered[0].template_id);
        return;
      }
      this.templateSelector.show = true;
      // Focus the search input after modal transition
      this.$nextTick(() => {
        this.$refs.templateSearchInput?.focus();
      });
    },
    async openPoolTemplateSelector() {
      this.templateSelector.intent = "pool";
      this.templateSelector.show = true;
      await this.getTemplatesForSelector();
      this.$nextTick(() => {
        this.$refs.templateSearchInput?.focus();
      });
    },
    async getTemplatesForSelector() {
      // Fetch groups
      await fetch("/api/groups", {
        headers: {
          "Content-Type": "application/json",
        },
      })
        .then((response) => {
          if (response.status === 200) {
            response.json().then((groupsList) => {
              this.templateSelector.groups = groupsList.groups;
            });
          } else if (response.status === 401) {
            window.location.href = "/logout";
            return;
          }
        })
        .catch(() => {
          // Don't logout on network errors
          return;
        });

      // Fetch templates — awaited so the caller (openTemplateSelector) can
      // decide on the out-of-quota fallback with the full list in hand.
      try {
        const response = await fetch("/api/templates", {
          headers: {
            "Content-Type": "application/json",
          },
        });
        if (response.status === 200) {
          const templateList = await response.json();
          this.templateSelector.templates = templateList.templates;

          // A template whose runtime no node in the zone offers is
          // selectable-looking but unstartable — tint it like quota blocks.
          this.templateSelector.templates.forEach((template) => {
            template.runtimeBlocked = template.runtime_available === false;
          });

          this.templateSelector.templates.forEach((template) => {
            template.icon_url_exists = this.imageExists(template.icon_url);

            // Convert group IDs to names
            template.group_names = [];
            template.groups.forEach((groupId) => {
              this.templateSelector.groups.forEach((group) => {
                if (group.group_id === groupId) {
                  template.group_names.push(group.name);
                }
              });
            });
          });

          // Apply search filter
          this.templateSearchChanged();
          this.applyQuotaToTemplates();
        } else if (response.status === 401) {
          window.location.href = "/logout";
        }
      } catch (e) {
        // Don't logout on network errors
      }

      // Fetch the space owner's quota, mirroring the server's create-time
      // checks. Pool creation skips this: pool spaces belong to a dedicated
      // pool user whose quota the picker can't see.
      if (this.templateSelector.intent === "space" && !isLeafNode) {
        try {
          const response = await fetch(
            `/api/users/${this.forUserId || userId}/quota`,
            {
              headers: {
                "Content-Type": "application/json",
              },
            },
          );
          if (response.status === 200) {
            this.quota = await response.json();
            this.applyQuotaToTemplates();
          } else if (response.status === 401) {
            window.location.href = "/logout";
          }
        } catch (e) {
          // No quota info: leave templates untinted, the server still
          // enforces the real checks at create.
        }
      }
    },
    // Mirrors the server's own quota rules: max spaces and storage units
    // are checked at create (CheckUserQuotas), compute units at start —
    // but a template that could never start is not a usable choice, so
    // the picker blocks on all three. Quota 0 means unlimited, as on the
    // server.
    applyQuotaToTemplates() {
      const quota = this.quota;
      if (!quota || this.templateSelector.templates.length === 0) return;
      const maxSpacesReached =
        quota.max_spaces > 0 && quota.number_spaces + 1 > quota.max_spaces;
      this.templateSelector.templates.forEach((template) => {
        const storageBlocked =
          quota.storage_units > 0 &&
          quota.used_storage_units + template.storage_units >
            quota.storage_units;
        const computeBlocked =
          quota.compute_units > 0 &&
          quota.used_compute_units + template.compute_units >
            quota.compute_units;
        template.quotaBlocked =
          maxSpacesReached || storageBlocked || computeBlocked;
      });
    },
    templateBlocked(t) {
      return !!(t.quotaBlocked || t.runtimeBlocked);
    },
    anyUsableTemplate() {
      return this.templateSelector.templates.some(
        (t) => !t.searchHide && !t.quotaBlocked,
      );
    },
    templateSearchChanged() {
      const term = this.templateSelector.searchTerm.toLowerCase();

      this.templateSelector.templates.forEach((template) => {
        // Only show active templates
        let showRow = template.active;

        // Pools can't back bridged KVM templates — their spaces need an IP
        // address chosen at creation, which nothing picks for a pool member.
        // NAT and restricted (no NIC) KVM templates are fine (no addresses
        // to assign).
        if (
          this.templateSelector.intent === "pool" &&
          template.platform === "kvm" &&
          !["nat", "none"].includes(template.kvm_network_mode || "")
        ) {
          showRow = false;
        }

        const zones = template.zones || [];
        if (zones.length > 0) {
          // Hide if any !zone matches the current zone
          const hasNegation = zones.some(
            (z) => z.startsWith("!") && z.substring(1) === zone,
          );
          if (hasNegation) {
            showRow = false;
          } else {
            // If there are any non-negated zones, show only if one matches
            const positiveZones = zones.filter((z) => !z.startsWith("!"));
            if (positiveZones.length > 0) {
              const hasZone = positiveZones.includes(zone);
              showRow = showRow && hasZone;
            }
          }
        }

        // Search term filtering
        if (term.length > 0) {
          const inName = template.name.toLowerCase().includes(term);
          const inDesc = template.description.toLowerCase().includes(term);
          showRow = showRow && (inName || inDesc);
        }

        template.searchHide = !showRow;
      });
    },
    selectTemplate(templateId) {
      this.templateSelector.show = false;
      if (this.templateSelector.intent === "pool") {
        this.openPoolForm(templateId);
      } else {
        this.createSpaceFromTemplate(templateId);
      }
    },
    openPoolForm(templateId) {
      this.loadScriptList();
      this.poolFormModal = {
        show: true,
        isEdit: false,
        poolId: "",
        name: "",
        templateId: templateId || "",
        startupScriptId: "",
        desiredCount: 1,
        active: true,
        ...this.poolLeaseFormDefaults(),
        ...poolCustomFieldFormDefaults(),
        error: "",
        submitting: false,
      };
      this.poolNameValid = true;
      this.loadPoolCustomFields(templateId, []);
      this.$nextTick(() => {
        this.$refs.poolNameInput?.focus();
      });
    },
    createSpaceFromTemplate(templateId) {
      this.templateSelector.show = false;
      this.spaceFormModal.isEdit = false;
      this.spaceFormModal.spaceId = "";
      this.spaceFormModal.templateId = templateId;
      this.spaceFormModal.forUserId = this.forUserId;
      this.spaceFormModal.forUserUsername = this.forUsername;
      this.spaceFormModal.show = true;
    },
    canUseDef(def) {
      if (!def.active) return false;
      if (def.user_id && def.user_id === userId) return this.permissionManageOwnStackDefinitions;
      return this.permissionUseStackDefinitions;
    },
    async openStackDefSelector() {
      this.stackDefSelector.show = true;
      this.stackDefSelector.searchTerm = "";
      await this.getStackDefsForSelector();
      this.$nextTick(() => {
        this.$refs.stackDefSearchInput?.focus();
      });
    },
    async getStackDefsForSelector() {
      this.stackDefSelector.loading = true;
      try {
        const res = await fetch("/api/stack-definitions", {
          headers: { "Content-Type": "application/json" },
        });
        if (res.status === 401) {
          window.location.href = "/logout";
          return;
        }
        if (!res.ok) return;
        const data = await res.json();
        const defs = data.stack_definitions || [];
        // Filter to active definitions available in the current zone.
        defs.forEach((d) => {
          const zones = d.zones || [];
          d.searchHide = false;
          if (!this.canUseDef(d)) d.searchHide = true;
          if (zones.length > 0 && zone && !zones.includes(zone)) {
            d.searchHide = true;
          }
          d.icon_url_exists = this.imageExists(d.icon_url);
        });
        this.stackDefSelector.definitions = defs;
        this.stackDefSearchChanged();
      } finally {
        this.stackDefSelector.loading = false;
      }
    },
    stackDefSearchChanged() {
      const term = this.stackDefSelector.searchTerm.toLowerCase();
      this.stackDefSelector.definitions.forEach((d) => {
        const zones = d.zones || [];
        let showRow = this.canUseDef(d);
        if (zones.length > 0 && zone && !zones.includes(zone)) {
          showRow = false;
        }
        if (term.length > 0) {
          const haystack = (
            (d.name || "") +
            " " +
            (d.description || "")
          ).toLowerCase();
          if (!haystack.includes(term)) showRow = false;
        }
        d.searchHide = !showRow;
      });
    },
    openCreateStackFromDef(def) {
      this.stackDefSelector.show = false;
      this.createStackModal = {
        show: true,
        def: def,
        prefix: "",
        name: "",
        error: "",
        creating: false,
      };
      this.$nextTick(() => {
        this.$refs.stackPrefixInput?.focus();
      });
    },
    async submitCreateStack() {
      const modal = this.createStackModal;
      if (!modal.prefix || !modal.def) return;

      const stackName = modal.name || modal.prefix;
      const prefix = modal.prefix;
      const spaces = modal.def.spaces || [];

      if (spaces.length === 0) {
        modal.error = "This stack template has no spaces.";
        return;
      }

      modal.creating = true;
      modal.error = "";

      const created = [];

      try {
        // Refuse to create a stack whose name is already in use — reusing an
        // existing stack name would mix spaces from different stack instances.
        const existsRes = await fetch(
          `/api/stacks/${encodeURIComponent(stackName)}/exists`,
          { headers: { Accept: "application/json" } },
        );
        if (existsRes.status === 401) {
          window.location.href = "/logout";
          return;
        }
        if (existsRes.ok) {
          const existsData = await existsRes.json().catch(() => ({}));
          if (existsData.exists) {
            modal.error = `Stack "${stackName}" already exists. Use a different name or delete the existing stack first.`;
            return;
          }
        }

        // Pass 1: Create all spaces
        for (const comp of spaces) {
          const spaceName = prefix + "-" + comp.name;
          const body = {
            name: spaceName,
            template_id: comp.template_id,
            stack: stackName,
            stack_prefix: prefix,
            description: comp.description || "",
            shell: comp.shell || "",
            custom_fields: (comp.custom_fields || []).map((cf) => ({
              name: cf.name,
              value: cf.value,
            })),
          };
          if (comp.startup_script_id) {
            body.startup_script_id = comp.startup_script_id;
          }

          const res = await fetch("/api/spaces", {
            method: "POST",
            headers: { "Content-Type": "application/json" },
            body: JSON.stringify(body),
          });

          if (res.status === 401) {
            window.location.href = "/logout";
            return;
          }
          if (!res.ok) {
            const err = await res.json().catch(() => ({}));
            throw new Error(
              `Failed to create space "${spaceName}": ${err.error || res.statusText}`,
            );
          }

          const data = await res.json();
          created.push({ key: comp.name, id: data.space_id, comp });
        }

        // Build key-to-ID map
        const keyToID = {};
        for (const s of created) {
          keyToID[s.key] = s.id;
        }

        // Pass 2: Set dependencies
        for (const s of created) {
          if (!s.comp.depends_on || s.comp.depends_on.length === 0) continue;
          const depIDs = s.comp.depends_on
            .map((k) => keyToID[k])
            .filter(Boolean);
          if (depIDs.length > 0) {
            const spaceName = prefix + "-" + s.key;
            // The update replaces the space's settings: send them all as
            // created, with the dependencies added.
            const getRes = await fetch(`/api/spaces/${s.id}`, {
              headers: { Accept: "application/json" },
            });
            if (getRes.status === 401) {
              window.location.href = "/logout";
              return;
            }
            if (!getRes.ok) {
              throw new Error(
                await window.knotErrorMessage(`read the space "${spaceName}" to set its dependencies`, getRes),
              );
            }
            const current = await getRes.json();
            const putRes = await fetch(`/api/spaces/${s.id}`, {
              method: "PUT",
              headers: { "Content-Type": "application/json" },
              body: JSON.stringify({
                name: current.name,
                description: current.description || "",
                template_id: current.template_id,
                shell: current.shell,
                alt_names: current.alt_names || [],
                icon_url: current.icon_url || "",
                custom_fields: current.custom_fields || [],
                selected_node_id: current.node_id || "",
                startup_script_id: current.startup_script_id || "",
                depends_on: depIDs,
                stack: current.stack || stackName,
              }),
            });
            if (putRes.status === 401) {
              window.location.href = "/logout";
              return;
            }
            if (!putRes.ok) {
              throw new Error(
                await window.knotErrorMessage(`set the dependencies of "${spaceName}"`, putRes),
              );
            }
          }
        }

        // Pass 3: Apply port forwards
        for (const s of created) {
          if (!s.comp.port_forwards || s.comp.port_forwards.length === 0)
            continue;
          const forwards = [];
          for (const pf of s.comp.port_forwards) {
            const targetID = keyToID[pf.to_space];
            if (!targetID) continue;
            forwards.push({
              local_port: pf.local_port,
              space: targetID,
              remote_port: pf.remote_port,
              persistent: true,
            });
          }
          if (forwards.length > 0) {
            const portRes = await fetch(`/space-io/${s.id}/port/apply`, {
              method: "POST",
              headers: { "Content-Type": "application/json" },
              body: JSON.stringify({ forwards }),
            });
            if (portRes.status === 401) {
              window.location.href = "/logout";
              return;
            }
            if (!portRes.ok) {
              throw new Error(
                await window.knotErrorMessage(`set the port forwards of "${prefix}-${s.key}"`, portRes),
              );
            }
          }
        }

        modal.show = false;
        this.$dispatch("show-alert", {
          msg: `Stack "${stackName}" created with ${created.length} space(s)`,
          type: "success",
        });
      } catch (err) {
        // Cleanup created spaces on failure
        for (const s of created) {
          await fetch(`/api/spaces/${s.id}`, { method: "DELETE" }).catch(
            () => {},
          );
        }
        modal.error = err.message;
      } finally {
        modal.creating = false;
      }
    },
    getDayOfWeek(day) {
      return ["Su", "Mo", "Tu", "We", "Th", "Fr", "Sa"][day];
    },
    getMaxUptime(maxUptime, maxUptimeUnit) {
      let maxUptimeString = "";
      if (maxUptimeUnit === "minute") {
        maxUptimeString = `${maxUptime} minute${maxUptime > 1 ? "s" : ""}`;
      } else if (maxUptimeUnit === "hour") {
        maxUptimeString = `${maxUptime} hour${maxUptime > 1 ? "s" : ""}`;
      } else if (maxUptimeUnit === "day") {
        maxUptimeString = `${maxUptime} day${maxUptime > 1 ? "s" : ""}`;
      }
      return maxUptimeString;
    },
  };
};
