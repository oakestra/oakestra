# cluster_manager tests

Characterization tests for `clients/workerlink.py` and its callers
(`blueprints/service_blueprints.py`, `clients/job_management.py`): they lock in the
CURRENT behavior of the link between cluster_manager and NodeEngine, quirks
included, as a safety net for the MQTT -> NATS migration.

## Setup

```bash
cd cluster_orchestrator/cluster-manager
uv sync --package cluster-manager --group test
uv run --no-sync -m grpc_tools.protoc -Isrc --python_out=src --grpc_python_out=src \
  --pyi_out=src src/cluster_manager/proto/cluster_registration.proto
```

## Running

```bash
uv run --no-sync pytest                    # unit tests only; integration tests are skipped
uv run --no-sync pytest -m integration -v  # integration tests only, needs a broker (see below)
```

Unit tests exercise `clients/workerlink.py` against an `InMemoryBus` (the
`bus` fixture in `conftest.py`) and never touch the network. paho-mqtt is no
longer imported by production code at all; the `oakestra_messaging` library
hides it behind `MessageBus`, and the only place paho still shows up in this
suite is the integration tests, which spin up a second, real paho client
("the peer", standing in for a NodeEngine worker) against an actual
broker and exercise `workerlink.start`/`bus.connect` for real.

## Broker for integration tests

Integration tests read the broker address from `OAKESTRA_TEST_MQTT_ADDR`
(`host:port`) and are skipped (not failed) when it is unset:

```bash
docker run -d --rm --name oakestra-test-mqtt -p 11883:10003 \
  -v "$(pwd)/../nats/nats.conf:/etc/nats/nats.conf:ro" \
  nats:2.14-alpine -c /etc/nats/nats.conf

export OAKESTRA_TEST_MQTT_ADDR=127.0.0.1:11883
uv run --no-sync pytest -m integration -v

docker stop oakestra-test-mqtt
```

## Known quirks these tests document

- A failing entry in a `jobs/resources` report aborts the rest of that
  report; see `workerlink_test.py::TestResourcesHandler::test_resources_exception_in_one_service_stops_the_rest`.
- See `testdata/mqtt_contract/README.md` at the repo root for the wire-level
  quirks (untagged fields on `node_information`, `control/error` having no
  consumer, etc).
