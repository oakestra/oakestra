import os
import re
import time
from collections import defaultdict
from enum import Enum

import requests
from addons_runner.runner_types import RunnerTypes, get_runner
from oakestra_logging import exception_context, get_logger

logger = get_logger(__name__)

ADDONS_MANAGER_ADDR = os.environ.get("ADDONS_MANAGER_ADDR") or "http://localhost:11101"
ADDONS_MANAGER_API = f"{ADDONS_MANAGER_ADDR}/api/v1/addons"

MAX_CONTAINER_RETRIES = int(os.environ.get("MAX_CONTAINER_RETRIES", 1))
CONTAINER_POLL_INTERVAL = int(os.environ.get("CONTAINER_POLL_INTERVAL", 30))

DEFAULT_NETWORK = "oakestra"
UI_ALIAS_PREFIX = "addonui-"
UI_ADDON_NAME_PATTERN = re.compile(r"^[a-z0-9-]+$")

ADDONS_ID_LABEL = os.environ.get("ADDONS_ID_LABEL") or "oak.addon.id"
ADDONS_SERVICE_NAME_LABEL = os.environ.get("ADDONS_SERVICE_NAME_LABEL") or "oak.service.name"
ORCHESTRATION_PLANE = os.environ.get("ORCHESTRATION_PLANE") or "root"
DEFAULT_PROJECT_NAME = os.environ.get("DEFAULT_PROJECT_NAME") or "root_orchestrator"


# TODO(ME): DUPLICATED CODE
class AddonStatusEnum(Enum):
    INSTALLING = "installing"
    DISABLING = "disabling"

    DISABLED = "disabled"
    FAILED = "failed"
    ACTIVE = "active"
    PARTIALLY_ACTIVE = "partially_active"

    def __str__(self):
        return self.value


class AddonsMonitor:
    def __init__(self):
        self._running = True

        # TODO(ME): ----> add fail policy for a container failures in an addon, e.g. max retries
        # OR if to stop the addon completely if a single container fails.
        # TODO(ME): structure it by runner_type

        self._retry_counts = defaultdict(lambda: {})
        self._pending_restart = defaultdict(set)
        self._failed_containers = {}

    def get_addon_runner(self, addon):
        runner_type = addon.get("runner", str(RunnerTypes.DOCKER))

        return get_runner(runner_type)

    def get_exit_code(self, container):
        return container.attrs["State"]["ExitCode"]

    def _get_container_name(self, service_name):
        prefix = f"{ORCHESTRATION_PLANE}_"
        return service_name if service_name.startswith(prefix) else f"{prefix}{service_name}"

    def get_addons_from_manager(self, filters={}):
        try:
            response = requests.get(f"{ADDONS_MANAGER_API}", params=filters)
            response.raise_for_status()
        except Exception as exc:
            logger.warning(
                "Failed to retrieve addons from Addons Manager",
                event_name="addons.query.failed",
                **exception_context(exc),
            )
            return []

        return response.json()

    def maybe_create_networks(self, networks, runner_engine):
        network_names = [network.get("name") for network in networks]
        available_networks_names = [network.name for network in runner_engine.get_networks()]

        unavailable_networks = list(set(network_names) - set(available_networks_names))

        for network_name in unavailable_networks:
            network_to_create = next((n for n in networks if n.get("name") == network_name), None)
            network_to_create.pop("name")
            runner_engine.create_network(network_name, **network_to_create)

        # return newly created networks
        return unavailable_networks

    def maybe_create_volumes(self, volumes, runner_engine):
        volume_names = [volume.get("name") for volume in volumes]
        available_volumes_names = [volume.name for volume in runner_engine.get_volumes()]

        unavailable_volumes = list(set(volume_names) - set(available_volumes_names))

        for volume_name in unavailable_volumes:
            volume_to_create = next((v for v in volumes if v.get("name") == volume_name), None)
            volume_to_create.pop("name")
            runner_engine.create_volume(volume_name, **volume_to_create)

        # return newly created volumes
        return unavailable_volumes

    def run_addon(self, addon, done=None, **kwargs):
        runner_engine = self.get_addon_runner(addon)

        all_services = addon.get("services", [])

        networks_to_create = addon.get("networks", [])
        self.maybe_create_networks(networks_to_create, runner_engine)

        volumes_to_create = addon.get("volumes", [])
        self.maybe_create_volumes(volumes_to_create, runner_engine)

        running_services, failed_services = self.run_addon_services(
            str(addon.get("_id")),
            all_services,
            runner_engine,
            ui_service=self._get_ui_service(addon),
        )

        new_status = str(AddonStatusEnum.ACTIVE)
        status_details = {}
        if failed_services:
            logger.error(
                "Failed to run addon services",
                event_name="addon.services.run_failed",
                failed_service_count=len(failed_services),
                failed_services=[service.get("service_name") for service in failed_services],
            )
            if len(failed_services) == len(all_services):
                new_status = str(AddonStatusEnum.FAILED)
            else:
                new_status = str(AddonStatusEnum.PARTIALLY_ACTIVE)
                status_details = {
                    "failed_services": [service.get("service_name") for service in failed_services]
                }

        if done:
            done(new_status, status_details, **kwargs)

        return running_services, failed_services

    def _get_ui_service(self, addon):
        """Return (service_name, alias) for the addon's UI service, or None if it has no UI."""
        ui = addon.get("ui")
        if not ui or not ui.get("service"):
            return None

        # Only the root dashboard loads addon UIs. A cluster monitor on the same host shares the
        # oakestra network, and adding the alias there too would make it ambiguous.
        if ORCHESTRATION_PLANE != "root":
            return None

        name = addon.get("name") or ""
        if not UI_ADDON_NAME_PATTERN.match(name):
            # Still start the container, it just won't be reachable from the dashboard.
            logger.warning(
                "Addon name cannot be used as a UI alias",
                event_name="addon.ui_alias.invalid_name",
                addon_id=addon.get("_id"),
                addon_name=name,
            )
            return None

        return ui["service"], f"{UI_ALIAS_PREFIX}{name}"

    def run_addon_services(self, addon_id, services, runner_engine, ui_service=None):
        """Runs the services of an addon.

        This function checks if the services for the addon are already running. If they are,
        it does nothing.
        If a similar service is running, it stops the existing container, and starts a new one
        with the service configuration.

        Args:
            services (dict):
            Each service configuration is a dictionary that
                includes at least 'service_name' and 'image'.
            project_name (str, optional): The name of the project.
            Defaults to DEFAULT_PROJECT_NAME.
            ui_service (tuple, optional): (service_name, alias) of the addon's UI service. That
            service is attached to DEFAULT_NETWORK under the given alias.

        Returns:
            tuple: A tuple containing two lists:
                - A list of the new containers that were started. Each element is
                a docker.models.containers.Container object.
                - A list of services that failed to start. Each element is a
                service configuration dictionary.
        """
        failed_services = []
        running_services = []

        services_to_stop = []
        services_to_run = []

        for service in services:
            container_name = self._get_container_name(service.get("service_name"))
            similar_container = runner_engine.get_container(container_name)

            if (
                similar_container
                and runner_engine.is_container_running(similar_container)
                and runner_engine.is_container_running_image(
                    similar_container, service.get("image")
                )
            ):
                continue

            if similar_container:
                container_networks = runner_engine.get_container_networks(similar_container)
                container_ports = runner_engine.get_container_ports(similar_container)
                if container_networks:
                    service.get("networks").extend(
                        x for x in container_networks if x not in service.get("networks")
                    )

                # extending the ports of the image, but don't override the configured ones
                service["ports"] = service.get("ports", {})
                for key, value in container_ports.items():
                    if key not in service["ports"]:
                        service["ports"][key] = value

                services_to_stop.append(similar_container)

            services_to_run.append(service)

        for container in services_to_stop:
            runner_engine.stop_container(container)

        for service in services_to_run:
            service["labels"][ADDONS_ID_LABEL] = addon_id
            service["labels"][ADDONS_SERVICE_NAME_LABEL] = service["service_name"]

            service["networks"] = service.get("networks", [])
            if not service["networks"]:
                service["networks"].append(DEFAULT_NETWORK)

            aliases = None
            if ui_service and service["service_name"] == ui_service[0]:
                # The dashboard can only reach the UI over DEFAULT_NETWORK, so attach it there
                # even if the addon brings its own networks.
                if DEFAULT_NETWORK not in service["networks"]:
                    service["networks"].append(DEFAULT_NETWORK)
                aliases = {DEFAULT_NETWORK: [ui_service[1]]}

            try:
                container = runner_engine.run_service(
                    service, DEFAULT_PROJECT_NAME, aliases=aliases
                )
                running_services.append(container)
            except Exception:
                logger.exception(
                    "Failed to run addon container",
                    event_name="addon.container.run_failed",
                    addon_id=addon_id,
                    service_name=service.get("service_name"),
                )
                failed_services.append(service)

        return running_services, failed_services

    def stop_addon_services(self, services, runner_engine):
        for service in services:
            container_name = self._get_container_name(service.get("service_name"))
            container = runner_engine.get_container(container_name)
            if container:
                runner_engine.stop_container(container)

    def stop_addon(self, addon, done=None):
        runner_engine = self.get_addon_runner(addon)

        services = addon.get("services", [])
        self.stop_addon_services(services, runner_engine)

        if done:
            done()

    def update_addon(self, addon_id, data):
        response = requests.patch(f"{ADDONS_MANAGER_API}/{addon_id}", json=data)
        response.raise_for_status()

        return response.json()

    def get_addon_containers(self, addon_id, runner_engine):
        # Scope by addon id label and name prefix
        return runner_engine.get_containers(
            filters={
                "label": [f"{ADDONS_ID_LABEL}={addon_id}"],
                "name": [f"{ORCHESTRATION_PLANE}_"],
            }
        )

    def get_oak_addon_containers(self, runner_engine):
        # Get all addon containers by id label scoped to orchestration plane
        return runner_engine.get_containers(
            filters={
                "label": [ADDONS_ID_LABEL],
                "name": [f"{ORCHESTRATION_PLANE}_"],
            }
        )

    def _handle_failed_container(self, container, addon_id, exit_code):
        curr_retries = self._retry_counts[addon_id].get(container.id, 0)

        if curr_retries >= MAX_CONTAINER_RETRIES:
            logger.error(
                "Addon container exceeded maximum retries",
                event_name="addon.container.retries_exhausted",
                addon_id=addon_id,
                container=container.name,
                retry_count=curr_retries,
            )

            # move to failed, clear counts
            if not self._failed_containers.get(addon_id, None):
                self._failed_containers[addon_id] = set()

            self._failed_containers[addon_id].add(container.id)
            self._retry_counts[addon_id].pop(container.id, None)
            self._pending_restart[addon_id].discard(container.id)
        elif not self._failed_containers.get(addon_id, None):
            new_count = curr_retries + 1
            logger.info(
                "Addon container exited and will be retried",
                event_name="addon.container.retry_scheduled",
                addon_id=addon_id,
                container=container.name,
                exit_code=exit_code,
                retry_count=new_count,
                max_retries=MAX_CONTAINER_RETRIES,
            )
            self._retry_counts[addon_id][container.id] = new_count
            self._pending_restart[addon_id].add(container.id)

    def stop_monitoring(self):
        logger.info("Stopping addon monitoring", event_name="addons.monitor.stopping")
        self._running = False

    def start_monitoring(self):
        logger.info("Starting addon monitoring", event_name="addons.monitor.started")
        self._running = True

        while self._running:
            self.monitor_install_addons()
            self.monitor_disable_addons()
            self.monitor_active_addons()
            self.monitor_deleted_addons()

            # poll every x seconds
            time.sleep(CONTAINER_POLL_INTERVAL)

    def monitor_install_addons(self):
        installing_addons = self.get_addons_from_manager(
            filters={"status": str(AddonStatusEnum.INSTALLING)}
        )
        logger.debug(
            "Found addons waiting for installation",
            event_name="addons.install.pending",
            addon_count=len(installing_addons),
        )

        def handle_installing_complete(addon, status, details={}):
            try:
                self.update_addon(
                    addon.get("_id"),
                    {"status": status, "status_details": details},
                )
            except Exception:
                self.stop_addon(addon)
                logger.exception(
                    "Failed to update addon status",
                    event_name="addon.status.update_failed",
                    addon_id=addon.get("_id"),
                    status=status,
                )

        for addon in installing_addons:
            self.run_addon(
                addon, lambda status, details: handle_installing_complete(addon, status, details)
            )

    def monitor_disable_addons(self):
        disable_addons = self.get_addons_from_manager(
            filters={"status": str(AddonStatusEnum.DISABLING)}
        )
        logger.debug(
            "Found addons waiting to be disabled",
            event_name="addons.disable.pending",
            addon_count=len(disable_addons),
        )

        def handle_disable_complete(addon):
            try:
                self.update_addon(addon.get("_id"), {"status": str(AddonStatusEnum.DISABLED)})
            except Exception:
                logger.exception(
                    "Failed to update addon status",
                    event_name="addon.status.update_failed",
                    addon_id=addon.get("_id"),
                    status=str(AddonStatusEnum.DISABLED),
                )

        for addon in disable_addons:
            self.stop_addon(addon, lambda: handle_disable_complete(addon))

    def monitor_deleted_addons(self):
        """
        In case addons were deleted from database but still running as containers,
        this function will stop those containers.

        This process ensures that addon containers not linked to any active addons are stopped,
        maintaining a synced system.
        """
        active_addons = self.get_addons_from_manager(
            filters={"status": str(AddonStatusEnum.ACTIVE)}
        )

        runners = [runner_type.value for runner_type in RunnerTypes]
        addons_ids = [addon.get("_id") for addon in active_addons]

        for runner in runners:
            runner_engine = get_runner(runner)
            containers = self.get_oak_addon_containers(runner_engine)
            for container in containers:
                addon_container_id = runner_engine.get_label(container, ADDONS_ID_LABEL)
                if addon_container_id not in addons_ids:
                    logger.info(
                        "Cleaning up container not linked to an addon",
                        event_name="addon.container.orphan_removed",
                        container=container.name,
                    )
                    runner_engine.stop_container(container)

    def monitor_active_addons(self):
        running_addons = self.get_addons_from_manager(
            filters={"status": str(AddonStatusEnum.ACTIVE)}
        )
        logger.debug(
            "Found active addons",
            event_name="addons.active.found",
            addon_count=len(running_addons),
        )

        for addon in running_addons:
            addon_id = addon.get("_id")
            runner_engine = self.get_addon_runner(addon)

            # all containers regardless failed or running
            addon_containers = self.get_addon_containers(addon_id, runner_engine)

            # Check if addon has no containers but should have some
            expected_services = addon.get("services", [])
            if len(addon_containers) == 0 and len(expected_services) > 0:
                # All containers are missing - mark as failed immediately
                logger.error(
                    "All expected addon containers are missing",
                    event_name="addon.containers.missing",
                    addon_id=addon_id,
                    expected_container_count=len(expected_services),
                )
                try:
                    self.update_addon(
                        addon_id,
                        {
                            "status": str(AddonStatusEnum.FAILED),
                            "status_details": {
                                "failed_services": [
                                    service.get("service_name") for service in expected_services
                                ]
                            },
                        },
                    )
                except Exception:
                    logger.exception(
                        "Failed to mark addon as failed",
                        event_name="addon.status.update_failed",
                        addon_id=addon_id,
                        status=str(AddonStatusEnum.FAILED),
                    )
                continue

            for container in addon_containers:
                exit_code = self.get_exit_code(container)
                if exit_code != 0:
                    self._handle_failed_container(container, addon_id, exit_code)

            self.process_failed_containers(addon_id, addon_containers, runner_engine)
            self.process_retry_containers(addon_id, runner_engine)

    def process_failed_containers(self, addon_id, containers, runner_engine):
        failed_containers = list(self._failed_containers.get(addon_id, set()))
        # Exit early - nothing to process.
        if not failed_containers:
            return

        logger.info(
            "Reporting addon failure", event_name="addon.failure.reported", addon_id=addon_id
        )
        status = (
            str(AddonStatusEnum.FAILED)
            if len(failed_containers) == len(containers)
            else str(AddonStatusEnum.PARTIALLY_ACTIVE)
        )

        # Extract names of failed containers
        failed_containers_names = [
            container.name for container in containers if container.id in failed_containers
        ]

        failed_container_logs = []
        logs = ""
        for container_id in failed_containers:
            try:
                container = runner_engine.get_container(container_id)
                logs = runner_engine.get_container_logs(container, tail=100)
                failed_container_logs.append(f"Logs for container '{container.name}':\n{logs}")
            except Exception:
                logger.exception(
                    "Failed to get addon container logs",
                    event_name="addon.container.logs_failed",
                    container_id=container_id,
                )

        try:
            self.update_addon(
                addon_id,
                {
                    "status": status,
                    "status_details": {"failed_services": failed_containers_names},
                    "logs": "\n----------------\n".join(failed_container_logs),
                },
            )

            for container_id in failed_containers:
                # cleanup failed containers
                logger.info(
                    "Cleaning up failed addon container",
                    event_name="addon.container.cleanup",
                    container_id=container_id,
                )
                runner_engine.stop_container_by_id(container_id)
            self._failed_containers.pop(addon_id)
        except Exception:
            logger.exception(
                "Failed to update addon status",
                event_name="addon.status.update_failed",
                addon_id=addon_id,
                status=status,
            )

    def process_retry_containers(self, addon_id, runner_engine):
        for container_id in list(self._pending_restart[addon_id]):
            retry_count = self._retry_counts[addon_id].get(container_id, 0)
            container = runner_engine.get_container(container_id)
            # Sanity check
            if not container:
                logger.warning(
                    "Addon container not found; removing it from retry list",
                    event_name="addon.container.retry_missing",
                    container_id=container_id,
                )
                self._pending_restart[addon_id].discard(container_id)
                self._retry_counts[addon_id].pop(container_id, None)
                if not self._failed_containers.get(addon_id):
                    self._failed_containers[addon_id] = set()
                self._failed_containers[addon_id].add(container_id)
                continue

            logger.info(
                "Restarting addon container",
                event_name="addon.container.restarted",
                container=container.name,
                retry_count=retry_count,
            )
            container.restart()
            # Clear the pending flag
            self._pending_restart[addon_id].discard(container_id)


addons_monitor = AddonsMonitor()
