"""Calls the SDK of fixture-batch-op-api (#819, #820)."""

import json
import os
from urllib import request

from schemas_fixture_batch_op_api_sdk import APIError, ClientConfig, FixtureBatchOpApiSDK, NetworkError

BOARD = "018f0000-0000-7000-8000-00000000000a"
IDS = ["018f0000-0000-7000-8000-000000000001", "018f0000-0000-7000-8000-000000000002"]

url = os.environ["BATCH_OP_URL"]
sdk = FixtureBatchOpApiSDK(ClientConfig(base_url=url, auth_token="a caller's"))

for title in ["whole", "fails", "cut", "dropped", "refused"]:
    said = []
    try:
        for task in sdk.tasks.export_tasks(BOARD, filter={"title": title}, sort="-priority"):
            said.append(task.title)
        said.append(".")
    except APIError as err:
        said.append(err.code if err.status_code == 403 else f"{err.code} {err.status_code} {err.request_id}")
    except NetworkError:
        said.append("cut")
    print(f"{title}: {' '.join(said)}")

had = []
for task in sdk.tasks.export_tasks(BOARD, filter={"title": "left"}, sort="-priority"):
    had.append(task.title)
    if len(had) == 2:
        break
with request.urlopen(f"{url}/left") as response:
    print(f"left: {' '.join(had)}, and the request {response.read().decode()}")

batch = sdk.tasks.batch_update_task({"ids": IDS, "input": {"title": "Renamed"}, "onError": "continue"})
first, second = batch.results
print(f"batch: {'ok' if first.ok else 'refused'} {first.value.title}, {second.problem.code} {second.problem.status:g} {json.dumps(second.problem.detail)}")

try:
    sdk.tasks.batch_update_task({"ids": IDS, "input": {"title": "Renamed"}})
except APIError as err:
    print(f"aborted: {err.code} {json.dumps(err.payload['details'], separators=(',', ':'))}")
