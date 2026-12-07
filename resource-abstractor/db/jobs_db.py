from datetime import datetime, timezone

from bson.objectid import ObjectId

import db.mongodb_client as db


def find_apps(filter={}):
    return db.mongo_apps.find(filter)


def find_app_by_id(app_id, extra_filter={}):
    filter = {**extra_filter, "_id": ObjectId(app_id)}
    app = list(find_apps(filter=filter))

    return app[0] if app else None


def delete_app(app_id):
    filter = {"_id": ObjectId(app_id)}

    return db.mongo_apps.find_one_and_delete(filter)


def update_app(app_id, data, extra_filter=None):
    data.pop("_id", None)

    return db.mongo_apps.find_one_and_update(
        {**(extra_filter or {}), "_id": ObjectId(app_id)},
        {"$set": data},
        return_document=True,
    )


def create_app(app_data):
    inserted = db.mongo_apps.insert_one(app_data)

    return update_app(str(inserted.inserted_id), {"applicationID": str(inserted.inserted_id)})


# Job operations ##############################################################
def find_jobs(filter={}):
    return db.mongo_jobs.find(filter)


def find_job_by_id(job_id, filter={}):
    filter["_id"] = ObjectId(job_id)
    job = list(find_jobs(filter=filter))

    return job[0] if job else None


def find_job_by_name(job_name):
    jobs = list(find_jobs(filter={"job_name": job_name}))

    return jobs[0] if jobs else None


def delete_job(job_id):
    return db.mongo_jobs.find_one_and_delete({"_id": ObjectId(job_id)})


def update_job(job_id, job_data):
    job_data.pop("_id", None)

    return db.mongo_jobs.find_one_and_update(
        {"_id": ObjectId(job_id)}, {"$set": job_data}, return_document=True
    )


def find_job_instance(job_id, instance_number):
    pipeline = [
        {
            "$match": {
                "_id": ObjectId(job_id),
                "instance_list.instance_number": int(instance_number),
            }
        },
        {
            "$set": {
                "instance_list": {
                    "$filter": {
                        "input": "$instance_list",
                        "as": "item",
                        "cond": {"$eq": ["$$item.instance_number", int(instance_number)]},
                    }
                }
            }
        },
    ]

    cursor = db.mongo_jobs.aggregate(pipeline)
    return next(cursor, None)


# Append job_data["instance_list"][-1] to the instance list of the job with id job_id
def append_job_instance(job_id, instance_number, job_data):
    if find_job_instance(job_id, instance_number) is not None:
        return None

    instance_list = job_data.get("instance_list", [])
    if len(instance_list) == 0:
        return None
    instance_info = instance_list[-1]

    return db.mongo_jobs.find_one_and_update(
        {"_id": ObjectId(job_id)},
        {"$push": {"instance_list": instance_info}},
        return_document=True,
    )


# Only the keys present in job_data are written, so a partial payload (for example just a
# worker_id) leaves status, resources and the rest of the instance as they are.
def update_job_instance(job_id, instance_number, job_data):
    job_data.pop("_id", None)

    fields = (
        "cpu_percent",
        "memory_percent",
        "publicip",
        "disk",
        "status",
        "status_detail",
        "logs",
        "host_ip",
        "host_port",
        "last_modified_timestamp",
    )
    to_set = {f"instance_list.$.{key}": job_data[key] for key in fields if key in job_data}
    # A report built before the placement was known carries worker_id null; it must not erase
    # the worker the root already learned from the cluster.
    if job_data.get("worker_id") is not None:
        to_set["instance_list.$.worker_id"] = job_data["worker_id"]

    update = {}
    if to_set:
        update["$set"] = to_set
    current_time = datetime.now(timezone.utc).isoformat()
    history = {
        f"instance_list.$.{name}_history": {
            "$each": [{"value": job_data[f"{name}_percent"], "timestamp": current_time}],
            "$slice": -100,
        }
        for name in ("cpu", "memory")
        if f"{name}_percent" in job_data
    }
    if history:
        update["$push"] = history

    query = {
        "_id": ObjectId(job_id),
        "instance_list": {"$elemMatch": {"instance_number": int(instance_number)}},
    }
    if not update:
        return db.mongo_jobs.find_one(query)
    return db.mongo_jobs.find_one_and_update(query, update)


def create_job(job_data):
    inserted = db.mongo_jobs.insert_one(job_data)

    return db.mongo_jobs.find_one({"_id": inserted.inserted_id})


def delete_job_instance(job_id, instance_id):
    return db.mongo_jobs.find_one_and_update(
        {"_id": ObjectId(job_id)},
        {"$pull": {"instance_list": {"instance_number": int(instance_id)}}},
        return_document=True,
    )
