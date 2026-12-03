#!/usr/bin/env python3
"""Worktree 隔离端到端验收测试：真实编译 eicode 二进制 + PTY + 本地脚本化 OpenAI SSE 服务。

运行方式：
    python3 -m unittest -v tests/e2e_worktree.py
"""

import errno
import fcntl
import json
import os
import pty
import re
import select
import shutil
import struct
import subprocess
import sys
import tempfile
import termios
import time
import unittest
from contextlib import contextmanager
from datetime import datetime, timedelta, timezone
from pathlib import Path

TESTS_DIR = Path(__file__).resolve().parent
if str(TESTS_DIR) not in sys.path:
    sys.path.insert(0, str(TESTS_DIR))

from e2e_compact import ROOT, fake_provider, output


ANSI_RE = re.compile(rb"\x1b\[[0-9;?]*[ -/]*[@-~]|\x1b\][^\x07]*\x07")


def zh(text: str) -> bytes:
    return text.encode("utf-8")


def call_tool(name: str, args: dict, call_id: str):
    return {
        "tool_calls": [{
            "id": call_id,
            "index": 0,
            "type": "function",
            "function": {"name": name, "arguments": json.dumps(args)},
        }]
    }, "tool_calls"


def git(cwd: Path, *args: str) -> str:
    env = {
        **os.environ,
        "GIT_AUTHOR_NAME": "e2e-tester",
        "GIT_AUTHOR_EMAIL": "e2e@example.com",
        "GIT_COMMITTER_NAME": "e2e-tester",
        "GIT_COMMITTER_EMAIL": "e2e@example.com",
    }
    res = subprocess.run(
        ["git", "-C", str(cwd), *args],
        env=env,
        check=True,
        stdout=subprocess.PIPE,
        stderr=subprocess.PIPE,
        text=True,
    )
    return res.stdout.strip()


def init_git_repo(repo: Path) -> None:
    repo.mkdir(parents=True, exist_ok=True)
    git(repo, "init", "-b", "main")
    (repo / "README.md").write_text("# E2E Worktree Repo\n", encoding="utf-8")
    git(repo, "add", "README.md")
    git(repo, "commit", "-m", "initial commit")


class WorktreeTerminal:
    """支持额外 CLI 参数、原始按键发送、去 ANSI 屏检与退出后 stderr 捕获的 PTY 终端。"""

    def __init__(self, binary: Path, home: Path, cwd: Path, config: Path, extra_args=None, extra_env=None):
        self.screen = b""
        env = {
            **os.environ,
            "HOME": str(home),
            "TERM": "xterm-256color",
            "EICODE_API_KEY": "local-test-key",
            **(extra_env or {}),
        }
        argv = [str(binary), "--config", str(config), *(extra_args or [])]
        self.fd, slave = pty.openpty()
        try:
            fcntl.ioctl(slave, termios.TIOCSWINSZ, struct.pack("HHHH", 36, 120, 0, 0))
            self.process = subprocess.Popen(
                argv,
                cwd=str(cwd),
                env=env,
                stdin=slave,
                stdout=slave,
                stderr=slave,
                start_new_session=True,
            )
        except BaseException:
            os.close(self.fd)
            raise
        finally:
            os.close(slave)

    def plain(self) -> bytes:
        return ANSI_RE.sub(b"", self.screen)

    def _drain_once(self, wait_s: float) -> bool:
        if not select.select([self.fd], [], [], wait_s)[0]:
            return False
        try:
            data = os.read(self.fd, 65536)
        except OSError as exc:
            if exc.errno != errno.EIO:
                raise
            return False
        if not data:
            return False
        self.screen = (self.screen + data)[-131072:]
        return True

    def poll_until(self, predicate, timeout: float = 12.0):
        end = time.monotonic() + timeout
        while True:
            val = predicate()
            if val:
                return val
            remaining = end - time.monotonic()
            if remaining <= 0:
                return None
            self._drain_once(min(0.05, remaining))

    def wait_for(self, predicate, description: str, timeout: float = 12.0):
        val = self.poll_until(predicate, timeout=timeout)
        if val:
            return val
        tail = self.plain()[-2000:].decode("utf-8", errors="replace")
        raise AssertionError(f"Timed out waiting for {description}; plain tail:\n{tail}")

    def send(self, text: str) -> None:
        os.write(self.fd, text.encode("utf-8") + b"\r")

    def send_raw(self, raw: bytes) -> None:
        os.write(self.fd, raw)

    def wait_exit(self, timeout: float = 12.0) -> int:
        end = time.monotonic() + timeout
        while time.monotonic() < end:
            self._drain_once(0.05)
            rc = self.process.poll()
            if rc is not None:
                # 再短暂排空残余 PTY 缓冲（含退出后 stderr 提示行）
                drain_end = time.monotonic() + 0.3
                while time.monotonic() < drain_end:
                    if not self._drain_once(0.05):
                        break
                return rc
        raise AssertionError(f"Process did not exit within {timeout}s; plain tail:\n"
                             f"{self.plain()[-1500:].decode('utf-8', errors='replace')}")

    def close(self) -> None:
        try:
            if self.process.poll() is None:
                self.process.terminate()
                try:
                    self.process.wait(timeout=2)
                except subprocess.TimeoutExpired:
                    self.process.kill()
                    self.process.wait(timeout=2)
        finally:
            os.close(self.fd)


class ScriptedWorktreeModel:
    """根据用户输入与工具结果推进剧本化对话，并记录完整请求供断言。"""

    def __init__(self, main_repo: Path | None = None):
        self.main_repo = main_repo
        self.requests: list[dict] = []

    def reply(self, body: dict):
        self.requests.append(body)
        msgs = body["messages"]
        last = msgs[-1]
        prompt = next(
            (m["content"] for m in reversed(msgs)
             if m["role"] == "user" and not str(m.get("content", "")).startswith("<system-reminder>")
             and not str(m.get("content", "")).startswith("<env>")),
            "",
        )

        # 场景 A：检查 Worktree 隔离写入 + 越界写主仓库
        if prompt == "write inside worktree":
            if last["role"] == "tool":
                return output("WTWRITEDONE")
            return call_tool("write", {"path": "wt_only.txt", "content": "isolated content\n"}, "call_wt_write")

        if prompt == "try escape to main repo":
            if last["role"] == "tool":
                return output("ESCAPEDONE")
            assert self.main_repo is not None
            return call_tool("write", {"path": str(self.main_repo / "escaped.txt"), "content": "bad\n"}, "call_escape")

        # 场景 B：LLM 先尝试非法路径穿越进入 Worktree，再正常进入并写入文件
        if prompt == "llm enter and write":
            if last["role"] == "tool":
                cid = last.get("tool_call_id")
                if cid == "call_bad_enter":
                    return call_tool("enter_worktree", {"name": "llm-wt"}, "call_good_enter")
                if cid == "call_good_enter":
                    return call_tool("write", {"path": "agent_work.txt", "content": "hello from llm\n"}, "call_llm_write")
                if cid == "call_llm_write":
                    return output("LLMENTERWRITEDONE")
            return call_tool("enter_worktree", {"name": "../evil"}, "call_bad_enter")

        # 场景 C：LLM 调用 exit_worktree(remove) 触发脏区确认卡
        if prompt == "llm exit remove":
            if last["role"] == "tool":
                return output("LLMEXITDONE")
            return call_tool("exit_worktree", {"action": "remove"}, "call_llm_exit")

        return output("WORKTREEE2EOK")


class WorktreeE2E(unittest.TestCase):
    @classmethod
    def setUpClass(cls):
        cls._bin_dir = tempfile.TemporaryDirectory(prefix="eicode-wt-bin-")
        cls.binary = Path(cls._bin_dir.name) / "eicode"
        subprocess.run(
            ["go", "build", "-o", str(cls.binary), "./cmd/eicode"],
            cwd=str(ROOT),
            check=True,
        )

    @classmethod
    def tearDownClass(cls):
        cls._bin_dir.cleanup()

    def setUp(self):
        self._tmp = tempfile.TemporaryDirectory(prefix="eicode-wt-e2e-")
        base = Path(self._tmp.name)
        self.home = base / "home"
        self.sandbox_tmp = base / "sandbox-tmp"
        self.repo = base / "repo"
        self.home.mkdir()
        (self.home / ".eicode").mkdir()
        self.sandbox_tmp.mkdir()
        init_git_repo(self.repo)
        self.config = self.home / ".eicode" / "config.yaml"
        self.model = ScriptedWorktreeModel(main_repo=self.repo)
        self.base_url = self.enterContext(fake_provider(self.model))
        self.config.write_text(
            f"provider: openai\nmodel: e2e-fixture\nbase_url: {self.base_url}\n"
            "log:\n  dev: off\nsession_summary:\n  enabled: false\n",
            encoding="utf-8",
        )
        self.addCleanup(self._tmp.cleanup)

    def _base_env(self) -> dict:
        return {"TMPDIR": str(self.sandbox_tmp)}

    @contextmanager
    def launch(self, cwd: Path | None = None, extra_args=None, extra_env=None):
        env = {**self._base_env(), **(extra_env or {})}
        term = WorktreeTerminal(
            self.binary,
            self.home,
            cwd or self.repo,
            self.config,
            extra_args=extra_args,
            extra_env=env,
        )
        try:
            term.wait_for(
                lambda: (
                    zh("就绪") in term.plain()
                    or zh("未信任") in term.plain()
                    or zh("已恢复会话") in term.plain()
                ),
                "initial TUI render",
            )
            yield term
        finally:
            term.close()

    def archives(self) -> list[Path]:
        projects = self.home / ".eicode" / "projects"
        if not projects.exists():
            return []
        return sorted(projects.glob("*/session-*.jsonl"))

    def records(self, path: Path) -> list[dict]:
        return [json.loads(line) for line in path.read_text(encoding="utf-8").splitlines() if line.strip()]

    def wait_prompt_ready(self, term: WorktreeTerminal) -> None:
        # 略等一帧确保 TUI 输入框已就绪
        time.sleep(0.15)

    def test_cli_non_git_error_and_resume_works(self):
        non_git = Path(self._tmp.name) / "plain-dir"
        non_git.mkdir()
        env = {**os.environ, "HOME": str(self.home), "EICODE_API_KEY": "local-test-key", **self._base_env()}
        res = subprocess.run(
            [str(self.binary), "--config", str(self.config), "--worktree", "feat"],
            cwd=str(non_git),
            env=env,
            stdout=subprocess.PIPE,
            stderr=subprocess.PIPE,
            text=True,
            timeout=10,
        )
        self.assertNotEqual(res.returncode, 0, "非 Git 目录传入 --worktree 应非零退出")
        self.assertTrue("Git" in res.stderr or "git" in res.stderr.lower(), res.stderr)

        # 非 Git 目录 --resume 应正常启动并支持 /exit
        with self.launch(cwd=non_git, extra_args=["--resume"]) as term:
            self.wait_prompt_ready(term)
            term.send("/exit")
            self.assertEqual(term.wait_exit(), 0)

    def test_cli_worktree_startup_env_init_hooks_and_clean_exit(self):
        # 准备 AGENTS.md、未追踪文件、缓存目录与两层配置（含项目级 worktree.yaml 与 hooks.yaml）
        (self.repo / "AGENTS.md").write_text("MAIN_AGENTS_SENTINEL\n", encoding="utf-8")
        git(self.repo, "add", "AGENTS.md")
        git(self.repo, "commit", "-m", "add AGENTS.md")

        (self.repo / ".env").write_text("SECRET=copied_ok\n", encoding="utf-8")
        (self.repo / "vendor_cache").mkdir()
        (self.repo / "vendor_cache" / "pkg.txt").write_text("cached\n", encoding="utf-8")
        post_marker = Path(self._tmp.name) / "post_create_ran.txt"
        (self.repo / ".eicode").mkdir()
        (self.repo / ".eicode" / "worktree.yaml").write_text(
            "copy:\n  - .env\nsymlink:\n  - vendor_cache\n"
            f"post_create:\n  - cmd: \"printf '%s|%s' \\\"$EICODE_WORKTREE_NAME\\\" \\\"$EICODE_WORKTREE_PATH\\\" > '{post_marker}'\"\n",
            encoding="utf-8",
        )
        (self.repo / ".eicode" / "hooks.yaml").write_text(
            "hooks:\n  - id: repo-hook\n    event: user_prompt_submit\n"
            "    action: [{ type: inject, text: \"E2E_REPO_HOOK_FIRED\" }]\n",
            encoding="utf-8",
        )
        git(self.repo, "add", ".eicode/hooks.yaml")
        git(self.repo, "commit", "-m", "add project hooks")

        # 先在主仓库按 t 信任项目，使托管 Worktree 继承信任并执行项目级 post_create 与 hooks.yaml
        with self.launch() as trust_term:
            trust_term.wait_for(lambda: zh("未信任") in trust_term.plain(), "trust prompt for AGENTS.md")
            trust_term.send_raw(b"t")
            trust_term.wait_for(lambda: zh("已信任") in trust_term.plain(), "trust main repo")
            trust_term.send("/exit")
            self.assertEqual(trust_term.wait_exit(), 0)

        # 使用 --worktree feat-a 启动
        with self.launch(extra_args=["--worktree", "feat-a"]) as term:
            term.wait_for(lambda: b"wt:feat-a" in term.plain(), "worktree badge on startup")
            wt_path = (self.repo / ".eicode" / "worktrees" / "feat-a").resolve()
            self.assertTrue(wt_path.is_dir())

            # .git/info/exclude 生效，不污染 .gitignore，主仓库无未追踪工作区目录
            exclude = (self.repo / ".git" / "info" / "exclude").read_text(encoding="utf-8")
            self.assertIn(".eicode/worktrees/", exclude)
            self.assertFalse((self.repo / ".gitignore").exists())
            status_lines = [l for l in git(self.repo, "status", "--porcelain").splitlines() if ".eicode/worktrees" in l]
            self.assertEqual(status_lines, [], "托管 Worktree 目录不得出现在主仓库 git status")

            # copy / symlink / post_create 全部生效
            self.assertTrue((wt_path / ".env").is_file() and not (wt_path / ".env").is_symlink())
            self.assertEqual((wt_path / ".env").read_text(encoding="utf-8"), "SECRET=copied_ok\n")
            self.assertTrue((wt_path / "vendor_cache").is_symlink())
            self.assertTrue(post_marker.exists(), "受信任主仓库的项目级 post_create 应已执行")
            self.assertIn("feat-a|", post_marker.read_text(encoding="utf-8"))

            # 1) 验证 /status 展示主仓库与当前 Worktree
            term.send("/status")
            term.wait_for(lambda: zh("主仓库") in term.plain() and b"eicode/feat-a" in term.plain(), "/status worktree info")

            # 2) 首轮请求：验证 <env> 指向 Worktree 路径与分支 eicode/feat-a，hooks 生效，且 write 落在 Worktree 内
            term.send("write inside worktree")
            term.wait_for(lambda: b"WTWRITEDONE" in term.plain(), "write inside worktree reply")
            first_req_text = json.dumps(self.model.requests[0], ensure_ascii=False)
            self.assertIn(str(wt_path), first_req_text, "首轮 <env> 必须包含活跃 Worktree 路径")
            self.assertIn("eicode/feat-a", first_req_text, "首轮 <env> 必须包含 Worktree 分支")
            self.assertIn("E2E_REPO_HOOK_FIRED", first_req_text, "托管 Worktree 继承信任后项目级 hooks 应生效")
            self.assertTrue((wt_path / "wt_only.txt").exists())
            self.assertFalse((self.repo / "wt_only.txt").exists())

            # 3) 验证沙箱隔离：尝试写主仓库绝对路径会触发工作区外权限审批，按 n 拒绝后主仓库文件未被创建
            term.send("try escape to main repo")
            term.wait_for(lambda: zh("权限") in term.plain() or zh("工作区") in term.plain(), "sandbox approval prompt for main repo write")
            term.send_raw(b"n")
            term.wait_for(lambda: b"ESCAPEDONE" in term.plain(), "escape denied reply")
            self.assertFalse((self.repo / "escaped.txt").exists(), "越界写主仓库必须被拦截")

            # 4) 清理掉测试生成的所有未追踪文件，使 Worktree 回到完全干净状态再 /exit
            for name in ("wt_only.txt", ".env", "vendor_cache"):
                p = wt_path / name
                if p.is_symlink() or p.is_file():
                    p.unlink()
            term.send("/exit")
            self.assertEqual(term.wait_exit(), 0)
            self.assertNotIn(zh("已保留 Worktree"), term.plain())

        # 干净退出后：目录与分支被静默清理，JSONL 末条为 worktree: exit(removed)
        self.assertFalse((self.repo / ".eicode" / "worktrees" / "feat-a").exists())
        branches = git(self.repo, "branch", "--list", "eicode/feat-a")
        self.assertEqual(branches, "")
        arches = self.archives()
        self.assertEqual(len(arches), 1)
        wt_recs = [r for r in self.records(arches[0]) if r.get("type") == "worktree"]
        self.assertGreaterEqual(len(wt_recs), 2)
        self.assertEqual(wt_recs[-1]["action"], "exit")
        self.assertEqual(wt_recs[-1]["cleanup"], "removed")

    def test_slash_commands_exit_protection_card_and_prune(self):
        with self.launch() as term:
            self.wait_prompt_ready(term)
            # 1. /wt enter protect-wt
            term.send("/wt enter protect-wt")
            term.wait_for(lambda: b"wt:protect-wt" in term.plain(), "enter protect-wt badge")
            wt_path = (self.repo / ".eicode" / "worktrees" / "protect-wt").resolve()

            # 制造脏文件并检查 /wt list
            (wt_path / "dirty.txt").write_text("uncommitted\n", encoding="utf-8")
            term.send("/wt list")
            term.wait_for(lambda: b"protect-wt" in term.plain() and b"eicode/protect-wt" in term.plain(), "/wt list output")

            # 2. /wt exit 弹保护确认卡 → Esc 取消仍留在 Worktree
            term.send("/wt exit")
            term.wait_for(lambda: zh("退出 Worktree 保护确认") in term.plain(), "exit protection card")
            term.send_raw(b"\x1b")
            term.wait_for(lambda: zh("已取消 Worktree 操作") in term.plain(), "Esc cancels exit card")
            self.assertTrue(wt_path.exists())

            # 3. /wt exit → 按 k 保留目录与分支并切回主仓库
            term.send("/wt exit")
            term.wait_for(lambda: zh("Worktree 退出确认") in term.plain(), "exit card before k")
            term.send_raw(b"k")
            term.wait_for(lambda: zh("已退出 Worktree protect-wt") in term.plain(), "kept exit done")
            self.assertTrue(wt_path.exists())

            # 4. 复用进入 protect-wt → 提交改动 → /wt exit → 单按 b 删除目录但保留分支
            term.send("/wt enter protect-wt")
            term.wait_for(lambda: zh("已复用并进入") in term.plain(), "re-enter kept worktree")
            git(wt_path, "add", "dirty.txt")
            git(wt_path, "commit", "-m", "commit work in protect-wt")
            term.send("/wt exit")
            term.wait_for(lambda: zh("领先 1 提交") in term.plain(), "ahead exit card")
            term.send_raw(b"b")
            term.wait_for(lambda: zh("已删目录、保留分支") in term.plain(), "branch_kept exit done")
            self.assertFalse(wt_path.exists())
            self.assertIn("eicode/protect-wt", git(self.repo, "branch", "--list", "eicode/protect-wt"))

            # 5. 同名重入已保留分支 → /wt exit 必须依然弹确认卡（回归验证 rc_79312a77）→ 重复按 d 不误删，按 y 强删
            term.send("/wt enter protect-wt")
            term.wait_for(lambda: b"wt:protect-wt" in term.plain() and zh("已创建并进入") in term.plain(), "re-enter kept branch")
            term.send("/wt exit")
            term.wait_for(lambda: zh("领先 1 提交") in term.plain(), "re-entered kept branch still detects ahead=1")
            term.send_raw(b"d")
            term.wait_for(lambda: zh("请按 y 确认") in term.plain(), "second-stage d confirm")
            # 重复按 d 不得确认
            term.send_raw(b"d")
            time.sleep(0.15)
            self.assertTrue(wt_path.exists(), "重复按 d 不应触发强删")
            # 按独立确认键 y 强删目录与分支
            term.send_raw(b"y")
            term.wait_for(lambda: zh("已清理目录与分支") in term.plain(), "force delete confirmed with y")
            self.assertFalse(wt_path.exists())
            self.assertEqual(git(self.repo, "branch", "--list", "eicode/protect-wt"), "")

            # 6. /wt prune 清理超期且干净的托管 Worktree
            term.send("/wt enter stale-wt")
            term.wait_for(lambda: b"wt:stale-wt" in term.plain(), "enter stale-wt")
            stale_path = (self.repo / ".eicode" / "worktrees" / "stale-wt").resolve()
            (stale_path / "temp.txt").write_text("tmp\n", encoding="utf-8")
            term.send("/wt exit")
            term.wait_for(lambda: zh("Worktree 退出确认") in term.plain(), "exit card for stale-wt")
            term.send_raw(b"k")
            term.wait_for(lambda: zh("已退出 Worktree stale-wt") in term.plain(), "keep stale-wt")
            (stale_path / "temp.txt").unlink()
            # 回写 .meta/stale-wt.json 为 10 天前
            meta_file = self.repo / ".eicode" / "worktrees" / ".meta" / "stale-wt.json"
            meta = json.loads(meta_file.read_text(encoding="utf-8"))
            meta["last_active_at"] = (datetime.now(timezone.utc) - timedelta(days=10)).isoformat().replace("+00:00", "Z")
            meta_file.write_text(json.dumps(meta, indent=2), encoding="utf-8")

            term.send("/wt prune")
            term.wait_for(lambda: zh("删除 1 个") in term.plain() and b"stale-wt" in term.plain(), "/wt prune removed stale-wt")
            self.assertFalse(stale_path.exists())

            term.send("/exit")
            self.assertEqual(term.wait_exit(), 0)

    def test_llm_enter_and_exit_worktree_tools_with_interactive_confirm(self):
        with self.launch() as term:
            self.wait_prompt_ready(term)
            # 切到 yolo 模式：验证即便在 yolo 档，脏 Worktree 调用 exit_worktree(remove) 也必须弹出用户确认卡
            term.send("/mode yolo")
            term.wait_for(lambda: b"yolo" in term.plain(), "yolo mode enabled")

            # Turn 1：模型先尝试 ../evil 被拒绝，再正常 enter_worktree("llm-wt") 并在隔离区写文件
            term.send("llm enter and write")
            term.wait_for(lambda: b"LLMENTERWRITEDONE" in term.plain(), "llm enter+write done")
            wt_path = (self.repo / ".eicode" / "worktrees" / "llm-wt").resolve()
            self.assertTrue((wt_path / "agent_work.txt").exists())
            self.assertFalse((self.repo / "agent_work.txt").exists())
            # 验证工具结果与模型提醒链路
            req_dump = json.dumps(self.model.requests, ensure_ascii=False)
            self.assertIn("llm-wt", req_dump)
            self.assertIn("Working directory has switched to an isolated Git worktree", req_dump)

            # Turn 2：模型调用 exit_worktree(action="remove") → 脏 Worktree 挂起弹确认卡 → 用户按 k 保留
            term.send("llm exit remove")
            term.wait_for(lambda: zh("Worktree 退出确认") in term.plain(), "interactive exit_worktree confirm card")
            term.send_raw(b"k")
            term.wait_for(lambda: b"LLMEXITDONE" in term.plain(), "llm exit_worktree completed after k")
            self.assertTrue((wt_path / "agent_work.txt").exists(), "按 k 后隔离区改动必须保留")
            self.assertIn("cleanup=kept", json.dumps(self.model.requests[-1], ensure_ascii=False))

            term.send("/exit")
            self.assertEqual(term.wait_exit(), 0)

    def test_dirty_exit_draft_vs_archived_resume_conflict_and_missing_fallback(self):
        # 1. 未归档草稿 + 脏文件退出：提示使用 --worktree draft-wt（非 --resume）
        with self.launch(extra_args=["--worktree", "draft-wt"]) as term:
            term.wait_for(lambda: b"wt:draft-wt" in term.plain(), "enter draft-wt")
            draft_wt = (self.repo / ".eicode" / "worktrees" / "draft-wt").resolve()
            (draft_wt / "draft_dirty.txt").write_text("dirty draft\n", encoding="utf-8")
            term.send("/exit")
            self.assertEqual(term.wait_exit(), 0)
            plain_out = term.plain().decode("utf-8", errors="replace")
            self.assertIn("--worktree draft-wt", plain_out)
            self.assertNotIn("eicode --resume", plain_out)

        # 2. 已归档会话 + 脏文件退出：提示 eicode --resume，目录与分支保留，JSONL 末条为 enter
        with self.launch(extra_args=["--worktree", "resume-wt"]) as term:
            term.wait_for(lambda: b"wt:resume-wt" in term.plain(), "enter resume-wt")
            resume_wt = (self.repo / ".eicode" / "worktrees" / "resume-wt").resolve()
            term.send("hello worktree session")
            term.wait_for(lambda: b"WORKTREEE2EOK" in term.plain(), "archived first turn")
            (resume_wt / "wip.txt").write_text("work in progress\n", encoding="utf-8")
            term.send("/exit")
            self.assertEqual(term.wait_exit(), 0)
            plain_out = term.plain().decode("utf-8", errors="replace")
            self.assertIn("已保留 Worktree resume-wt", plain_out)
            self.assertIn("eicode --resume", plain_out)

        arches = self.archives()
        self.assertEqual(len(arches), 1)
        recs = self.records(arches[0])
        session_id = recs[0]["id"]
        wt_recs = [r for r in recs if r.get("type") == "worktree"]
        self.assertEqual(wt_recs[-1]["action"], "enter")
        self.assertEqual(wt_recs[-1]["name"], "resume-wt")

        # 3. --resume <前缀> + 不同 --worktree other-wt：冲突报错退出
        env = {**os.environ, "HOME": str(self.home), "EICODE_API_KEY": "local-test-key", **self._base_env()}
        conflict = subprocess.run(
            [str(self.binary), "--config", str(self.config), "--resume", session_id[:6], "--worktree", "other-wt"],
            cwd=str(self.repo),
            env=env,
            stdout=subprocess.PIPE,
            stderr=subprocess.PIPE,
            text=True,
            timeout=10,
        )
        self.assertNotEqual(conflict.returncode, 0, "--resume 与不同 --worktree 应冲突报错")
        self.assertIn("resume-wt", conflict.stderr)

        # 4. --resume <前缀>：自动恢复到 resume-wt
        with self.launch(extra_args=["--resume", session_id[:6]]) as term:
            term.wait_for(lambda: b"wt:resume-wt" in term.plain() and zh("已恢复到 Worktree resume-wt") in term.plain(),
                          "auto-restore resume-wt on --resume")
            term.send("/exit")
            self.assertEqual(term.wait_exit(), 0)

        # 5. 外部删除 Worktree 目录后 --resume：优雅回退主仓库并提示已不存在
        shutil.rmtree(resume_wt)
        with self.launch(extra_args=["--resume", session_id[:6]]) as term:
            term.wait_for(lambda: zh("已不存在") in term.plain() and zh("已回到主仓库") in term.plain(),
                          "graceful fallback when worktree dir deleted externally")
            term.send("/exit")
            self.assertEqual(term.wait_exit(), 0)


if __name__ == "__main__":
    unittest.main()
