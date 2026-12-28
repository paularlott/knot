import { sortable } from '../components/sortable.js';
window.clusterInfoComponent = function(canForgetServers) {
  return {
    ...sortable('cluster-info', {
      name: (n) => (n.metadata && n.metadata.hostname) || n.id,
      state: (n) => (n.leader ? 'Alive 0' : `${n.state} 1`), // a zone's leader just before the others alive
      zone: (n) => n.metadata && n.metadata.zone,
      spaces: { value: (n) => Number((n.metadata && n.metadata.running_spaces) || 0), dir: 'desc' },
    }),
    loading: true,
    nodes: [],

    nameOf(node) {
      const hostname = node.metadata && node.metadata.hostname;
      return hostname && hostname !== 'unknown' ? hostname : node.id.substring(0, 8);
    },

    // The server checks both as well.
    mayForget(node) {
      return !!canForgetServers && node.state === 'Dead';
    },

    spacesLeft(node) {
      const count = Number((node.metadata && node.metadata.allocated_spaces) || 0);
      if (count === 0) return 'No spaces are left on it. Volumes that are on it stay there.';
      return count === 1
        ? '1 space is still on it. Forgetting the server doesn\'t move it: edit it to choose another server, where it starts without what was on its volumes.'
        : `${count} spaces are still on it. Forgetting the server doesn't move them: edit each one to choose another server, where it starts without what was on its volumes.`;
    },

    confirmForget(node) {
      window.knotConfirm({
        danger: true,
        icon: 'warning',
        title: 'Forget Server',
        message: 'Is {name} gone for good?',
        name: this.nameOf(node),
        detail: [
          'The other servers stop counting it, so spaces no longer have to wait for it when one of them restarts. That takes about six minutes from now, so don\'t restart a server before then.',
          'Don\'t do this if it is only restarting, is cut off but still runs, or will be back: a space could then run twice.',
          this.spacesLeft(node),
        ],
        confirmLabel: 'Forget Server',
        cancelLabel: 'Keep Server',
      }).then((ok) => ok && this.forget(node));
    },

    async forget(node) {
      await fetch(`/api/cluster-info/${node.id}`, {
        method: 'DELETE',
        headers: {
          'Content-Type': 'application/json'
        }
      }).then((response) => {
        if (response.status === 200) {
          this.$dispatch('show-alert', { msg: 'Server forgotten', type: 'success' });
        } else if (response.status === 401) {
          window.location.href = '/logout';
        } else {
          window.knotError('forget the server', response);
        }
      }).catch((err) => {
        // Don't logout on network errors - Safari closes connections aggressively
        window.knotError('forget the server', err);
      });
      await this.getClusterInfo();
    },

    // Only a server that is alive leads.
    stateText(node) {
      return node.leader ? 'Master' : node.state;
    },

    // What to say of the zones with a server alive and no leader, or ''. A
    // server that isn't in a cluster has the state 'alive', in lower case.
    leaderless(nodes) {
      const zoneOf = (n) => (n.metadata && n.metadata.zone) || '';
      const led = new Set(nodes.filter((n) => n.leader).map(zoneOf));
      const zones = [...new Set(nodes.filter((n) => n.state === 'Alive').map(zoneOf))].filter((z) => z && !led.has(z)).sort();
      if (zones.length === 0) return '';
      return zones.length === 1
        ? `Zone ${zones[0]} has no leader: its running spaces carry on, but none can be started until it has one.`
        : `Zones ${zones.join(', ')} have no leader: their running spaces carry on, but none can be started until they have one.`;
    },

    async init() {
      await this.getClusterInfo();

      // Start a timer to look for updates (skipped while live updates are
      // paused from the header).
      setInterval(async () => {
        if (window.knotLive && window.knotLive.paused) return;
        await this.getClusterInfo();
      }, 2000);
    },

    async getClusterInfo() {
      await fetch('/api/cluster-info', {
        headers: {
          'Content-Type': 'application/json'
        }
      }).then((response) => {
        if (response.status === 200) {
          response.json().then((nodes) => {
            this.nodes = nodes;
            this.loading = false;
          });
        } else if (response.status === 401) {
          window.location.href = '/logout';
        }
      }).catch(() => {
        // Don't logout on network errors - Safari closes connections aggressively
      });
    }
  };
}
