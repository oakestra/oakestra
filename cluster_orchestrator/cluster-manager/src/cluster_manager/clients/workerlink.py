import json
import logging
from typing import Any

from oakestra_logging import get_logger
from oakestra_messaging.bus import Message, MessageBus
from oakestra_messaging.factory import from_env, mqtt_tls_from_env
from resource_abstractor_client import candidate_operations

from ..models.job import Job
from ..models.mqtt import NodeInformationMessage, NodeJobMessage, NodeJobResourceMessage
from .job_management import (
    delete_job_instance,
    update_deployed_instance_worker,
    update_instance_resources,
)

logger = get_logger(__name__)

_bus: MessageBus | None = None


def _ensure_bus() -> MessageBus:
    if _bus is None:
        raise RuntimeError("Expected the worker message bus to be initialized")
    return _bus


def bus_from_env() -> MessageBus:
    # The messaging library formats its own records %-style, so it gets a
    # stdlib logger; oakestra_logging bridges those into the JSON stream.
    return from_env(
        qos=0,
        tls=mqtt_tls_from_env("cluster", "CLUSTER_KEYFILE_PASSWORD"),
        logger=logging.getLogger("cluster_manager.workerlink"),
    )


def start(bus: MessageBus) -> None:
    global _bus
    _bus = bus
    bus.subscribe("nodes/+/information", _on_information)
    bus.subscribe("nodes/+/job", _on_job_status)
    bus.subscribe("nodes/+/jobs/resources", _on_job_resources)


def _decode(message: Message) -> Any:
    logger.debug(
        "Received message from worker",
        event_name="workerlink.message.received",
        topic=message.topic,
        payload_size=len(message.payload),
    )
    return json.loads(message.payload)


def _on_information(message: Message) -> None:
    node_id = message.topic.split("/")[1]
    info = NodeInformationMessage.model_validate(_decode(message))

    updated = candidate_operations.update_candidate_information(
        node_id, info.model_dump(by_alias=True, exclude_none=True)
    )
    if updated is None:
        _ensure_bus().publish(
            "nodes/" + node_id + "/control/error",
            json.dumps({"message": "Node not registered to the cluster"}),
        )


def _on_job_status(message: Message) -> None:
    # The job report carries the job name itself, so the node id segment of
    # the topic is not needed here.
    status = NodeJobMessage.model_validate(_decode(message))

    update_deployed_instance_worker(
        status.job_name,
        status.instance_number,
        status.status,
        status.status_detail,
        status.public_ip,
    )


def _on_job_resources(message: Message) -> None:
    node_id = message.topic.split("/")[1]
    resources = NodeJobResourceMessage.model_validate(_decode(message))

    for entry in resources.instance_resources:
        if entry.instance_number is None:
            logger.info(
                "Missing instance number in worker resource update",
                event_name="workerlink.resources.instance_number_missing",
            )
            continue

        # If unable to update then worker has outdated information
        # and service must be undeployed
        if not update_instance_resources(entry.job_name, entry.require_instance_number(), entry):
            publish_delete(
                node_id,
                entry.require_job_name(),
                entry.require_instance_number(),
                entry.virtualization,
            )


def publish_deploy(worker_id: str, job: Job, instance_number: int) -> None:
    data: dict[str, Any] = job.model_dump(by_alias=True)
    data["instance_number"] = instance_number
    _ensure_bus().publish("nodes/" + worker_id + "/control/deploy", json.dumps(data))


def publish_delete(
    worker_id: str, job_name: str, instance_number: int, runtime: str | None = "docker"
) -> None:
    data: dict[str, Any] = {
        "job_name": job_name,
        "virtualization": runtime,
        "instance_number": instance_number,
    }
    _ensure_bus().publish("nodes/" + worker_id + "/control/delete", json.dumps(data))


def undeploy_instance(job_id: str, instance_number: int, erase: bool = True) -> None:
    delete_job_instance(job_id, instance_number, erase, notify_worker=publish_delete)
