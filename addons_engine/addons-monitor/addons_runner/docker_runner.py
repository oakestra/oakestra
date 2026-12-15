import os

import docker
from oakestra_logging import exception_context, get_logger

logger = get_logger(__name__)

ORCHESTRATION_PLANE = os.environ.get("ORCHESTRATION_PLANE") or "root"

# from addons_runner.generic_runner import IRunner


class DockerRunner:
    def __init__(self):
        self._client = docker.from_env()

    def get_networks(self, **kwargs):
        return self._client.networks.list(**kwargs)

    def get_network_by_name(self, network_name):
        # The Docker name filter matches substrings ("oakestra" also matches
        # "oakestra-dashboard-dev_default"), so check for the exact name.
        networks = self.get_networks(names=[network_name])

        return next((network for network in networks if network.name == network_name), None)

    def get_volumes(self):
        return self._client.volumes.list()

    def create_network(self, network_name, **kwargs):
        self._client.networks.create(network_name, **kwargs)

    def create_volume(self, volume_name, **kwargs):
        self._client.volumes.create(volume_name, **kwargs)

    def get_exit_code(self, container):
        return container.attrs["State"]["ExitCode"]

    def get_label(self, container, key):
        return container.labels.get(key)

    def get_containers(self, filters={}):
        return self._client.containers.list(filters=filters, all=True)

    def get_container(self, container_name):
        try:
            return self._client.containers.get(container_name)
        except Exception:
            return None

    def get_container_logs(self, container, tail=100):
        try:
            return container.logs(tail=tail).decode("utf-8")
        except Exception:
            return None

    def stop_container(self, container):
        container.stop()
        container.remove()

    def stop_container_by_id(self, container_id):
        container = self.get_container(container_id)
        if container:
            self.stop_container(container)

    def get_container_networks(self, container):
        networks = container.attrs["NetworkSettings"]["Networks"]
        return list(networks.keys())

    def get_container_ports(self, container):
        return container.attrs["NetworkSettings"]["Ports"]

    def remove_image(self, image_name):
        try:
            self._client.images.remove(image_name)
        except docker.errors.DockerException as exc:
            logger.warning(
                "Failed to remove image",
                event_name="addon.image.remove_failed",
                image=image_name,
                **exception_context(exc),
            )
            return False

        return True

    def run_service(self, service, project_name, aliases=None):
        """Start a container for the service. aliases maps network names to DNS aliases."""
        aliases = aliases or {}
        # labels for basic structuring of the containers
        service["labels"] = service.get("labels", {})
        service["labels"]["com.docker.compose.project"] = project_name
        service["labels"]["com.docker.compose.service"] = service["service_name"]

        # Prefix orchestration plane to deploy same container at root and cluster
        prefix = f"{ORCHESTRATION_PLANE}_"
        service_name = service["service_name"]
        container_name = (
            service_name if service_name.startswith(prefix) else f"{prefix}{service_name}"
        )
        one_network = service["networks"][0]
        first_aliases = aliases.get(one_network)
        # containers.run only accepts one network, so its aliases have to be set at create time.
        # docker-py ignores networking_config unless it is keyed by that same network.
        networking_config = (
            {one_network: self._client.api.create_endpoint_config(aliases=first_aliases)}
            if first_aliases
            else None
        )
        image = service.get("image")

        created_container = self._client.containers.run(
            image,
            name=container_name,
            command=service.get("command", []),
            network=one_network,
            networking_config=networking_config,
            ports=service.get("ports", {}),
            environment=service.get("environment", {}),
            labels=service.get("labels", {}),
            volumes=service.get("volumes", []),
            detach=True,
        )

        # we already connected the first network, lets connect the rest
        for network_name in service["networks"][1:]:
            network = self.get_network_by_name(network_name)
            if not network:
                logger.warning(
                    "Network not found; container will not be attached",
                    event_name="addon.network.missing",
                    network=network_name,
                )
                continue
            network.connect(created_container, aliases=aliases.get(network_name))

        return created_container

    def is_container_running(self, container):
        return container and container.status == "running"

    def is_container_running_image(self, container, image_name):
        return container and image_name in container.image.tags
