import { sortable } from '../components/sortable.js';
window.clusterInfoComponent = function() {
  return {
    ...sortable('cluster-info', {
      name: (n) => (n.metadata && n.metadata.hostname) || n.id,
      state: (n) => (n.leader ? 'Alive 0' : `${n.state} 1`), // a zone's leader just before the others alive
      zone: (n) => n.metadata && n.metadata.zone,
      spaces: { value: (n) => Number((n.metadata && n.metadata.running_spaces) || 0), dir: 'desc' },
    }),
    loading: true,
    nodes: [],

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
