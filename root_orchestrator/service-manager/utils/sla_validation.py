import re


# Decorator to check if the sla is valid
def check_valid_sla(func):
    def check_sla(*args, **kwargs):
        if not valid_sla(kwargs.get("deployment_descriptor")):
            return "Invalid deployment scriptor", 400
        return func(*args, **kwargs)

    return check_sla


# Check if the sla is valid for the network component
def valid_sla(sla):
    if sla is None:
        return False
    if not valid_name(sla.get("app_name", "")):
        return False
    if not valid_name(sla.get("app_ns", "")):
        return False
    if not valid_name(sla.get("microservice_name", "")):
        return False
    if not valid_name(sla.get("microservice_namespace", "")):
        return False
    if not valid_visibility(sla.get("visibility")):
        return False
    return True


# Check that the service's visibility, if any, can be enforced by the NetManagers:
# "shared" names the apps it extends to, no other scope takes a list, and
# "platform" only makes sense inbound.
def valid_visibility(visibility):
    if visibility is None:
        return True
    if not isinstance(visibility, dict):
        return False
    for direction, scopes in (
        ("inbound", ("service", "app", "shared", "platform")),
        ("outbound", ("service", "app", "shared")),
    ):
        rule = visibility.get(direction) or {}
        if not isinstance(rule, dict):
            return False
        scope = rule.get("scope") or "app"
        apps = rule.get("apps") or []
        if scope not in scopes:
            return False
        if (scope == "shared") != (len(apps) > 0):
            return False
    return True


# Check if only alphanumeric characters (min 1 max 30) are part of a given name
def valid_name(name):
    return bool(re.match(r"^[a-zA-Z0-9]{1,30}$", name))
