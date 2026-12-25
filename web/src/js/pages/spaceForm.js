import { validate, sanitize } from "../validators.js";
import { focus } from "../focus.js";
import ace from "ace-builds/src-noconflict/ace";
import "ace-builds/src-noconflict/mode-text";
import "ace-builds/src-noconflict/theme-github";
import "ace-builds/src-noconflict/theme-github_dark";
import "ace-builds/src-noconflict/ext-searchbox";

window.spaceForm = function (
  isEdit,
  spaceId,
  userId,
  preferredShell,
  forUserId,
  forUserUsername,
  templateId,
  canSetSpaceDependencies,
  canSetSpaceStartupScript,
) {
  return {
    // A restricted template's space reaches only the buckets its owner
    // grants it: buckets lists the owner's, each with granted and readOnly.
    bucketPicker: false,
    bucketsError: false,
    buckets: [],
    bucketsLoaded: "",
    spaceOwnerId: "",
    iconList: [],
    scriptList: [],
    dependencyCatalog: [],
    dependencyOptions: [],
    dependencyModal: {
      show: false,
      selectedId: "",
      selectedName: "",
      invalid: false,
    },
    dependencyTargetZone: "",
    canSetSpaceDependencies,
    canSetSpaceStartupScript,
    formData: {
      name: "",
      description: "",
      icon_url: "",
      template_id: templateId,
      shell: preferredShell,
      user_id: forUserId,
      alt_names: [],
      http_ports: {},
      custom_fields: [],
      created_at: "",
      created_at_formatted: "",
      is_deployed: false,
      is_pending: false,
      has_ever_started: false,
      selected_node_id: "",
      startup_script_id: "",
      depends_on: [],
      stack: "",
      stack_prefix: "",
      ip_address: "",
    },
    stackSuggestions: [],
    template_id: templateId,
    templatePorts: [],
    template: {
      custom_fields: [],
      allow_node_migration: false,
    },
    isManual: false,
    isKvmBridged: false,
    isKvm: false,
    ipAddressValid: true,
    loading: true,
    buttonLabelWorking: isEdit ? "Saving..." : "Creating...",
    nameValid: true,
    customFieldValid: [],
    addressValid: true,
    forUsername: forUserUsername,
    volume_size_valid: {},
    volume_size_label: {},
    isEdit,
    spaceId,
    stayOnPage: true,
    altNameValid: [],
    descValid: true,
    startOnCreate: true,
    // Creating a space shows the essentials; the rest is a click away.
    showAllOptions: isEdit,
    // Optional custom fields the template doesn't mark to show wait behind
    // their own toggle on create.
    showOptionalFields: isEdit,
    saving: false,
    quotaStorageLimitShow: false,
    availableNodes: [],
    loadingNodes: false,
    keepNodeSelectionVisible: false,
    // The node the space is on when it is offline or gone: the space may
    // then be moved whatever its template says.
    offlineNode: null,

    canEditNodeSelection() {
      return this.offlineNode !== null || this.canAutoSelectNode();
    },

    canAutoSelectNode() {
      return (
        !this.isManual &&
        // KVM spaces are pinned to their node's disk — the node is chosen at
        // create and never changes.
        !this.isKvm &&
        (
          !this.formData.has_ever_started ||
          (
            this.template.allow_node_migration &&
            !this.formData.is_deployed &&
            !this.formData.is_pending
          )
        )
      );
    },

    assignedNodeUnavailable() {
      return (
        this.formData.selected_node_id !== "" &&
        !this.availableNodes.some(
          (node) => node.node_id === this.formData.selected_node_id,
        )
      );
    },

    showNodeSelection() {
      if (!this.canEditNodeSelection()) {
        return false;
      }

      if (!this.isEdit) {
        return this.availableNodes.length > 1;
      }

      return (
        this.keepNodeSelectionVisible ||
        this.availableNodes.length > 1 ||
        this.assignedNodeUnavailable()
      );
    },

    async loadDependencyOptions(ownerId) {
      if (!ownerId) {
        this.dependencyCatalog = [];
        this.dependencyOptions = [];
        this.stackSuggestions = [];
        return;
      }

      const response = await fetch(
        `/api/spaces?user_id=${encodeURIComponent(ownerId)}`,
        {
          headers: {
            "Content-Type": "application/json",
          },
        },
      );

      if (response.status !== 200) {
        this.dependencyCatalog = [];
        this.dependencyOptions = [];
        this.stackSuggestions = [];
        return;
      }

      const data = await response.json();

      // Stack suggestions are the owner's existing stack names and are for
      // everyone; only the dependency picker is permission-gated.
      const stackSet = new Set();
      for (const space of data.spaces || []) {
        if (space.stack && space.stack.trim()) {
          stackSet.add(space.stack.trim());
        }
      }
      this.stackSuggestions = [...stackSet].sort();
      this.$dispatch("refresh-stack-autocompleter");

      if (!this.canSetSpaceDependencies) {
        this.dependencyCatalog = [];
        this.dependencyOptions = [];
        return;
      }

      this.dependencyCatalog = (data.spaces || [])
        .filter((space) => space.user_id === ownerId && space.space_id !== spaceId)
        .map((space) => ({
          id: space.space_id,
          name: space.name,
          description: space.description || "",
          is_deployed: space.is_deployed,
          zone: space.zone || "",
          is_remote: space.is_remote,
        }));
      this.refreshDependencyOptions();
    },

    dependencyDescription(option) {
      return option.description
        ? `${option.description} (${option.is_deployed ? "running" : "stopped"})`
        : option.is_deployed
          ? "Running"
          : "Stopped";
    },

    isDependencyInZone(option) {
      if (this.isEdit && this.dependencyTargetZone !== "") {
        return option.zone === this.dependencyTargetZone;
      }
      return !option.is_remote;
    },

    refreshDependencyOptions() {
      this.dependencyOptions = this.dependencyCatalog.filter(
        (option) =>
          this.isDependencyInZone(option) &&
          !this.formData.depends_on.includes(option.id),
      );
      this.$nextTick(() => {
        this.$dispatch("refresh-space-autocompleter");
      });
    },

    dependencyById(id) {
      return this.dependencyCatalog.find((option) => option.id === id) || null;
    },

    selectedDependencies() {
      return this.formData.depends_on.map((id) => {
        const option = this.dependencyById(id);
        return option || {
          id,
          name: id,
          description: "",
          is_deployed: false,
        };
      });
    },

    openDependencyModal() {
      if (!this.canSetSpaceDependencies) {
        return;
      }
      this.dependencyModal.show = true;
      this.dependencyModal.selectedId = "";
      this.dependencyModal.selectedName = "";
      this.dependencyModal.invalid = false;
      this.refreshDependencyOptions();
    },

    closeDependencyModal() {
      this.dependencyModal.show = false;
      this.dependencyModal.selectedId = "";
      this.dependencyModal.selectedName = "";
      this.dependencyModal.invalid = false;
    },

    addDependency() {
      if (!this.dependencyModal.selectedId) {
        this.dependencyModal.invalid = true;
        return;
      }

      if (!this.formData.depends_on.includes(this.dependencyModal.selectedId)) {
        this.formData.depends_on.push(this.dependencyModal.selectedId);
      }

      this.closeDependencyModal();
      this.refreshDependencyOptions();
    },

    removeDependency(id) {
      this.formData.depends_on = this.formData.depends_on.filter(
        (dependencyId) => dependencyId !== id,
      );
      this.refreshDependencyOptions();
    },

    openRemoveDependencyConfirm(dependency) {
      if (!this.canSetSpaceDependencies) {
        return;
      }
      window.knotConfirm({
        danger: true,
        icon: 'stop',
        title: 'Remove Dependency',
        message: 'Are you sure you want to remove the dependency {name}?',
        name: dependency.name,
        detail: 'This space will no longer require it to be running before start.',
        confirmLabel: 'Remove Dependency',
        cancelLabel: 'Keep Dependency',
      }).then((ok) => ok && dependency.id && this.removeDependency(dependency.id));
    },

    formatCreatedAt() {
      return this.formData.created_at_formatted || "";
    },

    formatNodeLabel(node) {
      return `${node.hostname} (${node.running_spaces} running / ${node.total_spaces} total)`;
    },

    async initData() {
      focus.Element('input[name="name"]');

      // Ensure availableNodes is always an array to prevent Alpine errors
      this.availableNodes = this.availableNodes || [];

      const iconsResponse = await fetch("/api/icons", {
        headers: {
          "Content-Type": "application/json",
        },
      });
      if (iconsResponse.status === 200) {
        const icons = await iconsResponse.json();
        this.iconList.push(...icons);
      }

      // Fetch user's own scripts for the autocompleter
      const scriptsResponse = await fetch(`/api/scripts?user_id=${userId}`, {
        headers: {
          "Content-Type": "application/json",
        },
      });
      if (scriptsResponse.status === 200) {
        const scripts = await scriptsResponse.json();
        this.scriptList = scripts.scripts.filter(
          (s) => s.script_type === "script" && s.active,
        );
      }

      if (isEdit) {
        const spaceResponse = await fetch(`/api/spaces/${spaceId}`, {
          headers: {
            "Content-Type": "application/json",
          },
        });

        if (spaceResponse.status !== 200) {
          window.location.href = "/spaces";
        } else {
          const space = await spaceResponse.json();

          this.formData.name = space.name;
          this.spaceOwnerId = space.user_id;
          this.formData.description = space.description;
          this.formData.template_id = this.template_id = space.template_id;
          this.formData.shell = space.shell;
          this.formData.icon_url = space.icon_url;
          this.formData.custom_fields = space.custom_fields;
          this.formData.created_at = space.created_at;
          this.formData.created_at_formatted = space.created_at_formatted;
          this.formData.is_deployed = space.is_deployed;
          this.formData.is_pending = space.is_pending;
          this.formData.has_ever_started = space.has_ever_started;
          this.formData.selected_node_id = space.node_id || "";
          if (space.node_offline) {
            this.offlineNode = { id: space.node_id, name: space.node_hostname === "Offline Remote Node" ? space.node_hostname : space.node_hostname + " (offline)" };
          }
          this.formData.startup_script_id = space.startup_script_id || "";
          this.formData.depends_on = space.depends_on || [];
          this.dependencyTargetZone = space.zone || "";
          this.formData.stack = space.stack || "";
          this.formData.stack_prefix = space.stack_prefix || "";
          this.formData.ip_address = space.ip_address || "";
          this.formData.http_ports = space.http_ports || {};
          this._pendingAltNames = space.alt_names || [];
          await this.loadDependencyOptions(this.formData.user_id || userId);
        }
      } else {
        this.dependencyTargetZone = "";
        await this.loadDependencyOptions(this.formData.user_id || userId);
      }

      const templatesResponse = await fetch(
        "/api/templates/" + (isEdit ? this.formData.template_id : templateId),
        {
          headers: {
            "Content-Type": "application/json",
          },
        },
      );
      if (templatesResponse.status === 200) {
        this.template = await templatesResponse.json();
        // Heal the pre-rename "password" type so masked fields stored by
        // older templates still render as password inputs.
        if (Array.isArray(this.template.custom_fields)) {
          this.template.custom_fields = this.template.custom_fields.map((f) =>
            f.type === "password" ? { ...f, type: "masked" } : f,
          );
        }
        this.templatePorts = this.template.ports || [];
      } else {
        // Set a default template to prevent null reference errors
        this.template = {
          platform: "manual",
          custom_fields: [],
          allow_node_migration: false,
        };
        this.templatePorts = [];
      }

      // Now that templatePorts are loaded, set the alt names
      const altSource = isEdit ? this._pendingAltNames : null;
      if (altSource) {
        const firstPort = (this.templatePorts.length > 0) ? this.templatePorts[0].port : 0;
        this.formData.alt_names = altSource.map(a => {
          const entry = typeof a === 'string' ? { name: a, port: firstPort } : a;
          if (!entry.port) entry.port = firstPort;
          return entry;
        });
        this.altNameValid = [];
        for (let i = 0; i < this.formData.alt_names.length; i++) {
          this.altNameValid.push(true);
        }
        this._pendingAltNames = null;
      }

      // Initialize custom fields array immediately to prevent Alpine errors
      if (
        this.template.custom_fields &&
        this.template.custom_fields.length > 0
      ) {
        // Stored values win, even empty ones — a field the user cleared is
        // an intentional blank and must not re-grow its default. Fields the
        // space has no entry for (and fresh creates) start from the
        // template default.
        const existingFields = isEdit ? this.formData.custom_fields : [];
        this.formData.custom_fields = this.template.custom_fields.map(
          (field) => {
            const existing = existingFields.find(
              (f) => f.name === field.name,
            );
            return {
              name: field.name,
              value:
                existing !== undefined
                  ? existing.value || ""
                  : field.default || "",
            };
          },
        );
        this.customFieldValid = this.template.custom_fields.map(() => true);
      } else {
        this.formData.custom_fields = [];
        this.customFieldValid = [];
      }

      await this.loadBuckets();

      // Get if the template is manual
      this.isManual = this.template
        ? this.template.platform === "manual"
        : false;
      this.isKvm = !!this.template && this.template.platform === "kvm";
      // Bridged KVM templates take an IP; NAT ones DHCP and restricted ones
      // have no NIC — no IP to pick.
      this.isKvmBridged =
        !!this.template &&
        this.template.platform === "kvm" &&
        !["nat", "none"].includes(this.template.kvm_network_mode || "");
      this.startOnCreate = !this.isManual;

      if (!isEdit) {
        this.formData.icon_url = this.template.icon_url;
        if (!this.formData.name) {
          this.formData.name = this.suggestName(this.template.name);
        }
      }

      // Fetch available nodes for local container templates
      if (
        this.template &&
        this.template.platform !== "manual" &&
        this.template.platform !== "nomad"
      ) {
        this.loadingNodes = true;
        const nodesResponse = await fetch(
          "/api/templates/" + this.formData.template_id + "/nodes",
          {
            headers: {
              "Content-Type": "application/json",
            },
          },
        );
        if (nodesResponse.status === 200) {
          const nodes = await nodesResponse.json();
          this.availableNodes = nodes || [];
          if (
            this.isEdit &&
            this.canEditNodeSelection() &&
            (
              this.template.allow_node_migration ||
              this.availableNodes.length > 1 ||
              this.assignedNodeUnavailable()
            )
          ) {
            this.keepNodeSelectionVisible = true;
          }
          if (!this.formData.selected_node_id && this.availableNodes.length === 1) {
            this.formData.selected_node_id = this.availableNodes[0].node_id;
          }
        } else {
          // Ensure availableNodes is an empty array on error
          this.availableNodes = [];
        }
        this.loadingNodes = false;
      }

      let darkMode = this.darkMode;
      if (darkMode == null) darkMode = true;

      const editorDesc = ace.edit("description");
      this.descriptionEditor = editorDesc;
      editorDesc.session.setValue(this.formData.description);
      editorDesc.session.on("change", () => {
        this.formData.description = editorDesc.getValue();
      });
      editorDesc.setTheme(
        darkMode ? "ace/theme/github_dark" : "ace/theme/github",
      );
      editorDesc.session.setMode("ace/mode/text");
      editorDesc.setOptions({
        printMargin: false,
        newLineMode: "unix",
        tabSize: 2,
        wrap: false,
        vScrollBarAlwaysVisible: true,
        customScrollbar: true,
        useWorker: false,
      });
      // The editor starts hidden behind "More options" on create: lay it
      // out again once it is shown.
      this.$watch("showAllOptions", (shown) => {
        if (shown) this.$nextTick(() => editorDesc.resize());
      });

      this.loading = false;
    },
    // Custom fields shown without opening the optional fields toggle:
    // required ones and the optional ones the template marks to show.
    customFieldPinned(field) {
      return !!(field && (field.required || field.show_on_create));
    },
    customFieldShown(index) {
      const field = this.template && this.template.custom_fields[index];
      return this.showOptionalFields || this.customFieldPinned(field);
    },
    hiddenOptionalFields() {
      const fields = (this.template && this.template.custom_fields) || [];
      return fields.filter((f) => !this.customFieldPinned(f));
    },
    // The order the fields are shown in. Editing keeps the template's order;
    // creating puts the always-shown fields first (each group in template
    // order), so the optional fields open below their toggle.
    customFieldOrder() {
      const fields = (this.template && this.template.custom_fields) || [];
      const all = fields.map((_, i) => i);
      if (isEdit || !this.hiddenOptionalFields().length) return all;
      return all.filter((i) => this.customFieldPinned(fields[i]))
        .concat(all.filter((i) => !this.customFieldPinned(fields[i])));
    },
    // Index of the field the toggle follows: the last always-shown field,
    // -1 to put it first, or null when there is no toggle.
    customFieldToggleAfter() {
      if (isEdit || !this.hiddenOptionalFields().length) return null;
      const fields = this.template.custom_fields;
      const pinned = fields.map((_, i) => i).filter((i) => this.customFieldPinned(fields[i]));
      return pinned.length ? pinned[pinned.length - 1] : -1;
    },
    optionalFieldsLabel() {
      const n = this.hiddenOptionalFields().length;
      return this.showOptionalFields ? "Show fewer fields" : "Show " + n + " more field" + (n === 1 ? "" : "s");
    },
    toggleOptionalFields() {
      this.showOptionalFields = !this.showOptionalFields;
      // Code editors created while hidden need laying out once shown.
      if (this.showOptionalFields) {
        this.$nextTick(() => {
          this.$root.querySelectorAll(".ace_editor").forEach((el) => el.env && el.env.editor && el.env.editor.resize());
        });
      }
    },
    // suggestName offers a valid space name from the template's, made unique
    // among the owner's spaces (known on the spaces page) with -2, -3, ...
    suggestName(templateName) {
      let base = String(templateName || "")
        .toLowerCase()
        .replace(/[^a-z0-9]+/g, "-")
        .replace(/^-+|-+$/g, "");
      if (!/^[a-z]/.test(base)) base = "space" + (base ? "-" + base : "");
      base = base.slice(0, 58).replace(/-+$/, "");
      if (base.length < 2) base = "space";
      const owner = this.formData.user_id || userId;
      const taken = new Set(
        (Array.isArray(this.spaces) ? this.spaces : [])
          .filter((s) => !owner || !s.user_id || s.user_id === owner)
          .map((s) => String(s.name).toLowerCase()),
      );
      let name = base;
      for (let n = 2; taken.has(name); n++) name = base + "-" + n;
      return name;
    },
    addAltName() {
      this.altNameValid.push(true);
      const firstPort = (this.templatePorts && this.templatePorts.length > 0) ? this.templatePorts[0].port : 0;
      this.formData.alt_names.push({ name: "", port: firstPort });
    },
    removeAltName(index) {
      this.formData.alt_names.splice(index, 1);
      this.altNameValid.splice(index, 1);
    },
    checkName() {
      this.nameValid = validate.name(this.formData.name);
      return this.nameValid;
    },
    sanitizeName(value) {
      return sanitize.name(value);
    },
    checkAltName(index) {
      if (index >= 0 && index < this.formData.alt_names.length) {
        let isValid =
          validate.name(this.formData.alt_names[index].name) &&
          this.formData.alt_names[index].name !== this.formData.name;

        // If valid then check for duplicate extra name
        if (isValid) {
          for (let i = 0; i < this.formData.alt_names.length; i++) {
            if (
              i !== index &&
              this.formData.alt_names[i].name === this.formData.alt_names[index].name
            ) {
              isValid = false;
              break;
            }
          }
        }

        this.altNameValid[index] = isValid;
        return isValid;
      } else {
        return false;
      }
    },
    checkDesc() {
      this.descValid = this.formData.description.length <= 1024;
      return this.descValid;
    },

    // KVM spaces need an IPv4 address from the template's configured range;
    // this is a shape check only — the server validates range and
    // uniqueness. Required at create; on edit a blank stays valid (the
    // space simply can't start until an IP is set) but a typed value must
    // look like an IPv4 address.
    checkIPAddress() {
      if (!this.isKvmBridged) {
        this.ipAddressValid = true;
        return true;
      }
      const ip = this.formData.ip_address.trim();
      if (ip === "") {
        this.ipAddressValid = isEdit ? true : false;
        return this.ipAddressValid;
      }
      this.ipAddressValid = /^(\d{1,3}\.){3}\d{1,3}$/.test(ip);
      return this.ipAddressValid;
    },

    // Custom fields validate like Space Name: live per field (debounced
    // keyup on the field's own input) plus once more on submit. Required
    // fields cannot be blank; select / autocomplete fields also only accept
    // option values (or blank when not required) — manual lists are checked
    // here, handler-backed fields only ever store picked keys (the API
    // validates both).
    customFieldIsValid(index) {
      const field = this.template && this.template.custom_fields[index];
      if (!field || field.type === "bool") return true;
      const value = String((this.formData.custom_fields[index] || {}).value ?? "");
      if (field.required && value.trim() === "") return false;
      if ((field.type === "select" || field.type === "autocomplete") && value.trim() !== "" && Array.isArray(field.options) && field.options.length) {
        return field.options.includes(value);
      }
      return true;
    },

    checkCustomField(index) {
      if (index >= 0 && index < this.customFieldValid.length) {
        this.customFieldValid[index] = this.customFieldIsValid(index);
      }
    },

    checkCustomFields() {
      const fields = this.template ? this.template.custom_fields : [];
      this.customFieldValid = fields.map((field, index) =>
        this.customFieldIsValid(index),
      );
      return this.customFieldValid.every(Boolean);
    },
    // loadBuckets offers the owner's buckets for a restricted template's
    // space, ticked as the space is granted them.
    async loadBuckets() {
      this.bucketPicker = false;
      this.bucketsError = false;
      const own = (isEdit ? this.spaceOwnerId : this.formData.user_id || userId) === userId;
      if (!this.template.restricted || !own) return;
      // A failed load shows an error, not an empty picker that a save would
      // then use to overwrite the real grants.
      try {
        const response = await fetch("/api/files/buckets", { headers: { "Content-Type": "application/json" } });
        if (response.status !== 200) throw new Error("buckets");
        let granted = [];
        if (isEdit) {
          const res = await fetch(`/api/spaces/${spaceId}/restrictions`, { headers: { "Content-Type": "application/json" } });
          if (res.status !== 200) throw new Error("restrictions");
          granted = (await res.json()).buckets || [];
        }
        this.buckets = ((await response.json()).buckets || [])
          .filter((b) => b.owner_id === userId)
          .map((b) => {
            const g = granted.find((x) => x.name === b.name || x.name === b.display_name);
            return { name: b.name, display: b.display_name, granted: !!g, readOnly: !!(g && g.read_only) };
          });
        this.bucketsLoaded = this.bucketGrants();
        this.bucketPicker = true;
      } catch (error) {
        this.bucketsError = true;
      }
    },
    bucketGrants() {
      return JSON.stringify(this.buckets.filter((b) => b.granted).map((b) => ({ name: b.name, read_only: b.readOnly })));
    },
    // saveBuckets sets the space's bucket list when it changed, and returns
    // false when that failed.
    async saveBuckets(id) {
      const grants = this.bucketGrants();
      if (!this.bucketPicker || grants === this.bucketsLoaded) return true;
      try {
        const response = await fetch(`/api/spaces/${id}/restrict`, {
          method: "POST",
          headers: { "Content-Type": "application/json" },
          body: JSON.stringify({ set_buckets: true, buckets: JSON.parse(grants) }),
        });
        if (response.status !== 200) {
          window.knotError("set the space's buckets", response);
          return false;
        }
      } catch (error) {
        window.knotError("set the space's buckets", error);
        return false;
      }
      this.bucketsLoaded = grants;
      return true;
    },
    submitData() {
      let err = false;
      const self = this;

      self.saving = true;
      self.stayOnPage = false;
      err = !this.checkName() || err;
      err = !this.checkDesc() || err;
      err = !this.checkCustomFields() || err;
      err = !this.checkIPAddress() || err;

      // Remove the blank alt names
      for (let i = this.formData.alt_names.length - 1; i >= 0; i--) {
        if (this.formData.alt_names[i].name === "") {
          this.formData.alt_names.splice(i, 1);
          this.altNameValid.splice(i, 1);
        }
      }

      // Check the alt names
      for (let i = 0; i < this.formData.alt_names.length; i++) {
        err = !this.checkAltName(i) || err;
      }

      if (err) {
        self.saving = false;
        // A problem in a field behind a toggle must be seen to be fixed.
        if (!this.descValid || this.altNameValid.includes(false)) {
          this.showAllOptions = true;
        }
        if (this.customFieldValid.some((ok, i) => !ok && !this.customFieldShown(i))) {
          this.showOptionalFields = true;
        }
        // Focus once a toggle that just opened has rendered its fields.
        this.$nextTick(() => focus.firstInvalid(this.$root));
        window.knotToast("Some fields need attention.", "error");
        return;
      }

      this.loading = true;

      fetch(self.isEdit ? `/api/spaces/${self.spaceId}` : "/api/spaces", {
        method: self.isEdit ? "PUT" : "POST",
        headers: {
          "Content-Type": "application/json",
        },
        // A new space's buckets go with the create, so it is never made
        // without them; an edit sets them afterwards.
        body: JSON.stringify(
          self.isEdit || !self.bucketPicker ? this.formData : { ...this.formData, buckets: JSON.parse(this.bucketGrants()) },
        ),
      })
        .then(async (response) => {
          if (response.status === 200) {
            if (!(await self.saveBuckets(self.spaceId))) return;
            self.$dispatch("show-alert", {
              msg: "Space updated",
              type: "success",
            });
            self.$dispatch("close-space-form");
          } else if (response.status === 201) {
            response.json().then((data) => {
              self.$dispatch("space-created", { space_id: data.space_id });
              self.$dispatch("close-space-form");

              // If start on create
              if (this.startOnCreate) {
                fetch(`/api/spaces/${data.space_id}/start`, {
                  method: "POST",
                  headers: {
                    "Content-Type": "application/json",
                  },
                })
                  .then((response2) => {
                    if (response2.status === 200) {
                      window.dispatchEvent(
                        new CustomEvent("show-alert", {
                          detail: { msg: "Space started", type: "success" },
                        }),
                      );
                    } else {
                      window.knotError("start the new space", response2);
                    }
                  })
                  .catch((error) => {
                    window.knotError("start the new space", error);
                  });
              }
            });
          } else if (response.status === 507) {
            self.quotaStorageLimitShow = true;
          } else {
            window.knotError(self.isEdit ? "save the space" : "create the space", response);
          }
        })
        .catch((error) => {
          window.knotError(self.isEdit ? "save the space" : "create the space", error);
        })
        .finally(() => {
          this.loading = false;
        });

      self.saving = false;
    },
  };
};
