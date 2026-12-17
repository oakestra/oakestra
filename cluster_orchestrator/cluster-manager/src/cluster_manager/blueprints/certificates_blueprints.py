import logging
import os
import threading
import time
from datetime import datetime, timedelta, timezone
from pathlib import Path

import requests
from bson import ObjectId
from cryptography import x509
from flask import Response, request
from flask.views import MethodView
from flask_smorest import Blueprint, abort

from .. import gateway_config as config
from ..app_config import ADVERTISED_PORT, CONFIG
from ..clients.worker_cert_renewal import (
    prepare_worker_renewal,
    record_worker_cert,
    revoke_node_certs,
)
from ..ext_requests.certificates_db import (
    IssuedVia,
    consume_token,
    create_worker_token,
    get_revoked_serials,
    is_revoked,
    list_issued_certs,
    list_revoked_certs,
    prune_expired_revoked_certs,
    store_token_hash,
    unrevoke_owner,
)
from ..utils.certificates import (
    ClientCertError,
    client_cert_root,
    client_cert_worker,
    generate_cluster_csr,
    generate_worker_cert,
    get_old_cluster_ca_paths,
    get_root_ca_pem,
    load_worker_csr,
    regenerate_cluster_crl,
    sign_worker_csr,
    write_cluster_mqtt_identity,
    write_mqtt_server_identity,
)
from ..utils.files import write_file_atomic

logger = logging.getLogger("cluster_manager")

certbp = Blueprint(
    "Cluster certificates",
    "cluster_certificates",
    url_prefix="/api/certs",
    description="Worker certificate provisioning (internal gateway only)",
)


generate_worker_schema = {
    "type": "object",
    "properties": {
        "node_id": {"type": "string"},
        "valid_days": {"type": "integer", "minimum": 1},
    },
}

sign_csr_schema = {
    "type": "object",
    "properties": {
        "csr": {"type": "string"},
        "node_id": {"type": "string"},
        "valid_days": {"type": "integer", "minimum": 1},
    },
    "required": ["csr"],
}

mint_worker_token_schema = {
    "type": "object",
    "properties": {
        "node_id": {"type": "string"},
    },
}


def _node_id(content: dict) -> str:
    """The node_id in a request body (an existing worker), or a new one."""
    node_id = content.get("node_id")
    if not node_id:
        return str(ObjectId())
    if not ObjectId.is_valid(node_id):
        abort(400, message="node_id is not a valid id")
    return str(ObjectId(node_id))


worker_token_schema = {
    "type": "object",
    "properties": {
        "token_hash": {"type": "string"},
        "expiry_date": {"type": "string"},
    },
    "required": ["token_hash", "expiry_date"],
}

worker_bootstrap_schema = {
    "type": "object",
    "properties": {
        "token": {"type": "string"},
        "csr": {"type": "string"},
    },
    "required": ["token", "csr"],
}

worker_renew_schema = {
    "type": "object",
    "properties": {
        "csr": {"type": "string"},
    },
    "required": ["csr"],
}

cluster_refresh_schema = {
    "type": "object",
    "properties": {
        "token": {"type": "string"},
    },
    "required": ["token"],
}

revoke_cert_schema = {
    "type": "object",
    "properties": {
        "node_id": {"type": "string"},
        "reason": {"type": "string"},
    },
    "required": ["node_id"],
}


@certbp.route("/ca.crt")
class ClusterRootCaController(MethodView):
    def get(self):
        try:
            pem = get_root_ca_pem()
        except FileNotFoundError:
            abort(503, message="Root CA not available on this cluster")
        return Response(
            pem,
            mimetype="application/x-pem-file",
            headers={"Content-Disposition": "attachment; filename=ca.crt"},
        )


@certbp.route("/generate-worker")
class ClusterGenerateWorkerController(MethodView):
    @certbp.arguments(schema=generate_worker_schema, location="json", validate=False, unknown=True)
    def post(self, *args, **kwargs):
        """Generate a key and certificate for a worker: node_id, or a new worker without it."""
        content = request.get_json(silent=True) or {}
        node_id = _node_id(content)
        valid_days = int(content.get("valid_days") or 365)

        try:
            private_pem, fullchain_pem = generate_worker_cert(node_id, valid_days=valid_days)
            root_ca_pem = get_root_ca_pem()
        except FileNotFoundError:
            abort(409, message="Cluster intermediate CA material is not initialized")
        except ValueError as e:
            abort(400, message=f"Worker certificate generation failed: {str(e)}")
        record_worker_cert(_leaf(fullchain_pem), node_id, IssuedVia.GENERATE)

        return {
            "node_id": node_id,
            "private_key": private_pem,
            "certificate": fullchain_pem,
            "root_ca": root_ca_pem,
        }


@certbp.route("/worker-token")
class ClusterWorkerTokenController(MethodView):
    @certbp.arguments(schema=worker_token_schema, location="json", validate=False, unknown=True)
    def post(self, *args, **kwargs):
        """Receive a one-time worker registration token hash from the root.

        This hash is used to validate incoming worker registration attemps. Only the root
        may push one: whoever does can mint worker certificates for this cluster.
        """
        require_root_caller()
        content = request.get_json(silent=True) or {}
        token_hash = content.get("token_hash") or ""
        expiry_raw = content.get("expiry_date") or ""
        if not token_hash.strip():
            abort(400, message="token_hash is required")

        try:
            expiry_date = datetime.fromisoformat(expiry_raw)
        except ValueError:
            abort(400, message="expiry_date must be an ISO-8601 timestamp")
        if expiry_date.tzinfo is None:
            expiry_date = expiry_date.replace(tzinfo=timezone.utc)

        store_token_hash(token_hash, expiry_date)
        logger.info("Stored worker registration token (expires %s)", expiry_date.isoformat())
        return "", 204


@certbp.route("/mint-worker-token")
class ClusterMintWorkerTokenController(MethodView):
    @certbp.arguments(
        schema=mint_worker_token_schema, location="json", validate=False, unknown=True
    )
    def post(self, *args, **kwargs):
        """Mint a one-time worker registration token at this cluster, without the root.

        The token is redeemed at /api/certs/worker-bootstrap like a root-issued one and
        expires after REGISTRATION_TOKEN_TTL_MINUTES. Pass the node_id of an existing worker
        to re-provision it; otherwise the redeeming worker gets a new id. Reachable via the
        internal gateway only.
        """
        content = request.get_json(silent=True) or {}
        node_id = _node_id(content) if content.get("node_id") else None
        token, expiry_date = create_worker_token(config.REGISTRATION_TOKEN_TTL_MINUTES, node_id)
        logger.info("Minted worker registration token (expires %s)", expiry_date.isoformat())

        cluster_address = CONFIG.cluster_address
        cluster_port = ADVERTISED_PORT
        return {
            "token": token,
            "expires_at": expiry_date.isoformat(),
            "cluster_address": cluster_address,
            "cluster_port": cluster_port,
            "suggested_command": (
                f"sudo NodeEngine -a {cluster_address} -p {cluster_port} -s --token {token}"
            ),
        }


@certbp.route("/worker-bootstrap")
class ClusterWorkerBootstrapController(MethodView):
    @certbp.arguments(schema=worker_bootstrap_schema, location="json", validate=False, unknown=True)
    def post(self, *args, **kwargs):
        """Redeem a one-time worker token for a worker certificate.

        The worker sends a CSR, so its private key never leaves the worker; only that key is
        taken from it. The certificate is issued for the worker's id: the one bound to the
        token, or a new one. The worker registers under it. Returns the certificate chain,
        the CA bundle used to verify the cluster, and the id.
        """
        content = request.get_json(silent=True) or {}
        # Check the CSR before consuming the token, so a bad request does not burn it.
        try:
            load_worker_csr(content.get("csr") or "")
        except ValueError as e:
            abort(400, message=str(e))

        token_doc = consume_token(content.get("token") or "")
        if token_doc is None:
            abort(401, message="invalid registration token")
        node_id = token_doc.get("node_id") or str(ObjectId())

        try:
            fullchain_pem = sign_worker_csr(content["csr"], node_id)
            root_ca_pem = get_root_ca_pem()
        except FileNotFoundError:
            abort(409, message="Cluster intermediate CA material is not initialized")
        except ValueError as e:
            abort(400, message=f"Worker certificate generation failed: {str(e)}")
        record_worker_cert(_leaf(fullchain_pem), node_id, IssuedVia.BOOTSTRAP)

        logger.info("Worker bootstrap: issued certificate for node %s", node_id)
        return {"certificate": fullchain_pem, "root_ca": root_ca_pem, "node_id": node_id}


@certbp.route("/worker-renew")
class ClusterWorkerRenewController(MethodView):
    @certbp.arguments(schema=worker_renew_schema, location="json", validate=False, unknown=True)
    def post(self, *args, **kwargs):
        """Renew a worker certificate, authenticated by the worker's current certificate.

        The new certificate is for the presented certificate's node id: only the CSR's public
        key is used. Unconfirmed certificates renewed earlier from the presented one are
        revoked first; the presented one is revoked once the worker's heartbeat shows the new
        one in use, and the new one if it is not used within
        UNCONFIRMED_RENEWAL_TIMEOUT_MINUTES (clients/worker_cert_renewal.py).
        """
        presented, node_id = verified_worker(request.headers.get("X-Client-Cert"))

        content = request.get_json(silent=True) or {}
        try:
            load_worker_csr(content.get("csr") or "")
        except ValueError as e:
            abort(400, message=f"Worker certificate renewal failed: {str(e)}")
        if prepare_worker_renewal(presented, node_id):
            refresh_cluster_crl()
        try:
            fullchain_pem = sign_worker_csr(content["csr"], node_id)
            root_ca_pem = get_root_ca_pem()
        except FileNotFoundError:
            abort(409, message="Cluster intermediate CA material is not initialized")
        except ValueError as e:
            abort(400, message=f"Worker certificate renewal failed: {str(e)}")
        record_worker_cert(_leaf(fullchain_pem), node_id, IssuedVia.RENEW)

        logger.info("Worker renewal: issued certificate for node %s", node_id)
        return {"certificate": fullchain_pem, "root_ca": root_ca_pem}


def _leaf(fullchain_pem: str) -> x509.Certificate:
    """The first certificate of a chain: the one that was issued."""
    return x509.load_pem_x509_certificate(fullchain_pem.encode("utf-8"))


def require_root_caller() -> None:
    """Abort unless the request carries the root's client cert, as forwarded by the gateway."""
    try:
        client_cert_root(request.headers.get("X-Client-Cert"))
    except ClientCertError as e:
        abort(e.status, message=str(e))
    except FileNotFoundError:
        abort(409, message="Root CA file is missing")


def verified_worker(client_cert_header) -> tuple:
    """(cert, node_id) of the worker cert the external gateway forwarded; aborts if there is none.

    Also rejects revoked certs.
    """
    try:
        presented, node_id = client_cert_worker(client_cert_header)
    except ClientCertError as e:
        abort(e.status, message=str(e))
    except (FileNotFoundError, ValueError) as e:
        abort(409, message=f"Cluster certificate material unusable: {e}")
    if is_revoked(format(presented.serial_number, "x")):
        abort(401, message="Client certificate is revoked")
    return presented, node_id


@certbp.route("/refresh")
class ClusterCertRefreshController(MethodView):
    @certbp.arguments(schema=cluster_refresh_schema, location="json", validate=False, unknown=True)
    def post(self, *args, **kwargs):
        """Re-bootstrap the cluster's mTLS certificate material from the root.

        Accepts a one-time cluster registration token. Rewrites all mTLS cluster cert
        files in the mounted cert directory.
        """
        content = request.get_json(silent=True) or {}
        token = content.get("token") or ""
        if not token.strip():
            abort(400, message="token is required")

        root_url = os.environ.get("SYSTEM_MANAGER_URL") or ""
        root_port = os.environ.get("SYSTEM_MANAGER_PORT") or "443"
        cluster_name = CONFIG.cluster_name or ""
        cluster_ip = CONFIG.cluster_address or ""

        if not root_url:
            abort(500, message="SYSTEM_MANAGER_URL must be configured")

        base_url = f"https://{root_url}:{root_port}"

        try:
            resp = requests.post(
                f"{base_url}/api/certs/cluster-bootstrap",
                json={"token": token, "cluster_name": cluster_name},
                verify=config.root_gateway_verify(),
                timeout=30,
            )
        except requests.exceptions.RequestException as e:
            abort(502, message=f"Could not reach root: {e}")

        if resp.status_code == 401:
            abort(401, message="Registration token rejected (invalid, expired, or already used)")
        if resp.status_code != 200:
            abort(
                502,
                message=f"Root bootstrap endpoint returned {resp.status_code}: {resp.text[:200]}",
            )

        payload = resp.json()

        cert_dir = Path(config.ROOT_CA_FILE).parent if config.ROOT_CA_FILE else Path("/certs")

        write_file_atomic(config.ROOT_CA_FILE, payload["root_ca"], 0o644)
        write_file_atomic(config.CLUSTER_CERT_FILE, payload["client_cert"], 0o644)
        write_file_atomic(config.CLUSTER_KEY_FILE, payload["client_key"], 0o600)
        write_file_atomic(config.CLUSTER_CA_CERT_FILE, payload["cluster_ca_cert"], 0o644)
        write_file_atomic(config.CLUSTER_CA_KEY_FILE, payload["cluster_ca_key"], 0o600)

        logger.info("Cluster certificate material refreshed from root")
        # The MQTT identities and CRL must chain to / be signed by the new cluster CA.
        # mosquitto and cluster_kong_external reload themselves when the files change.
        write_cluster_mqtt_identity()
        write_mqtt_server_identity(cluster_ip)
        crl_ok = refresh_cluster_crl()["crl_regenerated"]
        return {
            "message": (
                "Certificates refreshed."
                if crl_ok
                else "Certificates refreshed, but the cluster CRL could not be re-signed."
            ),
            "crl_regenerated": crl_ok,
            "cert_dir": str(cert_dir),
        }


def _renew_cluster_certs_in_band(
    rotate_intermediate: bool = False, grace_hours: float | None = None
) -> tuple:
    """Renew cluster mTLS certs using current certs as authentication secret.

    grace_hours sets how long workers may migrate off a replaced intermediate; None uses
    INTERMEDIATE_GRACE_PERIOD_HOURS. Returns (success: bool, message: str).
    """
    # Expiry checks, rotation detection and manual calls can all trigger a renewal.
    if not _renew_lock.acquire(blocking=False):
        return False, "A certificate renewal is already in progress"
    try:
        return _renew_cluster_certs(rotate_intermediate, grace_hours)
    finally:
        _renew_lock.release()


_renew_lock = threading.Lock()


def _renew_cluster_certs(rotate_intermediate: bool, grace_hours: float | None = None) -> tuple:
    root_url = os.environ.get("SYSTEM_MANAGER_URL") or ""
    root_port = os.environ.get("SYSTEM_MANAGER_PORT") or "443"

    if not root_url:
        return False, "SYSTEM_MANAGER_URL must be configured"
    if not config.mtls_enabled():
        return False, "mTLS is not enabled — cannot renew in-band"

    new_key_pem, csr_pem = generate_cluster_csr()

    base_url = f"https://{root_url}:{root_port}"
    try:
        resp = requests.post(
            f"{base_url}/api/certs/cluster-renew",
            json={
                "csr": csr_pem,
                "valid_days": 365,
                "rotate_intermediate": rotate_intermediate,
            },
            cert=(config.CLUSTER_CERT_FILE, config.CLUSTER_KEY_FILE),
            verify=config.root_gateway_verify(),
            timeout=30,
        )
    except requests.exceptions.RequestException as e:
        return False, f"Could not reach root: {e}"

    if resp.status_code == 401:
        return False, "mTLS client cert rejected — grace period may have ended"
    if resp.status_code != 200:
        return False, f"Root returned {resp.status_code}: {resp.text[:200]}"

    try:
        payload = resp.json()
        new_files = [
            (config.CLUSTER_KEY_FILE, new_key_pem, 0o600),
            (config.CLUSTER_CERT_FILE, payload["client_cert"], 0o644),
            (config.ROOT_CA_FILE, payload["root_ca"], 0o644),
        ]
        if rotate_intermediate:
            new_files += [
                (config.CLUSTER_CA_CERT_FILE, payload["cluster_ca_cert"], 0o644),
                (config.CLUSTER_CA_KEY_FILE, payload["cluster_ca_key"], 0o600),
            ]
    except (ValueError, KeyError, TypeError) as e:
        return False, f"Root returned an invalid renewal response: {e!r}"
    cert_dir = Path(config.ROOT_CA_FILE).parent if config.ROOT_CA_FILE else Path("/certs")

    if rotate_intermediate:
        _keep_old_intermediate(grace_hours)
    for path, content, mode in new_files:
        write_file_atomic(path, content, mode)

    logger.info("Cluster certificates renewed in-band in %s", cert_dir)
    if rotate_intermediate:
        # MQTT accepts both intermediates until the workers have migrated. The broker's server
        # cert moves when the migration ends.
        write_cluster_mqtt_identity()
    # Re-signs the CRL with the new cluster CA if renewed. mosquitto (CRL, new root CA) and
    # the external gateway (ca.crt, which verifies the root's calls) reload themselves.
    if not refresh_cluster_crl()["crl_regenerated"]:
        return True, "Certificates renewed, but the cluster CRL could not be re-signed."
    return True, "Certificates renewed."


def _keep_old_intermediate(grace_hours: float | None = None):
    """Keep the replaced intermediate while workers migrate to the new one.

    Until the deadline mosquitto accepts both intermediates, /worker-renew accepts certs
    from either, and worker heartbeats trigger renewals onto the new one.
    """
    if grace_hours is None:
        grace_hours = config.INTERMEDIATE_GRACE_PERIOD_HOURS
    cert_path, key_path, expiry_path = get_old_cluster_ca_paths()
    write_file_atomic(cert_path, Path(config.CLUSTER_CA_CERT_FILE).read_text(), 0o644)
    write_file_atomic(key_path, Path(config.CLUSTER_CA_KEY_FILE).read_text(), 0o600)
    grace_ends = datetime.now(timezone.utc) + timedelta(hours=grace_hours)
    expiry_path.write_text(grace_ends.isoformat())
    logger.info("Workers migrate to the new cluster intermediate CA until %s", grace_ends)


def complete_worker_migration(grace_ends=None) -> None:
    """Drop the old intermediate, ending the worker migration.

    Moves the broker's server cert to the new intermediate and restarts the cluster's own
    MQTT clients, which still hold the old identity and trust. Workers that did not renew
    in time must re-bootstrap with a new token.
    """
    cert_path, key_path, expiry_path = get_old_cluster_ca_paths()
    for path in (cert_path, key_path, expiry_path):
        path.unlink(missing_ok=True)
    write_mqtt_server_identity(CONFIG.cluster_address)
    refresh_cluster_crl()
    logger.warning(
        "Worker migration to the new cluster intermediate CA ended (deadline %s). Workers "
        "that did not renew must re-bootstrap with a new token. Restarting the MQTT clients.",
        grace_ends.isoformat() if grace_ends else "reached early",
    )
    _restart_mqtt_clients_soon()


def _restart_mqtt_clients_soon() -> None:
    """Restart both MQTT clients shortly, leaving time to answer the request first.

    cluster_service_manager is restarted by its container (config/cert-watch.sh); this
    worker exits and gunicorn starts a new one, which reconnects with the new identity
    and trust.
    """

    def restart():
        time.sleep(2)
        config.restart_cluster_service_manager()
        os._exit(1)

    threading.Thread(target=restart, daemon=True).start()


def end_expired_worker_migration() -> bool:
    """End the worker migration if its deadline has passed. Returns True if it did."""
    cert_path, _, expiry_path = get_old_cluster_ca_paths()
    if not cert_path.is_file():
        return False
    grace_ends = datetime.fromisoformat(expiry_path.read_text().strip())
    if datetime.now(timezone.utc) < grace_ends:
        return False
    complete_worker_migration(grace_ends)
    return True


@certbp.route("/renew")
class ClusterCertRenewController(MethodView):
    def post(self):
        """Renew this cluster's own mTLS certificate via in-band CSR."""
        success, message = _renew_cluster_certs_in_band()
        if not success:
            abort(502, message=message)
        return {"message": message}


@certbp.route("/rotate")
class ClusterIntermediateRotateController(MethodView):
    def post(self):
        """Replace the cluster intermediate CA, keeping the old one while workers migrate.

        The old intermediate stays trusted for grace_period_hours (default
        INTERMEDIATE_GRACE_PERIOD_HOURS): mosquitto accepts certs from both, and each worker
        is asked to renew through its heartbeat. Workers that have not renewed when the
        migration ends must re-bootstrap with a new token. POST /api/certs/rotate-complete
        ends it early.

        grace_period_hours=0 rotates immediately (e.g. after an intermediate key compromise):
        the old intermediate is never trusted again, every worker must re-bootstrap with a
        new token, and cluster_manager and cluster_service_manager restart right after the
        response.

        Reachable via the internal gateway only.
        """
        content = request.get_json(silent=True) or {}
        try:
            grace_hours = float(
                content.get("grace_period_hours", config.INTERMEDIATE_GRACE_PERIOD_HOURS)
            )
        except (TypeError, ValueError):
            abort(400, message="grace_period_hours must be a number")
        if grace_hours < 0:
            abort(400, message="grace_period_hours must not be negative")

        success, message = _renew_cluster_certs_in_band(
            rotate_intermediate=True, grace_hours=grace_hours
        )
        if not success:
            abort(502, message=message)
        if grace_hours == 0:
            complete_worker_migration()
            message += " Worker migration skipped — only the new intermediate CA is trusted."
        return {"message": message}


@certbp.route("/rotate-complete")
class ClusterIntermediateRotateCompleteController(MethodView):
    def post(self):
        """End the worker migration early, dropping the previous intermediate CA.

        Returns 409 if no migration is in progress. cluster_manager and
        cluster_service_manager restart right after the response.

        Reachable via the internal gateway only.
        """
        if not get_old_cluster_ca_paths()[0].is_file():
            abort(409, message="No worker migration in progress")
        complete_worker_migration()
        return {"message": "Worker migration ended — only the new intermediate CA is trusted."}


def refresh_cluster_crl() -> dict:
    """Drop entries for expired certs and rewrite the cluster CRL from the database."""
    prune_expired_revoked_certs()
    return {"crl_regenerated": regenerate_cluster_crl(get_revoked_serials())}


@certbp.route("/revoke")
class ClusterCertRevokeController(MethodView):
    def get(self):
        """List revoked worker certificates. Reachable via the internal gateway only."""
        return {"revoked_certs": list_revoked_certs()}

    @certbp.arguments(schema=revoke_cert_schema, location="json", validate=False, unknown=True)
    def post(self, *args, **kwargs):
        """Revoke every certificate of a worker, by node_id.

        Covers every unexpired certificate recorded for the node (GET /api/certs/issued),
        including the one it is using: the node has to re-bootstrap with a new token. Copies
        of a stolen key cannot be told apart from the real worker, so all of them go.

        Records the serials in the cluster revoked_certs collection and regenerates
        /certs/cluster_revoked.crl, which mosquitto reloads.
        """
        content = request.get_json(silent=True) or {}
        node_id = content.get("node_id") or ""
        if not node_id.strip():
            abort(400, message="node_id is required")
        serials = revoke_node_certs(node_id, reason=content.get("reason") or "")
        if not serials:
            abort(404, message=f"No unrevoked, unexpired certificate recorded for {node_id}")
        return {
            "message": f"Revoked {len(serials)} certificate(s) of node {node_id}",
            "serial_hexes": serials,
            **refresh_cluster_crl(),
        }


@certbp.route("/revoke/<node_id>")
class ClusterCertUnrevokeController(MethodView):
    def delete(self, node_id):
        """Undo POST /revoke for a node: restore the certificates revoked through the API.

        Certificates the renewal rules revoked (replaced, or renewed but never used) stay
        revoked.
        """
        serials = unrevoke_owner(node_id)
        if not serials:
            abort(404, message=f"No certificate of {node_id} was revoked through the API")
        return {
            "message": f"Un-revoked {len(serials)} certificate(s) of node {node_id}",
            "serial_hexes": serials,
            **refresh_cluster_crl(),
        }


@certbp.route("/sign")
class ClusterSignCsrController(MethodView):
    @certbp.arguments(schema=sign_csr_schema, location="json", validate=False, unknown=True)
    def post(self, *args, **kwargs):
        """Sign a CSR as a worker certificate: for node_id, or a new worker without it.

        Only the CSR's public key is used.
        """
        content = request.get_json(silent=True) or {}
        csr_pem = content.get("csr") or ""
        if not csr_pem.strip():
            abort(400, message="csr is required")
        node_id = _node_id(content)

        try:
            fullchain_pem = sign_worker_csr(
                csr_pem=csr_pem,
                node_id=node_id,
                valid_days=int(content.get("valid_days") or 365),
            )
        except FileNotFoundError:
            abort(409, message="Cluster intermediate CA material is not initialized")
        except ValueError as e:
            abort(400, message=f"Invalid CSR format: {str(e)}")
        record_worker_cert(_leaf(fullchain_pem), node_id, IssuedVia.SIGN)

        return {"certificate": fullchain_pem, "node_id": node_id}


@certbp.route("/issued")
class ClusterIssuedCertsController(MethodView):
    def get(self):
        """List the unexpired worker certificates this cluster issued; ?node_id= for one node.

        Each entry says whether the worker was seen using it (confirmed_at) and whether it
        is revoked.
        """
        return {"issued_certs": list_issued_certs(request.args.get("node_id") or None)}
