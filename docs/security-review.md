# Local pre-release security review

Scope: the `fix/fail-closed-routing` branch, starting at `35701d6`. This review is a local code/test audit, not an independent penetration test or a stable-release certification. No host installation, store publication, or remote push was performed.

## Round 1: browser lifecycle and persistence

Controlled callback ordering and storage failures exposed these follow-up issues:

- A delayed Chromium park could overwrite a recovered host's proxy, and a delayed apply could undo a confirmed disconnect. Proxy writes are now serialized and stale operations are discarded.
- A rejected routing snapshot read could silently replace saved exit/subnet rules with empty split mode. Failed reads now block conservatively, leave the snapshot untouched, and retry on the heartbeat.
- Profile-ID read errors now retry without generating a replacement identity.
- Persistence errors are caught and remain visible even when Chromium proxy setup succeeds.
- The policy check now recognizes Chromium's actual `not_controllable` value.

Regression coverage includes delayed get/set callbacks, disabled snapshots, fresh host recovery, failed writes, and 250 seeded crash/recovery transitions. Persisted status/rules are checked for credential disclosure.

## Round 2: host concurrency and routing boundaries

Concurrent LocalAPI reads exposed an old-account status response overwriting a completed switch. Delayed prefs could also resurrect a cleared exit or replace a confirmed choice. Routing generations now reject reads crossing a lifecycle change, while per-account confirmed intent is authoritative, including explicit None. Queued restoration is tested against a simultaneous clear.

Unreadable exit-selection files keep routing paused and retry on a later update. A missing file is distinguished from an I/O error.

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

## Remaining release gates

- The unresolved-name `UserDial` fallback and control-server suffix trust issues in [security.md](security.md#known-gaps) are not closed by this branch.
- Test actual browser DNS/WebRTC behavior, private windows, exit-node loss/recovery, and proxy-extension conflicts on the supported OS/browser combinations. The stub browser suite and native-host smoke test do not substitute for that.
- Test host/extension upgrades together. No compatibility handshake was added for older hosts.
- The dependency scan found no reachable known vulnerabilities. It also reported four module-only `x/crypto` advisories in code this application does not import/call; dependency maintenance remains a separate task.
