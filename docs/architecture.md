# Architecture

Tailtab is three pieces: a WebExtension, a native-messaging host written in Go, and a loopback proxy the host runs. The extension never touches the network itself; it only decides which requests the browser should send to the proxy, and it authenticates them.

## The host

`cmd/tailtab` is one binary with two jobs.

- **`tailtab install` / `uninstall`** write and remove the native-messaging manifests (`com.stocist.tailtab.json`) where each browser looks for them. On macOS that is `~/Library/Application Support/<browser>/NativeMessagingHosts/`; on Linux `~/.config/<browser>/NativeMessagingHosts/` and `~/.mozilla/native-messaging-hosts/`; on Windows the two manifests (one per browser family) live in `%LOCALAPPDATA%\tailtab\` and `HKCU\Software\<vendor>\NativeMessagingHosts\com.stocist.tailtab` points at them. Edge and Zen/Firefox directories are created when missing; On macOS/Linux, Chrome, Chromium and Brave are registered when their profile root exists, creating `NativeMessagingHosts` when missing; Windows uses registry probes. The manifest records the absolute path of the binary. Zen reads Mozilla's directory and only that one.
- **Everything else** is host mode: the browser starts the binary with a couple of arguments of its own, and the host talks 4-byte little-endian length-prefixed JSON on stdin/stdout. Logging goes to stderr, which the browser captures; stdout carries the protocol and nothing else.

On `init` the host starts a `tsnet.Server` in a state directory of its own under the user's config directory (`~/Library/Application Support/tailtab/<profile-uuid>/` on macOS, `~/.config/tailtab/<profile-uuid>/` on Linux, `%AppData%\tailtab\<profile-uuid>\` on Windows), and watches Tailscale's IPN bus. Every change becomes a status event: node state, login URL, tailnet, device name and address, exit nodes, accounts, peers, health warnings, the proxy port and the proxy credential. The extension renders only what the host reports.

**Ordered status publication.** Initialization, asynchronous node callbacks, and command replies share one publication lock. Under it the host selects a monotonic node snapshot, applies its complete proxy guard, builds the event from that same snapshot, and writes the complete native-message frame. Serializing only frame bytes is insufficient: an older command reply must not follow a newer routing update. `PrepareStatus` deliberately applies the selected guard before a command reply is emitted, even if that node revision's callback has not arrived yet. The proxy replaces its suffix, exit-active flag, and subnet routes atomically, and every destination check reads one coherent snapshot. Revisions stay host-internal; the wire protocol is unchanged.

The UUID is generated once by the extension and kept in its `storage.local`. It is validated as a UUID before it becomes a path, and every profile gets its own directory: `tsnet` does not lock its state directory, and two nodes sharing one corrupt it silently. Deleting either the directory or the extension's storage orphans the node on the tailnet; log out first.

## The proxy

`internal/proxy` serves HTTP and SOCKS5 on one loopback listener, split by the first byte of each connection. Both resolve names using Tailscale's `UserDialPlan`, so known MagicDNS names resolve inside `tsnet`. The resolved IP must pass the current guard and have a Tailscale route; only that verified IP reaches the userspace netstack. No OS-connection fallback or second hostname lookup is allowed. TCP retains IPv4/IPv6 fallback. Names MagicDNS does not know go to the tailnet's DNS configuration first, and can still reach the machine's resolver when that configuration has no resolver for them; this resolver-query limitation is described in [security.md](security.md#known-gaps) and [tailscale-integration.md](tailscale-integration.md).

Both protocols require the credential described in [security.md](security.md), and both run every destination through the same guard before dialling: tailnet names and addresses only, or, while an exit node is carrying traffic, anything that is not private address space.

## The extension

One source tree serves both browsers; `scripts/build.sh` copies it into `extension/dist/chromium` and `extension/dist/firefox` with the matching manifest and stamps a build id into the files.

- **Chromium (Edge)** gets a PAC script through `chrome.proxy.settings`. The PAC says `PROXY 127.0.0.1:<port>` for tailnet destinations and `DIRECT` for everything else. Chromium cannot authenticate SOCKS5, so the proxy is reached over HTTP and the 407 challenge is answered from `webRequest.onAuthRequired`.
- **Firefox (Zen)** decides per request in `proxy.onRequest`, returning a SOCKS5 proxy with `proxyDNS: true` and the credential inline, followed by a terminating `null` to prevent fallback to browser-configured proxies, or `direct` for destinations outside the routing rules.

**Subnet routes.** The node accepts routes advertised by peers (`RouteAll`), and the status event carries every approved primary route as a CIDR. Both rules treat an address inside one as a tailnet destination: in the split tunnel it is proxied instead of going direct, and in exit mode it keeps going through the tailnet rather than being refused as private address space, which is what `tailscaled` does too. The PAC embeds the list, Firefox reads it per request, and the host's guard applies the same test before dialling. Routes match addresses only; a LAN name such as `nas.lan` reaches the tailnet only if the tailnet's DNS resolves it, which the browser cannot know in advance. Not every approved route is honoured: anything broader than /8 (IPv4) or /16 (IPv6), and anything overlapping loopback, link-local, multicast or the unspecified address, is dropped by the node and ignored by both rules, so a hostile route cannot turn the proxy on the user's own machine.

`extension/rules.js` is the single source of the routing rules; the PAC is generated from it. The host has the same rules in Go, and `testdata/tailnet-hosts.json` and `testdata/exit-mode-hosts.json` are tables of decisions both implementations are tested against, so they cannot drift apart unnoticed.

## Sessions

The extension runs every node as a *session*: one native port, one host process, one state directory, one proxy port and one credential, with its own status, saved rules, reconnect backoff and warnings. The browser profile has one, the default session, and on Chromium that is the only one.

On Firefox/Zen a container can be given a session of its own ([containers.md](containers.md)). Its record, a profile UUID and a hostname label, is kept in `storage.local` under `sessions`, keyed by the container's `cookieStoreId`, and is written before the host is started. Changes to that list are queued, one writer at a time, so two overlapping changes cannot store an identity other than the one a running node was created with. Its saved rules live under `rules:<cookieStoreId>`. `proxy.onRequest` picks the session from the request's `cookieStoreId` and from nothing else, then applies exactly the rule described above with that session's state. The host is unchanged: each session is an ordinary host started with its own profile UUID, and the label travels in the existing `browser` field.

The popup port follows one session. Its commands go to that session's host, and the status it receives is that session's. Every command names the session the popup was showing, and one that arrives after the view has moved is dropped. The tab-specific toolbar icon is the only other place a container session shows.

## Restarts and workers

Chromium may stop the extension's service worker at any time, and it keeps the extension's proxy setting across worker restarts and extension reloads while the host process does not survive either. Three rules keep that honest:

- A starting worker *parks* any proxy setting it finds: the same rules, pointed at an address that no system will open a TCP connection to (a multicast address, which the operating system refuses before anything is sent). Whatever the old setting pointed at belongs to an earlier life, but clearing it would send tailnet names to the public resolver until the new host is up; parked, they fail at once instead. The real setting is installed again once the new host is running.
- A proxy challenge that arrives before the new host has answered waits for it instead of declining; a challenge from a port this worker does not own is refused, and cancelled outright if it identifies itself as a Tailtab host, so no password dialog appears.
- A one-minute alarm reconnects a dead host even if the worker was asleep and lost its retry timer. For a live initialized host, it requests a bounded LocalAPI refresh so transient profile/state-read failures can recover without waiting for another bus event.

The extension keeps routing intent separately from live host status: the last confirmed tailnet suffix, subnet routes, exit-node selection, and whether routing was explicitly disabled. Only a **Running** status replaces those routing facts; empty recovery statuses cannot erase them. The durable snapshot contains no proxy port or credential, and takes precedence over incomplete session status at startup.

When the host dies, Chromium parks the proxy setting the same way rather than leaving it on a dead port. Firefox/Zen waits for the saved rules when its event page starts and routes matching requests to the unreachable parked target until the host reports **Running**. Both keep tailnet names and routed subnet addresses off the direct connection; ordinary public browsing in split mode is unaffected. A host-confirmed user disconnect or logout disables routing, and that disabled intent is remembered across worker restarts. While an exit node is selected, public proxy traffic remains blocked too.

The host publishes a saved exit-node selection as inactive before reporting **Running**, even if the peer is absent. Until the active account can be identified, or while an account change is in flight, it reports **Starting** instead. Identity read during a switch is discarded at completion; a failed post-switch profile read cannot reuse the previous account. An unexpected IPN stream failure marks the node **Disconnected**, blocks new proxy dials, closes the old watcher, and retries the subscription with bounded backoff. Restoration only applies a node offered by the active tailnet, retries after failure, and is serialized with explicit selections and account changes so a delayed restore cannot undo **None**.

**LocalAPI refresh ordering.** Account/selection generations reject reads crossing a command transition; a separate refresh sequence rejects older responses within the same generation. The newest started read wins, and a routing-related IPN notification invalidates in-flight reads before its callback can delay the next refresh. Failure of a newer read does not make an older response current again. After a successful exit-selection commit, the host releases the selection lock and performs a bounded status refresh: an online confirmation that arrived before the edit completed must not leave a healthy exit marked inactive. Missing, offline, mismatched, or failed confirmations keep the saved selection inactive; a concurrent newer selection or account change supersedes the reconciliation.

**Warnings distinguish live routing from restart protection.** A routing-snapshot write failure keeps a visible persistence warning and attention icon, but a working proxy remains **Connected** or **Connected via …**. Actual proxy failures still say **Connected, not routing**, and offline exits still say browsing is blocked. Successful proxy clears/parks retire their own obsolete errors or progress messages without clearing independent profile, routing-read, or persistence failures.

Chromium proxy-ownership changes are monitored separately from host status. Policy or another extension taking control immediately produces a routing warning; routing is reapplied only when control becomes available again, not after an explicit disconnect.

Every build stamps an id into the worker and the popup. When they differ, which happens after a rebuild until the extension is reloaded, the popup says so instead of silently sending commands the worker does not know.
