import hashlib
import logging
import secrets
from datetime import datetime, timedelta, timezone
from enum import Enum

from . import mongodb_client as db

logger = logging.getLogger("cluster_manager")


class IssuedVia(Enum):
    """How a worker certificate was issued (issued_certs.issued_via)."""

    GENERATE = "generate"
    BOOTSTRAP = "bootstrap"
    SIGN = "sign"
    RENEW = "renew"
    # Issued before certificates were recorded; recorded when presented for renewal.
    UNKNOWN = "unknown"


class RevokedVia(Enum):
    """What revoked a worker certificate (revoked_certs.revoked_via)."""

    # POST /revoke; the only revocations that can be undone.
    API = "api"
    # Replaced by a newer certificate of the same node.
    RENEWAL = "renewal"
    # Renewed but never seen in use.
    RENEWAL_TIMEOUT = "renewal-timeout"


_worker_tokens = None
_revoked_certs = None
_issued_certs = None


def _worker_tokens_collection():
    global _worker_tokens
    if _worker_tokens is None:
        _worker_tokens = db.get_collection("worker_tokens")
        # Mongo TTL monitor garbage-collects expired one-time tokens.
        _worker_tokens.create_index("expiry_date", expireAfterSeconds=0)
    return _worker_tokens


def _revoked_certs_collection():
    global _revoked_certs
    if _revoked_certs is None:
        _revoked_certs = db.get_collection("revoked_certs")
        # TTL: 730 days (twice max cert validity)
        _revoked_certs.create_index("revoked_at", expireAfterSeconds=63072000)
    return _revoked_certs


def _issued_certs_collection():
    global _issued_certs
    if _issued_certs is None:
        _issued_certs = db.get_collection("issued_certs")
        _issued_certs.create_index("serial_hex", unique=True)
        _issued_certs.create_index("owner_id")
        # An expired cert is rejected on expiry alone, so its record can go.
        _issued_certs.create_index("not_after", expireAfterSeconds=0)
    return _issued_certs


# ---------------------------------------------------------------------------
# Worker registration tokens
# ---------------------------------------------------------------------------


def hash_worker_token(token: str) -> str:
    # Same recipe as the root's registration tokens: only hashes are stored.
    return hashlib.pbkdf2_hmac("sha256", token.encode("ascii"), b"", 100000).hex()


def store_token_hash(token_hash: str, expiry_date: datetime, node_id: str = None) -> None:
    """Store a one-time worker token's hash.

    node_id, if given, is the existing worker the token re-provisions; otherwise the
    redeeming worker gets a new id.
    """
    doc = {
        "token_hash": token_hash,
        "expiry_date": expiry_date,
        "created_at": datetime.now(timezone.utc),
    }
    if node_id:
        doc["node_id"] = node_id
    _worker_tokens_collection().insert_one(doc)


def create_worker_token(ttl_minutes: float, node_id: str = None) -> tuple[str, datetime]:
    """Mint a one-time worker token locally. Returns (token, expiry_date); only its hash is kept."""
    token = secrets.token_urlsafe(32)
    expiry_date = datetime.now(timezone.utc) + timedelta(minutes=ttl_minutes)
    store_token_hash(hash_worker_token(token), expiry_date, node_id)
    return token, expiry_date


def consume_token(token: str) -> dict:
    """Redeem a one-time worker token. Returns the document, or None if invalid.

    Delete-first semantics guarantee single use: even a token that turns out
    to be expired is removed on its first presentation.
    """
    if not token:
        return None
    doc = _worker_tokens_collection().find_one_and_delete({"token_hash": hash_worker_token(token)})
    if doc is None:
        return None
    expiry_date = doc["expiry_date"]
    if expiry_date.tzinfo is None:
        expiry_date = expiry_date.replace(tzinfo=timezone.utc)
    if datetime.now(timezone.utc) >= expiry_date:
        logger.info("Rejected expired worker registration token")
        return None
    return doc


# ---------------------------------------------------------------------------
# Revoked certificates
# ---------------------------------------------------------------------------


def normalize_serial_hex(serial_hex: str) -> str:
    return format(int(serial_hex.replace(":", ""), 16), "x")


def store_revoked_cert(
    serial_hex: str,
    owner_id: str,
    cert_subject: str,
    not_after: datetime,
    reason: str,
    revoked_via: RevokedVia,
) -> None:
    """Record a revoked worker certificate; revoking the same serial again keeps the first record."""
    _revoked_certs_collection().update_one(
        {"serial_hex": serial_hex},
        {
            "$setOnInsert": {
                "owner_id": owner_id,
                "cert_subject": cert_subject,
                "not_after": not_after,
                "revoked_at": datetime.now(timezone.utc),
                "reason": reason,
                "revoked_via": revoked_via.value,
            }
        },
        upsert=True,
    )


def get_revoked_serials() -> list:
    """Return list of (serial_int, revoked_at) tuples for CRL generation."""
    return [
        (int(doc["serial_hex"], 16), doc["revoked_at"])
        for doc in _revoked_certs_collection().find({}, {"serial_hex": 1, "revoked_at": 1})
    ]


def list_revoked_certs() -> list:
    docs = _revoked_certs_collection().find({}, {"_id": 0}).sort("revoked_at", -1)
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
    serials = [doc["serial_hex"] for doc in _revoked_certs_collection().find(query)]
    _revoked_certs_collection().delete_many(query)
    return serials


def prune_expired_revoked_certs() -> int:
    """Remove entries for certificates that have expired; those are rejected on expiry alone."""
    now = datetime.now(timezone.utc)
    return _revoked_certs_collection().delete_many({"not_after": {"$lte": now}}).deleted_count


def is_revoked(serial_hex: str) -> bool:
    return _revoked_certs_collection().count_documents({"serial_hex": serial_hex}, limit=1) > 0


# ---------------------------------------------------------------------------
# Issued certificates
# ---------------------------------------------------------------------------
#
# Every worker certificate this cluster signs is recorded under its node id.
# confirmed_at is set once the worker is seen using the certificate.


def _utc(value: datetime) -> datetime:
    # Mongo hands datetimes back without a timezone.
    return value.replace(tzinfo=timezone.utc) if value.tzinfo is None else value


def record_issued_cert(
    cert, owner_id: str, issued_via: IssuedVia, issued_at: datetime = None
) -> dict:
    """Record an issued certificate; recording the same serial again keeps the first record.

    issued_at defaults to now. Returns the stored record.
    """
    serial_hex = format(cert.serial_number, "x")
    _issued_certs_collection().update_one(
        {"serial_hex": serial_hex},
        {
            "$setOnInsert": {
                "owner_id": owner_id,
                "issued_via": issued_via.value,
                "subject": cert.subject.rfc4514_string(),
                "issued_at": issued_at or datetime.now(timezone.utc),
                "not_after": cert.not_valid_after_utc,
                "confirmed_at": None,
            }
        },
        upsert=True,
    )
    return get_issued_cert(serial_hex)


def get_issued_cert(serial_hex: str):
    doc = _issued_certs_collection().find_one({"serial_hex": serial_hex}, {"_id": 0})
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
        for doc in _issued_certs_collection().find({"owner_id": owner_id}, {"serial_hex": 1})
    ]
    return [
        doc
        for doc in docs
        if doc is not None and doc["not_after"] > now and not is_revoked(doc["serial_hex"])
    ]


def mark_cert_confirmed(serial_hex: str) -> None:
    _issued_certs_collection().update_one(
        {"serial_hex": serial_hex, "confirmed_at": None},
        {"$set": {"confirmed_at": datetime.now(timezone.utc)}},
    )


def unconfirmed_certs_issued_before(cutoff: datetime, issued_via: IssuedVia) -> list:
    """Unconfirmed, unrevoked certificates issued via issued_via before cutoff."""
    docs = _issued_certs_collection().find(
        {"issued_via": issued_via.value, "confirmed_at": None, "issued_at": {"$lt": cutoff}},
        {"serial_hex": 1},
    )
    return [
        doc
        for doc in (get_issued_cert(d["serial_hex"]) for d in docs)
        if doc is not None and not is_revoked(doc["serial_hex"])
    ]


def list_issued_certs(owner_id: str = None) -> list:
    query = {"owner_id": owner_id} if owner_id else {}
    docs = _issued_certs_collection().find(query, {"_id": 0}).sort("issued_at", -1)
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
