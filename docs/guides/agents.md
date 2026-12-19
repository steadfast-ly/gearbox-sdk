# For coding agents

Point a coding agent at the docs site and the shipped skill file:

- docs site: https://steadfast-ly.github.io/gearbox-sdk/
- skill file: https://steadfast-ly.github.io/gearbox-sdk/skill/SKILL.md
  ([Agent skill file](agent-skill.md), shipped at `skills/gearbox/SKILL.md` in
  the repository);
- OpenAPI document: https://steadfast-ly.github.io/gearbox-sdk/openapi.yaml

## Copy-paste `AGENTS.md` / `CLAUDE.md` block

Add this to the repository or project the agent works in:

```markdown
## Gearbox

Gearbox is an LLM gateway with a native `/v1` API, including SSE streaming
(`delivery: "stream"`); there is no OpenAI- or Anthropic-compatible endpoint.

- Docs: https://steadfast-ly.github.io/gearbox-sdk/
- Skill: https://steadfast-ly.github.io/gearbox-sdk/skill/SKILL.md
- OpenAPI: https://steadfast-ly.github.io/gearbox-sdk/openapi.yaml
- Problem types: https://steadfast-ly.github.io/gearbox-sdk/problems/

Rules that are not negotiable:

1. The SDK generates an idempotency key when none is given. Work that can be
   retried or re-run (Jobs, queue consumers, agent retries) MUST pass a stable
   key derived from the unit of work, and send the same key and body when
   resending after a transient error. `Run`/`run` poll a failed sync wait's
   `503`; direct `CreateCall`/`create_call` callers read its `call_id` and poll
   or cancel. A `failed` Call is terminal: read `charge`, then a new key only
   for new work.
2. Never invent a base URL, credential, token audience, CA path or alias name,
   or reuse production values elsewhere: read every value per environment from
   configuration and ask the human when one is missing.
3. Branch on the problem code, not the whole `type` URI, `title` or `detail`;
   read the page at the `type` URI while writing the code, not at runtime.
   `429 budget_exceeded`: stop and report; never block until midnight inside a
   request path.
4. Image and document blocks use `source` (inline base64 or an operator-allowlisted
   S3 object) in `user` messages and `tool_result.content_blocks`, never in
   `system` or `assistant`, and work only once the Instance operator turns media
   on. In pydantic-ai, send `BinaryContent` image/document content in user
   prompts or tool returns; the adapter refuses `ImageUrl`, `DocumentUrl`,
   `AudioUrl`, `VideoUrl`, `UploadedFile`, audio/video `BinaryContent` and
   text-like `BinaryContent` outside the nine document types with
   `NotImplementedError`.
5. Stream Calls with `delivery: "stream"` through `StreamCall` / `stream_call`;
   the JSON methods refuse it. Closing a stream only detaches (no `DELETE`):
   re-attach by cursor (`AttachStream` / `attach_stream`) or replay the POST
   with the same idempotency key. In pydantic-ai, `GearboxModel.request_stream`
   is buffered: it yields the terminal answer after `call.end` (pydantic-ai
   2.79, #4140).
```

The media rules above are documented in [Images and
documents](../concepts/media.md) and, for the S3 allowlist and permissions,
[S3 media sources](../operators/media-sources.md). Streaming, reset/gap and
cancel semantics are in [Streaming Calls](../concepts/streaming.md). The Python
guide's pydantic-ai section shows `BinaryContent` in prompts and tool returns
and describes buffered streaming.

## Install the skill

Review the skill file before installing. Prefer a project-level install so the
skill is versioned with the code. The Pages site is built from `main`, so the
hosted skill and OpenAPI document track the latest `main` and match the latest
release once the release is tagged. For a pinned copy, fetch from the release
tag you install:

- skill: https://raw.githubusercontent.com/steadfast-ly/gearbox-sdk/vX.Y.Z/skills/gearbox/SKILL.md
- OpenAPI: https://raw.githubusercontent.com/steadfast-ly/gearbox-sdk/vX.Y.Z/api/openapi.yaml

See [Installing](installing.md) for the same rule.

### Claude Code

Project-level:

```bash
mkdir -p .claude/skills/gearbox
curl -fsSL \
  "https://steadfast-ly.github.io/gearbox-sdk/skill/SKILL.md" \
  -o .claude/skills/gearbox/SKILL.md
```

User-level:

```bash
mkdir -p ~/.claude/skills/gearbox
curl -fsSL \
  "https://steadfast-ly.github.io/gearbox-sdk/skill/SKILL.md" \
  -o ~/.claude/skills/gearbox/SKILL.md
```

### OpenCode

Project-level:

```bash
mkdir -p .opencode/skills/gearbox
curl -fsSL \
  "https://steadfast-ly.github.io/gearbox-sdk/skill/SKILL.md" \
  -o .opencode/skills/gearbox/SKILL.md
```

### Codex-style agents

Codex-style harnesses read `AGENTS.md` (or the project's system prompt). Add
the copy-paste block above to `AGENTS.md`, or include the contents of the
installed `SKILL.md` in the harness's context file. Pin any fetched copy to
the release tag, not `main`.
