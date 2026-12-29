from unittest.mock import patch

import pytest

from ..clients import job_management
from ..ext_requests import system_manager_requests

RUNNING_TIMEOUT = 30
NODE_SCHEDULED_TIMEOUT = 15


@pytest.fixture
def job_db():
    """A single fake job. Writes are kept, so the second routine sees what the first one did."""
    job = {
        "_id": "job-1",
        "job_name": "app.ns.svc.ns",
        # always stale
        "instance_list": [{"instance_number": 0, "last_modified_timestamp": 1.0}],
    }

    def update_instance(_job_id, _instance_number, data):
        job["instance_list"][0].update(data)

    with patch.object(job_management, "job_operations") as ops:
        ops.get_jobs.side_effect = lambda **_: [job]
        ops.get_job_by_id.side_effect = lambda _: job
        ops.update_job.side_effect = lambda _, data: job.update(data)
        ops.update_job_instance.side_effect = update_instance
        yield job


def run_background_cycle() -> bool:
    """Runs both periodic jobs from main.py, returns True if something got re-deployed."""
    job_management.mark_inactive_as_failed(RUNNING_TIMEOUT, NODE_SCHEDULED_TIMEOUT)
    with patch.object(system_manager_requests.threading, "Thread") as thread:
        system_manager_requests.re_deploy_dead_jobs_routine()
    return thread.called


def test_exited_one_shot_is_not_redeployed(job_db):
    job_db["one_shot"] = True
    job_db["instance_list"][0]["status"] = "DEAD"

    assert not run_background_cycle()
    assert not run_background_cycle()
    assert job_db["instance_list"][0]["status"] == "DEAD"


@pytest.mark.parametrize(
    "job_fields, status",
    [
        ({"one_shot": True}, "FAILED"),
        ({"one_shot": True}, "RUNNING"),  # stale, so its worker is gone
        ({"one_shot": True}, "NO_WORKER_CAPACITY"),
        ({"one_shot": False}, "DEAD"),
        ({}, "DEAD"),
    ],
)
def test_other_failures_are_redeployed(job_db, job_fields, status):
    job_db.update(job_fields)
    job_db["instance_list"][0]["status"] = status

    assert run_background_cycle()
