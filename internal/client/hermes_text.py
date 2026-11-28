"""One bounded local Hermes text call. No Lantai credentials or tools."""
import contextlib
import json
import os
import sys
from pathlib import Path

source, model, endpoint = sys.argv[1:]
sys.path.insert(0, source)
request = json.load(sys.stdin)
home = Path(os.environ["HERMES_HOME"])
# Use only an isolated newly-created profile: no user configuration or .env.
(home / "config.yaml").write_text(
    "agent:\n  api_max_retries: 1\n  auto_recovery_cycles: 0\n  environment_probe: false\n",
    encoding="utf-8",
)
# Hermes may print initialization banners. Stdout is reserved for the result.
with contextlib.redirect_stdout(sys.stderr):
    from run_agent import AIAgent
    agent = AIAgent(
        base_url=endpoint, api_key="local-only", provider="custom",
        api_mode="chat_completions", model=model, max_iterations=1,
        enabled_toolsets=[], quiet_mode=True, skip_context_files=True,
        load_soul_identity=False, skip_memory=True, skip_background_review=True,
        platform="cli", cwd=os.getcwd(),
        ephemeral_system_prompt="Produce only the requested plain-text creative draft. Do not use tools.",
    )
    if agent.tools or agent.valid_tool_names:
        raise RuntimeError("Hermes text adapter requires an empty tool surface")
    if agent._api_max_retries != 1 or agent._auto_recovery_cycles != 0:
        raise RuntimeError("Hermes retry configuration is not supported")
    result = agent.run_conversation(request["brief"])
    if agent.tools or agent.valid_tool_names:
        raise RuntimeError("Hermes tool surface changed during execution")
    if result.get("api_calls") != 1 or not result.get("completed") or result.get("failed") or result.get("interrupted"):
        raise RuntimeError("Hermes did not return one completed call")
    text = result.get("final_response")
    if not isinstance(text, str) or not text.strip() or len(text.encode("utf-8")) > request["max_bytes"]:
        raise RuntimeError("invalid or oversized text result")
print(json.dumps({"text": text}, ensure_ascii=False))
