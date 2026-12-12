"""Fail-closed comparisons for a retained-volume release upgrade.

Only the reviewed image/static/backup additions and the explicit tmpfs mode
repair may differ. No project, volume, TLS, identity or network reset is allowed.
"""
import re
from copy import deepcopy


DATABASES = {"main", "ledger", "runtime", "events", "index"}
INDEX_MODE = "index2-to3-offline-migration"
RUNTIME_MODE = "runtime14-to15-offline-migration"


def _mount(service, target):
    matches = [v for v in service.get("volumes", []) if v["target"] == target]
    if len(matches) != 1:
        raise RuntimeError("expected exactly one mount: " + target)
    return matches[0]


def assert_retained_upgrade(before, after, *, core_image, caddy_image, web, backup, root_id,
                            no_create_verified=False, backup_preconfigured=False, config_template_migration=False):
    expected, actual = deepcopy(before), deepcopy(after)
    # Some Compose serializers omit false boolean fields. Only interpret that
    # representation after this engine rejected missing source directories for
    # both original and candidate overlays. Explicit true remains forbidden.
    for config in (expected, actual):
        for name, target in (("gateway", "/srv/lantai-web"), ("core", "/var/lib/lantai-backup")):
            for volume in config["services"][name].get("volumes", []):
                if volume.get("target") == target and volume.get("type") == "bind":
                    options = volume.setdefault("bind", {})
                    if "create_host_path" not in options:
                        if not no_create_verified:
                            raise RuntimeError("missing no-create behavior proof for omitted Compose field")
                        options["create_host_path"] = False
    services = expected["services"]
    for name, image in (("prepare", core_image), ("core", core_image), ("gateway", caddy_image)):
        services[name]["image"] = image
    # Current rc.4 already has a web mount. Replace only its versioned source;
    # its read-only and no-create constraints must survive.
    mount = _mount(services["gateway"], "/srv/lantai-web")
    if mount.get("type") != "bind" or mount.get("read_only") is not True or mount.get("bind", {}).get("create_host_path") is not False:
        raise RuntimeError("baseline static mount is not protected")
    mount["source"] = str(web)
    existing = [v for v in services["core"]["volumes"] if v["target"] == "/var/lib/lantai-backup"]
    backup_mount = {"type": "bind", "source": str(backup), "target": "/var/lib/lantai-backup", "bind": {"create_host_path": False}}
    if backup_preconfigured:
        if existing != [backup_mount] or any(services["core"].get("environment", {}).get(k) != v for k, v in
                {"LANTAI_BACKUP_ROOT": "/var/lib/lantai-backup", "LANTAI_BACKUP_ROOT_ID": root_id}.items()):
            raise RuntimeError("baseline backup configuration does not match verified capture")
    else:
        if existing:
            raise RuntimeError("baseline backup configuration needs explicit review")
        services["core"].setdefault("environment", {}).update(
            LANTAI_BACKUP_ROOT="/var/lib/lantai-backup", LANTAI_BACKUP_ROOT_ID=root_id)
        services["core"]["volumes"].append(backup_mount)
    if config_template_migration:
        mount = _mount(services["core"], "/var/lib/lantai/config.yaml")
        if mount.get("type") != "bind" or mount.get("read_only") is not True:
            raise RuntimeError("legacy config is not a read-only bind")
        if services["core"].get("command") != ["start", "--home", "/var/lib/lantai", "--setup-dir", "/var/lib/lantai-setup"]:
            raise RuntimeError("legacy start command needs explicit review")
        mount["target"] = "/etc/lantai/config.template.yaml"
        services["core"]["command"] += ["--config-template", "/etc/lantai/config.template.yaml"]
    for name in ("core", "gateway"):
        services[name]["tmpfs"] = [value.replace(
            "/tmp:rw,noexec,nosuid,nodev,size=64m", "/tmp:rw,noexec,nosuid,nodev,mode=1777,size=64m")
            for value in services[name].get("tmpfs", [])]
    for config in (expected, actual):
        for service in config["services"].values():
            if "volumes" in service:
                service["volumes"].sort(key=lambda v: v["target"])
    if expected != actual:
        raise RuntimeError("upgrade changed protected project/volume/TLS/environment configuration")


def _version(value):
    return type(value) is int and value > 0


def _matrix_matches(actual, expected):
    return isinstance(actual, dict) and actual == expected and all(_version(v) for v in actual.values())


def schema_versions(report):
    """Read the five rows without silently collapsing duplicates or coercing JSON types."""
    rows = report.get("databases") if isinstance(report, dict) else None
    if not isinstance(rows, list) or len(rows) != len(DATABASES):
        raise RuntimeError("expected five database schema reports")
    versions = {}
    for row in rows:
        name = row.get("database") if isinstance(row, dict) else None
        if (not isinstance(name, str) or name not in DATABASES or name in versions
                or row.get("present", True) is not True or row.get("problems", []) != []
                or not all(_version(row.get(key)) for key in ("applied_version", "latest_version"))):
            raise RuntimeError("invalid database schema report")
        versions[name] = {key: row[key] for key in ("applied_version", "latest_version")}
    if "matrix" in report:
        matrix = report["matrix"]
        if (not isinstance(matrix, dict) or not _version(matrix.get("data_format_version"))
                or matrix["data_format_version"] != 1
                or not _matrix_matches(matrix.get("databases"), {k: v["latest_version"] for k, v in versions.items()})):
            raise RuntimeError("database report conflicts with build matrix")
    return versions


def schema_upgrade_mode(report):
    """Select only validated transitions; a new schema pair needs a new test."""
    versions = schema_versions(report)
    changed = {name: (v["applied_version"], v["latest_version"]) for name, v in versions.items()
               if v["applied_version"] != v["latest_version"]}
    marker = report.get("marker", {})
    if (report.get("initialized", True) is not True or not isinstance(marker, dict)
            or marker.get("migration") is not None or marker.get("restore") is not None):
        raise RuntimeError("instance has an unrelated startup blocker")
    if "marker" in report and (marker.get("state") != "active" or not _version(marker.get("recovery_epoch"))
            or not _version(marker.get("data_format_version")) or marker["data_format_version"] != 1
            or not isinstance(marker.get("instance_id"), str) or not marker["instance_id"]
            or any(row.get("instance_id") != marker["instance_id"] for row in report["databases"])):
        raise RuntimeError("unexpected instance marker or database binding")
    problems = report.get("problems", [])
    if not changed and report.get("compatible") is True and problems == []:
        return "same-schema"
    if (report.get("compatible") is not False or ("problems" in report and
            (not isinstance(problems, list) or len(problems) != 1 or not isinstance(problems[0], dict)
             or problems[0].get("code") != "migration_required"))):
        raise RuntimeError("inconsistent compatibility or unrelated startup blocker")
    if changed == {"runtime": (14, 15)}:
        return RUNTIME_MODE
    if changed == {"index": (2, 3)}:
        return INDEX_MODE
    raise RuntimeError("unsupported schema transition needs explicit verification")


def index_migration_matches(versions, migration):
    if not isinstance(versions, dict) or set(versions) != DATABASES or not isinstance(migration, dict):
        return False
    before, after = {}, {}
    for name, row in versions.items():
        if not isinstance(row, dict):
            return False
        before[name], after[name] = row.get("applied_version"), row.get("latest_version")
        if not _version(before[name]) or not _version(after[name]):
            return False
    return (before["index"] == 2 and after == dict(before, index=3)
            and migration.get("noop") is False and _matrix_matches(migration.get("before"), before)
            and _matrix_matches(migration.get("after"), after)
            and migration.get("applied") == {"index": [3]}
            and type(migration["applied"]["index"][0]) is int)


def _index_evidence(result):
    migration = result.get("migration_report")
    if not index_migration_matches(result.get("schema_versions_before"), migration):
        return False
    backup = result.get("pre_upgrade_backup")
    restored = result.get("independent_restore")
    stats = result.get("index_rebuild")
    if not all(isinstance(item, dict) for item in (backup, restored, stats)):
        return False
    # The common point contains exactly four authoritative stores. Only the
    # old program on a fresh target can prove restoration back to index v2.
    stores = {k: v for k, v in migration["before"].items() if k != "index"}
    return (result.get("pre_upgrade_backup_verified") is True
            and result.get("forward_migration_passed") is True
            and result.get("migration_replay_passed") is True
            and result.get("direct_start_rejected") is True
            and backup.get("state") == "complete"
            and _matrix_matches(backup.get("databases"), stores)
            and all(isinstance(backup.get(k), str) and backup[k] and restored.get(k) == backup[k]
                    for k in ("instance_id", "backup_id", "package_sha256"))
            and re.fullmatch(r"[0-9a-f]{64}", backup["package_sha256"]) is not None
            and _version(backup.get("recovery_epoch")) and _version(restored.get("recovery_epoch"))
            and restored["recovery_epoch"] > backup["recovery_epoch"]
            and _matrix_matches(restored.get("databases"), migration["before"])
            and restored.get("package_only") is True and restored.get("restart_passed") is True
            and stats.get("staged_ready") == 0 and type(stats["staged_ready"]) is int
            and stats.get("ready") == 1 and type(stats["ready"]) is int
            and _version(stats.get("old_generation")) and _version(stats.get("generation"))
            and stats["generation"] == stats["old_generation"] + 1
            and _version(stats.get("hit_position")) and stats["hit_position"] > 512
            and stats.get("candidate_passed") is True and stats.get("write_replay_passed") is True
            and all(_version(stats.get(k)) for k in ("cold_ready_ms", "before_bytes", "after_bytes", "postings"))
            and type(stats.get("growth_bytes")) is int
            and stats["growth_bytes"] == stats["after_bytes"] - stats["before_bytes"])


def upgrade_evidence_passed(result):
    """Neither a schema change nor an unsupported same-volume rollback can be hidden."""
    if not isinstance(result, dict):
        return False
    mode = result.get("upgrade_mode", "same-schema")
    if "schema_versions_before" in result:
        versions = result["schema_versions_before"]
        if not isinstance(versions, dict) or not all(isinstance(v, dict) for v in versions.values()):
            return False
        try:
            observed = schema_upgrade_mode({"compatible": mode == "same-schema",
                                            "databases": [dict(v, database=k) for k, v in versions.items()]})
        except RuntimeError:
            return False
        if observed != mode:
            return False
    if mode == "same-schema":
        if "migration_report" in result or "index_rebuild" in result:
            return False
        return result.get("direct_upgrade_passed") is True and result.get("rollback_passed") is True
    if mode in (RUNTIME_MODE, INDEX_MODE):
        return (result.get("migration_upgrade_passed") is True
                and result.get("independent_restore_passed") is True
                and result.get("direct_upgrade_passed") is False
                and result.get("rollback_passed") is False
                and result.get("same_volume_old_image_rollback_supported") is False
                and (mode != INDEX_MODE or _index_evidence(result)))
    return False
