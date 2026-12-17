"""Worker certificate renewal, driven by the worker heartbeat.

Workers report their certificate's serial, expiry and issuing intermediate with every
heartbeat. The cluster asks a worker to renew (it then calls /api/certs/worker-renew
over mTLS) when its cert is close to expiry or was issued by a replaced intermediate.

Every certificate the cluster issues is recorded under its node id (issued_certs), which
bounds how many valid certificates one stolen certificate can be turned into:

* A renewal first revokes the node's unconfirmed certificates issued after the presented
  one, so renewing repeatedly leaves at most the presented and the newest one.
* Once a heartbeat shows a certificate in use, it is confirmed and the node's older
  certificates are revoked.
* A renewed certificate that is not seen in use within UNCONFIRMED_RENEWAL_TIMEOUT_MINUTES
  is revoked. The real worker reports a new certificate with its next heartbeat, so this
  is what a renewal made with a stolen certificate looks like.

"""

import json
import logging
import time
from datetime import datetime, timedelta, timezone

from .. import gateway_config as config
from ..ext_requests.certificates_db import (
    IssuedVia,
    RevokedVia,
    get_issued_cert,
    live_issued_certs,
    mark_cert_confirmed,
    normalize_serial_hex,
    record_issued_cert,
    store_revoked_cert,
    unconfirmed_certs_issued_before,
)
from ..utils.certificates import cluster_ca_key_ids

logger = logging.getLogger("cluster_manager")

# Heartbeats arrive every few seconds; ask a worker to renew at most this often.
RENEW_COMMAND_INTERVAL_SECONDS = 600

_last_renew_command = {}
# Serials already confirmed, so a heartbeat costs a database lookup only once per cert.
_confirmed_serials = set()


def check_worker_cert(node_id: str, cert_info: dict, publish) -> None:
    serial = cert_info.get("serial") or ""
    if serial and serial not in _confirmed_serials:
        if confirm_worker_cert(node_id, serial):
            _refresh_crl()
        _confirmed_serials.add(serial)

    current_id, _ = cluster_ca_key_ids()
    expires = datetime.fromtimestamp(int(cert_info.get("not_after") or 0), timezone.utc)
    expiring = expires - datetime.now(timezone.utc) <= timedelta(days=config.WORKER_CERT_RENEW_DAYS)
    if cert_info.get("issuer_key_id") == current_id and not expiring:
        return

    now = time.monotonic()
    if now - _last_renew_command.get(node_id, float("-inf")) < RENEW_COMMAND_INTERVAL_SECONDS:
        return
    _last_renew_command[node_id] = now
    logger.info(
        "Asking worker %s to renew its certificate (%s)",
        node_id,
        "expires " + expires.isoformat() if expiring else "issued by a replaced intermediate",
    )
    publish(f"nodes/{node_id}/control/renew-cert", json.dumps({}))


def record_worker_cert(cert, node_id: str, issued_via: IssuedVia) -> None:
    """Record a worker certificate the cluster just issued."""
    record_issued_cert(cert, node_id, issued_via)


def prepare_worker_renewal(presented, node_id: str) -> list:
    """Run before /worker-renew issues a certificate for the presented one.

    Records the presented certificate if it predates the record, then revokes the node's
    unconfirmed certificates issued after it. Returns the revoked serials.
    """
    record = record_issued_cert(
        presented, node_id, IssuedVia.UNKNOWN, issued_at=presented.not_valid_before_utc
    )
    return _revoke(
        [
            doc
            for doc in live_issued_certs(node_id)
            # Mongo keeps milliseconds, so two certs can share an issued_at.
            if doc["serial_hex"] != record["serial_hex"]
            and doc["confirmed_at"] is None
            and doc["issued_at"] >= record["issued_at"]
        ],
        reason="superseded by a later renewal before use",
        revoked_via=RevokedVia.RENEWAL,
    )


def confirm_worker_cert(node_id: str, serial: str) -> list:
    """The node's heartbeat shows serial in use: confirm it and revoke the node's older certs.

    The serial is reported by the worker, so it only counts for a certificate recorded for
    that node. Returns the revoked serials.
    """
    try:
        serial = normalize_serial_hex(serial)
    except ValueError:
        return []
    record = get_issued_cert(serial)
    if record is None or record["owner_id"] != node_id:
        return []
    mark_cert_confirmed(serial)
    return _revoke(
        [
            doc
            for doc in live_issued_certs(node_id)
            if doc["serial_hex"] != serial and doc["issued_at"] < record["issued_at"]
        ],
        reason="superseded",
        revoked_via=RevokedVia.RENEWAL,
    )


def revoke_unconfirmed_renewals() -> list:
    """Revoke renewed certificates never seen in use within the timeout. Returns their serials."""
    cutoff = datetime.now(timezone.utc) - timedelta(
        minutes=config.UNCONFIRMED_RENEWAL_TIMEOUT_MINUTES
    )
    stale = unconfirmed_certs_issued_before(cutoff, IssuedVia.RENEW)
    for doc in stale:
        logger.warning(
            "Revoking certificate %s of node %s: renewed %s but never used by the worker. "
            "If the worker did not lose the renewal response, its certificate may be stolen.",
            doc["serial_hex"],
            doc["owner_id"],
            doc["issued_at"].isoformat(),
        )
    return _revoke(stale, reason="renewal never used", revoked_via=RevokedVia.RENEWAL_TIMEOUT)


def revoke_node_certs(node_id: str, reason: str) -> list:
    """Revoke every recorded, unexpired certificate of a node. Returns the revoked serials."""
    return _revoke(live_issued_certs(node_id), reason=reason, revoked_via=RevokedVia.API)


def _revoke(docs: list, reason: str, revoked_via: RevokedVia) -> list:
    for doc in docs:
        store_revoked_cert(
            serial_hex=doc["serial_hex"],
            owner_id=doc["owner_id"],
            cert_subject=doc["subject"],
            not_after=doc["not_after"],
            reason=reason,
            revoked_via=revoked_via,
        )
        logger.info(
            "Revoked certificate %s of node %s (%s)", doc["serial_hex"], doc["owner_id"], reason
        )
    return [doc["serial_hex"] for doc in docs]


def _refresh_crl() -> None:
    from ..blueprints.certificates_blueprints import refresh_cluster_crl

    refresh_cluster_crl()
