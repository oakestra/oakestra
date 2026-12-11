import json
import logging
import os
import re
import traceback

import paho.mqtt.client as paho_mqtt
from network.deployment import deployment_address_update, deployment_status_report
from network.tablequery import interests, resolution

mqtt = None
logger = logging.getLogger("cluster_service_manager")


def handle_connect(client, userdata, flags, rc):
    global mqtt
    global app
    logger.info("MQTT - Connected to MQTT Broker")
    mqtt.subscribe(topic="nodes/+/net/#", qos=1)


def handle_mqtt_message(client, userdata, message):
    data = dict(topic=message.topic, payload=message.payload.decode())
    logger.debug("MQTT - Received from worker: ")
    logger.debug(data)

    topic = data["topic"]

    re_job_deployment_topic = re.search("^nodes/.*/net/service/deployed", topic)
    re_job_undeployment_topic = re.search("^nodes/.*/net/service/undeployed", topic)
    re_job_address_topic = re.search("^nodes/.*/net/service/address-changed", topic)
    re_job_tablequery_topic = re.search("^nodes/.*/net/tablequery/request", topic)
    re_job_subnet_topic = re.search("^nodes/.*/net/subnet", topic)
    re_job_interest_remove = re.search("^nodes/.*/net/interest/remove", topic)

    topic_split = topic.split("/")
    client_id = topic_split[1]
    payload = json.loads(data["payload"])

    if re_job_deployment_topic is not None:
        logger.debug("JOB-DEPLOYMENT-UPDATE")
        _deployment_handler(client_id, payload)
    if re_job_undeployment_topic is not None:
        logger.debug("JOB-UNDEPLOYMENT-UPDATE")
        _undeployment_handler(client_id, payload)
    if re_job_address_topic is not None:
        logger.debug("JOB-ADDRESS-UPDATE")
        _address_handler(client_id, payload)
    if re_job_tablequery_topic is not None:
        logger.debug("JOB-TABLEQUERY-REQUEST")
        _tablequery_handler(client_id, payload)
    if re_job_subnet_topic is not None:
        logger.debug("JOB-SUBNET-REQUEST")
        _subnet_handler(client_id, payload)
    if re_job_interest_remove is not None:
        logger.debug("JOB-INTEREST-REMOVE")
        _interest_remove_handler(client_id, payload)


def mqtt_init(flask_app):
    global mqtt
    global app
    app = flask_app

    mqtt = paho_mqtt.Client()
    mqtt.on_connect = handle_connect
    mqtt.on_message = handle_mqtt_message
    mqtt.reconnect_delay_set(min_delay=1, max_delay=120)
    mqtt.max_queued_messages_set(1000)
    if "MQTT_CERT" in os.environ:
        try:
            mqtt.tls_set(
                ca_certs=os.environ.get("MQTT_CERT") + "/ca.crt",
                certfile=os.environ.get("MQTT_CERT") + "/cluster_net.crt",
                keyfile=os.environ.get("MQTT_CERT") + "/cluster_net.key",
                keyfile_password=os.environ.get("CLUSTER_SERVICE_KEYFILE_PASSWORD"),
            )
            logger.info("MQTT - TLS configured")
        except FileNotFoundError as e:
            logger.error("MQTT - Unable to load certificate files")
            logger.error(e)

    mqtt.connect(
        os.environ.get("MQTT_BROKER_URL").strip("[]"),
        int(os.environ.get("MQTT_BROKER_PORT")),
        keepalive=5,
    )
    mqtt.loop_start()


def _deployment_handler(client_id, payload):
    appname = payload.get("appname")
    status = payload.get("status")
    nsIp = payload.get("nsip")
    nsIPv6 = payload.get("nsipv6")
    instance_number = payload.get("instance_number")
    host_ip = payload.get("host_ip")
    host_port = payload.get("host_port")
    try:
        deployment_status_report(
            appname,
            status,
            nsIp,
            nsIPv6,
            client_id,
            instance_number,
            host_ip,
            host_port,
        )
    except Exception as e:
        traceback.print_exc()
        print(e)


def _undeployment_handler(client_id, payload):
    # TODO(GB): handle undeployment notifications
    pass


def _address_handler(client_id, payload):
    appname = payload.get("appname")
    instance_number = payload.get("instance_number")
    host_ip = payload.get("host_ip")
    host_port = payload.get("host_port")
    try:
        deployment_address_update(
            appname,
            client_id,
            instance_number,
            host_ip,
            host_port,
        )
    except Exception as e:
        traceback.print_exc()
        print(e)


def _interest_remove_handler(client_id, payload):
    appname = payload.get("appname")
    interests.remove_interest(appname, client_id)


def _visibility_of(service_name):
    if not service_name:
        return {}
    try:
        return resolution.service_visibility(service_name)
    except Exception as e:
        logger.error(e)
        return {}


def _tablequery_handler(client_id, payload):
    serviceName = payload.get("sname")
    sip = payload.get("sip")

    instances = []
    siplist = []
    query_key = ""

    # resolve the query and register interest
    try:
        if sip is not None and sip != "":
            query_key = str(sip)
            serviceName, instances, siplist = resolution.service_resolution_ip(sip)
        elif serviceName is not None and serviceName != "":
            query_key = str(serviceName)
            instances, siplist = resolution.service_resolution(serviceName)
    except Exception as e:
        logger.error(e)
        instances = []
        siplist = []

    interests.add_interest(serviceName, client_id)
    result = {
        "app_name": serviceName,
        "instance_list": resolution.format_instance_response(instances, siplist),
        "query_key": query_key,
        "visibility": _visibility_of(serviceName),
    }
    logger.debug("Tablequery Result: ", result)
    mqtt_publish_tablequery_result(client_id, result)


# Fixed shared subnet returned to every worker. Must match
# env.DefaultFixedSubnetV4 / DefaultFixedSubnetV6 in net_manager.
FIXED_SUBNET_V4 = "10.18.0.0"
FIXED_SUBNET_V6 = "fc00::"


def _subnet_handler(client_id, payload):
    # DEPRECATED: per-node subnet allocation is retired in favour of a fixed
    # shared subnet. We keep answering the request (staged deprecate -> no-op -> remove) so
    # older NetManagers keep working, but we no longer allocate — we return the constant.
    method = payload.get("METHOD")
    if method == "GET":
        try:
            logger.info(
                "[DEPRECATED] subnet request from %s: returning fixed shared subnet",
                client_id,
            )
            mqtt_publish_subnetwork_result(
                client_id, {"address": FIXED_SUBNET_V4, "addressv6": FIXED_SUBNET_V6}
            )
        except Exception as e:
            logger.error(f"Error in _subnet_handler: {str(e)}")
            logger.debug(e, exc_info=True)
    elif method == "DELETE":
        # remove subnetwork from node
        pass


def mqtt_publish_tablequery_result(client_id, result):
    topic = "nodes/" + client_id + "/net/tablequery/result"
    mqtt.publish(topic, json.dumps(result), qos=1)


def mqtt_publish_subnetwork_result(client_id, result):
    topic = "nodes/" + client_id + "/net/subnetwork/result"
    mqtt.publish(topic, json.dumps(result), qos=1)


def mqtt_notify_service_change(job_name, type=None):
    topic = "jobs/" + job_name + "/updates_available"
    mqtt.publish(topic, json.dumps({"type": type}), qos=1)
