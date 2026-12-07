import os
from unittest.mock import patch

import pytest

# app_config reads these at import time; only the blueprint tests need them, none are contacted.
for _name, _value in {
    "MY_PORT": "10100",
    "MQTT_BROKER_URL": "mqtt",
    "MQTT_BROKER_PORT": "10003",
    "CLUSTER_SCHEDULER_URL": "scheduler",
    "CLUSTER_SCHEDULER_PORT": "10105",
    "CLUSTER_SERVICE_MANAGER_ADDR": "service-manager",
    "CLUSTER_SERVICE_MANAGER_PORT": "10110",
    "SYSTEM_MANAGER_URL": "system-manager",
    "SYSTEM_MANAGER_PORT": "10000",
    "SYSTEM_MANAGER_GRPC_PORT": "50052",
    "CLUSTER_ADDRESS": "cluster",
    "CLUSTER_NAME": "test",
    "CLUSTER_LOCATION": "0,0,0",
}.items():
    os.environ.setdefault(_name, _value)

from ..clients import resource_aggregation  # noqa: E402


@pytest.fixture(autouse=True)
def candidates_mock():
    with patch.object(resource_aggregation, "candidate_operations") as mock:
        mock.get_candidates.return_value = []
        yield mock
