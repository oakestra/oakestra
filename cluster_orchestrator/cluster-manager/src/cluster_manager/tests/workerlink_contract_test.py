import json

from oakestra_utils.types.statuses import convert_to_status

from ..clients import workerlink
from ..models.job import Job


def test_node_information_forwarded_verbatim_including_untagged_fields(bus, monkeypatch, contract):
    payload = contract("node_information")
    captured = {}
    monkeypatch.setattr(
        workerlink.candidate_operations,
        "update_candidate_information",
        lambda client_id, data: captured.update(client_id=client_id, data=data) or {"_id": "n1"},
    )
    bus.deliver("nodes/node1/information", json.dumps(payload))

    assert captured["client_id"] == "node1"
    # untagged Go fields leak onto the wire and are forwarded unfiltered
    assert captured["data"]["Overlay"] is False
    assert captured["data"]["ClusterAddress"] == "0.0.0.0"
    assert captured["data"] == payload


def test_job_status_matches_update_deployed_instance_worker_contract(bus, monkeypatch, contract):
    payload = contract("job_status")
    calls = []
    monkeypatch.setattr(workerlink, "update_deployed_instance_worker", lambda *a: calls.append(a))
    bus.deliver("nodes/node1/job", json.dumps(payload))

    # the empty status_detail on the wire is normalized to None
    assert calls == [("app.ns.svc.inst", 1, "CREATED", None, "10.0.0.7")]


def test_jobs_resources_matches_update_instance_resources_contract(bus, monkeypatch, contract):
    payload = contract("jobs_resources")
    calls = []
    monkeypatch.setattr(
        workerlink,
        "update_instance_resources",
        lambda *a: calls.append(a) or True,
    )
    bus.deliver("nodes/node1/jobs/resources", json.dumps(payload))

    assert len(calls) == 1
    job_name, instance_number, resources = calls[0]
    assert (job_name, instance_number) == ("app.ns.svc.inst", 1)
    assert resources.model_dump(by_alias=True) == payload["services"][0]


def test_control_deploy_output_equals_fixture(bus, contract):
    fixture = contract("control_deploy")
    # the caller hands publish_deploy the validated job document and an int
    # instance number, exactly as the scheduling result endpoint does
    job = Job.model_validate({k: v for k, v in fixture.items() if k != "instance_number"})

    workerlink.publish_deploy("node1", job, fixture["instance_number"])

    message = bus.published[-1]
    assert message.topic == "nodes/node1/control/deploy"
    # The Job model re-serializes the document: empty strings go out as null
    # and instance entries carry every modelled field. Go decodes null into
    # the zero value, so the node engine reads the same values as before.
    sent = json.loads(message.payload)
    assert sent.pop("status_detail") is None
    assert fixture.pop("status_detail") == ""
    sent_instance = sent.pop("instance_list")[0]
    assert {k: v for k, v in sent_instance.items() if v is not None} == fixture.pop(
        "instance_list"
    )[0]
    assert sent == fixture


def test_control_delete_output_equals_fixture(bus, contract):
    fixture = contract("control_delete")

    workerlink.publish_delete(
        "node1", fixture["job_name"], fixture["instance_number"], fixture["virtualization"]
    )

    message = bus.published[-1]
    assert message.topic == "nodes/node1/control/delete"
    assert json.loads(message.payload) == fixture


def test_control_error_output_equals_fixture(bus, monkeypatch, contract):
    fixture = contract("control_error")
    monkeypatch.setattr(
        workerlink.candidate_operations, "update_candidate_information", lambda *a: None
    )
    bus.deliver("nodes/node1/information", json.dumps({"ip": "10.0.0.1"}))

    message = bus.published[-1]
    assert message.topic == "nodes/node1/control/error"
    assert json.loads(message.payload) == fixture


def test_all_statuses_round_trip_convert_to_status(contract):
    for status in contract("statuses"):
        assert convert_to_status(status).value == status
