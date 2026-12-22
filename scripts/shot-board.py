#!/usr/bin/env python3
"""Read a fixed two-shot board in an isolated loopback project. Never dispatch or decide."""
import hashlib
import json
from pathlib import Path
import re

from shot_cli import parser_for_sample, pull, require, run_sample, workset, write


SCENE = ("series_id", "episode_id", "scene_id")
SOURCE = ("instance_id", "asset_id", "version_id")
BINDING = ("flow_id", "task_id", "attempt_id", "target_id")
ROLES = {"script": ("script.json", "doc"), "plate": ("plate.png", "image"),
         "audio": ("cue.wav", "audio"), "recipe": ("recipe.json", "config"),
         "candidate": ("candidate.png", "image"), "board": ("board.json", "config")}


def read(path):
    def unique(pairs):
        obj = dict(pairs)
        require(len(obj) == len(pairs), "配置中有重复字段")
        return obj
    require(path.stat().st_size <= 1 << 20, "超出合成样例大小")
    return json.loads(path.read_bytes(), object_pairs_hook=unique)


def valid_id(value):
    return re.fullmatch("[0-7][0-9A-HJKMNP-TV-Z]{25}", value)


def source(ref):
    return {k: ref[k] for k in SOURCE}


def inspect(cli, project, instance, ref, role, previous=None):
    path, kind = ROLES[role]
    require(ref.keys() == {*SOURCE, "path", "sha256", "manifest_digest"} and
            ref["instance_id"] == instance and ref["path"] == path and
            valid_id(ref["asset_id"]) and valid_id(ref["version_id"]), "实例、路径或固定版本不符")
    view = cli("show", "--asset", ref["asset_id"], "--version", ref["version_id"], "--view", "full")
    manifest = view["manifest"]
    content = manifest["content"]
    files = content["files"]
    require(view["version"]["project_id"] == manifest["project_id"] == project and
            source(manifest) == source(ref) and manifest["manifest_digest"] == ref["manifest_digest"] and
            content["asset_type"] == kind and len(files) == 1 and files[0]["path"] == path and
            files[0]["role"] == "primary" and 0 < files[0]["size"] <= 1 << 20 and
            files[0]["sha256"] == ref["sha256"], "项目、类型、文件或固定摘要不符")
    if previous is None:
        require(role not in ("board", "candidate") or not content.get("base_version_id"), "缺少明确前版")
    else:
        require(ref["asset_id"] == previous["asset_id"] and ref["version_id"] != previous["version_id"]
                and content.get("base_version_id") == previous["version_id"] and
                ref["sha256"] != previous["sha256"], "前版与修订来源不符")
    return content["uses"]


def check_uses(uses, expected):
    def refs(items):
        return sorted(tuple(item[k] for k in SOURCE) for item in items)
    require(all(u["relation"] == "uses" for u in uses) and refs(uses) == refs(expected), "固定版本来源不符")


def board_config(doc, revision, uses):
    shots = doc["shots"]
    require(doc.keys() == {*SCENE, "revision", "script", "shots"} and
            all(re.fullmatch("[a-z][a-z0-9-]{0,47}", doc[k]) for k in SCENE) and
            len(shots) == 2 and type(doc["revision"]) is int and doc["revision"] == revision,
            "镜头板修订或前版不符")
    sources = [doc["script"]]
    for i, shot in enumerate(shots, 1):
        require(shot.keys() == {*BINDING, "shot_id", "order", "revision", "plate", "audio", "recipe", "candidate"}
                and shot["shot_id"] == f"shot-{i:02}" and type(shot["order"]) is int and shot["order"] == i
                and type(shot["revision"]) is int and shot["revision"] == (1 if i == 1 else revision)
                and all(valid_id(shot[k]) for k in BINDING), "镜头标识、顺序、轮次或任务引用不符")
        sources.extend([shot["recipe"], shot["candidate"]])
    require(all(shots[0][k] != shots[1][k] for k in BINDING) and
            shots[0]["candidate"]["asset_id"] != shots[1]["candidate"]["asset_id"], "两个镜头引用冲突")
    check_uses(uses, sources)


def check_revision(old, board):
    prior, new = old["shots"][1], board["shots"][1]
    require(all(old[k] == board[k] for k in (*SCENE, "script")) and old["shots"][0] == board["shots"][0]
            and all(prior[k] == new[k] for k in ("flow_id", "task_id", "plate", "audio", "recipe"))
            and all(prior[k] != new[k] for k in ("attempt_id", "target_id")), "前序镜头被改写或返工引用不符")


def materials(cli, root, board, prior, verify):
    refs = {"script": board["script"]}
    check_uses(verify(refs["script"], "script"), [])
    spec = {"entrypoints": [], "dependencies": []}
    for shot in board["shots"]:
        prefix = shot["shot_id"] + "/"
        inputs = {"script": board["script"], "plate": shot["plate"], "audio": shot["audio"]}
        for role in ("plate", "audio"):
            check_uses(verify(shot[role], role), [])
        check_uses(verify(shot["recipe"], "recipe"), list(inputs.values()))
        sources = [*inputs.values(), shot["recipe"]]
        previous = prior["candidate"] if prior and shot["order"] == 2 else None
        if previous:
            check_uses(verify(previous, "candidate"), sources)
            refs["returned"] = previous
        check_uses(verify(shot["candidate"], "candidate", previous), sources)
        for role in ("plate", "audio", "recipe", "candidate"):
            refs[prefix + role] = shot[role]
        recipe = prefix + "recipe/recipe.json"
        spec["dependencies"].append({"from": recipe, "requires": [
            "script/script.json", prefix + "plate/plate.png", prefix + "audio/cue.wav"]})
        frames = [prefix + "candidate/candidate.png"]
        if previous:
            frames.append("returned/candidate.png")
        for frame in frames:
            spec["entrypoints"].append(frame)
            spec["dependencies"].append({"from": frame, "requires": [recipe]})
    spec.update(workset(refs))
    folder = pull(cli, root, spec, "materials", refs)
    script = read(folder / "script/script.json")
    require(script.keys() == {*SCENE, "shots"} and all(script[k] == board[k] for k in SCENE)
            and len(script["shots"]) == 2, "剧本场次不符")
    for shot, line in zip(board["shots"], script["shots"]):
        require(line.keys() == {"shot_id", "order", "line"} and type(line["order"]) is int and
                shot["shot_id"] == line["shot_id"] and shot["order"] == line["order"] and line["line"].strip(),
                "剧本顺序或台词不符")
        recipe = read(folder / shot["shot_id"] / "recipe/recipe.json")
        expected = {"shot_id": shot["shot_id"], "mode": "synthetic_still", "purpose": "production",
                    "width": 160, "height": 90,
                    "inputs": {"script": board["script"], "audio": shot["audio"], "plate": shot["plate"]}}
        require(recipe == expected, "配方与固定输入不符")


def review_states(cli, project, shots):
    # Authorization-filtered current ledger states. Never save unrelated objects or cursors.
    wanted = {(kind, key) for s in shots for kind, key in
              (("review", s["target_id"]), ("version", s["candidate"]["version_id"]))}
    states = {}
    cursor = []
    watermark = None
    for _ in range(10):
        page = cli("resync", "--project", project, "--limit", "100", *cursor)
        if watermark is None:
            watermark = page["replay_after"]
        require(page["replace"] and page["replay_after"] == watermark, "审定快照已变化")
        for item in page["objects"]:
            ref = item["ref"]
            key = ref["kind"], ref["id"]
            if key in wanted:
                require(ref["project_id"] == project and key not in states, "审定记录冲突")
                states[key] = item["state"]
        if not page.get("next_cursor"):
            break
        cursor = ["--cursor", page["next_cursor"]]
    require(not page.get("next_cursor") and states.keys() == wanted, "缺少可核对的人审记录")
    result = {}
    for shot in shots:
        state = states["review", shot["target_id"]]
        require(state == states["version", shot["candidate"]["version_id"]] and
                state in ("submitted", "approved", "changes_requested", "rejected"), "审定目标已失效")
        result[shot["target_id"]] = state
    return result


def subject(cli, project, shot):
    target = cli("review", "show", "--id", shot["target_id"])
    candidate = shot["candidate"]
    flow = target["flow"]
    require(target["target_id"] == shot["target_id"] and target["project_id"] == project and
            all(target[k] == candidate[k] for k in ("asset_id", "version_id", "manifest_digest")) and
            flow["task_id"] == shot["task_id"] and flow["attempt_id"] == shot["attempt_id"] and
            flow["round"] == shot["revision"] and flow["fence"] > 0, "审定目标与候选或尝试不符")
    reports = [e for e in target["evidence"] if e["kind"] == "qa_report"]
    require(len(reports) == len({e["actor_id"] for e in reports}) == 2 and
            all(e["ref"] == source(candidate) and e["manifest_digest"] == candidate["manifest_digest"]
                and e["flow"] == flow and e["qa_verdict"] == "pass" for e in reports),
            "候选缺少两份已通过的独立质检证据")
    return {"ref": source(candidate), "flow": flow}, {e["evidence_id"]: e["actor_id"] for e in reports}


def check_flow(cli, project, script, shot, prior):
    view = cli("flow", "show", "--id", shot["flow_id"])
    flow, meta, qa = view["flow"], view["meta"], view["parallel_qa"]
    inputs = [script, shot["plate"], shot["audio"], shot["recipe"]]
    require(flow["project_id"] == project and flow["id"] == shot["flow_id"] and
            flow["input_snapshot"]["refs"] == list(map(source, inputs)) and
            meta["produce_task_id"] == shot["task_id"] and meta.get("review_target_id") == shot["target_id"]
            and meta["production_round"] == qa["production_round"] == shot["revision"],
            "当前制作轮次、任务或固定输入不符")
    current, reports = subject(cli, project, shot)
    branches = qa["branches"]
    require(meta["subject"] == current and qa["candidate"] == current["ref"] and
            qa["state"] == "all_passed" and len(branches) == 2 and
            all(b["state"] == "pass" for b in branches) and
            {b["evidence_id"]: b["checker_id"] for b in branches} == reports, "技术质检未合流或证据不符")
    if prior:
        previous, evidence = subject(cli, project, prior)
        require(any(r["round"] == prior["revision"] and r["outcome"] == "review_returned" and
                    r["subject"] == previous and evidence.keys() <= set(r["evidence"]) for r in meta["rounds"]),
                "未找到原候选的退回证据")


def compare(cli, root, before, after):
    def fixed(ref):
        return {k: ref[k] for k in ("asset_id", "version_id")}
    plan = write(root / "comparison.json", {"schema": "lantai.asset-derivation-input/v1",
                 "action": "image_compare", "purpose": "archive_review", "compare_path": "candidate.png",
                 "before": fixed(before), "after": fixed(after)})
    folder = root / "compare"
    folder.mkdir()
    receipt, artifact = root / "comparison-receipt.json", root / "comparison.png"
    cli("asset", "derive", "--input", plan, "--directory", folder, "--artifact", artifact, "--output", receipt)
    proof = read(receipt)
    require(proof["action"] == "image_compare" and proof["purpose"] == "archive_review" and
            proof["current_remote_verified"] and len(proof["inputs"]) == 2 and
            all(source(item) == source(ref) and item["manifest_digest"] == ref["manifest_digest"]
                for item, ref in zip(proof["inputs"], (before, after))) and
            proof["artifact"]["sha256"] == hashlib.sha256(artifact.read_bytes()).hexdigest(), "比较回执不符")
    return {"before_sha256": before["sha256"], "after_sha256": after["sha256"],
            "artifact_sha256": proof["artifact"]["sha256"]}


def open_board(cli, args, root):
    selection = read(args.selection)
    project, instance = selection["project_id"], cli("meta")["instance_id"]
    require(valid_id(project) and selection.keys() <= {"project_id", "board", "previous"}
            and ("previous" not in selection or selection["previous"]), "项目或前版选择不符")

    def verify(ref, role, previous=None):
        return inspect(cli, project, instance, ref, role, previous)

    refs = {"board": selection["board"]}
    previous = selection.get("previous")
    if previous:
        refs["previous"] = previous
        old_uses = verify(previous, "board")
    uses = verify(refs["board"], "board", previous)
    configs = pull(cli, root, workset(refs), "configs", refs)
    board = read(configs / "board/board.json")
    board_config(board, 2 if previous else 1, uses)
    shots, prior = board["shots"], None
    if previous:
        old = read(configs / "previous/board.json")
        board_config(old, 1, old_uses)
        check_revision(old, board)
        prior = old["shots"][1]
    for shot in shots:
        check_flow(cli, project, board["script"], shot, prior if shot["order"] == 2 else None)
    materials(cli, root, board, prior, verify)
    observed = shots + ([prior] if prior else [])
    states = review_states(cli, project, observed)
    result = {k: board[k] for k in (*SCENE, "revision", "script")}
    result["shots"] = [dict(s, technical_qa="all_passed", human_review=states[s["target_id"]]) for s in shots]
    if prior:
        require(states[shots[0]["target_id"]] == "approved" and states[prior["target_id"]] == "changes_requested",
                "前序镜头未批准或原候选未退回")
        result["comparison"] = dict(compare(cli, root, prior["candidate"], shots[1]["candidate"]),
                                    human_review=states[prior["target_id"]])
        require(review_states(cli, project, observed) == states, "比较期间审定已变化，请重新核对")
    return result


if __name__ == "__main__":
    parser = parser_for_sample(__doc__)
    parser.add_argument("--selection", type=Path, required=True)
    parser.set_defaults(action=open_board)
    run_sample(parser)
