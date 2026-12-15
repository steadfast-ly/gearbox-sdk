"""Copy generated raw files MkDocs would otherwise render as pages."""

from __future__ import annotations

import shutil
from pathlib import Path


def on_post_build(config: dict[str, object]) -> None:
    docs_dir = Path(str(config["docs_dir"]))
    site_dir = Path(str(config["site_dir"]))
    for relative in ("skill/SKILL.md", "openapi.yaml"):
        target = site_dir / relative
        target.parent.mkdir(parents=True, exist_ok=True)
        shutil.copyfile(docs_dir / relative, target)
