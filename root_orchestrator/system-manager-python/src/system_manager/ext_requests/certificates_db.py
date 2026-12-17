import hashlib
import logging
import os
import secrets
from datetime import datetime, timedelta, timezone
from enum import Enum

from ..utils.certificates import is_ca_cert
from . import mongodb_client as db

logger = logging.getLogger("system_manager")

DEFAULT_TOKEN_TTL_MINUTES = int(os.environ.get("REGISTRATION_TOKEN_TTL_MINUTES") or 10)

TOKEN_TYPE_CLUSTER = "cluster"


class IssuedVia(Enum):
    """How a certificate was issued (issued_certs.issued_via)."""

    GENERATE = "generate"
    BOOTSTRAP = "bootstrap"
    SIGN = "sign"
    RENEW = "renew"
    # Issued before certificates were recorded; recorded when presented for renewal.
    UNKNOWN = "unknown"


class RevokedVia(Enum):
    """What revoked a certificate (revoked_certs.revoked_via)."""

    # POST /api/certs/revoke; the only revocations that can be undone.
    API = "api"
    # Replaced by a newer certificate of the same owner.
    RENEWAL = "renewal"
    # Renewed but never seen in use.
    RENEWAL_TIMEOUT = "renewal-timeout"


# ---------------------------------------------------------------------------
# Registration tokens
# ---------------------------------------------------------------------------


def hash_registration_token(token: str) -> str:
    # Only the hash is ever stored, so a database leak does not leak usable tokens.
    return hashlib.pbkdf2_hmac("sha256", token.encode("ascii"), b"", 100000).hex()


def generate_token() -> tuple[str, str, datetime]:
    """Generate a one-time token without persisting it.

    Returns (token, token_hash, expiry_date). Used for worker tokens, whose
    hash is pushed to the target cluster instead of being stored at the root.
    """
    token = secrets.token_urlsafe(32)
    expiry_date = datetime.now(timezone.utc) + timedelta(minutes=DEFAULT_TOKEN_TTL_MINUTES)
    return token, hash_registration_token(token), expiry_date


def create_registration_token(
    token_type: str, created_by: str, cluster_id: str
) -> tuple[str, datetime]:
    """Create and persist a one-time registration token. Returns (token, expiry_date).

    cluster_id is the id the redeeming cluster's certificate is issued for.
    """
    token, token_hash, expiry_date = generate_token()
    db.mongo_registration_tokens.insert_one(
        {
            "token_hash": token_hash,
            "type": token_type,
            "cluster_id": cluster_id,
            "created_by": created_by,
            "created_at": datetime.now(timezone.utc),
            "expiry_date": expiry_date,
        }
    )
    return token, expiry_date


def consume_registration_token(token: str, token_type: str) -> dict:
    """Redeem a one-time token. Returns the token document, or None if invalid.

    Delete-first semantics guarantee single use: even a token that turns out
    to be expired is removed on its first presentation.
    """
    if not token:
        return None
    doc = db.mongo_registration_tokens.find_one_and_delete(
        {"token_hash": hash_registration_token(token), "type": token_type}
    )
    if doc is None:
        return None
    expiry_date = doc["expiry_date"]
    if expiry_date.tzinfo is None:
        expiry_date = expiry_date.replace(tzinfo=timezone.utc)
    if datetime.now(timezone.utc) >= expiry_date:
        logger.info("Rejected expired %s registration token", token_type)
        return None
    return doc


# ---------------------------------------------------------------------------
# Revoked certificates
# ---------------------------------------------------------------------------


def normalize_serial_hex(serial_hex: str) -> str:
    return format(int(serial_hex.replace(":", ""), 16), "x")


def add_revoked_cert(
    serial_hex: str,
    owner_id: str,
    is_ca: bool,
    cert_subject: str,
    not_after: datetime,
    reason: str,
    revoked_by: str,
    revoked_via: RevokedVia,
) -> None:
    """Record a revoked certificate; revoking the same serial again keeps the first record.

    revoked_by is who revoked it (an admin's name), revoked_via how.
    """
    db.mongo_revoked_certs.update_one(
        {"serial_hex": serial_hex},
        {
            "$setOnInsert": {
                "owner_id": owner_id,
                "cert_subject": cert_subject,
                "is_ca": is_ca,
                "not_after": not_after,
                "revoked_at": datetime.now(timezone.utc),
                "reason": reason,
                "revoked_by": revoked_by,
                "revoked_via": revoked_via.value,
            }
        },
        upsert=True,
    )


def get_revoked_serials() -> list:
    """Return (serial_int, revoked_at) tuples for CRL generation."""
    return [
        (int(doc["serial_hex"], 16), doc["revoked_at"])
        for doc in db.mongo_revoked_certs.find({}, {"serial_hex": 1, "revoked_at": 1})
    ]


def list_revoked_certs() -> list:
    docs = db.mongo_revoked_certs.find({}, {"_id": 0}).sort("revoked_at", -1)
    return [
        {
            key: value.isoformat() if isinstance(value, datetime) else value
            for key, value in doc.items()
        }
        for doc in docs
    ]


def unrevoke_owner(owner_id: str) -> list:
    """Remove an owner's revocations made through the API. Returns the un-revoked serials.

    Revocations made by the renewal rules stay: they only ever revoke certificates that
    were replaced or never used.
    """
    query = {"owner_id": owner_id, "revoked_via": RevokedVia.API.value}
    serials = [doc["serial_hex"] for doc in db.mongo_revoked_certs.find(query)]
    db.mongo_revoked_certs.delete_many(query)
    return serials


def clear_revoked_certs() -> int:
    """Remove every revocation; a completed CA rotation makes them all moot."""
    return db.mongo_revoked_certs.delete_many({}).deleted_count


def prune_expired_revoked_certs() -> int:
    """Remove entries for certificates that have expired; those are rejected on expiry alone."""
    now = datetime.now(timezone.utc)
    return db.mongo_revoked_certs.delete_many({"not_after": {"$lte": now}}).deleted_count


def is_revoked(serial_hex: str) -> bool:
    return db.mongo_revoked_certs.count_documents({"serial_hex": serial_hex}, limit=1) > 0


# ---------------------------------------------------------------------------
# Issued certificates
# ---------------------------------------------------------------------------
#
# Every certificate the root CA issues to a cluster or an admin client is recorded under
# its owner: a cluster id, or client/<name>. confirmed_at is set once a cluster is seen
# using its client certificate.


def _utc(value: datetime) -> datetime:
    # Mongo hands datetimes back without a timezone.
    return value.replace(tzinfo=timezone.utc) if value.tzinfo is None else value


def record_issued_cert(
    cert,
    owner_id: str,
    issued_via: IssuedVia,
    issued_at: datetime = None,
    companion_of: str = None,
) -> dict:
    """Record an issued certificate; recording the same serial again keeps the first record.

    is_ca tells a cluster's intermediate CA apart from its client cert; companion_of is the
    serial of the client cert an intermediate was issued with. issued_at defaults to now.
    Returns the stored record.
    """
    serial_hex = format(cert.serial_number, "x")
    db.mongo_issued_certs.update_one(
        {"serial_hex": serial_hex},
        {
            "$setOnInsert": {
                "owner_id": owner_id,
                "is_ca": is_ca_cert(cert),
                "issued_via": issued_via.value,
                "subject": cert.subject.rfc4514_string(),
                "issued_at": issued_at or datetime.now(timezone.utc),
                "not_after": cert.not_valid_after_utc,
                "confirmed_at": None,
                "companion_of": companion_of,
            }
        },
        upsert=True,
    )
    return get_issued_cert(serial_hex)


def get_issued_cert(serial_hex: str):
    doc = db.mongo_issued_certs.find_one({"serial_hex": serial_hex}, {"_id": 0})
    if doc is not None:
        for key in ("issued_at", "not_after", "confirmed_at"):
            if doc.get(key) is not None:
                doc[key] = _utc(doc[key])
    return doc


def live_issued_certs(owner_id: str) -> list:
    """An owner's recorded certificates that have neither expired nor been revoked."""
    now = datetime.now(timezone.utc)
    docs = [
        get_issued_cert(doc["serial_hex"])
        for doc in db.mongo_issued_certs.find({"owner_id": owner_id}, {"serial_hex": 1})
    ]
    return [
        doc
        for doc in docs
        if doc is not None and doc["not_after"] > now and not is_revoked(doc["serial_hex"])
    ]


def mark_cert_confirmed(serial_hex: str) -> None:
    db.mongo_issued_certs.update_one(
        {"serial_hex": serial_hex, "confirmed_at": None},
        {"$set": {"confirmed_at": datetime.now(timezone.utc)}},
    )


def unconfirmed_certs_issued_before(cutoff: datetime, issued_via: IssuedVia) -> list:
    """Unconfirmed, unrevoked leaf certificates issued via issued_via before cutoff.

    CA certificates are never confirmed, so they are left out.
    """
    docs = db.mongo_issued_certs.find(
        {
            "is_ca": False,
            "issued_via": issued_via.value,
            "confirmed_at": None,
            "issued_at": {"$lt": cutoff},
        },
        {"serial_hex": 1},
    )
    return [
        doc
        for doc in (get_issued_cert(d["serial_hex"]) for d in docs)
        if doc is not None and not is_revoked(doc["serial_hex"])
    ]


def list_issued_certs(owner_id: str = None) -> list:
    query = {"owner_id": owner_id} if owner_id else {}
    docs = db.mongo_issued_certs.find(query, {"_id": 0}).sort("issued_at", -1)
    return [
        {
            **{
                key: value.isoformat() if isinstance(value, datetime) else value
                for key, value in doc.items()
            },
            "revoked": is_revoked(doc["serial_hex"]),
        }
        for doc in docs
    ]
