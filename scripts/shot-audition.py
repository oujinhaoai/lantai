#!/usr/bin/env python3
"""One synthetic shot. Run exclusively against an isolated loopback project."""
import argparse
import hashlib
import io
import json
import os
from pathlib import Path
import re
import struct
import subprocess
import sys
from urllib.parse import urlsplit
import wave
import zlib


class Stop(Exception):
    pass


def require(ok, message):
    if not ok:
        raise Stop(message)


def encode(value):
    return json.dumps(value, sort_keys=True, indent=2).encode() + b"\n"


def write(path, data):
    with path.open("xb") as stream:
        stream.write(data if isinstance(data, bytes) else encode(data))
    return path


def tone(hz):
    buf = io.BytesIO()
    with wave.open(buf, "wb") as audio:
        audio.setparams((1, 2, 8000, 0, "NONE", ""))
        audio.writeframes(b"".join(struct.pack("<h", 3000 if i * hz % 8000 < 4000 else -3000)
                                   for i in range(8000)))
    return buf.getvalue()


def frame():
    def chunk(key, data):
        return struct.pack(">I", len(data)) + key + data + struct.pack(">I", zlib.crc32(key + data))
    return (b"\x89PNG\r\n\x1a\n" + chunk(b"IHDR", struct.pack(">IIBBBBB", 32, 18, 8, 2, 0, 0, 0))
            + chunk(b"IDAT", zlib.compress((b"\0" + b"\x18\x57\x70" * 32) * 18)) + chunk(b"IEND", b""))


def entry(dest, ref):
    return {"destination": dest, "asset_id": ref["asset_id"], "version_id": ref["version_id"]}


def workset(refs):
    return {"schema": "lantai.client-workset/v1",
            "entries": [entry(dest, ref) for dest, ref in refs.items()]}


def recipe(inputs):
    return {"tool": "synthetic-shot/v1", "mode": "test_only", "purpose": "production",
            "sample_rate_hz": 8000, "channels": 1, "duration_ms": 1000, "inputs": inputs}


def create(cli, args, root):
    require(args.project and args.select, "需要明确指定 --project 和 --select A、B 或 C")
    instance = cli("meta")["instance_id"]

    def push(name, kind, path, data, uses=()):
        source = root / name
        source.mkdir()
        write(source / path, data)
        content = {"asset_type": kind, "files": [{"path": path, "role": "primary"}],
                   "uses": [dict(asset_id=r["asset_id"], version_id=r["version_id"], relation="uses")
                            for r in uses],
                   "rights": {"usage": "production", "license": "CC0-1.0", "noai": False,
                              "redistribute_raw": True, "sensitivity": "normal"}}
        request = write(root / (name + ".json"), {"project_id": args.project,
                        "slug": "synthetic-shot/" + name, "content": content})
        result = cli("push", "--input", request, "--directory", source, "--state", root / (name + ".state"))
        return {"instance_id": instance, "asset_id": result["asset_id"], "version_id": result["version_id"],
                "path": path, "sha256": hashlib.sha256(data).hexdigest()}

    candidates = {k: push("tone-" + k.lower(), "audio", "tone.wav", tone(hz))
                  for k, hz in zip("ABC", (220, 440, 660))}
    inputs = {"audio": candidates[args.select], "image": push("frame", "image", "frame.png", frame()),
              "script": push("script", "doc", "script.txt", b"One blue frame and a one-second test tone.\n")}
    chosen = push("recipe", "config", "recipe.json", encode(recipe(inputs)), inputs.values())
    shot = {"episode_id": "episode-01", "shot_id": "shot-01", "order": 1, "auditions": candidates,
            "selected_audition": inputs["audio"], "selected_recipe": chosen,
            "workset": workset(dict(inputs, recipe=chosen))}
    fixed = push("shot", "config", "shot.json", encode(shot), [chosen, *inputs.values()])
    selection = {"project_id": args.project, "shot": fixed, "choice": args.select,
                 "selected_recipe": chosen, "inputs": inputs, "purpose": "production"}
    write(root / "selection.json", selection)
    return selection


def reopen(cli, args, root):
    selected = json.loads(args.selection.read_bytes())
    require(selected["purpose"] == "production", "用途不符，必须重新核对 production 权利")
    instance = cli("meta")["instance_id"]

    def validate(ref, path, kind):
        require(ref["instance_id"] == instance and ref["path"] == path and
                all(re.fullmatch("[0-9A-HJKMNP-TV-Z]{26}", ref[key]) for key in ("asset_id", "version_id")),
                "实例、路径或固定版本不符")
        version = cli("show", "--asset", ref["asset_id"], "--version", ref["version_id"], "--view", "full")
        content = version["manifest"]["content"]
        files = content["files"]
        require(version["version"]["project_id"] == selected["project_id"] and
                content["asset_type"] == kind and len(files) == 1 and files[0]["path"] == path and
                files[0]["sha256"] == ref["sha256"], "项目、类型、文件依赖或固定摘要不符")

    def pull(spec, label, refs):
        plan = write(root / (label + ".json"), spec)
        target = root / label
        result = cli("asset", "workset", "pull", "--input", plan, "--directory", target,
                     "--purpose", "production")
        require(result["state"] == "completed" and result["file_count"] == len(refs), "工作集依赖不完整")
        for dest, ref in refs.items():
            data = (target / dest / ref["path"]).read_bytes()
            require(hashlib.sha256(data).hexdigest() == ref["sha256"], "实际文件与固定摘要不符")
        receipt = write(root / (label + "-receipt.json"), result)
        audit = cli("asset", "workset", "audit", "--input", receipt, "--directory", target)
        require(audit["complete"], "本地工作集缺少依赖或文件被替换")
        write(root / (label + "-audit.json"), audit)
        return target

    configs = {"shot": selected["shot"], "recipe": selected["selected_recipe"]}
    for dest, ref in configs.items():
        validate(ref, dest + ".json", "config")
    check = pull(workset(configs), "review", configs)
    shot = json.loads((check / "shot/shot.json").read_bytes())
    candidates = shot["auditions"]
    inputs = selected["inputs"]
    require(set(inputs) == {"audio", "script", "image"}, "缺少或多出配方依赖")
    require(set(candidates) == set("ABC") and len({v["asset_id"] for v in candidates.values()}) == 3
            and candidates.get(selected["choice"]) == shot["selected_audition"] == inputs["audio"],
            "试音不在候选中或所选版本不符")
    require(shot["selected_recipe"] == configs["recipe"] and
            json.loads((check / "recipe/recipe.json").read_bytes()) == recipe(inputs),
            "配方与试音、依赖、参数或用途不符")
    for name, path, kind in (("audio", "tone.wav", "audio"), ("image", "frame.png", "image"),
                             ("script", "script.txt", "doc")):
        validate(inputs[name], path, kind)
    refs = dict(inputs, recipe=configs["recipe"])
    spec = workset(refs)
    require(shot["workset"] == spec, "镜头工作集与固定版本不符")
    spec.update(entrypoints=["recipe/recipe.json"], dependencies=[
        {"from": "recipe/recipe.json", "requires": [k + "/" + v["path"] for k, v in inputs.items()]}])
    # Recheck every purpose before creating the production copy. Never log or save a grant URL.
    for ref in refs.values():
        grant = cli("download-link", "--asset", ref["asset_id"], "--version", ref["version_id"],
                    "--path", ref["path"], "--purpose", "production")
        require(grant["sha256"] == ref["sha256"], "用途授权与固定摘要不符")
    pull(spec, "production", refs)
    return {"choice": selected["choice"], "shot": selected["shot"], "entries": spec["entries"],
            "purpose": "production", "local_audit": "complete"}


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--lantai", type=Path, required=True)
    parser.add_argument("--server", required=True)
    parser.add_argument("--session-file", type=Path, required=True)
    parser.add_argument("--ca-file", type=Path)
    parser.add_argument("--directory", type=Path, required=True)
    commands = parser.add_subparsers(required=True)
    seed = commands.add_parser("create")
    seed.add_argument("--project", required=True)
    seed.add_argument("--select", choices=list("ABC"), required=True)
    seed.set_defaults(action=create)
    read = commands.add_parser("open")
    read.add_argument("--selection", type=Path, required=True)
    read.set_defaults(action=reopen)
    args = parser.parse_args()
    origin = urlsplit(args.server)
    require(origin.hostname in ("127.0.0.1", "::1", "localhost") and origin.scheme in ("http", "https")
            and not origin.username and not origin.password, "仅限合成 loopback 实例")
    auth = ["--server", args.server, "--session-file", args.session_file]
    if origin.scheme == "http":
        auth.append("--allow-http")
    if args.ca_file:
        auth.extend(["--ca-file", args.ca_file])

    def cli(*command):
        result = subprocess.run([args.lantai.resolve(), *command, *auth], capture_output=True,
                                env={k: v for k, v in os.environ.items() if not k.startswith("LANTAI_")})
        if result.returncode:
            try:
                code = json.loads(result.stderr)["error"]["code"]
            except (KeyError, ValueError, TypeError):
                code = "CLI_ERROR"
            if not isinstance(code, str) or not re.fullmatch("[A-Z_]{1,64}", code):
                code = "CLI_ERROR"
            raise Stop(f"{command[0]} {code}，请核对固定版本、依赖与当前用途授权")
        return json.loads(result.stdout)

    os.umask(0o077)
    require(not args.directory.is_symlink() and not args.directory.exists(), "需使用新的独立目录")
    args.directory.mkdir()
    print(json.dumps(args.action(cli, args, args.directory.resolve())))


if __name__ == "__main__":
    try:
        main()
    except Stop as error:
        sys.exit("停止：" + str(error))
    except (KeyError, OSError, ValueError, TypeError, AttributeError):
        sys.exit("停止：缺少依赖、文件不可用或固定记录无效")
