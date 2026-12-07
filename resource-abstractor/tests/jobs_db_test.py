import unittest
from unittest.mock import patch

import mongomock
from bson import ObjectId
from db import jobs_db


class UpdateJobInstanceTestCase(unittest.TestCase):
    def setUp(self):
        self.jobs = mongomock.MongoClient().db.jobs
        patcher = patch("db.jobs_db.db.mongo_jobs", self.jobs)
        patcher.start()
        self.addCleanup(patcher.stop)

        self.job_id = str(
            self.jobs.insert_one(
                {
                    "job_name": "svc",
                    "instance_list": [
                        {
                            "instance_number": 0,
                            "cluster_id": "c1",
                            "status": "NODE_SCHEDULED",
                            "cpu_percent": "7",
                            "worker_id": "w1",
                        }
                    ],
                }
            ).inserted_id
        )

    def instance(self):
        return self.jobs.find_one({"_id": ObjectId(self.job_id)})["instance_list"][0]

    def test_partial_update_keeps_other_fields(self):
        jobs_db.update_job_instance(self.job_id, 0, {"worker_id": "w2"})

        self.assertEqual(
            self.instance(),
            {
                "instance_number": 0,
                "cluster_id": "c1",
                "status": "NODE_SCHEDULED",
                "cpu_percent": "7",
                "worker_id": "w2",
            },
        )

    def test_null_worker_id_does_not_erase_known_worker(self):
        jobs_db.update_job_instance(self.job_id, 0, {"status": "RUNNING", "worker_id": None})

        self.assertEqual(self.instance()["worker_id"], "w1")
        self.assertEqual(self.instance()["status"], "RUNNING")

    def test_report_updates_every_reported_field(self):
        jobs_db.update_job_instance(
            self.job_id,
            0,
            {"status": "RUNNING", "status_detail": "up", "disk": "5", "logs": "ok", "host_port": 1},
        )

        instance = self.instance()
        self.assertEqual(instance["status"], "RUNNING")
        self.assertEqual(instance["status_detail"], "up")
        self.assertEqual(instance["disk"], "5")
        self.assertEqual(instance["logs"], "ok")
        self.assertEqual(instance["host_port"], 1)
        self.assertEqual(instance["cpu_percent"], "7")

    def test_unknown_instance_returns_none(self):
        self.assertIsNone(jobs_db.update_job_instance(self.job_id, 5, {"worker_id": "w2"}))
