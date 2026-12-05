#!/usr/bin/env python3
"""End-to-end delegation acceptance with a real EiCode binary and local SSE model."""

import json
import sys
import threading
import time
from pathlib import Path
import unittest

sys.path.insert(0, str(Path(__file__).resolve().parent))
import e2e_skills as shared
from e2e_compact import fake_provider, output
from e2e_worktree import WorktreeTerminal, call_tool, find_tool_result, zh


def messages(body):
    return "\n".join(str(m.get("content", "")) for m in body["messages"])


class DelegationModel:
    def __init__(self):
        self.requests = []
        self.child_started = threading.Event()
        self.child_release = threading.Event()

    def reply(self, body):
        self.requests.append(body)
        last = body["messages"][-1]
        all_text = messages(body)
        if last.get("role") == "tool":
            return {
                "review-diff": call_tool("write", {"path": "review-must-not-write.txt", "content": "no"}, "review-no-write"),
                "review-no-write": output("REVIEWFINDINGONE"),
                "model-review": output("PARENTREVIEWRECEIVED"),
                "queued-fork": output("PARENTFORKQUEUED"),
                "role-dispatch": output("PARENTROLERECEIVED"),
                "role-edit": output("ROLEREPORT"),
                "isolated-write": output("ISOLATEDREPORT"),
            }.get(last.get("tool_call_id"), output("UNEXPECTEDTOOL"))
        if '"Text":"FORKREPORTONE"' in all_text:
            return output("AUTOMATICREPORTSEEN")
        text = next((str(m.get("content", "")) for m in reversed(body["messages"]) if m.get("role") == "user" and not str(m.get("content", "")).startswith("<system-reminder>")), "")
        if "Task:\nScopeSentinel" in text or "Task:\nExplicitScope" in text:
            return call_tool("review_diff", {}, "review-diff")
        if "Task:\nBackgroundProbe" in text:
            self.child_started.set()
            self.child_release.wait(8)
            return output("FORKREPORTONE")
        if "Task:\nRoleWrite" in text:
            return call_tool("write", {"path": "role-added.txt", "content": "approved"}, "role-edit")
        if "Task:\nIsolatedProbe" in text:
            return call_tool("write", {"path": "isolated.txt", "content": "isolated"}, "isolated-write")
        if text == "REVIEWPARENTSECRET":
            return output("SECRETSTARTSAVED")
        if text == "ReviewUsingTool":
            return call_tool("load_skill", {"name": "review", "task": "ExplicitScope"}, "model-review")
        if text == "StartFork":
            return call_tool("subagent", {"task": "BackgroundProbe"}, "queued-fork")
        if text in ("StartRole", "PauseRole"):
            return call_tool("subagent", {"task": "RoleWrite", "role": "writer"}, "role-dispatch")
        if text == "StartIsolated":
            return call_tool("subagent", {"task": "IsolatedProbe", "role": "writer", "isolation": "worktree"}, "role-dispatch")
        return output("UNEXPECTEDTEXT")


class SubagentE2E(unittest.TestCase):
    setUpClass = shared.SkillE2E.setUpClass.__func__
    setUpClass = classmethod(setUpClass)
    git = shared.SkillE2E.git
    submit = shared.SkillE2E.submit

    def setUp(self):
        shared.SkillE2E.setUp(self)
        self.model = DelegationModel()
        url = self.enterContext(fake_provider(self.model))
        self.config.write_text(
            f"provider: openai\nmodel: e2e-child\nbase_url: {url}\n"
            "log:\n  dev: off\nsession_summary:\n  enabled: false\n",
            encoding="utf-8",
        )
        (self.repo / "README.md").write_text("staged fixture\n", encoding="utf-8")
        self.git("add", "README.md")
        (self.repo / "README.md").write_text("unstaged fixture\n", encoding="utf-8")
        agents = self.home / ".eicode" / "agents"
        agents.mkdir()
        (agents / "writer.md").write_text(
            "---\nname: writer\ndescription: E2E writer\nallowed-tools: [write]\nmode: default\n---\nWrite the specified fixture.\n",
            encoding="utf-8",
        )

    def launch_terminal(self, extra_args=None):
        term = WorktreeTerminal(self.binary, self.repo, self.config, self.env, extra_args=extra_args, rows=44, cols=140)
        self.addCleanup(term.close)
        term.wait_for(lambda: any(zh(s) in term.plain() for s in ("就绪", "未信任", "已恢复会话")), "initial render")
        return term

    def task_records(self):
        projects = self.home / ".eicode" / "projects"
        records = []
        for path in projects.glob("*/tasks/**/*.jsonl"):
            header, transcript = path.read_text(encoding="utf-8").splitlines()
            record = json.loads(header)
            record["messages"] = json.loads(transcript)
            records.append(record)
        return records

    def test_review_slash_isolates_parent_context_and_persists_child(self):
        term = self.launch_terminal()
        self.submit(term, "REVIEWPARENTSECRET", "SECRETSTARTSAVED")
        start = len(self.model.requests)
        self.submit(term, "/review ScopeSentinel", "REVIEWFINDINGONE")
        requests = self.model.requests[start:]
        self.assertTrue(requests)
        for req in requests:
            self.assertNotIn("REVIEWPARENTSECRET", messages(req))
            self.assertEqual(shared.tool_names(req), {"read", "glob", "grep", "review_diff"})
        self.assertFalse((self.repo / "review-must-not-write.txt").exists())
        diff = find_tool_result(requests, "review-diff")
        self.assertIn("staged fixture", diff)
        self.assertIn("unstaged fixture", diff)
        self.assertIn("unavailable", find_tool_result(requests, "review-no-write"))
        self.submit(term, "/tasks list", "子任务:")
        records = self.task_records()
        self.assertEqual(len(records), 1)
        task_id = records[0]["ID"]
        session_id = records[0]["Session"]
        self.assertIn("unstaged fixture", json.dumps(records[0]))
        self.assertNotIn("REVIEWPARENTSECRET", json.dumps(records[0]))
        parent = list((self.home / ".eicode" / "projects").glob("*/session-*.jsonl"))
        self.assertEqual(len(parent), 1)
        self.assertIn("REVIEWFINDINGONE", parent[0].read_text(encoding="utf-8"))
        self.assertNotIn("unstaged fixture", parent[0].read_text(encoding="utf-8"))
        term.send("/exit")
        self.assertEqual(term.wait_exit(), 0)
        restarted = self.launch_terminal(["--resume", session_id])
        restarted.send("/tasks show " + task_id)
        restarted.wait_for(lambda: zh("工具结果 write") in restarted.plain(), "archived child transcript after restart")

    def test_model_call_gets_review_report_in_tool_result(self):
        term = self.launch_terminal()
        self.submit(term, "ReviewUsingTool", "PARENTREVIEWRECEIVED")
        self.assertIn("REVIEWFINDINGONE", find_tool_result(self.model.requests, "model-review"))
        self.assertNotIn("unstaged fixture", find_tool_result(self.model.requests, "model-review"))

    def test_general_fork_inherits_history_and_background_wakes_parent_once(self):
        term = self.launch_terminal()
        self.submit(term, "REVIEWPARENTSECRET", "SECRETSTARTSAVED")
        self.submit(term, "StartFork", "PARENTFORKQUEUED")
        self.assertTrue(self.model.child_started.wait(5))
        self.model.child_release.set()
        term.wait_for(lambda: b"AUTOMATICREPORTSEEN" in term.plain(), "automatic parent continuation")
        child = [r for r in self.model.requests if "Task:\nBackgroundProbe" in messages(r)]
        auto = [r for r in self.model.requests if '"Text":"FORKREPORTONE"' in messages(r)]
        self.assertEqual(len(child), 1)
        self.assertEqual(len(auto), 1)
        self.assertIn("REVIEWPARENTSECRET", messages(child[0]))
        self.assertNotIn("write", shared.tool_names(child[0]))
        self.assertNotIn("subagent", shared.tool_names(child[0]))
        self.assertNotIn("subagent", shared.tool_names(auto[0]))

    def test_plan_requires_explicit_child_expansion(self):
        term = self.launch_terminal()
        self.submit(term, "/plan", "已进入 Plan")
        self.submit(term, "StartRole", "等待权限确认")
        self.assertIn(b"subagent.scope.expand", term.plain())
        self.assertFalse((self.repo / "role-added.txt").exists())
        term.send_raw(b"y")
        term.wait_for(lambda: b"PARENTROLERECEIVED" in term.plain(), "delegated role result")
        self.assertEqual((self.repo / "role-added.txt").read_text(encoding="utf-8"), "approved")
        self.assertIn("ROLEREPORT", find_tool_result(self.model.requests, "role-dispatch"))
        self.assertIn(zh("Plan ·"), term.plain())

    def test_waiting_approval_remains_foreground_past_timeout_and_escape(self):
        role = self.home / ".eicode" / "agents" / "writer.md"
        role.write_text(role.read_text(encoding="utf-8").replace("mode: default", "mode: strict"), encoding="utf-8")
        with self.config.open("a", encoding="utf-8") as config:
            config.write("subagents:\n  foreground_timeout: 750ms\n")
        term = self.launch_terminal()
        self.submit(term, "PauseRole", "等待权限确认")
        self.assertIn(b"role-added.txt", term.plain())
        term.send_raw(b"\x1b")
        time.sleep(1.0)
        term.mark()
        self.assertIn(zh("等待权限确认"), term.plain())
        term.send_raw(b"n")
        term.wait_for(lambda: b"PARENTROLERECEIVED" in term.plain(), "foreground denial returned")
        self.assertFalse((self.repo / "role-added.txt").exists())
        self.assertFalse(self.task_records()[0]["Background"])
        self.assertTrue(any("rejected" in str(m.get("content", "")).lower() or "拒绝" in str(m.get("content", ""))
                            for req in self.model.requests for m in req["messages"] if m.get("tool_call_id") == "role-edit"))

    def test_isolated_worktree_keeps_changes_out_of_parent(self):
        term = self.launch_terminal()
        self.submit(term, "StartIsolated", "PARENTROLERECEIVED")
        self.assertFalse((self.repo / "isolated.txt").exists())
        self.assertEqual(self.git("diff", "--cached", "--name-only"), "README.md")
        record = self.task_records()[0]
        worktree = Path(record["result"]["Workspace"])
        self.assertEqual((worktree / "isolated.txt").read_text(encoding="utf-8"), "isolated")
        self.assertEqual((worktree / "README.md").read_text(encoding="utf-8"), "unstaged fixture\n")
        self.assertIn("ISOLATEDREPORT", find_tool_result(self.model.requests, "role-dispatch"))


if __name__ == "__main__":
    unittest.main()
