"""The restored target must not shadow its new, local credential configuration."""
from copy import deepcopy
import importlib.util
import json
import subprocess
from pathlib import Path
import sys
import unittest
from unittest.mock import patch

sys.path.insert(0, str(Path(__file__).parents[1]))
import release_index_migration as index

SPEC = importlib.util.spec_from_file_location("release_migration", Path(__file__).parents[1] / "release_migration.py")
migration = importlib.util.module_from_spec(SPEC)
SPEC.loader.exec_module(migration)


class RestoredConfig(unittest.TestCase):
    def test_only_legacy_host_config_bind_is_removed(self):
        source = """services:
  core:
    volumes:
      - original_data:/var/lib/lantai
      - original_keys:/var/lib/lantai-secrets
      - ${LANTAI_CONFIG_FILE:?set the reviewed config.container.yaml}:/var/lib/lantai/config.yaml:ro
"""
        result = migration.restored_compose(source)
        self.assertIn("original_data:/var/lib/lantai", result)
        self.assertIn("original_keys:/var/lib/lantai-secrets", result)
        self.assertNotIn("config.yaml:ro", result)

    def test_unknown_or_duplicate_config_binding_is_rejected(self):
        line = "      - ${LANTAI_CONFIG_FILE:?set reviewed file}:/var/lib/lantai/config.yaml:ro\n"
        for text in ("", line + line, "      - /unknown:/var/lib/lantai/config.yaml:ro\n"):
            with self.subTest(text=text), self.assertRaises(RuntimeError):
                migration.restored_compose(text)


class IndexOfflineWorker(unittest.TestCase):
    def setUp(self):
        self.before = dict(main=8, ledger=13, runtime=15, events=1, index=2)
        self.after = dict(self.before, index=3)
        self.stores = {k: v for k, v in self.before.items() if k != "index"}
        self.source = dict(compatible=False, initialized=True, problems=[{"code": "migration_required"}],
                           marker=dict(instance_id="instance", state="active", recovery_epoch=4, data_format_version=1),
                           matrix=dict(data_format_version=1, databases=self.after),
                           databases=[dict(database=k, present=True, instance_id="instance",
                                           applied_version=v, latest_version=self.after[k]) for k, v in self.before.items()])
        self.final = deepcopy(self.source)
        self.final.update(compatible=True, problems=[])
        self.final["databases"][-1]["applied_version"] = 3
        binding = dict(backup_id="point", instance_id="instance", recovery_epoch=4)
        self.snapshot = dict(binding, state="complete", contract="lantai.backup/v1",
                             matrix=dict(data_format_version=1, databases=self.stores))
        self.package = dict(sha256="b" * 64, manifest=dict(binding, contract="lantai.recovery-package/v1"))
        self.migration = dict(noop=False, applied={"index": [3]}, before=self.before, after=self.after)
        self.replay = dict(noop=True, before=self.after, applied={})
        self.result = {}
        self.calls = []

    def command(self, argv, **kwargs):
        self.calls.append(argv[1:])
        def reply(code, data=None, error=""):
            return subprocess.CompletedProcess(argv, code, "" if data is None else json.dumps(data), error)
        if argv[1] == "serve":
            return reply(1, error="migration_required")
        if argv[1] == "doctor":
            return reply(0, self.final) if "migration_report" in self.result else reply(1, self.source)
        if argv[1] == "backup-verify":
            return reply(0, self.package if argv[-1].endswith("/recovery.lantai") else self.snapshot)
        self.assertEqual(argv[1], "migrate")
        if "-backup" not in argv:
            return reply(3, error="verified complete backup")
        if argv[-1].endswith(".missing"):
            return reply(3, error="lantai migrate: no snapshot")
        self.assertIs(self.result.get("pre_upgrade_backup_verified"), True)
        self.assertEqual(argv[-1], "/private/point")
        return reply(0, self.replay if "migration_report" in self.result else self.migration)

    def run_worker(self):
        with patch.object(subprocess, "run", side_effect=self.command):
            return index.offline_upgrade({}, ["core"], "/data", "/private/point", self.source, "point", self.result,
                                         package_sha256="b" * 64)

    def test_no_successful_migration_before_both_verifiers_and_requires_noop_replay(self):
        point = self.run_worker()
        self.assertEqual([a[0] for a in self.calls], ["serve", "migrate", "migrate", "doctor",
                                                     "backup-verify", "backup-verify", "migrate", "migrate", "doctor"])
        self.assertEqual(point["databases"], self.stores)
        self.assertTrue(self.result["migration_replay_passed"])
        self.assertNotIn("migration_upgrade_passed", self.result)
        self.assertNotIn("independent_restore_passed", self.result)
        self.result.clear()
        self.replay["noop"] = False
        with self.assertRaisesRegex(RuntimeError, "replay"):
            self.run_worker()
        self.assertNotIn("migration_replay_passed", self.result)

    def test_wrong_binding_incomplete_or_mixed_stores_fail_before_migration(self):
        for mutation in (lambda: self.snapshot.update(state="capturing"),
                         lambda: self.snapshot.update(instance_id="foreign"),
                         lambda: self.snapshot["matrix"]["databases"].update(index=2),
                         lambda: self.package.update(sha256="a" * 64),
                         lambda: self.package["manifest"].update(backup_id="another"),
                         lambda: self.package["manifest"].update(recovery_epoch=3),
                         lambda: self.source.update(problems=[{"code": "restore_incomplete"}]),
                         lambda: self.source["databases"][2].update(applied_version=14)):
            with self.subTest(mutation=mutation):
                self.setUp()
                mutation()
                with self.assertRaises(RuntimeError):
                    self.run_worker()
                self.assertFalse(any(a[0] == "migrate" and a[-1] == "/private/point" for a in self.calls))
                self.assertNotIn("pre_upgrade_backup_verified", self.result)

    def test_staging_does_not_mean_candidates_ready(self):
        old = dict(generation=6, high_water=71, ready=None, position=513, size=512)
        staged = dict(old, ready=0, postings=0)
        complete = dict(old, ready=1, generation=7, postings=1000, covered=513)
        self.assertEqual(index.check_rebuild(old, staged, complete, 25)["generation"], 7)
        for altered in (dict(staged, ready=1), dict(staged, postings=1), dict(staged, high_water=70)):
            with self.subTest(altered=altered), self.assertRaises(RuntimeError):
                index.check_staged(old, altered)
        for altered in (dict(complete, ready=0), dict(complete, generation=6), dict(complete, covered=512)):
            with self.subTest(altered=altered), self.assertRaises(RuntimeError):
                index.check_rebuild(old, staged, altered, 25)
