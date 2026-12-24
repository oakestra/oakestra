import unittest
from unittest.mock import patch

from db import jobs_db

JOB_ID = "65d200f3812caeb85e21ee19"
TRAFFIC = {
    "network_in_bytes": "1200",
    "network_out_bytes": "0",
    "network_since": "1700000000000",
}


class UpdateJobInstanceTestCase(unittest.TestCase):
    def update(self, instance):
        with patch.object(jobs_db.db, "mongo_jobs", create=True) as mongo_jobs:
            jobs_db.update_job_instance(JOB_ID, 0, instance)
        return mongo_jobs.find_one_and_update.call_args.args[1]

    def test_keeps_the_last_traffic_without_a_history(self):
        update = self.update({"cpu_percent": "1", **TRAFFIC})

        for name, value in TRAFFIC.items():
            self.assertEqual(update["$set"][f"instance_list.$.{name}"], value)
        self.assertEqual(
            set(update["$push"]),
            {"instance_list.$.cpu_history", "instance_list.$.memory_history"},
        )

    def test_does_not_write_traffic_that_was_not_reported(self):
        update = self.update({"cpu_percent": "1", "network_in_bytes": None})

        self.assertEqual([key for key in update["$set"] if "network" in key], [])


if __name__ == "__main__":
    unittest.main()
