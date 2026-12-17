from marshmallow import Schema, ValidationError, fields, validate, validates_schema

# Where an addon may be installed: at a root orchestrator, at a cluster orchestrator, in
# a p2p network. A definition that does not say is for root and cluster, as every
# definition was before the field existed.
ADDON_SCOPES = ("root", "cluster", "p2p")


class VolumeSchema(Schema):
    name = fields.String(required=True)
    driver = fields.String(default="local")
    driver_opts = fields.Dict(keys=fields.String(), values=fields.String(), default={})
    labels = fields.Dict(keys=fields.String(), values=fields.String(), default={})


class NetworkSchema(Schema):
    name = fields.String(required=True)
    driver = fields.String(default="bridge")
    enable_ipv6 = fields.Boolean(default=False)


class ServiceSchema(Schema):
    service_name = fields.String(required=True)
    image = fields.String(required=True)
    command = fields.String()
    networks = fields.List(fields.String(), default=[])

    # e.g : ['/home/user1/:/mnt/vol2','/var/www:/mnt/vol1']
    volumes = fields.List(fields.String(), default=[])

    # e.g: {'2222:3333'}`` will expose port 2222 inside the container as port 3333 on the host.
    ports = fields.Dict(keys=fields.String(), values=fields.String(), default={})
    environment = fields.Dict(keys=fields.String(), values=fields.String(), default={})
    labels = fields.Dict(keys=fields.String(), values=fields.String(), default={})


class UiSchema(Schema):
    # service_name of the service that serves the addon's dashboard UI
    service = fields.String(required=True)
    # semver range of the dashboard SDK the UI was built against
    sdk = fields.String(required=True)


class MarketplaceAddonSchema(Schema):
    _id = fields.String()
    name = fields.String(required=True)
    description = fields.String()
    services = fields.Nested(ServiceSchema, many=True, required=True)
    status = fields.String(dump_only=True)
    volumes = fields.Nested(VolumeSchema, many=True, default=[])
    networks = fields.Nested(NetworkSchema, many=True, default=[])
    scope = fields.List(
        fields.String(validate=validate.OneOf(ADDON_SCOPES)), validate=validate.Length(min=1)
    )
    ui = fields.Nested(UiSchema)

    @validates_schema
    def ui_service_is_one_of_the_services(self, data, **kwargs):
        ui = data.get("ui")
        names = [service.get("service_name") for service in data.get("services", [])]
        if ui and ui.get("service") not in names:
            raise ValidationError("must be the service_name of one of the services", "ui")


class MarketplaceFilterSchema(Schema):
    name = fields.String()
