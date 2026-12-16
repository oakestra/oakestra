"""The root CA's certificate APIs, mounted behind the gateway: issuing, revoking and rotating."""

from datetime import datetime, timedelta, timezone
from unittest import mock
from urllib.parse import quote

import pytest
from bson import ObjectId
from cryptography import x509
from cryptography.hazmat.primitives import hashes, serialization
from cryptography.hazmat.primitives.asymmetric import ec
from cryptography.x509.oid import NameOID
from system_manager.blueprints import certificates_blueprints
from system_manager.ext_requests.certificates_db import (
    TOKEN_TYPE_CLUSTER,
    create_registration_token,
)
from system_manager.utils import certificates

pytestmark = pytest.mark.component


def pem(cert):
    return cert.public_bytes(serialization.Encoding.PEM).decode()


def load(cert_pem):
    return x509.load_pem_x509_certificate(cert_pem.encode())


def make_csr(common_name="anything"):
    key = ec.generate_private_key(ec.SECP256R1())
    return (
        x509.CertificateSigningRequestBuilder()
        .subject_name(x509.Name([x509.NameAttribute(NameOID.COMMON_NAME, common_name)]))
        .sign(key, hashes.SHA256())
        .public_bytes(serialization.Encoding.PEM)
        .decode()
    )


def issue_cert(signer_cert, signer_key, not_after, common_name="leaf"):
    """A leaf signed by the given key, with any validity, including one that has ended."""
    key = ec.generate_private_key(ec.SECP256R1())
    return (
        x509.CertificateBuilder()
        .subject_name(x509.Name([x509.NameAttribute(NameOID.COMMON_NAME, common_name)]))
        .issuer_name(signer_cert.subject if signer_cert else x509.Name([]))
        .public_key(key.public_key())
        .serial_number(x509.random_serial_number())
        .not_valid_before(not_after - timedelta(days=30))
        .not_valid_after(not_after)
        .add_extension(x509.BasicConstraints(ca=False, path_length=None), critical=True)
        .sign(signer_key, hashes.SHA256())
    )


def cluster_cert(cluster_id=None):
    cluster_id = cluster_id or str(ObjectId())
    _, cert_pem = certificates.generate_key_and_signed_cert(
        cluster_id, [certificates.cluster_spiffe_id(cluster_id)], 30
    )
    return cluster_id, cert_pem


def remove_ca_key():
    certificates.get_ca_key_path().unlink()


def crl_serials():
    """The serial numbers revoked by the CRLs in revoked.crl, per issuing CA."""
    data = certificates.get_crl_path().read_bytes()
    marker = b"-----END X509 CRL-----"
    crls = [x509.load_pem_x509_crl(part + marker) for part in data.split(marker)[:-1]]
    return [{revoked.serial_number for revoked in crl} for crl in crls]


def ca_common_name(cert):
    return cert.subject.get_attributes_for_oid(NameOID.COMMON_NAME)[0].value


# ---------------------------------------------------------------------------- revocation


def revoke(gateway, headers, cert_pem, reason="compromised"):
    return gateway.post(
        "/api/certs/revoke", json={"cert_pem": cert_pem, "reason": reason}, headers=headers
    )


def test_revoked_cluster_cert_is_listed_and_in_the_crl(gateway, admin_headers):
    _, cert_pem = cluster_cert()
    serial = load(cert_pem).serial_number

    response = revoke(gateway, admin_headers, cert_pem)

    assert response.status_code == 200, response.get_data(as_text=True)
    body = response.get_json()
    assert body["serial_hex"] == format(serial, "x")
    assert body["crl_regenerated"] is True
    assert crl_serials() == [{serial}]

    [listed] = gateway.get("/api/certs/revoke", headers=admin_headers).get_json()["revoked_certs"]
    assert listed["serial_hex"] == format(serial, "x")
    assert listed["reason"] == "compromised"
    assert listed["revoked_by"] == "Admin"
    datetime.fromisoformat(listed["revoked_at"])


def test_revoking_twice_keeps_the_first_record(gateway, admin_headers):
    _, cert_pem = cluster_cert()
    revoke(gateway, admin_headers, cert_pem, reason="first")

    assert revoke(gateway, admin_headers, cert_pem, reason="second").status_code == 200

    revoked = gateway.get("/api/certs/revoke", headers=admin_headers).get_json()["revoked_certs"]
    assert [entry["reason"] for entry in revoked] == ["first"]


def test_unrevoked_cert_leaves_the_crl(gateway, admin_headers):
    _, kept_pem = cluster_cert()
    _, unrevoked_pem = cluster_cert()
    revoke(gateway, admin_headers, kept_pem)
    revoke(gateway, admin_headers, unrevoked_pem)
    serial = load(unrevoked_pem).serial_number
    # Serials are accepted the way openssl prints them too.
    colon_hex = ":".join(f"{byte:02X}" for byte in serial.to_bytes(20, "big"))

    response = gateway.delete(f"/api/certs/revoke/{colon_hex}", headers=admin_headers)

    assert response.status_code == 200, response.get_data(as_text=True)
    assert crl_serials() == [{load(kept_pem).serial_number}]


@pytest.mark.parametrize("serial_hex", ["abc123", "not-hex"])
def test_unrevoking_a_serial_that_is_not_revoked_is_404(gateway, admin_headers, serial_hex):
    response = gateway.delete(f"/api/certs/revoke/{serial_hex}", headers=admin_headers)
    assert response.status_code == 404


def test_clearing_the_revocation_list_empties_the_crl(gateway, admin_headers):
    for _ in range(2):
        revoke(gateway, admin_headers, cluster_cert()[1])

    response = gateway.delete("/api/certs/revoke", headers=admin_headers)

    assert response.status_code == 200
    assert response.get_json()["cleared"] == 2
    assert crl_serials() == [set()]
    assert gateway.get("/api/certs/revoke", headers=admin_headers).get_json() == {
        "revoked_certs": []
    }


def test_expired_entries_are_pruned_when_the_crl_is_rewritten(gateway, admin_headers, mongo_client):
    mongo_client["users"]["revoked_certs"].insert_one(
        {
            "serial_hex": "abc",
            "not_after": datetime.now(timezone.utc) - timedelta(days=1),
            "revoked_at": datetime.now(timezone.utc) - timedelta(days=10),
        }
    )
    _, cert_pem = cluster_cert()

    revoke(gateway, admin_headers, cert_pem)

    revoked = gateway.get("/api/certs/revoke", headers=admin_headers).get_json()["revoked_certs"]
    assert [entry["serial_hex"] for entry in revoked] == [format(load(cert_pem).serial_number, "x")]


def test_revoke_rejects_certs_the_root_crl_cannot_revoke(gateway, admin_headers):
    ca_cert, ca_key = certificates.load_ca_material()
    now = datetime.now(timezone.utc)
    foreign_key = ec.generate_private_key(ec.SECP256R1())
    rejected = {
        "missing": "",
        "garbage": "not a certificate",
        "the root CA": certificates.current_ca_cert_pem(),
        "another issuer": pem(issue_cert(None, foreign_key, now + timedelta(days=1))),
        "expired": pem(issue_cert(ca_cert, ca_key, now - timedelta(minutes=1))),
    }

    for name, cert_pem in rejected.items():
        response = revoke(gateway, admin_headers, cert_pem)
        assert response.status_code == 400, name
    assert crl_serials() == [set()]


def test_revocation_requires_an_admin(gateway, create_user):
    headers = create_user("infra", roles=("Infrastructure_Provider",))
    assert revoke(gateway, headers, cluster_cert()[1]).status_code == 403
    assert gateway.get("/api/certs/revoke", headers=headers).status_code == 403
    assert gateway.delete("/api/certs/revoke", headers=headers).status_code == 403


# ---------------------------------------------------------------------------- cluster bootstrap


def test_bootstrap_without_a_root_ca_key_is_409(gateway):
    token, _ = create_registration_token(TOKEN_TYPE_CLUSTER, "Admin", str(ObjectId()))
    remove_ca_key()

    response = gateway.post("/api/certs/cluster-bootstrap", json={"token": token})

    assert response.status_code == 409


def test_bootstrap_for_a_token_bound_to_an_invalid_cluster_id_is_400(gateway):
    token, _ = create_registration_token(TOKEN_TYPE_CLUSTER, "Admin", "not-an-object-id")

    response = gateway.post("/api/certs/cluster-bootstrap", json={"token": token})

    assert response.status_code == 400


# ---------------------------------------------------------------------------- cluster renewal


def renew_cluster(gateway, client_cert, **body):
    return gateway.post(
        "/api/certs/cluster-renew",
        json={"csr": make_csr(), **body},
        headers={"X-Client-Cert": quote(client_cert)},
    )


def test_cluster_renews_its_own_cert(gateway):
    cluster_id, cert_pem = cluster_cert()

    response = renew_cluster(gateway, cert_pem, valid_days=10_000, rotate_intermediate=True)

    assert response.status_code == 200, response.get_data(as_text=True)
    body = response.get_json()
    renewed = load(body["client_cert"])
    assert certificates.cert_cluster_id(renewed) == cluster_id
    assert renewed.not_valid_after_utc - datetime.now(timezone.utc) <= timedelta(days=365)
    assert "cluster_ca_cert" in body and "cluster_ca_key" in body


@pytest.mark.parametrize(
    "body",
    [{"csr": ""}, {"csr": "garbage"}, {"valid_days": "many"}],
    ids=["missing-csr", "garbage-csr", "bad-valid-days"],
)
def test_cluster_renew_rejects_bad_requests(gateway, body):
    _, cert_pem = cluster_cert()
    assert renew_cluster(gateway, cert_pem, **body).status_code == 400


def test_cluster_renew_without_a_root_ca_key_is_409(gateway):
    _, cert_pem = cluster_cert()
    remove_ca_key()

    assert renew_cluster(gateway, cert_pem).status_code == 409


def test_cluster_renew_without_a_root_ca_is_409(gateway):
    _, cert_pem = cluster_cert()
    certificates.get_ca_cert_path().unlink()

    assert renew_cluster(gateway, cert_pem).status_code == 409


# ---------------------------------------------------------------------------- admin issuing


def test_ca_certificate_is_downloadable_without_login(gateway):
    response = gateway.get("/api/certs/ca.crt")

    assert response.status_code == 200
    assert response.get_data(as_text=True) == certificates.get_ca_cert_path().read_text()


def test_ca_certificate_download_is_404_before_the_ca_exists(gateway):
    certificates.get_ca_cert_path().unlink()
    assert gateway.get("/api/certs/ca.crt").status_code == 404


def test_server_cert_renewal_uses_the_requested_names(gateway, admin_headers):
    response = gateway.post(
        "/api/certs/renew",
        json={"common_name": "root.example.org", "alt_names": ["root.example.org", "10.0.0.1"]},
        headers=admin_headers,
    )

    assert response.status_code == 200, response.get_data(as_text=True)
    server_cert = load(certificates.get_server_cert_path().read_text())
    assert ca_common_name(server_cert) == "root.example.org"
    assert set(certificates.cert_alt_names(server_cert)) == {
        certificates.ROOT_SPIFFE_ID,
        "root.example.org",
        "10.0.0.1",
    }
    assert certificates.issued_by_root_ca(server_cert)


def test_server_cert_renewal_defaults_to_localhost(gateway, admin_headers):
    assert gateway.post("/api/certs/renew", headers=admin_headers).status_code == 200
    assert ca_common_name(load(certificates.get_server_cert_path().read_text())) == "localhost"


def test_admin_signs_a_csr_as_a_client_cert(gateway, admin_headers):
    response = gateway.post(
        "/api/certs/sign",
        json={"csr": make_csr("ignored"), "common_name": "ops"},
        headers=admin_headers,
    )

    assert response.status_code == 200, response.get_data(as_text=True)
    signed = load(response.get_json()["certificate"])
    assert certificates.spiffe_id(signed) == certificates.client_spiffe_id("ops")
    assert certificates.cert_cluster_id(signed) is None


@pytest.mark.parametrize(
    "body",
    [
        {"csr": "", "common_name": "ops"},
        {"csr": "garbage", "common_name": "ops"},
        {"common_name": "../cluster", "csr": None},
    ],
    ids=["missing-csr", "garbage-csr", "bad-name"],
)
def test_signing_rejects_bad_requests(gateway, admin_headers, body):
    if body["csr"] is None:
        body["csr"] = make_csr()
    assert gateway.post("/api/certs/sign", json=body, headers=admin_headers).status_code == 400


def test_admin_generates_a_client_key_and_cert(gateway, admin_headers):
    response = gateway.post(
        "/api/certs/generate-client", json={"common_name": "ops"}, headers=admin_headers
    )

    assert response.status_code == 200, response.get_data(as_text=True)
    body = response.get_json()
    cert = load(body["certificate"])
    assert certificates.spiffe_id(cert) == certificates.client_spiffe_id("ops")
    key = serialization.load_pem_private_key(body["private_key"].encode(), password=None)
    assert key.public_key().public_numbers() == cert.public_key().public_numbers()


def test_client_cert_generation_rejects_a_bad_name(gateway, admin_headers):
    response = gateway.post(
        "/api/certs/generate-client", json={"common_name": "a/b"}, headers=admin_headers
    )
    assert response.status_code == 400


@pytest.mark.parametrize(
    "path, body",
    [
        ("/api/certs/sign", {"csr": make_csr(), "common_name": "ops"}),
        ("/api/certs/generate-client", {"common_name": "ops"}),
    ],
    ids=["sign", "generate-client"],
)
def test_issuing_without_a_root_ca_key_is_409(gateway, admin_headers, path, body):
    remove_ca_key()
    assert gateway.post(path, json=body, headers=admin_headers).status_code == 409


@pytest.mark.parametrize(
    "path, body",
    [
        ("/api/certs/renew", {}),
        ("/api/certs/sign", {"csr": make_csr(), "common_name": "ops"}),
        ("/api/certs/generate-client", {"common_name": "ops"}),
        ("/api/certs/rotate", {}),
        ("/api/certs/rotate-complete", {}),
    ],
)
def test_admin_endpoints_refuse_other_roles(gateway, create_user, path, body):
    headers = create_user("infra", roles=("Infrastructure_Provider",))
    assert gateway.post(path, json=body, headers=headers).status_code == 403


# ---------------------------------------------------------------------------- CA rotation


def rotate(gateway, headers, **body):
    return gateway.post("/api/certs/rotate", json=body, headers=headers)


def trusted_cas():
    return x509.load_pem_x509_certificates(certificates.get_ca_cert_path().read_bytes())


@pytest.mark.parametrize(
    "body",
    [{"grace_period_hours": "soon"}, {"grace_period_hours": -1}],
    ids=["not-a-number", "negative"],
)
def test_rotation_rejects_a_bad_grace_period(gateway, admin_headers, body):
    before = certificates.get_ca_cert_path().read_bytes()

    assert rotate(gateway, admin_headers, **body).status_code == 400
    assert certificates.get_ca_cert_path().read_bytes() == before


def test_rotation_rejects_the_current_ca_name(gateway, admin_headers):
    current = ca_common_name(certificates.load_ca_material()[0])
    response = rotate(gateway, admin_headers, ca_common_name=current, ca_valid_days=30)
    assert response.status_code == 400


def test_rotation_with_a_grace_period_trusts_both_cas_until_completed(gateway, admin_headers):
    old_ca = certificates.load_ca_material()[0]
    _, old_cluster_pem = cluster_cert()

    rotated = rotate(gateway, admin_headers, ca_common_name="Rotated CA", ca_valid_days=30)

    assert rotated.status_code == 200, rotated.get_data(as_text=True)
    assert rotated.get_json()["grace_period_active"] is True
    assert [ca_common_name(ca) for ca in trusted_cas()] == ["Rotated CA", ca_common_name(old_ca)]
    # A cluster on the old CA can still renew, and gets a cert from the new one.
    renewed = renew_cluster(gateway, old_cluster_pem)
    assert renewed.status_code == 200
    assert load(renewed.get_json()["client_cert"]).issuer == trusted_cas()[0].subject

    completed = gateway.post("/api/certs/rotate-complete", headers=admin_headers)

    assert completed.status_code == 200, completed.get_data(as_text=True)
    assert completed.get_json()["old_ca_removed"] is True
    assert [ca_common_name(ca) for ca in trusted_cas()] == ["Rotated CA"]
    assert not certificates.get_old_ca_cert_path().exists()
    server_cert = load(certificates.get_server_cert_path().read_text())
    assert server_cert.issuer == trusted_cas()[0].subject


def test_completing_without_a_grace_period_is_409(gateway, admin_headers):
    assert gateway.post("/api/certs/rotate-complete", headers=admin_headers).status_code == 409


def test_rotation_without_a_grace_period_trusts_only_the_new_ca(gateway, admin_headers):
    revoke(gateway, admin_headers, cluster_cert()[1])

    response = rotate(
        gateway, admin_headers, ca_common_name="Rotated CA", ca_valid_days=30, grace_period_hours=0
    )

    assert response.status_code == 200, response.get_data(as_text=True)
    body = response.get_json()
    assert body["grace_period_active"] is False
    assert "re-registered" in body["message"]
    assert [ca_common_name(ca) for ca in trusted_cas()] == ["Rotated CA"]
    assert not certificates.get_old_ca_cert_path().exists()
    assert crl_serials() == [set()]


def test_rotation_without_a_ca_key_starts_a_new_ca(gateway, admin_headers):
    remove_ca_key()

    response = rotate(gateway, admin_headers, ca_common_name="Fresh CA", ca_valid_days=30)

    assert response.status_code == 200, response.get_data(as_text=True)
    assert response.get_json()["grace_period_active"] is False
    assert [ca_common_name(ca) for ca in trusted_cas()] == ["Fresh CA"]
    assert certificates.load_ca_material()


# ---------------------------------------------------------------------------- periodic upkeep


def test_expiring_root_ca_is_warned_about(gateway):
    with mock.patch.object(certificates_blueprints, "logger") as logger:
        certificates_blueprints.warn_if_root_ca_expiring()
        logger.warning.assert_not_called()

        with mock.patch.object(
            certificates_blueprints, "cert_expires_in", return_value=timedelta(days=10)
        ):
            certificates_blueprints.warn_if_root_ca_expiring()
        logger.warning.assert_called_once()

        with mock.patch.object(
            certificates_blueprints, "cert_expires_in", return_value=timedelta(days=-1)
        ):
            certificates_blueprints.warn_if_root_ca_expiring()
        logger.error.assert_called_once()


def server_cert_bytes():
    return certificates.get_server_cert_path().read_bytes()


def test_server_cert_far_from_expiry_is_kept(gateway):
    before = server_cert_bytes()
    certificates_blueprints.renew_server_cert_if_expiring()
    assert server_cert_bytes() == before


def test_server_cert_close_to_expiry_is_reissued(gateway):
    certificates.regenerate_server_files("localhost", ["localhost"], valid_days=10)
    before = server_cert_bytes()

    certificates_blueprints.renew_server_cert_if_expiring()

    assert server_cert_bytes() != before
    assert certificates.cert_expires_in(server_cert_bytes().decode()) > timedelta(days=300)


def test_server_cert_from_another_ca_is_reissued(gateway):
    stale = server_cert_bytes()
    certificates.regenerate_ca_files(valid_days=30, common_name="Replacement CA")

    certificates_blueprints.renew_server_cert_if_expiring()

    assert server_cert_bytes() != stale
    assert certificates.issued_by_root_ca(load(server_cert_bytes().decode()))


def test_server_cert_is_left_alone_during_a_grace_period(gateway, admin_headers):
    rotate(gateway, admin_headers, ca_common_name="Rotated CA", ca_valid_days=30)
    before = server_cert_bytes()

    certificates_blueprints.renew_server_cert_if_expiring()

    assert server_cert_bytes() == before


def test_grace_period_ends_once_its_deadline_passes(gateway, admin_headers):
    assert certificates_blueprints.complete_expired_ca_rotation() is False

    rotate(gateway, admin_headers, ca_common_name="Rotated CA", ca_valid_days=30)
    assert certificates_blueprints.complete_expired_ca_rotation() is False
    assert len(trusted_cas()) == 2

    expiry = certificates.get_ca_cert_path().parent / "ca.old.expiry"
    expiry.write_text((datetime.now(timezone.utc) - timedelta(minutes=1)).isoformat())
    assert certificates_blueprints.complete_expired_ca_rotation() is True
    assert [ca_common_name(ca) for ca in trusted_cas()] == ["Rotated CA"]
