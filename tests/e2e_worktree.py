#!/usr/bin/env python3
"""Worktree 隔离端到端验收测试：真实编译 eicode 二进制 + PTY + 本地脚本化 OpenAI SSE 服务。

运行方式：
    python3 -m unittest -v tests/e2e_worktree.py
"""

import codecs
import difflib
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
import unicodedata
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


def build_isolated_env(home: Path, sandbox_tmp: Path, gitconfig: Path, extra_env=None) -> dict:
    """构造与宿主 Git 全局/系统配置完全隔离的进程环境（夹具与被测 CLI 共用）。"""
    env = {}
    for k, v in os.environ.items():
        if k in ("GIT_CONFIG", "GIT_CONFIG_GLOBAL", "GIT_CONFIG_SYSTEM", "GIT_CONFIG_PARAMETERS", "GIT_CONFIG_COUNT"):
            continue
        if k.startswith("GIT_CONFIG_KEY_") or k.startswith("GIT_CONFIG_VALUE_"):
            continue
        env[k] = v
    env.update({
        "HOME": str(home),
        "XDG_CONFIG_HOME": str(home / ".config"),
        "TMPDIR": str(sandbox_tmp),
        "GIT_CONFIG_GLOBAL": str(gitconfig),
        "GIT_CONFIG_NOSYSTEM": "1",
        "GIT_TERMINAL_PROMPT": "0",
        "GIT_AUTHOR_NAME": "e2e-tester",
        "GIT_AUTHOR_EMAIL": "e2e@example.com",
        "GIT_COMMITTER_NAME": "e2e-tester",
        "GIT_COMMITTER_EMAIL": "e2e@example.com",
        "EICODE_API_KEY": "local-test-key",
    })
    if extra_env:
        env.update(extra_env)
    return env


def run_git(cwd: Path, env: dict, *args: str) -> str:
    res = subprocess.run(
        ["git", "-C", str(cwd), *args],
        env=env,
        check=True,
        stdout=subprocess.PIPE,
        stderr=subprocess.PIPE,
        text=True,
    )
    return res.stdout.strip()


def find_tool_result(requests: list[dict], call_id: str) -> str:
    for req in requests:
        for msg in req.get("messages", []):
            if msg.get("role") == "tool" and msg.get("tool_call_id") == call_id:
                return str(msg.get("content", ""))
    raise AssertionError(f"Tool result for call_id={call_id!r} not found in {len(requests)} requests")


class VT100Screen:
    """轻量级纯标准库 VT100 屏幕网格，正确还原 go-tui 单元格差量重绘并支持宽字符。"""

    def __init__(self, rows: int = 36, cols: int = 120):
        self.rows = rows
        self.cols = cols
        self.grid = [[" "] * cols for _ in range(rows)]
        self.r = 0
        self.c = 0
        self._decoder = codecs.getincrementaldecoder("utf-8")("replace")
        self._state = "normal"  # normal | esc | csi | osc | osc_esc
        self._buf = ""

    def _clear_all(self) -> None:
        self.grid = [[" "] * self.cols for _ in range(self.rows)]

    def _clear_line(self, mode: int) -> None:
        row = self.grid[self.r]
        if mode == 0:
            for i in range(self.c, self.cols):
                row[i] = " "
        elif mode == 1:
            for i in range(0, min(self.c + 1, self.cols)):
                row[i] = " "
        elif mode == 2:
            self.grid[self.r] = [" "] * self.cols

    def _scroll_up(self) -> None:
        self.grid.pop(0)
        self.grid.append([" "] * self.cols)

    def _put_char(self, ch: str) -> None:
        width = 2 if unicodedata.east_asian_width(ch) in ("W", "F") else 1
        if self.c + width > self.cols:
            self.c = 0
            if self.r + 1 >= self.rows:
                self._scroll_up()
            else:
                self.r += 1
        row = self.grid[self.r]
        # 若覆盖了宽字符的右半格，清空其左半格；若覆盖了宽字符左半格，清空其右半格
        if row[self.c] == "" and self.c > 0:
            row[self.c - 1] = " "
        row[self.c] = ch
        if width == 2 and self.c + 1 < self.cols:
            if row[self.c + 1] != "" and self.c + 2 < self.cols and row[self.c + 2] == "":
                row[self.c + 2] = " "
            row[self.c + 1] = ""
        elif self.c + 1 < self.cols and row[self.c + 1] == "":
            row[self.c + 1] = " "
        self.c = min(self.cols, self.c + width)

    def _handle_csi(self, params: str, final: str) -> None:
        if params.startswith("?"):
            if final in ("h", "l") and "1049" in params[1:].split(";"):
                self._clear_all()
                self.r = 0
                self.c = 0
            return
        nums = [int(p) if p.isdigit() else 0 for p in params.split(";")] if params else []
        n0 = nums[0] if nums else 0
        if final in ("H", "f"):
            row = (nums[0] if len(nums) >= 1 and nums[0] > 0 else 1) - 1
            col = (nums[1] if len(nums) >= 2 and nums[1] > 0 else 1) - 1
            self.r = max(0, min(self.rows - 1, row))
            self.c = max(0, min(self.cols - 1, col))
        elif final == "A":
            self.r = max(0, self.r - (n0 or 1))
        elif final == "B":
            self.r = min(self.rows - 1, self.r + (n0 or 1))
        elif final == "C":
            self.c = min(self.cols - 1, self.c + (n0 or 1))
        elif final == "D":
            self.c = max(0, self.c - (n0 or 1))
        elif final == "G":
            self.c = max(0, min(self.cols - 1, (n0 or 1) - 1))
        elif final == "J":
            if n0 == 2 or n0 == 3:
                self._clear_all()
            elif n0 == 0:
                self._clear_line(0)
                for rr in range(self.r + 1, self.rows):
                    self.grid[rr] = [" "] * self.cols
            elif n0 == 1:
                self._clear_line(1)
                for rr in range(0, self.r):
                    self.grid[rr] = [" "] * self.cols
        elif final == "K":
            self._clear_line(n0)

    def feed(self, data: bytes) -> None:
        text = self._decoder.decode(data)
        for ch in text:
            if self._state == "normal":
                if ch == "\x1b":
                    self._state = "esc"
                elif ch == "\r":
                    self.c = 0
                elif ch == "\n":
                    if self.r + 1 >= self.rows:
                        self._scroll_up()
                    else:
                        self.r += 1
                elif ch == "\b":
                    self.c = max(0, self.c - 1)
                elif ch == "\t":
                    self.c = min(self.cols - 1, ((self.c // 8) + 1) * 8)
                elif ord(ch) >= 0x20:
                    self._put_char(ch)
            elif self._state == "esc":
                if ch == "[":
                    self._state = "csi"
                    self._buf = ""
                elif ch == "]":
                    self._state = "osc"
                else:
                    self._state = "normal"
            elif self._state == "csi":
                if 0x40 <= ord(ch) <= 0x7E:
                    self._handle_csi(self._buf, ch)
                    self._state = "normal"
                else:
                    self._buf += ch
            elif self._state == "osc":
                if ch == "\x07":
                    self._state = "normal"
                elif ch == "\x1b":
                    self._state = "osc_esc"
            elif self._state == "osc_esc":
                self._state = "normal"

    def lines(self) -> list[str]:
        return ["".join(row).rstrip() for row in self.grid]


class WorktreeTerminal:
    """支持额外 CLI 参数、VT100 帧差量增量游标、原始按键发送与退出后 stderr 捕获的 PTY 终端。"""

    def __init__(self, binary: Path, cwd: Path, config: Path, env: dict, extra_args=None):
        self.screen = bytearray()
        self.vt = VT100Screen(rows=36, cols=120)
        self._prev_lines = self.vt.lines()
        self.delta_log: list[str] = []
        proc_env = {**env, "TERM": "xterm-256color"}
        argv = [str(binary), "--config", str(config), *(extra_args or [])]
        self.fd, slave = pty.openpty()
        try:
            fcntl.ioctl(slave, termios.TIOCSWINSZ, struct.pack("HHHH", 36, 120, 0, 0))
            self.process = subprocess.Popen(
                argv,
                cwd=str(cwd),
                env=proc_env,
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
        text = "\n".join(self.vt.lines()) + "\n" + "\n".join(self.delta_log)
        return text.encode("utf-8")

    def plain_since(self, marker: tuple[int, int]) -> bytes:
        delta_idx, raw_offset = marker
        parts = list(self.delta_log[delta_idx:])
        raw_tail = ANSI_RE.sub(b"", bytes(self.screen[raw_offset:])).decode("utf-8", errors="replace")
        if raw_tail.strip():
            parts.append(raw_tail)
        return "\n".join(parts).encode("utf-8")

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
        self.screen.extend(data)
        self.vt.feed(data)
        cur_lines = self.vt.lines()
        if cur_lines != self._prev_lines:
            sm = difflib.SequenceMatcher(None, self._prev_lines, cur_lines)
            for tag, _i1, _i2, j1, j2 in sm.get_opcodes():
                if tag in ("insert", "replace"):
                    for line in cur_lines[j1:j2]:
                        if line:
                            self.delta_log.append(line)
            self._prev_lines = cur_lines
        return True

    def mark(self) -> tuple[int, int]:
        """排空当前已到达的旧输出并返回帧差量游标，避免后续断言误匹配历史输出。"""
        while self._drain_once(0.03):
            pass
        return (len(self.delta_log), len(self.screen))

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
        tail = "\n".join(self.vt.lines())[-2000:]
        raise AssertionError(f"Timed out waiting for {description}; screen:\n{tail}")

    def wait_for_since(self, marker: tuple[int, int], predicate, description: str, timeout: float = 12.0):
        val = self.poll_until(lambda: predicate(self.plain_since(marker)), timeout=timeout)
        if val:
            return val
        delta = self.plain_since(marker)[-2000:].decode("utf-8", errors="replace")
        raise AssertionError(f"Timed out waiting for {description}; new output since mark:\n{delta}")

    def send(self, text: str) -> None:
        os.write(self.fd, text.encode("utf-8") + b"\r")

    def send_raw(self, raw: bytes) -> None:
        os.write(self.fd, raw)

    def send_and_wait(self, text: str, predicate, description: str, timeout: float = 12.0):
        pos = self.mark()
        self.send(text)
        return self.wait_for_since(pos, predicate, description, timeout=timeout)

    def send_raw_and_wait(self, raw: bytes, predicate, description: str, timeout: float = 12.0):
        pos = self.mark()
        self.send_raw(raw)
        return self.wait_for_since(pos, predicate, description, timeout=timeout)

    def wait_exit(self, timeout: float = 12.0) -> int:
        end = time.monotonic() + timeout
        while time.monotonic() < end:
            self._drain_once(0.05)
            rc = self.process.poll()
            if rc is not None:
                drain_end = time.monotonic() + 0.3
                while time.monotonic() < drain_end:
                    if not self._drain_once(0.05):
                        break
                return rc
        raise AssertionError(
            f"Process did not exit within {timeout}s; screen:\n"
            f"{''.join(self.vt.lines())[-1500:]}"
        )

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
             if m["role"] == "user"
             and not str(m.get("content", "")).startswith("<system-reminder>")
             and not str(m.get("content", "")).startswith("<env>")),
            "",
        )

        # 非 Git 恢复验证
        if prompt == "non git marker prompt":
            return output("NONGITMARKEROK")
        if prompt == "non git followup":
            return output("NONGITFOLLOWUPOK")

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
        self.gitconfig = base / "gitconfig"
        self.home.mkdir()
        (self.home / ".eicode").mkdir()
        (self.home / ".config").mkdir()
        self.sandbox_tmp.mkdir()
        self.gitconfig.write_text(
            "[user]\n"
            "  name = e2e-tester\n"
            "  email = e2e@example.com\n"
            "[commit]\n"
            "  gpgsign = false\n"
            "[tag]\n"
            "  gpgsign = false\n"
            "[init]\n"
            "  defaultBranch = main\n",
            encoding="utf-8",
        )
        self.env = build_isolated_env(self.home, self.sandbox_tmp, self.gitconfig)

        self.repo.mkdir(parents=True, exist_ok=True)
        self.git(self.repo, "init", "-b", "main")
        (self.repo / "README.md").write_text("# E2E Worktree Repo\n", encoding="utf-8")
        self.git(self.repo, "add", "README.md")
        self.git(self.repo, "commit", "-m", "initial commit")

        self.config = self.home / ".eicode" / "config.yaml"
        self.model = ScriptedWorktreeModel(main_repo=self.repo)
        self.base_url = self.enterContext(fake_provider(self.model))
        self.config.write_text(
            f"provider: openai\nmodel: e2e-fixture\nbase_url: {self.base_url}\n"
            "log:\n  dev: off\nsession_summary:\n  enabled: false\n",
            encoding="utf-8",
        )
        self.addCleanup(self._tmp.cleanup)

    def git(self, cwd: Path, *args: str) -> str:
        return run_git(cwd, self.env, *args)

    @contextmanager
    def launch(self, cwd: Path | None = None, extra_args=None, extra_env=None):
        env = {**self.env, **(extra_env or {})}
        term = WorktreeTerminal(
            self.binary,
            cwd or self.repo,
            self.config,
            env=env,
            extra_args=extra_args,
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
        time.sleep(0.15)
        term.mark()

    def test_cli_non_git_error_and_resume_works(self):
        non_git = Path(self._tmp.name) / "plain-dir"
        non_git.mkdir()
        res = subprocess.run(
            [str(self.binary), "--config", str(self.config), "--worktree", "feat"],
            cwd=str(non_git),
            env=self.env,
            stdout=subprocess.PIPE,
            stderr=subprocess.PIPE,
            text=True,
            timeout=10,
        )
        self.assertNotEqual(res.returncode, 0, "非 Git 目录传入 --worktree 应非零退出")
        self.assertTrue("Git" in res.stderr or "git" in res.stderr.lower(), res.stderr)

        # 先在非 Git 目录保存一条带标记消息的普通会话归档
        with self.launch(cwd=non_git) as term:
            self.wait_prompt_ready(term)
            term.send_and_wait(
                "non git marker prompt",
                lambda out: b"NONGITMARKEROK" in out,
                "first non-git turn reply",
            )
            term.send("/exit")
            self.assertEqual(term.wait_exit(), 0)

        arches = self.archives()
        self.assertEqual(len(arches), 1, "非 Git 普通会话应已落盘归档")
        self.model.requests.clear()

        # 非 Git 目录使用 --resume 启动：必须实际恢复原归档而非开启新草稿
        with self.launch(cwd=non_git, extra_args=["--resume"]) as term:
            term.wait_for(
                lambda: zh("已恢复会话") in term.plain() and b"NONGITMARKEROK" in term.plain(),
                "non-git --resume restored marker transcript",
            )
            term.send_and_wait(
                "non git followup",
                lambda out: b"NONGITFOLLOWUPOK" in out,
                "non-git followup after resume",
            )
            last_req = json.dumps(self.model.requests[-1], ensure_ascii=False)
            self.assertIn("non git marker prompt", last_req, "--resume 后请求必须包含原会话用户输入")
            self.assertIn("NONGITMARKEROK", last_req, "--resume 后请求必须包含原会话模型回复")
            term.send("/exit")
            self.assertEqual(term.wait_exit(), 0)

    def test_cli_worktree_startup_env_init_hooks_and_clean_exit(self):
        # 准备 AGENTS.md、未追踪文件、缓存目录与两层配置（含项目级 worktree.yaml 与 hooks.yaml）
        (self.repo / "AGENTS.md").write_text("MAIN_AGENTS_SENTINEL\n", encoding="utf-8")
        self.git(self.repo, "add", "AGENTS.md")
        self.git(self.repo, "commit", "-m", "add AGENTS.md")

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
        self.git(self.repo, "add", ".eicode/hooks.yaml")
        self.git(self.repo, "commit", "-m", "add project hooks")

        # 先在主仓库按 t 信任项目，使托管 Worktree 继承信任并执行项目级 post_create 与 hooks.yaml
        with self.launch() as trust_term:
            trust_term.wait_for(lambda: zh("未信任") in trust_term.plain(), "trust prompt for AGENTS.md")
            trust_term.send_raw_and_wait(b"t", lambda out: zh("已信任") in out, "trust main repo")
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
            status_lines = [l for l in self.git(self.repo, "status", "--porcelain").splitlines() if ".eicode/worktrees" in l]
            self.assertEqual(status_lines, [], "托管 Worktree 目录不得出现在主仓库 git status")

            # copy / symlink / post_create 全部生效
            self.assertTrue((wt_path / ".env").is_file() and not (wt_path / ".env").is_symlink())
            self.assertEqual((wt_path / ".env").read_text(encoding="utf-8"), "SECRET=copied_ok\n")
            self.assertTrue((wt_path / "vendor_cache").is_symlink())
            self.assertTrue(post_marker.exists(), "受信任主仓库的项目级 post_create 应已执行")
            self.assertIn("feat-a|", post_marker.read_text(encoding="utf-8"))

            # 1) 验证 /status 增量输出展示主仓库与当前 Worktree
            term.send_and_wait(
                "/status",
                lambda out: zh("主仓库:") in out and b"eicode/feat-a" in out,
                "/status worktree info",
            )

            # 2) 首轮请求：验证 <env> 指向 Worktree 路径与分支 eicode/feat-a，hooks 生效，且 write 落在 Worktree 内
            term.send_and_wait(
                "write inside worktree",
                lambda out: b"WTWRITEDONE" in out,
                "write inside worktree reply",
            )
            first_req_text = json.dumps(self.model.requests[0], ensure_ascii=False)
            self.assertIn(str(wt_path), first_req_text, "首轮 <env> 必须包含活跃 Worktree 路径")
            self.assertIn("eicode/feat-a", first_req_text, "首轮 <env> 必须包含 Worktree 分支")
            self.assertIn("E2E_REPO_HOOK_FIRED", first_req_text, "托管 Worktree 继承信任后项目级 hooks 应生效")
            self.assertTrue((wt_path / "wt_only.txt").exists())
            self.assertFalse((self.repo / "wt_only.txt").exists())

            # 3) 验证工作区硬沙箱隔离：尝试写主仓库绝对路径被沙箱终局拒绝（不弹审批），工具结果带越界文案且主仓库无文件
            term.send_and_wait(
                "try escape to main repo",
                lambda out: b"ESCAPEDONE" in out,
                "escape hard-denied reply",
            )
            escape_result = find_tool_result(self.model.requests, "call_escape")
            self.assertIn("outside the workspace sandbox", escape_result, "越界写主仓库必须被工作区沙箱终局拒绝")
            self.assertIn("escaped.txt", escape_result)
            self.assertIn(str(wt_path), escape_result, "沙箱拒绝文案应指向当前 Worktree 允许根")
            self.assertFalse((self.repo / "escaped.txt").exists(), "越界写主仓库必须被拦截")

            # 4) 清理掉测试生成的所有未追踪文件，使 Worktree 回到完全干净状态再 /exit
            for name in ("wt_only.txt", ".env", "vendor_cache"):
                p = wt_path / name
                if p.is_symlink() or p.is_file():
                    p.unlink()
            exit_pos = term.mark()
            term.send("/exit")
            self.assertEqual(term.wait_exit(), 0)
            self.assertNotIn(zh("已保留 Worktree"), term.plain_since(exit_pos))

        # 干净退出后：目录与分支被静默清理，JSONL 末条为 worktree: exit(removed)
        self.assertFalse((self.repo / ".eicode" / "worktrees" / "feat-a").exists())
        self.assertEqual(self.git(self.repo, "branch", "--list", "eicode/feat-a"), "")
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
            term.send_and_wait(
                "/wt enter protect-wt",
                lambda out: b"wt:protect-wt" in out and zh("已创建并进入 Worktree protect-wt") in out,
                "enter protect-wt",
            )
            wt_path = (self.repo / ".eicode" / "worktrees" / "protect-wt").resolve()

            # 制造脏文件并检查 /wt list 的专用列表增量输出
            (wt_path / "dirty.txt").write_text("uncommitted\n", encoding="utf-8")
            term.send_and_wait(
                "/wt list",
                lambda out: (
                    zh("托管 Worktree（共 1 个）:") in out
                    and b"* protect-wt (eicode/protect-wt)" in out
                    and zh("1 未追踪") in out
                ),
                "/wt list dedicated report",
            )

            # 2. /wt exit 弹保护确认卡 → Esc 取消仍留在 Worktree
            term.send_and_wait(
                "/wt exit",
                lambda out: zh("退出 Worktree 保护确认: protect-wt") in out and zh("1 未追踪") in out,
                "exit protection card",
            )
            term.send_raw_and_wait(b"\x1b", lambda out: zh("已取消 Worktree 操作") in out, "Esc cancels exit card")
            self.assertTrue(wt_path.exists())

            # 3. /wt exit → 按 k 保留目录与分支并切回主仓库
            term.send_and_wait(
                "/wt exit",
                lambda out: zh("退出 Worktree 保护确认: protect-wt") in out and zh("Worktree 退出确认:") in out,
                "exit card before k",
            )
            term.send_raw_and_wait(b"k", lambda out: zh("已退出 Worktree protect-wt") in out, "kept exit done")
            self.assertTrue(wt_path.exists())

            # 4a. 复用进入 protect-wt → 提交 1 个 commit + 制造未提交脏文件 → /wt exit → 脏区按 b 须独立 y 二次确认
            term.send_and_wait(
                "/wt enter protect-wt",
                lambda out: zh("已复用并进入 Worktree protect-wt") in out,
                "re-enter kept worktree",
            )
            self.git(wt_path, "add", "dirty.txt")
            self.git(wt_path, "commit", "-m", "commit work in protect-wt")
            dirty_b_file = wt_path / "uncommitted_b.txt"
            dirty_b_file.write_text("unsaved work\n", encoding="utf-8")

            term.send_and_wait(
                "/wt exit",
                lambda out: (
                    zh("退出 Worktree 保护确认: protect-wt") in out
                    and zh("1 未追踪") in out
                    and zh("领先 1 提交") in out
                    and zh("按 b 后再按 y 确认") in out
                ),
                "dirty+ahead exit card before b",
            )
            # 首次按 b：进入二次确认，不得立即删目录或文件
            term.send_raw_and_wait(
                b"b",
                lambda out: zh("请按 y 确认") in out and zh("丢弃未提交文件") in out,
                "dirty b enters second-stage confirm",
            )
            self.assertTrue(dirty_b_file.exists(), "脏区首次按 b 不得删除未提交文件")
            # 重复按 b：防按键重复误删，仍保留文件与目录
            term.send_raw_and_wait(
                b"b",
                lambda out: zh("防止按键重复误删") in out,
                "repeated b stays in confirm",
            )
            time.sleep(0.15)
            self.assertTrue(dirty_b_file.exists(), "脏区重复按 b 不得触发删目录")
            self.assertTrue(wt_path.exists())
            # 独立按 y 确认：删除目录并保留分支
            term.send_raw_and_wait(
                b"y",
                lambda out: zh("已退出 Worktree protect-wt") in out and zh("已删目录、保留分支") in out,
                "dirty b confirmed with y",
            )
            self.assertFalse(wt_path.exists())
            self.assertIn("eicode/protect-wt", self.git(self.repo, "branch", "--list", "eicode/protect-wt"))

            # 4b. 同名重入已保留分支（此时干净且领先 1 提交）→ /wt exit 必须仍弹确认卡（回归 rc_79312a77）→ 干净区单按 b 即删目录留分支
            term.send_and_wait(
                "/wt enter protect-wt",
                lambda out: b"wt:protect-wt" in out and zh("已创建并进入 Worktree protect-wt") in out,
                "re-enter kept branch for clean b",
            )
            term.send_and_wait(
                "/wt exit",
                lambda out: (
                    zh("退出 Worktree 保护确认: protect-wt") in out
                    and zh("领先 1 提交") in out
                    and zh("提交保留在分支中") in out
                ),
                "re-entered kept branch still detects ahead=1",
            )
            term.send_raw_and_wait(
                b"b",
                lambda out: zh("已退出 Worktree protect-wt") in out and zh("已删目录、保留分支") in out,
                "clean ahead b deletes dir and keeps branch immediately",
            )
            self.assertFalse(wt_path.exists())
            self.assertIn("eicode/protect-wt", self.git(self.repo, "branch", "--list", "eicode/protect-wt"))

            # 5. 再次同名重入已保留分支 → /wt exit → d → 重复按 d 不误删 → 独立按 y 强删目录与分支
            term.send_and_wait(
                "/wt enter protect-wt",
                lambda out: b"wt:protect-wt" in out and zh("已创建并进入 Worktree protect-wt") in out,
                "re-enter kept branch for d+y",
            )
            term.send_and_wait(
                "/wt exit",
                lambda out: zh("退出 Worktree 保护确认: protect-wt") in out and zh("领先 1 提交") in out,
                "re-entered kept branch exit card before d",
            )
            term.send_raw_and_wait(
                b"d",
                lambda out: zh("请按 y 确认") in out and zh("强制删除") in out,
                "second-stage d confirm",
            )
            term.send_raw_and_wait(
                b"d",
                lambda out: zh("防止按键重复误删") in out,
                "repeated d stays in confirm",
            )
            time.sleep(0.15)
            self.assertTrue(wt_path.exists(), "重复按 d 不应触发强删")
            term.send_raw_and_wait(
                b"y",
                lambda out: zh("已退出 Worktree protect-wt") in out and zh("已清理目录与分支") in out,
                "force delete confirmed with y",
            )
            self.assertFalse(wt_path.exists())
            self.assertEqual(self.git(self.repo, "branch", "--list", "eicode/protect-wt"), "")

            # 6a. /wt prune 手动清理超期且干净的托管 Worktree（stale-manual）
            def prepare_kept_worktree(wt_name: str, keep_dirty: bool) -> Path:
                term.send_and_wait(
                    f"/wt enter {wt_name}",
                    lambda out, n=wt_name: f"wt:{n}".encode() in out and zh(f"已创建并进入 Worktree {n}") in out,
                    f"enter {wt_name}",
                )
                p = (self.repo / ".eicode" / "worktrees" / wt_name).resolve()
                tmpf = p / "temp.txt"
                tmpf.write_text("tmp\n", encoding="utf-8")
                term.send_and_wait(
                    "/wt exit",
                    lambda out, n=wt_name: zh(f"退出 Worktree 保护确认: {n}") in out,
                    f"exit card for {wt_name}",
                )
                term.send_raw_and_wait(
                    b"k",
                    lambda out, n=wt_name: zh(f"已退出 Worktree {n}") in out,
                    f"keep {wt_name}",
                )
                if not keep_dirty:
                    tmpf.unlink()
                meta_file = self.repo / ".eicode" / "worktrees" / ".meta" / f"{wt_name}.json"
                meta = json.loads(meta_file.read_text(encoding="utf-8"))
                meta["last_active_at"] = (datetime.now(timezone.utc) - timedelta(days=10)).isoformat().replace("+00:00", "Z")
                meta_file.write_text(json.dumps(meta, indent=2), encoding="utf-8")
                return p

            stale_manual = prepare_kept_worktree("stale-manual", keep_dirty=False)
            term.send_and_wait(
                "/wt prune",
                lambda out: zh("删除 1 个") in out and b"stale-manual" in out,
                "/wt prune removed stale-manual",
            )
            self.assertFalse(stale_manual.exists())
            self.assertEqual(self.git(self.repo, "branch", "--list", "eicode/stale-manual"), "")

            # 6b. 留下一个超期干净目录（stale-startup）和一个超期脏目录（stale-dirty），验证重启时的后台惰性清理
            stale_startup = prepare_kept_worktree("stale-startup", keep_dirty=False)
            stale_dirty = prepare_kept_worktree("stale-dirty", keep_dirty=True)
            stale_startup_meta = self.repo / ".eicode" / "worktrees" / ".meta" / "stale-startup.json"

            term.send("/exit")
            self.assertEqual(term.wait_exit(), 0)

        # 重启真实二进制（不执行 /wt prune）：后台启动清理应自动删除 stale-startup 目录、元数据与分支，并跳过 stale-dirty
        with self.launch() as restart_term:
            deadline = time.monotonic() + 10.0
            while time.monotonic() < deadline:
                if (
                    not stale_startup.exists()
                    and not stale_startup_meta.exists()
                    and self.git(self.repo, "branch", "--list", "eicode/stale-startup") == ""
                ):
                    break
                time.sleep(0.1)
            self.assertFalse(stale_startup.exists(), "启动后台惰性清理应自动删除超期且干净的 Worktree 目录")
            self.assertFalse(stale_startup_meta.exists(), "启动后台惰性清理应同时删除过期元数据")
            self.assertEqual(
                self.git(self.repo, "branch", "--list", "eicode/stale-startup"),
                "",
                "启动后台惰性清理应自动删除对应分支",
            )
            self.assertTrue(stale_dirty.exists(), "启动后台惰性清理绝不能删除仍有未提交改动的 Worktree")
            self.assertIn("eicode/stale-dirty", self.git(self.repo, "branch", "--list", "eicode/stale-dirty"))
            restart_term.send("/exit")
            self.assertEqual(restart_term.wait_exit(), 0)

    def test_llm_enter_and_exit_worktree_tools_with_interactive_confirm(self):
        with self.launch() as term:
            self.wait_prompt_ready(term)
            # 切到 yolo 模式：验证即便在 yolo 档，脏 Worktree 调用 exit_worktree(remove) 也必须弹出用户确认卡
            term.send_and_wait("/mode yolo", lambda out: b"yolo" in out, "yolo mode enabled")

            # Turn 1：模型先尝试 ../evil 被名称校验拒绝，再正常 enter_worktree("llm-wt") 并在隔离区写文件
            term.send_and_wait(
                "llm enter and write",
                lambda out: b"LLMENTERWRITEDONE" in out,
                "llm enter+write done",
            )
            bad_enter_result = find_tool_result(self.model.requests, "call_bad_enter")
            self.assertIn("Worktree 名称不合法", bad_enter_result, "非法名称 ../evil 必须返回明确的名称校验错误")
            self.assertIn("../evil", bad_enter_result)
            self.assertIn("不能包含路径分隔符或 ..", bad_enter_result)
            self.assertFalse((self.repo / ".eicode" / "worktrees" / "evil").exists())
            self.assertFalse((self.repo / ".eicode" / "evil").exists())
            self.assertFalse((self.repo.parent / "evil").exists())
            self.assertEqual(self.git(self.repo, "branch", "--list", "*evil*"), "")

            wt_path = (self.repo / ".eicode" / "worktrees" / "llm-wt").resolve()
            self.assertTrue((wt_path / "agent_work.txt").exists())
            self.assertFalse((self.repo / "agent_work.txt").exists())
            # 验证工具结果与模型提醒链路
            req_dump = json.dumps(self.model.requests, ensure_ascii=False)
            self.assertIn("llm-wt", req_dump)
            self.assertIn("Working directory has switched to an isolated Git worktree", req_dump)

            # Turn 2：模型调用 exit_worktree(action="remove") → 脏 Worktree 挂起弹专用工具确认卡 → 用户按 k 保留
            term.send_and_wait(
                "llm exit remove",
                lambda out: (
                    zh("退出 Worktree（工具请求）: llm-wt") in out
                    and zh("Worktree 退出确认:") in out
                ),
                "interactive exit_worktree confirm card",
            )
            term.send_raw_and_wait(b"k", lambda out: b"LLMEXITDONE" in out, "llm exit_worktree completed after k")
            self.assertTrue((wt_path / "agent_work.txt").exists(), "按 k 后隔离区改动必须保留")
            exit_result = find_tool_result(self.model.requests, "call_llm_exit")
            self.assertIn("cleanup=kept", exit_result)

            term.send("/exit")
            self.assertEqual(term.wait_exit(), 0)

    def test_dirty_exit_draft_vs_archived_resume_conflict_and_missing_fallback(self):
        # 1. 未归档草稿 + 脏文件退出：提示使用 --worktree draft-wt（非 --resume）
        with self.launch(extra_args=["--worktree", "draft-wt"]) as term:
            term.wait_for(lambda: b"wt:draft-wt" in term.plain(), "enter draft-wt")
            draft_wt = (self.repo / ".eicode" / "worktrees" / "draft-wt").resolve()
            (draft_wt / "draft_dirty.txt").write_text("dirty draft\n", encoding="utf-8")
            exit_pos = term.mark()
            term.send("/exit")
            self.assertEqual(term.wait_exit(), 0)
            plain_out = term.plain_since(exit_pos).decode("utf-8", errors="replace")
            self.assertIn("--worktree draft-wt", plain_out)
            self.assertNotIn("eicode --resume", plain_out)

        # 2. 已归档会话 + 脏文件退出：提示 eicode --resume，目录与分支保留，JSONL 末条为 enter
        with self.launch(extra_args=["--worktree", "resume-wt"]) as term:
            term.wait_for(lambda: b"wt:resume-wt" in term.plain(), "enter resume-wt")
            resume_wt = (self.repo / ".eicode" / "worktrees" / "resume-wt").resolve()
            term.send_and_wait(
                "hello worktree session",
                lambda out: b"WORKTREEE2EOK" in out,
                "archived first turn",
            )
            (resume_wt / "wip.txt").write_text("work in progress\n", encoding="utf-8")
            exit_pos = term.mark()
            term.send("/exit")
            self.assertEqual(term.wait_exit(), 0)
            plain_out = term.plain_since(exit_pos).decode("utf-8", errors="replace")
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
        conflict = subprocess.run(
            [str(self.binary), "--config", str(self.config), "--resume", session_id[:6], "--worktree", "other-wt"],
            cwd=str(self.repo),
            env=self.env,
            stdout=subprocess.PIPE,
            stderr=subprocess.PIPE,
            text=True,
            timeout=10,
        )
        self.assertNotEqual(conflict.returncode, 0, "--resume 与不同 --worktree 应冲突报错")
        self.assertIn("resume-wt", conflict.stderr)

        # 4. --resume <前缀>：自动恢复到 resume-wt
        with self.launch(extra_args=["--resume", session_id[:6]]) as term:
            term.wait_for(
                lambda: b"wt:resume-wt" in term.plain() and zh("已恢复到 Worktree resume-wt") in term.plain(),
                "auto-restore resume-wt on --resume",
            )
            term.send("/exit")
            self.assertEqual(term.wait_exit(), 0)

        # 5. 外部删除 Worktree 目录后 --resume：优雅回退主仓库并提示已不存在
        shutil.rmtree(resume_wt)
        with self.launch(extra_args=["--resume", session_id[:6]]) as term:
            term.wait_for(
                lambda: zh("已不存在") in term.plain() and zh("已回到主仓库") in term.plain(),
                "graceful fallback when worktree dir deleted externally",
            )
            term.send("/exit")
            self.assertEqual(term.wait_exit(), 0)


if __name__ == "__main__":
    unittest.main()
