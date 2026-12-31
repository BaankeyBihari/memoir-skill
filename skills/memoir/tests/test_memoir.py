import hashlib
import json
import os
import re
import shutil
import subprocess
import sys
from datetime import UTC, datetime
from pathlib import Path

import pytest

SCRIPT = Path(__file__).resolve().parents[1] / "scripts/memoir.py"
UTF8 = "utf-8"
FLAG_PRUNE = "--prune"
GIT = shutil.which("git") or "git"


@pytest.fixture
def store(tmp_path, monkeypatch):
    root = tmp_path.resolve() / "store"
    monkeypatch.setenv("MEMOIR_STORE", str(root))
    monkeypatch.setenv("GIT_CONFIG_NOSYSTEM", "1")
    monkeypatch.setenv("GIT_CONFIG_GLOBAL", os.devnull)
    return root


def cli(cwd, *args):
    return subprocess.check_output([sys.executable, SCRIPT, *args], cwd=cwd, text=True).strip()


def git(cwd, *args):
    subprocess.run(
        [GIT, "-c", "user.email=test@example.org", "-c", "user.name=Test", *args],
        cwd=cwd,
        check=True,
        capture_output=True,
    )


def sha8(path):
    return hashlib.sha256(str(path.resolve()).encode()).hexdigest()[:8]


def test_clones_and_worktrees(tmp_path, store):
    origin = tmp_path / "origin"
    git(tmp_path, "init", str(origin))
    git(origin, "commit", "--allow-empty", "-m", "seed")
    for parent, remote in [
        ("work", "git@EXAMPLE.org:Team/Repo.git"),
        ("scratch", "https://user:secret@example.org/team/repo.git"),
    ]:
        dest = tmp_path / parent / "My Clone"
        git(tmp_path, "clone", str(origin), str(dest))
        git(dest, "remote", "set-url", "origin", remote)
        clone_id = "my-clone--" + sha8(dest / ".git")
        clone = store / "repos/example.org__team__repo/clones" / clone_id
        assert cli(dest, "path") == str(clone / "paths/_main")
        assert not clone.exists()
        cli(dest, "init")
        metadata = json.loads((clone / "clone.json").read_text(encoding=UTF8))
        assert metadata["root"] == str(dest.resolve())
        assert datetime.fromisoformat(metadata["last_seen"]).tzinfo
        for checkout, key in [
            (dest / "Worktrees/wt-one", "Worktrees__wt-one"),
            (dest.parent / "wt-two", f"wt-two--{sha8(dest.parent / 'wt-two')}"),
        ]:
            git(dest, "worktree", "add", "--detach", str(checkout))
            sub = checkout / "nested"
            sub.mkdir()
            assert cli(sub, "prompt").splitlines()[-1] == str(clone / "paths" / key / "active")
    assert len(list((store / "repos/example.org__team__repo/clones").iterdir())) == 2


def test_local_fallback(tmp_path, store):
    git(tmp_path, "init")
    key = tmp_path.name.replace("_", "-") + "--" + sha8(tmp_path / ".git")
    assert Path(cli(tmp_path, "path")) == store / "repos" / ("local__" + key) / "clones" / key / "paths/_main"


def test_pin_resolution(tmp_path, store):
    root = tmp_path / "My Notes"
    nested = root / "drafts"
    child = nested / "2026"
    child.mkdir(parents=True)
    alias = tmp_path / "alias"
    alias.symlink_to(root)
    sibling = tmp_path / "My Notes Archive"
    sibling.mkdir()
    workspace = store / "pinned" / ("my-notes--" + sha8(root))
    standalone = store / "standalone" / ("my-notes-archive--" + sha8(sibling))
    standalone_root = store / "standalone" / ("my-notes--" + sha8(root))
    standalone_child = store / "standalone" / ("2026--" + sha8(child))
    assert cli(sibling, "path") == str(standalone)
    for path in (root, alias):
        assert str(workspace) in cli(tmp_path, "pin", path)
    assert json.loads((store / "pinned.json").read_text(encoding=UTF8)) == [str(root.resolve())]
    assert cli(root, "path") == str(standalone_root)
    cli(child, "init")
    assert (standalone_child / "archive").is_dir()
    assert json.loads((workspace / "workspace.json").read_text(encoding=UTF8))["root"] == str(root.resolve())
    assert cli(child, "scope").splitlines() == [str(workspace), str(standalone_child)]
    cli(nested, "pin")
    inner = store / "pinned" / ("drafts--" + sha8(nested))
    assert cli(child, "scope").splitlines() == [str(inner), str(standalone_child)]
    cli(nested, "unpin")
    cli(nested, "unpin")
    assert cli(child, "scope").splitlines() == [str(workspace), str(standalone_child)]
    assert cli(sibling, "path") == str(standalone)
    assert cli(sibling, "scope") == ""
    git(child, "init")
    assert Path(cli(child, "path")).is_relative_to(store / "repos")
    cli(root, "unpin")
    assert Path(cli(root, "path")) == store / "standalone" / workspace.name
    assert workspace.is_dir()


def test_gc(tmp_path, store):
    gone = tmp_path / "deleted"
    live = tmp_path / "live"
    gone.mkdir()
    live.mkdir()
    cli(live, "pin")
    cli(gone, "pin")
    git(gone, "init")
    cli(gone, "init")
    clone = Path(cli(gone, "path")).parents[1]
    wiki = clone.parents[1] / "wiki"
    wiki.mkdir()
    workspace = store / "pinned" / ("deleted--" + sha8(gone))
    live_scope = store / "pinned" / ("live--" + sha8(live))
    gone.rename(tmp_path / "moved")
    standalone = Path(cli(tmp_path, "path"))
    cli(tmp_path, "init")
    for flags in [(), ("--dry-run",), (FLAG_PRUNE,)]:
        assert clone.exists()
        assert workspace.exists()
        out = cli(tmp_path, "gc", *flags)
        assert str(clone) in out
        assert str(workspace) in out
        assert str(live_scope) not in out
    assert not clone.exists()
    assert not workspace.exists()
    assert wiki.is_dir()
    assert standalone.is_dir()
    assert live_scope.is_dir()
    assert cli(tmp_path, "gc", FLAG_PRUNE) == ""


def test_gc_leaves_linked_and_invalid_metadata(tmp_path, store):
    outside = tmp_path / "outside"
    record = outside / "clones/scope/clone.json"
    record.parent.mkdir(parents=True)
    record.write_text(json.dumps({"root": str(tmp_path / "missing")}), encoding=UTF8)
    repos = store / "repos"
    repos.mkdir(parents=True)
    (repos / "linked").symlink_to(outside)
    cli(tmp_path, "gc", FLAG_PRUNE)
    assert record.is_file()
    invalid = store / "pinned/bad/workspace.json"
    invalid.parent.mkdir(parents=True)
    invalid.write_text('{"root": ""}', encoding=UTF8)
    with pytest.raises(subprocess.CalledProcessError):
        cli(tmp_path, "gc", FLAG_PRUNE)
    assert invalid.is_file()


def write(path, text):
    path.write_text(text, encoding=UTF8)


def test_agent_stamp_and_name(tmp_path, monkeypatch, store):
    assert re.fullmatch(r"Agent: \(\d{14}\)", cli(tmp_path, "stamp"))
    monkeypatch.setenv("MEMOIR_AGENT", "code-reviewer")
    assert re.fullmatch(r"Agent: code-reviewer \(\d{14}\)", cli(tmp_path, "stamp"))
    monkeypatch.setenv("MEMOIR_AGENT", "Bad_Name")
    result = subprocess.run([sys.executable, SCRIPT, "prompt"], check=False, cwd=tmp_path, capture_output=True, text=True)
    assert result.returncode == 1
    assert "Invalid MEMOIR_AGENT Bad_Name" in result.stderr
    assert not store.exists()


def test_agent_private_store(tmp_path, monkeypatch, store):
    shared = Path(cli(tmp_path, "path"))
    cli(tmp_path, "init")
    write(shared / "active/state-current.md", "# Session State\n")
    write(shared / "active/decision-shared-one.md", "# Shared\nSupersedes: none\n")
    monkeypatch.setenv("MEMOIR_AGENT", "reviewer")
    private = store / "agents/reviewer" / shared.relative_to(store)
    assert cli(tmp_path, "prompt").splitlines()[-2:] == [f"Shared: {shared / 'active'}", f"Private: {private / 'active'}"]
    assert json.loads((private / "scope.json").read_text(encoding=UTF8))["root"] == str(tmp_path.resolve())
    write(private / "active/state-current.md", "# Session State\n")
    write(private / "active/task-private-one.md", "# Task\n")
    write(private / "active/decision-old.md", "# Old\nSupersedes: none\n")
    # Private supersession archives private files only; the shared decision stays active.
    write(private / "active/decision-new.md", "# New\nSupersedes: decision-old.md, decision-shared-one.md\n")
    cli(tmp_path, "archive", "--superseded")
    assert not (private / "active/decision-old.md").exists()
    assert (shared / "active/decision-shared-one.md").is_file()
    listed = [line.split(". ", 1)[1] for line in cli(tmp_path, "resume").splitlines() if re.match(r"\d+\. ", line)]
    assert listed == [str(p) for p in (
        private / "active/state-current.md",
        shared / "active/decision-shared-one.md",
        private / "active/decision-new.md",
        private / "active/task-private-one.md",
    )]
    monkeypatch.delenv("MEMOIR_AGENT")
    assert not any("agents" in line for line in cli(tmp_path, "resume").splitlines())


def test_log_age_prefers_first_stamp(tmp_path, monkeypatch, store):
    active = Path(cli(tmp_path, "path")) / "active"
    cli(tmp_path, "init")
    today, now = datetime.now().astimezone().date().isoformat(), datetime.now(UTC).strftime("%Y%m%d%H%M%S")
    logs = {
        "log-old-stamp.md": f"Date: {today}\nAgent: (20200101000000)\nAgent: ({now})\n",
        "log-new-stamp.md": f"Date: 2020-01-01\nAgent: a ({now})\n",
        "log-bad-stamp.md": "Date: 2020-01-01\nAgent: (2020)\n",
        "log-future-stamp.md": "Date: 2020-01-01\nAgent: (29991231000000)\n",
    }
    for name, headers in logs.items():
        write(active / name, f"# Log\n{headers}\nBody\n")
    cli(tmp_path, "archive", "--retired")
    assert sorted(p.name for p in active.glob("log-*")) == ["log-future-stamp.md", "log-new-stamp.md"]


def run(cwd, *args):
    return subprocess.run([sys.executable, SCRIPT, *args], check=False, cwd=cwd, capture_output=True, text=True)


def test_store_marker(tmp_path, monkeypatch, store):
    marker = store / "store.json"
    for read_only in (("path",), ("scope",), ("gc",)):
        cli(tmp_path, *read_only)
    assert not marker.exists()
    cli(tmp_path, "init")
    data = json.loads(marker.read_text(encoding=UTF8))
    assert data["schema"] == 2
    assert data["created_by"]
    assert datetime.fromisoformat(data["created_at"]).tzinfo
    before = marker.read_text(encoding=UTF8)
    cli(tmp_path, "prompt")
    assert marker.read_text(encoding=UTF8) == before
    # A pre-marker store is recognized by its layout and backfilled.
    old = tmp_path / "old"
    (old / "repos").mkdir(parents=True)
    monkeypatch.setenv("MEMOIR_STORE", str(old))
    cli(tmp_path, "prompt")
    assert json.loads((old / "store.json").read_text(encoding=UTF8))["schema"] == 2
    # A non-empty foreign folder is refused untouched.
    foreign = tmp_path / "foreign"
    foreign.mkdir()
    write(foreign / "notes.txt", "hi")
    monkeypatch.setenv("MEMOIR_STORE", str(foreign))
    result = run(tmp_path, "init")
    assert result.returncode == 1
    assert "is not a memoir store (no store.json)" in result.stderr
    assert sorted(p.name for p in foreign.iterdir()) == ["notes.txt"]
    # An unknown schema is refused.
    write(old / "store.json", '{"schema": 3}')
    monkeypatch.setenv("MEMOIR_STORE", str(old))
    result = run(tmp_path, "prompt")
    assert result.returncode == 1
    assert "unsupported store.json (schema 3)" in result.stderr


def test_gc_private_orphan(tmp_path, monkeypatch, store):
    gone = tmp_path / "gone"
    gone.mkdir()
    monkeypatch.setenv("MEMOIR_AGENT", "reviewer")
    private = store / "agents/reviewer" / Path(cli(gone, "path")).relative_to(store)
    cli(gone, "init")
    assert private.is_dir()
    gone.rename(tmp_path / "moved")
    assert str(private) in cli(tmp_path, "gc", FLAG_PRUNE)
    assert not private.exists()
