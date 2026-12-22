"""Shared private working directory and CLI for isolated shot samples."""
import argparse
import hashlib
import json
import os
from pathlib import Path
import re
import subprocess
import sys
from urllib.parse import urlsplit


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


def entry(dest, ref):
    return {"destination": dest, "asset_id": ref["asset_id"], "version_id": ref["version_id"]}


def workset(refs):
    return {"schema": "lantai.client-workset/v1",
            "entries": [entry(dest, ref) for dest, ref in refs.items()]}


def pull(cli, root, spec, label, refs):
    plan = write(root / (label + ".json"), spec)
    target = root / label
    result = cli("asset", "workset", "pull", "--input", plan, "--directory", target,
                 "--purpose", "production")
    require(result["state"] == "completed" and result["file_count"] == len(refs), "工作集依赖不完整")
    entries = {item["destination"]: item for item in result["entries"]}
    require(entries.keys() == refs.keys(), "工作集目录不符")
    for dest, ref in refs.items():
        item = entries[dest]
        require(all(item[k] == ref[k] for k in ("instance_id", "asset_id", "version_id")) and
                ("manifest_digest" not in ref or ref["manifest_digest"] == item["manifest_digest"]),
                "工作集回执与所选版本不符")
        data = (target / dest / ref["path"]).read_bytes()
        require(hashlib.sha256(data).hexdigest() == ref["sha256"], "实际文件与固定摘要不符")
    receipt = write(root / (label + "-receipt.json"), result)
    audit = cli("asset", "workset", "audit", "--input", receipt, "--directory", target)
    require(audit["complete"], "本地工作集缺少依赖或文件被替换")
    write(root / (label + "-audit.json"), audit)
    return target


def parser_for_sample(description):
    parser = argparse.ArgumentParser(description=description)
    parser.add_argument("--lantai", type=Path, required=True)
    parser.add_argument("--server", required=True)
    parser.add_argument("--session-file", type=Path, required=True)
    parser.add_argument("--ca-file", type=Path)
    parser.add_argument("--directory", type=Path, required=True)
    return parser


def run_sample(parser):
    try:
        main(parser.parse_args())
    except Stop as error:
        sys.exit("停止：" + str(error))
    except (KeyError, OSError, ValueError, TypeError, AttributeError, RecursionError):
        sys.exit("停止：缺少依赖、文件不可用或固定记录无效")


def main(args):
    origin = urlsplit(args.server)
    require(origin.hostname in ("127.0.0.1", "::1", "localhost") and origin.scheme in ("http", "https")
            and origin.username is None and origin.password is None and origin.path in ("", "/")
            and not origin.query and not origin.fragment, "仅限合成 loopback 实例")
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
