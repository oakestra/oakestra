sla_schema = {
    "type": "object",
    "properties": {
        "sla_version": {"type": "string"},
        "customerID": {"type": "string"},  # was integer
        "applications": {
            "type": "array",
            "items": {
                "type": "object",
                "properties": {
                    "applicationID": {"type": "string"},  # was integer
                    "application_name": {"type": "string", "pattern": "^[a-zA-Z0-9]{1,32}$"},
                    "application_namespace": {"type": "string", "pattern": "^[a-zA-Z0-9]{1,32}$"},
                    "application_desc": {"type": "string"},
                    "microservices": {
                        "type": "array",
                        "items": {
                            "type": "object",
                            "properties": {
                                "microserviceID": {
                                    "type": "string",
                                    "maxLength": 0,
                                },  # disabling this for now
                                "microservice_name": {
                                    "type": "string",
                                    "pattern": "^[a-zA-Z0-9]{1,32}$",
                                },
                                "microservice_namespace": {
                                    "type": "string",
                                    "pattern": "^[a-zA-Z0-9]{1,32}$",
                                },
                                "virtualization": {"type": "string"},
                                "volumes": {
                                    "type": "array",
                                    "items": {
                                        "type": "object",
                                        "properties": {
                                            "volume_id": {"type": "string"},
                                            "csi_driver": {"type": "string"},
                                            "mount_path": {"type": "string"},
                                            "config": {"type": "object"},
                                        },
                                        "required": ["volume_id", "csi_driver"],
                                    },
                                },
                                "memory": {"type": "integer"},
                                "vcpus": {"type": "integer"},
                                "vgpus": {"type": "integer", "minimum": 0},
                                "vram": {"type": "number", "minimum": 0},
                                "vtpus": {"type": "integer"},
                                "bandwidth_in": {"type": "integer"},
                                "bandwidth_out": {"type": "integer"},
                                "storage": {"type": "integer"},
                                "code": {"type": "string"},
                                "state": {"type": "string"},
                                "port": {"type": "string"},
                                "one_shot": {"type": "boolean", "default": False},
                                "privileged": {"type": "boolean", "default": False},
                                "cmd": {
                                    "type": "array",
                                    "items": {
                                        "type": "string",
                                    },
                                },
                                "environment": {
                                    "type": "array",
                                    "items": {
                                        "type": "string",
                                    },
                                },
                                "sla_violation_strategy": {"type": "string"},
                                "target_node": {"type": "string"},
                                "addresses": {
                                    "type": "object",
                                    "properties": {
                                        "rr_ip": {"type": "string"},
                                        "rr_ip_v6": {"type": "string"},
                                        "closest_ip": {"type": "string"},
                                        "closest_ip_v6": {"type": "string"},
                                        "instances": {
                                            "type": "array",
                                            "items": {
                                                "type": "object",
                                                "properties": {
                                                    "from": {"type": "string"},
                                                    "to": {"type": "string"},
                                                    "start": {"type": "string"},
                                                },
                                            },
                                        },
                                    },
                                },
                                "visibility": {
                                    "type": "object",
                                    "additionalProperties": False,
                                    "properties": {
                                        "inbound": {
                                            "type": "object",
                                            "additionalProperties": False,
                                            "properties": {
                                                "scope": {
                                                    "enum": ["service", "app", "shared", "platform"]
                                                },
                                                "apps": {
                                                    "type": "array",
                                                    "items": {"type": "string"},
                                                },
                                            },
                                        },
                                        "outbound": {
                                            "type": "object",
                                            "additionalProperties": False,
                                            "properties": {
                                                "scope": {"enum": ["service", "app", "shared"]},
                                                "apps": {
                                                    "type": "array",
                                                    "items": {"type": "string"},
                                                },
                                            },
                                        },
                                    },
                                },
                                "added_files": {
                                    "type": "array",
                                    "items": {
                                        "type": "string",
                                    },
                                },
                                "args": {
                                    "type": "array",
                                    "items": {
                                        "type": "string",
                                    },
                                },
                                "constraints": {
                                    "type": "array",
                                    "items": {
                                        "type": "object",
                                        "properties": {
                                            "type": {"type": "string"},
                                            "area": {"type": "string"},
                                            "cluster": {"type": "string"},
                                            "node": {"type": "string"},
                                            "location": {"type": "string"},
                                            "threshold": {"type": "number"},
                                            "rigidness": {"type": "number"},
                                            "convergence_time": {"type": "integer"},
                                            "needs": {"type": "array", "items": {"type": "string"}},
                                            "allowed": {
                                                "type": "array",
                                                "items": {"type": "string"},
                                            },
                                        },
                                        "required": ["type"],
                                    },
                                },
                                "connectivity": {
                                    "type": "array",
                                    "items": {
                                        "type": "object",
                                        "properties": {
                                            "target_microservice_id": {
                                                "type": "string"
                                            },  # was integer
                                            "con_constraints": {
                                                "type": "array",
                                                "items": {
                                                    "type": "object",
                                                    "properties": {
                                                        "type": {"type": "string"},
                                                        "threshold": {"type": "number"},
                                                        "rigidness": {"type": "number"},
                                                        "convergence_time": {"type": "integer"},
                                                    },
                                                    "required": [
                                                        "type",
                                                        "threshold",
                                                        "rigidness",
                                                        "convergence_time",
                                                    ],
                                                },
                                            },
                                        },
                                        "required": [
                                            "target_microservice_id",
                                            "con_constraints",
                                        ],
                                    },
                                },
                            },
                            "required": [
                                "microservice_name",
                                "microservice_namespace",
                                "virtualization",
                                "code",
                            ],
                        },
                        "exclusiveMinimum": 0,
                    },
                },
                "required": [
                    "application_name",
                    "application_namespace",
                    "microservices",
                ],
            },
        },
        "args": {
            "type": "array",
            "items": {
                "type": "string",
            },
        },
    },
    "required": ["sla_version", "customerID", "applications"],
}

sla_microservice_schema = sla_schema["properties"]["applications"]["items"]["properties"][
    "microservices"
]["items"]
sla_microservices_schema = sla_schema["properties"]["applications"]["items"]["properties"][
    "microservices"
]
