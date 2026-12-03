"""End-to-end ctypes integration tests for runtime/dataplane/python/dataplane.py."""

from __future__ import annotations

import unittest

from dataplane import DataplaneEngine, DataplaneError


SAMPLE_IR_SCHEMA = {
    "name": "python-bridge-fixture",
    "kind": "DB",
    "enums": {
        "Severity": {
            "name": "Severity",
            "values": [
                {"name": "Info", "serializedAs": "info"},
                {"name": "Error", "serializedAs": "error"},
            ],
        }
    },
    "types": {
        "Actor": {
            "name": "Actor",
            "role": "EmbeddedStruct",
            "fields": [
                {"name": "id", "typeRef": {"name": "string"}, "required": True},
                {"name": "email", "typeRef": {"name": "Contact.Email"}},
            ],
        },
        "AuditEvent": {
            "name": "AuditEvent",
            "role": "DBTable",
            "fields": [
                {"name": "id", "typeRef": {"name": "Identity.UUID"}, "required": True},
                {"name": "severity", "typeRef": {"name": "Severity"}, "required": True},
                {"name": "latencyMs", "typeRef": {"name": "Generic.Int64"}, "validateMin": 0},
                {"name": "actor", "typeRef": {"name": "Actor"}},
            ],
        },
    },
}

SAMPLE_ARROW_PROJECTION = {
    "fields": [
        {
            "name": "slot_key",
            "data_type": "Utf8",
            "nullable": False,
            "dict_id": 0,
            "dict_is_ordered": False,
            "metadata": {
                "superschematic.scalar.canonical_name": "Identity.UUID",
                "superschematic.scalar.primitive": "String",
            },
        },
        {
            "name": "amount_cents",
            "data_type": "Int64",
            "nullable": True,
            "dict_id": 0,
            "dict_is_ordered": False,
            "metadata": {},
        },
    ],
    "metadata": {
        "superschematic.projection.type": "Preference",
    },
}


class DataplaneBridgeTest(unittest.TestCase):
    def test_ir_compile_dispatch_and_nested_validation(self) -> None:
        with DataplaneEngine() as engine:
            with engine.compile_ir_json(SAMPLE_IR_SCHEMA, "AuditEvent") as compiled:
                self.assertEqual(compiled.field_count, 4)
                self.assertEqual(compiled.nested_dispatch_count, 1)
                self.assertEqual(compiled.dispatch_field("id"), 0)
                self.assertEqual(compiled.dispatch_field("severity"), 1)
                self.assertEqual(compiled.dispatch_field("latencyMs"), 2)
                self.assertEqual(compiled.dispatch_field("actor"), 3)
                self.assertIsNone(compiled.dispatch_field("unknownField"))

                valid_row = (
                    '{"id":"550e8400-e29b-41d4-a716-446655440001",'
                    '"severity":"info","latencyMs":42,'
                    '"actor":{"id":"u1","email":"alice@example.com"}}'
                )
                self.assertEqual(compiled.validate_json(valid_row), {})

                invalid_row = (
                    '{"id":"not-a-uuid","severity":"bogus","latencyMs":-5,'
                    '"actor":{"email":"bad-email"},"extra":true}'
                )
                errs = compiled.validate_json(invalid_row, refuse_unknown=True)
                self.assertEqual(errs["id"][0]["validator"], "pattern")
                self.assertEqual(errs["severity"][0]["validator"], "enum")
                self.assertEqual(errs["latencyMs"][0]["validator"], "min")
                self.assertEqual(errs["actor.id"][0]["validator"], "required")
                self.assertEqual(errs["actor.email"][0]["validator"], "format")
                self.assertEqual(errs["extra"][0]["validator"], "unknown")

                with self.assertRaises(DataplaneError):
                    compiled.validate_json("{malformed")

    def test_jsonl_batch_and_arrow_projection(self) -> None:
        with DataplaneEngine() as engine:
            with engine.compile_arrow_json(SAMPLE_ARROW_PROJECTION) as compiled:
                self.assertEqual(compiled.field_count, 2)
                self.assertEqual(compiled.dispatch_field("slot_key"), 0)
                self.assertEqual(compiled.dispatch_field("amount_cents"), 1)

                jsonl = (
                    '{"slot_key":"550e8400-e29b-41d4-a716-446655440000","amount_cents":100}\n'
                    '{"slot_key":"bad-uuid","amount_cents":200}\n'
                    '{"slot_key":"550e8400-e29b-41d4-a716-446655440002"}\n'
                )
                summary = compiled.validate_jsonl_batch(jsonl)
                self.assertEqual(summary["totalRows"], 3)
                self.assertEqual(summary["validRows"], 2)
                self.assertEqual(summary["invalidRows"], 1)
                self.assertEqual(len(summary["errors"]), 1)
                self.assertEqual(summary["errors"][0]["row"], 1)
                self.assertEqual(
                    summary["errors"][0]["errors"]["slot_key"][0]["validator"],
                    "pattern",
                )

    def test_arrow_c_data_interface_and_compiled_filter(self) -> None:
        with DataplaneEngine() as engine:
            with engine.compile_ir_json(SAMPLE_IR_SCHEMA, "AuditEvent") as compiled:
                jsonl = (
                    '{"id":"550e8400-e29b-41d4-a716-446655440001","severity":"info","latencyMs":10,"actor":{"id":"u1"}}\n'
                    '{"id":"550e8400-e29b-41d4-a716-446655440002","severity":"error","latencyMs":250,"actor":{"id":"u2"}}\n'
                    '{"id":"550e8400-e29b-41d4-a716-446655440003","severity":"error","latencyMs":null}\n'
                )
                batch, errs = compiled.decode_jsonl_to_arrow(jsonl, validate=True)
                with batch:
                    self.assertEqual(errs, [])
                    self.assertEqual(batch.num_rows, 3)
                    self.assertEqual(batch.num_columns, 4)
                    self.assertEqual(
                        batch.column_names, ["id", "severity", "latencyMs", "actor"]
                    )
                    self.assertEqual(batch.column_formats, ["u", "u", "l", "+s"])
                    self.assertEqual(
                        batch.column_utf8(1), ["info", "error", "error"]
                    )
                    self.assertEqual(batch.column_int64(2), [10, 250, None])

                flt_expr = {
                    "allOf": [
                        {
                            "cmpStr": {
                                "field": "severity",
                                "op": "eq",
                                "value": "error",
                            }
                        },
                        {
                            "cmpI64": {
                                "field": "latencyMs",
                                "op": "gte",
                                "value": 100,
                            }
                        },
                    ]
                }
                with engine.compile_filter(compiled, flt_expr) as flt:
                    self.assertEqual(
                        flt.eval_jsonl(compiled, jsonl), [False, True, False]
                    )
                    filtered_batch, matched, total = (
                        compiled.decode_and_filter_jsonl_to_arrow(flt, jsonl)
                    )
                    with filtered_batch:
                        self.assertEqual(matched, 1)
                        self.assertEqual(total, 3)
                        self.assertEqual(filtered_batch.num_rows, 1)
                        self.assertEqual(
                            filtered_batch.column_utf8(0),
                            ["550e8400-e29b-41d4-a716-446655440002"],
                        )
                        self.assertEqual(filtered_batch.column_int64(2), [250])

    def test_exploded_child_table_pipeline_over_arrow_c_ffi(self) -> None:
        schema = {
            "name": "explode-py",
            "kind": "DB",
            "types": {
                "Target": {
                    "name": "Target",
                    "role": "EmbeddedStruct",
                    "fields": [
                        {"name": "kind", "typeRef": {"name": "string"}, "required": True},
                        {"name": "code", "typeRef": {"name": "Generic.Int64"}},
                    ],
                },
                "Event": {
                    "name": "Event",
                    "role": "DBTable",
                    "fields": [
                        {"name": "id", "typeRef": {"name": "string"}, "required": True},
                        {"name": "targets", "typeRef": {"name": "Target", "isArray": True}},
                        {"name": "tags", "typeRef": {"name": "string", "isArray": True}},
                    ],
                },
            },
        }
        specs = [
            {
                "fieldName": "targets",
                "tableName": "events__targets",
                "parentKeyField": "id",
                "parentKeyColumn": "event_id",
                "dropFromParent": True,
            },
            {
                "fieldName": "tags",
                "tableName": "events__tags",
                "parentKeyField": "id",
                "parentKeyColumn": "event_id",
                "scalarValueColumn": "tag",
                "dropFromParent": True,
            },
        ]
        jsonl = (
            '{"id":"e1","targets":[{"kind":"user","code":200},{"kind":"role","code":201}],"tags":["a","b"]}\n'
            '{"targets":[{"kind":"api","code":500}],"id":"e2","tags":[]}\n'
        )
        with DataplaneEngine() as engine:
            with engine.compile_exploded_pipeline_ir(schema, "Event", specs) as pipe:
                with pipe.decode_jsonl(jsonl) as batch_set:
                    info = batch_set.info()
                    self.assertEqual(info["parentRows"], 2)
                    self.assertEqual(info["children"]["events__targets"], 3)
                    self.assertEqual(info["children"]["events__tags"], 2)
                    self.assertEqual(info["errors"], [])

                    with batch_set.export_parent_arrow() as parent:
                        self.assertEqual(parent.column_names, ["id"])
                        self.assertEqual(parent.column_utf8(0), ["e1", "e2"])

                    with batch_set.export_child_arrow("events__targets") as targets:
                        self.assertEqual(
                            targets.column_names, ["event_id", "_index", "kind", "code"]
                        )
                        self.assertEqual(targets.column_utf8(0), ["e1", "e1", "e2"])
                        self.assertEqual(targets.column_int64(1), [0, 1, 0])
                        self.assertEqual(targets.column_utf8(2), ["user", "role", "api"])
                        self.assertEqual(targets.column_int64(3), [200, 201, 500])

                    with batch_set.export_child_arrow("events__tags") as tags:
                        self.assertEqual(tags.column_names, ["event_id", "_index", "tag"])
                        self.assertEqual(tags.column_utf8(0), ["e1", "e1"])
                        self.assertEqual(tags.column_utf8(2), ["a", "b"])


if __name__ == "__main__":
    unittest.main()
