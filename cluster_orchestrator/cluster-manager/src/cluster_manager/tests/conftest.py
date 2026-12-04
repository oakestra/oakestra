import json
import os

# Must run before any production module is imported: app_config loads CONFIG at
# import time and raises on a missing required var.
for _name, _value in {
    "MY_PORT": "10100",
    "MQTT_BROKER_URL": "127.0.0.1",
    "MQTT_BROKER_PORT": "1883",
    "CLUSTER_SCHEDULER_URL": "localhost",
    "CLUSTER_SCHEDULER_PORT": "10105",
    "CLUSTER_SERVICE_MANAGER_ADDR": "localhost",
    "CLUSTER_SERVICE_MANAGER_PORT": "10110",
    "SYSTEM_MANAGER_URL": "localhost",
    "SYSTEM_MANAGER_PORT": "10000",
    "SYSTEM_MANAGER_GRPC_PORT": "50052",
    "CLUSTER_ADDRESS": "localhost",
    "CLUSTER_NAME": "test-cluster",
    "CLUSTER_LOCATION": "test-location",
}.items():
    os.environ.setdefault(_name, _value)

from pathlib import Path  # noqa: E402
from unittest.mock import patch  # noqa: E402

import pytest  # noqa: E402
from oakestra_messaging import InMemoryBus  # noqa: E402

from ..clients import resource_aggregation, workerlink  # noqa: E402

CONTRACT_DIR = Path(__file__).resolve().parents[5] / "testdata" / "mqtt_contract"


@pytest.fixture(autouse=True)
def candidates_mock():
    with patch.object(resource_aggregation, "candidate_operations") as mock:
        mock.get_candidates.return_value = []
        yield mock


@pytest.fixture
def bus():
    """An in-memory bus wired up exactly like production, without a broker."""
    test_bus = InMemoryBus()
    workerlink.start(test_bus)
    yield test_bus
    workerlink._bus = None


@pytest.fixture
def contract():
    """Load a golden MQTT payload fixture by file stem (no .json suffix)."""

    def _load(name):
        with open(CONTRACT_DIR / f"{name}.json") as f:
            return json.load(f)

    return _load
