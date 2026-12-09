import json

from oakestra_logging import get_logger

from .sla_versions import sla_validator_by_version

logger = get_logger(__name__)


class SLAFormatError(BaseException):
    message = "The given SLA was not formatted correctly"


# if the file was sent with curl it is enough to use only file.read
# if it was uploaded with a post request we have to use also json.loads


def parse_sla_json(sla):
    json_data = sla
    if not isinstance(sla, dict):
        json_data = json.loads(sla)
    version = json_data.get("sla_version")
    validator = sla_validator_by_version.get(version)
    if validator is None:
        # don't log the version itself, it's user input
        logger.warning(
            "SLA validation failed",
            event_name="sla.validation.failed",
            validation_result={
                "reason": "Missing sla_version" if version is None else "Unknown sla_version"
            },
        )
        raise SLAFormatError(f"Missing or unknown sla_version: {version}")
    validation_result = validator(json_data)
    if validation_result is None or validation_result is True:
        return json_data
    # the validator already logs this
    raise SLAFormatError(validation_result)
