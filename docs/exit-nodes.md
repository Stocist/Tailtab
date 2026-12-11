# Exit nodes

If the tailnet offers an exit node, the popup shows an **Exit node** picker. Choosing one routes *this browser profile's HTTP(S) traffic* through that node, not just tailnet hosts, and choosing **None** puts the split tunnel back. Nothing outside the profile is affected: other browsers, other profiles and the rest of the machine carry on as before.

While an exit node is selected the routing rule flips. Everything public goes through the proxy and out via the exit node; what stays direct is loopback, link-local and private address space, which belong to the network you are sitting on rather than the exit node's. The extension and the host flip together, from the same status field, so neither sends traffic the other refuses.

Two behaviours worth knowing before you rely on it:

- **An offline exit node blocks browsing rather than falling back.** The popup says *Connected, exit node offline — browsing blocked*. The alternative is putting your traffic back on the local connection at the moment you were relying on it not being there. Pick **None** to browse normally again.
- **A dead host process blocks browsing too, while an exit node is selected.** Chromium parks its mandatory PAC on an unreachable address; Firefox/Zen returns an unreachable SOCKS proxy with no fallback to the browser's configured proxies. The last confirmed exit selection and subnet routes survive empty startup statuses, so traffic remains blocked until the host is running again. Only a host-confirmed **Disconnect** or **Log out** disables these rules.

Selection is stored by the exit node's stable node ID, remembered per account in the node's state directory (because `tsnet` resets the preferences on every start), and restored on startup and account activation. The saved selection is reported before the host reports **Running**, and it stays selected-but-inactive while restoration is pending or has failed. A failed restoration can retry on a later node update.

An exit node that disappears from the tailnet entirely still shows as selected-but-offline rather than as "none". The picker shows **Selected exit node (unavailable)** and still offers **None**, even if the tailnet has no remaining exit nodes.

This kill switch covers traffic handled by the browser's proxy API. It is not a system VPN, and Tailtab does not enforce a WebRTC/non-proxied UDP policy.

## DNS

Names resolve through the exit node only when that node can proxy DNS, which current Tailscale exit nodes do. Against one that cannot, the traffic still leaves through the exit node but the name is looked up by this machine's own resolver, so the sites you visit are visible to your local DNS.

To check yours: with an exit node selected, `https://ifconfig.me` should show the exit node's public address, and a DNS-leak page such as `https://www.dnsleaktest.com` shows which resolver actually answered.

## Advertising one

Tailtab does not advertise its own node as an exit node. To offer one from a Linux machine on the tailnet:

```sh
sudo tailscale set --advertise-exit-node
```

then approve it under that machine's route settings in the admin console.
