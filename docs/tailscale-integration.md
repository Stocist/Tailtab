# Tailscale integration and release checks

Tailtab pins `tailscale.com v1.106.4`. The integration was checked against Tailscale's official documentation and the source/API comments in that exact module version, rather than assuming that a system VPN and an embedded userspace proxy have identical behavior.

## References used

- [tsnet](https://tailscale.com/kb/1244/tsnet): embedded nodes, userspace networking, interactive authentication, and server lifecycle.
- [Exit nodes](https://tailscale.com/kb/1103/exit-nodes): explicit selection, subnet-route precedence, and fail-close behavior for unavailable/expired connectors.
- [LocalAPI Go client](https://pkg.go.dev/tailscale.com@v1.106.4/client/local): `ProfileStatus`, `SwitchProfile`, `SwitchToEmptyProfile`, `WatchIPNBus`, and watcher cleanup.
- [tsdial](https://pkg.go.dev/tailscale.com@v1.106.4/net/tsdial#Dialer.UserDialPlan): route classification and the warning against resolving a name again between planning and dialing.
- [atomicfile](https://pkg.go.dev/tailscale.com@v1.106.4/atomicfile): staged/synced replacement, including Windows ACL-preserving replacement. Tailscale's own `ipn/store` uses this helper too.

`tsdial`, the `tsnet.Sys()` dialer hooks, `net/socks5`, the IPN bus subscription bits, and `atomicfile` are lower-level/version-sensitive dependencies. Recheck their implementation and run these regressions when upgrading Tailscale; compilation alone is not sufficient.

## How the implementation follows those contracts

- Each browser profile starts its own `tsnet.Server` and private state directory; it does not configure a system-wide VPN. Login uses the coordination server's interactive URL, and `Close` cancels the subscription and closes the embedded server.
- A profile switch does not make old account metadata authoritative for the new node. Reads made during a transition cannot confirm its identity. On completion the account identity is cleared, and routing remains Starting until a post-transition profile read succeeds. Empty login profiles have no ID until persisted, as documented by `SwitchToEmptyProfile`. A live-host heartbeat retries transient profile reads without needing a new IPN event.
- IPN subscriptions request initial state/status/health/preferences. Unexpected EOF/error closes the old watcher, marks the node Disconnected/inactive, invalidates pending reads, and retries with bounded exponential backoff (1–30 seconds). Shutdown cancels retry waits. Only fresh initial/state notifications permit recovery; a cached command response cannot reopen routing without monitoring.
- Exit intent is remembered separately from availability. An unavailable selected exit stays selected and inactive. Approved subnet routes still take precedence over exit routing. Tailtab deliberately leaves local private destinations direct in the browser; this is a documented browser-proxy policy, not Tailscale's default system-wide LAN policy.
- The proxy checks the original destination, unmaps IPv4-mapped literals before `UserDialPlan`, rejects destinations with no Tailscale route, checks the resolved address against its current guard, and passes only the verified IP to the userspace netstack. It never re-resolves a name or falls back to an OS socket if routes change. TCP races verified IPv4/IPv6 candidates with a fallback delay; UDP also uses the verified userspace path. Planning provides one candidate per family, not exhaustive same-family DNS address retries.
- Since Tailscale 1.106 the planner resolves a name MagicDNS does not know through the tailnet's DNS configuration first (search domains, split DNS, global nameservers, or the exit node's DNS proxy; see [`tsnet.Server.LookupIP`](https://pkg.go.dev/tailscale.com@v1.106.4/tsnet#Server.LookupIP)). A name that configuration has no resolver for still falls back to the system resolver. Tailtab prevents connection fallback, not every possible DNS query outside the tailnet. Real-browser DNS/WebRTC checks remain necessary.
- Since Tailscale 1.106 the first status on an IPN bus subscription carries peers only for watchers that subscribe to peer changes. Tailtab does not, so it takes only the node's own state from that message and reads exit nodes, peers and subnet routes from LocalAPI. A missing peer list is never published as a tailnet without routes.
- Since Tailscale 1.106 the SOCKS5 relay waits for both directions of a tunnel and passes an end-of-stream on as a half-close. Tailtab's wrapper around the browser's connection forwards that half-close, so a response that ends when the server closes still ends for the browser.
- Tailscale 1.106 adds health warnings for a selected exit node that has left the tailnet, stopped offering exit service, or stopped responding. They reach the popup with the other warnings and do not change Tailtab's own selected-but-inactive handling.
- State replacement uses Tailscale's `atomicfile.WriteFile` with private permissions. Failed staging leaves the old selection intact; an empty legacy exit-selection file is treated as corruption, not None. Explicit None removes the file. Unreadable coordination pins/account state are not treated as permission to repoint existing accounts.
- The host rejects a control-provided MagicDNS suffix that is itself a public suffix (`co.uk`, `github.io`, etc.) before publishing browser rules. This is hardening beyond Tailscale's normal trusted-control-plane model, not a guarantee against a malicious coordination server.

## Regression and acceptance checks

Automated checks cover account-read failures during successful/failed switches; stream EOF, retry failures and cancellation; process-local failed-write injection; resolved-IP/private-address refusals; route revocation during DNS; IPv4/IPv6 fallback and losing-connection cleanup; SOCKS5 half-close in both directions; a peerless initial bus status; suffix validation; native publication order; and browser proxy-ownership loss/recovery.

Run `./scripts/test.sh`, repeated shuffled `go test -race ./...`, the proxy/framing fuzz targets, and the built-host smoke test. Test Windows/Linux builds as well as macOS, including native Windows tests in CI (cross-compilation is not runtime coverage).

Before calling a release stable, test real Chrome/Edge and Firefox/Zen profiles against a test tailnet: saved/offline/removed exits, account switches, host and browser restarts, subnet routes, DNS/WebRTC behavior, private windows, extension conflicts, and upgrading both host and extension. Automated mocks and a login-URL smoke test do not constitute that sign-off.
