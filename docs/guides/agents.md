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
- Skill: https://raw.githubusercontent.com/steadfast-ly/gearbox-sdk/<commit-or-tag>/skills/gearbox/SKILL.md
- OpenAPI: https://github.com/steadfast-ly/gearbox-sdk/blob/main/api/openapi.yaml
- Problem types: https://steadfast-ly.github.io/gearbox-sdk/problems/

Rules that are not negotiable:

1. Use one idempotency key per new Call, and the same key when resending after
   a transient error. Never resend a failed sync wait's `503`; poll its
   `call_id`. A `failed` Call is terminal: read `charge`, then use a new key
   only for new work.
2. Never invent a base URL, credential, token audience, CA path or alias name;
   ask the human for them.
3. Read the page at a problem's `type` URI before acting; do not branch on
   `title`, `detail` or the whole URI. `429 budget_exceeded` waits for the cap.
```

## Install the skill

Review the skill file before installing. Prefer a project-level copy so the
skill is versioned with the code. No release tag exists yet: pin a commit or
tag rather than `main` (see [Installing](installing.md)).

### Claude Code

Project-level:

```bash
mkdir -p .claude/skills/gearbox
cp skills/gearbox/SKILL.md .claude/skills/gearbox/SKILL.md
```

User-level or remote, pinned to a commit or release tag:

```bash
mkdir -p ~/.claude/skills/gearbox
curl -fsSL \
  https://raw.githubusercontent.com/steadfast-ly/gearbox-sdk/<commit-or-tag>/skills/gearbox/SKILL.md \
  -o ~/.claude/skills/gearbox/SKILL.md
```

### OpenCode

```bash
mkdir -p .opencode/skills/gearbox
cp skills/gearbox/SKILL.md .opencode/skills/gearbox/SKILL.md
```

Or fetch the same pinned raw URL into
`.opencode/skills/gearbox/SKILL.md`.

### Codex-style agents

Codex-style harnesses read `AGENTS.md` (or the project's system prompt). Add
the copy-paste block above to `AGENTS.md`, or include the contents of
`skills/gearbox/SKILL.md` in the harness's context file. Pin any fetched copy
to a commit or release tag, not `main`.
