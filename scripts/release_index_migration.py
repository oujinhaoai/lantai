"""Checks shared by the isolated source rehearsal and the packaged index upgrade."""
import base64
import json
import re
import sqlite3
import subprocess
import time
from contextlib import closing

from release_migration import doctor, verify_restored_service, worker
from release_upgrade import INDEX_MODE, assert_retained_upgrade, index_migration_matches, schema_upgrade_mode, schema_versions

TERM = "青瓷飞鸟"
CORPUS_SIZE = 513


def require(ok, message):
    if not ok:
        raise RuntimeError(message)


def applied(report):
    return {name: row["applied_version"] for name, row in schema_versions(report).items()}


def check_doctor(report, mode, instance):
    require(schema_upgrade_mode(report) == mode, "unexpected schema transition")
    require(report.get("initialized") is True and "matrix" in report
            and report.get("marker", {}).get("instance_id") == instance
            and all(row.get("present") is True for row in report["databases"]),
            "doctor identity, format or compatibility matrix mismatch")
    if mode == INDEX_MODE:
        require(len(report.get("problems", [])) == 1 and report["problems"][0]["code"] == "migration_required",
                "expected only migration_required")


def checked_backup(source, backup_id, snapshot, package):
    """Only publish the non-secret binding. The verified package carries recovery material."""
    marker = source["marker"]
    check_doctor(source, INDEX_MODE, marker["instance_id"])
    stores = applied(source)
    del stores["index"]
    manifest = package["manifest"]
    require(snapshot["state"] == "complete" and snapshot["contract"] == "lantai.backup/v1"
            and snapshot["backup_id"] == manifest["backup_id"] == backup_id and backup_id
            and snapshot["instance_id"] == manifest["instance_id"] == marker["instance_id"]
            and snapshot["recovery_epoch"] == manifest["recovery_epoch"] == marker["recovery_epoch"]
            and snapshot["matrix"] == {"data_format_version": 1, "databases": stores}
            and manifest["contract"] == "lantai.recovery-package/v1"
            and re.fullmatch("[0-9a-f]{64}", package["sha256"]),
            "verified snapshot and independent recovery package must match the old source")
    return {"instance_id": marker["instance_id"], "backup_id": backup_id,
            "recovery_epoch": marker["recovery_epoch"], "databases": stores,
            "state": "complete", "package_sha256": package["sha256"]}


def offline_upgrade(env, command, home, backup, source, backup_id, result, *, package_sha256):
    """One stopped core. Use the candidate's verifier and the exact same path for migration."""
    def invoke(*args, failure=None):
        proc = subprocess.run([*command, *args], text=True, capture_output=True, env=env, timeout=180)
        if failure is not None:
            require(proc.returncode == (1 if args[0] == "serve" else 3) and not proc.stdout and failure in proc.stderr,
                    "expected rejection during " + args[0] + " (" + failure + ")")
            return
        require(proc.returncode == 0, "offline " + args[0] + " failed, exit " + str(proc.returncode))
        return json.loads(proc.stdout)

    instance = source["marker"]["instance_id"]
    check_doctor(source, INDEX_MODE, instance)
    # Even an unexpected success must never start a listener on the old volume.
    invoke("serve", "-home", home, "-api-listen", "invalid", failure="migration_required")
    result["direct_start_rejected"] = True
    migrate = ["migrate", "-home", home, "-json"]
    invoke(*migrate, failure="verified complete backup")
    invoke(*migrate, "-backup", backup + ".missing", failure="lantai migrate:")
    pending = subprocess.run([*command, "doctor", "-home", home, "-json"], env=env,
                             text=True, capture_output=True, timeout=60)
    current = json.loads(pending.stdout)
    check_doctor(current, INDEX_MODE, instance)
    require(pending.returncode == 1 and current["marker"] == source["marker"]
            and schema_versions(current) == schema_versions(source), "rejected operation changed source")
    snapshot = invoke("backup-verify", "-backup", backup)
    package = invoke("backup-verify", "-backup", backup + "/recovery.lantai")
    point = checked_backup(current, backup_id, snapshot, package)
    require(point["package_sha256"] == package_sha256, "recovery package changed since capture")
    result.update(pre_upgrade_backup=point, pre_upgrade_backup_verified=True)
    migration = invoke(*migrate, "-backup", backup)
    require(index_migration_matches(schema_versions(current), migration), "migration was not solely index 2 to 3")
    result["migration_report"] = migration
    replay = invoke(*migrate, "-backup", backup)
    require(replay["noop"] is True and replay["before"] == migration["after"] and replay["applied"] == {},
            "offline migration replay changed the result")
    final = invoke("doctor", "-home", home, "-json")
    check_doctor(final, "same-schema", instance)
    require(applied(final) == migration["after"] and final["marker"]["recovery_epoch"] == point["recovery_epoch"],
            "offline migration changed identity or schemas")
    result["migration_replay_passed"] = True
    return point


def projection(path, receipt):
    """Read stopped SQLite files only. Use logical page bytes so WAL placement is irrelevant."""
    with closing(sqlite3.connect(path.resolve().as_uri() + "?mode=ro", uri=True)) as db:
        generation, water = db.execute("SELECT generation, high_water FROM query_state WHERE singleton=1").fetchone()
        size = db.execute("PRAGMA page_count").fetchone()[0] * db.execute("PRAGMA page_size").fetchone()[0]
        project, asset = receipt["project_id"], receipt["asset_id"]
        count, position = db.execute("SELECT count(*), sum(asset_id <= ?) FROM query_assets WHERE project_id=?",
                                     (asset, project)).fetchone()
        require(count == CORPUS_SIZE and position == count and generation > 0 and water > 0 and
                db.execute("SELECT latest_version_id FROM query_assets WHERE project_id=? AND asset_id=?",
                           (project, asset)).fetchone() == (receipt["version_id"],),
                "synthetic target must be the last of 513 published identities")
        ready, postings, covered = None, 0, 0
        if "candidate_grams_ready" in {row[1] for row in db.execute("PRAGMA table_info(query_state)")}:
            ready = db.execute("SELECT candidate_grams_ready FROM query_state WHERE singleton=1").fetchone()[0]
            postings, covered = db.execute("SELECT count(*), count(DISTINCT asset_id) FROM query_candidate_grams "
                                           "WHERE project_id=?", (project,)).fetchone()
        return dict(generation=generation, high_water=water, size=size, position=position,
                    ready=ready, postings=postings, covered=covered)


def check_staged(old, staged):
    require(old["ready"] is None and staged["ready"] == 0 and staged["postings"] == 0
            and all(old[k] == staged[k] for k in ("generation", "high_water", "position")),
            "migration must retain the directory without publishing empty postings")


def check_rebuild(old, staged, rebuilt, cold_ms):
    check_staged(old, staged)
    require(rebuilt["ready"] == 1 and rebuilt["generation"] == old["generation"] + 1
            and rebuilt["high_water"] >= old["high_water"] and rebuilt["covered"] == CORPUS_SIZE,
            "first startup did not publish one complete replacement generation")
    return dict(staged_ready=staged["ready"], ready=rebuilt["ready"],
                old_generation=old["generation"], generation=rebuilt["generation"],
                high_water=rebuilt["high_water"], hit_position=rebuilt["position"],
                cold_ready_ms=cold_ms, before_bytes=old["size"], after_bytes=rebuilt["size"],
                growth_bytes=rebuilt["size"] - old["size"], postings=rebuilt["postings"])


def check_restored(report, point, before):
    check_doctor(report, "same-schema", point["instance_id"])
    require(applied(report) == before and before["index"] == 2
            and report["marker"]["recovery_epoch"] > point["recovery_epoch"],
            "old program did not recover the pre-upgrade matrix on a fresh epoch")


def _seed_tail(source, cli):
    # One original release-sample already exists. Use the baseline's real CLI
    # and separate push states, preserving the original browser sentinel.
    spec = json.loads((source.root / "push.json").read_text())
    path = source.root / "index-push.json"
    deadline = time.monotonic() + 540
    for n in range(2, CORPUS_SIZE + 1):
        require(time.monotonic() < deadline, "synthetic index seed exceeded time budget")
        spec["slug"] = f"index-document-{n:04d}"
        path.write_text(json.dumps(spec))
        receipt = source.cli(cli, "push", "--input", str(path), "--directory", str(source.root / "input"),
                             "--state", str(source.root / f"index-state-{n}.json"))
        require(receipt["version_number"] == 1 and not receipt.get("description_pending"),
                "incomplete synthetic seed commit")
    patch = source.root / "index-title.json"
    patch.write_text(json.dumps({"title": TERM}))
    return receipt, ["metadata", "set", "--asset", receipt["asset_id"], "--input", str(patch),
                     "--if-match", '"1"', "--idempotency-key", "index-title"]


def _search(instance, cli, receipt, *, upgraded):
    page = instance.cli(cli, "search", "candidates", "--project", receipt["project_id"],
                        "--query", TERM, "--mode", "terms", "--limit", "20")
    require(page["method"] == "literal_terms/v1", "unexpected candidate method")
    if not upgraded:
        require(page["items"] == [] and page["complete"] is False and page["truncated"] is True,
                "baseline must exhibit the 512-identity cutoff")
    else:
        require(page["complete"] is True and page["truncated"] is False and len(page["items"]) == 1
                and all(page["items"][0][k] == receipt[k] for k in ("project_id", "asset_id", "version_id"))
                and page["items"][0]["title"] == TERM and page["items"][0]["revision"] == 2,
                "Chinese tail query must return exactly the pinned version and revision")
    return page["state"]["generation"]


def _restore_package(d, restored, source, package, point):
    # Start a new, unclaimed old build with its own configuration and keys.
    # Only the copied package crosses this boundary. No source volume, backup
    # directory, source key mount or config replacement is needed.
    d.run(restored.compose + ["up", "-d"])
    claim = restored.setup_claim()
    mounts = d.inspect(restored.cid())["Mounts"]
    forbidden = {v["Source"] for v in d.inspect(source.cid())["Mounts"] if v["Type"] in ("volume", "bind")}
    d.check("independent recovery does not mount any source or backup path",
            all(v["Source"] not in forbidden for v in mounts if v["Type"] in ("volume", "bind")))
    d.check("restoring the verified pre-upgrade package only",
            0 < package.stat().st_size <= 128 * 1024 * 1024 and d.sha256(package) == point["package_sha256"])

    def request(action, payload=None):
        status, body, _ = restored.request("/setup/recovery/" + action, payload, claim)
        require(status == 200, "isolated recovery " + action + " failed, HTTP " + str(status))
        return json.loads(body)

    require(request("upload", package.read_bytes())["verified"] is True, "old package verification failed")
    uploaded = request("status")["package"]
    require(uploaded["sha256"] == point["package_sha256"] and uploaded["instance_id"] == point["instance_id"]
            and uploaded["backup_id"] == point["backup_id"], "uploaded recovery point mismatch")
    require(request("restore", {"package_sha256": uploaded["sha256"], "confirm_new_target": True})["accepted"] is True,
            "independent recovery not accepted")
    deadline = time.monotonic() + 180
    while time.monotonic() < deadline:
        state = request("status")
        if not state["busy"] and state["phase"] == "administrator":
            break
        require(state["phase"] == "restoring" and not state["error"], "isolated package restore failed")
        time.sleep(0.25)
    else:
        raise RuntimeError("independent recovery timed out")
    d.check("business stays closed until fresh factors and review", restored.request("/api/v1/meta")[0] != 200)
    restored.name = source.name
    enrollment = request("admin", {"name": restored.name, "password": restored.password})
    d.PRIVATE_VALUES.extend([enrollment["totp_secret"], *enrollment["recovery_codes"]])
    restored.factor = base64.b32decode(enrollment["totp_secret"])
    require(request("admin-confirm", {"totp_code": restored.totp(), "recovery_codes_saved": True})["confirmed"] is True,
            "new recovery factor not confirmed")
    review = request("review", {})
    require(review["automatic_checks_passed"] is True and review["unresolved_operations"] == 0
            and review["run_id"] == state["run_id"] and review["package_sha256"] == uploaded["sha256"],
            "recovery review does not cover this point")
    d.check("synthetic source remains stopped for recovery review", not d.inspect(source.cid())["State"]["Running"])
    require(request("complete", {"review_id": review["id"], "known_changes_reviewed": True, "source_offline": True,
                                 "activate": True, "accept_recovery_point": True})["complete"] is True,
            "recovery review incomplete")
    restored.wait("/api/v1/meta", 200)
    restored.ready()
    restored.tls_negative()
    return uploaded


def run_index_migration_recovery(d, source, new, old, web, deployment, old_web, old_deploy,
                                 new_cli, old_cli, work, evidence, instances, no_create_verified, initial):
    result = d.RESULT
    home = "/var/lib/lantai"
    new_image, old_image = new["core_image"]["tag"], old["core_image"]["tag"]
    check_doctor(initial, INDEX_MODE, source.meta["instance_id"])
    result.update(phase="capture index v2 synthetic baseline", direct_upgrade_passed=False,
                  rollback_passed=False, same_volume_old_image_rollback_supported=False)
    mounts = source.mounts()
    config = json.loads(d.run(source.compose + ["config", "--format", "json"]))
    source.enable_backup(old_deploy)
    source.select(old_image)
    d.run(source.compose + ["up", "-d"])
    source.retained(old_cli, old)
    source.ready()
    receipt, patch = _seed_tail(source, old_cli)
    title = source.cli(old_cli, *patch)
    require(title["revision"] == 2 and title["title"] == TERM, "pre-upgrade metadata write failed")
    job = source.backup_smoke(old, timeout_seconds=360)
    capture = source.verified_backup_job
    backup = "/var/lib/lantai-backup/" + job
    require(0 < capture["package"]["size"] <= 128 * 1024 * 1024, "synthetic recovery package exceeds budget")
    package = work / "pre-upgrade.lantai"
    d.run(["docker", "cp", source.cid() + ":" + backup + "/recovery.lantai", str(package)])
    package.chmod(0o600)
    require(d.sha256(package) == capture["package"]["sha256"], "detached package differs from capture")
    # Successful backup synchronizes the old query projection before capture.
    baseline_generation = _search(source, old_cli, receipt, upgraded=False)
    source.stop()
    before, keys = source.snapshot("index-before")
    previous = projection(source.root / "index-before/data/db/index.db", receipt)
    require(baseline_generation == previous["generation"], "old candidate control failed")
    command = worker(source.cid(), new_image)
    status, pending = doctor(d, command)
    require(status == 1 and schema_versions(pending) == schema_versions(initial)
            and pending["marker"] == initial["marker"], "pre-upgrade baseline changed")

    # Keep the original template, volume identifiers, permissions, and TLS.
    source.web = web
    source.change_caddy(new["caddy_image"]["tag"])
    source.select(new_image)
    (source.root / "compose.web.yaml").write_bytes((deployment / "compose.web.yaml").read_bytes())
    source.caddy_file.write_bytes((deployment / "Caddyfile").read_bytes())
    resolved = json.loads(d.run(source.compose + ["config", "--format", "json"]))
    assert_retained_upgrade(config, resolved, core_image=new_image, caddy_image=new["caddy_image"]["tag"],
                            web=web, backup=source.backup_root, root_id=source.backup_root_id,
                            no_create_verified=no_create_verified)
    result["phase"] = "offline index migration with verified pre-upgrade backup"
    point = offline_upgrade(d.ENV, command, home, backup, pending, capture["backup_id"], result,
                            package_sha256=capture["package"]["sha256"])
    after, after_keys = source.snapshot("index-staged")
    require(keys == after_keys and set(before) == set(after)
            and {k for k in before if before[k] != after[k]} == {"db/index.db"},
            "offline migration changed protected schemas or keys")
    staged = projection(source.root / "index-staged/data/db/index.db", receipt)
    check_staged(previous, staged)
    d.check("verified capture and offline migration retained keys and all four authoritative schemas")

    result["phase"] = "first start publishes candidate postings before serving"
    start = time.monotonic_ns()
    d.run(source.compose + ["up", "-d"])
    source.ready()
    elapsed = (time.monotonic_ns() - start) // 1_000_000
    source.retained(new_cli, new)
    generation = _search(source, new_cli, receipt, upgraded=True)
    d.check("Chinese tail hit uses the replacement generation", generation == previous["generation"] + 1)
    d.check("pre-upgrade conditional write replays its original revision", source.cli(new_cli, *patch) == title)
    d.check("same project and data, key and setup mounts", source.mounts() == mounts)
    source.tls_negative()
    source.static(new["web"]["files"])
    source.browser(evidence, "index-upgrade")
    source.reduced_session()
    source.backup_smoke(new, timeout_seconds=360)
    source.stop()
    source.snapshot("index-ready")
    rebuilt = projection(source.root / "index-ready/data/db/index.db", receipt)
    stats = check_rebuild(previous, staged, rebuilt, elapsed)
    stats.update(candidate_passed=True, write_replay_passed=True, timing_scope="compose up to observed business readiness")
    result.update(index_rebuild=stats, forward_migration_passed=True)
    # Only a read-only doctor inspection; never attempt old service on migrated data.
    status, rejected = doctor(d, worker(source.cid(), old_image))
    d.check("old doctor rejects migrated index", status == 1 and rejected["compatible"] is False
            and any(r["database"] == "index" and r["applied_version"] == 3 and r["latest_version"] == 2
                    and r.get("problems") for r in rejected["databases"]))

    result["phase"] = "independent old-image recovery from the pre-migration package"
    restored = d.Instance(work / "restored", old_deploy, old_web, old["caddy_image"]["tag"],
                          (old_deploy / "compose.yaml").read_text(), (old_deploy / "Caddyfile").read_bytes(), old_image)
    restored.compose += ["-f", str(restored.root / "compose.web.yaml")]
    instances.append(restored)
    uploaded = _restore_package(d, restored, source, package, point)
    verify_restored_service(d, source, restored, old_cli, old, mounts["/var/lib/lantai-secrets"]["source"])
    restored.cli(old_cli, "show", "--asset", receipt["asset_id"], "--version", receipt["version_id"], "--view", "full")
    restored_generation = _search(restored, old_cli, receipt, upgraded=False)
    restored.stop()
    status, report = doctor(d, worker(restored.cid(), old_image))
    require(status == 0, "restored old program not compatible")
    check_restored(report, point, applied(initial))
    restored.snapshot("index-recovered")
    recovered = projection(restored.root / "index-recovered/data/db/index.db", receipt)
    require(recovered["ready"] is None and recovered["generation"] == restored_generation,
            "restored baseline must serve its own index v2 generation")
    result.update(migration_upgrade_passed=True, independent_restore_passed=True,
                  original_identity_preserved=True, original_totp_login_passed=True, static_archive_served=True,
                  volumes_preserved=True, backup_smoke_passed=True, bind_no_create_passed=no_create_verified,
                  independent_restore={"instance_id": uploaded["instance_id"], "backup_id": uploaded["backup_id"],
                                       "package_sha256": uploaded["sha256"], "databases": applied(report),
                                       "recovery_epoch": report["marker"]["recovery_epoch"],
                                       "package_only": True, "restart_passed": True},
                  recovery_scope="synthetic package-only recovery to independent volumes with the original image")
