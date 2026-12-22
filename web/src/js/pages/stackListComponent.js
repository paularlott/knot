import Alpine from "alpinejs";
import { sortable } from "../components/sortable.js";

window.stackListComponent = function (userId, zone, permissionManageStackDefinitions, permissionManageOwnStackDefinitions, isLeafNode, permissionUseStackDefinitions) {
  const defaultShowMyDefs = permissionManageOwnStackDefinitions || false;
  const defaultShowGlobalDefs = permissionManageStackDefinitions || permissionUseStackDefinitions || false;

  return {
    // Spread in the builder functionality from the separate module
    ...window.stackDefinitionBuilder(),

    ...sortable("stack-templates", {
      name: (d) => d.name,
      owner: (d) => (d.user_id ? "User" : "Global"),
      status: (d) => (d.active ? 0 : 1),
      spaces: { value: (d) => (d.spaces || []).length, dir: "desc" },
    }),

    loading: true,
    definitions: [],
    showMyDefs: Alpine.$persist(defaultShowMyDefs)
      .as("stack-show-my-defs")
      .using(sessionStorage),
    showGlobalDefs: Alpine.$persist(defaultShowGlobalDefs)
      .as("stack-show-global-defs")
      .using(sessionStorage),
    showAllZones: Alpine.$persist(false)
      .as("stack-show-all-zones")
      .using(sessionStorage),
    showInactive: Alpine.$persist(false)
      .as("stack-show-inactive")
      .using(sessionStorage),
    searchTerm: Alpine.$persist("")
      .as("stack-search-term")
      .using(sessionStorage),

    // Modals (existing)
    confirmDeleteDef(d) {
      window.knotConfirm({
        danger: true,
        message: 'Are you sure you want to delete the stack template {name}?',
        name: d.name,
        confirmLabel: 'Delete Stack Template',
        cancelLabel: 'Keep Stack Template',
      }).then((ok) => ok && this.deleteDefinition(d.stack_definition_id));
    },
    createStackModal: { show: false, def: null, prefix: "", name: "", error: "", creating: false },

    // Context
    currentUserId: userId || "",
    currentZone: zone || "",
    permissionManageStackDefinitions: permissionManageStackDefinitions || false,
    permissionManageOwnStackDefinitions: permissionManageOwnStackDefinitions || false,
    isLeafNode: isLeafNode || false,
    permissionUseStackDefinitions: permissionUseStackDefinitions || false,
    canAccessOwn: permissionManageOwnStackDefinitions || false,
    canAccessGlobal: permissionManageStackDefinitions || permissionUseStackDefinitions || false,

    async init() {
      await this.getDefinitions();

      const editId = new URLSearchParams(location.search).get('edit');
      if (editId) {
        const u = new URL(location.href);
        u.searchParams.delete('edit');
        history.replaceState(null, '', u.toString());
        this.editDefinition(editId);
      }

      if (window.sseClient) {
        window.sseClient.subscribe("stack-definitions:changed", (payload) => {
          if (payload?.id) this.getDefinitions(payload.id);
        });

        window.sseClient.subscribe("stack-definitions:deleted", (payload) => {
          this.definitions = this.definitions.filter(
            (d) => d.stack_definition_id !== payload?.id,
          );
          this.applyFilters();
        });

        window.sseClient.subscribe("reconnected", () => {
          this.getDefinitions();
        });
      }

      // Unsaved changes guard
      window.addEventListener('beforeunload', (e) => {
        if (this.editor.active && this.editor.dirty) {
          e.preventDefault();
          e.returnValue = '';
        }
      });
    },

    async getDefinitions(defId) {
      const url = defId
        ? `/api/stack-definitions/${defId}`
        : `/api/stack-definitions?all_zones=${this.showAllZones}&include_inactive=${this.showInactive}`;

      const groupsResponse = await fetch("/api/groups");
      const groupsData =
        groupsResponse.status === 200
          ? await groupsResponse.json()
          : { groups: [] };
      const groupsMap = {};
      groupsData.groups.forEach((g) => (groupsMap[g.group_id] = g.name));

      await fetch(url, {
        headers: { "Content-Type": "application/json" },
      })
        .then((response) => {
          if (response.status === 200) {
            response.json().then((data) => {
              const list = (defId ? [data] : data.stack_definitions || []).filter(
                (def) => (!def.user_id ? this.canAccessGlobal : this.canAccessOwn),
              );
              list.forEach((def) => {
                def.group_names = (def.groups || []).map(
                  (gid) => groupsMap[gid] || gid,
                );
                def.icon_url_exists = this.imageExists(def.icon_url);
                const index = this.definitions.findIndex(
                  (d) => d.stack_definition_id === def.stack_definition_id,
                );
                if (index >= 0) {
                  this.definitions[index] = def;
                } else {
                  this.definitions.push(def);
                }
              });

              this.definitions.sort((a, b) => a.name.localeCompare(b.name));
              this.applyFilters();
              this.loading = false;
            });
          } else if (response.status === 401) {
            window.location.href = "/logout";
          }
        })
        .catch(() => {});

      // Fetch user definitions
      if (this.canAccessOwn && this.currentUserId && !defId) {
        await fetch(
          `/api/stack-definitions?user_id=${this.currentUserId}&all_zones=${this.showAllZones}&include_inactive=${this.showInactive}`,
          { headers: { "Content-Type": "application/json" } },
        )
          .then((response) => {
            if (response.status === 200) {
              response.json().then((data) => {
                const list = data.stack_definitions || [];
                list.forEach((def) => {
                  def.group_names = (def.groups || []).map(
                    (gid) => groupsMap[gid] || gid,
                  );
                  def.icon_url_exists = this.imageExists(def.icon_url);
                  const index = this.definitions.findIndex(
                    (d) => d.stack_definition_id === def.stack_definition_id,
                  );
                  if (index >= 0) {
                    this.definitions[index] = def;
                  } else {
                    this.definitions.push(def);
                  }
                });
                this.definitions.sort((a, b) => a.name.localeCompare(b.name));
                this.applyFilters();
              });
            }
            this.loading = false;
          })
          .catch(() => {
            this.loading = false;
          });
      } else {
        this.loading = false;
      }
    },

    canUseDef(def) {
      if (!def.active) return false;
      if (def.user_id && def.user_id === this.currentUserId) return this.permissionManageOwnStackDefinitions;
      return this.permissionUseStackDefinitions;
    },

    async imageExists(url) {
      if (!url || !url.length) {
        return false;
      }
      try {
        const response = await fetch(url, { method: 'HEAD' });
        return response.ok;
      } catch {
        return false;
      }
    },

    canDeleteDef(def) {
      if (this.isLeafNode) return !def.is_managed && !!def.user_id && def.user_id === this.currentUserId;
      if (def.user_id && def.user_id === this.currentUserId) return true;
      if (!def.user_id) return this.permissionManageStackDefinitions;
      return false;
    },

    openCreateStack(def) {
      this.createStackModal = {
        show: true,
        def: def,
        prefix: "",
        name: "",
        error: "",
        creating: false,
      };
    },

    async createStackFromDef() {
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
      const needsIP = [];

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
            throw new Error(
              await window.knotErrorMessage(`create the space "${spaceName}"`, res),
            );
          }

          const data = await res.json();
          created.push({ key: comp.name, id: data.space_id, comp });
          // KVM spaces created without an IP: they exist but can't start
          // until one is set via the space's edit form.
          if (data.requires_ip) {
            needsIP.push(spaceName);
          }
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
        if (needsIP.length > 0) {
          this.$dispatch("show-alert", {
            msg: `Stack "${stackName}" created with ${created.length} space(s), but ${needsIP.length} virtual machine(s) still need an IP address — edit ${needsIP.join(", ")} to set one from the template's network range before starting them.`,
            type: "warning",
          });
        } else {
          this.$dispatch("show-alert", {
            msg: `Stack "${stackName}" created with ${created.length} space(s)`,
            type: "success",
          });
        }
      } catch (err) {
        // Cleanup created spaces on failure
        for (const s of created) {
          await fetch(`/api/spaces/${s.id}`, { method: "DELETE" }).catch(
            () => {},
          );
        }
        modal.error = err instanceof TypeError
          ? await window.knotErrorMessage("create the stack", err)
          : err.message;
      } finally {
        modal.creating = false;
      }
    },

    async deleteDefinition(defId) {
      await fetch(`/api/stack-definitions/${defId}`, {
        method: "DELETE",
        headers: { "Content-Type": "application/json" },
      })
        .then((response) => {
          if (response.status === 200) {
            this.$dispatch("show-alert", {
              msg: "Stack template deleted",
              type: "success",
            });
          } else if (response.status === 401) {
            window.location.href = "/logout";
          } else {
            window.knotError("delete the stack template", response);
          }
        })
        .catch((err) => window.knotError("delete the stack template", err));
      this.getDefinitions();
    },

    showAllZonesChanged() {
      this.getDefinitions();
    },

    showInactiveChanged() {
      this.getDefinitions();
    },

    filterChanged() {
      this.$nextTick(() => this.applyFilters());
    },

    searchChanged() {
      this.applyFilters();
    },

    filtersActive() {
      return (this.canAccessOwn && !this.showMyDefs) || (this.canAccessGlobal && !this.showGlobalDefs) || this.showAllZones || this.showInactive;
    },

    clearFilters() {
      const reload = this.showAllZones || this.showInactive;
      this.searchTerm = "";
      this.showMyDefs = true;
      this.showGlobalDefs = true;
      this.showAllZones = false;
      this.showInactive = false;
      if (reload) this.showAllZonesChanged();
      else this.applyFilters();
      document.getElementById("search")?.focus();
    },

    applyFilters() {
      const term = this.searchTerm.toLowerCase();
      this.definitions.forEach((d) => {
        let showRow = true;

        if (!d.active && !this.showInactive) showRow = false;

        const isGlobal = !d.user_id;
        const isMine = d.user_id === this.currentUserId;
        const matchesFilter =
          (isGlobal && this.canAccessGlobal && this.showGlobalDefs) ||
          (isMine && this.canAccessOwn && this.showMyDefs);
        if (!matchesFilter) showRow = false;

        if (!this.showAllZones && this.currentZone) {
          const zones = d.zones || [];
          if (zones.length > 0 && !zones.includes(this.currentZone))
            showRow = false;
        }

        if (term.length > 0) {
          const haystack = (
            d.name +
            " " +
            d.description +
            " " +
            (d.group_names || []).join(" ")
          ).toLowerCase();
          if (!haystack.includes(term)) showRow = false;
        }

        d.searchHide = !showRow;
      });
    },
  };
};
