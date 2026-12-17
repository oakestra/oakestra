"""Issued-certificate tracking: renewal limits, confirmation, timeouts, revocation by node id."""

import unittest
from datetime import datetime, timedelta, timezone
from unittest import mock

import mongomock

from ..clients import worker_cert_renewal as renewal
from ..ext_requests import certificates_db
from ..ext_requests.certificates_db import IssuedVia
from .certificates_test import NODE_ID, make_cert

OTHER_NODE_ID = "65d200f3812caeb85e21ee56"


def serial(cert):
    return format(cert.serial_number, "x")


class CertTrackingTestCase(unittest.TestCase):
    def setUp(self):
        db = mongomock.MongoClient().db
        patcher = mock.patch.multiple(
            certificates_db,
            _issued_certs=db.issued_certs,
            _revoked_certs=db.revoked_certs,
        )
        patcher.start()
        self.addCleanup(patcher.stop)
        renewal._confirmed_serials.clear()

    def issue(self, node_id=NODE_ID, via=IssuedVia.BOOTSTRAP):
        cert, _ = make_cert(node_id, ca=False)
        renewal.record_worker_cert(cert, node_id, via)
        return cert

    def renew(self, presented, node_id=NODE_ID):
        """What /worker-renew does for a presented certificate."""
        renewal.prepare_worker_renewal(presented, node_id)
        return self.issue(node_id, IssuedVia.RENEW)

    def revoked(self, *certs):
        return [certificates_db.is_revoked(serial(cert)) for cert in certs]

    def age(self, cert, minutes):
        """Pretend cert was issued minutes ago."""
        certificates_db._issued_certs.update_one(
            {"serial_hex": serial(cert)},
            {"$set": {"issued_at": datetime.now(timezone.utc) - timedelta(minutes=minutes)}},
        )


class RenewalLimitTest(CertTrackingTestCase):
    def test_renewing_again_revokes_the_unconfirmed_renewal(self):
        current = self.issue()
        first = self.renew(current)
        second = self.renew(current)
        self.assertEqual(self.revoked(current, first, second), [False, True, False])

    def test_a_confirmed_renewal_is_not_revoked_by_another_renewal(self):
        current = self.issue()
        first = self.renew(current)
        renewal.confirm_worker_cert(NODE_ID, serial(first))
        second = self.renew(first)
        self.assertEqual(self.revoked(first, second), [False, False])

    def test_renewal_records_a_presented_cert_issued_before_tracking(self):
        legacy, _ = make_cert(NODE_ID, ca=False)
        new = self.renew(legacy)
        renewal.confirm_worker_cert(NODE_ID, serial(new))
        self.assertEqual(self.revoked(legacy, new), [True, False])


class ConfirmationTest(CertTrackingTestCase):
    def test_confirming_revokes_older_certs_only(self):
        old = self.issue()
        current = self.renew(old)
        self.age(old, 2)
        self.age(current, 1)
        newer = self.renew(current)
        renewal.confirm_worker_cert(NODE_ID, serial(current))
        self.assertEqual(self.revoked(old, current, newer), [True, False, False])
        self.assertIsNotNone(certificates_db.get_issued_cert(serial(current))["confirmed_at"])

    def test_serial_of_another_node_is_ignored(self):
        mine = self.issue()
        theirs = self.issue(OTHER_NODE_ID)
        self.age(theirs, 1)
        self.assertEqual(renewal.confirm_worker_cert(OTHER_NODE_ID, serial(mine)), [])
        self.assertEqual(self.revoked(mine, theirs), [False, False])
        self.assertIsNone(certificates_db.get_issued_cert(serial(mine)).get("confirmed_at"))

    def test_unknown_or_malformed_serial_is_ignored(self):
        self.assertEqual(renewal.confirm_worker_cert(NODE_ID, "abc123"), [])
        self.assertEqual(renewal.confirm_worker_cert(NODE_ID, "not hex"), [])

    def test_heartbeat_confirms_once_and_refreshes_the_crl(self):
        old = self.issue()
        self.age(old, 1)
        new = self.renew(old)
        info = {"serial": serial(new), "not_after": 4102444800, "issuer_key_id": "k"}
        with (
            mock.patch.object(renewal, "cluster_ca_key_ids", return_value=("k", None)),
            mock.patch.object(renewal, "_refresh_crl") as refresh,
        ):
            renewal.check_worker_cert(NODE_ID, info, publish=mock.Mock())
            renewal.check_worker_cert(NODE_ID, info, publish=mock.Mock())
        refresh.assert_called_once()
        self.assertEqual(self.revoked(old, new), [True, False])


class UnconfirmedTimeoutTest(CertTrackingTestCase):
    def test_unused_renewal_is_revoked_after_the_timeout(self):
        current = self.issue()
        stale = self.renew(current)
        fresh = self.renew(self.issue(OTHER_NODE_ID), OTHER_NODE_ID)
        self.age(stale, 120)
        self.age(current, 120)
        self.assertEqual(renewal.revoke_unconfirmed_renewals(), [serial(stale)])
        self.assertEqual(self.revoked(current, stale, fresh), [False, True, False])

    def test_confirmed_renewal_survives_the_timeout(self):
        current = self.issue()
        used = self.renew(current)
        renewal.confirm_worker_cert(NODE_ID, serial(used))
        self.age(used, 120)
        self.assertEqual(renewal.revoke_unconfirmed_renewals(), [])


class RevokeByNodeTest(CertTrackingTestCase):
    def test_revokes_every_live_cert_of_the_node_only(self):
        a = self.issue()
        b = self.renew(a)
        other = self.issue(OTHER_NODE_ID)
        serials = renewal.revoke_node_certs(NODE_ID, reason="stolen")
        self.assertCountEqual(serials, [serial(a), serial(b)])
        self.assertEqual(self.revoked(a, b, other), [True, True, False])

    def test_unrevoke_restores_only_api_revocations(self):
        old = self.issue()
        self.age(old, 1)
        current = self.renew(old)
        renewal.confirm_worker_cert(NODE_ID, serial(current))  # revokes old as superseded
        renewal.revoke_node_certs(NODE_ID, reason="mistake")
        self.assertEqual(certificates_db.unrevoke_owner(NODE_ID), [serial(current)])
        self.assertEqual(self.revoked(old, current), [True, False])

    def test_listing_marks_revoked_and_confirmed(self):
        cert = self.issue()
        renewal.confirm_worker_cert(NODE_ID, serial(cert))
        renewal.revoke_node_certs(NODE_ID, reason="")
        [entry] = certificates_db.list_issued_certs(NODE_ID)
        self.assertTrue(entry["revoked"])
        self.assertIsInstance(entry["confirmed_at"], str)
        self.assertEqual(certificates_db.list_issued_certs(OTHER_NODE_ID), [])


if __name__ == "__main__":
    unittest.main()
