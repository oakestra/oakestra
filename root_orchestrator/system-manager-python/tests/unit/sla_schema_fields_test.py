import pytest
from system_manager.sla.v2_validator import validate_json_v2

from tests.unit.utils import get_fake_sla_app, get_fake_sla_service, get_first_app


def _sla_with(**fields):
    service = get_fake_sla_service("s", addresses={})
    service.update(fields)
    return get_fake_sla_app("a", [service])


def _volume(config):
    return {"volume_id": "v", "csi_driver": "d", "config": config}


def test_schema_accepts_image_pull_secret():
    assert validate_json_v2(_sla_with(image_pull_secret="ghcr-creds")) is None


@pytest.mark.parametrize("value", [5, {"name": "x"}, ["x"], ""])
def test_schema_rejects_invalid_image_pull_secret(value):
    assert validate_json_v2(_sla_with(image_pull_secret=value)) is not None


@pytest.mark.parametrize("key", ["oakestra.io/job-name", "oakestra.io/instance", "oakestra.io/x"])
def test_schema_rejects_reserved_volume_config_key(key):
    error = validate_json_v2(_sla_with(volumes=[_volume({"size": "1", key: "x"})]))
    assert error is not None
    assert key in error


@pytest.mark.parametrize("key", ["size", "my.oakestra.io/x", "oakestra.io", "oakestraxio/x"])
def test_schema_accepts_ordinary_volume_config_key(key):
    assert validate_json_v2(_sla_with(volumes=[_volume({key: "x"})])) is None


def test_schema_checks_every_volume():
    sla = _sla_with(volumes=[_volume({}), _volume({"oakestra.io/node-id": "x"})])
    assert validate_json_v2(sla) is not None
    assert get_first_app(sla)["microservices"][0]["volumes"]
