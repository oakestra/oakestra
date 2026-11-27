import sys
from unittest.mock import MagicMock

from network.subnetwork_management import (
    clear_instance_ip,
    clear_service_ip,
    new_instance_ip,
    clear_subnetwork_ip,
    new_service_ip,
    new_job_rr_address,
    new_subnetwork_addr,
)

mongodb_client = sys.modules["interfaces.mongodb_requests"]


def test_instance_address_base():
    mongodb_client.mongo_get_service_address_from_cache = MagicMock(return_value=None)
    mongodb_client.mongo_get_next_service_ip = MagicMock(return_value=[10, 30, 0, 0])
    mongodb_client.mongo_find_job_by_ip = MagicMock(return_value=None)
    mongodb_client.mongo_update_next_service_ip = MagicMock()

    ip1 = new_service_ip()
    assert ip1 == "10.30.0.0"

    mongodb_client.mongo_update_next_service_ip.assert_called_with([10, 30, 0, 1])


def test_instance_address_complex():
    mongodb_client.mongo_get_service_address_from_cache = MagicMock(return_value=None)
    mongodb_client.mongo_get_next_service_ip = MagicMock(return_value=[10, 30, 0, 253])
    mongodb_client.mongo_update_next_service_ip = MagicMock()
    mongodb_client.mongo_find_job_by_ip = MagicMock(return_value=None)

    ip1 = new_service_ip()
    assert ip1 == "10.30.0.253"

    mongodb_client.mongo_update_next_service_ip.assert_called_with([10, 30, 1, 0])


def test_instance_address_recycle():
    # mock mongo db
    mongodb_client.mongo_get_service_address_from_cache = MagicMock(return_value=None)
    mongodb_client.mongo_get_next_service_ip = MagicMock(return_value=[10, 30, 0, 0])
    mongodb_client.mongo_update_next_service_ip = MagicMock()
    mongodb_client.mongo_free_service_address_to_cache = MagicMock()
    mongodb_client.mongo_find_job_by_ip = MagicMock(return_value=None)

    # test address generation
    ip1 = new_service_ip()
    assert ip1 == "10.30.0.0"

    # mock next address
    mongodb_client.mongo_get_next_service_ip = MagicMock(return_value=[10, 30, 0, 1])

    # test clearance condition
    clear_service_ip(ip1)

    mongodb_client.mongo_free_service_address_to_cache.assert_called_with([10, 30, 0, 0])


def test_instance_address_recycle_failure_1():
    # mock mongo db
    mongodb_client.mongo_get_service_address_from_cache = MagicMock(return_value=None)
    mongodb_client.mongo_get_next_service_ip = MagicMock(return_value=[10, 30, 0, 0])
    mongodb_client.mongo_update_next_service_ip = MagicMock()
    mongodb_client.mongo_free_service_address_to_cache = MagicMock()
    mongodb_client.mongo_find_job_by_ip = MagicMock(return_value=None)

    # test address generation
    ip1 = new_service_ip()
    assert ip1 == "10.30.0.0"

    # mock next address
    mongodb_client.mongo_get_next_service_ip = MagicMock(return_value=[10, 30, 0, 1])

    # test clearance condition
    passed = False
    try:
        clear_service_ip("10.30.0.1")
        passed = True
    except Exception:
        pass
    assert passed is False


def test_instance_address_recycle_failure_2():
    # mock mongo db
    mongodb_client.mongo_get_service_address_from_cache = MagicMock(return_value=None)
    mongodb_client.mongo_get_next_service_ip = MagicMock(return_value=[10, 30, 0, 0])
    mongodb_client.mongo_update_next_service_ip = MagicMock()
    mongodb_client.mongo_free_service_address_to_cache = MagicMock()
    mongodb_client.mongo_find_job_by_ip = MagicMock(return_value=None)

    # test address generation
    ip1 = new_service_ip()
    assert ip1 == "10.30.0.0"

    # mock next address
    mongodb_client.mongo_get_next_service_ip = MagicMock(return_value=[10, 30, 0, 1])

    # test clearance condition
    passed = False
    try:
        clear_service_ip("10.29.0.0")
        passed = True
    except Exception:
        pass
    assert passed is False


def test_subnet_address_base():
    mongodb_client.mongo_get_subnet_address_from_cache = MagicMock(return_value=None)
    mongodb_client.mongo_get_next_subnet_ip = MagicMock(return_value=[10, 18, 0, 0])
    mongodb_client.mongo_update_next_subnet_ip = MagicMock()
    mongodb_client.mongo_find_job_by_ip = MagicMock(return_value=None)

    ip1 = new_subnetwork_addr()
    assert ip1 == "10.18.0.0"

    mongodb_client.mongo_update_next_subnet_ip.assert_called_with([10, 18, 0, 64])


def test_subnet_address_complex_1():
    mongodb_client.mongo_get_subnet_address_from_cache = MagicMock(return_value=None)
    mongodb_client.mongo_get_next_subnet_ip = MagicMock(return_value=[10, 18, 255, 192])
    mongodb_client.mongo_update_next_subnet_ip = MagicMock()
    mongodb_client.mongo_find_job_by_ip = MagicMock(return_value=None)

    ip1 = new_subnetwork_addr()
    assert ip1 == "10.18.255.192"

    mongodb_client.mongo_update_next_subnet_ip.assert_called_with([10, 19, 0, 0])


def test_subnet_address_complex_2():
    mongodb_client.mongo_get_subnet_address_from_cache = MagicMock(return_value=None)
    mongodb_client.mongo_get_next_subnet_ip = MagicMock(return_value=[10, 18, 254, 128])
    mongodb_client.mongo_update_next_subnet_ip = MagicMock()
    mongodb_client.mongo_find_job_by_ip = MagicMock(return_value=None)

    ip1 = new_subnetwork_addr()
    assert ip1 == "10.18.254.128"

    mongodb_client.mongo_update_next_subnet_ip.assert_called_with([10, 18, 254, 192])


def test_subnet_address_exhausted():
    mongodb_client.mongo_get_subnet_address_from_cache = MagicMock(return_value=None)
    mongodb_client.mongo_get_next_subnet_ip = MagicMock(return_value=[10, 29, 255, 192])
    mongodb_client.mongo_update_next_subnet_ip = MagicMock()
    mongodb_client.mongo_find_job_by_ip = MagicMock(return_value=None)

    try:
        new_subnetwork_addr()
        assert False
    except Exception:
        assert True


def test_subnet_address_recycle():
    # mock mongo db
    mongodb_client.mongo_get_subnet_address_from_cache = MagicMock(return_value=None)
    mongodb_client.mongo_get_next_subnet_ip = MagicMock(return_value=[10, 20, 0, 0])
    mongodb_client.mongo_update_next_subnet_ip = MagicMock()
    mongodb_client.mongo_free_subnet_address_to_cache = MagicMock()
    mongodb_client.mongo_find_job_by_ip = MagicMock(return_value=None)

    # test address generation
    ip1 = new_subnetwork_addr()
    assert ip1 == "10.20.0.0"

    # mock next address
    mongodb_client.mongo_get_next_subnet_ip = MagicMock(return_value=[10, 20, 0, 64])

    # test clearance condition
    clear_subnetwork_ip(ip1)

    mongodb_client.mongo_free_subnet_address_to_cache.assert_called_with([10, 20, 0, 0])


def test_subnet_address_recycle_failure_1():
    # mock mongo db
    mongodb_client.mongo_get_subnet_address_from_cache = MagicMock(return_value=None)
    mongodb_client.mongo_get_next_subnet_ip = MagicMock(return_value=[10, 20, 0, 0])
    mongodb_client.mongo_update_next_subnet_ip = MagicMock()
    mongodb_client.mongo_free_subnet_address_to_cache = MagicMock()
    mongodb_client.mongo_find_job_by_ip = MagicMock(return_value=None)

    # test address generation
    ip1 = new_subnetwork_addr()
    assert ip1 == "10.20.0.0"

    # mock next address
    mongodb_client.mongo_get_next_subnet_ip = MagicMock(return_value=[10, 20, 0, 64])

    passed = False
    try:
        clear_subnetwork_ip("10.20.0.64")
        passed = True
    except Exception:
        pass
    assert passed is False


def test_subnet_address_recycle_failure_2():
    # mock mongo db
    mongodb_client.mongo_get_subnet_address_from_cache = MagicMock(return_value=None)
    mongodb_client.mongo_get_next_subnet_ip = MagicMock(return_value=[10, 20, 0, 0])
    mongodb_client.mongo_update_next_subnet_ip = MagicMock()
    mongodb_client.mongo_free_subnet_address_to_cache = MagicMock()
    mongodb_client.mongo_find_job_by_ip = MagicMock(return_value=None)

    # test address generation
    ip1 = new_subnetwork_addr()
    assert ip1 == "10.20.0.0"

    # mock next address
    mongodb_client.mongo_get_next_subnet_ip = MagicMock(return_value=[10, 20, 0, 64])

    passed = False
    try:
        clear_subnetwork_ip("10.12.0.0")
        passed = True
    except Exception:
        pass
    assert passed is False


def test_new_job_rr_address():
    mongodb_client.mongo_get_subnet_address_from_cache = MagicMock(return_value=None)
    mongodb_client.mongo_get_next_subnet_ip = MagicMock(return_value=[10, 20, 0, 0])
    mongodb_client.mongo_update_next_subnet_ip = MagicMock()
    mongodb_client.mongo_free_subnet_address_to_cache = MagicMock()
    mongodb_client.mongo_find_job_by_ip = MagicMock(return_value=None)

    file = {
        "RR_ip": "10.30.0.1",
        "app_name": "s1",
        "app_ns": "test",
        "service_name": "s1",
        "service_ns": "test",
    }

    addr = new_job_rr_address(file)

    assert "10.30.0.1" == addr


def test_new_job_rr_address_fail1():
    mongodb_client.mongo_get_subnet_address_from_cache = MagicMock(return_value=None)
    mongodb_client.mongo_get_next_subnet_ip = MagicMock(return_value=[10, 20, 0, 0])
    mongodb_client.mongo_update_next_subnet_ip = MagicMock()
    mongodb_client.mongo_free_subnet_address_to_cache = MagicMock()
    mongodb_client.mongo_find_job_by_ip = MagicMock(return_value=None)

    file = {
        "RR_ip": "10.20.0.1",
        "app_name": "s1",
        "app_ns": "test",
        "service_name": "s1",
        "service_ns": "test",
    }

    passed = False
    try:
        new_job_rr_address(file)
        passed = True
    except Exception:
        pass

    assert passed is False


def test_new_job_rr_address_fail2():
    mongodb_client.mongo_get_subnet_address_from_cache = MagicMock(return_value=None)
    mongodb_client.mongo_get_next_subnet_ip = MagicMock(return_value=[10, 20, 0, 0])
    mongodb_client.mongo_update_next_subnet_ip = MagicMock()
    mongodb_client.mongo_free_subnet_address_to_cache = MagicMock()
    mongodb_client.mongo_find_job_by_ip = MagicMock(return_value=None)

    file = {
        "RR_ip": "173.30.0.1",
        "app_name": "s1",
        "app_ns": "test",
        "service_name": "s1",
        "service_ns": "test",
    }

    passed = False
    try:
        new_job_rr_address(file)
        passed = True
    except Exception:
        pass

    assert passed is False


def test_new_job_rr_address_fail3():
    mongodb_client.mongo_get_service_address_from_cache = MagicMock(return_value=None)
    mongodb_client.mongo_get_next_service_ip = MagicMock(return_value=[10, 30, 0, 0])
    mongodb_client.mongo_update_next_service_ip = MagicMock()
    mongodb_client.mongo_free_service_address_to_cache = MagicMock()
    mongodb_client.mongo_find_job_by_ip = MagicMock(return_value=None)

    file = {
        "app_name": "s1",
        "app_ns": "test",
        "service_name": "s1",
        "service_ns": "test",
    }

    addr = new_job_rr_address(file)

    assert addr == "10.30.0.0"


def test_instance_ip_comes_from_its_own_range():
    indexes = iter([0, 1, 2, 255, 256, 257])
    mongodb_client.mongo_get_instance_address_from_cache = MagicMock(return_value=None)
    mongodb_client.mongo_take_next_instance_ip_index = MagicMock(side_effect=lambda: next(indexes))
    mongodb_client.mongo_find_job_by_ip = MagicMock(
        side_effect=lambda ip: {"job_name": "taken"} if ip == "10.20.0.2" else None
    )

    # .0 is skipped
    assert new_instance_ip() == "10.20.0.1"
    # 10.20.0.2 belongs to a job already, .255 and .0 are skipped
    assert new_instance_ip() == "10.20.1.1"


def test_instance_ip_range_is_configurable(monkeypatch):
    monkeypatch.setenv("INSTANCE_IP_RANGE", "172.20.0.0/30")
    indexes = iter(range(10))
    mongodb_client.mongo_get_instance_address_from_cache = MagicMock(return_value=None)
    mongodb_client.mongo_take_next_instance_ip_index = MagicMock(side_effect=lambda: next(indexes))
    mongodb_client.mongo_find_job_by_ip = MagicMock(return_value=None)

    assert [new_instance_ip() for _ in range(3)] == ["172.20.0.1", "172.20.0.2", "172.20.0.3"]
    try:
        new_instance_ip()
        assert False, "the range is exhausted"
    except RuntimeError:
        pass


def test_instance_ip_recycle():
    mongodb_client.mongo_free_instance_address_to_cache = MagicMock()
    clear_instance_ip("10.20.3.4")
    mongodb_client.mongo_free_instance_address_to_cache.assert_called_with("10.20.3.4")

    mongodb_client.mongo_get_instance_address_from_cache = MagicMock(return_value="10.20.3.4")
    assert new_instance_ip() == "10.20.3.4"

    try:
        clear_instance_ip("10.30.0.1")
        assert False, "an address outside the instance range was accepted"
    except AssertionError as e:
        assert "accepted" not in str(e)


def _platform_job(rr_ip=None):
    job = {
        "app_name": "s1",
        "app_ns": "test",
        "service_name": "s2",
        "service_ns": "test",
        "visibility": {"inbound": {"scope": "platform"}},
    }
    if rr_ip is not None:
        job["RR_ip"] = rr_ip
    return job


def test_platform_wide_service_is_addressed_in_the_instance_range():
    mongodb_client.mongo_get_instance_address_from_cache = MagicMock(return_value=None)
    mongodb_client.mongo_take_next_instance_ip_index = MagicMock(return_value=5)
    mongodb_client.mongo_find_job_by_ip = MagicMock(return_value=None)

    assert new_job_rr_address(_platform_job()) == "10.20.0.5"
    assert new_job_rr_address(_platform_job("10.21.3.4")) == "10.21.3.4"

    try:
        new_job_rr_address(_platform_job("10.30.3.4"))
        assert False, "a platform-wide service was given a scoped address"
    except Exception as e:
        assert "platform" in str(e)
