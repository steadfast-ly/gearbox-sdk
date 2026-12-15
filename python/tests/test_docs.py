from __future__ import annotations

import asyncio
import json
import re
import shlex
from pathlib import Path
from unittest import mock
from urllib.parse import urlsplit

import httpx
import pytest
import yaml

import gearbox
import gearbox.client as gearbox_client_module

from .conftest import (
    ROOT,
    call_payload,
    make_async_client,
    make_client,
    problem_response,
    run,
)

USAGE = {
    "input": 10,
    "uncached": 5,
    "cache_read": 5,
    "cache_write_5m": 0,
    "cache_write_1h": 0,
    "output": 2,
    "reasoning": 0,
}


def handler(request: httpx.Request) -> httpx.Response:
    path = request.url.path
    if request.method == "POST" and path == "/v1/calls":
        body = json.loads(request.content)
        if body.get("session") == "queue-full-demo":
            return problem_response("queue_full", 429, headers={"retry-after": "2"})
        if "output_schema" in body:
            return httpx.Response(
                200,
                json=call_payload(
                    "succeeded",
                    content=[],
                    output={"title": "Ticket", "points": ["one"]},
                    stop_reason="end_turn",
                    usage=USAGE,
                ),
            )
        return httpx.Response(
            200,
            json=call_payload(
                "succeeded",
                content=[{"type": "text", "text": "hello"}],
                stop_reason="end_turn",
                usage=USAGE,
            ),
        )
    if request.method == "GET" and path == "/v1/calls":
        return httpx.Response(200, json={"calls": [call_payload()], "next": None})
    if request.method == "DELETE" and path.startswith("/v1/calls/"):
        return httpx.Response(200, json=call_payload("cancelled"))
    if request.method == "GET" and path.startswith("/v1/calls/"):
        return httpx.Response(
            200,
            json=call_payload(
                "succeeded",
                content=[{"type": "text", "text": "hello"}],
                stop_reason="end_turn",
                usage=USAGE,
            ),
        )
    if path == "/v1/usage":
        return httpx.Response(
            200,
            json={
                "caller": "caller",
                "from": "2026-01-01T00:00:00Z",
                "to": "2026-01-02T00:00:00Z",
                "days": [],
            },
        )
    if path == "/v1/aliases":
        return httpx.Response(
            200,
            json={
                "revision": "r1",
                "structured_output": {
                    "dialect": "json-schema-2020-12",
                    "repairs": {"min": 0, "max": 3, "default": 1},
                },
                "models": [],
            },
        )
    if path == "/v1/sessions/session-1":
        return httpx.Response(200, json={"id": "session-1", "count": 0, "charge": 0, "states": {}})
    if path == "/v1/sessions/session-1/calls" and request.method == "DELETE":
        return httpx.Response(200, json={"cancelled": 0, "calls": [], "more": False})
    if path == "/v1/credentials/anthropic" and request.method == "PUT":
        return httpx.Response(204)
    raise AssertionError(f"unexpected guide request: {request.method} {path}")


class _InterceptHttpx:
    """Replace gearbox.client's httpx module so a constructed client uses the mock."""

    def __init__(self, real: object) -> None:
        self._real = real

    def __getattr__(self, name: str) -> object:
        if name == "Client":
            return self._client
        if name == "AsyncClient":
            return self._async_client
        return getattr(self._real, name)

    def _client(self, *args: object, **kwargs: object) -> httpx.Client:
        kwargs["transport"] = httpx.MockTransport(handler)
        kwargs.setdefault("follow_redirects", False)
        return httpx.Client(*args, **kwargs)

    def _async_client(self, *args: object, **kwargs: object) -> httpx.AsyncClient:
        kwargs["transport"] = httpx.MockTransport(handler)
        kwargs.setdefault("follow_redirects", False)
        return httpx.AsyncClient(*args, **kwargs)


def run_guide(guide: Path) -> None:
    """Execute every Python block of a guide, in order, against the mock API."""
    markdown = guide.read_text(encoding="utf-8")
    blocks = re.findall(r"```python\n(.*?)```", markdown, re.S)
    assert blocks, f"{guide.name} has no executable snippets"

    sync_client = make_client(handler)
    async_client = make_async_client(handler)
    namespace: dict[str, object] = {
        "gearbox": gearbox,
        "asyncio": asyncio,
        "client": sync_client,
        "async_client": async_client,
    }
    try:
        with mock.patch.object(gearbox_client_module, "httpx", _InterceptHttpx(httpx)):
            for block in blocks:
                exec(compile(block, str(guide), "exec"), namespace)
                if "gearbox.AsyncClient(" in block:
                    real_async = namespace["async_client"]
                    assert isinstance(real_async, gearbox.AsyncClient)
                    namespace["async_client"] = async_client
                    run(real_async.close())
                elif "gearbox.Client(" in block:
                    real_sync = namespace["client"]
                    assert isinstance(real_sync, gearbox.Client)
                    namespace["client"] = sync_client
                    real_sync.close()
    finally:
        sync_client.close()
        run(async_client.close())


def test_python_guide_snippets_run() -> None:
    run_guide(ROOT / "docs" / "guides" / "python.md")


def test_adopting_guide_snippets_run() -> None:
    run_guide(ROOT / "docs" / "guides" / "adopting.md")


@pytest.mark.parametrize(
    "guide",
    ["quickstart.md", "environments.md", "static-keys.md"],
)
def test_integration_guide_snippets_run(
    guide: str,
    monkeypatch: pytest.MonkeyPatch,
    tmp_path: Path,
) -> None:
    token_file = tmp_path / "token"
    token_file.write_text("projected-token", encoding="utf-8")
    monkeypatch.setenv("GBX_URL", "https://gearbox.example.com")
    monkeypatch.setenv("GBX_API_KEY", "api-key")
    monkeypatch.setenv("GBX_TOKEN_FILE", str(token_file))
    monkeypatch.delenv("GBX_CA_FILE", raising=False)
    run_guide(ROOT / "docs" / "guides" / guide)


def _load_spec() -> dict[str, object]:
    with (ROOT / "api" / "openapi.yaml").open(encoding="utf-8") as handle:
        return yaml.safe_load(handle)


def _header_parameters(spec: dict[str, object], template: str, method: str) -> set[str]:
    path_item = spec["paths"][template]
    operation = path_item[method.lower()]
    raw = list(path_item.get("parameters", [])) + list(operation.get("parameters", []))
    headers: set[str] = set()
    for parameter in raw:
        if "$ref" in parameter:
            name = parameter["$ref"].rsplit("/", 1)[-1]
            parameter = spec["components"]["parameters"][name]
        if parameter.get("in") == "header":
            headers.add(parameter["name"].lower())
    return headers


def _match_path(spec: dict[str, object], used: str) -> tuple[str, str]:
    normalized = re.sub(r"\$\{[^}]+\}", "x", used)
    normalized = re.sub(r"\$[A-Za-z_][A-Za-z0-9_]*", "x", normalized)
    normalized = normalized.split("?", 1)[0]
    for template in spec["paths"]:
        pattern = (
            "^" + "[^/]+".join(re.escape(part) for part in re.split(r"\{[^}]+\}", template)) + "$"
        )
        if re.match(pattern, normalized):
            return template, normalized
    raise AssertionError(f"path {used!r} is not in api/openapi.yaml")


def _url_path(raw: str) -> str:
    raw = re.sub(r"^\$\{?[A-Za-z_][A-Za-z0-9_]*\}?", "", raw)
    if raw.startswith("http://") or raw.startswith("https://"):
        raw = urlsplit(raw).path
    return raw


def _body_properties(spec: dict[str, object]) -> set[str]:
    schemas = spec["components"]["schemas"]
    props: set[str] = set()
    for name in ("CallRequest", "Message", "ContentBlock"):
        props.update(schemas[name].get("properties", {}))
    for variant in schemas["ModelRef"].get("oneOf", []):
        props.update(variant.get("properties", {}))
    return props


def _check_body_keys(value: object, allowed: set[str], where: str) -> None:
    if isinstance(value, dict):
        for key, item in value.items():
            assert key in allowed, f"{where}: body field {key!r} is not in api/openapi.yaml"
            _check_body_keys(item, allowed, where)
    elif isinstance(value, list):
        for item in value:
            _check_body_keys(item, allowed, where)


def _curl_commands(block: str) -> list[list[str]]:
    joined = block.replace("\\\n", " ")
    commands: list[str] = []
    current: list[str] = []
    for line in joined.splitlines():
        stripped = line.strip()
        if stripped.startswith("curl "):
            if current:
                commands.append(" ".join(current))
            current = [stripped]
        elif current:
            current.append(stripped)
    if current:
        commands.append(" ".join(current))
    return [shlex.split(command) for command in commands]


def _curl_request(args: list[str]) -> tuple[str, str, dict[str, str], str | None]:
    method = None
    headers: dict[str, str] = {}
    body = None
    url = None
    index = 1
    while index < len(args):
        arg = args[index]
        if arg in ("-X", "--request"):
            method = args[index + 1]
            index += 2
        elif arg in ("-H", "--header"):
            name, _, value = args[index + 1].partition(":")
            headers[name.strip()] = value.strip()
            index += 2
        elif arg in ("-d", "--data", "--data-raw"):
            body = args[index + 1]
            index += 2
        elif arg.startswith("-"):
            index += 1
        else:
            if url is None:
                url = arg
            index += 1
    if url is None:
        raise AssertionError(f"curl command has no URL: {args!r}")
    if method is None:
        method = "POST" if body is not None else "GET"
    return method, _url_path(url), headers, body


def _balanced(text: str, start: int, opening: str, closing: str) -> str:
    depth = 0
    for index in range(start, len(text)):
        char = text[index]
        if char == opening:
            depth += 1
        elif char == closing:
            depth -= 1
            if depth == 0:
                return text[start + 1 : index]
    raise AssertionError("unbalanced snippet")


def _ts_fetch_calls(block: str) -> list[tuple[str, str, set[str], str | None]]:
    calls: list[tuple[str, str, set[str], str | None]] = []
    for match in re.finditer(r"\bfetch\(", block):
        content = _balanced(block, match.end() - 1, "(", ")")
        path_match = re.search(r"/v1/[A-Za-z0-9_/{}.$-]+", content)
        if path_match is None:
            raise AssertionError(f"TypeScript fetch call has no /v1 path: {content!r}")
        method_match = re.search(r'method:\s*"([A-Z]+)"', content)
        method = method_match.group(1) if method_match else "GET"
        headers: set[str] = set()
        headers_match = re.search(r"headers:\s*\{", content)
        if headers_match is not None:
            headers_body = _balanced(content, headers_match.end() - 1, "{", "}")
            for key in re.findall(
                r'(?:^|[,{]\s*)(?:"([^"]+)"|([A-Za-z][A-Za-z0-9-]*))\s*:',
                headers_body,
            ):
                headers.add((key[0] or key[1]).lower())
        body_match = re.search(r"JSON\.stringify\(", content)
        body = (
            _balanced(content, body_match.end() - 1, "(", ")") if body_match is not None else None
        )
        calls.append((method, path_match.group(0), headers, body))
    return calls


def test_http_guide_curl_and_typescript_match_openapi() -> None:
    spec = _load_spec()
    markdown = (ROOT / "docs" / "guides" / "http.md").read_text(encoding="utf-8")
    bash_blocks = re.findall(r"```bash\n(.*?)```", markdown, re.S)
    ts_blocks = re.findall(r"```ts\n(.*?)```", markdown, re.S)
    assert bash_blocks, "http.md has no curl examples"
    assert ts_blocks, "http.md has no TypeScript example"

    allowed_body = _body_properties(spec)
    standard_headers = {"authorization", "content-type"}
    curl_headers: set[str] = set()
    curl_methods: set[tuple[str, str]] = set()
    for block in bash_blocks:
        for args in _curl_commands(block):
            method, used_path, headers, body = _curl_request(args)
            template, _ = _match_path(spec, used_path)
            assert method.lower() in spec["paths"][template], (
                f"curl method {method} is not declared for {template}"
            )
            declared = _header_parameters(spec, template, method)
            for name in headers:
                lowered = name.lower()
                assert lowered in standard_headers | declared, (
                    f"curl header {name!r} is not declared on {method} {template}"
                )
                curl_headers.add(lowered)
            if body is not None:
                _check_body_keys(json.loads(body), allowed_body, "curl")
            curl_methods.add((method.upper(), template))

    assert ("POST", "/v1/calls") in curl_methods
    assert "idempotency-key" in curl_headers
    assert "idempotency-key" in _header_parameters(spec, "/v1/calls", "POST")

    ts_calls: list[tuple[str, str, set[str]]] = []
    for block in ts_blocks:
        for method, used_path, headers, body in _ts_fetch_calls(block):
            template, _ = _match_path(spec, used_path)
            assert method.lower() in spec["paths"][template], (
                f"TypeScript method {method} is not declared for {template}"
            )
            declared = _header_parameters(spec, template, method)
            for name in headers:
                assert name in standard_headers | declared, (
                    f"TypeScript header {name!r} is not declared on {method} {template}"
                )
            if body is not None:
                for key in re.findall(
                    r'(?:^|[,{\s])(?:"([A-Za-z_][A-Za-z0-9_]*)"|([A-Za-z_][A-Za-z0-9_]*))\s*:',
                    body,
                ):
                    name = key[0] or key[1]
                    assert name in allowed_body, (
                        f"TypeScript body field {name!r} is not in api/openapi.yaml"
                    )
            ts_calls.append((method.upper(), template, headers))

    assert any(
        method == "POST" and template == "/v1/calls" and "idempotency-key" in headers
        for method, template, headers in ts_calls
    ), "TypeScript create call must be POST /v1/calls with Idempotency-Key"
    assert any(
        method == "GET" and template == "/v1/calls/{id}" for method, template, _ in ts_calls
    ), "TypeScript poll call must be GET /v1/calls/{id}"
