#!/usr/bin/env python3
"""ai-backend gateway: a single internal OpenAI-compatible endpoint
(/v1/chat/completions) shared by bot.py and any future client, which routes
each request to either the local Ollama instance or one of any number of
configured remote OpenAI-compatible APIs, by model name.

Routing rule: a model name shaped "remote:<provider>:<model>" (e.g.
"remote:openai:gpt-4o-mini" or "remote:openrouter:anthropic/claude-3.5-sonnet")
goes to that named remote provider (stripped down to just <model>, forwarded
almost as-is, since the remote side already speaks this same protocol). Any
other model name is treated as a local Ollama model and is translated
to/from Ollama's native /api/chat shape - the only real difference being
that Ollama's tool_calls carry `arguments` as an object, while OpenAI's
carry it as a JSON string.

Each remote provider is declared with a pair of env vars, named after it:
  AI_GATEWAY_REMOTE_<NAME>_BASE_URL=https://api.openai.com/v1
  AI_GATEWAY_REMOTE_<NAME>_API_KEY=sk-...
<NAME> is uppercased for the env var but matched case-insensitively in the
"remote:<provider>:..." model prefix - any number of providers can coexist
(e.g. AI_GATEWAY_REMOTE_OPENAI_* and AI_GATEWAY_REMOTE_OPENROUTER_* side by
side), each selected by its own name in the model string.
"""
import asyncio
import json
import os
import re
import time
import uuid

import aiohttp
from aiohttp import web, ClientSession, ClientTimeout

OLLAMA_URL = os.environ.get("AI_GATEWAY_OLLAMA_URL", "http://127.0.0.1:11434")
REMOTE_PREFIX = os.environ.get("AI_GATEWAY_REMOTE_PREFIX", "remote:")
PORT = int(os.environ.get("AI_GATEWAY_PORT", "11500"))


def _discover_remote_providers() -> dict[str, dict[str, str]]:
    """Scans the environment for AI_GATEWAY_REMOTE_<NAME>_BASE_URL/_API_KEY
    pairs and returns {lowercase name: {"base_url":..., "api_key":...}} -
    only for names where both are actually set."""
    providers: dict[str, dict[str, str]] = {}
    pattern = re.compile(r"^AI_GATEWAY_REMOTE_(.+)_BASE_URL$")
    for key, value in os.environ.items():
        m = pattern.match(key)
        if not m or not value:
            continue
        name = m.group(1)
        api_key = os.environ.get(f"AI_GATEWAY_REMOTE_{name}_API_KEY", "")
        if not api_key:
            print(f"[ai-backend-gateway] remote provider {name.lower()!r} has a base URL but no API key set - skipping", flush=True)
            continue
        providers[name.lower()] = {"base_url": value.rstrip("/"), "api_key": api_key}
    return providers


REMOTE_PROVIDERS = _discover_remote_providers()


def _ollama_tool_calls_to_openai(tool_calls: list[dict]) -> list[dict]:
    """Ollama tool_calls have `function.arguments` as an object; OpenAI's
    have it as a JSON-encoded string. Also synthesizes an `id` per call,
    since Ollama doesn't give one and OpenAI-shaped follow-up `tool`
    messages need something to reference back."""
    out = []
    for i, call in enumerate(tool_calls):
        fn = call.get("function", {})
        args = fn.get("arguments")
        if not isinstance(args, str):
            args = json.dumps(args or {})
        out.append({
            "id": call.get("id") or f"call_{uuid.uuid4().hex[:24]}_{i}",
            "type": "function",
            "function": {"name": fn.get("name"), "arguments": args},
        })
    return out


def _openai_messages_to_ollama(messages: list[dict]) -> list[dict]:
    """Converts any assistant message's tool_calls[].function.arguments
    from an OpenAI-style JSON string back into an object, which is what
    Ollama's /api/chat expects. Everything else passes through unchanged."""
    out = []
    for msg in messages:
        if msg.get("role") == "assistant" and msg.get("tool_calls"):
            msg = dict(msg)
            new_calls = []
            for call in msg["tool_calls"]:
                fn = dict(call.get("function", {}))
                args = fn.get("arguments")
                if isinstance(args, str):
                    try:
                        fn["arguments"] = json.loads(args) if args else {}
                    except json.JSONDecodeError:
                        fn["arguments"] = {}
                new_call = dict(call)
                new_call["function"] = fn
                new_calls.append(new_call)
            msg["tool_calls"] = new_calls
        out.append(msg)
    return out


def _openai_response_envelope(model: str, message: dict, finish_reason: str) -> dict:
    return {
        "id": f"chatcmpl-{uuid.uuid4().hex}",
        "object": "chat.completion",
        "created": int(time.time()),
        "model": model,
        "choices": [{"index": 0, "message": message, "finish_reason": finish_reason}],
    }


async def _handle_local(body: dict) -> dict:
    messages = _openai_messages_to_ollama(body.get("messages") or [])
    payload = {"model": body["model"], "messages": messages, "stream": False}
    if body.get("tools"):
        payload["tools"] = body["tools"]
    think = body.get("think")
    if think and think != "off":
        payload["think"] = think

    timeout = ClientTimeout(total=float(body.get("timeout") or 120.0))
    async with ClientSession() as session:
        async with session.post(f"{OLLAMA_URL}/api/chat", json=payload, timeout=timeout) as resp:
            resp.raise_for_status()
            data = await resp.json()

    message = data.get("message") or {}
    tool_calls = message.get("tool_calls")
    out_message = {"role": "assistant", "content": message.get("content") or ""}
    finish_reason = "stop"
    if tool_calls:
        out_message["tool_calls"] = _ollama_tool_calls_to_openai(tool_calls)
        finish_reason = "tool_calls"
    return _openai_response_envelope(body["model"], out_message, finish_reason)


async def _handle_remote(body: dict) -> dict:
    # "remote:<provider>:<model>" - the provider name picks which configured
    # remote API to use; everything after its second ":" is the model name
    # to actually send (which may itself contain ":" or "/", e.g. OpenRouter's
    # "anthropic/claude-3.5-sonnet", so split only on the first two colons).
    rest = body["model"][len(REMOTE_PREFIX):]
    provider_name, _, remote_model = rest.partition(":")
    provider = REMOTE_PROVIDERS.get(provider_name.lower())
    if provider is None:
        known = ", ".join(sorted(REMOTE_PROVIDERS)) or "(none configured)"
        raise web.HTTPBadGateway(text=f"Unknown remote provider {provider_name!r} - configured providers: {known}")
    if not remote_model:
        raise web.HTTPBadRequest(text=f"Model must be \"{REMOTE_PREFIX}{provider_name}:<model>\" - no model name given after the provider")

    payload = {k: v for k, v in body.items() if k not in ("think", "timeout")}
    payload["model"] = remote_model

    timeout = ClientTimeout(total=float(body.get("timeout") or 120.0))
    headers = {"Authorization": f"Bearer {provider['api_key']}"}
    async with ClientSession() as session:
        async with session.post(f"{provider['base_url']}/chat/completions", json=payload, headers=headers, timeout=timeout) as resp:
            resp.raise_for_status()
            data = await resp.json()

    data["model"] = body["model"]  # echo back the prefixed name the caller used
    return data


async def chat_completions(request: web.Request) -> web.Response:
    try:
        body = await request.json()
    except Exception:
        return web.json_response({"error": "invalid JSON body"}, status=400)

    model = body.get("model") or ""
    if not model:
        return web.json_response({"error": "missing 'model'"}, status=400)

    try:
        if model.startswith(REMOTE_PREFIX):
            result = await _handle_remote(body)
        else:
            result = await _handle_local(body)
    except web.HTTPException:
        raise
    except aiohttp.ClientError as e:
        return web.json_response({"error": f"upstream request failed: {e}"}, status=502)
    except asyncio.TimeoutError:
        return web.json_response({"error": "upstream request timed out"}, status=504)

    return web.json_response(result)


async def health(request: web.Request) -> web.Response:
    return web.json_response({"status": "ok", "remote_providers": sorted(REMOTE_PROVIDERS)})


def main():
    app = web.Application()
    app.router.add_post("/v1/chat/completions", chat_completions)
    app.router.add_get("/health", health)
    providers_desc = ", ".join(sorted(REMOTE_PROVIDERS)) if REMOTE_PROVIDERS else "none configured"
    print(f"[ai-backend-gateway] listening on 127.0.0.1:{PORT}, local Ollama at {OLLAMA_URL}, remote providers: {providers_desc}", flush=True)
    web.run_app(app, host="127.0.0.1", port=PORT, print=None)


if __name__ == "__main__":
    main()
