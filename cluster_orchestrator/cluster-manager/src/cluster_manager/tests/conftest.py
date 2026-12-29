import os
from unittest.mock import patch

import pytest

from ..clients import resource_aggregation

# app_config needs these at import time. The .invalid hosts never resolve, so a call
# someone forgot to mock can't reach a real service.
for name, value in {
    "MY_PORT": "10100",
    "MQTT_BROKER_URL": "mqtt.invalid",
    "MQTT_BROKER_PORT": "10003",
    "CLUSTER_SCHEDULER_URL": "scheduler.invalid",
    "CLUSTER_SCHEDULER_PORT": "10105",
    "CLUSTER_SERVICE_MANAGER_ADDR": "service-manager.invalid",
    "CLUSTER_SERVICE_MANAGER_PORT": "10110",
    "SYSTEM_MANAGER_URL": "system-manager.invalid",
    "SYSTEM_MANAGER_PORT": "10000",
    "SYSTEM_MANAGER_GRPC_PORT": "50052",
    "CLUSTER_ADDRESS": "cluster.invalid",
    "CLUSTER_NAME": "test-cluster",
    "CLUSTER_LOCATION": "test-location",
}.items():
    os.environ[name] = value


@pytest.fixture(autouse=True)
def candidates_mock():
    with patch.object(resource_aggregation, "candidate_operations") as mock:
        mock.get_candidates.return_value = []
        yield mock
