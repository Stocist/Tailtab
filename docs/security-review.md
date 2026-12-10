# Local pre-release security review

Scope: the `fix/fail-closed-routing` branch, starting at `35701d6`. This review is a local code/test audit, not an independent penetration test or a stable-release certification. No host installation, store publication, or remote push was performed.

## Round 1: browser lifecycle and persistence

Controlled callback ordering and storage failures exposed these follow-up issues:

- A delayed Chromium park could overwrite a recovered host's proxy, and a delayed apply could undo a confirmed disconnect. Proxy writes are now serialized and stale operations are discarded.
- A rejected routing snapshot read could silently replace saved exit/subnet rules with empty split mode. Failed reads now block conservatively, leave the snapshot untouched, and retry on the heartbeat.
- Profile-ID read errors now retry without generating a replacement identity. A follow-up reproduction found that Firefox retained this warning after a successful retry; profile-read errors now have their own state, cleared on recovery without hiding independent routing or persistence failures. Regression coverage checks the actual popup state and toolbar icon, not just whether `init` was sent.
- Persistence errors are caught and remain visible even when Chromium proxy setup succeeds.
- The policy check now recognizes Chromium's actual `not_controllable` value.

Regression coverage includes delayed get/set callbacks, disabled snapshots, fresh host recovery, failed writes, and 250 seeded crash/recovery transitions. Persisted status/rules are checked for credential disclosure.

## Round 2: host concurrency and routing boundaries

Concurrent LocalAPI reads exposed an old-account status response overwriting a completed switch. Delayed prefs could also resurrect a cleared exit or replace a confirmed choice. Routing generations now reject reads crossing a lifecycle change, while per-account confirmed intent is authoritative, including explicit None. Queued restoration is tested against a simultaneous clear.

Unreadable exit-selection files keep routing paused and retry on a later update. A missing file is distinguished from an I/O error.

A reported follow-up identified a pre-existing native callback ordering race: an older callback could finish after a newer one and restore stale exit-active/suffix/subnet guard state. Changed node snapshots now receive monotonically increasing, host-internal revisions under the node mutex. The backend serializes the complete callback guard updates and proxy initialization, rejects older revisions, and can take the latest committed snapshot when delivery was delayed. Tests delay an older callback until a newer inactive callback has completed and also exercise 128 concurrent callback deliveries. These demonstrate guard-state ordering and its fix; actual traffic leakage was not demonstrated.

Browser URL parsing also exposed a routing mismatch: `::ffff:100.64.0.1` becomes `::ffff:6440:1`. Both browser rules and generated PAC scripts now unmap compressed/expanded hexadecimal IPv4-mapped IPv6. Shared browser/Go fixtures cover tailnet, subnet, loopback, private, link-local, reserved, and public cases.

## Round 3: fuzzing and regression verification

Three bounded local fuzz campaigns cover:

- Proxy authorization parsing and credential matching.
- Literal-address destination policy, including zoned/mapped addresses and hostile route advertisements.
- Native-message JSON framing and recovery after malformed bodies.

All passed; the initial campaigns executed about 629,000 inputs in total. This is evidence against those tested failures, not a proof that every security boundary is sound.

Reproducible checks:

```sh
./scripts/test.sh
go test -race -shuffle=on -count=15 ./...
go test ./internal/proxy -run '^$' -fuzz '^FuzzProxyAuthorization$' -fuzztime=10s -parallel=2
go test ./internal/proxy -run '^$' -fuzz '^FuzzDestinationGuard$' -fuzztime=10s -parallel=2
go test ./internal/nm -run '^$' -fuzz '^FuzzJSONFrameRecovery$' -fuzztime=10s -parallel=2
go run golang.org/x/vuln/cmd/govulncheck@latest -show verbose ./...
```

The full extension suite passes on Node 22 as well as the local Node 26 runtime. The native host builds and passes the live macOS smoke test; Linux and Windows cross-compilation is checked separately, not represented as runtime/browser validation.

## Round 4: ordered publication and warning semantics

The callback revision fix did not originally cover command replies or outbound frame order. Two additional issues reproduced on both the original base and the branch:

- An old command reply delayed after snapshot construction could be emitted after a newer callback frame. Replaying the frames through both browser harnesses changed a newly approved subnet from proxied to direct, although the host guard retained that subnet.
- A command reply could sample a newer node snapshot before its callback applied the guard, reporting an inactive exit while the guard was still active.

Both are addressed by a single host publication critical section spanning snapshot selection, guard application, event construction, and the full framed write. Callbacks, replies, and proxy initialization use the same snapshot preparation path. `PrepareStatus` applies the guard deliberately rather than treating status sampling as a pure read. Guard fields are published atomically to serving goroutines as well. Native wire fields and revision compatibility are unchanged.

Permanent regressions cover delayed command preparation, slow and failed frame writes, delayed callback delivery, concurrent replies/callbacks, initialization, exit selection/loss, account changes, and newly approved subnets. A writer checks event/guard agreement at the actual JSON write, rather than just checking final state. These are deterministic state/framing checks, not captured real-world traffic-leak tests.

The round also found two reporting defects introduced during hardening:

- Persistence errors were still folded into the popup's routing-error field, falsely saying **Connected, not routing** despite a working proxy. They now have a separate payload field and warning/attention display without changing the live routing diagnosis.
- Successful clears could retain an obsolete pending-apply or clear-denied warning. Successful clear/park completion now retires its current proxy-operation warning, while preserving independent profile/routing-read/persistence problems and respecting newer operation revisions.

Browser regressions exercise both split and exit mode, both browser families, recovery, simultaneous warnings, cancelled operations, and stale clear completions. Real-browser acceptance testing remains a release gate.

## Follow-up: LocalAPI refresh ordering and early exit confirmation

Review of `9b5fd99` found two host-state regressions upstream of the now-ordered publication path:

- The post-switch refresh and the IPN watcher could read concurrently in the same account/selection generation. An older online result could finish after a newer offline result, restoring exit-active state and dropping a newly approved subnet. Each refresh now receives a sequence under the node mutex; only the current sequence and routing generation may commit. Routing-related notifications invalidate in-flight reads before delivering callbacks. A failed newer read does not authorize reuse of an older result.
- A prefs notification and online confirmation could arrive before an explicit selection's backend edit returned. Committing the saved intent afterward left the selection inactive without another read. Successful selections now perform bounded post-commit reconciliation outside `exitMu`, so preference restoration cannot deadlock on that lock. Failures preserve the inactive selection; mismatched/offline confirmations cannot activate it, and a newer clear supersedes an older reconciliation.

Permanent tests reproduce both original schedules and cover failed newer reads, notification delivery delayed before its refresh, selection from None or another exit, edit/persistence/reconciliation failures, the selected-node ID check, and a concurrent clear. The original temporary review assertions also pass unchanged. These are controlled state/concurrency reproductions; no actual traffic leakage was demonstrated by the review.

## Recovery/network-boundary hardening loop

The three outstanding failure-path reproductions now pass unchanged:

- Metadata sampled while an account switch is in flight cannot establish post-switch identity. Completion clears the active identity and requires a fresh successful profile read. Both successful and failed switch paths are tested; the heartbeat can retry a transient failure.
- IPN EOF/errors close the old subscription, mark the node Disconnected/inactive, invalidate pending reads, and retry with bounded backoff. Fresh initial/state notifications are required to recover. New proxy dials are blocked while node state is unconfirmed. Cancellation and failed retry attempts are covered using the actual LocalAPI watcher parser and an in-memory transport.
- State replacement now uses Tailscale's own `atomicfile.WriteFile`, as its file store does. The failed-write subprocess regression preserves the previous file and cleans temporary files. Existing empty selection files fail closed rather than becoming None.

The loop also closes the previously documented connection-fallback gap: names are planned with `UserDialPlan`, resolved IPs are policy-checked, and the final dial is restricted to the userspace netstack. Route loss between planning and dialing cannot select the OS fallback. Tests include the real Tailscale planner with a trapped system dialer, DNS-to-private/loopback refusals, current-policy rechecks, IPv4/IPv6 fallback, and losing-connection cleanup. Public suffixes are rejected in control-plane suffixes before publication; legitimate custom domains remain supported.

Chromium now observes proxy ownership changes instead of waiting for host state to change, and reports policy/extension conflicts without fighting them. Failed persistence remains a separate warning.

The documentation and pinned-source contracts used are recorded in [tailscale-integration.md](tailscale-integration.md). This hardening does not claim that all DNS/WebRTC traffic is covered, that a configured malicious coordination server is safe, or that mocked traffic checks replace real-browser acceptance tests.

## Follow-up to the read-only review of `588294a`

All three findings were reproduced with failing permanent regressions before fixing them:

- Lost display metadata no longer authorizes a coordination-server change: persisted account state is parsed, invalid/unreadable state refuses repinning, and observing accounts latches the pin for the node lifetime.
- On macOS/Linux, optional Chrome-family registration probes the profile root, not the `NativeMessagingHosts` leaf. Existing profiles without prior native hosts now receive manifests; absent browsers are still skipped, invalid paths report errors, and XDG configuration roots are covered.
- IPv4-mapped literals are unmapped before the real Tailscale planner sees them. The original guard still rejects local/private/zoned inputs, ports are preserved, and both TCP/UDP plus ordinary IPv6 paths are tested without making network connections.

## Follow-up: the parked address left the machine on Linux

Found by a read-only review of the extension and reproduced before fixing:

- Parked rules pointed at `0.0.0.1`, on the assumption that it fails at once everywhere. On macOS it does. Linux (kernel 5.3 and later) treats `0.0.0.0/8` as ordinary addresses and sends the connection to the default gateway. In a test with two Linux containers, a gateway that claimed `0.0.0.1` accepted the connection and received the request, including the tailnet host name. With an exit node selected, parking covers all browsing, so this weakened the kill switch against whoever runs the local network.
- Parked rules now point at a multicast address, `224.0.0.1`. A TCP connection to a multicast address is refused by the operating system itself before anything is sent, and nothing can listen for one. Measured: Linux answers `ENETUNREACH` and macOS `EAFNOSUPPORT`, both at once, with and without a default gateway.
- A permanent regression test checks that the parked address is a multicast address and makes a real connection attempt on the machine running the tests, which CI does on Linux, macOS and Windows.
- Chromium 159 on macOS was run against a PAC that names the new address: requests fail with a proxy error on every attempt and never fall back to a direct connection. Firefox and Zen were not run. Their proxy code accepts any non-empty host string and treats every immediate connection failure to a SOCKS proxy the same way.

## Remaining release gates

- Connection fallback outside Tailscale and bare public-suffix routing are blocked. Unknown-name resolution can still consult system DNS, and the configured coordination server remains a trust boundary; see [security.md](security.md#known-gaps).
- Test actual browser DNS/WebRTC behavior, private windows, exit-node loss/recovery, and proxy-extension conflicts on the supported OS/browser combinations. The stub browser suite and native-host smoke test do not substitute for that.
- Test host/extension upgrades together. No compatibility handshake was added for older hosts.
- The dependency scan found no reachable known vulnerabilities. It also reported four module-only `x/crypto` advisories in code this application does not import/call; dependency maintenance remains a separate task.
