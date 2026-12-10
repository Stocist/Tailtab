// Chromium runs this as an MV3 service worker; Gecko uses an event page.
// Register listeners synchronously at top level so event-page wakeups reach them.

"use strict";

// Service workers import rules.js; Gecko loads it first via background.scripts.
if (typeof importScripts === "function" && typeof tailtabIsTailnetHost === "undefined") {
  importScripts("rules.js");
}

const api = typeof browser !== "undefined" ? browser : chrome;

// Gecko filters each request; Chromium installs a PAC script.
const USE_ON_REQUEST = typeof api.proxy !== "undefined" && typeof api.proxy.onRequest !== "undefined";

// Gecko retains the historical "zen" hostname suffix; Chromium uses UA brands.
function detectBrowser() {
  if (USE_ON_REQUEST) return "zen";
  try {
    const brands = (navigator.userAgentData && navigator.userAgentData.brands) || [];
    const names = brands.map((b) => String(b.brand || "").toLowerCase());
    if (names.some((n) => n.indexOf("edge") !== -1)) return "edge";
    if (names.some((n) => n.indexOf("brave") !== -1)) return "brave";
    if (names.some((n) => n.indexOf("google chrome") !== -1)) return "chrome";
    if (names.some((n) => n.indexOf("chromium") !== -1)) return "chromium";
  } catch (e) {
  }
  return "edge";
}
const BROWSER = detectBrowser();
const HOST_NAME = "com.stocist.tailtab";
// A mismatch with the popup identifies Chromium's stale background worker.
const BUILD = "__TAILTAB_BUILD__";
// Chromium authenticates with this username and the host's per-process token.
const PROXY_USER = "tailtab";
// The realm distinguishes a stale tailtab host from another loopback proxy.
const PROXY_REALM = "tailtab";
const RECONNECT_MIN_MS = 1000;
const RECONNECT_MAX_MS = 30000;

// A session is one native host: one node, one state directory, one loopback
// proxy and one credential. The default session (key "") serves the browser
// profile. On Gecko a container can be given a session of its own, keyed by
// its cookieStoreId; requests from that container then use that session only.
function newSession(key, record) {
  return {
    key: key,
    // Fixed at creation: the label becomes part of the node's hostname.
    label: record ? record.label : "",
    name: record && typeof record.name === "string" && record.name ? record.name.slice(0, 64) : key,
    record: record,
    status: { state: "Disconnected", error: "", proxyPort: 0, tailnet: "", warnings: [], exitNode: "", exitNodes: [], exitNodeActive: false, accounts: [], peers: [], subnetRoutes: [] },
    // Live status can be empty during recovery. Keep the last confirmed routing
    // intent separately so a crash, login transition, or restart cannot erase it.
    routing: { tailnet: "", subnetRoutes: [], exitNode: "", enabled: true },
    routingReady: false,
    routingStorageFailed: false,
    routingReload: null,
    // Proxy-operation errors have a different lifetime from storage/profile errors.
    proxyProblem: "",
    routingReadProblem: "",
    profileProblem: "",
    persistenceProblem: "",
    savedRules: "",
    pendingRulesSave: null,
    // Keep the secret token only in memory: never storage, popup messages, or logs.
    // It expires with the native host, so a persisted port-token pair is always stale.
    proxyToken: "",
    profileID: null,
    initializingProfile: false,
    nativePort: null,
    // Only a matching, host-confirmed stop/logout may disable retained routing.
    pendingStopState: "",
    initSent: false,
    reconnectDelay: RECONNECT_MIN_MS,
    reconnectTimer: null,
    // Browsers report a host that is absent, or that refuses this copy, only as text.
    hostProblem: "",
    // Resolves once the saved rules are loaded (and, on Chromium, an inherited
    // PAC is parked), so a fast host's fresh state is not overwritten.
    settled: Promise.resolve(),
    shownIcon: "",
    // A stored record that cannot be trusted: no host, and its container is blocked.
    broken: false,
    removing: false,
    removed: false,
    logoutWaiter: null,
  };
}

const main = newSession("", null);

function exitMode(s) {
  return !!s.routing.exitNode;
}

// Storage keys of the default session predate container sessions and stay as they are.
function rulesKey(s) { return s.key ? "rules:" + s.key : "rules"; }
function statusKey(s) { return s.key ? "status:" + s.key : "status"; }

// Container sessions, Gecko only. sessionRecords mirrors storage.local.
const SESSIONS_KEY = "sessions";
const CONTAINER_STORE = /^firefox-container-[0-9]{1,10}$/;
// The host accepts exactly these; anything else in storage is not a session.
const SESSION_PROFILE_ID = /^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$/;
const SESSION_LABEL = /^[a-z][a-z0-9-]{0,15}$/;
const SESSIONS_LOAD_PROBLEM = "Saved container sessions could not be loaded. Browsing in containers is blocked until storage recovers.";
const sessions = new Map();
let sessionRecords = {};
let sessionsReady = !USE_ON_REQUEST;
let sessionsFailed = false;
let sessionsProblem = "";
let sessionsSettled = Promise.resolve();
let sessionsReload = null;

// Each popup port follows one session: the container it asked for, when that
// container has a session, and the default session otherwise.
const popups = new Map();
// Prevent the startup stale-PAC sweep from erasing a fast host's fresh PAC.
let proxyRevision = 0;
let proxyWrites = Promise.resolve();

// Serialize browser writes, and discard callbacks from an older desired state.
// Neither a delayed park nor an old apply may overwrite a newer stop/reconnect.
function writeProxySetting(revision, value) {
  const write = proxyWrites.then(() => {
    if (revision !== proxyRevision) return "";
    return new Promise((resolve) => {
      const done = () => {
        const err = chrome.runtime.lastError;
        resolve(err && err.message ? err.message : "");
      };
      if (value === null) chrome.proxy.settings.clear({ scope: "regular" }, done);
      else chrome.proxy.settings.set({ scope: "regular", value: value }, done);
    });
  }).catch((e) => String(e && e.message || e));
  proxyWrites = write.then(() => {});
  return write;
}

// MV3 sleep drops timers but alarms survive; one minute is Chromium's floor.
const HEARTBEAT_ALARM = "tailtab-heartbeat";
const HEARTBEAT_MINUTES = 1;

// The unreachable target that keeps a decision fail-closed. Never a credential.
function parkedVia() {
  return { type: "socks", host: PARKED_HOST, port: PARKED_PORT, proxyDNS: true };
}

function routeVia(s, info) {
  // Firefox accepts a Promise: wait for the saved rules before deciding a
  // request that wakes a fresh event page, especially in exit mode.
  if (!s.routingReady) return s.settled.then(() => routeVia(s, info));
  // Removed while this request waited: its container is the default session's again.
  if (s.removed) return routeVia(main, info);
  if (s.broken) return [parkedVia(), null];
  if (!s.routing.enabled) return { type: "direct" };
  let host = "";
  try {
    host = new URL(info.url).hostname;
  } catch (e) {
    return { type: "direct" };
  }
  const proxied = s.routingStorageFailed || (exitMode(s)
    ? tailtabExitModeProxies(host, s.routing.subnetRoutes)
    : tailtabIsTailnetHost(host, s.routing.tailnet, s.routing.subnetRoutes));
  if (!proxied) return { type: "direct" };
  const running = s.status.state === "Running" && !!s.status.proxyPort;
  // Never reuse a dead port or send a live credential to the parked target.
  // proxyDNS also keeps tailnet names away from the public resolver.
  const via = parkedVia();
  if (running) {
    via.host = "127.0.0.1";
    via.port = s.status.proxyPort;
    if (s.proxyToken) {
      via.username = PROXY_USER;
      via.password = s.proxyToken;
    }
  }
  // A terminating null prevents fallback to the browser's default proxy.
  return [via, null];
}

// A container with its own session never borrows the default session's node,
// rules or credential, and the other way round.
function routeRequest(info) {
  const store = info && info.cookieStoreId;
  if (typeof store === "string" && CONTAINER_STORE.test(store)) {
    if (!sessionsReady) return sessionsSettled.then(() => routeRequest(info));
    // Which containers have a node of their own is exactly what is unknown.
    if (sessionsFailed) return [parkedVia(), null];
    const s = sessions.get(store);
    if (s) return routeVia(s, info);
  }
  return routeVia(main, info);
}

// Register immediately so Gecko can wake the event page for a request.
if (USE_ON_REQUEST) {
  api.proxy.onRequest.addListener(routeRequest, { urls: ["<all_urls>"] });
}

// asyncBlocking allows a newly awakened worker to wait without showing a
// Chromium proxy-password dialog.
const AUTH_WAIT_MS = 8000;

let statusWaiters = [];

function whenHostAnswers(timeoutMs) {
  if (main.status.proxyPort && main.proxyToken) return Promise.resolve();
  return new Promise((resolve) => {
    const waiter = {};
    waiter.done = () => {
      clearTimeout(waiter.timer);
      statusWaiters = statusWaiters.filter((w) => w !== waiter);
      resolve();
    };
    waiter.timer = setTimeout(waiter.done, timeoutMs);
    statusWaiters.push(waiter);
  });
}

function wakeStatusWaiters() {
  for (const waiter of statusWaiters.slice()) waiter.done();
}

// onAuthRequired sees every browser 401 and 407, so scope the secret to this
// loopback proxy and its current port. A challenge can wake an empty worker;
// wait for the host's init response rather than triggering Chromium's dialog.
// Chromium has no containers: only the default session answers challenges.
async function proxyAuthAnswer(details) {
  if (!details || details.isProxy !== true) return {};
  const challenger = details.challenger || {};
  if (String(challenger.host) !== "127.0.0.1") return {};

  if (!main.proxyToken || !main.status.proxyPort) {
    connect(main);
    await whenHostAnswers(AUTH_WAIT_MS);
  }
  if (!main.proxyToken || !main.status.proxyPort) return {};

  if (Number(challenger.port) !== Number(main.status.proxyPort)) {
    // A stale PAC can challenge from an old port. Reinstall current settings and
    // trust neither process; cancel stale tailtab realms to suppress Chromium's
    // dialog, but decline other loopback proxies so their login still works.
    console.warn("tailtab: a proxy challenge came from port " + challenger.port + ", but our proxy is on " + main.status.proxyPort + "; reinstalling the proxy settings");
    applyProxy();
    return details.realm === PROXY_REALM ? { cancel: true } : {};
  }
  return { authCredentials: { username: PROXY_USER, password: main.proxyToken } };
}

// Chromium cannot authenticate SOCKS5, so answer the HTTP proxy's 407. Register
// at top level because a worker woken by this event cannot add the listener later.
if (!USE_ON_REQUEST && api.webRequest && api.webRequest.onAuthRequired) {
  api.webRequest.onAuthRequired.addListener(
    (details, callback) => {
      // Always invoke the callback; cancellation reopens Chromium's dialog.
      if (typeof callback !== "function") return;
      proxyAuthAnswer(details).then(callback, (e) => {
        console.warn("tailtab: answering a proxy challenge failed:", e);
        callback({});
      });
    },
    { urls: ["<all_urls>"] },
    ["asyncBlocking"]
  );
}

// The browser-wide PAC belongs to the default session; Gecko has none.
function applyProxy() { return configureProxy(false); }
function parkProxy() { return configureProxy(true); }

function proxyControlProblem(control) {
  if (control === "controlled_by_other_extensions") return "Another extension controls the proxy settings, so tailtab cannot route tailnet traffic.";
  if (control === "not_controllable" || control === "controlled_by_policy") return "Proxy settings are locked by policy, so tailtab cannot route tailnet traffic.";
  return "";
}

async function configureProxy(parked) {
  if (USE_ON_REQUEST) return;
  // Startup itself parks the inherited PAC, so only live applies may wait for
  // startup to settle. Waiting here while parking would deadlock startup.
  if (!parked) await main.settled;
  const wanted = () => main.routing.enabled && (parked ? main.status.state !== "Running" : main.status.state === "Running" && !!main.status.proxyPort);
  if (!wanted()) return;
  const revision = ++proxyRevision;
  if (!parked) {
    main.proxyProblem = "Updating the browser's proxy configuration. Routing is not confirmed yet.";
    pushToPopups();
  }
  const control = await new Promise((resolve) => chrome.proxy.settings.get({}, (v) => resolve(v && v.levelOfControl)));
  if (revision !== proxyRevision || !wanted()) return;
  const controlProblem = proxyControlProblem(control);
  if (controlProblem) {
    if (!parked) { main.proxyProblem = controlProblem; pushToPopups(); }
    return;
  }
  let pac;
  try {
    pac = parked && main.routingStorageFailed
      ? 'function FindProxyForURL(url, host) { return "PROXY ' + PARKED_HOST + ":" + PARKED_PORT + '"; }'
      : tailtabBuildPac(parked ? PARKED_PORT : main.status.proxyPort, main.routing.tailnet, exitMode(main), main.routing.subnetRoutes, parked ? PARKED_HOST : undefined);
  } catch (e) {
    // Preserve the existing mandatory PAC on failure; never clear to DIRECT.
    main.proxyProblem = (parked ? "tailtab could not park its proxy configuration: " : "tailtab could not build a proxy script, so tailnet traffic is not routed: ") + e.message;
    pushToPopups();
    return;
  }
  const failure = await writeProxySetting(revision, {
    mode: "pac_script",
    pacScript: { data: pac, mandatory: true },
  });
  if (revision !== proxyRevision) return;
  main.proxyProblem = failure ? "The browser rejected tailtab's proxy configuration" + (parked ? ": " : ", so tailnet traffic is not routed: ") + failure : "";
  pushToPopups();
}

async function clearProxy() {
  if (USE_ON_REQUEST) return;
  const revision = ++proxyRevision;
  const failure = await writeProxySetting(revision, null);
  if (revision !== proxyRevision) return;
  main.proxyProblem = failure ? "The browser could not clear tailtab's proxy configuration: " + failure : "";
  pushToPopups();
}

// A policy/extension can take proxy ownership without a host status change.
// Report loss immediately; retry only once ownership becomes available again.
if (!USE_ON_REQUEST && api.proxy.settings.onChange) {
  api.proxy.settings.onChange.addListener((change) => {
    if (!change || change.incognitoSpecific) return;
    const control = change.levelOfControl;
    if (control === "controlled_by_this_extension") return;
    const problem = proxyControlProblem(control);
    if (problem) {
      proxyRevision++; // A delayed successful write cannot hide lost ownership.
      if (main.routing.enabled && main.status.state === "Running") {
        main.proxyProblem = problem;
        pushToPopups();
      }
      return;
    }
    if (control === "controllable_by_this_extension" && main.routing.enabled) {
      if (main.status.state === "Running") applyProxy();
      else if (main.routingReady) parkProxy();
    }
  });
}

// When the host disappears unexpectedly, keep the rules but point them at an
// unreachable address. Tailnet names then cannot leak to public DNS, and exit
// mode remains a kill switch until the host returns.
// The address has to be one that no system will open a TCP connection to:
// - A loopback port can be taken by another program, especially on Windows.
// - An ordinary address leaves the machine.
// - 0.0.0.1, used here before, fails at once on macOS but is routed to the
//   default gateway by Linux (kernel 5.3 and later treat 0.0.0.0/8 as ordinary
//   addresses). Whoever runs that gateway could answer as the proxy and read
//   the request.
// TCP to a multicast address is refused by the system itself before anything
// is sent (RFC 1122 4.2.3.10), and nothing can listen for it.
const PARKED_HOST = "224.0.0.1";
const PARKED_PORT = 1;
// Chromium persists PAC settings across worker restarts, but the native host
// does not survive. Park any inherited PAC until the new host is Running.
// Every session recovers its own saved rules here before it decides a request.
async function dropStaleProxy(s) {
  const inherited = s.routing;
  if (!USE_ON_REQUEST) {
    const control = await new Promise((resolve) =>
      chrome.proxy.settings.get({}, (v) => resolve(v && v.levelOfControl))
    );
    if (control !== "controlled_by_this_extension") return;
    console.warn("tailtab: parking the proxy settings left by an earlier worker");
  }
  // Prefer the durable routing snapshot: session status may already describe
  // a disconnected host and have none of the rules needed to fail closed.
  try {
    const local = await api.storage.local.get(rulesKey(s));
    let st = local && local[rulesKey(s)];
    if (!st || typeof st !== "object") {
      const saved = api.storage.session && await api.storage.session.get(statusKey(s));
      st = saved && saved[statusKey(s)];
    }
    // A fast host or confirmed user stop must win over an older snapshot.
    if (s.routing === inherited) {
      if (st && typeof st === "object") {
        s.routing = {
          tailnet: typeof st.tailnet === "string" ? st.tailnet : "",
          subnetRoutes: Array.isArray(st.subnetRoutes) ? st.subnetRoutes : [],
          exitNode: typeof st.exitNode === "string" ? st.exitNode : "",
          enabled: st.enabled !== false,
        };
        if (s.status.state === "Disconnected") {
          s.status = Object.assign({}, s.status, { tailnet: s.routing.tailnet, subnetRoutes: s.routing.subnetRoutes, exitNode: s.routing.exitNode });
        }
      }
      s.routingReadProblem = "";
      s.routingStorageFailed = false;
    }
  } catch (e) {
    if (s.routing === inherited) {
      // Do not guess split mode or overwrite unreadable saved exit/subnet rules.
      s.routingStorageFailed = true;
      s.routingReadProblem = "Saved routing rules could not be loaded. Browsing is blocked until storage recovers or the host confirms its routing state.";
      pushToPopups();
    }
  }
  if (s !== main) return;
  if (s.status.state === "Running" && s.status.proxyPort) return;
  if (s.routing.enabled) await parkProxy();
  else await clearProxy();
}

function hostProblemFrom(message) {
  if (/not found|No such native application/i.test(message)) return "missing";
  if (/forbidden/i.test(message)) return "forbidden";
  return "";
}

function connect(s) {
  if (s.nativePort || s.broken || s.removed) return;
  try {
    s.nativePort = api.runtime.connectNative(HOST_NAME);
  } catch (e) {
    scheduleReconnect(s, String(e));
    return;
  }
  s.initSent = false;
  s.nativePort.onMessage.addListener((msg) => onHostMessage(s, msg));
  s.nativePort.onDisconnect.addListener(() => {
    const err = api.runtime.lastError;
    if (s.removed) return;
    s.nativePort = null;
    s.initSent = false;
    s.pendingStopState = ""; // A replacement host cannot confirm a lost command.
    const why = err && err.message ? err.message : "The tailtab host stopped.";
    s.hostProblem = hostProblemFrom(why);
    // Never offer a dead host's credential to whatever takes its port next.
    s.proxyToken = "";
    setStatus(s, {
      state: "Disconnected",
      error: why,
      proxyPort: 0,
      tailnet: s.status.tailnet,
      warnings: [],
      // Retain the selection for fail-closed exit routing after reconnection.
      exitNodes: s.status.exitNodes,
      exitNode: s.status.exitNode,
      exitNodeActive: false,
    });
    if (s.logoutWaiter) s.logoutWaiter(false);
    scheduleReconnect(s, why);
  });
  sendInit(s);
}

function connectAll() {
  connect(main);
  for (const s of sessions.values()) connect(s);
}

function scheduleReconnect(s, why) {
  if (s.reconnectTimer || s.removed) return;
  const delay = s.reconnectDelay;
  s.reconnectDelay = Math.min(s.reconnectDelay * 2, RECONNECT_MAX_MS);
  console.warn("tailtab: reconnecting in " + delay + "ms:", why);
  s.reconnectTimer = setTimeout(() => {
    s.reconnectTimer = null;
    connect(s);
  }, delay);
}

let controlURL = "";

function sendInit(s) {
  if (!s.nativePort || s.initSent || !s.profileID) return;
  s.initSent = true;
  const msg = { cmd: "init", profileID: s.profileID, browser: s.key ? s.label : BROWSER };
  if (controlURL) msg.controlURL = controlURL;
  s.nativePort.postMessage(msg);
}

function loadControlURL() {
  return api.storage.local
    .get("controlURL")
    .then((v) => {
      controlURL = (v && typeof v.controlURL === "string") ? v.controlURL : "";
      return controlURL;
    })
    .catch(() => controlURL);
}

function send(s, cmd, extra) {
  if (!s.nativePort) {
    connect(s);
    return false;
  }
  try {
    s.nativePort.postMessage(Object.assign({ cmd: cmd }, extra || null));
    return true;
  } catch (e) {
    console.error("tailtab: sending " + cmd + " failed:", e);
    return false;
  }
}

function onHostMessage(s, msg) {
  if (!msg || typeof msg !== "object" || s.removed) return;
  // Reset only after a host response. connectNative reports later through
  // onDisconnect, so resetting in connect() races and defeats backoff.
  s.reconnectDelay = RECONNECT_MIN_MS;
  s.hostProblem = "";
  if (msg.event === "error") {
    // A rejected stop is not permission to clear a later failure's routing.
    s.pendingStopState = "";
    s.status = Object.assign({}, s.status, { error: msg.error || "unknown error" });
    pushToPopups();
    return;
  }
  if (msg.event !== "status") return;

  // Keep the rotating token outside status because status is sent to popups.
  s.proxyToken = msg.proxyToken || "";
  if (s === main && s.proxyToken && msg.proxyPort) wakeStatusWaiters();

  setStatus(s, {
    state: msg.state || "",
    authURL: msg.authURL || "",
    tailnet: msg.tailnet || "",
    hostname: msg.hostname || "",
    selfIP: msg.selfIP || "",
    proxyPort: msg.proxyPort || 0,
    error: msg.error || "",
    exitNodes: Array.isArray(msg.exitNodes) ? msg.exitNodes : [],
    exitNode: msg.exitNode || "",
    exitNodeActive: !!msg.exitNodeActive,
    warnings: Array.isArray(msg.warnings) ? msg.warnings : [],
    accounts: Array.isArray(msg.accounts) ? msg.accounts : [],
    peers: Array.isArray(msg.peers) ? msg.peers : [],
    subnetRoutes: Array.isArray(msg.subnetRoutes) ? msg.subnetRoutes : [],
    controlURL: msg.controlURL || "",
  });
}

function sameList(a, b) {
  const x = Array.isArray(a) ? a : [];
  const y = Array.isArray(b) ? b : [];
  if (x.length !== y.length) return false;
  for (let i = 0; i < x.length; i++) if (x[i] !== y[i]) return false;
  return true;
}

// Key routing on Running transitions: disconnect and reconnect can reuse the
// same port and tailnet, so a value-only diff would fail to reinstall the PAC.
function setStatus(s, next) {
  const previous = s.status;
  s.status = next;
  saveStatus(s);

  const wasRunning = previous.state === "Running";
  const isRunning = next.state === "Running";
  const stoppedByUser = s.pendingStopState && next.state === s.pendingStopState;
  if (isRunning) {
    s.routingReadProblem = "";
    s.routingStorageFailed = false;
    s.routing = { tailnet: next.tailnet || "", subnetRoutes: next.subnetRoutes || [], exitNode: next.exitNode || "", enabled: true };
    // Rewrite whenever an embedded PAC input changes.
    if (
      s === main && (
        !wasRunning ||
        next.proxyPort !== previous.proxyPort ||
        next.tailnet !== previous.tailnet ||
        next.exitNode !== previous.exitNode ||
        !sameList(next.subnetRoutes, previous.subnetRoutes)
      )
    ) {
      applyProxy();
    }
  } else if (stoppedByUser) {
    // Only host-confirmed, explicit stops disable the retained rules.
    s.routingReadProblem = "";
    s.routingStorageFailed = false;
    s.routing = Object.assign({}, s.routing, { enabled: false });
    if (s === main) clearProxy();
  } else if (wasRunning) {
    if (s === main) parkProxy();
  }
  if (stoppedByUser) s.pendingStopState = "";
  saveRulesSnapshot(s);
  if (s.logoutWaiter && next.state === "NeedsLogin") s.logoutWaiter(true);
  pushToPopups();
}

// Only the popup page may drive the host; a content script added later must not.
function fromPopup(sender) {
  return !!sender && sender.id === api.runtime.id && typeof sender.url === "string" &&
    sender.url.split(/[?#]/)[0] === api.runtime.getURL("popup.html");
}

// Resolved at use, so a popup that opened before the saved sessions loaded
// still lands on its container's session once they have.
function viewedSession(port) {
  const want = popups.get(port);
  return (want && sessions.get(want)) || main;
}

api.runtime.onConnect.addListener((port) => {
  if (port.name !== "popup" || !fromPopup(port.sender)) return;
  popups.set(port, "");
  port.onDisconnect.addListener(() => popups.delete(port));
  port.onMessage.addListener((msg) => {
    if (!msg || !msg.cmd) return;
    const s = viewedSession(port);
    // A command names the session its popup was showing. One that arrives
    // after the view moved is dropped: the popup gets the new view instead.
    const navigation = msg.cmd === "view" || msg.cmd === "addsession" || msg.cmd === "status" || msg.cmd === "reconnect";
    if (!navigation && typeof msg.session === "string" && msg.session !== s.key) {
      pushToPopups();
      return;
    }
    switch (msg.cmd) {
      case "up":
        s.pendingStopState = "";
        send(s, "up");
        break;
      case "down":
        // Wait for host confirmation so a failed command cannot clear routing.
        s.pendingStopState = "Stopped";
        if (!send(s, "down")) s.pendingStopState = "";
        break;
      case "logout":
        s.pendingStopState = "NeedsLogin";
        if (!send(s, "logout")) s.pendingStopState = "";
        break;
      case "exitnode":
        send(s, "exitnode", { id: typeof msg.id === "string" ? msg.id : "" });
        break;
      case "switch":
        send(s, "switch", { id: typeof msg.id === "string" ? msg.id : "" });
        break;
      case "addaccount":
        loadControlURL().then((url) => {
          send(s, "addaccount", url ? { controlURL: url } : null);
        });
        break;
      case "status":
        send(s, "status");
        break;
      case "reconnect":
        connect(s);
        break;
      case "view": {
        popups.set(port, typeof msg.session === "string" && CONTAINER_STORE.test(msg.session) ? msg.session : "");
        // Opening the popup refreshes the session it shows, as it does the default one.
        const shown = viewedSession(port);
        if (shown !== main && shown.initSent) send(shown, "status");
        break;
      }
      case "addsession":
        addSession(msg.store, msg.name).then((added) => {
          if (added && popups.has(port)) popups.set(port, added.key);
          pushToPopups();
        });
        break;
      case "removesession":
        // Removal always says which session: it is never inferred from the view.
        if (s !== main && msg.session === s.key) removeSession(s);
        break;
    }
    pushToPopups();
  });
  pushToPopups();
});

function iconState(s) {
  const st = s.status;
  if (s.broken) return "blocked";
  if (!s.nativePort || st.state === "Disconnected") return "attention";
  if (st.state === "Running") {
    if (s.proxyProblem || s.routingReadProblem || s.profileProblem) return "blocked";
    if (st.exitNode && !st.exitNodeActive) return "blocked";
    // Persistence affects restart protection, not the working live proxy.
    if (s.persistenceProblem) return "attention";
    return "connected";
  }
  if (st.state === "NeedsLogin" || st.state === "NeedsMachineAuth" || st.state === "Starting") return "attention";
  return "idle";
}

function iconPaths(state) {
  const path = {};
  for (const size of [16, 32, 48, 128]) path[size] = "icons/" + state + "/icon" + size + ".png";
  return path;
}

function setIcon(details) {
  const action = api.action || api.browserAction;
  if (!action || !action.setIcon) return;
  try {
    const r = action.setIcon(details);
    if (r && r.catch) r.catch(() => {});
  } catch (e) {
    // Icon failures must not affect routing.
  }
}

// The toolbar icon follows the default session. A tab in a container with its
// own session shows that session's state instead.
function updateIcon() {
  const next = iconState(main);
  if (next !== main.shownIcon) {
    main.shownIcon = next;
    setIcon({ path: iconPaths(next) });
  }
  for (const s of sessions.values()) {
    const state = iconState(s);
    if (state === s.shownIcon) continue;
    s.shownIcon = state;
    paintContainerTabs(s.key);
  }
}

// A null path hands the tab back to the toolbar-wide icon.
function paintTab(tabId, store) {
  const s = sessions.get(store);
  setIcon({ tabId: tabId, path: s ? iconPaths(iconState(s)) : null });
}

function paintContainerTabs(store) {
  if (!USE_ON_REQUEST || !api.tabs || !api.tabs.query) return;
  let found;
  try {
    found = api.tabs.query({ cookieStoreId: store });
  } catch (e) {
    return;
  }
  Promise.resolve(found).then((tabs) => {
    for (const tab of tabs || []) paintTab(tab.id, store);
  }).catch(() => {});
}

// The browser drops a tab-specific icon on navigation; paint it again.
if (USE_ON_REQUEST && api.tabs && api.tabs.onUpdated) {
  api.tabs.onUpdated.addListener((tabId, change, tab) => {
    const store = tab && tab.cookieStoreId;
    if (typeof store === "string" && sessions.has(store)) paintTab(tabId, store);
  }, { properties: ["status"] });
}

function pushToPopups() {
  updateIcon();
  const list = [];
  for (const s of sessions.values()) list.push({ key: s.key, name: s.name });
  for (const port of Array.from(popups.keys())) {
    const s = viewedSession(port);
    const payload = {
      status: s.status,
      proxyProblem: s.proxyProblem || s.routingReadProblem || s.profileProblem,
      persistenceProblem: s.persistenceProblem,
      browser: BROWSER, connected: !!s.nativePort, hostProblem: s.hostProblem, build: BUILD,
      session: s.key, sessions: list, sessionsProblem: sessionsProblem,
    };
    try {
      port.postMessage(payload);
    } catch (e) {
      popups.delete(port);
    }
  }
}

// Persist routing facts, never the token, so a post-restart stale PAC can be
// parked without leaking custom names or disabling exit mode.
function saveRulesSnapshot(s) {
  // Startup may still be reading the previous snapshot. Do not overwrite it
  // with empty NoState/Starting data before those rules have been recovered.
  if (!s.routingReady || s.routingStorageFailed || s.broken || s.removed) return;
  const snapshot = JSON.stringify(s.routing);
  if (s.pendingRulesSave && s.pendingRulesSave.snapshot === snapshot) return;
  if (!s.pendingRulesSave && s.savedRules === snapshot) return;
  // An intervening pending write must still be superseded, even when returning
  // to the last saved rules (A -> pending B -> A). Failures remain retryable.
  const write = { snapshot: snapshot };
  s.pendingRulesSave = write;
  s.savedRules = ""; // A superseded write may still commit; only the latest success is authoritative.
  const finish = (failed) => {
    if (s.pendingRulesSave !== write) return;
    s.pendingRulesSave = null;
    if (!failed) s.savedRules = snapshot;
    const problem = failed ? "Routing rules could not be saved. Keep this browser open until storage recovers; restart protection may be incomplete." : "";
    if (s.persistenceProblem !== problem) { s.persistenceProblem = problem; pushToPopups(); }
  };
  try {
    Promise.resolve(api.storage.local.set({ [rulesKey(s)]: s.routing })).then(() => finish(false), () => finish(true));
  } catch (e) {
    finish(true);
  }
}

function saveStatus(s) {
  try {
    if (api.storage && api.storage.session) {
      const saved = api.storage.session.set({ [statusKey(s)]: s.status });
      if (saved && saved.catch) saved.catch(() => {}); // The durable rules are authoritative.
    }
  } catch (e) {
  }
}

// Regenerating the profile ID creates a new node and requires a fresh login.
// A container session's ID lives in its stored record and is never regenerated.
async function loadProfileID(s) {
  if (s.key) return s.record.profileID;
  const stored = await api.storage.local.get("profileID");
  if (stored && stored.profileID) return stored.profileID;
  const id = crypto.randomUUID();
  await api.storage.local.set({ profileID: id });
  return id;
}

// The hostname suffix the host accepts: a short lowercase name. The container
// name is only a hint; the result is stored, so a later rename cannot move the node.
function sessionLabel(store, name) {
  const room = 15 - BROWSER.length;
  let slug = String(name || "").toLowerCase().replace(/[^a-z0-9]+/g, "-").replace(/^-+|-+$/g, "");
  slug = slug.slice(0, room).replace(/-+$/, "");
  if (!slug) slug = ("c" + store.slice("firefox-container-".length)).slice(0, room);
  return BROWSER + "-" + slug;
}

function validSessionRecord(record) {
  return !!record && typeof record === "object" &&
    typeof record.profileID === "string" && SESSION_PROFILE_ID.test(record.profileID) &&
    typeof record.label === "string" && SESSION_LABEL.test(record.label);
}

// restored sessions recover their saved rules before deciding a request; a
// new one has nothing to recover and overwrites whatever an old one left.
function startSession(key, record, restored) {
  const valid = validSessionRecord(record);
  const s = newSession(key, valid ? record : null);
  sessions.set(key, s);
  if (!valid) {
    // Not an empty slot: the container stays blocked until the record is removed.
    s.broken = true;
    s.routingReady = true;
    s.profileProblem = "This container's saved session is unreadable, so its tabs are blocked. Remove it and set it up again.";
    return s;
  }
  if (restored) {
    s.settled = dropStaleProxy(s).catch(() => {}).then(() => {
      s.routingReady = true;
      saveRulesSnapshot(s);
    });
  } else {
    s.routingReady = true;
    saveRulesSnapshot(s);
  }
  connect(s);
  initializeProfile(s);
  return s;
}

// An unreadable or malformed list is not an empty one: every container is
// blocked until it can be read, because any of them may have its own node.
async function loadSessions() {
  try {
    const stored = await api.storage.local.get(SESSIONS_KEY);
    const records = stored ? stored[SESSIONS_KEY] : undefined;
    if (records !== undefined && records !== null && (typeof records !== "object" || Array.isArray(records))) {
      throw new Error("the saved container sessions are not a list");
    }
    sessionRecords = records || {};
    for (const key of Object.keys(sessionRecords)) {
      if (!CONTAINER_STORE.test(key) || sessions.has(key)) continue;
      startSession(key, sessionRecords[key], true);
    }
    sessionsFailed = false;
    if (sessionsProblem === SESSIONS_LOAD_PROBLEM) sessionsProblem = "";
  } catch (e) {
    sessionsFailed = true;
    sessionsProblem = SESSIONS_LOAD_PROBLEM;
  } finally {
    // Waiting requests are released whatever happened; a failure parks them.
    sessionsReady = true;
    pushToPopups();
  }
}

// One writer at a time, each change made to the list the previous writer
// left. Two overlapping changes would otherwise store a list that matches
// neither: a different identity than the running node's, or a removed record.
let sessionsWrite = Promise.resolve();
function changeSessionRecords(change) {
  const run = sessionsWrite.then(async () => {
    const next = change(Object.assign({}, sessionRecords));
    if (!next) return false;
    await api.storage.local.set({ [SESSIONS_KEY]: next });
    sessionRecords = next;
    return true;
  });
  sessionsWrite = run.catch(() => {});
  return run;
}

// The record is stored before a host can create node state for it: a session
// that vanished on restart would leave a node nothing could reach again.
async function addSession(store, name) {
  if (!USE_ON_REQUEST || !sessionsReady || sessionsFailed) return null;
  if (typeof store !== "string" || !CONTAINER_STORE.test(store)) return null;
  if (sessions.has(store)) return sessions.get(store);
  sessionsProblem = "";
  const given = typeof name === "string" ? name.trim().slice(0, 64) : "";
  let record = null;
  try {
    await changeSessionRecords((list) => {
      // Decided in the queue: an earlier add for this container has landed by
      // now, and its identity is the one that stays.
      if (list[store]) return null;
      record = {
        profileID: crypto.randomUUID(),
        label: sessionLabel(store, given),
        name: given || "Container " + store.slice("firefox-container-".length),
      };
      list[store] = record;
      return list;
    });
  } catch (e) {
    sessionsProblem = "The container's session could not be saved, so it was not created.";
    return null;
  }
  if (!record || sessions.has(store)) return sessions.get(store) || null;
  const s = startSession(store, record, false);
  paintContainerTabs(store);
  return s;
}

const LOGOUT_WAIT_MS = 5000;

// Resolves true only when the host reports the logged-out state it was asked for.
function logoutConfirmed(s) {
  if (s.broken) return Promise.resolve(true);
  if (s.status.state === "NeedsLogin") return Promise.resolve(true);
  if (!s.nativePort || !s.initSent) return Promise.resolve(false);
  return new Promise((resolve) => {
    let timer = null;
    const done = (confirmed) => {
      if (s.logoutWaiter !== done) return;
      s.logoutWaiter = null;
      clearTimeout(timer);
      resolve(confirmed);
    };
    s.logoutWaiter = done;
    timer = setTimeout(() => done(false), LOGOUT_WAIT_MS);
    s.pendingStopState = "NeedsLogin";
    if (!send(s, "logout")) done(false);
  });
}

// Log the node out first: once its record is gone, nothing can reach its key
// again. The container's tabs then fall back to the default session.
async function removeSession(s) {
  if (s.removing || s.removed || sessions.get(s.key) !== s) return;
  s.removing = true;
  sessionsProblem = "";
  // A node can hold several accounts, and a logout covers the active one only.
  const others = (Array.isArray(s.status.accounts) ? s.status.accounts : []).filter((a) => a && !a.active).length;
  const loggedOut = await logoutConfirmed(s);
  try {
    await changeSessionRecords((list) => {
      delete list[s.key];
      return list;
    });
  } catch (e) {
    s.removing = false;
    sessionsProblem = "The container's session could not be removed from storage. Try again.";
    pushToPopups();
    return;
  }
  s.removed = true;
  sessions.delete(s.key);
  if (s.reconnectTimer) {
    clearTimeout(s.reconnectTimer);
    s.reconnectTimer = null;
  }
  const port = s.nativePort;
  s.nativePort = null;
  s.proxyToken = "";
  try {
    if (port && port.disconnect) port.disconnect();
  } catch (e) {
  }
  try {
    const gone = api.storage.local.remove && api.storage.local.remove(rulesKey(s));
    if (gone && gone.catch) gone.catch(() => {});
  } catch (e) {
  }
  sessionsProblem = !loggedOut
    ? "The removed container's node did not confirm its logout. If it was logged in, remove the device in the Tailscale admin console."
    : others
      ? "The removed container's node held " + others + " other account" + (others > 1 ? "s" : "") + " that stayed logged in. Remove " + (others > 1 ? "those devices" : "that device") + " in the Tailscale admin console."
      : "";
  paintContainerTabs(s.key);
  pushToPopups();
}

// Settle inherited proxy state before accepting a fresh host PAC.
main.settled = dropStaleProxy(main).catch(() => {}).then(() => {
  main.routingReady = true;
  saveRulesSnapshot(main);
});

// Chromium keeps the service worker alive while this native port is open.
connect(main);

// Register at top level so startup events can wake the worker and native host.
api.runtime.onStartup.addListener(connectAll);
api.runtime.onInstalled.addListener(connectAll);

function heartbeat(s) {
  if (s.broken || s.removing) return;
  if (!s.nativePort) connect(s);
  else if (s.initSent) send(s, "status"); // Recover transient profile/LocalAPI failures without another bus event.
  if (!s.profileID) initializeProfile(s);
  if (s.routingStorageFailed && !s.routingReload) {
    s.routingReload = dropStaleProxy(s).then(() => {
      saveRulesSnapshot(s);
      pushToPopups();
    }).catch(() => {}).finally(() => { s.routingReload = null; });
  }
}

// The top-level alarm listener replaces reconnect timers lost during MV3 sleep.
if (api.alarms) {
  api.alarms.create(HEARTBEAT_ALARM, { periodInMinutes: HEARTBEAT_MINUTES });
  api.alarms.onAlarm.addListener((alarm) => {
    if (!alarm || alarm.name !== HEARTBEAT_ALARM) return;
    heartbeat(main);
    for (const s of Array.from(sessions.values())) heartbeat(s);
    if (USE_ON_REQUEST && sessionsFailed && !sessionsReload) {
      sessionsReload = loadSessions().catch(() => {}).finally(() => { sessionsReload = null; });
    }
  });
}

async function initializeProfile(s) {
  if (s.profileID || s.initializingProfile || s.broken || s.removed) return;
  s.initializingProfile = true;
  try {
    const [id] = await Promise.all([loadProfileID(s), loadControlURL(), s.settled]);
    s.profileID = id;
    s.profileProblem = "";
    sendInit(s);
    pushToPopups();
  } catch (e) {
    s.profileProblem = "The saved browser profile could not be loaded. Tailtab will retry without creating a replacement identity.";
    pushToPopups();
  } finally {
    s.initializingProfile = false;
  }
}
initializeProfile(main);

if (USE_ON_REQUEST) sessionsSettled = loadSessions().catch(() => {});
