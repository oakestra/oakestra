"""Tracking of the certificates the root CA issues, and the rules that revoke them.

Every cluster client certificate, cluster intermediate CA and admin client certificate is
recorded under its owner (issued_certs). That makes them revocable by owner, and bounds how
many valid certificates one stolen cluster certificate can be turned into:

* A renewal first revokes the cluster's unconfirmed client certificates issued after the
  presented one (and the intermediates issued with them), so renewing again and again
  leaves at most the presented and the newest one.
* Once the cluster is seen using a client certificate (its gateway-verified certificate
  on /api/information), it is confirmed and the cluster's older client certificates are
  revoked. Older intermediates stay: workers migrate off them during their own grace period.
* A renewed client certificate not seen in use within UNCONFIRMED_RENEWAL_TIMEOUT_MINUTES
  is revoked with its intermediates. The real cluster reports in every few seconds with its
  newest certificate, so this is what a renewal made with a stolen certificate looks like.

These functions only update the database: callers re-sign the CRL when they return
revoked serials.
"""

import logging
import os
from datetime import datetime, timedelta, timezone

from cryptography import x509

from ..ext_requests.certificates_db import (
    IssuedVia,
    RevokedVia,
    add_revoked_cert,
    get_issued_cert,
    live_issued_certs,
    mark_cert_confirmed,
    record_issued_cert,
    unconfirmed_certs_issued_before,
)

logger = logging.getLogger("system_manager")

# A renewed cluster certificate the cluster has not used by then is revoked.
UNCONFIRMED_RENEWAL_TIMEOUT_MINUTES = float(
    os.environ.get("UNCONFIRMED_RENEWAL_TIMEOUT_MINUTES") or 60
)


def client_owner_id(name: str) -> str:
    """Owner id of an admin client certificate: kept apart from cluster ids."""
    return f"client/{name}"


def _load(pem: str) -> x509.Certificate:
    return x509.load_pem_x509_certificate(pem.encode("utf-8"))


def record_cluster_material(
    cluster_id: str, client_cert_pem: str, cluster_ca_cert_pem: str, issued_via: IssuedVia
) -> None:
    """Record a cluster client certificate and, if one was issued with it, an intermediate."""
    client = _load(client_cert_pem)
    record_issued_cert(client, cluster_id, issued_via)
    if cluster_ca_cert_pem:
        record_issued_cert(
            _load(cluster_ca_cert_pem),
            cluster_id,
            issued_via,
            companion_of=format(client.serial_number, "x"),
        )


def record_client_cert(name: str, cert_pem: str, issued_via: IssuedVia) -> None:
    record_issued_cert(_load(cert_pem), client_owner_id(name), issued_via)


def prepare_cluster_renewal(presented, cluster_id: str) -> list:
    """Run before /cluster-renew issues certificates for the presented one.

    Records the presented certificate if it predates the record, then revokes the cluster's
    unconfirmed client certificates issued after it, with their intermediates. Returns the
    revoked serials.
    """
    record = record_issued_cert(
        presented,
        cluster_id,
        IssuedVia.UNKNOWN,
        issued_at=presented.not_valid_before_utc,
    )
    pending = [
        doc
        for doc in live_issued_certs(cluster_id)
        if not doc["is_ca"]
        and doc["serial_hex"] != record["serial_hex"]
        and doc["confirmed_at"] is None
        # Mongo keeps milliseconds, so two certs can share an issued_at.
        and doc["issued_at"] >= record["issued_at"]
    ]
    return _revoke(
        _with_companions(cluster_id, pending),
        reason="superseded by a later renewal before use",
        revoked_by="renewal",
        revoked_via=RevokedVia.RENEWAL,
    )


def confirm_cluster_cert(cluster_id: str, presented) -> list:
    """The cluster is seen using presented: confirm it and revoke its older client certs.

    Returns the revoked serials. Certificates issued before tracking are not recorded, and
    confirm nothing.
    """
    serial = format(presented.serial_number, "x")
    record = get_issued_cert(serial)
    if record is None or record["owner_id"] != cluster_id or record["is_ca"]:
        return []
    mark_cert_confirmed(serial)
    return _revoke(
        [
            doc
            for doc in live_issued_certs(cluster_id)
            if not doc["is_ca"]
            and doc["serial_hex"] != serial
            and doc["issued_at"] < record["issued_at"]
        ],
        reason="superseded",
        revoked_by="renewal",
        revoked_via=RevokedVia.RENEWAL,
    )


# Serials already confirmed, so an information update costs a database lookup only once
# per certificate.
_confirmed_serials = set()


def confirm_cluster_cert_once(cluster_id: str, presented) -> list:
    """confirm_cluster_cert, skipping certificates this process has confirmed before."""
    serial = format(presented.serial_number, "x")
    if serial in _confirmed_serials:
        return []
    revoked = confirm_cluster_cert(cluster_id, presented)
    _confirmed_serials.add(serial)
    return revoked


def revoke_unconfirmed_renewals() -> list:
    """Revoke renewed cluster certs never seen in use within the timeout. Returns the serials."""
    cutoff = datetime.now(timezone.utc) - timedelta(minutes=UNCONFIRMED_RENEWAL_TIMEOUT_MINUTES)
    stale = unconfirmed_certs_issued_before(cutoff, IssuedVia.RENEW)
    for doc in stale:
        logger.warning(
            "Revoking certificate %s of cluster %s: renewed %s but never used by the cluster. "
            "If the cluster did not lose the renewal response, its certificate may be stolen.",
            doc["serial_hex"],
            doc["owner_id"],
            doc["issued_at"].isoformat(),
        )
    by_owner = {}
    for doc in stale:
        by_owner.setdefault(doc["owner_id"], []).append(doc)
    docs = [d for owner, owned in by_owner.items() for d in _with_companions(owner, owned)]
    return _revoke(
        docs,
        reason="renewal never used",
        revoked_by="renewal",
        revoked_via=RevokedVia.RENEWAL_TIMEOUT,
    )


def revoke_owner_certs(owner_id: str, reason: str, revoked_by: str) -> list:
    """Revoke every recorded, unexpired certificate of an owner. Returns the revoked serials."""
    return _revoke(
        live_issued_certs(owner_id),
        reason=reason,
        revoked_by=revoked_by,
        revoked_via=RevokedVia.API,
    )


def _with_companions(owner_id: str, client_docs: list) -> list:
    """client_docs plus the live intermediates issued with them."""
    serials = {doc["serial_hex"] for doc in client_docs}
    return client_docs + [
        doc for doc in live_issued_certs(owner_id) if doc.get("companion_of") in serials
    ]


def _revoke(docs: list, reason: str, revoked_by: str, revoked_via: RevokedVia) -> list:
    for doc in docs:
        add_revoked_cert(
            serial_hex=doc["serial_hex"],
            owner_id=doc["owner_id"],
            is_ca=doc["is_ca"],
            cert_subject=doc["subject"],
            not_after=doc["not_after"],
            reason=reason,
            revoked_by=revoked_by,
            revoked_via=revoked_via,
        )
        logger.info(
            "Revoked %s %s of %s (%s)",
            "CA certificate" if doc["is_ca"] else "certificate",
            doc["serial_hex"],
            doc["owner_id"],
            reason,
        )
    return [doc["serial_hex"] for doc in docs]
