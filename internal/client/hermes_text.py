"""One bounded local Hermes text call. No Lantai credentials or tools."""
import contextlib
import json
import os
import sys
import threading
from pathlib import Path
from urllib.parse import urlsplit

source, model, endpoint, probe = sys.argv[1:]
probe = probe == "true"
sys.path.insert(0, source)
request = json.load(sys.stdin)
home = Path(os.environ["HERMES_HOME"])
brief = request["brief"]
# Also bound the child if the parent dies before it can cancel the Go context.
watchdog = threading.Timer(request["timeout_ms"] / 1000, os._exit, args=(124,))
watchdog.daemon = True
watchdog.start()
# Use only an isolated newly-created profile: no user configuration or .env.
(home / "config.yaml").write_text(
    "agent:\n  api_max_retries: 1\n  auto_recovery_cycles: 0\n  environment_probe: false\n",
    encoding="utf-8",
)

# Prevent incidental Python network access outside the selected endpoint (e.g.
# model catalog/pricing refresh). This is not an OS sandbox for foreign code.
address = urlsplit(endpoint)
approved_address = (address.hostname, address.port)


def check_network(event, args):
    if event == "socket.connect" and (
        not isinstance(args[1], tuple) or args[1][:2] != approved_address
    ):
        raise PermissionError("unexpected network destination")
    if event == "socket.getaddrinfo" and args[:2] != approved_address:
        raise PermissionError("unexpected network lookup")
    if probe and event in {"subprocess.Popen", "os.system", "os.exec", "os.posix_spawn"}:
        raise PermissionError("subprocesses are not enabled in the synthetic probe")

sys.addaudithook(check_network)

# Hermes may print initialization banners. Stdout is reserved for the result.
with contextlib.redirect_stdout(sys.stderr):
    import httpx

    send = httpx.HTTPTransport.handle_request
    wire = httpx.HTTPTransport(retries=0)
    expected_url = httpx.URL(endpoint + "/chat/completions")
    models_url = httpx.URL(endpoint + "/models")
    dispatch = threading.Lock()
    observation = {}

    def send_once(self, request: httpx.Request) -> httpx.Response:
        req = request
        if req.method == "GET" and req.url == models_url:
            # Discovery may be used for capability metadata. Do not send a
            # second request or let discovery select the model.
            return httpx.Response(200, json={"object": "list", "data": [{"id": model, "object": "model"}]})
        if req.method != "POST" or req.url != expected_url:
            raise PermissionError("unexpected model request")
        payload = json.loads(req.read())
        if payload.get("model") != model or any(payload.get(k) for k in ("tools", "functions", "tool_choice", "function_call")):
            raise PermissionError("unexpected model or nonempty tool surface")
        effort, tier = payload.get("reasoning_effort"), payload.get("service_tier")
        if probe and (
            effort != "xhigh" or tier != "default"
            or payload.get("max_completion_tokens", payload.get("max_tokens")) != 512
            or [m.get("content") for m in payload["messages"] if m.get("role") == "user"] != [brief]
            or any(m.get("role") not in {"system", "developer", "user"} or not isinstance(m.get("content"), str)
                   for m in payload["messages"])
        ):
            raise PermissionError("synthetic probe request changed")
        with dispatch:
            if observation:
                raise PermissionError("second model dispatch refused")
            observation.update(endpoint_attempts=1, requested_model=model)
            if isinstance(effort, str):
                observation["requested_effort"] = effort
            if isinstance(tier, str):
                observation["requested_service_tier"] = tier
        return send(wire, req)

    async def refuse_async(self, request: httpx.Request) -> httpx.Response:
        raise PermissionError("async model transport is not enabled")

    # Count at the transport boundary, below Hermes and SDK retries/fallback.
    httpx.HTTPTransport.handle_request = send_once
    httpx.AsyncHTTPTransport.handle_async_request = refuse_async

    from run_agent import AIAgent
    agent = AIAgent(
        base_url=endpoint, api_key="local-only", provider="custom",
        api_mode="chat_completions", model=model, max_iterations=1,
        enabled_toolsets=[], quiet_mode=True, skip_context_files=True,
        load_soul_identity=False, skip_memory=True, skip_background_review=True,
        platform="cli", cwd=os.getcwd(),
        ephemeral_system_prompt="Produce only the requested plain-text creative draft. Do not use tools.",
        max_tokens=512 if probe else None,
        reasoning_config={"effort": "xhigh"} if probe else None,
        request_overrides={"service_tier": "default"} if probe else None,
    )
    if agent.tools or agent.valid_tool_names:
        raise RuntimeError("Hermes text adapter requires an empty tool surface")
    if agent._api_max_retries != 1 or agent._auto_recovery_cycles != 0:
        raise RuntimeError("Hermes retry configuration is not supported")
    try:
        result = agent.run_conversation(brief)
    finally:
        wire.close()
    if agent.tools or agent.valid_tool_names:
        raise RuntimeError("Hermes tool surface changed during execution")
    if (not observation or result.get("api_calls") != 1 or not result.get("completed")
            or result.get("partial") or result.get("failed") or result.get("interrupted")):
        raise RuntimeError("Hermes did not return one completed call")
    text = result.get("final_response")
    if not isinstance(text, str) or not text.strip() or len(text.encode("utf-8")) > request["max_bytes"]:
        raise RuntimeError("invalid or oversized text result")
    for field, attr in (("prompt_tokens", "session_prompt_tokens"),
                        ("completion_tokens", "session_completion_tokens")):
        value = getattr(agent, attr, None)
        if type(value) is int and value > 0:
            observation[field] = value
    cost = getattr(agent, "session_estimated_cost_usd", None)
    if getattr(agent, "session_cost_status", None) == "estimated" and isinstance(cost, (int, float)) and cost >= 0:
        observation["estimated_cost_usd"] = cost
print(json.dumps({"text": text, "model_observation": observation}, ensure_ascii=False, allow_nan=False))
