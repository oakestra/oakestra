# Building a portal for Oakestra P2P networks

This document is for developers building a dashboard, or any other management application, for
Oakestra networks running in P2P mode. It describes what a P2P network expects from such an
application, which this document calls a **portal**, and the API the network offers through it.

How P2P mode itself works is described in [P2P_MODE.md](P2P_MODE.md).

## Contents

1. [How a portal and a network fit together](#1-how-a-portal-and-a-network-fit-together)
2. [What a portal has to provide](#2-what-a-portal-has-to-provide)
3. [Linking a network](#3-linking-a-network)
4. [The connection](#4-the-connection)
5. [User tokens](#5-user-tokens)
6. [The network API](#6-the-network-api)
7. [Differences from a root orchestrator](#7-differences-from-a-root-orchestrator)
8. [Keeping the portal cheap to run](#8-keeping-the-portal-cheap-to-run)
9. [Self-hosting](#9-self-hosting)
10. [Checklist](#10-checklist)

---

## 1. How a portal and a network fit together

A P2P network is a group of worker nodes with no orchestrator. Usually none of them has a public
address, so a portal cannot call them. The network calls the portal instead:

```
 user's browser ──HTTPS──▶ portal ◀──WebSocket (opened by the network)── gateway node ── other nodes
                             │
                             └── identity provider: signs the user tokens
```

- **Linking.** An operator links a network to the portal once, with an installation id and a
  one-time code the portal issued. The network stores what the portal answers.
- **One connection per network.** One node at a time, the **gateway**, keeps a WebSocket open to
  the portal. The network chooses the gateway by itself and replaces it when it disappears.
- **Requests go down the connection.** When a user does something in the dashboard, the portal
  sends a request to the gateway, which answers for the whole network. The network sends nothing
  unless asked.
- **Usage figures on request.** A portal that keeps a history can ask once per connection for the
  network's usage figures, which the gateway then sends at a fixed interval
  ([§4.8](#48-usage-figures)).
- **The portal is a relay, not an authority.** Every request carries the token of the user who made
  it, signed by an identity provider. The node verifies that token itself and refuses the request
  if it is not valid for this network. A portal cannot make a node do anything without one. The one
  thing it can have without one is the usage figures: numbers, service names and node ids, nothing
  that starts or changes anything, and the operator can switch them off.

A network that was never linked accepts nothing from outside. It is managed with the CLI on its
nodes, which keeps working whether or not a portal is linked or reachable.

---

## 2. What a portal has to provide

| # | What | Where it is described |
|---|---|---|
| 1 | An HTTPS endpoint that registers a network: `POST /p2p/v1/register` | [§3](#3-linking-a-network) |
| 2 | A WebSocket endpoint the gateway connects to: `GET /p2p/v1/connect` | [§4](#4-the-connection) |
| 3 | An identity provider that signs user tokens and publishes its keys as a JWKS document | [§5](#5-user-tokens) |
| 4 | Its own API and user interface for the browser, which turns user actions into requests on the connection | [§6](#6-the-network-api) |

Both endpoints live under the portal's base address, which may include a path: with the base
`https://portal.example.org/oak`, the node calls `https://portal.example.org/oak/p2p/v1/register`.

The portal also has to keep, per installation: the one-time code until it is used, the link secret
it issued, and which users may act on the installation and with which roles.

---

## 3. Linking a network

### 3.1 What the operator runs

The portal creates an installation and shows the operator a command. Either at first start:

```bash
NodeEngine -d --p2p --init \
    --portal       https://portal.example.org \
    --installation <installation id> \
    --portal-code  <one-time code>
```

or on a network that already runs, on any one of its nodes:

```bash
NodeEngine portal link https://portal.example.org --installation <installation id> --code <one-time code>
```

Only one node is given these values. The other nodes of the network, and nodes that join later,
receive the link from the network itself.

Related commands: `NodeEngine portal status` shows the link and which node is the gateway, and
`NodeEngine portal unlink` removes the link from the whole network.

### 3.2 `POST /p2p/v1/register`

The node calls this once, over HTTPS.

Request:

```json
{
  "installation_id": "inst-7f3a",
  "code": "the one-time code",
  "node_id": "the UUID of the node that registers",
  "protocol": 1
}
```

Answer, status `200`:

```json
{
  "link_secret": "a long random secret",
  "issuer": "https://id.example.org/realms/oak",
  "jwks_uri": "https://id.example.org/realms/oak/protocol/openid-connect/certs",
  "audience": "inst-7f3a"
}
```

| Field | Required | Meaning |
|---|---|---|
| `link_secret` | yes | Authenticates this network's connections from now on. Every node of the network will hold it. |
| `issuer` | yes | The `iss` value of the user tokens the network should accept. |
| `jwks_uri` | yes | Where the identity provider publishes its signing keys. |
| `audience` | no | The `aud` value user tokens must carry. Defaults to the installation id. |

Any other status refuses the registration; the body is shown to the operator as the reason.

The portal should:

- accept a code once, and only for the installation it was issued for;
- let codes expire;
- issue a different `link_secret` per installation, and be able to revoke it.

A network can be registered again with a new code, for example after its secret was revoked. The
newest registration replaces the older one on every node.

---

## 4. The connection

### 4.1 Opening it

The gateway opens a WebSocket:

```
GET /p2p/v1/connect
Authorization: Bearer <link_secret>
X-Oakestra-Installation: <installation id>
X-Oakestra-Node: <UUID of the connecting node>
Sec-WebSocket-Protocol: oakestra.p2p.v1
```

The portal checks the secret against the installation before upgrading the connection.

| Portal's answer | What the node does |
|---|---|
| `101`, connection upgraded | Sends `hello` and waits for requests. |
| Any other status | Tries again later. A `Retry-After` header (seconds) sets the minimum wait. |

### 4.2 Messages

Every message is one WebSocket text frame holding one JSON object with a `type`.

**`hello`**, node to portal, first message after connecting:

```json
{"type": "hello", "protocol": 1, "installation_id": "inst-7f3a", "node_id": "4c1e…", "features": ["addon-assets"]}
```

`features` names what the node understands beyond the base protocol. A node without
`addon-assets` in it does not answer the requests of [§4.7](#47-addon-requests). A node without
`usage` in it sends no usage figures ([§4.8](#48-usage-figures)).

**`request`**, portal to node:

```json
{
  "type": "request",
  "id": "any string, unique among the requests in flight",
  "method": "GET",
  "path": "/api/services/myapp.prod",
  "query": "tail=50",
  "token": "the user's token",
  "body": {"…": "a JSON value, for requests that have one"}
}
```

`query` and `body` are optional. `path` must start with `/api/`, or with `/addon-assets/` for
the requests of [§4.7](#47-addon-requests).

**`response`**, node to portal:

```json
{"type": "response", "id": "the request's id", "status": 200, "body": [{"…": "…"}]}
```

`status` is an HTTP status code. `body` is the JSON the API answered. Where the API answers with
plain text, such as an error message or a log, `body` is that text as a JSON string. `body` is
absent when there is nothing to return.

Responses can arrive in a different order than the requests were sent. Match them by `id`.

**`retire`**, portal to node, optional:

```json
{"type": "retire", "retry_after": 30}
```

Asks the node to close the connection and reconnect after at least `retry_after` seconds. Use it
before taking a portal instance down, so the networks connected to it come back gradually.

The node ignores message types it does not know. A portal should do the same.

### 4.3 Requests the node refuses itself

| Status | When |
|---|---|
| `401` | The token is missing, expired, not signed by the identity provider, or not for this installation. |
| `403` | The user's roles do not allow the request. |
| `404` | The path is not under `/api/`, or does not exist. |
| `413` | The answer would be larger than one message may be. |

The body is `{"message": "…"}` with the reason.

### 4.4 Limits and keepalive

- **Message size:** 1 MiB in either direction. A larger request closes the connection.
- **Concurrency:** the node answers up to 8 requests at a time. Further requests wait.
- **Keepalive:** the node sends a WebSocket ping every 30 seconds and closes the connection if it
  hears nothing from the portal for 90 seconds. Answering pings at the protocol level is enough.

### 4.5 The gateway, and what happens when it changes

The gateway is the node with the lowest UUID among the nodes that are up. Every node works this
out from its own view of the network, so there is no election to wait for.

- **The gateway disappears.** The next node notices within seconds and connects. Until then,
  requests for that installation cannot be delivered.
- **A node with a lower UUID joins or returns.** It connects, and the previous gateway closes its
  connection a few seconds later. For that moment the portal holds two connections for one
  installation.
- **The gateway cannot reach the portal** although other nodes might. After a minute of failed
  attempts it steps aside for ten minutes and the next node tries. If no node can reach the
  portal, they each step aside in turn and the network stays quiet until the first is due again.
- **The gateway is about to go down for maintenance.** It is passed over while marked so.

What this means for a portal:

- Keep **one** connection per installation: when a new one authenticates, use it and close the
  older one. The `X-Oakestra-Node` header and the `hello` message say which node it is.
- Fail a request whose connection closes before the response arrives, and let the dashboard retry.
  The node does not resend responses after reconnecting.
- Show an installation with no connection as offline, not as an error.

### 4.6 How the node reconnects

After a failed or dropped connection the node waits before trying again. The wait starts at one
second, doubles with each failure up to five minutes, and is randomised over its whole length. The
first attempt after becoming gateway is delayed by up to five seconds. A connection that lasted
30 seconds resets the wait.

A portal can slow this further with `Retry-After` on a refused connection, or with `retire`.

---

### 4.7 Addon requests

A dashboard loads an addon's UI and calls the addon's backend under `/addon-assets/<name>/…`
([§6.6](#66-addons)). What comes back is not a JSON document: it is JavaScript, CSS, images, or
an answer streamed over time. These requests therefore use more of the message, and are answered
in several messages.

**Request.** As any request, plus two optional fields:

```json
{
  "type": "request", "id": "r42", "method": "POST",
  "path": "/addon-assets/openai-api/api/playground/chat/completions",
  "query": "stream=1",
  "token": "the user's token",
  "headers": {"Content-Type": "application/json", "Accept": "text/event-stream"},
  "body_b64": "eyJtb2RlbCI6ImRlbW8ifQ=="
}
```

- `body_b64` is the request body, base64-encoded. `body` (a JSON value) still works for JSON.
- Of `headers`, the node passes on `Content-Type`, `Accept`, `Last-Event-ID`, `If-None-Match`
  and `If-Modified-Since`. Everything else is dropped, cookies included.

**Answer.** One `response`, then any number of `response_part`:

```json
{"type": "response", "id": "r42", "status": 200, "headers": {"Content-Type": "text/event-stream"}, "body_b64": "ZGF0YTog…", "more": true}
{"type": "response_part", "id": "r42", "body_b64": "ZGF0YTog…", "more": true}
{"type": "response_part", "id": "r42", "body_b64": ""}
```

- `more: true` means further messages follow for this `id`. The last message has no `more`; its
  `body_b64` can be empty. The answer's body is the decoded pieces in order.
- `headers` carries `Content-Type`, `Content-Encoding`, `Cache-Control`, `ETag` and
  `Last-Modified` when the addon sent them. Pass `Cache-Control` on to the browser unchanged:
  the UI's files rely on it.
- A piece holds at most 256 KiB before encoding. A streamed answer is sent piece by piece as
  the addon produces it, so forward each message when it arrives.
- A request the node refuses before passing it on (`401` or `403` for the token, `429`, `400`
  for a `body_b64` that is not base64) is answered with a single `response` carrying `body`
  (`{"message": …}`), as in §4.3. Everything else, including `404` for an addon that is not
  installed and `502` for one whose UI is not running, comes in the form above with the reason
  as text.

**`cancel`**, portal to node, optional:

```json
{"type": "cancel", "id": "r42"}
```

Stops an addon request whose answer is no longer wanted, for example because the browser went
away from a streamed answer. Send it; an open stream otherwise runs to its end.

**Who may.** Any user of the installation with a role may make an addon request, whatever its
method. What a user may do in an addon is the addon's decision: the node tells it who is asking
([§6.6](#66-addons)).

**Limits.** Up to 16 addon requests are answered at a time, apart from the 8 of the network's
own API, so open streams cannot hold up the API. A further one is answered `429`.

### 4.8 Usage figures

A gateway that names `usage` in the `features` of its `hello` can send the network's usage figures
at a fixed interval, so a portal can keep their history without a user having the dashboard open.

**`usage_subscribe`**, portal to node, once per connection:

```json
{"type": "usage_subscribe"}
```

No token goes with it. It ends with the connection, and sending it again changes nothing. The
interval is the network's: the gateway's `aggregation_interval_sec`
([P2P_MODE.md §13.3](P2P_MODE.md#133-configuration-p2p-block-of-etcoakestraconfjson)), by default
15 seconds, as a cluster's `AGGREGATION_INTERVAL`. A portal cannot choose it; an `interval` it
sends is ignored.

**`usage`**, node to portal, at the end of every interval:

```json
{"type": "usage", "time": 1798113660, "seconds": 15, "nodes": [
  {"node_id": "4c1e9a52-7d0b-4f6e-9a1c-2b8f3d5e6a70",
   "cpu_percent": 23.5, "cpu_cores": 8, "memory_mb": 32768, "memory_percent": 37.5,
   "gpu_percent": 61.5, "gpu_cores": 1,
   "instances": [
     {"service_id": "shop.prod.web.prod", "instance_number": 0,
      "cpu_percent": 4.2, "memory_bytes": 268435456,
      "network_in_bytes": 982114713, "network_out_bytes": 137937205,
      "network_since": 1798100000000}]}]}
```

| Field | Meaning |
|---|---|
| `time` | The end of the interval, in unix seconds. Intervals end on multiples of their length on the gateway's clock, so every gateway arrives at the same times. |
| `seconds` | How much of the interval the figures stand for: its length, and less in the first message of a connection, which was joined while the interval was running. |
| `node_id` | As `node_id` in [§6.4](#64-the-network-and-its-nodes). |
| `memory_mb` | The node's total memory, in MiB. |
| `instances[].service_id` | The service's full name, as `service_id` in §6.4. |
| `cpu_percent`, `memory_percent`, `gpu_percent`, `memory_mb` | As in [§6.4](#64-the-network-and-its-nodes), as read at the end of the interval. |
| `cpu_cores`, `gpu_cores` | As in §6.4; left out when not known, together with `cpu_percent` and `gpu_percent`. The network's CPU and GPU share is the mean of its nodes' shares weighted by them, as in §6.4. |
| `instances[].cpu_percent`, `memory_bytes` | What the instance used, as its host measured it last. `cpu_percent` is a share of the whole machine. |
| `instances[].network_in_bytes`, `network_out_bytes` | Totals that only grow: what the service received and sent over the overlay. As in §6.4, left out for an instance without its own connection to it. |
| `instances[].network_since` | Unix milliseconds. Another value means that the totals started again. |

- **A field that is left out is unknown; `0` was measured.** A node that did not answer is left
  out, and so is `instances` for a node that does not report them.
- **Traffic is the difference of two totals.** Subtract the previous total of the instance if
  `network_since` is the same and the total is not smaller; otherwise there is a gap. A message
  that is missed, or received twice, then changes nothing.
- **Key what you store on `time` and `node_id`**, and of two entries keep the one with the larger
  `seconds`: around a change of gateway, two nodes can report the same interval.
- **One interval can arrive as several messages** with the same `time`, each with some of the
  nodes, when it would not fit into one message ([§4.4](#44-limits-and-keepalive)).
- **Nothing is stored or sent again.** An interval during which there was no connection is a gap.

The gateway asks every node once per interval while a subscription is open, over the local network,
and not at all without one.

**Switching it off.** `NodeEngine portal usage off`, on any node, switches the figures off for the
whole network, and `on` switches them on again; they are on by default. The connection is opened
again, without `usage` in `features`. The setting stays when the network is unlinked and linked
again, unless this is done on a node running a version without the setting. Such a node does not
keep it, and cannot send the figures either. Once upgraded it takes the setting over again from a
member that still has it. Run `NodeEngine portal usage off` again after every node has
been upgraded: it can be repeated, and spreads the setting anew. A node that is cut off from the
others while it is switched changes only its own copy, which then counts as the newest one: switch
when the nodes can reach each other.

## 5. User tokens

Every request carries the token of the user who made it. The node accepts a token only if all of
the following hold:

| Check | Requirement |
|---|---|
| Format | A JWT. |
| Signature | `RS256`, `RS384`, `RS512`, `ES256` or `ES384`, by a key in the JWKS document at `jwks_uri`. The token's `kid` header selects the key. RSA keys must be at least 2048 bits. |
| `iss` | Equals the `issuer` from registration. |
| `aud` | Contains the `audience` from registration, by default the installation id. |
| `exp` | Present and in the future. `nbf`, if present, is honoured. The node allows 30 seconds of clock difference. |
| `sub` | Present. It is the user's name in the node's log. |

The `aud` check is what keeps installations apart: a token issued for one installation is refused
by the nodes of every other, even though the same provider signed it. A portal serving several
users or organisations must therefore issue tokens **per installation**, and only to users allowed
to act on that installation.

### 5.1 Roles

The token's `roles` claim is a list of strings. The role names are the root orchestrator's.

| Request | Roles that allow it |
|---|---|
| `GET` | `Admin`, `Organization_Admin`, `Application_Provider`, `Infrastructure_Provider` |
| Anything else | `Admin`, `Application_Provider` |

A token with none of these roles is refused with `403`. Within a network, roles are all there is:
applications have no owner, so a user who may change applications may change all of them.

### 5.2 Keys and lifetimes

- The node fetches the JWKS document when it first needs a key and keeps it. A token with a `kid`
  it does not know makes it fetch the document again, at most once a minute. Publish a new key
  before signing with it.
- The node has to be able to reach `jwks_uri`. If the identity provider is not reachable from the
  network, serve the JWKS document from the portal.
- Keep tokens short-lived, around 15 minutes. A node cannot be told that a token was revoked; it
  stops accepting it when it expires.

---

## 6. The network API

These are the paths a `request` can name. Bodies and answers are JSON unless stated otherwise.
Identifiers are names, not database ids:

- an **application id** is `<application_name>.<application_namespace>`, for example `myapp.prod`;
- a **service id** is the full job name
  `<application_name>.<application_namespace>.<microservice_name>.<microservice_namespace>`, for
  example `myapp.prod.web.prod`.

### 6.1 Applications

| Method and path | Does | Answers |
|---|---|---|
| `GET /api/applications` | Lists the applications that have at least one service. | Array of application |
| `GET /api/application/{appID}` | One application. | Application, or `404` |
| `POST /api/application` | Creates the services in an SLA document ([§6.5](#65-the-sla-document)). It answers as soon as a node accepted each service, before the instances run. A service that exists already is left as it is and still listed in the answer, so a request that was cut off can be sent again. | Array of the applications that were created or extended |
| `DELETE /api/application/{appID}` | Removes every service of the application. | `{"message": …}`, or `404` |

Application:

```json
{
  "applicationID": "myapp.prod",
  "application_name": "myapp",
  "application_namespace": "prod",
  "application_desc": "",
  "microservices": ["myapp.prod.web.prod", "myapp.prod.db.prod"]
}
```

`POST /api/application` answers `400` with the reason as text when no service of the SLA could be
created.

### 6.2 Services

| Method and path | Does | Answers |
|---|---|---|
| `GET /api/services` | Lists all services. | Array of service |
| `GET /api/services/{appID}` | Lists the services of one application. | Array of service |
| `GET /api/service/{serviceID}` | One service. | Service, or `404` |
| `POST /api/service` | Same as `POST /api/application`: the body is an SLA document. | Array of application |
| `DELETE /api/service/{serviceID}` | Removes the service with all its instances. | `{"message": …}`, or `404` |

Service:

```json
{
  "microserviceID": "myapp.prod.web.prod",
  "microservice_name": "web",
  "microservice_namespace": "prod",
  "applicationID": "myapp.prod",
  "application_name": "myapp",
  "application_namespace": "prod",
  "status": "RUNNING",
  "status_detail": "",
  "RR_ip": "10.30.7.1",
  "instance_list": [
    {
      "instance_number": 0,
      "status": "RUNNING",
      "status_detail": "",
      "publicip": "192.168.1.11",
      "host_ip": "192.168.1.11",
      "host_port": 50103,
      "worker_id": "4c1e…",
      "cluster_id": "p2p"
    }
  ],
  "application_desc": "Demo shop",
  "created_at": 1796133900,
  "created_by": "ada@example.com",
  "sla": {
    "microservice_name": "web",
    "microservice_namespace": "prod",
    "virtualization": "container",
    "code": "docker.io/library/nginx:1.27",
    "cmd": ["nginx", "-g", "daemon off;"],
    "environment": ["API_URL=http://10.30.0.11:3000"],
    "port": "8080:80/tcp",
    "memory": 128,
    "vcpus": 1,
    "addresses": { "rr_ip": "10.30.7.1" }
  }
}
```

- `status` values are `CREATING`, `RUNNING`, `DEAD`, `FAILED`, `COMPLETED` and `PENDING`. They
  are the names a root orchestrator uses, except `PENDING`, which a service has while no node can
  take it. The service's `status` is the status of one of its instances; read the instances for
  the full picture.
- `CREATING` means a node accepted the instance and is preparing it: pulling the image, fetching
  its volumes, creating the container. This can take many minutes for a large image or model.
  It ends in `RUNNING`, or in `FAILED` with the reason in `status_detail`.
- `worker_id` is the UUID of the node hosting the instance, the same value as `node_id` in
  [§6.4](#64-the-network-and-its-nodes).
- `RR_ip` is the address other services of the same application reach this one at.

The network keeps what a service was deployed with, so a portal does not have to:

| Field | Type | Meaning |
|---|---|---|
| `sla` | object | The microservice entry of the SLA document the service was deployed with ([§6.5](#65-the-sla-document)), as it was submitted: keys the node does not know are kept, keys that were left out stay left out. The one change is `addresses.rr_ip`, which carries the address the service actually has. |
| `application_desc` | string | `application_desc` of the SLA's application, `""` if it had none. |
| `created_at` | integer | Unix seconds when the service was accepted. |
| `created_by` | string | The `sub` of the user token the deployment was relayed with, or `"cli"` when it was made on a node. |
| `status_detail` | string | Why the service is `PENDING` (what each node answered), or `FAILED` or `DEAD` (which instance, on which node, and what its host says, for example `instance 0 on node 4c1e…: Container failed to start: …`). `""` otherwise. |
| `instance_list[].status_detail` | string | What the host says about an instance that is not running, in full: that it is being prepared (`CREATING`), its error if it failed to start, or how the container exited (`Container exited with code 137`). It is the same text a worker reports to a cluster orchestrator. `""` while the instance runs. The instance's log ([§6.3](#63-instances)) has the rest. |

- **The environment is shown only to users who may change what runs.** For a token without the
  `Admin` or `Application_Provider` role, `sla` comes without its `environment` key, because
  that is where credentials end up.
- **`sla` can be missing.** These fields are read from the nodes that keep a copy of the
  service's definition. If none of them answers within 3 seconds the service is still listed,
  with `created_by` `""` and no `sla`; ask again. A service deployed by a node older than this
  feature has no `sla` either.
- **A service that could not be placed yet is listed too**, with `"status": "PENDING"`, an empty
  `instance_list` and the reason in `status_detail`. The network retries by itself when a node
  joins and every few minutes. `DELETE /api/service/{serviceID}` removes it like any other.
- **Size.** Every listed service now carries its SLA entry, and one answer has to fit the 1 MiB
  message limit ([§4.4](#44-limits-and-keepalive)). A network with thousands of services, or
  very large environments, can exceed it; the node then answers `413`. List one application
  at a time with `GET /api/services/{appID}` in that case.

### 6.3 Instances

| Method and path | Does | Answers |
|---|---|---|
| `POST /api/service/{serviceID}/instance` | Adds one instance. | The placement result, or `404` with the reason as text |
| `DELETE /api/service/{serviceID}/instance/{n}` | Removes instance `n`. Removing the last one deletes the service. | Empty, status `200` |
| `GET /api/service/{serviceID}/instance/{n}/logs` | The end of the instance's log. `tail=<lines>` in `query` sets how much (default 100). | Plain text, relayed as a JSON string |

Placement result:

```json
{"job_name": "myapp.prod.web.prod", "instance": 1, "host": "4c1e…", "rr_ip": "10.30.7.1", "status": "SCHEDULED"}
```

`status` is `SCHEDULED` when a node took the instance, or `PENDING` when none has room right now;
the network keeps trying, and `detail` says why it could not be placed. `SCHEDULED` does not mean
the instance runs: it is `CREATING` until its node has prepared it, so follow the service's
status afterwards.

### 6.6 Addons

A P2P network can run addons whose definition allows it (`scope` contains `p2p`). They are
installed with their definition; the network has no marketplace. `P2P_ADDONS.md` describes them
from the addon's side.

| Method and path | Does | Answers |
|---|---|---|
| `GET /api/v1/addons` | Lists installed addons. | Array of addon |
| `GET /api/v1/addons/{name}` | One addon. | Addon, or `404` |
| `POST /api/v1/addons` | Installs the addon whose definition is the body. Needs `Admin`. | `201` with the addon; `400` with the reason as text; `409` if it is installed |
| `DELETE /api/v1/addons/{name}` | Removes the addon's services. Needs `Admin`. | `{"message": …}`, or `404` |
| `GET /api/v1/ui-addons` | The addons whose UI can be loaded now. | Array of `{"name", "version", "sdk"}` |
| any method, `/addon-assets/{name}/{path}` | The addon's UI files, and its backend under `…/api/`. | See [§4.7](#47-addon-requests) |

Addon:

```json
{
  "_id": "openai-api",
  "name": "openai-api",
  "description": "An OpenAI-compatible endpoint.",
  "status": "active",
  "scope": ["root", "p2p"],
  "ui": {"service": "ooa_ui", "sdk": "^0.1.0"},
  "version": "1.4.0",
  "applicationID": "openaiapi.addon",
  "services": [
    {"service_name": "ooa", "microserviceID": "openaiapi.addon.ooa.addon", "status": "RUNNING", "status_detail": ""},
    {"service_name": "ooa_ui", "microserviceID": "openaiapi.addon.ooaui.addon", "status": "RUNNING", "status_detail": ""}
  ],
  "created_by": "ada@example.com",
  "created_at": 1796133900
}
```

- `status` is `active` (all services run), `installing` (one waits for a node; its
  `status_detail` says why), `partially_active` or `failed`.
- The addon's services are also ordinary services of the application `applicationID`, so they
  appear in `GET /api/services`. A dashboard may want to show applications in the `addon`
  namespace apart from the user's.
- `GET /api/v1/ui-addons` and `/addon-assets/` are the two things a dashboard already uses
  against a root orchestrator to load addon UIs; here they go through the relay instead of the
  dashboard's own nginx. Map the dashboard's `/ui-addons` to `GET /api/v1/ui-addons`.
- On every `/addon-assets/` request the node gives the addon `X-Oakestra-User` (the token's
  `sub`) and `X-Oakestra-Roles` (comma-separated). The portal cannot set them.

One case needs care. Creating a service already starts its first instance, because a P2P network
cannot keep a service that runs nowhere. So that create-then-deploy works as on a root
orchestrator, the **first** `POST …/instance` after a create does not add an instance; it answers
`{"status": "already scheduled (p2p)"}`. Every later call adds one. A dashboard that offers
separate "create" and "deploy" steps can keep them; one that wants exactly N instances should
count the instances in the service after creating it.

### 6.4 The network and its nodes

| Method and path | Does | Answers |
|---|---|---|
| `GET /api/clusters` | Describes the network. `GET /api/clusters/active` answers the same. | Array with exactly one cluster |

A P2P network is one cluster, with `_id` and `cluster_name` both `p2p`. The top-level fields are
the ones a root orchestrator reports for a cluster; `mode` and `nodes` are specific to P2P.

```json
[{
  "_id": "p2p",
  "cluster_name": "p2p",
  "mode": "p2p",
  "active": true,
  "active_nodes": 3,
  "cpu_percent": 12.5,
  "total_cpu_cores": 12,
  "memory_in_mb": 20480,
  "memory_percent": 37.5,
  "total_gpu_cores": 0,
  "gpu_percent": 0,
  "virtualization": ["docker"],
  "csi_drivers": [],
  "last_modified_timestamp": 1796000000,
  "nodes": [{
    "node_id": "4c1e…",
    "address": "192.168.1.11",
    "status": "active",
    "hostname": "edge-1",
    "architecture": "amd64",
    "self": true,
    "virtualization": ["docker"],
    "csi_drivers": [],
    "cpu_cores": 4,
    "cpu_percent": 10.0,
    "memory_mb": 8192,
    "memory_percent": 40.0,
    "free_memory_mb": 4915,
    "gpu_cores": 0,
    "gpu_percent": 0,
    "vram_mb": 0,
    "instances": [
      {"service_id": "myapp.prod.web.prod", "instance_number": 0, "status": "RUNNING",
       "cpu_percent": 4.2, "memory_bytes": 268435456,
       "network_in_bytes": 982114713, "network_out_bytes": 137937205, "network_since": 1798100000000}
    ],
    "address_block": "10.20.5.0/24"
  }]
}]
```

Cluster fields:

| Field | Meaning |
|---|---|
| `active_nodes` | Nodes that answered. |
| `cpu_percent`, `gpu_percent` | Mean usage over the answering nodes, weighted by their cores. |
| `total_cpu_cores`, `total_gpu_cores` | Sum over the answering nodes. |
| `memory_in_mb` | Memory still free across the network. |
| `memory_percent` | Share of the network's total memory in use. |
| `virtualization`, `csi_drivers` | What at least one node offers. |
| `last_modified_timestamp` | When the answer was put together, in unix seconds. |

Node fields:

| Field | Meaning |
|---|---|
| `node_id` | The node's UUID. It is the value a `direct` constraint's `node` takes to pin a service to this node. |
| `hostname`, `architecture` | Reported by the node itself. `""` for an unreachable node or one running a version that does not report them. Host names need not be unique. |
| `vram_mb` | The node's GPU memory in total. `0` without GPUs, and for GPUs that share the host's memory. |
| `address` | The node's IP address inside the network. |
| `status` | `active`; `maintenance` (going down on purpose, its services stay where they are); or `unreachable` (a member of the network that did not answer the gateway). |
| `self` | `true` for the gateway that answered this request. |
| `error` | Only for an unreachable node: why. |
| `cpu_*`, `memory_*`, `gpu_*`, `virtualization`, `csi_drivers` | Reported by the node itself. Zero or empty for an unreachable node. |
| `instances` | The service instances the node hosts. Listed for an unreachable node too. |
| `instances[].cpu_percent` | Share of the node's whole CPU time (all cores busy = 100) the instance used between the node's last two readings. |
| `instances[].network_in_bytes`, `instances[].network_out_bytes` | What the instance received and sent over the overlay network, in bytes as Linux counts them on its interface (traffic between services of the same node included; when packets are handed over combined, their headers count once). Totals that only grow. |
| `instances[].network_since` | Unix milliseconds. Another value than before means the totals started again from zero, for example because the instance was recreated. |
| `instances[].memory_bytes` | Memory of the instance, in bytes: what the kernel accounts to its cgroup, page cache included; for a unikernel the resident memory of its process. |
| `address_block` | The address block the node takes instance addresses from. Absent until the node has announced it. |

The node reads what its instances use every 5 seconds and answers with the last reading. A figure
that is not known is left out, so `0` is a measured zero: `cpu_percent` until an instance has been
read twice, the network fields for an instance without a connection to the overlay network, any of
them for an instance whose figures cannot be read (no cgroup where the node looks) or whose runtime
is busy starting or removing another instance (running crosvm VMs while one is deployed, unikernels
while one is removed), for an unreachable node and for a node running an older version.

Nodes are ordered by `node_id`. An unreachable node counts towards none of the cluster's totals.

Answering this request makes the gateway ask every node for its current figures, over the local
network. Do not request it more often than a user needs; every 30 seconds is plenty.

### 6.5 The SLA document

`POST /api/application` and `POST /api/service` take the same deployment descriptor a root
orchestrator accepts:

```json
{
  "sla_version": "v2.0",
  "applications": [{
    "application_name": "myapp",
    "application_namespace": "prod",
    "microservices": [{
      "microservice_name": "web",
      "microservice_namespace": "prod",
      "virtualization": "container",
      "code": "docker.io/library/nginx:latest",
      "memory": 100,
      "vcpus": 1,
      "port": "8080:80/tcp",
      "environment": ["KEY=value"],
      "addresses": {"rr_ip": "10.30.30.30"},
      "visibility": {"inbound": {"scope": "app"}, "outbound": {"scope": "app"}}
    }]
  }]
}
```

- `application_name`, `application_namespace`, `microservice_name` and `microservice_namespace`
  are required.
- Fields read per microservice: `virtualization`, `code`, `cmd`, `environment`, `port`, `memory`,
  `vcpus`, `vgpus`, `storage`, `one_shot`, `privileged`, `volumes`, `addresses.rr_ip`,
  `visibility` and `p2p_restart_policy`. Other fields are ignored.
- The four names may hold letters, digits, `_` and `-` only.
- A service that is `privileged`, or mounts a directory of its host through the
  `csi.oakestra.io/hostpath` driver, has the run of the node it lands on. A relayed request that
  asks for either is answered with `403` unless the user holds the `Admin` role.
- An SLA can add services to an application that already exists by naming that application.
- `visibility` and the address rules are described in [P2P_MODE.md](P2P_MODE.md), §9.5 and §9.6.

---

## 7. Differences from a root orchestrator

A dashboard written for a root orchestrator needs to allow for these:

| Topic | Root orchestrator | P2P network |
|---|---|---|
| Identifiers | Database ids | Names (`myapp.prod`, `myapp.prod.web.prod`) |
| Empty application | Can exist | Cannot: an application exists while it has a service. Create it together with its first service. |
| Service with no instance | Can exist | Only while no node has room for it (`PENDING`): creating a service starts instance 0, removing the last instance deletes it. |
| Updating | `PUT /api/application/{id}` | Not available. Delete and create again. |
| Clusters | Several, each with its own manager | One, `p2p`, with a `nodes` list |
| Users, organizations | Managed by the root | Not in the network at all: they belong to the portal and its identity provider. |
| Ownership | An application belongs to a user | None. Roles apply to the whole network. |
| Metrics and logs | Fields of the service object | Node and instance figures in `GET /api/clusters`; logs from the logs path. The network keeps no history: a portal can, from the usage figures ([§4.8](#48-usage-figures)). |
| Errors | JSON with a `message` | Often plain text, relayed as a JSON string. Accept both. |
| Addons | Installed from the marketplace by the addons manager | Installed with their definition ([§6.6](#66-addons)); only addons whose `scope` contains `p2p`. No hooks. |

---

## 8. Keeping the portal cheap to run

The protocol is built so that cost follows the number of installations and how much they are
actually used, not the number of nodes.

- **One connection per installation**, whatever the size of the network.
- **Usage figures are the portal's choice.** Without `usage_subscribe` the network sends none. With
  it, one message arrives per interval and installation: for 10 nodes with 30 instances about 8 KB,
  for 100 nodes with 1,000 instances about 220 KB.
- **Nothing happens on an idle connection** except a ping every 30 seconds. Use a runtime in which
  an idle connection costs little or nothing, and answer pings without waking application code
  where the platform allows it.
- **Check the link secret before upgrading the connection**, so a wrong or revoked one costs a
  single cheap request.
- **Cache answers briefly.** Several people looking at one installation should cost one request to
  the network every few seconds, not one each.
- **Poll only while someone is looking**, and no faster than they can use: a few seconds for a
  service that is changing state, 30 seconds for the node list.
- **Limit requests per installation**, so that one network or one user cannot run up the bill or
  crowd out the others.
- **Do not fight the node's reconnect timing.** If the portal is overloaded, answer `503` with a
  `Retry-After`, or send `retire`; the nodes will spread themselves out.

---

## 9. Self-hosting

A portal does not have to be public. Anything the nodes can open a connection to works: a
container on the same local network, a server in a private network, or a hosted service.

If the portal's certificate is not signed by an authority the nodes trust, give the nodes its
fingerprint when linking:

```bash
# the sha256 fingerprint of the portal's certificate
openssl x509 -in portal.crt -outform DER | sha256sum

NodeEngine portal link https://10.0.0.5:8443 --installation <id> --code <code> --cert sha256:<fingerprint>
```

With a fingerprint, the nodes accept exactly that certificate for the portal's address and nothing
else. If the certificate is replaced, link the network again with the new fingerprint.

The fingerprint only covers the portal's own address. If the JWKS document is served from another
address, that address needs a certificate the nodes trust; the simplest setup serves the JWKS
document from the portal.

A plain `http://` portal address is accepted when the portal runs on the node itself
(`localhost` or a loopback address). Anywhere else the link secret and the user tokens would cross
the network unprotected, so the node refuses the address unless the network is linked with
`--insecure` (`--portal-insecure` at boot), for development only. The same goes for the
`jwks_uri` the portal answers with.

---

## 10. Checklist

Before pointing real networks at a portal:

- [ ] Registration accepts each code once, for its own installation only, and codes expire.
- [ ] Each installation has its own link secret, and revoking it closes and refuses its connections.
- [ ] `/p2p/v1/connect` checks the secret before upgrading and offers the `oakestra.p2p.v1` subprotocol.
- [ ] A new connection for an installation replaces the older one.
- [ ] Requests are matched to responses by `id`, time out, and fail cleanly when the connection drops.
- [ ] Tokens are issued per installation (`aud`), only to users allowed on it, and expire within minutes.
- [ ] The JWKS document is reachable from the networks, and new keys are published before use.
- [ ] The dashboard treats an installation without a connection as offline.
- [ ] If usage figures are stored: `usage_subscribe` is sent on every new connection, entries are
  keyed on `time` and `node_id`, missing time is shown as a gap, and what a network can store is
  bounded.
- [ ] Answers are cached briefly and polling stops when nobody is looking.
- [ ] A `retire` message or `Retry-After` is used before planned downtime.
