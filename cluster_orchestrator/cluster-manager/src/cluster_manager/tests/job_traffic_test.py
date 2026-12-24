from unittest.mock import patch

import pytest

WORKER_ENTRY = {
    "job_name": "app.ns.svc.ns",
    "instance": 0,
    "virtualization": "docker",
    "status": "RUNNING",
    "cpu_percent": "1.500000",
    "memory_percent": "2.000000",
    "disk": "10",
    "logs": "hello",
}
TRAFFIC = {
    "network_in_bytes": "1200",
    "network_out_bytes": "0",
    "network_since": "1700000000000",
}


@pytest.fixture
def stored_job():
    """A job behind a fake resource abstractor that keeps what is written to it."""
    from ..clients import job_management

    job = {
        "_id": "0" * 24,
        "job_name": "app.ns.svc.ns",
        "status": "RUNNING",
        "instance_list": [{"instance_number": 0, "status": "RUNNING", "worker_id": "w1"}],
    }

    def update_job(_job_id, data):
        job.update(data)

    def update_job_instance(_job_id, instance_number, data):
        others = [i for i in job["instance_list"] if i["instance_number"] != instance_number]
        job["instance_list"] = sorted([*others, data], key=lambda i: i["instance_number"])

    with patch.object(job_management, "job_operations") as operations:
        operations.get_jobs.return_value = [job]
        operations.get_job_by_id.return_value = job
        operations.update_job.side_effect = update_job
        operations.update_job_instance.side_effect = update_job_instance
        yield job


def report(**fields):
    from ..clients.mqtt_client import handle_node_job_resources_message

    handle_node_job_resources_message("w1", {"services": [{**WORKER_ENTRY, **fields}]})


def sent_to_root():
    from ..clients.job_management import aggregate_info

    return aggregate_info(10**12, 10**12)[0]["instance_list"][0]


def test_traffic_is_passed_on_to_the_root(stored_job):
    report(**TRAFFIC)

    instance = sent_to_root()
    assert {name: instance[name] for name in TRAFFIC} == TRAFFIC
    assert instance["cpu_percent"] == "1.500000"
    assert instance["memory_percent"] == "2.000000"


def test_older_worker_adds_no_traffic_fields(stored_job):
    report()

    instance = sent_to_root()
    assert not set(TRAFFIC) & set(instance)
    instance.pop("last_modified_timestamp")
    # The complete instance as it was before traffic existed.
    assert instance == {
        "instance_number": 0,
        "status": "RUNNING",
        "status_detail": None,
        "publicip": None,
        "cpu_percent": "1.500000",
        "memory_percent": "2.000000",
        "disk": "10",
        "logs": "hello",
        "host_ip": None,
        "host_port": None,
        "worker_id": "w1",
    }


def test_empty_traffic_is_unknown(stored_job):
    report(network_in_bytes="", network_out_bytes="", network_since="")

    assert not set(TRAFFIC) & set(sent_to_root())


def test_traffic_sent_as_numbers_does_not_drop_the_report(stored_job):
    report(network_in_bytes=1200, network_out_bytes=0, network_since=1700000000000)

    instance = sent_to_root()
    assert {name: instance[name] for name in TRAFFIC} == TRAFFIC


@pytest.mark.parametrize(
    "bad",
    [1.5, 1200.0, float("nan"), [1], {"bytes": 1}, True, "abc", "-1", -1, "1.5", "\u00b2"],
)
def test_bad_traffic_value_is_unknown_and_costs_nothing_else(stored_job, bad):
    from ..clients.mqtt_client import handle_node_job_resources_message

    stored_job["instance_list"].append(
        {"instance_number": 1, "status": "RUNNING", "worker_id": "w1"}
    )
    handle_node_job_resources_message(
        "w1",
        {
            "services": [
                {**WORKER_ENTRY, **TRAFFIC, "network_in_bytes": bad},
                {**WORKER_ENTRY, **TRAFFIC, "instance": 1},
            ]
        },
    )

    faulty, healthy = stored_job["instance_list"]
    assert "network_in_bytes" not in faulty
    assert faulty["network_out_bytes"] == TRAFFIC["network_out_bytes"]
    for instance in (faulty, healthy):
        assert instance["status"] == "RUNNING"
        assert instance["cpu_percent"] == "1.500000"
        assert instance["memory_percent"] == "2.000000"
        assert instance["logs"] == "hello"
    assert {name: healthy[name] for name in TRAFFIC} == TRAFFIC


def test_restarted_counters_replace_the_last_values(stored_job):
    report(**TRAFFIC)
    restarted = {
        "network_in_bytes": "5",
        "network_out_bytes": "7",
        "network_since": "1700000500000",
    }
    report(**restarted)

    instance = sent_to_root()
    assert {name: instance[name] for name in restarted} == restarted


def test_report_without_traffic_keeps_the_last_values(stored_job):
    report(**TRAFFIC)
    report()

    instance = sent_to_root()
    assert {name: instance[name] for name in TRAFFIC} == TRAFFIC


def test_fields_unknown_to_this_version_are_ignored(stored_job):
    report(added_later="1")

    assert "added_later" not in sent_to_root()
