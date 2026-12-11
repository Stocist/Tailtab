# Containers

On Firefox and Zen, a container can have a Tailscale node of its own. Tabs in that container then use that node, with its own account, tailnet, exit node and state, while every other tab keeps using the browser profile's node. Zen calls a container a *profile* when you assign one to a Space, so this is also how each Zen Space gets its own tailnet.

Chromium has no containers, so Edge, Chrome and Brave keep one node per browser profile.

## In the popup

The popup follows the tab you are on.

- In a container that has no node yet, it offers **Give this container its own node**, with a box to name it. That starts a second host for the container and shows its login. The login page opens in the same container, so the identity provider sees that container's sign-in.
- In a container that has one, the popup shows that node. **Node for** switches between it, any other container's node, and **All other tabs**, which is the browser profile's node.
- **Remove this container's node** logs the node out, stops its host and forgets it. The container's tabs go back to the browser profile's node. It asks twice.

A tab in a container with its own node shows that node's state on the toolbar icon. Everywhere else the icon follows the browser profile's node.

## What is separate and what is shared

Every node is a separate host process with its own state directory, its own loopback proxy on its own port, and its own credential. A request is matched to a node by the container of the tab that made it, and nothing else: a container with its own node never borrows the browser profile's node, rules or credential, and the other way round. Private windows and containers without a node use the browser profile's node.

The node's device name is `<host>-tailtab-zen-<name>`, from the name you type when the node is created, or `<host>-tailtab-zen-c<number>` if you leave it empty. It is fixed from then on. Tailtab asks for the name instead of reading the container's: the browser permission that exposes container names also switches container tabs on, and locks that setting, for everyone who installs the extension.

A new node starts with no account and no exit node. From the moment it is created, its container stops using the browser profile's node, including an exit node selected there, so that container's public traffic goes out directly until its own node has one. The popup says so before you click.

The [coordination server](accounts.md#a-different-coordination-server) in Settings is shared. Each node pins the server it first logs in to, so change the setting before giving a container its node if that container should use a different server.

## When something is unavailable

The same rule applies to each node on its own as to the browser profile's node.

- A container whose host has stopped keeps its last confirmed rules and points them at an unreachable address. Its tailnet names are not handed to the browser profile's node, and with an exit node selected its public traffic stays blocked.
- At browser start, a request from a container waits until the list of container nodes and that node's saved rules are loaded.
- If the list cannot be read, every container is blocked until it can: which of them has a node of its own is exactly what is unknown. Tabs outside containers are unaffected.
- A saved entry that is not a valid one blocks its container and starts no host. Remove it from the popup and set it up again.

## Removing

Removing asks the node to log out and waits a few seconds for it to confirm. If the host cannot confirm, the node is removed from the browser anyway and the popup says so: remove the device in the Tailscale admin console in that case. A logout covers the active account only. If the node holds [other accounts](accounts.md), they stay logged in and the popup says how many: log each one out first, or remove those devices in the admin console. The state directory under `tailtab/` is left on disk, as it is when the extension is uninstalled.

Deleting the container in the browser does not remove its node. It stays in the picker under its saved name until you remove it, and its pages are not opened anywhere else in the meantime.
