import json
import logging

import pytest
from oakestra_messaging import Message

from ..clients import workerlink
from ..models.job import Job


class TestStart:
    def test_start_subscribes_exactly_three_patterns(self, bus):
        assert sorted(bus.subscriptions) == sorted(
            ["nodes/+/information", "nodes/+/job", "nodes/+/jobs/resources"]
        )


class TestDispatch:
    def test_malformed_payload_is_logged_and_next_message_is_still_processed(
        self, bus, monkeypatch, caplog
    ):
        calls = []
        monkeypatch.setattr(
            workerlink.candidate_operations,
            "update_candidate_information",
            lambda client_id, payload: calls.append((client_id, payload)) or {"ok": 1},
        )
        with caplog.at_level(logging.ERROR):
            delivered = bus.deliver("nodes/n1/information", "not-json")
        assert delivered == 1
        assert caplog.text  # the JSONDecodeError was logged, not raised

        bus.deliver("nodes/n1/information", json.dumps({"ip": "10.0.0.1"}))
        assert calls == [("n1", {"ip": "10.0.0.1"})]

    def test_unknown_topic_valid_json_is_ignored(self, bus):
        delivered = bus.deliver("nodes/n1/unknown", "{}")
        assert delivered == 0
        assert bus.published == []

    def test_extra_segment_information_topic_is_not_delivered(self, bus, monkeypatch):
        # nodes/+/information matches exactly three segments; a fourth segment
        # no longer matches now that routing is pattern-based, not substring-based
        calls = []
        monkeypatch.setattr(
            workerlink.candidate_operations,
            "update_candidate_information",
            lambda client_id, payload: calls.append((client_id, payload)) or {"ok": 1},
        )
        delivered = bus.deliver("nodes/n1/extra/information", json.dumps({"ip": "10.0.0.1"}))
        assert delivered == 0
        assert calls == []

    def test_topic_prefix_must_be_nodes(self, bus):
        delivered = bus.deliver("other/n1/information", json.dumps({"ip": "10.0.0.1"}))
        assert delivered == 0
        assert bus.published == []

    def test_net_namespace_topic_is_ignored(self, bus):
        # oakestra-net's topics share the broker but must never be picked up here
        delivered = bus.deliver("nodes/n1/net/service/deployed", json.dumps({"appname": "x"}))
        assert delivered == 0
        assert bus.published == []


class TestInformationHandler:
    def test_information_drops_none_values_and_updates_candidate(self, bus, monkeypatch):
        captured = {}

        def fake_update(client_id, payload):
            captured["client_id"] = client_id
            captured["payload"] = payload
            return {"_id": client_id}

        monkeypatch.setattr(
            workerlink.candidate_operations, "update_candidate_information", fake_update
        )
        bus.deliver("nodes/n1/information", json.dumps({"ip": "10.0.0.1", "port": None}))
        assert captured == {"client_id": "n1", "payload": {"ip": "10.0.0.1"}}

    def test_information_unknown_node_publishes_control_error(self, bus, monkeypatch):
        monkeypatch.setattr(
            workerlink.candidate_operations, "update_candidate_information", lambda *a: None
        )
        bus.deliver("nodes/n1/information", json.dumps({"ip": "10.0.0.1"}))
        assert bus.published[-1] == Message(
            "nodes/n1/control/error",
            json.dumps({"message": "Node not registered to the cluster"}).encode(),
        )

    def test_information_known_node_publishes_nothing(self, bus, monkeypatch):
        # an empty dict is "not None", so the known-node branch is taken
        monkeypatch.setattr(
            workerlink.candidate_operations, "update_candidate_information", lambda *a: {}
        )
        bus.deliver("nodes/n1/information", json.dumps({"ip": "10.0.0.1"}))
        assert bus.published == []

    def test_information_non_object_payload_is_logged_and_next_message_processed(
        self, bus, monkeypatch, caplog
    ):
        # payload.items() is called unconditionally; a JSON array/scalar has no .items()
        with caplog.at_level(logging.ERROR):
            delivered = bus.deliver("nodes/n1/information", json.dumps([1, 2, 3]))
        assert delivered == 1
        assert caplog.text

        calls = []
        monkeypatch.setattr(
            workerlink.candidate_operations,
            "update_candidate_information",
            lambda client_id, payload: calls.append((client_id, payload)) or {"ok": 1},
        )
        bus.deliver("nodes/n1/information", json.dumps({"ip": "10.0.0.1"}))
        assert calls == [("n1", {"ip": "10.0.0.1"})]


class TestJobHandler:
    def test_job_status_forwards_all_fields(self, bus, monkeypatch):
        calls = []
        monkeypatch.setattr(
            workerlink, "update_deployed_instance_worker", lambda *a: calls.append(a)
        )
        payload = {
            "sname": "app.ns.svc.inst",
            "status": "RUNNING",
            "status_detail": "ok",
            "instance": 3,
            "publicip": "10.0.0.9",
        }
        bus.deliver("nodes/n1/job", json.dumps(payload))
        # status is converted to a Status enum internally, then .value passed through
        assert calls == [("app.ns.svc.inst", 3, "RUNNING", "ok", "10.0.0.9")]

    def test_job_status_defaults_publicip_and_detail_to_none(self, bus, monkeypatch):
        calls = []
        monkeypatch.setattr(
            workerlink, "update_deployed_instance_worker", lambda *a: calls.append(a)
        )
        bus.deliver("nodes/n1/job", json.dumps({"sname": "a", "status": "CREATED", "instance": 0}))
        assert calls == [("a", 0, "CREATED", None, None)]

    def test_job_status_empty_strings_become_none(self, bus, monkeypatch):
        calls = []
        monkeypatch.setattr(
            workerlink, "update_deployed_instance_worker", lambda *a: calls.append(a)
        )
        payload = {
            "sname": "a",
            "status": "CREATED",
            "status_detail": "",
            "publicip": "",
            "instance": 0,
        }
        bus.deliver("nodes/n1/job", json.dumps(payload))
        assert calls == [("a", 0, "CREATED", None, None)]

    def test_job_status_missing_instance_is_logged_and_dropped(self, bus, monkeypatch, caplog):
        calls = []
        monkeypatch.setattr(
            workerlink, "update_deployed_instance_worker", lambda *a: calls.append(a)
        )
        with caplog.at_level(logging.ERROR):
            delivered = bus.deliver("nodes/n1/job", json.dumps({"sname": "a", "status": "CREATED"}))
        assert delivered == 1
        assert caplog.text  # pydantic ValidationError, caught by the dispatcher
        assert calls == []

        bus.deliver("nodes/n1/job", json.dumps({"sname": "a", "status": "CREATED", "instance": 0}))
        assert calls == [("a", 0, "CREATED", None, None)]

    @pytest.mark.parametrize("bad_status", [None, "", "absent"])
    def test_job_status_missing_status_is_forwarded_as_none(self, bus, monkeypatch, bad_status):
        calls = []
        monkeypatch.setattr(
            workerlink, "update_deployed_instance_worker", lambda *a: calls.append(a)
        )
        payload = {"sname": "a", "instance": 0}
        if bad_status != "absent":
            payload["status"] = bad_status
        bus.deliver("nodes/n1/job", json.dumps(payload))
        assert calls == [("a", 0, None, None, None)]

    def test_job_status_unknown_status_is_forwarded_verbatim(self, bus, monkeypatch):
        # the status string is no longer validated against the status enums
        calls = []
        monkeypatch.setattr(
            workerlink, "update_deployed_instance_worker", lambda *a: calls.append(a)
        )
        bus.deliver(
            "nodes/n1/job", json.dumps({"sname": "a", "status": "NOT_A_STATUS", "instance": 0})
        )
        assert calls == [("a", 0, "NOT_A_STATUS", None, None)]

    def test_job_status_accepts_every_go_status(self, bus, monkeypatch, contract):
        monkeypatch.setattr(workerlink, "update_deployed_instance_worker", lambda *a: None)
        for status in contract("statuses"):
            bus.deliver(
                "nodes/n1/job", json.dumps({"sname": "a", "status": status, "instance": 0})
            )  # no raise


def _record_resources(calls, result=True):
    def fake(job_name, instance_number, resources):
        calls.append((job_name, instance_number, resources))
        return result

    return fake


class TestResourcesHandler:
    def test_resources_missing_services_is_noop(self, bus, monkeypatch):
        calls = []
        monkeypatch.setattr(workerlink, "update_instance_resources", _record_resources(calls))
        assert bus.deliver("nodes/n1/jobs/resources", json.dumps({})) == 1
        assert calls == []
        assert bus.published == []

    def test_resources_empty_services_noop(self, bus):
        bus.deliver("nodes/n1/jobs/resources", json.dumps({"services": []}))
        assert bus.published == []

    def test_resources_updates_each_service(self, bus, monkeypatch):
        calls = []
        monkeypatch.setattr(workerlink, "update_instance_resources", _record_resources(calls))
        bus.deliver(
            "nodes/n1/jobs/resources",
            json.dumps({"services": [{"job_name": "a", "instance": 0}]}),
        )
        assert [(name, number) for name, number, _ in calls] == [("a", 0)]
        assert calls[0][2].job_name == "a"
        assert bus.published == []

    def test_resources_service_without_instance_is_skipped(self, bus, monkeypatch):
        calls = []
        monkeypatch.setattr(
            workerlink, "update_instance_resources", _record_resources(calls, result=False)
        )
        bus.deliver("nodes/n1/jobs/resources", json.dumps({"services": [{"job_name": "a"}]}))
        assert calls == []
        assert bus.published == []

    def test_resources_stale_service_publishes_control_delete(self, bus, monkeypatch):
        monkeypatch.setattr(workerlink, "update_instance_resources", lambda *a: False)
        deletes = []
        monkeypatch.setattr(workerlink, "publish_delete", lambda *a: deletes.append(a))
        bus.deliver(
            "nodes/n1/jobs/resources",
            json.dumps(
                {"services": [{"job_name": "a", "instance": 2, "virtualization": "docker"}]}
            ),
        )
        assert deletes == [("n1", "a", 2, "docker")]

    def test_resources_stale_service_with_null_virtualization_publishes_null_runtime(
        self, bus, monkeypatch
    ):
        monkeypatch.setattr(workerlink, "update_instance_resources", lambda *a: False)
        bus.deliver(
            "nodes/n1/jobs/resources",
            json.dumps({"services": [{"job_name": "a", "instance": 1, "virtualization": None}]}),
        )
        assert bus.published[-1] == Message(
            "nodes/n1/control/delete",
            json.dumps({"job_name": "a", "virtualization": None, "instance_number": 1}).encode(),
        )

    def test_resources_exception_in_one_service_stops_the_rest(self, bus, monkeypatch, caplog):
        # There is no per-service try/except any more: the first failing entry
        # aborts the message and the dispatcher logs it. Later entries are only
        # refreshed by the worker's next report.
        calls = []

        def fake_update(job_name, instance_number, resources):
            if job_name == "bad":
                raise KeyError("boom")
            calls.append(job_name)
            return True

        monkeypatch.setattr(workerlink, "update_instance_resources", fake_update)
        with caplog.at_level(logging.ERROR):
            bus.deliver(
                "nodes/n1/jobs/resources",
                json.dumps(
                    {
                        "services": [
                            {"job_name": "bad", "instance": 1},
                            {"job_name": "good", "instance": 1},
                        ]
                    }
                ),
            )  # must not raise
        assert calls == []
        assert caplog.text


class TestPublishDeploy:
    def test_publish_deploy_topic_and_payload(self, bus):
        job = Job.model_validate({"_id": "65d200f3812caeb85e21ee19", "job_name": "x"})
        workerlink.publish_deploy("node1", job, 2)
        message = bus.published[-1]
        assert message.topic == "nodes/node1/control/deploy"
        assert json.loads(message.payload) == {
            **job.model_dump(by_alias=True),
            "_id": "65d200f3812caeb85e21ee19",
            "instance_number": 2,
        }

    def test_publish_deploy_does_not_mutate_job(self, bus):
        job = Job.model_validate({"_id": "abc", "job_name": "x"})
        before = job.model_dump(by_alias=True)
        workerlink.publish_deploy("node1", job, 5)
        assert job.model_dump(by_alias=True) == before

    def test_publish_deploy_missing_id_is_sent_as_null(self, bus):
        workerlink.publish_deploy("node1", Job.model_validate({"job_name": "x"}), 1)
        assert json.loads(bus.published[-1].payload)["_id"] is None


class TestPublishDelete:
    def test_publish_delete_default_runtime(self, bus):
        workerlink.publish_delete("node1", "x", 1)
        assert bus.published[-1] == Message(
            "nodes/node1/control/delete",
            json.dumps(
                {"job_name": "x", "virtualization": "docker", "instance_number": 1}
            ).encode(),
        )

    def test_publish_delete_explicit_runtime(self, bus):
        workerlink.publish_delete("node1", "x", 1, "containerd")
        assert bus.published[-1] == Message(
            "nodes/node1/control/delete",
            json.dumps(
                {"job_name": "x", "virtualization": "containerd", "instance_number": 1}
            ).encode(),
        )

    def test_publish_delete_passes_instance_number_through_uncast(self, bus):
        # callers hand over ints; nothing on this path casts any more
        workerlink.publish_delete("node1", "x", "3")
        assert json.loads(bus.published[-1].payload)["instance_number"] == "3"
