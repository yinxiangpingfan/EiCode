#!/usr/bin/env python3
"""Skills end to end: real EiCode binary, PTY, Git and a scripted local provider."""

import json
import subprocess
import sys
import tempfile
import unittest
from pathlib import Path

sys.path.insert(0, str(Path(__file__).resolve().parent))
from e2e_compact import ROOT, fake_provider, output
from e2e_worktree import WorktreeTerminal, build_isolated_env, call_tool, find_tool_result, run_git, zh


class SkillModel:
    def __init__(self):
        self.requests = []

    def reply(self, body):
        self.requests.append(body)
        for msg in reversed(body["messages"]):
            if msg.get("role") == "tool":
                nested = {
                    "nested-load": ("write", {"path": "inner-a.txt", "content": "first"}, "nested-a"),
                    "nested-a": ("write", {"path": "inner-b.txt", "content": "second"}, "nested-b"),
                    "nested-b": ("load_skill", {"action": "finish", "name": "inner"}, "nested-finish"),
                    "nested-finish": ("write", {"path": "leaked.txt", "content": "must not write"}, "nested-leak"),
                }.get(msg.get("tool_call_id"))
                if nested:
                    return call_tool(*nested)
                reply = {
                    "restricted-write": "E2ERESTRICTEDDONE",
                    "followup-write": "E2EFOLLOWUPDONE",
                    "commit-deny": "E2ECOMMITDENIED",
                    "commit-allow": "E2ECOMMITALLOWED",
                    "script-first": "E2ESCRIPTFIRST",
                    "script-same": "E2ESCRIPTSAME",
                    "script-changed": "E2ESCRIPTCHANGED",
                    "nested-leak": "E2ENESTEDDONE",
                }.get(msg.get("tool_call_id"))
                if reply:
                    return output(reply)
            if msg.get("role") != "user":
                continue
            text = msg.get("content")
            if text == "/skill run smoke Try the guarded action":
                return call_tool("write", {"path": "blocked.txt", "content": "no"}, "restricted-write")
            if text == "E2E_FOLLOWUP":
                return call_tool("write", {"path": "allowed.txt", "content": "yes"}, "followup-write")
            if text == "E2E_AFTER_OFF":
                return output("E2EOFFDONE")
            if text == "/skill run outer Validate nested scope":
                return call_tool("load_skill", {"name": "inner"}, "nested-load")
            if text == "E2E_AFTER_CLEAR":
                return output("E2ECLEARDONE")
            if text == "/skill run smoke Check updated instructions":
                return output("E2EUPDATEDDONE")
            if text in ("/skill run pack first", "/skill run pack same", "/skill run pack changed"):
                return call_tool("skill__pack__check", {}, "script-" + text.split()[-1])
            if text in ("/skill run commit Deny proposal", "/skill run commit Allow proposal"):
                call_id = "commit-deny" if "Deny" in text else "commit-allow"
                return call_tool("skill_commit", {"action": "commit", "message": "Commit selected file", "paths": ["selected.txt"]}, call_id)
        return output("E2E_FALLBACK")


def tool_names(req):
    return {entry["function"]["name"] for entry in req.get("tools", [])}


class SkillE2E(unittest.TestCase):
    @classmethod
    def setUpClass(cls):
        root = Path(cls.enterClassContext(tempfile.TemporaryDirectory(prefix="eicode-skill-bin-")))
        cls.binary = root / "eicode"
        subprocess.run(["go", "build", "-o", str(cls.binary), "./cmd/eicode"], cwd=ROOT, check=True)

    def setUp(self):
        root = Path(self.enterContext(tempfile.TemporaryDirectory(prefix="eicode-skill-e2e-")))
        self.home, self.repo = root / "home", root / "repo"
        self.skills = self.home / ".eicode" / "skills"
        self.skills.mkdir(parents=True)
        self.repo.mkdir()
        scratch = root / "scratch"
        scratch.mkdir()
        gitconfig = root / "gitconfig"
        gitconfig.touch()
        self.env = build_isolated_env(self.home, scratch, gitconfig)
        self.git("init", "-b", "main")
        (self.repo / "README.md").write_text("original\n", encoding="utf-8")
        self.git("add", "README.md")
        self.git("commit", "-m", "Initial commit")
        self.config = self.home / ".eicode" / "config.yaml"
        self.model = SkillModel()
        base_url = self.enterContext(fake_provider(self.model))
        self.config.write_text(
            f"provider: openai\nmodel: e2e-skill-base\nbase_url: {base_url}\n"
            "log:\n  dev: off\nsession_summary:\n  enabled: false\n", encoding="utf-8",
        )

    def git(self, *args):
        return run_git(self.repo, self.env, *args)

    def launch(self):
        term = WorktreeTerminal(self.binary, self.repo, self.config, self.env, rows=42, cols=140)
        self.addCleanup(term.close)
        term.wait_for(lambda: zh("就绪") in term.plain() or zh("未信任") in term.plain(), "initial render")
        return term

    def submit(self, term, text, marker):
        term.send_and_wait(text, lambda screen: zh(marker) in screen, marker)

    def write_smoke(self, body):
        (self.skills / "smoke.md").write_text(
            "---\nname: smoke\ndescription: E2E smoke Skill\nmodel: e2e-skill-selected\n"
            f"allowed-tools: [read]\n---\n{body}\n", encoding="utf-8",
        )

    def test_help_trust_policy_turn_lifetime_hot_reload_and_off(self):
        self.write_smoke("E2E_PINNED_V1")
        project_skills = self.repo / ".eicode" / "skills"
        project_skills.mkdir(parents=True)
        (project_skills / "help.md").write_text(
            "---\nname: help\ndescription: E2E project help collision\n---\nProject help SOP\n", encoding="utf-8",
        )
        term = self.launch()
        self.submit(term, "/help smoke", "E2E smoke Skill")
        self.submit(term, "/skill list", "Skill 列表")
        self.assertNotIn(b"E2E project help collision", term.plain())
        term.send("/trust")
        self.submit(term, "/help skill_help", "E2E project help collision")
        self.assertEqual(self.model.requests, [])

        start = len(self.model.requests)
        self.submit(term, "/smoke Try the guarded action", "E2ERESTRICTEDDONE")
        restricted = self.model.requests[start:]
        self.assertTrue(restricted)
        for req in restricted:
            self.assertEqual(req["model"], "e2e-skill-selected")
            self.assertNotIn("write", tool_names(req))
            self.assertIn("load_skill", tool_names(req))
            self.assertIn("E2E_PINNED_V1", json.dumps(req["messages"]))
        self.assertIn("skill", find_tool_result(restricted, "restricted-write").lower())
        self.assertFalse((self.repo / "blocked.txt").exists())

        start = len(self.model.requests)
        self.submit(term, "E2E_FOLLOWUP", "E2EFOLLOWUPDONE")
        followup = self.model.requests[start]
        self.assertEqual(followup["model"], "e2e-skill-base")
        self.assertIn("write", tool_names(followup))
        self.assertIn("E2E_PINNED_V1", json.dumps(followup["messages"]))
        self.assertEqual((self.repo / "allowed.txt").read_text(encoding="utf-8"), "yes")

        self.write_smoke("E2E_PINNED_V2")
        self.submit(term, "/smoke Check updated instructions", "E2EUPDATEDDONE")
        messages = json.dumps(self.model.requests[-1]["messages"])
        self.assertIn("E2E_PINNED_V2", messages)
        self.assertNotIn("E2E_PINNED_V1", messages)
        self.submit(term, "/skill off smoke", "已停用 Skill")
        self.submit(term, "E2E_AFTER_OFF", "E2EOFFDONE")
        self.assertNotIn("E2E_PINNED_V2", json.dumps(self.model.requests[-1]["messages"]))
        self.submit(term, "/smoke Check updated instructions", "E2EUPDATEDDONE")
        self.submit(term, "/clear", "已开启新会话")
        self.submit(term, "E2E_AFTER_CLEAR", "E2ECLEARDONE")
        self.assertNotIn("E2E_PINNED_V2", json.dumps(self.model.requests[-1]["messages"]))
        archives = list((self.home / ".eicode" / "projects").glob("*/session-*.jsonl"))
        self.assertGreaterEqual(len(archives), 2)
        for archive in archives:
            self.assertNotIn("E2E_PINNED", archive.read_text(encoding="utf-8"))

    def test_nested_approval_is_once_and_finishing_restores_outer_scope(self):
        for name, tool in (("outer", "read"), ("inner", "write")):
            (self.skills / (name + ".md")).write_text(
                f"---\nname: {name}\ndescription: {name} scope fixture\nallowed-tools: [{tool}]\n---\nScope SOP.\n",
                encoding="utf-8",
            )
        term = self.launch()
        self.submit(term, "/outer Validate nested scope", "等待权限确认")
        self.assertIn(b"skill.scope.expand", term.plain())
        term.send_raw(b"y")
        term.wait_for(lambda: b"E2ENESTEDDONE" in term.plain(), "nested scope completed")
        self.assertEqual((self.repo / "inner-a.txt").read_text(encoding="utf-8"), "first")
        self.assertEqual((self.repo / "inner-b.txt").read_text(encoding="utf-8"), "second")
        self.assertFalse((self.repo / "leaked.txt").exists())
        self.assertIn("not allowed", find_tool_result(self.model.requests, "nested-leak"))

    def test_directory_script_requires_approval_again_after_hot_update(self):
        pack = self.skills / "pack"
        pack.mkdir()
        (pack / "SKILL.md").write_text(
            "---\nname: pack\ndescription: Script approval fixture\nallowed-tools: [skill__pack__check]\n"
            "tools:\n  - name: check\n    schema: schema.json\n    script: check.js\n---\nCall check.\n", encoding="utf-8",
        )
        (pack / "schema.json").write_text(
            '{"type":"object","description":"Check the approved script","additionalProperties":false}', encoding="utf-8",
        )
        script = pack / "check.js"
        script.write_text('return "SCRIPTRESULTV1";', encoding="utf-8")
        term = self.launch()
        self.submit(term, "/mode yolo", "权限档位: default")
        self.submit(term, "/pack first", "等待权限确认")
        term.send_raw(b"y")
        term.wait_for(lambda: b"E2ESCRIPTFIRST" in term.plain(), "approved script completed")
        self.assertIn("SCRIPTRESULTV1", find_tool_result(self.model.requests, "script-first"))
        self.submit(term, "/pack same", "E2ESCRIPTSAME")
        self.assertIn("SCRIPTRESULTV1", find_tool_result(self.model.requests, "script-same"))

        script.write_text('return "SCRIPTRESULTV2";', encoding="utf-8")
        self.submit(term, "/pack changed", "等待权限确认")
        term.send_raw(b"n")
        term.wait_for(lambda: b"E2ESCRIPTCHANGED" in term.plain(), "changed script declined")
        self.assertNotIn("SCRIPTRESULTV2", find_tool_result(self.model.requests, "script-changed"))

    def test_commit_real_approval_denial_and_acceptance(self):
        (self.repo / "selected.txt").write_text("selected\n", encoding="utf-8")
        (self.repo / "README.md").write_text("unrelated staged\n", encoding="utf-8")
        self.git("add", "README.md")
        head = self.git("rev-parse", "HEAD")
        term = self.launch()
        self.submit(term, "/mode yolo", "权限档位: default")
        self.submit(term, "/commit Deny proposal", "等待权限确认")
        self.assertIn(b"Commit selected file", term.plain())
        self.assertIn(b"selected.txt", term.plain())
        term.send_raw(b"n")
        term.wait_for(lambda: b"E2ECOMMITDENIED" in term.plain(), "denial completed")
        self.assertEqual(self.git("rev-parse", "HEAD"), head)
        self.assertEqual(self.git("diff", "--cached", "--name-only"), "README.md")
        self.assertIn("not confirmed", find_tool_result(self.model.requests, "commit-deny"))

        self.submit(term, "/commit Allow proposal", "等待权限确认")
        term.send_raw(b"y")
        term.wait_for(lambda: b"E2ECOMMITALLOWED" in term.plain(), "approval completed")
        self.assertNotEqual(self.git("rev-parse", "HEAD"), head)
        self.assertEqual(self.git("show", "--format=", "--name-only"), "selected.txt")
        self.assertEqual(self.git("diff", "--cached", "--name-only"), "README.md")


if __name__ == "__main__":
    unittest.main()
