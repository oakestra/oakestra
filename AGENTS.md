# Oakestra — Developer Context for AI Assistants

## What Oakestra Is

Oakestra is a **lightweight orchestration platform for edge computing**. Unlike Kubernetes or K3s, which were designed for cloud-grade machines, Oakestra targets heterogeneous, resource-constrained edge devices. The entire root + cluster stack runs in ~1 GB RAM. A worker node needs only 100 MB RAM and 50 MB disk.

The platform orchestrates containerised workloads (Docker, containerd) and unikernels across a two-level hierarchy: **root → clusters → workers**. Applications are described via SLA (Service Level Agreement) JSON documents that encode resource constraints, placement preferences, and networking requirements. The scheduler places each microservice on the best-fit worker using a pluggable algorithm (default: `cpumemfit.Scheduler`).

Current develop version: see `version.txt`.

---

## Repository Layout

```
oakestra/
├── root_orchestrator/          # Root-level services (docker-compose)
│   ├── docker-compose.yml
│   ├── override-*.yml          # Composable overrides (network, addons, etc.)
│   └── system-manager-python/ # Python/Flask – main root API
├── cluster_orchestrator/       # Cluster-level services (docker-compose)
│   ├── docker-compose.yml
│   ├── override-*.yml
│   └── cluster-manager/       # Python/Flask – cluster API, messaging via oakestra_messaging
├── scheduler/                  # Go – shared scheduler (used by both root & cluster)
├── resource-abstractor/        # Python/Flask – resource DB layer (used by both levels)
├── go_node_engine/             # Go – worker binary (NodeEngine)
│   └── clusterlink/            # Control topics + status/resource/node reporting, via oakestra_messaging_go
├── libraries/                  # Shared Python packages (UV workspace members) and one shared Go module
│   ├── oakestra-utils/         # Enums: statuses, scheduling states (package: oakestra-utils)
│   ├── resource-abstractor-client/ # HTTP client for resource-abstractor (package: resource-abstractor-client)
│   ├── oakestra_messaging/     # Python pub/sub interface hiding the transport (package: oakestra-messaging)
│   └── oakestra_messaging_go/  # Go pub/sub interface hiding the transport (excluded from the UV workspace)
├── addons_engine/              # Optional addons subsystem (root only)
├── addons_marketplace/         # Optional marketplace manager
├── csi/                        # Container Storage Interface driver
├── scripts/                    # Startup and install scripts
│   ├── StartOakestraFull.sh    # 1-DOC: root + cluster on one machine
│   ├── StartOakestraRoot.sh    # Root only
│   ├── StartOakestraCluster.sh # Cluster only
│   └── InstallOakestraWorker.sh# Worker binary installer
├── run-a-cluster/              # Compose-based 1-DOC deployment (1-DOC.yaml + shared config)
├── hack/                       # Platform-specific workarounds (e.g. rpi4b-mongo override)
├── testdata/
│   └── mqtt_contract/          # Golden MQTT payloads shared by the cluster_manager and NodeEngine test suites
└── SKILLS/
    └── troubleshoot-oakestra.md # AI troubleshooting skill (keep this in sync)
```

---

## Architecture

### Hierarchy

```
Root Orchestrator  (1 per deployment)
  └── Cluster Orchestrator  (1..N per root)
        └── Worker Node  (1..N per cluster)
```

### Root Orchestrator — services

| Container | Language | Ports | Role |
|---|---|---|---|
| `system_manager` | Python/Flask + eventlet | 10000 (REST), 50052 (gRPC) | Central API. Receives deployments, manages clusters, dispatches to root_scheduler. Cluster registration happens via gRPC (port 50052). JWT auth (RS256). Swagger at `/api/docs`. |
| `mongo` | MongoDB 8.0 | 10007 | Stores applications, services, clusters, workers, jobs. |
| `mongo_net` | MongoDB 8.0 | 10008 | Stores network/IP state for the root service manager. |
| `root_service_manager` | Go (oakestra-net repo) | 10099 | Network plugin — assigns service IPs, manages overlay. External repo: `github.com/oakestra/oakestra-net`. |
| `root_scheduler` | Go | 10004 | Picks which cluster to place a job on. Reads from Redis queue (asynq). Calls resource-abstractor for available resources. |
| `root_resource_abstractor` | Python/Flask | 11011 | DB abstraction layer over mongo (port 10007). Exposes REST for reading/writing cluster and job resource data. |
| `jwt_generator` | Go | 10011 | Issues RS256 key pairs. system_manager fetches the public key on startup. |
| `root_redis` | Redis | 6379 (pw: `rootRedis`) | Job queue (asynq) for root_scheduler. |
| `root_prometheus` | Prometheus 3.13.2 | 9090 (internal) | Stores Root-host and Root-container metrics locally with 7-day/1-GB retention. |
| `root_node_exporter` | node_exporter 1.12.1 | 9100 (internal) | Exposes Root-host CPU, memory, filesystem, disk, and network metrics. |
| `root_docker_state_exporter` | Docker exporter 0.7.0 | 8080 (internal) | Supplies container state and automatic restart counters; expected replicas come from Compose inventory through node_exporter. |
| `root_cadvisor` | cAdvisor 0.60.5 | 8081 (loopback) | Exposes per-container resources for Oakestra-labelled Root containers and a host-local diagnostic UI. |
| `grafana` | Grafana | 3000 | Dashboards. |
| `loki` | Loki | 3100 | Log aggregation. |
| `alloy` | Grafana Alloy 1.17.0 | 12345 (loopback) | Discovers Root containers, ships opted-in stdout/stderr to the Root-local Loki, and exposes its diagnostic UI locally. |
| `oakestra-frontend-container` | nginx | 80 | Dashboard SPA. Connects to system_manager via `API_ADDRESS` env var. |
| `root_addons_manager` | Python | 11101 | Manages installed addons (optional, disable with override-no-addons.yml). |
| `root_addons_monitor` | Python | — | Monitors running addon containers via docker socket. |
| `root_addons_dashboard` | Python | 11103 | Addons UI. |
| `marketplace_manager` | Python | 11102 | Addon marketplace catalogue. |

### Cluster Orchestrator — services

| Container | Language | Ports | Role |
|---|---|---|---|
| `cluster_manager` | Python/Flask + eventlet | 10100 (REST), 10101 | Registers with root via gRPC. Receives jobs from root, dispatches to workers through the `oakestra_messaging` bus (MQTT on the wire today, hidden behind the interface). Runs background job every 15s to push aggregated resource info to system_manager. |
| `cluster_mongo` | MongoDB 8.0 | 10107 | Cluster-level job and node state. |
| `cluster_mongo_net` | MongoDB 8.0 | 10108 | Cluster-level network state. |
| `cluster_service_manager` | Go (oakestra-net repo) | 10110 | Cluster-level network plugin. Talks to root_service_manager and workers via MQTT. |
| `cluster_scheduler` | Go | 10105 | Picks which worker to place a job on. Same binary as root_scheduler; different env vars. |
| `cluster_resource_abstractor` | Python/Flask | 11012 | Same binary as root; points at cluster_mongo. |
| `cluster_redis` | Redis | 6479 (pw: `clusterRedis`) | Job queue for cluster_scheduler. |
| `mqtt` | NATS 2.14 (MQTT mode) | 10003 (MQTT), 8222 (HTTP monitoring) | Broker for cluster↔worker communication. MQTT compatibility mode with JetStream enabled. Health probed at http://mqtt:8222/healthz. |
| `cluster_addons_manager` | Python | 11201 | Cluster-level addons manager (optional, disable with override-no-addons.yml). |
| `cluster_addons_monitor` | Python | — | Monitors running addon containers via docker socket at cluster level. |
| `cluster_addons_dashboard` | Python | 11203 | Cluster addons UI. |
| `cluster_prometheus` | Prometheus 3.13.2 | 9090 (internal) | Stores Cluster-host, Cluster-container, and cluster_manager metrics locally with 7-day/1-GB retention. |
| `cluster_node_exporter` | node_exporter 1.12.1 | 9100 (internal) | Exposes Cluster-host CPU, memory, filesystem, disk, and network metrics. |
| `cluster_docker_state_exporter` | Docker exporter 0.7.0 | 8080 (internal) | Supplies Cluster container lifecycle observations for Grafana alerts. |
| `cluster_cadvisor` | cAdvisor 0.60.5 | 8082 (loopback) | Exposes per-container resources for Oakestra-labelled Cluster containers and a host-local diagnostic UI. |
| `cluster_grafana` | Grafana | 3001 | Cluster dashboards. |
| `cluster_loki` | Loki | 3101 | Cluster log aggregation. |
| `cluster_alloy` | Grafana Alloy 1.17.0 | 12346 (loopback) | Discovers Cluster containers, ships opted-in stdout/stderr to that Cluster's local Loki, and exposes its diagnostic UI locally. |

### Worker Node — binaries

| Binary | Repo | Role |
|---|---|---|
| `NodeEngine` | This repo (`go_node_engine/`) | Runs on Linux workers. Connects to the cluster through `go_node_engine/clusterlink`, which talks to the `oakestra_messaging_go` bus (MQTT on the wire today, port 10003). Receives deployment commands, manages containers/unikernels/VMs. Exposes CLI: `NodeEngine status`, `NodeEngine conf`, `NodeEngine logs`, `NodeEngine stop`. |
| `NetManager` | `github.com/oakestra/oakestra-net` | Handles P2P overlay networking between workers (port 50103). Paired with NodeEngine. |

---

## Key Communication Flows

### Cluster Registration
`cluster_manager` → gRPC (port 50052) → `system_manager`
Two-step handshake (CS1/SC1, CS2/SC2). On success, cluster gets an ID and starts a 15s background loop to push resource aggregates.

### Job Deployment
1. User POSTs SLA to `system_manager` (REST :10000)
2. `system_manager` enqueues a `schedule:job` task into `root_redis` (asynq)
3. `root_scheduler` dequeues, queries `root_resource_abstractor` for available clusters, runs placement algorithm, calls back `system_manager` with chosen cluster ID
4. `system_manager` forwards to `cluster_manager` (REST :10100)
5. `cluster_manager` enqueues into `cluster_redis`; `cluster_scheduler` picks a worker
6. `cluster_manager` sends deployment command to worker's `NodeEngine` via MQTT

### Resource Aggregation
`cluster_manager` → every 15s → `system_manager` REST: pushes CPU/mem/node counts
`NodeEngine` → MQTT → `cluster_manager`: pushes per-worker resource metrics

---

## Deployment Modes and Compose Overrides

**Startup scripts** in `scripts/` auto-detect IPs, validate Docker versions, download config files from GitHub, and support version pinning via `OAKESTRA_VERSION` (branch triggers source build; tag like `v0.4.401` uses pre-built images).

**Override files** are composable. Set `OVERRIDE_FILES` before running a startup script:
```bash
export OVERRIDE_FILES="override-no-addons.yml,override-network-host.yml"
```

| Override | Effect |
|---|---|
| `override-network-host.yml` | All containers use host network. Container DNS names no longer work — env vars must use IPs, not container names. |
| `override-ipv6-enabled.yml` | Enables IPv6 on the oakestra Docker network. |
| `override-no-network.yml` | Disables the network plugin (root/cluster service managers). |
| `override-no-addons.yml` | Removes addons subsystem from root. |
| `override-no-dashboard.yml` | Removes frontend dashboard from root. |
| `override-no-observe.yml` | Removes Grafana, Loki, Alloy, Prometheus, node_exporter, cAdvisor, and docker_state_exporter. |
| `override-mosquitto-auth.yml` | ~~Removed~~ Previously enabled MQTT/TLS auth via Mosquitto. NATS TLS auth is a planned follow-up. |
| `override-images-only.yml` | Forces pre-built images, skips local builds. |
| `override-local-service-manager.yml` | Builds service manager from local source. |
| `override-custom-service-manager-version.yml` | Pins `oakestra-net` service manager images to a specific version (e.g. `alpha-v0.4.403`). Useful for testing against a particular `oakestra-net` release. |

---

## Tech Stack Summary

| Layer | Language/Framework | Key deps |
|---|---|---|
| system_manager | Python 3.10, Flask, flask-smorest, flask-socketio, eventlet | grpc, pymongo, flask-jwt-extended |
| cluster_manager | Python 3.10, Flask, flask-smorest, flask-socketio, eventlet | grpc, oakestra_messaging (internal lib; paho-mqtt lives inside it), apscheduler, prometheus_client |
| resource-abstractor | Python 3.10, Flask | pymongo, resource_abstractor_client (internal lib) |
| root/cluster scheduler | Go 1.24 | gin, asynq (Redis-backed task queue) |
| NodeEngine | Go | oakestra_messaging_go (internal module; paho-mqtt lives inside it), cobra CLI |
| Databases | MongoDB 8.0, Redis | — |
| Messaging | NATS 2.14 in MQTT compatibility mode | — |
| Networking | oakestra-net (external Go repo) | — |
| Observability | Grafana, Loki 2.9.2, Alloy 1.17.0, Prometheus 3.13.2, node_exporter 1.12.1, cAdvisor 0.60.5 | — |
| Python logging | structlog 26.1.0 + standard-library bridge | JSON schema v1, stdout only |

---

## Python Dependency Management: UV vs. Legacy

| Component                    | Status               | Dependency Manager                                           | Local Env / Build Notes                                                                                              |
|------------------------------|----------------------|--------------------------------------------------------------|----------------------------------------------------------------------------------------------------------------------|
| `system-manager-python`      | **Migrated to `uv`** | UV workspace member (`pyproject.toml`)                       | Docker build context is repo root (`../`). Managed via `uv sync` (with `--all-packages` flag if run from repo root). |
| `cluster-manager`            | **Migrated to `uv`** | UV workspace member (`pyproject.toml`)                       | Docker build context is repo root (`../`). Managed via `uv sync` (with `--all-packages` flag if run from repo root). |
| `oakestra-utils`             | **Migrated to `uv`** | UV workspace member (`libraries/oakestra-utils`)             | Installed into `.venv` in editable mode via `uv sync` (with `--all-packages` flag if run from repo root).            |
| `resource-abstractor-client` | **Migrated to `uv`** | UV workspace member (`libraries/resource-abstractor-client`) | Installed into `.venv` in editable mode via `uv sync` (with `--all-packages` flag if run from repo root).            |
| `resource-abstractor`        | *Not yet migrated*   | `requirements.txt` (pip)                                     | Isolated build context. Requires dedicated subfolder `.venv` for local uncontainerized dev.                          |
| `jwt-generator`              | *Not yet migrated*   | `requirements.txt` (pip)                                     | Isolated build context. Requires dedicated subfolder `.venv` for local uncontainerized dev.                          |
| `addons-manager`             | *Not yet migrated*   | `requirements.txt` (pip)                                     | Isolated build context. Requires dedicated subfolder `.venv` for local uncontainerized dev.                          |
| `addons-monitor`             | *Not yet migrated*   | `requirements.txt` (pip)                                     | Isolated build context. Requires dedicated subfolder `.venv` for local uncontainerized dev.                          |
| `marketplace-manager`        | *Not yet migrated*   | `requirements.txt` (pip)                                     | Isolated build context. Requires dedicated subfolder `.venv` for local uncontainerized dev.                          |

> [!IMPORTANT]
> **CI Pipelines and Docker Container Builds** build each service in an isolated environment and are unaffected by mixed dependency managers.
> **Local Uncontainerized Development**: Running `uv sync --all-packages` manages packages strictly according to `uv.lock` and will uninstall untracked pip packages from the root `.venv`. When running/debugging non-uv modules locally without Docker, **always** use dedicated secondary virtual environments in their respective subdirectories (e.g., `resource-abstractor/.venv`). Never run `pip install -r requirements.txt` into the root `.venv`.

---

## Development Commands

### Python services

```bash
# Sync all uv workspace services (system_manager, cluster_manager, shared libraries)
uv sync --all-packages

# Run tests (no containers needed: external deps are faked, see the service README).
# system_manager needs its test group and the generated protos.
(cd root_orchestrator/system-manager-python && uv sync --package system-manager --group test \
  && uv run --no-sync -m grpc_tools.protoc -Isrc --python_out=src --grpc_python_out=src \
       --pyi_out=src src/system_manager/proto/cluster_registration.proto \
  && uv run --no-sync pytest)
(cd root_orchestrator/jwt-generator && pip install -r requirements.txt -r requirements-test.txt && pytest)

# Run tests for resource-abstractor (non-uv, uses its local venv / pip)
pytest resource-abstractor/tests/

# cluster_manager: workerlink characterization tests (see src/cluster_manager/tests/README.md)
(cd cluster_orchestrator/cluster-manager && uv sync --package cluster-manager --group test \
  && uv run --no-sync -m grpc_tools.protoc -Isrc --python_out=src --grpc_python_out=src \
       --pyi_out=src src/cluster_manager/proto/cluster_registration.proto \
  && uv run --no-sync pytest)
# Broker-backed integration tests run only when OAKESTRA_TEST_MQTT_ADDR=host:port points at a live MQTT broker

# oakestra_messaging: shared pub/sub library tests (unit tests need no broker)
(cd libraries/oakestra_messaging && uv run --package oakestra-messaging --with pytest pytest)
# CI also runs this against both paho-mqtt 1.6.1 and 2.1.0

# Lint (ruff is configured in pyproject.toml at repo root; line-length=100)
ruff check .
```

`MESSAGING_BACKEND` selects the transport for cluster_manager and NodeEngine. It defaults to
`mqtt` (the only valid value today); any other value makes both processes exit at startup instead
of running with a broken transport.

### Go services (scheduler, NodeEngine)

```bash
# Build the scheduler
cd scheduler && go build ./...

# Build NodeEngine
cd go_node_engine && go build -o NodeEngine .

# Run Go tests (the full go_node_engine tree only builds on Linux; the clusterlink package also builds on macOS)
go test ./...
cd go_node_engine && go test -race ./clusterlink/
# Broker-backed MQTT integration tests run only when OAKESTRA_TEST_MQTT_ADDR=host:port is set

# oakestra_messaging_go: shared pub/sub module tests
cd libraries/oakestra_messaging_go && go vet ./... && go test -race ./...
```

### Local stack (full root + cluster on one machine)

```bash
# Start everything (detects IPs, pulls/builds images)
./scripts/StartOakestraFull.sh

# Start root only
./scripts/StartOakestraRoot.sh

# Start cluster only (set SYSTEM_MANAGER_URL first)
export SYSTEM_MANAGER_URL=<root-ip>
./scripts/StartOakestraCluster.sh

# Pin to a specific version
export OAKESTRA_VERSION=v0.4.411
./scripts/StartOakestraFull.sh

# Build from source branch
export OAKESTRA_VERSION=develop
./scripts/StartOakestraFull.sh
```

---

## Shared Libraries

- `libraries/oakestra-utils` — Python enums for job statuses (`DeploymentStatus`, `PositiveSchedulingStatus`, `NegativeSchedulingStatus`). Package name: `oakestra-utils`, module: `oakestra_utils`.
- `libraries/resource-abstractor-client` — Python HTTP client for resource-abstractor. Package name: `resource-abstractor-client`, module: `resource_abstractor_client`.
- `libraries/oakestra_logging` — Structured JSON logging configuration, schema, and Gunicorn logger for Python services.
- `libraries/oakestra_messaging` — Python pub/sub interface (`MessageBus`, `MqttBus`, `InMemoryBus`, `Dispatcher`, `from_env`) that hides the transport behind `MessageBus`. Package name: `oakestra-messaging`. Used by cluster_manager in `clients/workerlink.py`; `oakestra-net`'s cluster_service_manager consumes the same package over git (see `libraries/README.md`).

**These Python libraries are workspace members in the root `pyproject.toml`.**
- **Docker builds** — `system_manager` and `cluster_manager` use the repository root as the build context and install workspace packages with `uv sync`. Other consumers use the local `libraries/` BuildKit context, configured in Compose and CI.
- **Local dev / tests** — Running `uv sync --all-packages` installs the workspace packages into the root `.venv` in editable mode.

- `libraries/oakestra_messaging_go` — Go pub/sub interface (module `github.com/oakestra/oakestra/libraries/oakestra_messaging_go`, root package `messaging`, subpackages `mqtt` and `memory`) with the same purpose as the Python library, for Go endpoints (NodeEngine today, `oakestra-net`'s NetManager as well). It is excluded from the UV workspace. Two consumption modes:
  - **NodeEngine (`go_node_engine/`, in this repo)** requires the module and adds a local `replace ... => ../libraries/oakestra_messaging_go` in `go.mod`, so it always builds against the working tree's copy with no publish step.
  - **`oakestra-net` (separate repo)** has no local checkout to replace against, so it pins a pseudo-version (`go get github.com/oakestra/oakestra/libraries/oakestra_messaging_go@<branch-or-commit>`) before a tag exists, or a tag afterwards. Tag format is `libraries/oakestra_messaging_go/vX.Y.Z` (a subdirectory module tag, not a bare `vX.Y.Z`, which would collide with tags on the root `oakestra` module).

---

## Gotchas

- **Host networking breaks container DNS.** When using `override-network-host.yml`, containers can't resolve each other by name — set all env vars to IPs, not container names.
- **Docker build contexts for UV services.** `system-manager-python` and `cluster-manager` require the repository root build context (`context: ../` in `docker-compose.yml`) so that the uv workspace root (`pyproject.toml`, `uv.lock`, `libraries/`) is accessible during image builds.
- **Local venv isolation.** Do not mix `pip install -r requirements.txt` for non-uv services inside the root `.venv`, as subsequent `uv sync [--all-packages]` invocations will clean untracked packages. Use a subfolder virtual environment for non-uv services when running outside of Docker.
- **Container lifecycle inventory.** Startup generates expected replicas from resolved Compose JSON with host Python 3. Manual Compose deployments must regenerate `config/container-inventory/containers.prom` with the same project, profiles, and overrides after topology changes. Missing or invalid inventory is an alert condition; see `docs/container-alerts.md`. 1-DOC uses one `docker_state_exporter`; standalone names are `root_docker_state_exporter` and `cluster_docker_state_exporter`. Its private Docker socket access is privileged despite the read-only mount.
- **Metrics compatibility.** The metrics stack requires rootful Linux Docker Engine 25+ on AMD64 or ARM64. Core Oakestra can run on older supported Docker versions with `override-no-observe.yml`.
- **Metrics stay local.** Standalone Root and Cluster Prometheus instances store only their host's data. 1-DOC uses one exporter pair and one Prometheus for the shared physical host. cAdvisor container series use `cluster_id` and `compose_service`; host-wide series use `host_scope`.
- **Host network counters need the host network namespace.** node_exporter has host networking but no host PID namespace or capabilities. Its listener is restricted to the private metrics-network gateway and must not be changed to `0.0.0.0`.
- **Metrics mounts are sensitive.** cAdvisor receives read-only host, Docker socket, and containerd socket mounts. The containerd socket is required when Docker uses its containerd snapshotter. Read-only socket access still exposes privileged daemon metadata, so cAdvisor's diagnostic UI is loopback-only; Prometheus and node_exporter remain internal in normal deployments.
- **Structured Python logs.** The JSON shape is fixed in `libraries/oakestra_logging`. Use `LOG_LEVEL` only for verbosity and `OAKESTRA_SERVICE_NAME` for the runtime role. Do not log complete request bodies, credentials, users, SLAs, MQTT payloads, or database records.
- **eventlet monkey-patching.** Both `system_manager` and `cluster_manager` use eventlet. Monkey-patching must happen before Flask/pymongo imports — don't reorder the top of entry-point files.
- **Scheduler is the same binary for root and cluster** — differentiated only by env vars (`SCHEDULER_TYPE`, Redis URL/password). Keep deployment-specific logic out of the binary.
- **`MESSAGING_BACKEND` fails fast on an unknown value.** cluster_manager exits and NodeEngine's `nodeengined` exits fatally at startup rather than falling back to a default, so a typo surfaces immediately instead of running with no transport.
- **Never run `go get -u` against `oakestra_messaging_go` from `oakestra-net`.** With no tag yet published there, `-u` resolves "latest" to whatever commit currently sits at the tip of the tracked branch, which can silently pull in unrelated changes and bump every other dependency. Pin with `go get ...@<branch-or-commit-or-tag>` or use `go mod download`.
- **Message handlers must not rely on exceptions/panics propagating.** The `Dispatcher` in both messaging libraries catches a handler that raises (Python) or panics (Go), logs it, and keeps delivering to other handlers and later messages — a malformed payload no longer kills the network thread, but it also means a handler bug won't crash the process the way it used to.

---

## Design Principles (keep these in mind when contributing)

1. **Lightweight first.** The whole orchestrator stack targets ~1 GB RAM. Avoid pulling in heavy dependencies or adding services without strong justification.
2. **Two-level hierarchy is intentional.** Root handles multi-cluster global placement; cluster handles per-worker placement. Keep concerns separated — root doesn't talk to workers directly, cluster doesn't bypass root for scheduling decisions.
3. **Pluggable scheduling.** The scheduler binary is shared between root and cluster, differing only via env vars. New algorithms should implement the `placement.Algorithm` interface in `scheduler/calculate/schedulers/placement/`.
4. **Stateless services, stateful DBs.** Services (schedulers, managers) are designed to restart cleanly. State lives in MongoDB and Redis. Don't add in-process state that survives restarts without an explicit persistence story.
5. **Override-based configuration.** Don't bake deployment-specific config into docker-compose.yml. Add a new `override-*.yml` file instead.
6. **The network plugin is external.** `oakestra-net` (`root_service_manager`, `cluster_service_manager`) is a separate repository. Changes to network behavior need PRs there, not here.

---

## Updating the Troubleshooting Skill

The troubleshooting skill lives at `SKILLS/troubleshoot-oakestra.md`. It is used by an AI agent to diagnose a live Oakestra deployment. **Keep it in sync with architecture changes.**

### When to update the skill

| Type of change | What to update in the skill |
|---|---|
| **New service added** to a docker-compose | Add the container name to the expected-containers list in STEP 2. Add its `/status` endpoint to STEP 11 (API smoke tests). Add relevant log patterns to STEP 14. |
| **Service removed** | Remove it from expected-containers list, smoke tests, and any fix steps that reference it. |
| **Port changed** | Update STEP 1.4 (port availability check), STEP 11 (smoke tests), the firewall table in STEP 8, and STEP 7.2 (internal connectivity). |
| **New env var** required | Add it to STEP 3 (env var validation) with an explanation of what breaks if it's missing. |
| **New override file added** | Document its effect in STEP 7.3 (network mode check) or wherever it's most relevant. |
| **New database collection** used for important state | Add a query for it in STEP 4 (MongoDB diagnostics). |
| **Redis password or port changed** | Update STEP 5 (Redis diagnostics). |
| **MQTT auth behavior changed** | Update STEP 6 (MQTT diagnostics). |
| **New startup script or changed startup flow** | Update STEP 0 (deployment mode detection) and STEP 13 (image/build issues). |
| **Worker binary changed** (new flags, new config path) | Update STEP 9 (worker node diagnostics). |
| **New common failure mode discovered** | Add a row to the error-patterns table in STEP 2.3 and a fix in STEP 15. |
| **GPU or hardware support changed** | Update STEP 9.6 (GPU support). |

### How to update the skill

The skill is plain markdown. Each STEP is self-contained. Make targeted edits:

- Keep bash commands copy-pasteable and tested.
- When adding new checks, follow the existing pattern: show the command, explain what to look for, describe what it means.
- Keep the error-pattern table in STEP 2.3 up to date — it is the fastest triage tool.
- The diagnosis report template in STEP 16 should reflect the current set of components.

### What the skill does NOT need to track

- Implementation details (function names, internal algorithms) — those belong in code comments.
- Temporary debugging one-liners — only promote something to the skill if it is reusable across deployments.
- Anything already obvious from `docker ps` output.
