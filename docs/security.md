# Security

## The proxy credential

The proxy listens on loopback, where every program on the machine can reach it. It therefore requires a credential: the username `tailtab` and a token of 32 random bytes that the host generates at startup and sends to the extension in every status event. Without it, any local process could open the port and browse the tailnet as this browser profile.

- **HTTP** (Edge, and anything using the listener as an HTTP proxy): the request must carry `Proxy-Authorization: Basic base64("tailtab:<token>")`, on CONNECT and on plain requests both. Anything else gets `407 Proxy Authentication Required`, before any destination check, so the 407 is not an oracle for the guard. Credentials are compared in constant time. The header is stripped before a request is forwarded.
- **SOCKS5** (Zen): username and password in the RFC 1929 handshake. A client that offers "no authentication" is refused. The handshake has a 30-second deadline. Credentials are compared in constant time here too, by Tailscale's `socks5` package since 1.106.

The token changes every time the host process starts. The extension keeps it in memory and nowhere else, not `storage.local`, not `storage.session`, not the popup, not a log line, and drops it the moment the host disconnects. A restarted worker always meets a new host with a new port and a new token.

Each container node has its own host, port and token, held the same way. A request gets the token of the node its container belongs to and no other.

This protects the loopback proxy from unauthenticated callers; it is not an OS sandbox. A program that can read this user's Tailscale state/key files or execute the host against that state is outside this protection. Browser-profile separation does not isolate mutually untrusted programs running as the same OS user.

To check by hand while a browser is connected, take the port from the popup:

```sh
curl -x http://127.0.0.1:<port> http://server/                       # 407
curl -x http://127.0.0.1:<port> -U tailtab:<token> http://server/    # proxied
```

## The destination guard

The listener blocks new dials while node state, monitoring, or account identity is unconfirmed. When Running, it only dials what the tailnet can serve: single-label MagicDNS names, `*.ts.net`, this node's own MagicDNS suffix (validated as a real multi-label DNS name and matched only on a label boundary), addresses in `100.64.0.0/10` or `fd7a:115c:a1e0::/48`, and addresses inside a subnet a peer routes for the tailnet (the approved primary routes reported by the node; a malformed route is dropped, never widened, and so is any route broader than /8 or /16 or overlapping loopback, link-local, multicast or the unspecified address). Loopback, link-local and multicast are refused before the routes are consulted, whatever they say. An address carrying a zone (`fe80::1%en0`) is refused outright in both modes: no range check matches a zoned address. Everything else is refused with `403` (HTTP) or a SOCKS failure reply. After Tailscale resolves a name, the resulting IP is checked again and must have a Tailscale route. The final dial goes directly to the userspace network stack, never back through a hostname resolver or an OS-network fallback. A public hostname resolving to an unrouted private address is therefore refused too.

While an exit node is selected *and online*, the guard flips to allow any public destination and refuse loopback, link-local and private address space, which would otherwise be dialled on the exit node's own network. Routed subnets stay allowed in exit mode: they belong to the tailnet, not to the exit node's LAN. Selected but offline keeps the tailnet-only guard, so traffic is blocked rather than sent out of the machine directly while the browser believes it is behind the exit node. On Chromium the PAC is installed as mandatory, so a script failure blocks traffic rather than falling back to a direct connection.

## Extension permissions

- `nativeMessaging`, `proxy`, `storage`, `alarms`: the host, the proxy configuration, the profile ID, and the reconnect heartbeat.
- On Firefox/Zen only: `cookies`, for [container nodes](containers.md). It is what lets the extension see which container a tab is in and open a login page in that container. Tailtab does not read, write or list any cookie. It does not ask for `contextualIdentities`: that permission switches container tabs on, and locks the setting, in every browser the extension is installed in.
- On Edge only: `webRequest`, `webRequestAuthProvider` and `host_permissions: <all_urls>`. `onAuthRequired` is the only way to answer a proxy's 407 in Manifest V3 and needs all three. The listener answers a challenge only when it comes from a proxy at `127.0.0.1` on the port this host is using, returns nothing for every other challenge, and never reads or modifies request content. Zen needs none of this because Firefox passes SOCKS credentials directly.

## What the popup opens

The login URL comes from the coordination server. The host drops one that is not `https` on the pinned server's host (Tailscale's login host for the default), and the popup opens nothing but `https`. A machine's name is opened only as a bare tailnet host: no credentials, port or path, and it must pass the split-tunnel rule. An account picture loads only over `https` from a public host. The background worker accepts commands only from a port opened by the popup page.

## Logging

`tsnet` uploads its logs to `log.tailscale.com` and there is no supported way to turn that off: the uploader is built unconditionally and neither documented off-switch applies to `tsnet`. Tailtab does not work around it. The host's own logging goes to stderr and never includes the proxy credential.

## While the host is unavailable

After a crash or at worker start, the extension retains the last confirmed routing rules rather than replacing them with empty host status. Chromium parks its mandatory PAC on an unreachable address; Firefox/Zen waits for the saved rules at event-page startup and returns an unreachable SOCKS proxy with a terminating `null`, preventing fallback to a browser-configured proxy. The unreachable address is a multicast address (`224.0.0.1`). A loopback port could be taken by another program, and an ordinary or `0.0.0.0/8` address can leave the machine (Linux routes `0.0.0.0/8` to the default gateway), where whoever answers would be treated as the proxy. A TCP connection to a multicast address is refused by the operating system itself before anything is sent. Tailnet names and routed subnet addresses stay off the direct connection, and a selected exit node keeps public proxy traffic blocked as well.

No old proxy port or token is restored. If the IPN monitoring stream ends unexpectedly, the host marks routing Disconnected/inactive, invalidates outstanding reads, closes the old watcher, and retries its subscription with bounded backoff. New proxy dials stay blocked until fresh status and account identity have been confirmed.

If saved routing rules cannot be read, browser proxy traffic is conservatively blocked and the snapshot is left untouched; a heartbeat retries the read, and a fresh host-confirmed routing state can recover it. Failed writes are reported separately from proxy-configuration success because restart protection may be incomplete. An unreadable or empty/corrupt native exit-selection file keeps the host in **Starting**, rather than being interpreted as **None**. State writes use the same staged, synced atomic replacement helper as Tailscale's file store; a rejected write does not truncate the prior selection.

Browser proxy writes are serialized and older asynchronous callbacks are discarded. The host likewise discards status reads that crossed an account/selection change, and delayed preferences cannot replace confirmed exit-node intent. Account identity learned while a switch is in flight is not valid after that switch; a failed post-switch profile read leaves routing paused. Independently sequenced refreshes prevent an older LocalAPI response from overwriting a newer response within the same account; routing notifications invalidate outstanding reads immediately, and a failed newer read does not revive an older result. Changed node snapshots carry host-internal revisions. A single publication lock covers snapshot selection, atomic guard replacement, event construction, and the complete frame write for callbacks, initialization, and command replies. An older command reply cannot be written after a newer routing snapshot, and a reply cannot report a guard revision that it has not applied. Destination checks read a coherent suffix/exit-mode/subnet snapshot. Revisions are not native-message protocol fields.

Profile-read warnings are tracked separately from routing and persistence problems. A successful retry clears that warning without masking another failure. Persistence warnings describe incomplete restart protection, not a failure of a working live proxy; the popup retains **Connected** or **Connected via …**, with an attention indicator and the warning still visible. A successful clear or park retires only its superseded proxy-operation warning. The saved exit-node intent remains selected-but-inactive while the host restores preferences, including when the peer has disappeared entirely. Explicit selections reconcile authoritative status after the intent is saved and the selection lock is released, so an early online confirmation is not lost. Reconciliation failures keep a newly selected exit inactive rather than assuming it is carrying traffic. Only a host-confirmed, explicit disconnect or logout disables the retained routing rules. This covers traffic handled by the browser's proxy API, not WebRTC or other non-proxied traffic.

The browser rules normalize hexadecimal IPv4-mapped IPv6 addresses before route checks, matching the host's `netip.Addr.Unmap`; URL canonicalization must not bypass the profile's tailnet or subnet routing.

The local pre-release review and its reproducible checks are recorded in [security-review.md](security-review.md).

## Known gaps

- Tailscale's route planner resolves a name not known to MagicDNS through the tailnet's DNS configuration first, and falls back to the system resolver when that configuration has no resolver for it. Connection fallback outside Tailscale is blocked, but that does not eliminate resolver-query leakage; see [tailscale-integration.md](tailscale-integration.md).
- Public-suffix control values such as `co.uk` are rejected by the host before browser rules are published. The configured coordination server remains a trust boundary: suffix filtering does not protect against arbitrary malicious peer/route data from that server.
- Deleting an account is not offered: Tailscale's `DeleteProfile` reports success for an id that does not exist, so the UI could not tell a no-op from a deletion.
