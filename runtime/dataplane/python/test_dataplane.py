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


if __name__ == "__main__":
    unittest.main()
