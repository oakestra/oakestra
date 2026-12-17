"""One-time registration tokens: minted at the root, redeemed by a cluster or a worker."""

from datetime import datetime, timedelta, timezone

import pytest
from bson import ObjectId
from cryptography import x509
from system_manager.ext_requests.certificates_db import hash_registration_token
from system_manager.utils import certificates

pytestmark = pytest.mark.component


@pytest.fixture(autouse=True)
def no_configured_root_address(monkeypatch):
    monkeypatch.delenv("ROOT_PUBLIC_ADDRESS", raising=False)
    monkeypatch.delenv("SYSTEM_MANAGER_URL", raising=False)


def mint_cluster_token(gateway, headers, **body):
    return gateway.post("/api/tokens/cluster", json=body, headers=headers)


def redeem(gateway, token, cluster_name="edge-1"):
    return gateway.post(
        "/api/certs/cluster-bootstrap", json={"token": token, "cluster_name": cluster_name}
    )


# ---------------------------------------------------------------------------- cluster tokens


def test_cluster_token_is_redeemed_once_for_certificates_of_its_cluster(gateway, admin_headers):
    minted = mint_cluster_token(gateway, admin_headers)
    assert minted.status_code == 200, minted.get_data(as_text=True)
    body = minted.get_json()
    assert ObjectId.is_valid(body["cluster_id"])
    assert body["root_port"] == 443
    assert f"--token {body['token']}" in body["suggested_command"]

    redeemed = redeem(gateway, body["token"])
    assert redeemed.status_code == 200, redeemed.get_data(as_text=True)
    material = redeemed.get_json()
    assert material["cluster_id"] == body["cluster_id"]
    client_cert = x509.load_pem_x509_certificate(material["client_cert"].encode())
    assert certificates.cert_cluster_id(client_cert) == body["cluster_id"]
    assert certificates.issued_by_root_ca(client_cert)
    assert material["root_ca"] == certificates.get_ca_cert_path().read_text()

    assert redeem(gateway, body["token"]).status_code == 401


def test_cluster_token_stores_only_a_hash(gateway, admin_headers, mongo_client):
    token = mint_cluster_token(gateway, admin_headers).get_json()["token"]

    stored = list(mongo_client["users"]["registration_tokens"].find())
    assert [doc["token_hash"] for doc in stored] == [hash_registration_token(token)]
    assert stored[0]["created_by"] == "Admin"
    assert token not in str(stored)


def test_cluster_token_can_reprovision_an_existing_cluster(gateway, admin_headers, make_cluster):
    cluster = make_cluster()

    minted = mint_cluster_token(gateway, admin_headers, cluster_id=cluster.id)

    assert minted.status_code == 200
    assert minted.get_json()["cluster_id"] == cluster.id


def test_cluster_token_rejects_an_invalid_cluster_id(gateway, admin_headers):
    assert mint_cluster_token(gateway, admin_headers, cluster_id="nope").status_code == 400


def test_cluster_token_rejects_an_unknown_cluster(gateway, admin_headers):
    response = mint_cluster_token(gateway, admin_headers, cluster_id=str(ObjectId()))
    assert response.status_code == 404


def test_infrastructure_providers_may_mint_cluster_tokens(gateway, create_user):
    headers = create_user("infra", roles=("Infrastructure_Provider",))
    assert mint_cluster_token(gateway, headers).status_code == 200


def test_application_providers_may_not_mint_cluster_tokens(gateway, create_user):
    headers = create_user("app-dev", roles=("Application_Provider",))
    assert mint_cluster_token(gateway, headers).status_code == 403


def test_cluster_token_requires_login(gateway):
    assert gateway.post("/api/tokens/cluster", json={}).status_code == 401


@pytest.mark.parametrize(
    "env, headers, expected",
    [
        ({"ROOT_PUBLIC_ADDRESS": "root.example.org"}, {}, "root.example.org"),
        ({"SYSTEM_MANAGER_URL": "10.0.0.9"}, {}, "10.0.0.9"),
        ({}, {"X-Forwarded-Host": "proxy.example.org:8443"}, "proxy.example.org"),
        ({}, {}, "localhost"),
    ],
    ids=["root-public-address", "system-manager-url", "forwarded-host", "request-host"],
)
def test_cluster_token_names_the_root_address(
    gateway, admin_headers, monkeypatch, env, headers, expected
):
    for name, value in env.items():
        monkeypatch.setenv(name, value)

    body = mint_cluster_token(gateway, {**admin_headers, **headers}).get_json()

    assert body["root_address"] == expected
    assert body["suggested_command"].endswith(f"--root {expected}")


def test_expired_cluster_token_is_rejected_and_used_up(gateway, admin_headers, mongo_client):
    token = mint_cluster_token(gateway, admin_headers).get_json()["token"]
    tokens = mongo_client["users"]["registration_tokens"]
    tokens.update_one(
        {}, {"$set": {"expiry_date": datetime.now(timezone.utc) - timedelta(seconds=1)}}
    )

    assert redeem(gateway, token).status_code == 401
    assert tokens.count_documents({}) == 0


@pytest.mark.parametrize("token", ["", "never-minted"], ids=["empty", "unknown"])
def test_bootstrap_rejects_tokens_that_were_never_minted(gateway, token):
    assert redeem(gateway, token).status_code == 401


# ---------------------------------------------------------------------------- worker tokens


def mint_worker_token(gateway, headers, **body):
    return gateway.post("/api/tokens/worker", json=body, headers=headers)


def test_worker_token_hash_is_delivered_to_its_cluster(
    gateway, admin_headers, make_cluster, outbound, mongo_client
):
    cluster = make_cluster()

    minted = mint_worker_token(gateway, admin_headers, cluster_id=cluster.id)

    assert minted.status_code == 200, minted.get_data(as_text=True)
    body = minted.get_json()
    assert body["cluster_address"] == cluster.ip
    assert body["cluster_port"] == str(cluster.port)
    assert f"--token {body['token']}" in body["suggested_command"]

    [push] = outbound.cluster(cluster, method="POST", path="/api/certs/worker-token")
    assert push.json == {
        "token_hash": hash_registration_token(body["token"]),
        "expiry_date": body["expires_at"],
    }
    # Only the target cluster can validate the token: the root keeps no copy.
    assert mongo_client["users"]["registration_tokens"].count_documents({}) == 0


def test_worker_token_requires_a_cluster_id(gateway, admin_headers):
    assert mint_worker_token(gateway, admin_headers).status_code == 400


def test_worker_token_rejects_an_unknown_cluster(gateway, admin_headers):
    response = mint_worker_token(gateway, admin_headers, cluster_id=str(ObjectId()))
    assert response.status_code == 404


def test_worker_token_fails_when_the_cluster_is_unreachable(gateway, admin_headers, make_cluster):
    cluster = make_cluster()
    cluster.go_down()

    response = mint_worker_token(gateway, admin_headers, cluster_id=cluster.id)

    assert response.status_code == 502


def test_worker_token_fails_when_the_cluster_rejects_it(gateway, admin_headers, make_cluster):
    cluster = make_cluster()
    cluster.respond(403)

    response = mint_worker_token(gateway, admin_headers, cluster_id=cluster.id)

    assert response.status_code == 502


def test_application_providers_may_not_mint_worker_tokens(gateway, create_user, make_cluster):
    headers = create_user("app-dev", roles=("Application_Provider",))
    cluster = make_cluster()
    assert mint_worker_token(gateway, headers, cluster_id=cluster.id).status_code == 403
