"""Offline release guards and archive integrity; these do not validate Docker."""
import contextlib
import gzip
import importlib.util
import io
import json
import os
from pathlib import Path
import shutil
import subprocess
import sys
import tarfile
import tempfile
import unittest
from unittest.mock import patch

SPEC = importlib.util.spec_from_file_location("build_release", Path(__file__).parents[1] / "build-release.py")
release = importlib.util.module_from_spec(SPEC)
SPEC.loader.exec_module(release)
SHA = "a" * 40


class BuildGuards(unittest.TestCase):
    def setUp(self):
        self.temp = tempfile.TemporaryDirectory()
        self.addCleanup(self.temp.cleanup)
        self.root = Path(self.temp.name)
        self.source = self.root / "source"
        (self.source / "deploy").mkdir(parents=True)
        (self.source / "deploy/Dockerfile").write_text("FROM golang:1.26.12 AS build\nCOPY api ./api\n")
        (self.source / "deploy/Dockerfile.dockerignore").write_text("**\n!api/**\n")
        (self.source / "go.mod").write_text("module example.test/release\ngo 1.26.0\ntoolchain go1.26.12\n")
        for name in ("Caddyfile", "config.container.yaml", "compose.web.yaml", "compose.backup.yaml", "release-install.md", "release-upgrade.md"):
            (self.source / "deploy" / name).write_text("synthetic public deployment template\n")
        (self.source / "docs").mkdir()
        (self.source / "docs/recovery-package.md").write_text("Sensitive recovery package\n")
        (self.source / "api/recovery-control.md").parent.mkdir(exist_ok=True)
        (self.source / "api/recovery-control.md").write_text("Claimed new target recovery\n")
        (self.source / "docs/online-backup.md").write_text("See (contracts/backup-restore.md)\n")
        (self.source / "api").mkdir(exist_ok=True)
        (self.source / "api/backup-management.md").write_text("See (openapi.yaml) and (../docs/online-backup.md)\n")
        (self.source / "deploy/compose.yaml").write_text("services:\n  gateway:\n    image: caddy:2.11.4\n")
        (self.source / "web").mkdir()
        (self.source / "web/package-lock.json").write_text("{}\n")
        self.baseline = self.root / "original-artifacts"
        self.baseline.mkdir()
        (self.baseline / "manifest.json").write_text(json.dumps({"source_commit": "b" * 40}))
        self.out = self.root / "output"
        self.head = SHA
        self.dirty = ""
        self.go = "go version go1.26.12 linux/amd64"
        self.runs = [{"databaseId": 1, "headSha": SHA, "conclusion": "success", "url": "https://example.test/run/1"}]
        self.jobs = [{"name": n, "conclusion": "success"} for n in sorted(release.CI_JOBS)]
        self.calls = []

    def command(self, argv, **kwargs):
        self.calls.append(argv)
        if argv[:3] == ["git", "rev-parse", "HEAD"]:
            return self.head
        if argv[:2] == ["git", "status"]:
            return self.dirty
        if argv[:2] == ["git", "merge-base"]:
            return ""
        if argv[:2] == ["git", "clone"]:
            shutil.copytree(self.source, argv[-1])
            return ""
        if argv[:2] == ["git", "checkout"]:
            return ""
        if argv == ["go", "version"]:
            return self.go
        if argv[:3] == ["gh", "run", "list"]:
            return json.dumps(self.runs)
        if argv[:3] == ["gh", "run", "view"]:
            return json.dumps({"jobs": self.jobs})
        if argv[0] == "docker":
            raise RuntimeError("reached Docker after guards")
        raise AssertionError("unexpected command: " + repr(argv))

    def run_main(self, *extra):
        args = ["build-release.py", "--source", str(self.source), "--commit", SHA,
                "--version", "v0.1.0-rc.1", "--out", str(self.out), "--require-main-ci",
                "--upgrade-from-dir", str(self.baseline), "--upgrade-from-commit", "b" * 40, *extra]
        with patch.object(sys, "argv", args), patch.dict(os.environ, {"GITHUB_REPOSITORY": "example/repo"}), patch.object(release, "command", self.command), patch.object(release, "gzip_command"):
            release.main()

    def assert_blocked(self, message):
        with self.assertRaisesRegex(RuntimeError, message):
            self.run_main()
        self.assertFalse(self.out.exists())
        self.assertFalse(any(x[0] == "docker" for x in self.calls))

    def test_wrong_or_dirty_source_never_reaches_docker(self):
        self.head = "b" * 40
        self.assert_blocked("commit mismatch")
        self.head = SHA
        self.dirty = " M cmd/lantai/main.go"
        self.assert_blocked("modified source")

    def test_api_input_and_go_versions_are_required(self):
        path = self.source / "deploy/Dockerfile.dockerignore"
        path.write_text("**\n")
        self.assert_blocked("API Docker input repair")
        path.write_text("**\n!api/**\n")
        for version in ("1.25.0", "1.26.9"):
            with self.subTest(version=version):
                self.go = f"go version go{version} linux/amd64"
                self.assert_blocked("Go 1.26.12")

    def test_ci_must_match_commit_and_every_job(self):
        for runs in [[], [{**self.runs[0], "headSha": "b" * 40}], [{**self.runs[0], "conclusion": "failure"}]]:
            with self.subTest(runs=runs):
                self.runs = runs
                self.assert_blocked("no successful main CI")
        self.runs = [{"databaseId": 1, "headSha": SHA, "conclusion": "success", "url": "https://example.test/run/1"}]
        original = self.jobs
        for jobs in [original[:-1], [{**x, "conclusion": "skipped" if i == 0 else "success"} for i, x in enumerate(original)], [original[0]] * 10]:
            with self.subTest(jobs=jobs):
                self.jobs = jobs
                self.assert_blocked("all ten main CI")

    def test_invalid_inputs_and_existing_output_preserve_files(self):
        for extra in [["--commit", "$(unsafe)"], ["--version", "v0.1.0;unsafe"], ["--out", str(self.source / "artifacts")]]:
            with self.subTest(extra=extra), contextlib.redirect_stderr(io.StringIO()), self.assertRaises(SystemExit):
                self.run_main(*extra)
        self.out.mkdir()
        marker = self.out / "keep"
        marker.write_text("existing output")
        with contextlib.redirect_stderr(io.StringIO()), self.assertRaises(SystemExit):
            self.run_main()
        self.assertEqual(marker.read_text(), "existing output")
        self.assertEqual(self.calls, [])

    def test_valid_gate_reaches_docker_but_failure_has_no_success_manifest(self):
        with self.assertRaisesRegex(RuntimeError, "reached Docker"):
            self.run_main()
        self.assertFalse((self.out / "deliverables/manifest.json").exists())
        failure = json.loads((self.out / "failure.json").read_text())
        self.assertEqual((failure["status"], failure["commit"]), ("failed", SHA))
        ci_call = next(x for x in self.calls if x[:3] == ["gh", "run", "list"])
        for flag, value in [("--commit", SHA), ("--branch", "main"), ("--event", "push")]:
            self.assertEqual(ci_call[ci_call.index(flag) + 1], value)

    def simulate_build_command(self, argv, **kwargs):
        # Test orchestration/provenance only; no real Go or Docker build occurs.
        self.simulated_calls.append((argv, kwargs))
        if argv == ["node", "--version"]:
            return "v24.14.0"
        if argv == ["npm", "--version"]:
            return "11.9.0"
        if argv[:2] == ["python3", "docs/user-guide/build.py"] or argv[:2] == ["python3", "docs/user-guide/check.py"]:
            return "synthetic help guard passed"
        if argv[0] == "npm":
            if argv[1:3] == ["run", "build"]:
                dist = kwargs["cwd"] / "web/dist"
                (dist / "assets").mkdir(parents=True)
                (dist / "help").mkdir()
                (dist / "index.html").write_text('<script src="/assets/index.js"></script><link href="/assets/index.css">')
                for name in ("index.js", "index.css", "THIRD_PARTY_NOTICES.txt"):
                    (dist / "assets" / name).write_text("synthetic production output")
                for page in release.build_web_bundle.__globals__["HELP_PAGES"]:
                    (dist / "help" / (page + ".html")).write_text('<a href="/">return</a>')
                for name in ("help.css", "help.js", "search-data.js", "icon.svg"):
                    (dist / "help" / name).write_text("synthetic public output")
                if getattr(self, "missing_static", False):
                    (dist / "help/index.html").unlink()
            return "synthetic npm result"
        if argv[0] == "docker":
            if argv[1:3] == ["context", "inspect"]:
                return "unix:///var/run/docker.sock"
            if argv[1:3] == ["image", "inspect"]:
                info = {"Os": "linux", "Architecture": "amd64", "Id": "sha256:" + "c" * 64,
                        "RepoDigests": ["example@sha256:" + "d" * 64], "Config": {}}
                if argv[-1].startswith("lantai:"):
                    info["Config"] = {"User": "65532:65532", "Labels": {"org.opencontainers.image.revision": self.image_revision,
                                      "org.opencontainers.image.version": "v0.1.0-rc.1"}}
                return json.dumps([info])
            if argv[1] == "run":
                if argv[-1] == "--json":
                    return json.dumps({"platform": "linux/amd64", "go_version": "go1.26.12"})
                return "v2.11.4 h1:synthetic"
            if argv[1] == "create":
                return "e" * 64
            if argv[1] == "cp":
                Path(argv[-1]).write_bytes(b"synthetic Caddy")
            return "{}"
        if argv[:2] == ["git", "show"]:
            return "12345"
        if argv[:2] == ["go", "build"]:
            destination = Path(argv[argv.index("-o") + 1])
            env = kwargs["env"]
            platform = env["GOOS"], env["GOARCH"]
            self.binary_platforms[str(destination)] = platform
            destination.write_bytes(("synthetic " + "/".join(platform)).encode())
            return ""
        if argv[:3] == ["go", "version", "-m"]:
            goos, goarch = self.binary_platforms[argv[-1]]
            return (argv[-1] + ": go1.26.12\n\tbuild\tvcs.revision=" + SHA +
                    "\n\tbuild\tvcs.modified=false\n\tbuild\tCGO_ENABLED=0\n\tbuild\tGOOS=" + goos + "\n\tbuild\tGOARCH=" + goarch)
        if argv[:2] == ["go", "test"]:
            return "--- PASS: TestCaddySingleHTTPSGateway (0.01s)\nok"
        if argv[0] == sys.executable and argv[1].endswith("test-compose-first-start.py"):
            evidence = {"status": "passed", "core_image_id": "sha256:" + "c" * 64,
                        "caddy_image_id": "sha256:" + "c" * 64,
                        "snapshots": [{"phase": phase} for phase in (
                            "core-restart-ready", "full-up-1-ready", "full-up-2-ready", "full-up-3-ready")]}
            evidence.update(getattr(self, "lifecycle_override", {}))
            Path(argv[argv.index("--evidence-file") + 1]).write_text(json.dumps(evidence))
            if getattr(self, "lifecycle_failure", False):
                raise subprocess.CalledProcessError(1, argv, stderr="synthetic restart failure")
            return getattr(self, "first_start_output", "\n".join([
                "PASS: running core image sha256:" + "c" * 64,
                "PASS: running Caddy image sha256:" + "c" * 64,
                "PASS: real Compose one-up setup, verified TLS, legacy mount preservation, restart idempotence, and log privacy",
            ]))
        if argv[0] == sys.executable and argv[1].endswith("test-release-delivery.py"):
            out = Path(argv[argv.index("--out") + 1])
            result = {"status": "passed", "source_commit": SHA, "baseline_commit": "b" * 40,
                      "core_image_id": "sha256:" + "c" * 64, "caddy_image_id": "sha256:" + "c" * 64,
                      **{k: True for k in ("fresh_install_passed", "direct_upgrade_passed", "original_identity_preserved",
                                          "original_totp_login_passed", "static_archive_served", "volumes_preserved",
                                          "backup_smoke_passed", "backup_preparation_passed", "bind_no_create_passed", "rollback_passed")}}
            result.update(getattr(self, "delivery_override", {}))
            (out / "delivery-image-smoke.json").write_text(json.dumps(result))
            return "synthetic orchestration only; not a Docker test"
        if argv[0] in self.binary_platforms:
            return json.dumps({"vcs_revision": SHA, "vcs_modified": False,
                               "platform": "linux/amd64", "go_version": "go1.26.12"})
        return self.command(argv, **kwargs)

    def run_simulated_build(self):
        self.binary_platforms = {}
        self.simulated_calls = []
        args = ["build-release.py", "--source", str(self.source), "--commit", SHA,
                "--version", "v0.1.0-rc.1", "--out", str(self.out), "--require-main-ci",
                "--upgrade-from-dir", str(self.baseline), "--upgrade-from-commit", "b" * 40]
        (self.source / "LICENSE").write_text("synthetic license")
        with patch.object(sys, "argv", args), patch.dict(os.environ, {"GITHUB_REPOSITORY": "example/repo"}), patch.object(release, "command", self.simulate_build_command), patch.object(release, "gzip_command", side_effect=lambda argv, path, **kw: path.write_bytes(b"synthetic archive")), contextlib.redirect_stdout(io.StringIO()):
            release.main()

    def test_complete_manifest_binds_all_platforms_and_every_deliverable(self):
        self.image_revision = SHA
        self.run_simulated_build()
        deliver = self.out / "deliverables"
        manifest = json.loads((deliver / "manifest.json").read_text())
        self.assertEqual(manifest["source_commit"], SHA)
        self.assertEqual(manifest["main_ci"]["headSha"], SHA)
        self.assertFalse(manifest["nas_deployed"])
        self.assertEqual(manifest["web"]["source_commit"], SHA)
        self.assertEqual(manifest["deployment"]["source_commit"], SHA)
        self.assertTrue(manifest["deployment"]["web_mount"]["read_only"])
        self.assertFalse(manifest["deployment"]["web_mount"]["create_host_path"])
        self.assertTrue(manifest["delivery_smoke"]["direct_upgrade_passed"])
        self.assertEqual(manifest["first_start_smoke"]["status"], "passed")
        self.assertEqual(manifest["first_start_smoke"]["core_image_id"], manifest["core_image"]["id"])
        self.assertTrue((deliver / "first-start-image-smoke.txt").is_file())
        self.assertEqual({x["platform"] for x in manifest["binaries"]}, {"/".join(x) for x in release.PLATFORMS})
        for item in manifest["files"]:
            self.assertEqual(item["size_bytes"], (deliver / item["name"]).stat().st_size)
            self.assertEqual(item["sha256"], release.digest(deliver / item["name"]))
        checksums = {}
        for line in (deliver / "SHA256SUMS").read_text().splitlines():
            digest, name = line.split("  ", 1)
            checksums[name] = digest
            self.assertEqual(digest, release.digest(deliver / name))
        self.assertEqual(set(checksums), {p.name for p in deliver.iterdir()} - {"SHA256SUMS"})
        frozen = self.out.resolve() / "build-work/source"
        docker_build = next(argv for argv, kw in self.simulated_calls if argv[:2] == ["docker", "build"])
        self.assertEqual(docker_build[-1], str(frozen))
        self.assertTrue(all(kw["cwd"] == frozen for argv, kw in self.simulated_calls if argv[:2] == ["go", "build"]))
        caddy_smoke = next(argv for argv, _ in self.simulated_calls
                           if argv[:2] == ["docker", "run"] and "caddy version" in argv[-1])
        self.assertEqual(caddy_smoke[caddy_smoke.index("--network") + 1], "none")
        self.assertIn("--read-only", caddy_smoke)
        self.assertEqual(caddy_smoke[caddy_smoke.index("--cap-drop") + 1], "ALL")
        self.assertEqual(caddy_smoke[caddy_smoke.index("--cap-add") + 1], "NET_BIND_SERVICE")
        self.assertEqual(caddy_smoke.count("--cap-add"), 1)
        self.assertNotIn("--privileged", caddy_smoke)

    def test_wrong_first_start_image_evidence_prevents_success_manifest(self):
        self.image_revision = SHA
        self.first_start_output = "PASS: real Compose one-up setup, verified TLS, legacy mount preservation, restart idempotence, and log privacy"
        with self.assertRaisesRegex(RuntimeError, "exported image IDs"):
            self.run_simulated_build()
        self.assertFalse((self.out / "deliverables/manifest.json").exists())

    def test_wrong_oci_revision_never_exports_a_release_image(self):
        self.image_revision = "b" * 40
        with self.assertRaisesRegex(RuntimeError, "image source labels mismatch"):
            self.run_simulated_build()
        self.assertFalse((self.out / "deliverables/manifest.json").exists())
        self.assertFalse(list((self.out / "deliverables").glob("*image.tar.gz")))

    def test_restart_failure_retains_lifecycle_without_success_manifest(self):
        self.image_revision = SHA
        self.lifecycle_failure = True
        self.lifecycle_override = {"status": "failed"}
        with self.assertRaises(subprocess.CalledProcessError):
            self.run_simulated_build()
        deliver = self.out / "deliverables"
        self.assertEqual(json.loads((deliver / "first-start-lifecycle.json").read_text())["status"], "failed")
        self.assertFalse((deliver / "manifest.json").exists())
        self.assertFalse((deliver / "SHA256SUMS").exists())

    def test_partial_restart_evidence_prevents_success_manifest(self):
        self.image_revision = SHA
        self.lifecycle_override = {"snapshots": [{"phase": "core-restart-ready"}]}
        with self.assertRaisesRegex(RuntimeError, "lifecycle evidence incomplete"):
            self.run_simulated_build()
        self.assertFalse((self.out / "deliverables/manifest.json").exists())

    def test_missing_backup_or_rollback_evidence_prevents_manifest(self):
        self.image_revision = SHA
        for name in ("backup_smoke_passed", "backup_preparation_passed", "bind_no_create_passed", "rollback_passed"):
            with self.subTest(name=name):
                self.delivery_override = {name: False}
                with self.assertRaisesRegex(RuntimeError, "upgrade or recovery evidence did not pass"):
                    self.run_simulated_build()
                self.assertFalse((self.out / "deliverables/manifest.json").exists())
                shutil.rmtree(self.out)

    def test_index_migration_flags_alone_cannot_qualify_a_release(self):
        self.image_revision = SHA
        self.delivery_override = dict(upgrade_mode="index2-to3-offline-migration", migration_upgrade_passed=True,
                                      independent_restore_passed=True, direct_upgrade_passed=False,
                                      rollback_passed=False, same_volume_old_image_rollback_supported=False)
        with self.assertRaisesRegex(RuntimeError, "upgrade or recovery evidence did not pass"):
            self.run_simulated_build()
        self.assertFalse((self.out / "deliverables/manifest.json").exists())

    def test_missing_help_or_wrong_delivery_evidence_prevents_manifest(self):
        self.image_revision = SHA
        self.missing_static = True
        with self.assertRaisesRegex(RuntimeError, "required help pages missing"):
            self.run_simulated_build()
        self.assertFalse((self.out / "deliverables/manifest.json").exists())
        shutil.rmtree(self.out)
        self.missing_static = False
        self.delivery_override = {"baseline_commit": "d" * 40}
        with self.assertRaisesRegex(RuntimeError, "upgrade or recovery evidence did not pass"):
            self.run_simulated_build()
        self.assertFalse((self.out / "deliverables/manifest.json").exists())


class ArchiveAndImageChecks(unittest.TestCase):
    def test_real_failed_command_preserves_exit_and_stderr(self):
        stderr = io.StringIO()
        with contextlib.redirect_stderr(stderr), self.assertRaises(subprocess.CalledProcessError) as caught:
            release.command([sys.executable, "-c", "import sys;sys.stderr.write('synthetic exec denied\\n');sys.exit(126)"])
        self.assertEqual(caught.exception.returncode, 126)
        self.assertEqual(caught.exception.stderr, "synthetic exec denied\n")
        self.assertEqual(stderr.getvalue(), "synthetic exec denied\n")

    def test_real_isolated_checkout_omits_ignored_private_files(self):
        with tempfile.TemporaryDirectory() as folder:
            root = Path(folder)
            source, dest = root / "source", root / "isolated"
            source.mkdir()
            (source / ".gitignore").write_text("private.txt\n")
            (source / "public.txt").write_text("committed source")
            subprocess.run(["git", "init", "-q", str(source)], check=True)
            subprocess.run(["git", "-C", str(source), "add", "."], check=True)
            subprocess.run(["git", "-C", str(source), "-c", "core.hooksPath=/dev/null", "-c", "user.name=Synthetic test", "-c", "user.email=test@example.invalid", "commit", "--no-gpg-sign", "-qm", "synthetic source"], check=True)
            commit = subprocess.check_output(["git", "-C", str(source), "rev-parse", "HEAD"], text=True).strip()
            (source / "private.txt").write_text("fictional ignored secret")
            self.assertEqual(subprocess.check_output(["git", "-C", str(source), "status", "--porcelain"], text=True), "")
            release.clone_committed_source(source, commit, dest)
            self.assertEqual((dest / "public.txt").read_text(), "committed source")
            self.assertFalse((dest / "private.txt").exists())

    def test_buildinfo_requires_clean_commit_toolchain_and_exact_platform(self):
        good = "binary: go1.26.12\n\tbuild\tvcs.revision=" + SHA + "\n\tbuild\tvcs.modified=false\n\tbuild\tCGO_ENABLED=0\n\tbuild\tGOOS=linux\n\tbuild\tGOARCH=amd64"
        release.check_buildinfo(good, SHA, "linux", "amd64")
        for old, new in [(SHA, "b" * 40), ("modified=false", "modified=true"), ("go1.26.12", "go1.25.0"), ("go1.26.12", "go1.26.9"), ("CGO_ENABLED=0", "CGO_ENABLED=1"), ("GOARCH=amd64", "GOARCH=arm64")]:
            with self.subTest(old=old), self.assertRaises(RuntimeError):
                release.check_buildinfo(good.replace(old, new), SHA, "linux", "amd64")

    def test_wrong_platform_and_ambiguous_inspections_are_rejected(self):
        for values in [[], [{"Os": "linux", "Architecture": "arm64"}], [{"Os": "windows", "Architecture": "amd64"}], [{"Os": "linux", "Architecture": "amd64"}] * 2]:
            with self.subTest(values=values), patch.object(release, "command", return_value=json.dumps(values)), self.assertRaises(RuntimeError):
                release.image_info("synthetic")

    def test_binary_archive_has_exact_bytes_and_stable_permissions(self):
        with tempfile.TemporaryDirectory() as folder:
            root = Path(folder)
            binary, license_file = root / "binary", root / "license"
            binary.write_bytes(b"\x7fELF\x00synthetic binary")
            license_file.write_text("synthetic license\n")
            archives = [root / "a.tar.gz", root / "b.tar.gz"]
            release.write_binary_archive(binary, license_file, archives[0], 12345)
            binary.chmod(0o600)
            license_file.chmod(0o600)
            release.write_binary_archive(binary, license_file, archives[1], 12345)
            self.assertEqual(release.digest(archives[0]), release.digest(archives[1]))
            with tarfile.open(archives[0], "r:gz") as tar:
                self.assertEqual(tar.getnames(), ["lantai", "LICENSE"])
                for name, mode, data in [("lantai", 0o755, binary.read_bytes()), ("LICENSE", 0o644, license_file.read_bytes())]:
                    member = tar.getmember(name)
                    self.assertEqual((member.uid, member.gid, member.mode, member.mtime), (0, 0, mode, 12345))
                    self.assertEqual(tar.extractfile(member).read(), data)

    def test_streamed_archive_preserves_binary_and_reports_command_failure(self):
        with tempfile.TemporaryDirectory() as folder:
            out = Path(folder) / "stream.gz"
            release.gzip_command([sys.executable, "-c", "import sys;sys.stdout.buffer.write(b'\\x00\\xffarchive')"], out)
            self.assertEqual(gzip.decompress(out.read_bytes()), b"\x00\xffarchive")
            with self.assertRaisesRegex(RuntimeError, "archive command failed"):
                release.gzip_command([sys.executable, "-c", "raise SystemExit(3)"], out)


if __name__ == "__main__":
    unittest.main()
