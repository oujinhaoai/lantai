#!/usr/bin/env python3
"""Offline, synthetic source-pair rehearsal. No Docker, artifact qualification or deployment."""
import argparse
import hashlib
import json
import os
from pathlib import Path
import re
import select
import shutil
import signal
import sqlite3
import subprocess
import tarfile
import tempfile
import time
from contextlib import closing

from release_index_migration import (applied, check_doctor, check_rebuild, check_restored,
                                     check_staged, offline_upgrade, projection, require)
from release_upgrade import INDEX_MODE, schema_versions

ROOT = Path(__file__).resolve().parents[1]
BASELINE = "61d22d1dace23940b8d8dac47e012a70d271c3d4"


def build(work, env, export):
    old = export / "baseline"
    old.mkdir()
    # The only source of baseline bytes is this repository's local object store.
    # An absent object is an explicit failure, never a fallback to a newer binary.
    archive = export / "source.tar"
    subprocess.run(["git", "archive", "-o", archive, BASELINE, "go.mod", "go.sum", "cmd",
                    "internal", "plugins", "schemas", "api"], cwd=ROOT, env=env, check=True, timeout=60)
    with tarfile.open(archive) as tar:
        tar.extractall(old, filter="data")
    version = subprocess.check_output(["go", "version"], env=env, text=True).strip()
    require("go1.26.12 " in version, "select the local Go 1.26.12 toolchain")
    print(version, flush=True)
    for src, label in ((old, "old"), (ROOT, "new")):
        subprocess.run(["go", "build", "-buildvcs=false", "-mod=readonly", "-o", work / label,
                        "./cmd/lantai"], cwd=src, env=env, check=True, timeout=300)
        if src == old:
            shutil.copyfile(ROOT / "cmd/lantai/index_upgrade_test.go", src / "cmd/lantai/index_upgrade_test.go")
        subprocess.run(["go", "test", "-c", "-buildvcs=false", "-mod=readonly", "-o", work / (label + ".test"),
                        "./cmd/lantai"], cwd=src, env=env, check=True, timeout=300)


def fixture(work, env, label, directory, phase):
    print("Go fixture:", label, phase, flush=True)
    run = subprocess.run([work / (label + ".test"), "-test.run=^TestIndexUpgradeFixture$", "-test.timeout=8m"],
                         cwd=directory, env=dict(env, LANTAI_TEST_INDEX_PHASE=phase),
                         capture_output=True, text=True, timeout=490)
    if run.returncode or "PASS" not in run.stdout:
        raise RuntimeError("synthetic " + phase + " failed: " + run.stdout[-1500:] + run.stderr[-500:])
    return run.stdout


def cli(env, binary, *args, status=0):
    run = subprocess.run([binary, *args], env=env, capture_output=True, text=True, timeout=360)
    require(run.returncode == status, f"{binary.name} {args[0]} exited {run.returncode}: {run.stderr[:500]}")
    return json.loads(run.stdout)


def ready(env, binary, home, instance, *, pre_bind_only=False, start=False):
    """Measure command launch through its first ready line. No HTTP requests."""
    if pre_bind_only:
        # A distinct negative test. StartHTTP validates the address after
        # checking application readiness, before it tries to open any socket.
        proc = subprocess.run([binary, "serve", "-home", home, "-api-listen", "invalid"],
                              env=env, capture_output=True, text=True, timeout=120)
        require(proc.returncode != 0 and not proc.stdout and "listener requires host:port" in proc.stderr,
                "serve did not reach pre-bind address validation")
        return
    args = [binary, "start" if start else "serve", "-home", home]
    if start:
        args.extend(["-setup-dir", home.parent / "setup"])
    else:
        for flag in ("-api-listen", "-transfer-listen", "-operations-listen"):
            args.extend([flag, "127.0.0.1:0"])
    begin = time.monotonic_ns()
    with subprocess.Popen(args, stdout=subprocess.PIPE, stderr=subprocess.PIPE, env=env) as proc:
        try:
            require(select.select([proc.stdout], [], [], 120)[0], "startup timed out")
            line = proc.stdout.readline()
            elapsed = (time.monotonic_ns() - begin) // 1_000_000
            if not line:
                raise RuntimeError("no readiness: " + proc.stderr.read(500).decode())
            event = json.loads(line)
            require(event["ready"] is True and event["instance_id"] == instance and all(
                event["listeners"][k].startswith("127.0.0.1:") for k in ("api", "transfer", "operations")),
                "unexpected readiness identity or listeners")
        finally:
            if proc.poll() is None:
                proc.send_signal(signal.SIGTERM)
            try:
                proc.communicate(timeout=40)
            except subprocess.TimeoutExpired:
                proc.kill()
                raise
        require(proc.returncode == 0, "unclean shutdown")
    return elapsed


def check_failure(env, new, home, receipt, staged):
    path = home / "db/index.db"
    with closing(sqlite3.connect(path)) as db:
        db.execute("CREATE TRIGGER synthetic_failure BEFORE INSERT ON query_candidate_grams "
                   "BEGIN SELECT RAISE(ABORT, 'synthetic posting failure'); END")
    failed = subprocess.run([new, "serve", "-home", home, "-api-listen", "invalid"],
                            env=env, capture_output=True, text=True, timeout=120)
    require(failed.returncode != 0 and not failed.stdout and "synthetic posting failure" in failed.stderr,
            "posting write failure was not surfaced before HTTP bind")
    after = projection(path, receipt)
    require(all(after[k] == staged[k] for k in staged if k != "size"),
            "failed rebuild advanced generation, postings or high water")
    with closing(sqlite3.connect(path)) as db:
        db.execute("DROP TRIGGER synthetic_failure")


def recover(work, env, old, point, before, pre_bind_only):
    target = work / "independent"
    target.mkdir(mode=0o700)
    home = target / "home"
    copied = target / "point.lantai"
    shutil.copyfile(work / "backup/recovery.lantai", copied)
    copied.chmod(0o600)
    # The expected public identifiers are for assertions only, outside the restore target.
    shutil.copyfile(work / "source/receipt.json", target / "receipt.json")
    (work / "source").rename(work / "source.offline")
    (work / "backup").rename(work / "backup.offline")
    require(not (work / "source").exists() and not (work / "backup").exists() and not home.exists(),
            "recovery target must be new and source and backup roots detached")
    package = cli(env, old, "backup-verify", "-backup", copied)
    require(package["sha256"] == point["package_sha256"], "independent package mismatch")
    marker = cli(env, old, "restore", "-home", home, "-backup", copied, "-minimum-epoch", str(point["recovery_epoch"]))
    latch = marker["restore"]
    pending = cli(env, old, "doctor", "-home", home, "-json", status=1)
    require(marker["instance_id"] == point["instance_id"] and latch["backup_id"] == point["backup_id"]
            and latch["manifest_digest"] == package["manifest"]["manifest_digest"]
            and latch["stage"] == "reconciliation_required" and not pending["compatible"]
            and [p["code"] for p in pending["problems"]] == ["restore_incomplete"],
            "restore must remain closed and bound to the captured point")
    proof = b"Synthetic source stopped. Only replay of a prior write and a rejected conflicting intent after capture. No new deletions or open operations."
    review = {"contract": "lantai.recovery-review/v1", "run_id": latch["run_id"], "backup_id": latch["backup_id"],
              "manifest_digest": latch["manifest_digest"], "recovery_epoch": marker["recovery_epoch"],
              "administrator": json.loads((target / "receipt.json").read_text())["administrator"],
              "revocations_reconciled": True, "deletions_reconciled": True, "open_operations_reconciled": True,
              "evidence_digest": "sha256:" + hashlib.sha256(proof).hexdigest(), "note": "synthetic offline review"}
    (target / "review.txt").write_bytes(proof)
    (target / "review.json").write_text(json.dumps(review))
    fixture(work, env, "old", target, "restored")
    ready(env, old, home, point["instance_id"], pre_bind_only=pre_bind_only)
    restored = cli(env, old, "doctor", "-home", home, "-json")
    check_restored(restored, point, before)
    return {"epoch": restored["marker"]["recovery_epoch"], "databases": applied(restored),
            "package_only": True, "old_program_restart_passed": not pre_bind_only}


def rehearse(work, env, pre_bind_only):
    with tempfile.TemporaryDirectory(prefix=".index-upgrade-", dir=ROOT) as export:
        build(work, env, Path(export))
    old, new = work / "old", work / "new"
    source, backup = work / "source", work / "backup"
    source.mkdir(mode=0o700)
    (source / "setup").mkdir(mode=0o700)
    home = source / "home"
    fixture(work, env, "old", source, "seed")
    receipt = json.loads((source / "receipt.json").read_text())["asset"]
    original = cli(env, old, "doctor", "-home", home, "-json")
    instance = original["marker"]["instance_id"]
    check_doctor(original, "same-schema", instance)
    print("Capture and verify the stopped baseline", flush=True)
    captured = cli(env, old, "backup", "-home", home, "-destination", backup)
    pending = cli(env, new, "doctor", "-home", home, "-json", status=1)
    require(applied(original) == applied(pending), "old matrix changed before upgrade")
    db = home / "db/index.db"
    previous = projection(db, receipt)
    result = {"scope": "synthetic source builds only", "baseline_commit": BASELINE,
              "listener_check": "not run" if pre_bind_only else "loopback",
              "upgrade_mode": INDEX_MODE, "schema_versions_before": schema_versions(pending)}
    point = offline_upgrade(env, [new], str(home), str(backup), pending, captured["backup_id"], result,
                            package_sha256=captured["recovery_package"]["sha256"])
    staged = projection(db, receipt)
    check_staged(previous, staged)
    rejected = cli(env, old, "doctor", "-home", home, "-json", status=1)
    require(not rejected["compatible"] and [p["code"] for p in rejected["problems"]] == ["schema_incompatible"],
            "old doctor did not reject the migrated schema")
    print("Staged with empty postings. Check failure atomicity, then cold startup", flush=True)
    check_failure(env, new, home, receipt, staged)
    if not pre_bind_only:
        elapsed = ready(env, new, home, instance, start=True)
    output = fixture(work, env, "new", source, "upgraded")
    if pre_bind_only:
        elapsed = int(re.search(r"app_ready_ms=(\d+)", output)[1])
    rebuilt = projection(db, receipt)
    stats = check_rebuild(previous, staged, rebuilt, elapsed)
    stats["timing_scope"] = "application.Open to Ready" if pre_bind_only else "start to ready output"
    require(f"candidate_generation={stats['generation']}\n" in output,
            "candidate used a stale generation")
    ready(env, new, home, instance, pre_bind_only=pre_bind_only)
    require(projection(db, receipt)["generation"] == stats["generation"], "restart published a second generation")
    result.update(index_rebuild=stats, failed_rebuild_rolled_back=True, write_replay_and_conflict_passed=True,
                  chinese_candidate_passed=True, same_volume_old_image_rollback_supported=False)
    print("Recover the detached package with the old binary", flush=True)
    result["independent_restore"] = recover(work, env, old, point, applied(original), pre_bind_only)
    result["status"] = "passed"
    print(json.dumps(result, ensure_ascii=False, indent=2))


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--pre-bind-only", action="store_true",
                        help="measure application readiness and check CLI failures without opening any listeners")
    args = parser.parse_args()
    os.umask(0o077)
    env = {k: os.environ[k] for k in ("PATH", "HOME", "GOROOT", "GOCACHE", "GOPATH", "GOMODCACHE", "TMPDIR")
           if k in os.environ}
    env.update(GOTOOLCHAIN="local", GOPROXY="off", GOSUMDB="off", GOWORK="off", GOENV="off",
               GIT_NO_LAZY_FETCH="1", GIT_TERMINAL_PROMPT="0")
    with tempfile.TemporaryDirectory(prefix="lantai-index-upgrade-") as directory:
        work = Path(directory).resolve()
        env.setdefault("GOCACHE", str(work / "cache"))
        rehearse(work, env, args.pre_bind_only)
