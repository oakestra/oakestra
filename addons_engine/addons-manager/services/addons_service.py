import os
from enum import Enum

import requests
from db import addons_db
from oakestra_logging import get_logger

logger = get_logger(__name__)

MARKETPLACE_ADDR = os.environ.get("MARKETPLACE_ADDR") or "http://localhost:11102"
MARKETPLACE_API = f"{MARKETPLACE_ADDR}/api/v1/marketplace/addons"

# Where this addons manager runs: "root" or "cluster".
ORCHESTRATION_PLANE = os.environ.get("ORCHESTRATION_PLANE") or "root"
# Where an addon may be installed when its definition does not say.
DEFAULT_SCOPE = ["root", "cluster"]


class AddonOutOfScope(Exception):
    """The addon's definition does not allow installing it where this manager runs."""


def addon_scope(marketplace_addon):
    return marketplace_addon.get("scope") or DEFAULT_SCOPE


addons_service = None


# TODO(ME): reuse this enum in addons_monitor
class AddonStatusEnum(Enum):
    INSTALLING = "installing"
    DISABLING = "disabling"

    DISABLED = "disabled"
    FAILED = "failed"
    ACTIVE = "active"
    PARTIALLY_ACTIVE = "partially_active"

    def __str__(self):
        return self.value


def get_addon_in_marketplace(marketplace_id, check_is_verified=True):
    response = requests.get(f"{MARKETPLACE_API}/{marketplace_id}")
    response.raise_for_status()

    marketplace_addon = response.json()
    if check_is_verified and marketplace_addon.get("status") != "approved":
        return None

    return marketplace_addon


def install_addon(addon):
    marketplace_id = addon.get("marketplace_id")
    marketplace_addon = get_addon_in_marketplace(marketplace_id, check_is_verified=False)

    if marketplace_addon is None:
        return None

    services = marketplace_addon.get("services", [])

    if not services:
        logger.error(
            "Addon has no services",
            event_name="addon.install.invalid",
            marketplace_id=marketplace_id,
        )
        return None

    scope = addon_scope(marketplace_addon)
    if ORCHESTRATION_PLANE not in scope:
        raise AddonOutOfScope(
            f"Addon {marketplace_addon.get('name')} cannot be installed at the "
            f"{ORCHESTRATION_PLANE}: its scope is {', '.join(scope)}."
        )

    addon["scope"] = scope
    if marketplace_addon.get("ui"):
        addon["ui"] = marketplace_addon["ui"]
    addon["name"] = marketplace_addon.get("name")
    addon["description"] = marketplace_addon.get("description", "")
    addon["services"] = services
    addon["volumes"] = marketplace_addon.get("volumes", [])
    addon["networks"] = marketplace_addon.get("networks", [])
    addon["status"] = str(AddonStatusEnum.INSTALLING)

    created_addon = addons_db.create_addon(addon)

    return created_addon
