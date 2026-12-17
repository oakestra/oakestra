# Addons in every mode, and in P2P networks

An addon is a set of containers that extends Oakestra, described by one definition (the document
a marketplace holds). The same definition can now say where the addon may be installed, and can
be installed in a P2P network. This document is for addon authors and for operators.

- [1. Where an addon may be installed: `scope`](#1-where-an-addon-may-be-installed-scope)
- [2. How an addon knows where it runs](#2-how-an-addon-knows-where-it-runs)
- [3. Installing an addon in a P2P network](#3-installing-an-addon-in-a-p2p-network)
- [4. What the definition turns into](#4-what-the-definition-turns-into)
- [5. Operating Oakestra from an addon](#5-operating-oakestra-from-an-addon)
- [6. An addon's UI](#6-an-addons-ui)
- [7. Making an existing addon work in P2P](#7-making-an-existing-addon-work-in-p2p)
- [8. Limits](#8-limits)

## 1. Where an addon may be installed: `scope`

```json
{
  "name": "openai-api",
  "scope": ["root", "p2p"],
  "services": [ … ],
  "ui": { "service": "ooa_ui", "sdk": "^0.1.0" }
}
```

`scope` is a list of `root`, `cluster` and `p2p`.

| `scope` | Installable at |
|---|---|
| absent | root and cluster, as before the field existed |
| `["root"]` | a root orchestrator only |
| `["root", "cluster"]` | root and cluster orchestrators |
| contains `p2p` | also P2P networks |

An addons manager refuses to install an addon whose scope does not include where it runs, and
says so. A P2P node does the same.

The marketplace also accepts the `ui` block now (it used to reject it), and the addons manager
keeps `scope` and `ui` on the installed addon.

## 2. How an addon knows where it runs

Every addon container gets the environment variable **`ORCHESTRATION_PLANE`**, set by whoever
starts it:

| Value | Set by |
|---|---|
| `root` | the root's addons monitor |
| `cluster` | a cluster's addons monitor |
| `p2p` | the node engine of a P2P network |

The value wins over one in the definition. An addon that runs in more than one place reads it
once at start and picks how it talks to Oakestra.

In a P2P network two more variables are set:

| Variable | Value |
|---|---|
| `OAKESTRA_API_SOCKET` | `/run/oakestra/api.sock`, the socket of [§5](#5-operating-oakestra-from-an-addon) |
| `OAKESTRA_ADDON` | the addon's name |

## 3. Installing an addon in a P2P network

A P2P network has no marketplace and no addons manager. Whoever installs the addon supplies its
definition:

```sh
sudo NodeEngine addons install oakestra-addon.json
sudo NodeEngine addons ls
sudo NodeEngine addons rm openai-api
```

or over the node API, which a portal relays (see `P2P_PORTAL.md` §6.6):

| Method and path | Does |
|---|---|
| `POST /api/v1/addons` | Installs the addon whose definition is the body. `201` with the addon, `400` with the reason, `409` if it is installed. |
| `GET /api/v1/addons` | Lists installed addons. |
| `GET /api/v1/addons/{name}` | One addon. |
| `DELETE /api/v1/addons/{name}` | Removes the addon's services. What the addon deployed itself stays. |
| `GET /api/v1/ui-addons` | The addons whose UI can be loaded. |

Installing and removing needs the `Admin` role through a portal; the CLI on a node may always.

The addon is then an application of the network, `<name>.addon` (the name reduced to letters and
digits), and its services are scheduled, failed over and listed like any other. There is no
separate record of it: the services carry the addon's mark, so every node reports the same
addons. An addon's `status` is `active` when all its services run, `installing` while one waits
for a node, `partially_active` or `failed` when some or all have stopped.

## 4. What the definition turns into

| In the definition | In a P2P network |
|---|---|
| `name` | Lowercase letters, digits and `-`. Application `<name>.addon`. |
| a service | A container service `<name>.addon.<service_name>.addon`, names reduced to letters and digits. |
| `image`, `command`, `environment` | Unchanged. `command` is split on spaces. |
| `ports` `{"8080/tcp": "8095"}` | Container port 8080 published on port 8095 of the node hosting the service. |
| a named volume `"ooa_data:/data"` | A volume of the `csi.oakestra.io/hostpath` driver at `/mnt/oakestra/hostpath/addons/<name>/ooa_data` on the hosting node, created by that driver as root. |
| a host path volume `"/var/run/docker.sock:…"` | **Refused.** |
| `networks`, `labels` | Ignored. |
| `root_<service>` or `cluster_<service>` in an environment value | Replaced by that service's address in the network. A bare `<service>` is replaced only where it is a URL's host (`http://ooa:8081`). |
| `ui` | Kept, and reported by `GET /api/v1/ui-addons`. |
| `constraints` | Placed as in an SLA. `{"type": "direct", "node": "<member UUID>"}` pins the service to that node, which is how a service with a named volume is kept on the node holding its data; a pinned service waits as `PENDING` rather than moving. `cluster`, if given, must be `p2p`. Other types have no effect. |
| visibility | Not in the definition. Every service of an addon is given inbound scope `platform`, so any application may reach it; its outbound stays at the default, its own app. Its ServiceIP therefore comes from the global range, not `10.30.0.0/16`. |

The last-but-one row is what lets the services of an addon keep finding each other. At a root
orchestrator they do so by container name (`API_UPSTREAM=http://root_ooa:8081`); in a P2P network
there are no such names, so the node puts the address in.

## 5. Operating Oakestra from an addon

An addon that deploys things does so through a UNIX socket, `/run/oakestra/api.sock` inside its
containers. Only the containers of that addon have it: the node engine creates one socket per
addon and mounts its directory into them. No other container has anything to connect to, and
nothing is exposed on the network. There is no login and no token; the node knows which addon is
asking by the socket the request arrives on.

The socket speaks HTTP and serves the same API as a root orchestrator's system manager, as far as
a P2P network has it (`P2P_PORTAL.md` §6): applications, services, instances, logs, and
`GET /api/clusters` for the nodes.

```go
client := &http.Client{Transport: &http.Transport{
    DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
        return (&net.Dialer{}).DialContext(ctx, "unix", os.Getenv("OAKESTRA_API_SOCKET"))
    },
}}
resp, err := client.Get("http://oakestra/api/services") // the host name is ignored
```

What an addon may do:

| Request | Allowed |
|---|---|
| Any `GET` under `/api/` | Yes. |
| `POST /api/application`, `POST /api/service` | Yes, unless the SLA names a service somebody else deployed, asks for `privileged`, or mounts a hostpath volume. |
| `POST /api/service/{id}/instance`, `DELETE /api/service/{id}`, `DELETE /api/service/{id}/instance/{n}`, `DELETE /api/application/{appID}` | Only for services the addon deployed itself. |
| Installing or removing addons, anything outside `/api/` | No. |

A refusal is `403` with `{"message": …}`. Services an addon deploys are recorded with
`created_by` `addon:<name>`, which is what "deployed itself" is decided by. The addon's own
services were deployed by whoever installed it, so an addon cannot remove itself.

Naming a service or application the network does not have is not a refusal: it answers `404`,
as the same request from a member does, so an addon that removes one of its services twice can
take the second answer as done. While a member cannot be asked what it holds, absence proves
nothing, and the answer is `503`: ask again. A node asks the network again before either
answer, so a service deployed a moment ago is not reported as missing.

If the addon's service moves to another node, the socket is there too: every node serves it for
the addons it hosts.

## 6. An addon's UI

The UI container is unchanged from the dashboard's contract: plain HTTP on port 80, the Module
Federation files at the web root, and `/api/` proxied to the addon's backend.

- **Where it is.** `GET /api/v1/ui-addons` answers `[{"name", "version", "sdk"}]`, the shape the
  dashboard already reads. An addon is listed once its UI service runs. `version` is the tag of
  the UI image, or `0.1.0` when the tag is missing or `latest`.
- **How it is reached.** `/addon-assets/<name>/<path>` on any node, the path a dashboard already
  uses, reaches the UI container as `/<path>`. The node hosting the container serves it; any
  other node hands the request to that node.
- **Who is asking.** The node sets two headers on every such request: `X-Oakestra-User` (the
  `sub` of the user's token, or `cli`) and `X-Oakestra-Roles` (comma-separated). They come from
  the token the node verified. Values the caller sent are overwritten.

## 7. Making an existing addon work in P2P

For an addon written for a root orchestrator:

1. Add `"scope": ["root", "p2p"]` (plus `"cluster"` if it applies) to the definition.
2. Add a second implementation of its Oakestra client, chosen when `ORCHESTRATION_PLANE` is
   `p2p`: HTTP over `OAKESTRA_API_SOCKET` instead of TCP to the system manager, no login, and
   the differences of a P2P network's API (`P2P_PORTAL.md` §7): identifiers are names, creating
   a service starts its first instance, nodes come from `GET /api/clusters`, and a `direct`
   constraint names a node by its `node_id` in the cluster `p2p`.
3. If it checks who the dashboard user is, take that from `X-Oakestra-User` and
   `X-Oakestra-Roles` in P2P instead of asking the system manager about the user's token.

Nothing else changes: the images, the UI, the definition's services, ports, volumes and
environment stay as they are.

`oakestra-openai-api` is adapted this way: `internal/oakestra/p2pclient.go` is the second client,
`internal/auth` reads the two headers, and `internal/config` picks both from the plane variable.

## 8. Limits

- **No hooks.** A P2P network does not call addons on events.
- **Named volumes need the hostpath CSI driver** on a node, and the data stays on that node. A
  service with a volume waits (`PENDING`, with the reason) until a node with the driver exists,
  and after a failover to another node it starts with an empty volume. The directory is the
  driver's to create, and it creates it as root with mode 0750, so a service whose image runs as
  another user cannot write to it.
- **The path above holds for a driver that exports `/mnt/oakestra/hostpath`**, which its image
  does by default (`BASE_MOUNT_PATH`). A driver exporting another subtree puts the addon's
  volumes under that one instead. Nodes that ran addon volumes before the driver stopped
  prefixing its export twice still have their data one level deeper, at
  `/mnt/oakestra/hostpath/mnt/oakestra/hostpath/addons/<name>/<volume>`, and keep it there until
  it is moved by hand.
- **A published port is on whichever node hosts the service**, so an address clients use changes
  if the service moves.
- **Containers only.** The socket is mounted into containers; unikernel and VM services have none.
- **Services of an addon get no memory or CPU request**, since the definition has none.
