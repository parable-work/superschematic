"""Calls the SDK of fixture-importer-api (#820)."""

import json
import os

from schemas_fixture_importer_api_sdk import APIError, ClientConfig, FilePart, FixtureImporterApiSDK

sdk = FixtureImporterApiSDK(ClientConfig(base_url=os.environ["IMPORTER_URL"], auth_token="a-token"))


def people(name):
    return {"file": FilePart(filename=name, content="Email,name\nann@example.com,Aé\n".encode(), content_type="text/csv")}


def said(run):
    return f"{run.state} {run.file_name}, {run.line_count:g} lines: {run.created:g} {run.updated:g} {run.skipped:g} {run.refused:g}"


run = sdk.contact_imports.start(
    {"file": "people.csv", "columns": {"Email": "handle", "Notes": None}, "existing": "skip", "dryRun": True},
    people("people.csv"),
    idempotency_key="file-7",
)
print(f"started: {said(run)}, ignores {json.dumps(run.ignored_columns)}")
print(f"again: {said(sdk.contact_imports.start({'file': 'people.csv'}, people('people.csv')))}")
try:
    sdk.contact_imports.start({"file": "people.csv"}, people("service.csv"))
except APIError as err:
    print(f"refused: {err.status_code} {err.code}")

run_id = str(run.id)
print(f"read: {said(sdk.contact_imports.get(run_id))}")
line = sdk.contact_imports.list_lines(run_id, filter={"outcome": "refused"}).items[0]
print(f"line: {line.line:g} {line.outcome} {line.status:g} {line.code} {json.dumps(line.errors, separators=(',', ':'))}")
print(f"lines: {', '.join(f'{line.line:g} {line.outcome}' for line in sdk.contact_imports.export_lines(run_id))}")
cancelled = sdk.contact_imports.cancel(run_id)
print(f"cancelled: {cancelled.state}")
