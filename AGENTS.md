# AGENTS.md

Memoir v2.0 is a monorepo composed of two agent skills (`skills/memoir` and `skills/memoir-wiki`) and a single-binary Go web dashboard (`dashboard/`), all operating on a centralized local store under `~/.memoir` (`$MEMOIR_STORE`).

## Layout

- `system_requirements_document_memoir_skill.md`: the SRD, the source of truth for behavior (FR/NFR numbers).
- `SPEC.md`: canonical `~/.memoir` filesystem layout, scope routing, JSON records, and fragment/wikilink rules.
- `skills/memoir/`: session compaction skill (`SKILL.md`, `references/always-on.md`, `scripts/memoir.py` CLI).
- `skills/memoir-wiki/`: cumulative Markdown knowledge compiler skill (`SKILL.md`, `references/schema.md`).
- `dashboard/`: zero-dependency single-binary Go web browser (`memoir-ui`) with `embed.FS` and `fsnotify` SSE live reload.
- `scripts/install.sh`: unified installer for both skills and `memoir-ui`.
- `scripts/uninstall.sh`: manifest-driven uninstaller that rolls back installed skills, `memoir-ui`, and CLI config edits while preserving store data.
- `pyproject.toml`: Python project metadata, `.venv` dev dependencies, and Ruff/pytest configuration.
- `noxfile.py`: on-demand Python 3.11+ compatibility matrix (`mise run test:compat`).
- `mise.toml`: repo build, test, and lint task runner configuration.
- `.pre-commit-config.yaml`: local pre-commit hook configuration (install with `mise run hooks`).
- `test_memoir.py`: self-check for `memoir.py` and `README.md` / `SKILL.md` invariants.
- `scripts/test_install.py`: stdlib test suite for `scripts/install.sh`.

## Rules

- Change the SRD first. Any behavior or layout change updates `system_requirements_document_memoir_skill.md` (and `SPEC.md` if storage/schema changes) before updating skills, CLI, scripts, or `dashboard/`.
- `skills/memoir/scripts/memoir.py` uses only the Python 3.11+ standard library and keeps its PEP 723 header so `uv run` works (NFR-1.1).
- `dashboard/` (`memoir-ui`) MUST compile with `CGO_ENABLED=0` to a single static binary with zero runtime dependencies (NFR-1.2). `memoir` and `memoir-wiki` MUST function identically without `memoir-ui` installed or running (SRD Section 2.1).
- All memory, wiki, and search index data MUST remain strictly local on the user's filesystem (NFR-2.1).
- Fragment filenames are lowercase kebab-case: `decision-*`, `log-*`, `reference-*`, `feedback-*`, or `task-*` with an `.md` extension, plus the single `state-current.md`.
- The LLM never guesses storage paths. It uses only the exact absolute path printed by `memoir.py` (NFR-3.1).
- Releases use bare, 1-based, non-zero-padded CalVer tags (`YYYY.M.N`, e.g., `2026.11.3`, `2027.1.1`), computed by `scripts/next-version.sh` in `.github/workflows/release.yml` (`gh workflow run release.yml --ref main`). Keep version fields out of source skills and `plugin.json`. Stamp packaged skills with the computed tag. Never push release tags by hand.
- Run `mise run lint`, `mise run test`, and `mise run build` (or `python3 test_memoir.py`, `python3 scripts/test_install.py`, and `cd dashboard && go test -race ./...`) before calling a change done.
- Never add AI attribution to commits, PRs, issues, or files.

<!-- memoir:begin -->
## Memory: memoir
- Record decisions with the `memoir` skill. When I choose among alternatives or say "decision:" / "let's go with X", write a decision fragment (`/memoir decision`) without being asked. Don't keep decisions anywhere else.
- Record milestones and blocking errors with `/memoir log`, and external paths or docs with `/memoir reference`.
- When I state a standing preference for how we work (communication, review, structure), record it with `/memoir feedback`.
- After finishing a task step, or before the context gets long, update `/memoir state`.
- When I say "resume" or start a session on unfinished work, run `/memoir reload`.
- When reviewing work delegated to another branch in a sibling worktree, use the key listed by `/memoir reload`. Run `/memoir reload <key>` to include that worktree’s decisions, logs, references, feedback and tasks for this reload.
- To review the delegated task’s goal, blockers, and next action, run `/memoir reload` in its worktree. After the branch merges, use `/memoir adopt <key>` from the receiving worktree to bring those fragments into future reloads. The state snapshot stays with its original worktree.
<!-- memoir:end -->

<!-- memoir-wiki:begin -->
## Project knowledge: memoir-wiki
- For any project knowledge search, including codebase exploration, consult the current project's memoir wiki first if its index exists.
- Run the `memoir-wiki` skill's automatic read-only query directly; delegate it to an Explore subagent only as part of a wider investigation already being delegated. Use its page citations, verify current behavior against the checkout, and continue the search if the wiki is absent or incomplete.
<!-- memoir-wiki:end -->
