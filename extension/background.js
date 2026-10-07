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

let status = { state: "Disconnected", error: "", proxyPort: 0, tailnet: "", warnings: [], exitNode: "", exitNodes: [], exitNodeActive: false, accounts: [], peers: [], subnetRoutes: [] };

// Live status can be empty during recovery. Keep the last confirmed routing
// intent separately so a crash, login transition, or restart cannot erase it.
let routing = { tailnet: "", subnetRoutes: [], exitNode: "", enabled: true };
let routingReady = false;
let routingStorageFailed = false;
let routingReload = null;
function exitMode() {
  return !!routing.exitNode;
}
// Proxy-operation errors have a different lifetime from storage/profile errors.
let proxyProblem = "";
let routingReadProblem = "";
let profileProblem = "";
let persistenceProblem = "";
let rulesSaveRevision = 0;
// Keep the secret token only in memory: never storage, popup messages, or logs.
// It expires with the native host, so a persisted port-token pair is always stale.
let proxyToken = "";

let profileID = null;
let nativePort = null;
// Only a matching, host-confirmed stop/logout may disable retained routing.
let pendingStopState = "";
let initSent = false;
let reconnectDelay = RECONNECT_MIN_MS;
let reconnectTimer = null;
const popups = new Set();
// Prevent the startup stale-PAC sweep from erasing a fast host's fresh PAC.
let proxySettled = Promise.resolve();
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

// Register immediately so Gecko can wake the event page for a request.
if (USE_ON_REQUEST) {
  api.proxy.onRequest.addListener(
    function routeRequest(info) {
      // Firefox accepts a Promise: wait for the saved rules before deciding a
      // request that wakes a fresh event page, especially in exit mode.
      if (!routingReady) return proxySettled.then(() => routeRequest(info));
      if (!routing.enabled) return { type: "direct" };
      let host = "";
      try {
        host = new URL(info.url).hostname;
      } catch (e) {
        return { type: "direct" };
      }
      const proxied = routingStorageFailed || (exitMode()
        ? tailtabExitModeProxies(host, routing.subnetRoutes)
        : tailtabIsTailnetHost(host, routing.tailnet, routing.subnetRoutes));
      if (!proxied) return { type: "direct" };
      const running = status.state === "Running" && !!status.proxyPort;
      // Never reuse a dead port or send a live credential to the parked target.
      // proxyDNS also keeps tailnet names away from the public resolver.
      const via = {
        type: "socks",
        host: running ? "127.0.0.1" : PARKED_HOST,
        port: running ? status.proxyPort : PARKED_PORT,
        proxyDNS: true,
      };
      if (running && proxyToken) {
        via.username = PROXY_USER;
        via.password = proxyToken;
      }
      // A terminating null prevents fallback to the browser's default proxy.
      return [via, null];
    },
    { urls: ["<all_urls>"] }
  );
}

// asyncBlocking allows a newly awakened worker to wait without showing a
// Chromium proxy-password dialog.
const AUTH_WAIT_MS = 8000;

let statusWaiters = [];

function whenHostAnswers(timeoutMs) {
  if (status.proxyPort && proxyToken) return Promise.resolve();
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
async function proxyAuthAnswer(details) {
  if (!details || details.isProxy !== true) return {};
  const challenger = details.challenger || {};
  if (String(challenger.host) !== "127.0.0.1") return {};

  if (!proxyToken || !status.proxyPort) {
    connect();
    await whenHostAnswers(AUTH_WAIT_MS);
  }
  if (!proxyToken || !status.proxyPort) return {};

  if (Number(challenger.port) !== Number(status.proxyPort)) {
    // A stale PAC can challenge from an old port. Reinstall current settings and
    // trust neither process; cancel stale tailtab realms to suppress Chromium's
    // dialog, but decline other loopback proxies so their login still works.
    console.warn("tailtab: a proxy challenge came from port " + challenger.port + ", but our proxy is on " + status.proxyPort + "; reinstalling the proxy settings");
    applyProxy();
    return details.realm === PROXY_REALM ? { cancel: true } : {};
  }
  return { authCredentials: { username: PROXY_USER, password: proxyToken } };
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

async function applyProxy() {
  if (USE_ON_REQUEST) return;
  await proxySettled;
  if (status.state !== "Running" || !status.proxyPort || !routing.enabled) return;
  const revision = ++proxyRevision;
  proxyProblem = "Updating the browser's proxy configuration. Routing is not confirmed yet.";
  pushToPopups();

  const control = await new Promise((resolve) =>
    chrome.proxy.settings.get({}, (v) => resolve(v && v.levelOfControl))
  );
  if (revision !== proxyRevision || status.state !== "Running" || !routing.enabled) return;
  const port = status.proxyPort;
  // Do not fight policy or another extension for proxy ownership.
  if (control === "not_controllable" || control === "controlled_by_policy" || control === "controlled_by_other_extensions") {
    proxyProblem =
      control !== "controlled_by_other_extensions"
        ? "Proxy settings are locked by policy, so tailtab cannot route tailnet traffic."
        : "Another extension controls the proxy settings, so tailtab cannot route tailnet traffic.";
    pushToPopups();
    return;
  }
  // Report PAC build failures rather than claiming traffic is routed.
  let pac;
  try {
    pac = tailtabBuildPac(port, routing.tailnet, exitMode(), routing.subnetRoutes);
  } catch (e) {
    proxyProblem = "tailtab could not build a proxy script, so tailnet traffic is not routed: " + e.message;
    pushToPopups();
    return;
  }

  // proxy.settings.set reports rejection only through runtime.lastError during
  // its callback; missing it would falsely report a routed connection.
  const failure = await writeProxySetting(revision, {
    mode: "pac_script",
    pacScript: { data: pac, mandatory: true }, // a failing PAC blocks, never falls back to DIRECT
  });
  if (revision !== proxyRevision) return;
  if (failure) {
    proxyProblem = "The browser rejected tailtab's proxy configuration, so tailnet traffic is not routed: " + failure;
    pushToPopups();
    return;
  }
  proxyProblem = "";
  pushToPopups();
}

async function clearProxy() {
  if (USE_ON_REQUEST) return;
  const revision = ++proxyRevision;
  const failure = await writeProxySetting(revision, null);
  if (revision !== proxyRevision) return;
  proxyProblem = failure ? "The browser could not clear tailtab's proxy configuration: " + failure : "";
  pushToPopups();
}

// A policy/extension can take proxy ownership without a host status change.
// Report loss immediately; retry only once ownership becomes available again.
if (!USE_ON_REQUEST && api.proxy.settings.onChange) {
  api.proxy.settings.onChange.addListener((change) => {
    if (!change || change.incognitoSpecific) return;
    const control = change.levelOfControl;
    if (control === "controlled_by_this_extension") return;
    if (control === "not_controllable" || control === "controlled_by_other_extensions") {
      proxyRevision++; // A delayed successful write cannot hide lost ownership.
      if (routing.enabled && status.state === "Running") {
        proxyProblem = control === "not_controllable"
          ? "Proxy settings are locked by policy, so tailtab cannot route tailnet traffic."
          : "Another extension controls the proxy settings, so tailtab cannot route tailnet traffic.";
        pushToPopups();
      }
      return;
    }
    if (control === "controllable_by_this_extension" && routing.enabled) {
      if (status.state === "Running") applyProxy();
      else if (routingReady) parkProxy();
    }
  });
}

// When the host disappears unexpectedly, keep the rules but point them at an
// unreachable address. Tailnet names then cannot leak to public DNS, and exit
// mode remains a kill switch until the host returns.
// Use 0.0.0.1 because another process can bind a loopback port, especially on
// Windows, while this address fails immediately on every platform.
const PARKED_HOST = "0.0.0.1";
const PARKED_PORT = 1;
async function parkProxy() {
  if (USE_ON_REQUEST || status.state === "Running" || !routing.enabled) return;
  const revision = ++proxyRevision;
  const control = await new Promise((resolve) =>
    chrome.proxy.settings.get({}, (v) => resolve(v && v.levelOfControl))
  );
  if (revision !== proxyRevision || status.state === "Running" || !routing.enabled) return;
  if (control === "not_controllable" || control === "controlled_by_policy" || control === "controlled_by_other_extensions") return;
  let pac;
  try {
    pac = routingStorageFailed
      ? 'function FindProxyForURL(url, host) { return "PROXY 0.0.0.1:1"; }'
      : tailtabBuildPac(PARKED_PORT, routing.tailnet, exitMode(), routing.subnetRoutes, PARKED_HOST);
  } catch (e) {
    // Keep the existing mandatory PAC rather than opening direct traffic.
    proxyProblem = "tailtab could not park its proxy configuration: " + e.message;
    pushToPopups();
    return;
  }
  const failure = await writeProxySetting(revision, { mode: "pac_script", pacScript: { data: pac, mandatory: true } });
  if (revision !== proxyRevision) return;
  proxyProblem = failure ? "The browser rejected tailtab's proxy configuration: " + failure : "";
  pushToPopups();
}

// Chromium persists PAC settings across worker restarts, but the native host
// does not survive. Park any inherited PAC until the new host is Running.
async function dropStaleProxy() {
  const inherited = routing;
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
    const local = await api.storage.local.get("rules");
    let st = local && local.rules;
    if (!st || typeof st !== "object") {
      const saved = api.storage.session && await api.storage.session.get("status");
      st = saved && saved.status;
    }
    // A fast host or confirmed user stop must win over an older snapshot.
    if (routing === inherited) {
      if (st && typeof st === "object") {
        routing = {
          tailnet: typeof st.tailnet === "string" ? st.tailnet : "",
          subnetRoutes: Array.isArray(st.subnetRoutes) ? st.subnetRoutes : [],
          exitNode: typeof st.exitNode === "string" ? st.exitNode : "",
          enabled: st.enabled !== false,
        };
        if (status.state === "Disconnected") {
          status = Object.assign({}, status, { tailnet: routing.tailnet, subnetRoutes: routing.subnetRoutes, exitNode: routing.exitNode });
        }
      }
      routingReadProblem = "";
      routingStorageFailed = false;
    }
  } catch (e) {
    if (routing === inherited) {
      // Do not guess split mode or overwrite unreadable saved exit/subnet rules.
      routingStorageFailed = true;
      routingReadProblem = "Saved routing rules could not be loaded. Browsing is blocked until storage recovers or the host confirms its routing state.";
      pushToPopups();
    }
  }
  if (status.state === "Running" && status.proxyPort) return;
  if (routing.enabled) await parkProxy();
  else await clearProxy();
}

// Browsers report a host that is absent, or that refuses this copy, only as text.
let hostProblem = "";
function hostProblemFrom(message) {
  if (/not found|No such native application/i.test(message)) return "missing";
  if (/forbidden/i.test(message)) return "forbidden";
  return "";
}

function connect() {
  if (nativePort) return;
  try {
    nativePort = api.runtime.connectNative(HOST_NAME);
  } catch (e) {
    scheduleReconnect(String(e));
    return;
  }
  initSent = false;
  nativePort.onMessage.addListener(onHostMessage);
  nativePort.onDisconnect.addListener(() => {
    const err = api.runtime.lastError;
    nativePort = null;
    initSent = false;
    pendingStopState = ""; // A replacement host cannot confirm a lost command.
    const why = err && err.message ? err.message : "The tailtab host stopped.";
    hostProblem = hostProblemFrom(why);
    // Never offer a dead host's credential to whatever takes its port next.
    proxyToken = "";
    setStatus({
      state: "Disconnected",
      error: why,
      proxyPort: 0,
      tailnet: status.tailnet,
      warnings: [],
      // Retain the selection for fail-closed exit routing after reconnection.
      exitNodes: status.exitNodes,
      exitNode: status.exitNode,
      exitNodeActive: false,
    });
    scheduleReconnect(why);
  });
  sendInit();
}

function scheduleReconnect(why) {
  if (reconnectTimer) return;
  const delay = reconnectDelay;
  reconnectDelay = Math.min(reconnectDelay * 2, RECONNECT_MAX_MS);
  console.warn("tailtab: reconnecting in " + delay + "ms:", why);
  reconnectTimer = setTimeout(() => {
    reconnectTimer = null;
    connect();
  }, delay);
}

let controlURL = "";

function sendInit() {
  if (!nativePort || initSent || !profileID) return;
  initSent = true;
  const msg = { cmd: "init", profileID: profileID, browser: BROWSER };
  if (controlURL) msg.controlURL = controlURL;
  nativePort.postMessage(msg);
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

function send(cmd, extra) {
  if (!nativePort) {
    connect();
    return false;
  }
  try {
    nativePort.postMessage(Object.assign({ cmd: cmd }, extra || null));
    return true;
  } catch (e) {
    console.error("tailtab: sending " + cmd + " failed:", e);
    return false;
  }
}

function onHostMessage(msg) {
  if (!msg || typeof msg !== "object") return;
  // Reset only after a host response. connectNative reports later through
  // onDisconnect, so resetting in connect() races and defeats backoff.
  reconnectDelay = RECONNECT_MIN_MS;
  hostProblem = "";
  if (msg.event === "error") {
    // A rejected stop is not permission to clear a later failure's routing.
    pendingStopState = "";
    status = Object.assign({}, status, { error: msg.error || "unknown error" });
    pushToPopups();
    return;
  }
  if (msg.event !== "status") return;

  // Keep the rotating token outside status because status is sent to popups.
  proxyToken = msg.proxyToken || "";
  if (proxyToken && msg.proxyPort) wakeStatusWaiters();

  setStatus({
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
function setStatus(next) {
  const previous = status;
  status = next;
  saveStatus();

  const wasRunning = previous.state === "Running";
  const isRunning = next.state === "Running";
  const stoppedByUser = pendingStopState && next.state === pendingStopState;
  if (isRunning) {
    routingReadProblem = "";
    routingStorageFailed = false;
    routing = { tailnet: next.tailnet || "", subnetRoutes: next.subnetRoutes || [], exitNode: next.exitNode || "", enabled: true };
    // Rewrite whenever an embedded PAC input changes.
    if (
      !wasRunning ||
      next.proxyPort !== previous.proxyPort ||
      next.tailnet !== previous.tailnet ||
      next.exitNode !== previous.exitNode ||
      !sameList(next.subnetRoutes, previous.subnetRoutes)
    ) {
      applyProxy();
    }
  } else if (stoppedByUser) {
    // Only host-confirmed, explicit stops disable the retained rules.
    routingReadProblem = "";
    routingStorageFailed = false;
    routing = Object.assign({}, routing, { enabled: false });
    clearProxy();
  } else if (wasRunning) {
    parkProxy();
  }
  if (stoppedByUser) pendingStopState = "";
  saveRulesSnapshot();
  pushToPopups();
}

// Only the popup page may drive the host; a content script added later must not.
function fromPopup(sender) {
  return !!sender && sender.id === api.runtime.id && typeof sender.url === "string" &&
    sender.url.split(/[?#]/)[0] === api.runtime.getURL("popup.html");
}

api.runtime.onConnect.addListener((port) => {
  if (port.name !== "popup" || !fromPopup(port.sender)) return;
  popups.add(port);
  port.onDisconnect.addListener(() => popups.delete(port));
  port.onMessage.addListener((msg) => {
    if (!msg || !msg.cmd) return;
    switch (msg.cmd) {
      case "up":
        pendingStopState = "";
        send("up");
        break;
      case "down":
        // Wait for host confirmation so a failed command cannot clear routing.
        pendingStopState = "Stopped";
        if (!send("down")) pendingStopState = "";
        break;
      case "logout":
        pendingStopState = "NeedsLogin";
        if (!send("logout")) pendingStopState = "";
        break;
      case "exitnode":
        send("exitnode", { id: typeof msg.id === "string" ? msg.id : "" });
        break;
      case "switch":
        send("switch", { id: typeof msg.id === "string" ? msg.id : "" });
        break;
      case "addaccount":
        loadControlURL().then((url) => {
          send("addaccount", url ? { controlURL: url } : null);
        });
        break;
      case "status":
        send("status");
        break;
      case "reconnect":
        connect();
        break;
    }
    pushToPopups();
  });
  pushToPopups();
});

function iconState() {
  const st = status;
  if (!nativePort || st.state === "Disconnected") return "attention";
  if (st.state === "Running") {
    if (proxyProblem || routingReadProblem || profileProblem) return "blocked";
    if (st.exitNode && !st.exitNodeActive) return "blocked";
    // Persistence affects restart protection, not the working live proxy.
    if (persistenceProblem) return "attention";
    return "connected";
  }
  if (st.state === "NeedsLogin" || st.state === "NeedsMachineAuth" || st.state === "Starting") return "attention";
  return "idle";
}

let shownIcon = "";
function updateIcon() {
  const next = iconState();
  if (next === shownIcon) return;
  shownIcon = next;
  const action = api.action || api.browserAction;
  if (!action || !action.setIcon) return;
  const path = {};
  for (const size of [16, 32, 48, 128]) path[size] = "icons/" + next + "/icon" + size + ".png";
  try {
    const r = action.setIcon({ path: path });
    if (r && r.catch) r.catch(() => {});
  } catch (e) {
    // Icon failures must not affect routing.
  }
}

function pushToPopups() {
  updateIcon();
  const payload = {
    status: status,
    proxyProblem: proxyProblem || routingReadProblem || profileProblem,
    persistenceProblem: persistenceProblem,
    browser: BROWSER, connected: !!nativePort, hostProblem: hostProblem, build: BUILD,
  };
  for (const port of popups) {
    try {
      port.postMessage(payload);
    } catch (e) {
      popups.delete(port);
    }
  }
}

// Persist routing facts, never the token, so a post-restart stale PAC can be
// parked without leaking custom names or disabling exit mode.
function saveRulesSnapshot() {
  // Startup may still be reading the previous snapshot. Do not overwrite it
  // with empty NoState/Starting data before those rules have been recovered.
  if (!routingReady || routingStorageFailed) return;
  const revision = ++rulesSaveRevision;
  const failed = () => {
    if (revision !== rulesSaveRevision) return;
    persistenceProblem = "Routing rules could not be saved. Keep this browser open until storage recovers; restart protection may be incomplete.";
    pushToPopups();
  };
  try {
    Promise.resolve(api.storage.local.set({ rules: routing })).then(() => {
      if (revision === rulesSaveRevision && persistenceProblem) {
        persistenceProblem = "";
        pushToPopups();
      }
    }, failed);
  } catch (e) {
    failed();
  }
}

function saveStatus() {
  try {
    if (api.storage && api.storage.session) {
      const saved = api.storage.session.set({ status: status });
      if (saved && saved.catch) saved.catch(() => {}); // The durable rules are authoritative.
    }
  } catch (e) {
  }
}

// Regenerating the profile ID creates a new node and requires a fresh login.
async function loadProfileID() {
  const stored = await api.storage.local.get("profileID");
  if (stored && stored.profileID) return stored.profileID;
  const id = crypto.randomUUID();
  await api.storage.local.set({ profileID: id });
  return id;
}

// Settle inherited proxy state before accepting a fresh host PAC.
proxySettled = dropStaleProxy().catch(() => {}).then(() => {
  routingReady = true;
  saveRulesSnapshot();
});

// Chromium keeps the service worker alive while this native port is open.
connect();

// Register at top level so startup events can wake the worker and native host.
api.runtime.onStartup.addListener(connect);
api.runtime.onInstalled.addListener(connect);

// The top-level alarm listener replaces reconnect timers lost during MV3 sleep.
if (api.alarms) {
  api.alarms.create(HEARTBEAT_ALARM, { periodInMinutes: HEARTBEAT_MINUTES });
  api.alarms.onAlarm.addListener((alarm) => {
    if (!alarm || alarm.name !== HEARTBEAT_ALARM) return;
    if (!nativePort) connect();
    else if (initSent) send("status"); // Recover transient profile/LocalAPI failures without another bus event.
    if (!profileID) initializeProfile();
    if (routingStorageFailed && !routingReload) {
      routingReload = dropStaleProxy().then(() => {
        saveRulesSnapshot();
        pushToPopups();
      }).catch(() => {}).finally(() => { routingReload = null; });
    }
  });
}

let initializingProfile = false;
async function initializeProfile() {
  if (profileID || initializingProfile) return;
  initializingProfile = true;
  try {
    const [id] = await Promise.all([loadProfileID(), loadControlURL(), proxySettled]);
    profileID = id;
    profileProblem = "";
    sendInit();
    pushToPopups();
  } catch (e) {
    profileProblem = "The saved browser profile could not be loaded. Tailtab will retry without creating a replacement identity.";
    pushToPopups();
  } finally {
    initializingProfile = false;
  }
}
initializeProfile();
