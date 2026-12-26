// Browser terminal: a prompt on a cluster with the signed-in user's own rights.

const TERMINAL_CHECK_INTERVAL = 60000;

// "namespace/name" of the clusters this user may open a terminal on. The
// server asks each cluster, and checks again when a terminal is opened.
let terminalClusters = new Set();
let terminalCheck = { at: 0, ready: '' };
let terminalSession = null; // { cluster, term, fit, socket, observer }

// refreshTerminals is called on every cluster update; it only asks the server
// once a minute, or as soon as a cluster becomes reachable.
function refreshTerminals() {
    const ready = currentClustersList.filter(c => c.apiEndpoint && c.kubeconfigReady)
        .map(c => clusterKey(c.name, c.namespace)).sort().join(' ');
    if (ready === terminalCheck.ready && Date.now() - terminalCheck.at < TERMINAL_CHECK_INTERVAL) return;
    terminalCheck = { at: Date.now(), ready };
    fetch('/api/terminals', { credentials: 'include' })
        .then(response => response.ok ? response.json() : Promise.reject(new Error(`HTTP ${response.status}`)))
        .then(data => {
            const next = new Set(data.clusters || []);
            const changed = next.size !== terminalClusters.size || [...next].some(k => !terminalClusters.has(k));
            terminalClusters = next;
            if (changed) updateClusters(currentClustersList);
        })
        .catch(error => console.error('Error checking terminal access:', error));
}

function terminalButton(cluster) {
    if (!terminalClusters.has(clusterKey(cluster.name, cluster.namespace))) return '';
    return `
        <button class="btn btn-small btn-tonal" onclick="openTerminal('${escapeJs(cluster.name)}', '${escapeJs(cluster.namespace)}')"
                title="Open a terminal on this cluster, with your own permissions">
            <span class="material-symbols-outlined btn-icon">terminal</span>Terminal
        </button>`;
}

function openTerminal(name, namespace) {
    closeTerminal();
    const term = new Terminal({
        cursorBlink: true,
        fontFamily: 'ui-monospace, "Cascadia Mono", Menlo, Consolas, "DejaVu Sans Mono", monospace',
        fontSize: 14,
        scrollback: 5000,
        theme: {
            background: '#0d1424', foreground: '#dde5f0', cursor: '#41a9e2', selectionBackground: '#2c4a75',
            black: '#1b2540', red: '#ec7484', green: '#7cc99a', yellow: '#e6c27a', blue: '#6fa3ea',
            magenta: '#a99cec', cyan: '#41a9e2', white: '#dde5f0', brightBlack: '#6d7a99', brightRed: '#f4929f',
            brightGreen: '#9adbb3', brightYellow: '#f0d59b', brightBlue: '#94bcf2', brightMagenta: '#c3b9f5',
            brightCyan: '#77c4ee', brightWhite: '#ffffff',
        },
    });
    const fit = new FitAddon.FitAddon();
    term.loadAddon(fit);
    document.getElementById('terminalTitle').textContent = name;
    document.getElementById('terminalUser').textContent = currentUser ? `as ${currentUser.username}` : '';
    document.getElementById('terminalOverlay').hidden = false;
    document.body.classList.add('terminal-open');
    const screen = document.getElementById('terminalScreen');
    term.open(screen);
    fit.fit();

    const session = { name, namespace, term, fit, socket: null };
    session.observer = new ResizeObserver(() => fit.fit());
    session.observer.observe(screen);
    const encoder = new TextEncoder();
    const send = data => {
        if (session.socket && session.socket.readyState === WebSocket.OPEN) session.socket.send(data);
    };
    term.onData(data => send(encoder.encode(data)));
    term.onBinary(data => send(Uint8Array.from(data, c => c.charCodeAt(0))));
    term.onResize(({ cols, rows }) => send(JSON.stringify({ cols, rows })));
    terminalSession = session;
    connectTerminal();
}

function connectTerminal() {
    const session = terminalSession;
    if (!session) return;
    const state = document.getElementById('terminalState');
    const again = document.getElementById('terminalAgain');
    again.hidden = true;
    state.textContent = 'Starting…';
    session.term.reset();
    session.term.focus();

    const protocol = window.location.protocol === 'https:' ? 'wss:' : 'ws:';
    const socket = new WebSocket(`${protocol}//${window.location.host}/api/clusters/${encodeURIComponent(session.name)}/terminal?namespace=${encodeURIComponent(session.namespace)}`);
    socket.binaryType = 'arraybuffer';
    session.socket = socket;
    let opened = false;
    socket.onopen = () => {
        opened = true;
        socket.send(JSON.stringify({ cols: session.term.cols, rows: session.term.rows }));
    };
    socket.onmessage = event => {
        state.textContent = '';
        session.term.write(new Uint8Array(event.data));
    };
    socket.onclose = event => {
        if (terminalSession !== session || session.socket !== socket) return;
        state.textContent = event.reason
            || (opened ? 'The connection was lost.' : 'The terminal was refused. Sign out and in again, then retry.');
        again.hidden = false;
        again.focus();
    };
}

function closeTerminal() {
    const session = terminalSession;
    if (!session) return;
    terminalSession = null;
    session.observer.disconnect();
    if (session.socket) session.socket.close();
    session.term.dispose();
    document.getElementById('terminalScreen').replaceChildren();
    document.getElementById('terminalOverlay').hidden = true;
    document.body.classList.remove('terminal-open');
}

window.addEventListener('beforeunload', event => {
    if (terminalSession && terminalSession.socket && terminalSession.socket.readyState === WebSocket.OPEN) event.preventDefault();
});
