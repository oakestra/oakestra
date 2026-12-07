import json
from unittest.mock import MagicMock, patch

import pytest
import requests
from flask import Flask
from flask_smorest import Api

from ..app_config import RUNTIME_CONFIG
from ..blueprints import service_blueprints
from ..clients import mqtt_client
from ..ext_requests import system_manager_requests
from ..models.job import Job

JOB_ID = "65d200f3812caeb85e21ee19"


@pytest.fixture
def cluster_id():
    previous = RUNTIME_CONFIG.assigned_cluster_id
    RUNTIME_CONFIG.assigned_cluster_id = "cluster1"
    yield "cluster1"
    RUNTIME_CONFIG.assigned_cluster_id = previous


@pytest.fixture
def client():
    app = Flask(__name__)
    app.config["API_TITLE"] = "test"
    app.config["API_VERSION"] = "v1"
    app.config["OPENAPI_VERSION"] = "3.0.2"
    Api(app).register_blueprint(service_blueprints.schedulingblp)
    return app.test_client()


@pytest.fixture
def callback(cluster_id):
    """Everything the scheduling callback touches, with the calls recorded in one list."""
    calls = MagicMock()
    with (
        patch.object(service_blueprints, "job_management") as job_management,
        patch.object(service_blueprints, "job_operations") as job_operations,
        patch.object(service_blueprints, "network_notify_deployment"),
        patch.object(service_blueprints, "mqtt_publish_edge_deploy") as publish,
        patch.object(system_manager_requests, "requests") as http,
    ):
        job_operations.get_job_by_id.return_value = {
            "_id": JOB_ID,
            "job_name": "a.b.c.d",
            "image_pull_secret": "creds",
        }
        http.exceptions = requests.exceptions
        calls.attach_mock(http.post, "report")
        calls.attach_mock(publish, "publish")
        calls.http = http
        calls.job_management = job_management
        calls.job_operations = job_operations
        yield calls


def _schedule(client):
    return client.post(
        "/api/result/deploy", json={"job_id": f"{JOB_ID}/2", "candidate_id": "worker1"}
    )


def test_placement_is_reported_before_the_deploy_is_published(client, callback):
    response = _schedule(client)

    assert response.status_code == 200
    names = [call[0] for call in callback.mock_calls if call[0] in ("report", "publish")]
    assert names == ["report", "publish"]
    callback.http.post.assert_called_once()
    args, kwargs = callback.http.post.call_args
    assert args[0].endswith("/api/information/cluster1/placement")
    assert kwargs["json"] == {"job_id": JOB_ID, "instance_number": 2, "worker_id": "worker1"}
    assert kwargs["timeout"] <= 5


@pytest.mark.parametrize(
    "failure",
    [requests.exceptions.ConnectionError("down"), requests.exceptions.Timeout("slow")],
)
def test_unreachable_root_does_not_block_the_deploy(client, callback, failure):
    callback.http.post.side_effect = failure

    response = _schedule(client)

    assert response.status_code == 200
    callback.publish.assert_called_once()


def test_root_refusal_does_not_block_the_deploy(client, callback):
    callback.http.post.return_value.raise_for_status.side_effect = requests.exceptions.HTTPError()

    response = _schedule(client)

    assert response.status_code == 200
    callback.publish.assert_called_once()


def test_nothing_is_reported_before_the_cluster_is_registered(client, callback):
    RUNTIME_CONFIG.assigned_cluster_id = None

    response = _schedule(client)

    assert response.status_code == 200
    callback.http.post.assert_not_called()
    callback.publish.assert_called_once()


def test_job_without_pull_secret_is_not_reported(client, callback):
    callback.job_operations.get_job_by_id.return_value = {"_id": JOB_ID, "job_name": "a.b.c.d"}

    response = _schedule(client)

    assert response.status_code == 200
    callback.http.post.assert_not_called()
    callback.publish.assert_called_once()


def test_image_pull_secret_reaches_the_deploy_payload():
    job = Job.model_validate({"_id": JOB_ID, "job_name": "a.b.c.d", "image_pull_secret": "creds"})
    with patch.object(mqtt_client, "ensure_mqtt") as ensure_mqtt:
        mqtt_client.mqtt_publish_edge_deploy("worker1", job, 2)

    topic, payload = ensure_mqtt.return_value.publish.call_args.args
    assert topic == "nodes/worker1/control/deploy"
    assert json.loads(payload)["image_pull_secret"] == "creds"
