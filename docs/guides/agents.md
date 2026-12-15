# For coding agents

Point a coding agent at the docs site and the shipped skill file:

- docs site: https://steadfast-ly.github.io/gearbox-sdk/
- skill file: [Agent skill file](agent-skill.md), shipped at
  `skills/gearbox/SKILL.md` in the repository.

## Copy-paste `AGENTS.md` / `CLAUDE.md` block

Add this to the repository or project the agent works in:

```markdown
## Gearbox

Gearbox is an LLM gateway with a native `/v1` API; there is no streaming and
no OpenAI- or Anthropic-compatible endpoint.

- Docs: https://steadfast-ly.github.io/gearbox-sdk/
- Skill: https://raw.githubusercontent.com/steadfast-ly/gearbox-sdk/<commit>/skills/gearbox/SKILL.md (pinned to the commit you installed)
- OpenAPI: https://raw.githubusercontent.com/steadfast-ly/gearbox-sdk/<commit>/api/openapi.yaml (pinned to the same commit)
- Problem types: https://steadfast-ly.github.io/gearbox-sdk/problems/

Rules that are not negotiable:

1. Use one idempotency key per new Call, and the same key when resending after
   a transient error. `Run`/`run` poll a failed sync wait's `503`; direct
   `CreateCall`/`create_call` callers read its `call_id` and poll or cancel.
   A `failed` Call is terminal: read `charge`, then a new key only for new work.
2. Never invent a base URL, credential, token audience, CA path or alias name,
   or reuse production values elsewhere: read every value per environment from
   configuration and ask the human when one is missing.
3. Branch on the problem code, not the whole `type` URI, `title` or `detail`;
   read the page at the `type` URI while writing the code, not at runtime.
   `429 budget_exceeded`: stop and report; never block until midnight inside a
   request path.
```

## Install the skill

Review the skill file before installing. Prefer a project-level install so the
skill is versioned with the code. No release tag exists yet: pin the skill to
the commit you installed. Replace `<commit>` with the commit SHA from

```bash
git ls-remote https://github.com/steadfast-ly/gearbox-sdk refs/heads/main
```

while pre-release, or a release tag once one exists; never pin `main`. See
[Installing](installing.md) for the same rule.

### Claude Code

Project-level:

```bash
mkdir -p .claude/skills/gearbox
curl -fsSL \
  "https://raw.githubusercontent.com/steadfast-ly/gearbox-sdk/<commit>/skills/gearbox/SKILL.md" \
  -o .claude/skills/gearbox/SKILL.md
```

User-level:

```bash
mkdir -p ~/.claude/skills/gearbox
curl -fsSL \
  "https://raw.githubusercontent.com/steadfast-ly/gearbox-sdk/<commit>/skills/gearbox/SKILL.md" \
  -o ~/.claude/skills/gearbox/SKILL.md
```

### OpenCode

Project-level:

```bash
mkdir -p .opencode/skills/gearbox
curl -fsSL \
  "https://raw.githubusercontent.com/steadfast-ly/gearbox-sdk/<commit>/skills/gearbox/SKILL.md" \
  -o .opencode/skills/gearbox/SKILL.md
```

### Codex-style agents

Codex-style harnesses read `AGENTS.md` (or the project's system prompt). Add
the copy-paste block above to `AGENTS.md`, or include the contents of the
installed `SKILL.md` in the harness's context file. Pin any fetched copy to a
commit or release tag, not `main`.
