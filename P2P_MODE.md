# Oakestra P2P Mode

P2P mode lets Oakestra workers run as a **self-organising mesh with no root or cluster
orchestrator**. Every worker is a full peer: it can accept a deployment, run the scheduling
round, host workloads, keep backup copies of other nodes' SLAs, and take over a dead node's
work. The same SLA files, the same `oak` CLI commands and the same overlay network (ServiceIPs,
round-robin, the `:50103` tunnel) work in both modes.

This document explains how the mode works end to end and how the components interact. It
describes the code as built; file references point to where each mechanism lives.

---

## Contents

1. [Cluster mode vs. P2P mode](#1-cluster-mode-vs-p2p-mode)
2. [Components and responsibilities](#2-components-and-responsibilities)
3. [Ports and on-disk state](#3-ports-and-on-disk-state)
4. [Node lifecycle: genesis, join, re-join](#4-node-lifecycle-genesis-join-re-join)
5. [Security model](#5-security-model)
6. [Membership and discovery](#6-membership-and-discovery)
7. [The gossiped service registry](#7-the-gossiped-service-registry)
8. [Deploying a service: sampled placement](#8-deploying-a-service-sampled-placement)
9. [Addressing and the data plane](#9-addressing-and-the-data-plane)
10. [Failure handling](#10-failure-handling)
11. [Using the oak CLI](#11-using-the-oak-cli)
12. [Operating a P2P network](#12-operating-a-p2p-network)
13. [Reference](#13-reference)
14. [Changes that also affect cluster mode](#14-changes-that-also-affect-cluster-mode)
15. [Known limitations](#15-known-limitations)

---

## 1. Cluster mode vs. P2P mode

| Concern | Cluster mode | P2P mode |
|---|---|---|
| Control plane | Root → cluster orchestrator → worker over MQTT | Worker ↔ worker over a mutually authenticated HTTPS control API (`:50105`) |
| Who schedules | Root + cluster schedulers | Whichever peer received the request: it shortlists matching peers locally and asks a **few random ones** for room |
| Membership | Cluster handshake; the cluster assigns the node ID | SWIM gossip (`hashicorp/memberlist`); the node generates a stable `node_uuid` |
| Service discovery | MQTT table query to the cluster service manager | Local lookup in a **gossip-replicated registry** |
| ServiceIP allocation | Root service manager | Each node draws from its own `/24` inside `10.30.0.0/16` |
| Failover | Cluster re-deploys FAILED instances | The job's **custodians** (HRW-selected peers holding the SLA) reschedule it |
| Persistence | None needed (the cluster owns placement) | Each node persists what it hosts and reclaims it after a reboot |
| Trust | MQTT certs, root login/JWT | Self-signed node certs + a gossiped member roster; join tokens; shared PSK |

A worker runs in exactly one mode at a time. The mode is stored in `/etc/oakestra/conf.json`
(`"mode": "p2p" | "cluster"`, cluster by default). See [§12](#12-operating-a-p2p-network) for switching.

---

## 2. Components and responsibilities

```mermaid
flowchart LR
    subgraph NodeA["Worker node A"]
        CLI_A["oak CLI / NodeEngine CLI"]
        NE_A["NodeEngine<br/>p2p.Controller"]
        NM_A["NetManager<br/>membership + registry + proxy"]
        RT_A["Runtimes<br/>(docker, unikernel, ...)"]
        CLI_A -- "mTLS :50105" --> NE_A
        NE_A -- "unix socket<br/>/p2p/*" --> NM_A
        NM_A -- "mTLS :50105<br/>/ctrl/nodeleave, /ctrl/nodejoin" --> NE_A
        NE_A --> RT_A
    end
    subgraph NodeB["Worker node B"]
        NE_B["NodeEngine"]
        NM_B["NetManager"]
    end
    NE_A <-- "mTLS :50105<br/>probe / assign / custody / logs" --> NE_B
    NM_A <-- "encrypted gossip :50104<br/>(SWIM + registry anti-entropy)" --> NM_B
    NM_A <-- "AEAD-encrypted UDP tunnel :50103<br/>(service traffic)" --> NM_B
    NewNode["Joining node"] -- "TLS :50106 /enroll<br/>(token + pin)" --> NE_A
```

### NodeEngine (`oakestra/go_node_engine`)

The NodeEngine is the **p2p brain**. In p2p mode the daemon skips the cluster handshake and MQTT
entirely and instead starts a `p2p.Controller` ([p2p/control.go](node_engine/p2p/control.go)), which
plays four roles at once:

| Role | What it does | Code |
|---|---|---|
| **Coordinator** | Receives an SLA, expands it into jobs, shortlists and samples members, assigns each job to a winner | `DeploySLA`, `ScheduleJob` in [coordinator.go](node_engine/p2p/coordinator.go) |
| **Host** | Answers placement probes, re-checks capacity on assign, allocates the instance IP, deploys, persists, advertises | `evaluateBid`, `handleAssign` |
| **Custodian** | Stores SLA copies for jobs on other nodes; reschedules them if their host dies; retries PENDING jobs; stops its own copy of a duplicated job | [custody.go](node_engine/p2p/custody.go), `handleNodeLeave`, `retryPending`, [duplicates.go](node_engine/p2p/duplicates.go) |
| **Observability endpoint** | Network-wide `services ls`, log proxying, capacity sweep, root-API compatibility for `oak` | `servicesHandler`, `logsHandler`, `capacityHandler`, `/api/*` handlers |

It also owns the node's **identity and trust state** ([enroll.go](node_engine/p2p/enroll.go),
[tlsauth.go](node_engine/p2p/tlsauth.go)): keypair, self-signed cert, roster, join tokens, and the
enrollment endpoint.

### NetManager (`oakestra/net_manager`)

The NetManager owns **everything that is gossip or packets**:

- **Membership**: a memberlist instance, keyed with the network PSK
  ([p2p/membership.go](net_manager/p2p/membership.go)).
- **Registry**: the replicated map of who hosts what
  ([p2p/registry.go](net_manager/p2p/registry.go)).
- **Resolver**: replaces the MQTT table query when the proxy needs to resolve a ServiceIP
  ([p2p/resolver.go](net_manager/p2p/resolver.go)).
- **Discovery**: re-dialling the seeds, plus mDNS advertise/browse, for re-joining after the
  node ends up alone ([p2p/discovery.go](net_manager/p2p/discovery.go)).
- **Proxy tunnel**: the existing `:50103` UDP overlay, now with AEAD payload encryption and
  table-entry-based forwarding.

It exposes the mesh to the paired NodeEngine through local-only endpoints
([server/p2pRoutes.go](net_manager/server/p2pRoutes.go)) and pushes membership
events back to the NodeEngine.

**Division of labour:** the NetManager knows *who is alive* and *what is advertised*. It never
makes scheduling decisions. The NodeEngine makes every decision but reads membership and the
registry only through the NetManager.

### Scheduler module (`oakestra/scheduler`)

Placement picks among the sampled members with room using **`bestRandomFit`**: it scores candidates with the same
CPU/memory fit used by `bestCpuMemFit`, then picks **at random among the candidates within a
tolerance of the best score**. The randomness spreads load when many coordinators decide at the
same time on similar data. The shared filtering lives in `schedulers/cpumemfit`/`placement`. The
NodeEngine imports the module via a `replace scheduler => ../scheduler` directive and adapts it in
[p2p/scheduling/scheduling.go](node_engine/p2p/scheduling/scheduling.go). GPU fit is filtered
there first, because the shared scheduler has no GPU dimension.

### oak CLI (`oakestra-cli`, Python and Go)

Both CLIs detect p2p mode from `/etc/oakestra/conf.json`. On a p2p worker, `oak app` / `oak service`
talk to the **local** control API (`https://127.0.0.1:50105`) over mTLS with the node's identity,
and skip login. See [§11](#11-using-the-oak-cli).

### Root/cluster service managers (`root_orchestrator/service-manager`, `cluster_orchestrator/service-manager`)

They are not used in p2p mode. They changed only because of the shared-subnet work that both modes
now use ([§14](#14-changes-that-also-affect-cluster-mode)).

---

## 3. Ports and on-disk state

| Port | Proto | Owner | Purpose | Auth |
|---|---|---|---|---|
| `50103` | UDP | NetManager | Overlay tunnel for service traffic (unchanged port) | XChaCha20-Poly1305 with a key derived from the PSK |
| `50104` | TCP+UDP | NetManager | memberlist gossip: SWIM probes and registry push/pull | AES-GCM with the PSK (memberlist keyring) |
| `50105` | TCP | NodeEngine | Control API: peer RPCs, CLI, NetManager notifications | Mutual TLS, roster-pinned |
| `50106` | TCP | NodeEngine | Enrollment endpoint (`/enroll`) | Server TLS (pinned by the joiner) + single-use token |
| unix socket / local port | HTTP | NetManager | NodeEngine ↔ NetManager (`/register`, `/p2p/*`) | Local only |

All of `50103–50106` must be reachable between peers. mDNS (UDP 5353 multicast) is optional.

| Path | Contents |
|---|---|
| `/etc/oakestra/conf.json` | `mode`, `node_uuid`, and the `p2p` block ([§13.3](#133-configuration-p2p-block-of-etcoakestraconfjson)). Holds one-shot join parameters until enrollment succeeds. |
| `/etc/oakestra/p2p/node.key`, `node.crt` | The node's ECDSA P-256 key and self-signed cert (`0600`). The key never leaves the node. |
| `/etc/oakestra/p2p/creds.json` | Gossip PSK, roster (`node_uuid → sha256 fingerprint`), seed list — refreshed from the live membership so a restart has peers to dial (`0600`). |
| `/etc/oakestra/p2p/tokens.json` | Join tokens this node minted. Stores **hashes only**, with expiry and used flag. |
| `/var/lib/oakestra/deployments.json` | What this node hosts: service, RR IP, instance IP, generation, desired state. Used for reboot recovery. |
| `/var/lib/oakestra/ipam.json` | IPs allocated from this node's `/24`. |
| `/var/lib/oakestra/known-members.json` | The members this node has seen, with what they hosted, to list those that are switched off. Not used for placement, custody or the gateway choice. |
| `/var/lib/oakestra/custodian/<job>.json` | Custody records: SLA copies for jobs this node is a custodian of, including PENDING jobs. |

(`/var/lib/oakestra` honours `XDG_STATE_HOME`.)

---

## 4. Node lifecycle: genesis, join, re-join

### 4.1 Starting a node

There are three ways to start a node, all on the NodeEngine root command:

```bash
# Genesis: create a brand-new network on this node
NodeEngine -d --p2p --init

# Join: the exact line printed by `NodeEngine addp2p` on any existing member
NodeEngine -d --p2p --join 192.168.1.10:50106 --token 3fa9c1.8e2b... --ca-hash sha256:ab12...

# Re-join / restart: use the stored credentials
NodeEngine -d --p2p
```

`--p2p` (or `NodeEngine config mode p2p ...`) runs `applyP2PStartup` ([cmd/mode.go](node_engine/cmd/mode.go)),
which:

1. Validates flags: `--join` requires `--token` and `--ca-hash`, and `--init` and `--join` are mutually exclusive.
2. Sets `mode = p2p` and fills in the p2p defaults if they are missing.
3. Generates a stable `node_uuid` if the node has none. This replaces the cluster-assigned ID as
   the node's identity everywhere: memberlist name, cert CN, roster key, registry `node_uuid`.
4. Stores the join parameters in `p2p.pending_enroll`. They are **single-use** and the daemon clears
   them after enrollment succeeds.

### 4.2 Daemon boot sequence (p2p)

[internal/daemon/nodeengined.go](node_engine/internal/daemon/nodeengined.go):

```mermaid
sequenceDiagram
    participant NE as NodeEngine daemon
    participant Peer as Bootstrap member
    participant NM as NetManager
    NE->>NE: model.SetNodeId(node_uuid) (no cluster handshake)
    alt pending --init
        NE->>NE: Genesis(): keypair+cert, mint 32-byte PSK, roster={self}
    else pending --join
        NE->>Peer: POST https://join/enroll {token, node_uuid, fingerprint}
        Peer-->>NE: {gossip_key, roster, seeds}
    end
    NE->>NE: clear pending_enroll
    opt no creds at all (bare --p2p on a fresh node)
        NE->>NE: Genesis()
    end
    NE->>NE: go ServeEnrollment(:50106)
    NE->>NM: systemctl start netmanager, then POST /register {mode:p2p, client_id, gossip_key, seeds, gossip_port, control_port}
    NM->>NM: StartMembership(PSK, seeds), registry, resolver, mDNS, proxy (AEAD), env (fixed subnet)
    NE->>NE: NewController, go Serve() (:50105, mTLS)
    NE->>NE: NodeStatusUpdater (keeps local CPU/mem fresh for bids; no MQTT)
    NE->>NM: AnnounceRoster(): advertise __roster__ entry with own fingerprint
    NE->>NM: AnnounceCapabilities(): advertise __caps__ entry, re-sent when it changes
    NE->>NM: ReconcileP2P(): read registry, restore or yield persisted jobs
```

Notes:

- A bare `--p2p` on a node with no credentials **bootstraps a new network**, the same as `--init`.
  This is intentional for single-node use. To join an existing network, pass `--join`.
- The NetManager receives the gossip PSK and seeds in its `/register` call
  ([requests/NetManagerRequests.go](node_engine/requests/NetManagerRequests.go)). Seeds are
  `p2p.bootstrap_peers` plus the stored ones: the seed returned by enrollment and the peers
  this node has seen live (see [§6](#6-membership-and-discovery)). The `--join` address is the
  *enrollment* endpoint (`:50106`), not a gossip seed. The seed comes back from enrollment as
  `<member-ip>:50104`.
- `nodeengine.service` is ordered `After/Wants=netmanager`, and both units are enabled so a reboot
  brings the node back into the mesh unattended.

### 4.3 NetManager registration

[server/server.go](net_manager/server/server.go) branches on `mode`:

- `registerCluster`: unchanged MQTT path, now on the fixed shared subnet.
- `registerP2P`:
  - sets `model.P2PMode = true`, so every MQTT-dependent path (deployment status, interest
    registration, address-change notifications) is skipped. There is no MQTT client in p2p mode.
  - starts memberlist with `DeriveGossipKey(gossip_key)` and the seeds, and wires `OnNodeLeave` /
    `OnNodeJoin` to POST `/ctrl/nodeleave` / `/ctrl/nodejoin` on the local NodeEngine.
  - creates the registry and the resolver, and starts the mDNS loop.
  - creates the proxy with `EnableDataEncryption(DeriveDataKey(gossip_key))`.
  - creates the environment on the fixed shared subnet and points its resolver at the p2p
    registry with `Env.Resolver().UseBackend(...)`, so cold lookups and interests go to the
    registry instead of MQTT.
  - starts `p2pRouteRefreshLoop` (every 5 s, see [§9.4](#94-keeping-routes-fresh)).

Both modes then run the same `startDatapath` step. It tells the translation table which node it
runs on, connects the proxy to the resolver, and starts the proxy's read loops.

---

## 5. Security model

P2P mode has **no CA**. Trust is **membership in a roster of certificate fingerprints**, and the roster
is distributed over the gossip channel, which is itself authenticated by a shared PSK. There are two
independent cryptographic gates:

| Plane | Gate | What it protects |
|---|---|---|
| Gossip (`:50104`) | Shared PSK (memberlist keyring, AES-GCM) | Who can join the mesh and read or inject membership and registry state |
| Data (`:50103`) | AEAD key derived from the PSK | Confidentiality and integrity of service traffic between nodes |
| Connections (`:50105`) | Mutual TLS; peer cert fingerprint must be in the roster | Who can deploy, bid, assign, rotate keys, read logs |
| Admission (`:50106`) | Single-use, TTL-bound token + joiner-side cert pin | Who can obtain the PSK in the first place |

### 5.1 Identity

`EnsureIdentity` creates an ECDSA P-256 keypair and a **self-signed** X.509 cert (CN = `node_uuid`,
valid for 5 years, server and client auth) on first use. The node's identity is its cert
**fingerprint**, `sha256:<hex of DER>`. The private key is written `0600` and never transmitted.

### 5.2 Genesis

`Genesis` creates the identity, mints a random 32-byte PSK (hex), and writes
`creds.json = {gossip_key, roster: {self: fingerprint}}` — no seeds, since there is no other
member yet; the seed refresh fills them in as members join. It is idempotent: if credentials exist, it
returns them unchanged.

### 5.3 Admission: `addp2p` → `/enroll`

```mermaid
sequenceDiagram
    participant Op as Operator on member M
    participant M as Member M (NodeEngine)
    participant J as Joining node J
    Op->>M: NodeEngine addp2p [--ttl 1h]
    M->>M: MintToken: "<id>.<secret>", store sha256(token)+expiry
    M-->>Op: prints install lines + "NodeEngine -d --p2p --join M:50106 --token ... --ca-hash sha256:<M's cert fp>"
    Op->>J: run the printed command
    J->>J: EnsureIdentity (own keypair + cert)
    J->>M: TLS handshake to :50106
    J->>J: VerifyPeerCertificate: sha256(M's cert) == --ca-hash ? else abort (MITM)
    J->>M: POST /enroll {token, node_uuid, fingerprint}
    M->>M: consumeToken: known? unused? unexpired? then mark used
    M->>M: roster[J] = fingerprint, save creds
    M-->>J: {gossip_key, roster, seeds:[M_ip:50104]}
    J->>J: save creds (roster includes self)
```

Properties:

- **Any member can onboard, and only members can.** Every member runs `/enroll`, and only
  members hold the PSK to hand out and can mint tokens.
- **Tokens** are single-use, have a TTL (`--ttl`, default 1 h), and are stored as hashes only. Reuse,
  expiry and unknown tokens are rejected with `403`. Of two requests presenting the same token at
  the same moment only one is admitted. The token can be given in the `OAKESTRA_P2P_TOKEN`
  environment variable instead of `--token`, which keeps it out of the process list; while it waits
  in `/etc/oakestra/conf.json` for the daemon to use it, that file is readable by root only.
- **A token admits a new node, not a replacement for a member.** A join that names the UUID of a
  member with another certificate is refused with `403` and does not use up the token: the member
  has to be revoked first.
- **The `--ca-hash` pin** is the fingerprint of the admitting member's self-signed cert. It
  arrives out of band in the copy-pasted command, so a man in the middle on `:50106` cannot
  impersonate the member without failing the pin check.
- The installer is unchanged. `addp2p` prints the existing install lines verbatim, and the join
  logic lives entirely in the boot command.

### 5.4 Roster propagation and mutual TLS

The admitting member records the new node in its own `creds.json`. For **every** member to learn
every identity, each NodeEngine also gossips its own fingerprint: `AnnounceRoster` advertises a
registry entry `{job_name: "__roster__", node_uuid, meta: fingerprint}`. That entry rides the
PSK-authenticated gossip, the same trust base as admission.

The control API ([tlsauth.go](node_engine/p2p/tlsauth.go)):

- **Server**: presents the node cert, `ClientAuth: RequireAnyClientCert`, and a custom
  `VerifyPeerCertificate` that accepts a client **iff its fingerprint is trusted**.
- **Client** (peer RPCs): presents the node cert and verifies the server by the same
  fingerprint check instead of chain validation.
- **Trusted set** = fingerprints in local `creds.json` ∪ all `__roster__` entries in the
  registry, cached for 10 s.

The NetManager and both `oak` CLIs authenticate to the local control API with the **same host
identity** (`/etc/oakestra/p2p/node.{crt,key}`), because they run on the same node. Reading that
key requires root, so p2p CLI commands are run with `sudo`.

If no credentials exist (pre-genesis), the control API falls back to plain HTTP. In normal p2p
operation the daemon always creates credentials before starting the controller, so this does not
happen.

### 5.5 Data-plane encryption

With a PSK present, the proxy encrypts each tunneled UDP payload with **XChaCha20-Poly1305**. The
key is `sha256("oakestra-data-plane|" + PSK)`, and a random 24-byte nonce is prepended to each
datagram. Datagrams that fail authentication (tampered, or sealed with a different key) are
dropped. Traffic between two services on the same node takes the local shortcut and is not
encrypted.

Sealing adds 40 bytes to every packet (the 24-byte nonce and a 16-byte tag). With encryption on,
the tunnel device, the container bridge and the container interfaces are therefore created with
an MTU 40 bytes smaller (1410 instead of the default 1450). A full-size packet is then no larger on
the wire than an unencrypted one, and the host does not have to fragment it.

### 5.6 Revocation and key rotation

`NodeEngine revoke <node-uuid>` calls `/ctrl/revoke` on the local daemon, which runs `RevokeAndRotate`:

1. Remove the node from the local roster and add it to the list of revoked nodes.
2. Mint a new random PSK.
3. Fan out `/ctrl/rotate {gossip_key, roster, revoked}` to every other live member over mTLS. The
   control plane is unaffected by the PSK change, so the fan-out keeps working mid-rotation. A
   member the rotation does not reach is offered it again every 30 s for 10 minutes.
4. Each member (and finally the revoker itself) saves the new credentials and calls NetManager
   `/p2p/rotate`. That installs the new key in the memberlist keyring, makes it primary, drops the
   old one, and re-keys the data plane. No restart is needed. Tunnel packets sealed under the old
   data key are still opened for 60 s, since members do not rotate at the same instant.

The revoked node still holds only the old PSK, so it can no longer read or inject gossip, nor,
once the 60 s have passed, tunnel traffic. Its certificate stops being accepted on the control
plane at once, including on a resumed TLS session, even though its `__roster__` announcement
stays in the registry until memberlist declares it dead (see [§10.2](#102-host-failure--failover)).
Enrolling the node again with a new token makes it a member again.

A node that is switched off stays listed in `GET /api/clusters` as `unreachable`, from the list
of known members each node keeps, until it is revoked. Any member that knows it can revoke it,
also one whose roster does not hold it. A node that leaves on purpose (`NodeEngine leave`,
`NodeEngine mode cluster`, or joining another network) tells the members to forget it
(`/ctrl/forget`, accepted only over a connection with that node's own certificate). This is best
effort.

If the daemon is down, the CLI falls back to removing the node from the local roster only. A
member the rotation never reached cannot decrypt gossip any more and has to re-enroll.

---

## 6. Membership and discovery

**Membership** is memberlist with `DefaultLANConfig`: SWIM failure detection with indirect
probes and suspicion. The node name is the `node_uuid`. The registry is attached as the memberlist
`Delegate`, so it replicates through memberlist's **push/pull anti-entropy** (a full-state exchange
with a random peer on every push/pull interval and on join).

Events ([membership.go](net_manager/p2p/membership.go)):

| memberlist event | NetManager action | NodeEngine reaction |
|---|---|---|
| `NotifyJoin(n)` | POST `/ctrl/nodejoin {node_uuid}` | Retry PENDING jobs; re-replicate custody |
| `NotifyLeave(n)` (dead or graceful leave) | `registry.DeleteByNode(n)`, then POST `/ctrl/nodeleave {node_uuid, lost}` | Failover for jobs it is primary custodian of; re-replicate custody |

**Discovery** decides only *where to knock*. It never grants trust, because the PSK still decides
who gets in:

- **Seeds**: every gossip endpoint the node knows — the one returned by enrollment, optional
  static `p2p.bootstrap_peers` (for routed setups where multicast doesn't reach), and the
  **peers it has seen live**. Once a minute the NodeEngine writes the gossip endpoint of every
  other live member into `creds.json` (`RememberSeeds`, [enroll.go](node_engine/p2p/enroll.go),
  driven by `seedRefreshLoop` in [control.go](node_engine/p2p/control.go)), capped at 32.
  Live members come first and older addresses only fill the remaining room, so stale entries
  never crowd out a member that is up. Revoked members are left out, and a revocation resets the
  list to the members that are live and still trusted. A seed is only an address to dial: it
  grants nothing, since the PSK decides who can join.
  Without this the node that **created** the network holds no seed at all — enrollment never
  handed it one, because at genesis there was no other member to point at — and a restart brings
  it back as a mesh of one, while the members it enrolled carry on without it. They hold *its*
  address, but a node dials its seeds only while starting up.
- **Re-dialling**: a node that sees itself as the **only** member re-dials its seeds every 30 s
  ([`runPeerRecovery`](net_manager/server/server.go)). This is what repairs a node that came up
  while its peers were down, or that came back after its peers had given up on it: they gossip to
  a dead member's address for `GossipToTheDeadTime` and never again after that, so beyond roughly
  half a minute of downtime neither side has anything left to dial.
- **mDNS** (`_oakestra-p2p._udp`): on top of that, a node that is alone advertises its gossip
  endpoint and browses for peers, joining any it finds. This recovers from seeds that are all
  stale, for example after DHCP churn. The advertised record carries the node's **gossip
  advertise address**, not whatever its hostname resolves to: a Debian/Ubuntu host maps its own
  hostname to `127.0.1.1` in `/etc/hosts`, and a peer that published that would be discovered at
  an address which, dialled from anywhere else, reaches the dialler itself.
  Setting `p2p.discovery` to `static` turns mDNS off: the node stays silent on the LAN and
  relies on its seeds alone. The seed re-dial still runs.

A candidate is dropped before it is dialled when it is this node's own endpoint, an unspecified
address, or a loopback address on this node's own gossip port (`dialablePeers`).

---

## 7. The gossiped service registry

### 7.1 Entry shape

One entry per **(job, hosting node)**:

```jsonc
{
  "job_name":   "myapp.prod.web.prod",   // app.appns.service.servicens
  "node_uuid":  "4c1e…",                 // hosting node
  "generation": 3,                       // highest generation among the instances below
  "version":    17,                      // per-entry LWW counter
  "ttl_deadline": 0,                     // unix seconds; 0 = no expiry (set on tombstones)
  "meta":       "",                      // payload of reserved entries (__roster__, __caps__, __blocks__, __portal__)
  "created_at": 1795804800,              // when the service was created; decides who keeps a contested address (§9.6)
  "rr_epoch":   0,                       // how often the RR ServiceIP was replaced; the highest is current
  "visibility": {                        // who may reach the job and whom it may reach (§9.5)
    "inbound":  {"scope": "app"},
    "outbound": {"scope": "app"}
  },
  "instances": [{
    "instance_number": 0,
    "generation":   3,                   // bumped each time this instance is (re)scheduled; higher wins
    "status":       "RUNNING",           // CREATING | RUNNING | DEAD | FAILED | COMPLETED (transitions only)
    "namespace_ip": "10.18.0.5",         // filled in by the hosting NetManager
    "host_ip":      "192.168.1.11",
    "host_port":    50103,
    "service_ip": [
      {"type": "RR",             "address": "10.30.77.4"},
      {"type": "InstanceNumber", "address": "10.30.142.9"}
    ]
  }]
}
```

### 7.2 Replication semantics

- `Put` (local origin) bumps `version` above the previous one.
- `Merge` (remote snapshot) keeps, per key, the entry with the **higher `version`**
  (last-writer-wins). Absent keys are not treated as deletions.
- **Removal is a tombstone.** Because merge has no notion of absence, deleting a key locally would be
  undone by the next push/pull with a peer that still has it. `Withdraw` therefore publishes the
  entry with the instance removed and `version+1`. If no instances remain, it also sets a TTL of
  10 min. A background loop prunes expired entries every 30 s.
- **Node departure** is handled by membership, not by tombstones: `NotifyLeave` deletes everything
  the departed node hosted on every node that observes the leave.

Every node holds the **whole** registry, so service listings and resolution are local map lookups.
Only coarse **status transitions** are written to it, never telemetry, which keeps it small.

### 7.3 The resolver

`ServiceResolver` ([resolver.go](net_manager/p2p/resolver.go)) is the p2p
replacement for the MQTT table query:

- `Resolve(x)` looks `x` up as a ServiceIP first, then as a job name, and converts the matching entries
  into the `TableEntry` shape the proxy already consumes.
- `RegisterInterest` / `Interests` record which services this node routes to, so the refresh loop
  knows what to re-read. Interests are kept for as long as the node keeps using the service.
- An optional `Searcher` (on-demand query for entries that have not converged yet) is supported by
  the interface but is not wired. Resolution is served from the replicated registry.

### 7.4 NodeEngine ↔ NetManager endpoints

Local only, served by the NetManager ([p2pRoutes.go](net_manager/server/p2pRoutes.go)).
All return `503` until the NetManager is registered in p2p mode.

| Endpoint | Used for |
|---|---|
| `GET /p2p/members` | Live membership `[{uuid, addr}]`: placement, custodian selection |
| `GET /p2p/services` | Full registry snapshot: `services ls`, the `/api/*` compat layer, roster, capabilities shortlist, reconcile, duplicate check |
| `POST /p2p/service` | Advertise. The NetManager fills in each instance's namespace IP (it owns them) and **seeds its own translation table** with the entry (see below). |
| `DELETE /p2p/service/{job}/{instance}` | Withdraw (tombstone) and drop the local translation rows |
| `POST /p2p/rotate` | Swap the gossip PSK and data key at runtime |

Seeding the local table on advertise matters. The proxy maps a packet's **source** namespace IP
to that instance's ServiceIP with a deliberately local-only lookup. In cluster mode the MQTT table
query fills those rows when a service is deployed. In p2p mode the resolver only fills in
*destinations*, so without seeding, a local container could never originate overlay traffic.

---

## 8. Deploying a service: sampled placement

### 8.1 Entry points

The same SLA JSON is accepted by the root orchestrator and by a p2p worker
([sla.go](node_engine/p2p/sla.go)):

- `NodeEngine deploy sla.json [--local]` → `POST /ctrl/deploy {sla, local}`
- `oak app create sla.json` on a p2p worker → `POST /api/application` (compat layer, same path)

`ExpandSLA` turns every microservice into a `DeployableService` with the 4-part job name
`app.appns.service.servicens`, the RR ServiceIP from `addresses.rr_ip` if given, the restart policy,
and a fully formed `model.Service`. `virtualization: container` maps to the `docker` runtime, and other
values pass through. Deploying a service places its first instance, instance `0`; more are added
by scaling ([§8.6](#86-scaling-a-service)).

### 8.2 Coordinator flow

The node that received the SLA is the coordinator. Placement works like picking the shortest of a
few checkout lines: rule out the lines you could never use, look at a few of the rest, and join the
shortest. For each job:

1. **RR ServiceIP**: use the SLA's `rr_ip`, or allocate one from the **coordinator's** IP block.
2. **Members**: read `/p2p/members`. If the list is unavailable or holds only this node, take the
   **local fast path** (also used for `--local`): evaluate the bid locally and assign to self.
3. **Shortlist, locally.** Every node gossips its static capabilities as a `__caps__` registry
   entry ([§8.3](#83-capabilities-and-the-shortlist)). The coordinator rules out every member whose
   capabilities can never fit the job: wrong runtime, missing CSI driver, or too little total memory,
   CPU or GPU. This needs no network traffic. A member whose `__caps__` entry hasn't arrived yet
   stays on the list, and the live check decides for it. If nothing is left, the job is
   unschedulable at once, with each member's reason.
4. **Sample.** Shuffle the shortlist and send a `BidRequest {job, runtime, memory, vcpus, vgpus,
   csi_drivers}` to the first `sched_sample` members (default 3) in parallel. The coordinator is a
   candidate like any other: it answers in-process only if it was sampled.
5. **Wait for every sampled answer**, bounded by `sched_probe_timeout_sec` (default 5 s). Negative
   answers carry a human-readable reason.
6. **Decide** with `bestRandomFit` over the members that have room.
7. **Assign**: `POST /ctrl/assign {job, generation}` to the winner. If the winner refuses or is
   unreachable, drop it and pick again from the remaining positives.
8. **Escalate.** If no sampled member has room, or none accepted the assign, repeat steps 5–7 once
   with **every other shortlisted member**. A job is only declared unschedulable when no matching
   member has room, never just because the sample was unlucky.
9. **Outcome**:
   - success: replicate custody to the job's custodian set ([§10.1](#101-custodianship)), result `SCHEDULED`.
     A node accepted the instance; it is not running yet (see [§8.5](#85-host-flow-handleassign)).
   - the service exists already: nothing is placed, result `EXISTS`. A client whose request was cut
     off can therefore ask again.
   - no capable node: **park as PENDING** ([§10.4](#104-pending-jobs)), result `PENDING` with every
     node's decline reason, including the members ruled out by the shortlist.

```mermaid
sequenceDiagram
    participant C as Coordinator
    participant P1 as Peer 1
    participant P2 as Peer 2 (winner)
    participant P3 as Peer 3
    participant NM2 as NetManager on P2
    C->>C: ExpandSLA, alloc RR IP
    C->>C: shortlist members by __caps__ (no traffic), shuffle, take 3
    par probe the sample
        C->>P1: POST /ctrl/bid
        C->>P2: POST /ctrl/bid
        C->>P3: POST /ctrl/bid
    end
    P1-->>C: {ok:false, reason:"needs 4096 MB, 1200 free"}
    P2-->>C: {ok:true, free_mem, vcpus, cpu_pct, csi}
    P3-->>C: {ok:true, ...}
    C->>C: all answered, bestRandomFit picks P2
    C->>P2: POST /ctrl/assign {job, generation:0}
    P2->>P2: re-evaluate bid (TOCTOU), alloc instance IP, DeployFn
    P2->>P2: store.Upsert(record), SaveCustody(self)
    P2->>NM2: POST /p2p/service (advertise RUNNING)
    P2-->>C: {ok:true}
    C->>C: replicateCustody (host + k-1 HRW backups)
```

**Why sample rather than ask everyone.** Asking every member costs one request per node per
deploy, and reveals every node's load to every coordinator. Asking a few random matching members
is nearly as good at spreading load: this is the "power of two choices" result, where picking the
best of 2–3 random candidates already avoids most overloaded nodes. Each deploy costs a fixed
handful of requests however large the mesh grows. Waiting for **all** sampled answers matters. A
round that stopped at the first positive answer would always choose the coordinator, whose
in-process answer arrives before any peer's.

### 8.3 Capabilities and the shortlist

Each NodeEngine runs `AnnounceCapabilities` ([capabilities.go](node_engine/p2p/capabilities.go))
from startup. It advertises one registry entry per node:

```jsonc
{ "job_name": "__caps__", "node_uuid": "4c1e…",
  "meta": "{\"arch\":\"amd64\",\"runtimes\":[\"docker\"],\"csi_drivers\":[\"nfs.csi.k8s.io\"],
            \"vcpus\":4,\"memory_mb\":8192,\"vgpus\":0}" }
```

Only **static** properties are gossiped: what the node could run if it were empty. `memory_mb` is
the machine's total memory. Live load never enters the registry. Every minute the node compares its
capabilities with what it last announced, for example after a CSI driver comes up, and re-advertises
only if they changed. A departed node's `__caps__` entry is removed with the rest of its entries on
`NotifyLeave`.

`Capabilities.Match` is the static half of the bid check. `evaluateBid`
([§8.4](#84-bid-evaluation)) is the live half, run only on sampled members.

### 8.4 Bid evaluation

`evaluateBid` answers "can this node host the job right now?". All of the following must hold:

- the runtime is in the node's supported technologies;
- every CSI driver the job's volumes need has been probed successfully on this node;
- free memory ≥ requested memory (free = the memory the system reports as available, less what
  accepted instances that are still being created asked for);
- CPU cores ≥ requested vCPUs, and GPU cores ≥ requested vGPUs;
- the job is not pinned to another node.

**Pinning a service to a node.** A `direct` constraint in the SLA microservice,
`{"type": "direct", "node": "<node UUID>"}`, pins the service: only that member is asked for a
bid, and every node declines a job pinned elsewhere. `cluster`, if given, must be `p2p`; any other
value is refused when the SLA is expanded, as are two direct constraints naming different nodes.
A pinned service runs on its node or nowhere: while the node is away, lacks room or lacks a CSI
driver, the service is parked as PENDING ([§10.4](#104-pending-jobs)) and never moves to another
node, also on failover. Other constraint types are accepted and have no effect.

The same function backs `NodeEngine members capacity`, which can evaluate a hypothetical job on
every member and print each node's decline reason without deploying anything.

### 8.5 Host flow (`handleAssign`)

1. **TOCTOU re-check**: evaluate the bid again, because capacity may have gone since bidding.
2. Allocate the **instance ServiceIP** from the **host's own** block. The host is the node that
   actually runs the workload, so its block is the single source of uniqueness.
3. Persist to `deployments.json` with the generation (`desired_state: running`), so a restart
   in the middle of the next steps picks the instance up again.
4. Save a custody record for itself. The host is always one of its own custodians.
5. Advertise to the registry with status `CREATING`, and accept the assign.
6. Deploy through the runtime **in the background**, then advertise `RUNNING`, or `FAILED` with
   the runtime's reason.

The assign is answered before the instance runs because preparing it can take many minutes:
pulling an image, or a CSI driver that downloads the volume's content (a model of tens of
gigabytes). Whoever asked for the service gets an answer at once and follows the instance's
status. The consequence is that an instance that cannot be started stays on the node that
accepted it, listed as `FAILED`, like one whose container exited. It is not offered to another
node: the bid already checked what a node can know in advance (runtime, room, CSI drivers), and
what is left (an image that does not exist, a volume that cannot be fetched) fails the same way
everywhere.

Undeploying an instance that is still being created removes it at once; if the runtime starts
its container afterwards, the host stops it again.

The statuses are the deployment statuses of the root orchestrator
(`libraries/oakestra-utils`, `types/statuses.py`), defined for the node engine in
[statuses.go](node_engine/p2p/statuses.go): `CREATING`, `RUNNING`, `FAILED`, `DEAD` and
`COMPLETED`. Runtime status changes after the start (`DEAD`, `FAILED`, `COMPLETED`) are
re-advertised by `ReportStatus`, which the daemon wires in as the runtime status callback.

The registry holds one entry per (job, node), so a node always advertises **all** the instances
of a job it hosts in one entry (`advertiseJob`), rebuilt from its deployment store.

### 8.6 Scaling a service

A service runs as numbered **instances** behind one RR ServiceIP, as in cluster mode. Each
instance is placed on its own through the flow above, so replicas spread over the nodes that have
room. Each has its own instance ServiceIP, its own custody record and its own generation, so
instances fail over, get retried and get removed independently. Traffic to the RR ServiceIP is
balanced over all of them; a new instance starts receiving traffic on other nodes once the
registry has converged and their next route refresh runs ([§9.4](#94-keeping-routes-fresh)).

| Operation | How |
|---|---|
| Set the number of instances | `NodeEngine scale <job> <replicas>` (`POST /ctrl/scale`) |
| Add one instance | `oak service deploy` (`POST /api/service/{id}/instance`) |
| Remove one instance | `NodeEngine undeploy <job> <instance>`, or `DELETE /api/service/{id}/instance/{n}` |

- **Scaling up** (`ScaleUp`) takes the service's definition from a custody record, on this node
  or else from a node hosting one of its instances, picks the next free instance number, and
  places it. An instance that fits nowhere is parked as PENDING like any other.
- **Scaling down** removes the highest-numbered instances.
- **The service lives as long as it has an instance.** Removing the last one, or scaling to 0,
  deletes the service. Only then is its RR ServiceIP released, on the node that allocated it:
  the address belongs to the service, not to an instance or a node.
- **Any node can scale any service.** If two nodes scale the same service up at the same moment,
  both can pick the same instance number. The duplicate check
  ([§10.6](#106-duplicate-placements-and-partitions)) then keeps one of the two, so that scale-up
  adds one instance, not two.

**A removal needs the host's confirmation.** The node asked to remove an instance it does not host
asks every member that advertises it, or that the custody records name as its host, to stop it
(`DELETE /ctrl/services/{job}/{instance}` with `X-Oakestra-Forwarded`), and drops custody only when
each has confirmed. A `404` confirms: that member has no copy. A host that does not answer, answers
with an error, or has dropped out of the network (or, when nothing names a host, a member that
does not say what it holds) leaves custody and the RR ServiceIP as they were;
the request fails (`502` on the API) and can be repeated. A host that is revoked
([§5.6](#56-revocation-and-key-rotation)) is not waited for: that is how to remove the services of a
node that is gone for good. `NodeEngine revoke` works on any member that knows that node.

---

## 9. Addressing and the data plane

### 9.1 Two kinds of addresses

| Address | Range | Unique where | Allocated by |
|---|---|---|---|
| **Namespace IP** (container's real IP) | Fixed `10.18.0.0` (v6 `fc00::`), the same on every node | Only within a node | Hosting NetManager |
| **RR ServiceIP** (the service's address) | `10.30.0.0/16`, from the coordinator's `/24` for the app | Among the services that can see each other (the app's group, [§9.6](#96-keeping-addresses-apart)) | The coordinator, once, when the service is created. Kept across failover and scaling, released when the service is deleted. |
| **Instance IP** | One `/24` per node inside the global range, `10.20.0.0/14` by default | Network-wide | The host of that instance. Released when the instance stops there. |

A service with inbound scope `platform` ([§9.5](#95-service-visibility)) is the exception among
RR ServiceIPs: any app may call it, so its address is taken from the coordinator's block of the
global range, where no service of any app can hold the same one. An `rr_ip` requested in the SLA
is checked the same way: inside the global range for a platform-wide service, inside
`10.30.0.0/16` for every other, or the deployment is refused.

An instance IP is the source address of every packet the instance sends through the overlay, so
it is what identifies a caller to the service it calls and where the answers go. That is why it
has a range of its own, separate from the addresses services are reached at.

A node allocates from `/24` blocks it claims: one in the global range, and one in the service
range for each app it creates services for ([ipam.go](node_engine/p2p/ipam.go)). The starting
block is derived by hashing the node UUID (with the app name, for a service block), or is
`p2p.service_ip_block` if set. [§9.6](#96-keeping-addresses-apart) describes how two nodes are
kept from handing out the same address.

The global range is a property of the network, not of a node: every member has to route the same
one. It is fixed by the node that creates the network (`p2p.global_ip_range`, default
`10.20.0.0/14`), stored with the network credentials, handed to each joiner at enrollment, and
passed to the NetManager at registration. Choose it so that it does not overlap a network any
node sits on.

### 9.2 Why a shared namespace subnet works

Previously, every worker requested a unique namespace subnet from the cluster or root, because the proxy
forwarded a packet by **looking the destination namespace IP up globally** to find its node. With
a shared subnet, many nodes may host a container at `10.18.0.5`, which would make that lookup
ambiguous.

The fix ([proxy/Datapath.go](net_manager/proxy/Datapath.go)): when the
proxy picks a concrete instance for a ServiceIP, the flow's cached `Route` records that
instance's **node endpoint** (`DstNode:DstNodePort`), taken from the table entry it chose.
Forwarding uses that endpoint directly and never re-resolves the namespace IP.

The translation table ([TableEntryCache](net_manager/TableEntryCache/serviceTranslationTable.go))
keeps shared addresses unambiguous within one node. It knows which node it runs on
(`SetLocalNode`, set when the datapath starts and whenever the node's address changes):

- **Source translation prefers the local node.** The namespace-IP indexes behind
  `SearchInstanceIPByNsIP` let an entry hosted on this node win over a remote one. Otherwise a
  remote instance with the same namespace IP could have its instance IP stamped on our outgoing
  packets, and replies would go to the wrong node.
- **Eviction is per node.** `ReplaceJobEntries` displaces an existing row only if it has the
  same namespace IP **on the same node**, and `RemoveByNsip` removes the local instance's row.

### 9.3 Packet walk-through

A client container on node A calls `10.30.77.4` (the RR ServiceIP of `web`), which runs on node B:

1. The packet hits A's `goProxyTun`. The proxy's flow cache has no route for this flow yet.
2. **Translation table miss.** The resolver starts a background lookup through its p2p backend,
   which reads A's registry replica and installs the table entries for every `web` instance, and
   registers the interest. The packet waits in a short replay queue instead of being dropped, and
   is replayed once the lookup finishes.
3. The proxy picks an instance (round-robin), rewrites the destination to its namespace IP and the
   source to the client's own instance IP, and caches the route, including B's endpoint, for the
   rest of the flow.
4. Packets read in one batch are grouped per destination node. Each group's payloads are
   **sealed** (XChaCha20-Poly1305) and sent to `B:50103` in one write.
5. B **opens** each datagram (dropping anything that fails authentication), rewrites addresses
   back, and delivers it into `web`'s namespace. Replies take the reverse path.

### 9.4 Keeping routes fresh

In cluster mode the broker pushes table updates to interested nodes. In p2p mode nothing is pushed, and
a resolved ServiceIP would otherwise stay cached indefinitely. `p2pRouteRefreshLoop` therefore
runs the resolver's `RefreshRoutes` every **5 s**. For each target (every interest, plus every RR
address already in the table), it re-resolves against the local registry and **replaces** that
job's rows in one step. Established flows keep the instance they were pinned to as long as it is
still listed. A replica moved by failover joins the rotation, and a vanished one drops out, within one
interval after the registry converges. The registry is an in-memory map, so the refresh is cheap.

### 9.5 Service visibility

Every service declares who may reach it (`inbound`) and whom it may reach (`outbound`) in its
SLA. A connection needs the caller's outbound rule and the callee's inbound rule to both extend
to the other side.

```jsonc
"visibility": {
  "inbound":  {"scope": "shared", "apps": ["otherapp.otherns"]},
  "outbound": {"scope": "app"}
}
```

| Scope | Extends to |
|---|---|
| `service` | Services of the same app in the same service namespace |
| `app` (default, both directions) | Every service of the same app |
| `shared` | The same app plus the apps listed in `apps`, each as `appname.appns` |
| `platform` (inbound only) | Every app. Callers need no matching outbound rule unless theirs is `service` |

The scopes nest: `shared` includes `app`, which includes `service`.

The SLA's `visibility` is validated when the SLA is expanded, stored with the service, and
advertised in the job's registry entry, so every node holds the rules of every job and enforces
them without asking anyone. Enforcement happens in the calling node's NetManager when a flow is
first routed: a Service IP resolves only to the instances the calling service may reach. Answers
to a caller are always let through to that caller's instance address, so a service that may be
called by more services than it may call can still reply.

The receiving node checks again before it delivers the packet that opens an exchange (a TCP SYN,
or the first datagram of a UDP caller). It identifies the caller by the packet's source, the
caller's instance IP, looks its rules up in the registry, and drops the packet if the callee does
not admit that caller. A member with a modified NetManager therefore cannot reach a service that
does not let it in.

Only services can use Service IPs. A packet from the node itself has no service behind it and is
not routed; expose a port on the host address for anything outside the overlay.

### 9.6 Keeping addresses apart

Addresses are handed out by whichever node creates a service or hosts an instance, with nobody
to ask. How far an address has to be unique depends on its range:

- A **global address** (an instance IP, or the ServiceIP of a platform-wide service) must be
  unique in the whole network.
- A **service address** must be unique within its app's **group**: the apps connected to it by
  `shared` visibility rules, directly or through other apps. One rule connects two apps,
  whichever side declares it. Two apps in different groups can hold the same `10.30.x.y`, and
  each caller is routed to the one it can see.

Three mechanisms keep addresses apart ([addressing.go](node_engine/p2p/addressing.go)):

1. **Look before picking.** A node allocating an address skips every address the registry, its
   custody records, and its own earlier allocations show as in use in the scope that matters.
2. **Block claims.** Every node gossips the blocks it allocates from as a `__blocks__` registry
   entry: `{"global": "10.20.5.0/24", "service": {"myapp.prod": "10.30.7.0/24"}}`. When two nodes
   claim the same block where it matters (the global block; a service block for apps of one
   group), the node with the higher UUID moves to the next block nobody claims. Addresses already
   handed out stay. Once two nodes have seen each other's claims they cannot pick the same
   address even at the same moment.
3. **Repair.** Both of the above need the two nodes to have heard of each other, which a
   partition prevents. So every 15 s each node checks what it hosts against the registry. If two
   holders share an address in a scope where it must be unique, the one whose service was
   **created later** moves (ties go to the higher job name, so every node agrees):
   - For a **service address**, the node hosting the service's lowest instance picks a new
     address and advertises it with a higher `rr_epoch`. Every other host and custodian of the
     service adopts the address with the highest epoch it sees.
   - For an **instance IP**, the hosting node picks a new one and re-advertises.

   Nothing is restarted: only the translation tables change. Connections through the old address
   break, and a client that had the old address configured now reaches whoever kept it, if that
   service is within its visibility.

A deployment is refused before anything is created when it could only work by taking a running
service's address away:

- Its `shared` rules would put two existing services that hold the same address into one group.
  The error names both services and the address. Redeploy one of them, so it gets another
  address, and deploy again.
- It requests an `rr_ip` that a service it could not be told apart from already holds.

In cluster mode neither can happen: the root hands out every address from one pool, and already
refuses an `rr_ip` another service holds.

A block claim is not waited on before the first address is taken from the block. The registry
spreads by periodic full-state exchange, so a short wait would not tell a node whether anyone
objected; the repair step is what the guarantee rests on.

---

## 10. Failure handling

### 10.1 Custodianship

Every instance's SLA is stored on **k custodians** (`p2p.replica_factor`, default 3): the host plus
the top k−1 other live members by **Highest-Random-Weight (rendezvous) hashing** of `(job, node)`
([custody.go](node_engine/p2p/custody.go)). HRW is deterministic, so **every node computes
the same custodian order with no coordination**.

Custody is replicated by direct unicast (`POST /ctrl/custody`) after every successful
(re)schedule. On every membership change, the **host** re-replicates its jobs' custody to the
current HRW set (`reReplicateCustody`), which restores k live copies after churn. Exactly one node
does this per instance. There is one custody record per instance; all instances of a job share
the same custodian order.

Custody (full SLA, held by a few nodes) and the registry (small, held by every node) are
intentionally separate. Resolution stays fast, and SLA copies don't have to be gossiped to every
node.

### 10.2 Host failure → failover

```mermaid
sequenceDiagram
    participant ML as memberlist (on every node)
    participant NM as NetManager (custodian X)
    participant NE as NodeEngine (custodian X)
    participant W as New host
    ML->>NM: NotifyLeave(host H)
    NM->>NM: registry.DeleteByNode(H)
    NM->>NE: POST /ctrl/nodeleave {H, lost}
    NE->>NE: H in announced maintenance window? then stop
    loop each custody record with host == H
        NE->>NE: restart_policy none (or one-shot)? then skip
        NE->>NE: PrimaryLiveCustodian(job, live, H) == me? else skip
        NE->>NE: registry shows the job live elsewhere? then follow it, skip
        NE->>W: sampled placement + assign with generation+1 (RR IP preserved)
        NE->>NE: replicateCustody(new host)  /  or parkPending
    end
    NE->>NE: reReplicateCustody()
```

- **Exactly one rescheduler.** Only the first live node in HRW order (excluding the dead host)
  acts. Every custodian computes the same answer.
- **No second copy.** If the registry already shows the job running on a live node, the custodian
  updates its record to that host instead of rescheduling ([§10.6](#106-duplicate-placements-and-partitions)).
- **Clients don't change anything.** The job's **RR ServiceIP is preserved**. The new host allocates a
  new instance IP from its own block and advertises, and the 5 s route refresh moves traffic over.
- **Restart policy** (`p2p_restart_policy` per microservice in the SLA): `reschedule` (default)
  or `none`. One-shot services default to `none`, so they are reported and never re-run elsewhere.

### 10.3 Reboot and the generation rule

A rebooting host can come back after its jobs have already been failed over. `ReconcileP2P` runs at
daemon start:

1. Wait about 3 s for anti-entropy to converge after re-joining.
2. For every persisted `desired_state: running` record, check the registry for an entry of the same
   job on **another** node with `generation ≥` this record's generation.
   - **If one exists, yield.** The job was re-placed while this node was down, so the newer decision wins.
     The node removes the record and frees the IP.
   - **If none exists, reclaim.** It redeploys from the store with the **same** IPs and generation, then
     re-advertises.
3. A one-shot job that had finished is not run again: its record says so (`completed`), and the node
   only advertises it as `COMPLETED`, with what the runtime said, until it is removed. A job that
   had not finished, or had failed, is started again like any other instance.

Each node reconciles before reclaiming, so a returning host can never create a duplicate of a job
that was already moved.

### 10.4 PENDING jobs

When placement finds no capable node, even after escalating to the whole shortlist, the job is
**parked, not dropped**:

- A custody record with `pending: true` (no host, no instance IP) is written to the job's
  custodians.
- **Retry triggers**: every `NodeJoin`, since new capacity may have arrived, plus a backstop timer every
  `p2p.sched_retry_max_sec` (default 300 s).
- **One retrier.** Only the primary live HRW custodian retries each pending job.
- **Cheap retries.** A retry starts with the local shortlist, so while no member's capabilities
  match the job, retrying costs no network traffic at all.
- PENDING jobs show up in `services ls` as `PENDING (unschedulable, retrying)`, and in
  `GET /api/services` as a service with status `PENDING`, no instances, and the reason of the
  last attempt in `status_detail`. The reason is stored in the custody record (`detail`).

### 10.5 Planned maintenance

`NodeEngine drain --maintenance 30m` broadcasts `/ctrl/maintenance-mark {node, until}` to every member.
If that node then disappears **inside** the window, peers skip failover, and the node reclaims its
jobs from its own store on return ([§10.3](#103-reboot-and-the-generation-rule)). A plain
`drain` (no window) undeploys everything hosted locally.

A graceful shutdown sends a memberlist *leave*, as opposed to a crash timing out. Both cause a
`NotifyLeave`, so a planned restart without `--maintenance` **will** trigger failover.

### 10.6 Duplicate placements and partitions

A job can end up running on two nodes:

- **Partitions.** Each side of a partition sees the other side as dead, and each side may
  reschedule the other side's jobs. Both copies keep serving within their own partition.
- **Lost assign replies.** If a host deployed the job but its reply to the coordinator was lost,
  the coordinator places the job again.

Duplicates are **resolved deterministically, without coordination**
([duplicates.go](node_engine/p2p/duplicates.go)). Every 15 s each node compares the jobs it
hosts against the registry. When another node also has a live placement of the same job, every
node applies the same rule:

1. the placement with the **higher generation** wins, because it is the more recent scheduling decision;
2. on equal generations, the placement on the **lower node UUID** wins.

The losing host stops its copy, withdraws it from the registry, frees its instance IP, and points
its custody record at the survivor. The survivor does nothing. Because every node computes the
same answer from the same registry, exactly one copy remains once the registry has converged.

Failover also checks the registry. Before a custodian reschedules a job whose host died, it looks
for a live placement of that job elsewhere. If it finds one, it updates its custody record to
that host instead of creating another copy. This covers custody records that went stale while a
duplicate was resolved.

The reboot rule in [§10.3](#103-reboot-and-the-generation-rule) uses the same ordering. A returning
host yields before it restarts anything, so a reboot never creates a duplicate in the first place.

---

## 11. Using the oak CLI

The `oak` CLI (`oakestra-cli/oak_cli`, built on the `oakestra-go` client library) detects a p2p
worker by reading `/etc/oakestra/conf.json`. If `mode == "p2p"`:

- the client's base URL becomes `https://127.0.0.1:50105` (the local NodeEngine);
- requests use an mTLS client with `/etc/oakestra/p2p/node.{crt,key}`, which only root can read,
  so the commands are run with `sudo`;
- no login is made and no token is sent.

No reconfiguration is needed: a worker in p2p mode means the CLI is in p2p mode. `oak config mode
root|p2p|auto` overrides the detection. `oak p2p status` and `oak p2p nodes` show what is
specific to a p2p network, and `oak service logs` fetches logs from the instance's host.

The NodeEngine serves a **root-API-compatible subset** built from the gossiped registry, so the CLIs'
existing typed clients parse the responses unchanged:

| Endpoint | Behaviour on a p2p worker |
|---|---|
| `POST/PUT /api/application` | Same as `/ctrl/deploy`: expand the SLA and place each service |
| `GET /api/applications` | Applications synthesised from job names (`app.appns`) |
| `GET /api/services[/{appID}]` | Services built from registry entries (`microserviceID` = full job name, `instance_list` from instances), plus parked ones as `PENDING`. Each carries what it was deployed with (`sla`, `application_desc`, `created_at`, `created_by`), which is part of the custody records: the node merges its own with what the other members answer on `GET /ctrl/details` (3 s limit, result reused for 2 s). `sla.environment` is left out for a portal user who may only read. An instance that is not running carries what its host says in `status_detail` (the start error, or how the container exited), whole, in the registry entry. See [details.go](node_engine/p2p/details.go). |
| `GET /api/service/{id}` | One service |
| `POST /api/service/{id}/instance` | Adds one instance. The first call after a create is the instance the create already placed (see below). |
| `DELETE /api/service/{id}/instance/{n}` | Removes that instance; removing the last one deletes the service |
| `GET /api/application/{appID}` | One application |
| `DELETE /api/application/{appID}` | Removes every service of the application |
| `POST /api/service` | Same as `POST /api/application`: the body is an SLA |
| `DELETE /api/service/{id}` | Removes the service with all its instances |
| `GET /api/service/{id}/instance/{n}/logs[?tail=N]` | The end of one instance's log, fetched from its host |
| `GET /api/clusters`, `GET /api/clusters/active` | A list with one cluster, `_id` `p2p`: the whole network, with totals over the nodes that answered and a `nodes` array of its members ([clusters.go](node_engine/p2p/clusters.go)). Each instance in the service endpoints carries `cluster_id: "p2p"` and the hosting node's UUID as `worker_id`. |

**Create and deploy.** On a root orchestrator, creating an application registers its services with
no instances, and each `oak service deploy` starts one. A p2p network has nowhere to keep a service
that runs nowhere, so creating it already places instance 0. The first deploy after a create is
therefore counted as that instance, and each later deploy adds one. `oak app create -d`, and
`oak app create` followed by `oak service deploy`, end with the same number of instances as on a
root orchestrator; the only difference is that the first instance starts at create time.

`oak worker …` passes through to the `NodeEngine` binary, so p2p lifecycle commands
(`addp2p`, `deploy`, `drain`, `revoke`, …) are also available through `oak`.

---

## 12. Operating a P2P network

### 12.1 NodeEngine commands

| Command | What it does |
|---|---|
| `NodeEngine -d --p2p --init` | Create a new network |
| `NodeEngine -d --p2p --join … --token … --ca-hash …` | Join an existing network |
| `NodeEngine -d --p2p` | Start or restart with stored credentials (bootstraps a new network if there are none) |
| `NodeEngine addp2p [--ttl 1h]` | Mint a single-use join token and print the commands to run on the new node |
| `NodeEngine members` | Authenticated members of the network |
| `NodeEngine members capacity [node] [--runtime --memory --vcpus --vgpus --csi] [--json]` | Every member's schedulable capacity, and whether it would bid on the described job (with reasons) |
| `NodeEngine deploy sla.json [--local]` | Schedule across the network, or pin to this node |
| `NodeEngine undeploy <job> [instance]` | Stop and deregister one instance (default 0). Forwarded to the host if it is remote; its custody is dropped everywhere once the host has confirmed, else the command fails and can be repeated. Removing the last instance deletes the service. |
| `NodeEngine scale <job> <replicas>` | Set how many instances of a deployed service run. 0 deletes it. |
| `NodeEngine services ls` | All services network-wide, read from the local registry replica, plus PENDING jobs |
| `NodeEngine services logs <job> [instance] [--tail N]` | Logs, proxied to the hosting node if needed. Logs are never gossiped. |
| `NodeEngine services inspect <job>` | Registry view of one service: host, IPs, status, generation |
| `NodeEngine drain [--maintenance <dur>]` | Undeploy everything local, or announce a maintenance window |
| `NodeEngine leave` | Tell the members that this node is leaving, so that they do not list it as unreachable; also before uninstalling. Stops nothing and says how many members were told: stop the node within 5 minutes, or it is kept track of again. Fails outside p2p mode, when the engine does not answer and when no member could be told |
| `NodeEngine revoke <node-uuid>` | Evict a member and rotate network keys |
| `NodeEngine addons install <definition.json>` / `addons ls` / `addons rm <name>` | Install, list and remove addons ([§12.5](#125-addons)). |
| `NodeEngine portal link <url> --installation <id> --code <code> [--cert sha256:…]` | Link the network to a portal its users manage it through ([§12.4](#124-linking-a-portal)). At first start the same is done with `--portal`, `--installation`, `--portal-code` and `--portal-cert`. |
| `NodeEngine portal status` / `unlink` | Show the link and which node holds the connection, or remove the link from the whole network |
| `NodeEngine config mode p2p\|cluster\|show` | Switch modes (see below) |
| `NodeEngine config sched [--sample N] [--probe-timeout S]` | Show or tune placement parameters |

### 12.2 Switching modes

- **cluster → p2p** (`--p2p` or `config mode p2p`): warns that locally persisted deployments won't
  be restored, and reminds you to undeploy this node's services at the root as well. Cluster
  workloads belong to the orchestrator.
- **p2p → cluster** (`config mode cluster <ip> [-p port]`): **drains** every locally hosted p2p
  service through the control API first, then rewrites the config and restarts both `netmanager` and
  `nodeengine`. The drain is needed because the ServiceIP authority and the discovery mechanism
  change, and old instances would leave stale overlay state behind.

### 12.3 Troubleshooting pointers

- `journalctl -u nodeengine` / `-u netmanager`. Log lines are prefixed `p2p:`, `p2p sched:`,
  `p2p failover:`, `p2p reconcile:`, `p2p enroll:`.
- "trust-anchor pin mismatch": the `--ca-hash` doesn't match the member at `--join`. Re-run
  `addp2p` on the intended member.
- "token already used / expired / unknown": mint a new one with `addp2p`.
- `members` shows only self while the other members see each other — one node in a network of
  its own: it has nothing left to dial. Check `seeds` in `/etc/oakestra/p2p/creds.json`, and that
  `:50104/udp` is reachable both ways. The node re-dials its seeds every 30 s and, on a flat LAN,
  finds peers over mDNS; `journalctl -u netmanager | grep "p2p gossip:"` shows what gossip itself
  refused, such as a member coming back on a different IP while the mesh still holds the old one.
  To merge the halves by hand, add a live member to `p2p.bootstrap_peers` and restart `netmanager`.
- PENDING jobs: `members capacity --runtime … --memory …` shows exactly why each node declines.
- mTLS rejections ("fingerprint not in the member roster"): the peer's `__roster__` entry hasn't
  converged yet, or the peer was revoked.

The troubleshoot skill ([SKILLS/troubleshoot-oakestra.md](SKILLS/troubleshoot-oakestra.md)) has a
p2p section under worker diagnostics.

### 12.4 Linking a portal

A network can be managed from a **portal**: a dashboard hosted wherever the nodes can reach it,
public or on the local network. The nodes do not need to be reachable from it. What a portal has
to implement, and the API it gets, is in [P2P_PORTAL.md](P2P_PORTAL.md); this is the node's side
([portal.go](node_engine/p2p/portal.go), [portalauth.go](node_engine/p2p/portalauth.go)).

- **Linking** registers the network with the portal once, using the installation id and one-time
  code the portal issued. The answer (a secret for the connection, and the identity provider whose
  user tokens to accept) is stored with the network credentials in `creds.json`.
- **Every member gets the link.** A joining node receives it at enrollment. Members that were
  already there learn from the gossip (a `__portal__` registry entry carrying the link's
  timestamp) that a newer link state exists and fetch it from a member that has it, over the
  control API. Unlinking spreads the same way.
- **One member is the gateway**: the one with the lowest UUID among the members that are up, not
  in a maintenance window, and have not reported the portal out of their reach. Only the gateway
  connects, with an outbound WebSocket. Each member works this out from its own membership view
  every 5 s, so when the gateway disappears the next member connects by itself, and when a member
  with a lower UUID appears the current gateway hangs up.
- **A gateway that cannot reach the portal** for a minute announces it in its `__portal__` entry
  and steps aside for ten minutes, so the next member tries. If the portal is down for everyone,
  the members step aside in turn and the network stays quiet until the first is due again.
- **Requests** arrive on the connection for the `/api/...` routes of [§11](#11-using-the-oak-cli)
  and are handled in-process by the same handlers. Each carries the token of the user who made it.
  The node verifies it against the identity provider's published keys (signature, issuer, expiry,
  and that it is addressed to this installation) and checks the user's role: any role may read,
  `Admin` and `Application_Provider` may change what runs. The portal's own word counts for
  nothing. Every relayed request is logged with the user's name.
- **Without a link nothing connects outward**, and the control API keeps accepting members only.
  The CLI on the nodes works the same with or without a portal.

---

### 12.5 Addons

A P2P network runs addons whose definition has `p2p` in its `scope`. An addon is installed with
its definition (`NodeEngine addons install <file>`, or `POST /api/v1/addons`) and becomes an
ordinary application, `<name>.addon`; its services carry the addon's mark in their custody
records, which is the only record of the addon there is.

- **Operating Oakestra.** Each node serves one UNIX socket per addon it hosts
  (`/run/oakestra/addons/<name>/api.sock`) and mounts its directory into that addon's containers
  only. The socket serves the application API, limited to what an addon may do
  (`authorizeAddon`): read everything, deploy, and change or remove only what it deployed itself.
- **UI.** `GET /api/v1/ui-addons` lists the addons with a UI; `/addon-assets/<name>/…` reaches
  the UI container on the node that hosts it, at its address on that node's bridge, and is
  handed there by any other node. Through a portal these requests are streamed (`streamPortal`).

[P2P_ADDONS.md](P2P_ADDONS.md) has the full description; the code is in
[addons.go](node_engine/p2p/addons.go).

## 13. Reference

### 13.1 Control API (`:50105`, mTLS)

| Endpoint | Caller | Purpose |
|---|---|---|
| `POST /ctrl/deploy` | CLI | Expand and schedule an SLA (coordinator role) |
| `GET /ctrl/details` | Any member answering an API listing | What this node's custody records say about each service: SLA entry, creator, address, parked instances, and on which node each instance was last placed |
| `POST /ctrl/bid` | Coordinator's placement probe | Evaluate a `BidRequest` against live free resources |
| `POST /ctrl/assign` | Peer coordinator | Host the job (TOCTOU, IP alloc, deploy, persist, advertise) |
| `POST /ctrl/custody` | Peer | Store a custody record |
| `GET /ctrl/custody/{job}` | Peer | Return a custody record for the job (its service definition, for scaling) |
| `DELETE /ctrl/custody/{job}/{instance}[?free_rr=<ip>]` | Peer | Drop one instance's custody record; with `free_rr`, also release the deleted service's RR ServiceIP |
| `POST /ctrl/scale` | CLI | Set a service's number of instances |
| `POST /ctrl/nodeleave` | Local NetManager | Failover trigger |
| `POST /ctrl/nodejoin` | Local NetManager | PENDING retry + custody re-replication |
| `POST /ctrl/maintenance` | CLI | Announce own maintenance window to all peers |
| `POST /ctrl/maintenance-mark` | Peer | Record a peer's maintenance window |
| `POST /ctrl/leave` | CLI | Tell the members that this node is leaving; answers `{told, members}` |
| `POST /ctrl/forget` | Leaving peer | Drop it from the list of known members |
| `POST /ctrl/revoke` | CLI | Revoke a member and rotate keys |
| `POST /ctrl/rotate` | Revoking peer | Apply a new PSK and roster |
| `GET /ctrl/services` | CLI | Network-wide service view |
| `DELETE /ctrl/services/{job}/{instance}` | CLI / peer | Undeploy (forwarded to host if remote; `502` when a host did not confirm). With `X-Oakestra-Forwarded`, from the member removing the instance: stop this node's copy only, keep custody, `404` when there is none ([§8.6](#86-scaling-a-service)) |
| `GET /ctrl/logs?job=&instance=&tail=` | CLI / peer | Logs, proxied once to the host |
| `GET /ctrl/capacity[?network=1&runtime=&memory=&vcpus=&vgpus=&csi=]` | CLI / peer | Local or network capacity sweep, optional hypothetical bid |
| `/api/*` | oak CLI | Root-compatible subset ([§11](#11-using-the-oak-cli)) |

### 13.2 Placement wire types

```go
BidRequest  { req_id, job_name, runtime, memory, vcpus, vgpus, csi_drivers[], node }
BidResponse { req_id, node_uuid, ok, free_mem_mb, vcpus, cpu_pct, vgpus, csi_drivers[], reason }
AssignRequest  { job: DeployableService, generation }
AssignResponse { ok, reason }
```

### 13.3 Configuration (`p2p` block of `/etc/oakestra/conf.json`)

| Key | Default | Meaning |
|---|---|---|
| `bootstrap_peers` | `[]` | Extra static gossip seeds `ip:port`, on top of the ones stored in `creds.json` |
| `discovery` | `mdns` | `mdns`: static seeds plus mDNS on the LAN. `static`: seeds only; the node neither advertises itself nor browses over mDNS. |
| `gossip_port` | `50104` | memberlist port |
| `enroll_port` | `50106` | Enrollment endpoint port |
| `service_ip_block` | derived | The `/24` of the service range this node starts allocating from, for every app: `10.30.<B>.0/24` or `<B>` |
| `global_ip_range` | `10.20.0.0/14` | Range of network-wide unique addresses. Read only by the node that creates a network; a joining node takes the network's |
| `sched_sample` | `3` | Random shortlisted members asked for room per placement |
| `sched_probe_timeout_sec` | `5` | How long a probe waits for its members' answers |
| `sched_retry_max_sec` | `300` | PENDING backstop retry interval |
| `replica_factor` | `3` | Custodians per job (k) |
| `pending_enroll` | – | One-shot `{init, join, token, ca_hash}`, cleared after enrollment |
| `pending_portal` | – | One-shot `{url, installation, code, cert_pin}` from the `--portal` flags, cleared once the network is linked. If linking fails the node starts anyway and tries again at its next start. |

The top-level `node_uuid` is the node's stable p2p identity. Secrets (PSK, keys) are **not** stored
in this file. They live under `/etc/oakestra/p2p/`.

### 13.4 Where the code lives

| Area | Path |
|---|---|
| Config, flags, mode switch | `oakestra/node_engine/config/config.go`, `cmd/root.go`, `cmd/mode.go` |
| p2p CLI | `oakestra/node_engine/cmd/p2pcli.go` |
| Daemon wiring | `oakestra/node_engine/internal/daemon/nodeengined.go` |
| Controller, placement, capabilities, custody, duplicates, SLA, IPAM | `oakestra/node_engine/p2p/` |
| Enrollment, identity, mTLS | `oakestra/node_engine/p2p/enroll.go`, `tlsauth.go` |
| Deployment store | `oakestra/node_engine/internal/store/` |
| `bestRandomFit` | `oakestra/scheduler/calculate/schedulers/bestrandomfit/` |
| Membership, registry, resolver, discovery | `oakestra/net_manager/p2p/` |
| NetManager register + p2p routes | `oakestra/net_manager/server/server.go`, `p2pRoutes.go` |
| Datapath, tunnel, AEAD (`dataEncryption.go`) | `oakestra/net_manager/proxy/` |
| p2p resolver backend, route refresh | `oakestra/net_manager/resolver/backend.go` |
| Node-aware translation table | `oakestra/net_manager/TableEntryCache/` |
| Fixed shared subnet | `oakestra/net_manager/env/EnvironmentManager.go` |
| oak CLI p2p mode | `oakestra-cli/oak_cli/internal/{config,api}/`, `oakestra-cli/oak_cli/cmd/p2p.go` |

---

## 14. Changes that also affect cluster mode

The shared-subnet work applies to **both** modes:

- **Proxy forwarding by table entry.** A flow's cached `Route` carries the destination node
  endpoint, so forwarding no longer needs globally unique namespace IPs.
- **Fixed shared namespace subnet** (`10.18.0.0`, `fc00::`) on every worker through
  `NewEnvironmentFixedSubnet`. The per-node subnet request is **deprecated** end to end:
  - NetManager: `NewEnvironmentClusterConfigured` delegates to the fixed subnet, and
    `RequestSubnetworkMqttBlocking` is unused.
  - Cluster service manager: `_subnet_handler` returns the fixed subnet.
  - Root service manager: `/api/net/subnet` returns the fixed subnet.

  The old endpoints still answer, so mixed-version deployments keep working. The proxy fix must be on
  every worker before any of them relies on the shared subnet.
- **Local-node preference** for source translation, and **per-node de-duplication** in the
  translation table.
- **Service visibility** ([§9.5](#95-service-visibility)) is enforced by the NetManager in both
  modes, and the default is `app`: services of different apps no longer reach each other unless
  both declare it, or the callee is visible `platform`-wide. In cluster mode the SLA field is
  accepted by the system manager and travels to the workers in the table query response.
- **NetManager MQTT guards.** `model.P2PMode` gates MQTT paths, and `PublishToBroker` is nil-safe.
  This has no behavioural change in cluster mode.

---

## 15. Known limitations

- **An address clash lasts until the next repair pass.** Two nodes that have not seen each other's
  block claims, or the two sides of a partition, can hand out the same address. Until the registry
  has converged and the 15 s check has run, a caller may reach the wrong one of the two.
- **The older service is told apart by wall-clock creation time.** With badly skewed clocks the
  service that moves may not be the one actually created later. Every node still agrees on which.
- **A service nobody hosts yet is only known to its custodians.** Other nodes cannot avoid the
  address of a PENDING service when allocating; a clash is repaired once it is placed.
- **Instances deployed before the global range existed keep their `10.30.x.y` instance IP**
  until they are redeployed. Both ranges are translated, so they keep working.
- **Only the packet that opens an exchange is checked against visibility.** A TCP segment that is
  not an opening SYN is routed and delivered without a check, as it would be for an established
  connection. It cannot open one, but it can draw a reset from the target, which tells the sender
  that the instance exists. A caller is identified by its source address, which a member holding
  the gossip key could forge.
- **The portal link's secret is held by every member**, like the gossip key. A member that leaves
  the network keeps it until the network is linked again and the portal revokes the old one.
- **Portal requests are not replayed.** One that is in flight when the gateway changes is lost;
  the portal has to send it again.
- **A member that was offline while the network was linked** learns of the link from the gossip
  after it returns, which can take tens of seconds. If it has the lowest UUID, nothing is
  connected to the portal until then.
- **A service cannot exist with zero instances.** Creating one places instance 0, and removing
  the last instance deletes it. The marker that makes the first `oak service deploy` after a
  create count as that instance is kept in memory on the node that received the create; if that
  node restarts in between, the deploy adds a second instance.
- **An RR ServiceIP is released only if its allocating node is up** when the service is deleted.
  Otherwise the address stays marked as used on that node.
- **Registry convergence follows memberlist push/pull.** The registry does not use gossip
  broadcasts, so a new advertisement reaches other nodes through periodic full-state exchanges and
  can take tens of seconds on a large mesh. The on-demand `Searcher` fallback is defined but not wired.
- **Duplicates are stopped, not prevented.** After a partition heals, both copies of a job serve
  until the registry has converged and the next duplicate check runs (up to 15 s later). Requests
  in that window may reach either copy.
- **The shortlist can lag by up to a minute.** A node checks its capabilities for changes once a
  minute, so a newly installed runtime or CSI driver may be missing from its `__caps__` entry,
  and the node left off shortlists for that job, until the next check.
- **Roster changes propagate implicitly.** The admitting member adds the joiner to its local
  `creds.json`. Other members learn the joiner's fingerprint from its own `__roster__`
  advertisement, which is trusted because it arrived over PSK-authenticated gossip. Any PSK holder
  can therefore introduce an identity, so the PSK is the root of trust.
- **Rotation reaches live members only.** A member that is offline during `revoke`, and for the
  10 minutes the rotation is retried, has the old PSK and must re-enroll.
- **The tunnel has no replay protection and one key for all members.** A captured tunnel datagram
  that is sent again is delivered again, and any member can seal packets with any source address.
  The checks on incoming callers therefore hold against a proxy that does not apply the rules, not
  against a member that forges packets.
- **Planned restarts without `--maintenance` trigger failover**, because graceful leave and crash
  both raise `NotifyLeave`.
