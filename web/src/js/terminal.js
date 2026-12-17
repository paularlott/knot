import { Terminal } from '@xterm/xterm';
import { WebLinksAddon } from '@xterm/addon-web-links';
import { FitAddon } from '@xterm/addon-fit';
import { WebglAddon } from '@xterm/addon-webgl';
import { Unicode11Addon } from '@xterm/addon-unicode11';
import { AttachAddon } from '@xterm/addon-attach';

window.initializeTerminal = function(options) {
  const terminalElement = document.getElementById("terminal");
  const terminal = new Terminal({
    allowProposedApi: true,
    cursorBlink: true,
    screenReaderMode: true,
    cols: 128,
    fontSize: options.logView ? 13 : 15,
    fontFamily: 'JetBrains Mono, courier-new, courier, monospace',
    disableStdin: options.logView
  });

  const protocol = (location.protocol === "https:") ? "wss://" : "ws://";
  const path = options.logView
    ? `/logs/${options.spaceId}/stream`
    : options.consoleView
      ? `/proxy/spaces/${options.spaceId}/console`
      : `/proxy/spaces/${options.spaceId}/terminal/${options.shell}`;
  const url = protocol + location.host + path;
  const ws = new WebSocket(url);

  const attachAddon = new AttachAddon(ws);
  const fitAddon = new FitAddon();
  terminal.loadAddon(fitAddon);
  terminal.loadAddon(new WebLinksAddon());
  terminal.loadAddon(new Unicode11Addon());

  terminal.unicode.activeVersion = "11";

  terminal.open(terminalElement);

  let fitScheduled = false;

  function fitTerminal() {
    fitScheduled = false;
    fitAddon.fit();
  }

  function scheduleFit(delay = 0) {
    if (fitScheduled) {
      return;
    }

    fitScheduled = true;
    window.setTimeout(() => {
      window.requestAnimationFrame(fitTerminal);
    }, delay);
  }

  // Draw with WebGL when the browser has it. Without it (no WebGL2, blocked, or the context fails to start) or once the
  // GPU drops the context, the addon is disposed and xterm's built-in DOM renderer takes over, so the terminal keeps
  // working. Loaded after open(): before it, the addon defers its start to open() and a failure would throw from there.
  function useWebgl() {
    let webgl;
    try {
      webgl = new WebglAddon();
      webgl.onContextLoss(() => {
        console.warn('terminal: WebGL context lost, using the DOM renderer');
        dropWebgl(webgl);
      });
      terminal.loadAddon(webgl);
    } catch (e) {
      console.warn('terminal: WebGL unavailable, using the DOM renderer:', e?.message ?? e);
      dropWebgl(webgl);
    }
  }

  function dropWebgl(webgl) {
    try {
      webgl?.dispose();
    } catch (e) { /* already gone */ }
    // The DOM renderer measures cells itself: refit and redraw the whole screen with it.
    scheduleFit();
    terminal.refresh(0, terminal.rows - 1);
  }

  useWebgl();
  scheduleFit();

  // Tracks whether the stream ever received data from a live agent session.
  // The server upgrades the WebSocket before checking for a session, so onopen
  // alone isn't enough — but it only sends data (log history + end-of-history
  // marker) when a session exists. We use that to distinguish "the space
  // terminated" (close the popup) from "the space was never running" (leave it
  // open so the user can refresh once it starts).
  let connected = false;
  ws.addEventListener('message', () => { connected = true; });

  function closePopup() {
    terminal.write('\r\n\n[session ended]\r\n');
    setTimeout(() => {
      try { window.close(); } catch (e) { /* ignore */ }
    }, 300);
  }

  ws.onclose = () => {
    if (options.logView && !connected) {
      // Never connected — the space likely isn't running. Leave the window
      // open so the user can refresh once it starts.
      terminal.write('\r\n\nconnection terminated, refresh to restart\n');
      return;
    }
    if (options.consoleView) {
      // The server writes the reason for a failed console (missing virsh,
      // VM not running, wrong node) into the terminal before closing — keep
      // the window open so it can be read, and let a refresh reconnect.
      terminal.write('\r\n\n[console ended — refresh to reconnect]\r\n');
      return;
    }
    // The space terminated (server closed the WS). Close the popup, whether
    // this is a shell terminal or a log view.
    closePopup();
  };

  ws.onopen = () => {
    terminal.loadAddon(attachAddon);
    terminal._initialized = true;
    terminal.focus();

    terminal.element.addEventListener('keydown', (e) => {
      if (e.key === 'Enter' && e.shiftKey) {
        e.stopImmediatePropagation();
        e.preventDefault();
        if (ws.readyState === WebSocket.OPEN) {
          ws.send(new TextEncoder().encode('\x1b\r'));
        }
      }
    }, true);

    // Do an initial resize or the terminal won't wrap correctly
    setTimeout(() => {
      fitTerminal();

      const send = new TextEncoder().encode(`\x01${JSON.stringify({cols: terminal.cols, rows: terminal.rows})}`);
      ws.send(send);
    }, 1);

    terminal.onResize((event) => {
      const size = JSON.stringify({cols: event.cols, rows: event.rows});
      const send = new TextEncoder().encode(`\x01${size}`);

      ws.send(send);
    });

    terminal.onTitleChange((title) => {
      document.title = title;
    });

    window.addEventListener('resize', () => {
      scheduleFit();
    });
  };

  function updateViewportHeight() {
    if (!window.visualViewport) {
      return;
    }

    const vh = window.visualViewport.height;
    document.documentElement.style.setProperty('--vh', `${vh}px`);
    document.documentElement.style.setProperty('--viewport-offset-top', `${window.visualViewport.offsetTop}px`);

    scheduleFit(100);
  }

  if (window.visualViewport) {
    updateViewportHeight();
    window.visualViewport.addEventListener('resize', updateViewportHeight);
    window.visualViewport.addEventListener('scroll', updateViewportHeight);
  }

  if (document.fonts?.ready) {
    document.fonts.ready.then(() => {
      scheduleFit();
    });
  }

  if (window.ResizeObserver) {
    const resizeObserver = new ResizeObserver(() => {
      scheduleFit();
    });
    resizeObserver.observe(terminalElement);
  }

  return terminal;
}
