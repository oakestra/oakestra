Contributing to Oakestra
========================

First of all, welcome to Oakestra! We are happy that you are interested in
contributing to this project.  New features, bug fixes, improvements,
maintenance and everything in between as contributions are welcome!

The Oakestra project is an open source project and encourages the fostering open
collaboration.  For details on how to contribute to the Unikraft project,
[please read the contribution
guidelines](https://www.oakestra.io/docs/contribute/) located on the
[Wiki website](https://www.oakestra.io/docs/).

## Development Setup

### 1. Core Services & UV Workspace

Oakestra uses a [`uv`](https://docs.astral.sh/uv/) workspace at the repository root to manage dependencies for core Python services and internal libraries:
- `root_orchestrator/system-manager-python`
- `cluster_orchestrator/cluster-manager`
- `libraries/oakestra-utils`
- `libraries/resource-abstractor-client`

After cloning, install and synchronize the root virtual environment:

```bash
uv sync --all-packages
```

Running `uv sync` installs all workspace packages and links shared libraries in editable mode into the root `.venv/`.

### 2. Non-UV Python Services (Dedicated Subfolder Environments)

Services that are not yet migrated to `uv` (`resource-abstractor`, `jwt-generator`, `addons_engine/*`, `marketplace-manager`) maintain their own `requirements.txt`.

> [!IMPORTANT]
> **Do not install `requirements.txt` into the root `.venv`.**
> Running `uv sync` strictly reconciles the root `.venv` against `uv.lock` and will uninstall packages added via `pip`. Mixing pip packages into the root virtualenv also leads to dependency conflicts.

To develop or debug a non-uv service locally outside of Docker:
1. Navigate to the service directory.
2. Create an isolated virtual environment inside that subfolder.
3. Install its dependencies:

```bash
cd resource-abstractor
python3 -m venv .venv
source .venv/bin/activate
pip install -r requirements.txt
```

*(Note: If you use VS Code, pre-configured tasks like `install-resource-abstractor-dependencies` and debug launch targets automatically create and use these subfolder `.venv` environments.)*

### 3. Git hooks (pre-commit)

This repository uses [pre-commit](https://pre-commit.com) to run linting and
code generation automatically. Install `pre-commit` globally on your system (e.g., using `uv tool` or your system Python, rather than into a local project virtual environment):

```bash
# Recommended: install as a global tool
uv tool install pre-commit

# Or via pip on your system interpreter:
pip install pre-commit

# Install the repository hooks
pre-commit install
```

The `pre-commit install` command installs all required hook types, including
`post-checkout` and `post-merge`, which automatically regenerate protobuf
bindings whenever you switch branches or pull changes.

### 4. Protobuf files

The generated protobuf files (`*_pb2.py`, `*_pb2.pyi`, `*_pb2_grpc.py`) are
not committed to the repository. They are regenerated automatically by the git
hooks above. To regenerate them manually, run:

```bash
python3 scripts/generate_protos.py
```

This automatically invokes `grpc_tools.protoc` within the `uv` workspace environment.

### 5. OpenAPI files

Go services that expose a REST API describe it in an OpenAPI spec, and generate
their routing, parameter binding and models from it - currently
`go_resource_abstractor/openapi/openapi.yaml`. Editing a spec triggers a
pre-commit hook that regenerates the corresponding Go code; if the result
differs from what you staged, the commit fails and you re-stage it.

One spec can drive more than one generation target. The resource abstractor's
generates both directions of its contract: the server it implements, and the Go
client in `go_resource_abstractor/client/` that calls it. Both are regenerated
by the hook, so the two halves can't drift from each other.

Unlike the protobuf bindings, the generated Go code **is** committed, so
building or deploying a service never runs a code generator, and no
post-checkout hook is needed. CI verifies every target stays in step with its
spec.

To regenerate manually:

```bash
go generate -C go_resource_abstractor ./openapi          # server
go generate -C go_resource_abstractor/client ./openapi   # client
```

This requires the [Go toolchain](https://go.dev/dl/); the generator itself is
pinned in each `go:generate` directive and fetched on first use, so there is
nothing else to install. Targets generated from the same spec must pin the same
generator version.

## Pull request checks and the merge queue

Every pull request into `develop` runs the fast checks on GitHub-hosted runners:
linting, unit tests and a basic sanity check (`E2E Sanity`) that builds the root
and cluster orchestrators from your branch, starts a NodeEngine, and checks
that the worker registers and can run, scale and remove a container. These need
no secrets, so they also run for pull requests from forks.

The full AWX testbed only runs in the merge queue. Once a pull request is
approved and its checks are green, a maintainer adds it to the queue with
"Merge when ready". Queued pull requests are tested one at a time against the
latest develop plus the pull requests ahead of them. A pull request that breaks
the testbed is removed from the queue and the next one is tested.
