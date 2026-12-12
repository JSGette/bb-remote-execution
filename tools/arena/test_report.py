"""Regression tests for the benchmark log verifier. Run with unittest discover."""

import json
import tempfile
import unittest
from pathlib import Path
from unittest.mock import patch

import report


class ReportTest(unittest.TestCase):
    def setUp(self):
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        self.root = Path(tmp.name)
        self.log = self.root / "actions.json"

    def test_concatenated_records(self):
        self.log.write_text(' {"a":1}{"b":"}{"}\n {"c":3}  ')
        self.assertEqual(list(report.spawns(self.log)), [{"a": 1}, {"b": "}{"}, {"c": 3}])
        self.log.write_text('{"a":1}{"b"')
        with self.assertRaises(json.JSONDecodeError):
            list(report.spawns(self.log))

    def test_header_marker_and_test_xml(self):
        def action(mnemonic, path):
            return {
                "mnemonic": mnemonic,
                "runner": "remote",
                "cacheHit": False,
                "exitCode": 0,
                "targetLabel": "//:check",
                "digest": {"hash": mnemonic},
                "metrics": {"executionWallTime": "0.035s"},
                "actualOutputs": [{"path": path, "digest": {"hash": "digest"}}],
            }

        header = action("CppCompile", "header.h.processed")
        test = action("TestRunner", "test.xml")

        def inspect():
            self.log.write_text(json.dumps(header) + json.dumps(test))
            return report.inspect_spawns(self.root, "example")

        with patch.dict(report.WORKLOADS, {"example": ({"header": 1, "test": 1}, {"//:check"}, 1)}):
            _, outputs, phases = inspect()
            self.assertEqual(outputs, {"header.h.processed": "digest"})
            self.assertEqual([p["phase"] for p in phases], ["header", "test"])
            for field, value in (("cacheHit", True), ("runner", "local"), ("exitCode", 1)):
                with (
                    patch.dict(header, {field: value}),
                    self.assertRaisesRegex(ValueError, "spawn"),
                ):
                    inspect()
            test["targetLabel"] = "//:other"
            with self.assertRaisesRegex(ValueError, "test targets"):
                inspect()

    def test_unpaired_arena_is_rejected(self):
        (self.root / "1-arena").mkdir()
        with self.assertRaisesRegex(ValueError, "Missing run"):
            report.main(self.root)

    def test_isolated_round_requires_all_three_modes(self):
        (self.root / "modes").write_text("stock\nsingle\nnative\n")
        (self.root / "1-native").mkdir()
        (self.root / "1-single").mkdir()
        with self.assertRaisesRegex(ValueError, "Missing run .*1-stock"):
            report.main(self.root)
        (self.root / "rounds").write_text("3\n")
        with self.assertRaisesRegex(ValueError, "Missing benchmark round"):
            report.main(self.root)
