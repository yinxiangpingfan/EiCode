"""端到端:真实二进制 + pty + 假 OpenAI 服务,验证 hook 规则引擎的完整链路。

复用 e2e_compact 的 Terminal / fake_provider 基础设施。覆盖:
- 用户级 hooks.yaml 的 pre_tool_use 拒绝:工具不执行、不弹审批卡、拒绝原因作为 tool 消息回到模型、转录区有 hook 行;
- post_tool_use 的 inject: true 把命令 stdout 作为 system-reminder 送进下一次模型请求;
- session_start 的注入赶上前首个请求;app_start 后台跑不阻塞界面;
- 项目级 hooks.yaml 未信任时被 /hooks 标为忽略,/trust 后生效并进入模型请求。
"""
import json
import unittest
from pathlib import Path

from e2e_compact import CompactE2E, fake_provider, message, output


def zh(text):
    return text.encode("utf-8")


def call(name, args, call_id):
    return call_json(name, json.dumps(args), call_id)


def call_json(name, arguments, call_id):
    return {"tool_calls": [{"id": call_id, "index": 0, "type": "function",
                           "function": {"name": name, "arguments": arguments}}]}, "tool_calls"


class HookModel:
    """按对话内容决定回复;记录每个请求体供断言。hook 注入是追加在用户输入之后的 user 消息,
    所以找「最近一条非 reminder 的用户输入」来判断提示词。"""

    def reply(self, body):
        self.requests.append(body)
        msgs = body["messages"]
        last = msgs[-1]
        text = json.dumps(msgs, ensure_ascii=False)
        prompt = next((m["content"] for m in reversed(msgs)
                       if m["role"] == "user" and not m["content"].startswith("<system-reminder>")), None)
        if last["role"] == "tool" and "E2E_RM_DENY" in last["content"]:
            return output("AFTERDENYOK")
        if prompt in self.numeric_writes:
            if last["role"] == "tool":
                return output("NUMERICWRITEDONE")
            number, path = self.numeric_writes[prompt]
            args = json.dumps({"path": path, "content": "fixture\n"})
            args = args[:-1] + ', "n": ' + number + "}"
            return call_json("write", args, "call_" + path.split(".")[0])
        if prompt == "delete it":
            return call("bash", {"command": "rm -rf ./build"}, "call_rm")
        if prompt == "write it":
            if "E2E_LINT_REMINDER" in text:  # lint 注入排在 tool 消息之后,最后一条是 user reminder
                return output("AFTERLINTOK")
            return call("write", {"path": "a.py", "content": "print(1)\n"}, "call_write")
        if prompt == "hello":
            return output("SAWPROJECTOK" if "E2E_PROJECT_REMINDER" in text else "NOPROJECTOK")
        return output("E2E_REPLY")

    def __init__(self):
        self.requests = []
        self.numeric_writes = {}


USER_HOOKS = """hooks:
  - id: e2e-no-rm
    event: pre_tool_use
    if: tool_name == "bash" && tool_input.command =~ /rm\\s+-rf/
    reject: true
    reason: "E2E_RM_DENY: 请改用 make clean"
    action: [{ type: command, command: "echo E2E_NOTIFIED" }]
  - id: e2e-lint
    event: post_tool_use
    if: tool_name == "write" && tool_input.path ~= "*.py"
    action:
      - { type: command, command: "echo E2E_LINT_REMINDER", inject: true }
  - id: e2e-session
    event: session_start
    action: [{ type: inject, text: "E2E_SESSION_REMINDER" }]
  - id: e2e-app-start
    event: app_start
    action: [{ type: command, command: "sleep 0.3; echo E2E_APP_START_DONE", async: true }]
"""

PROJECT_HOOKS = """hooks:
  - id: e2e-project
    event: user_prompt_submit
    action: [{ type: inject, text: "E2E_PROJECT_REMINDER" }]
"""


class HooksE2E(unittest.TestCase):
    """只复用 CompactE2E 的装配与终端工具,不继承它的用例。"""

    setUpClass = classmethod(CompactE2E.setUpClass.__func__)
    launch = CompactE2E.launch
    archives = CompactE2E.archives
    records = CompactE2E.records
    turn = CompactE2E.turn

    def setUp(self):
        CompactE2E.setUp(self)
        self.model = HookModel()
        base = self.enterContext(fake_provider(self.model))
        self.config.write_text(f"provider: openai\nmodel: e2e-fixture\nbase_url: {base}\n"
                               "log:\n  dev: off\nsession_summary:\n  enabled: false\n")
        (self.home / ".eicode" / "hooks.yaml").write_text(USER_HOOKS)
        (self.project / ".eicode").mkdir()
        (self.project / ".eicode" / "hooks.yaml").write_text(PROJECT_HOOKS)

    def last_request_text(self):
        return json.dumps(self.model.requests[-1], ensure_ascii=False)

    def test_hooks_end_to_end(self):
        with self.launch() as term:
            # app_start 的异步 hook 不阻塞界面;运行记录经 cmd 的通道出现在转录区(折叠行,不显示输出)
            term.wait_for(lambda: b"hook e2e-app-start" in term.screen, "app_start async hook line")

            # /hooks:用户级 4 条已加载;项目级存在但未信任,标为忽略
            term.send("/hooks")
            term.wait_for(lambda: zh("4 条规则") in term.screen, "/hooks report user rules")
            term.wait_for(lambda: zh("未信任而被忽略") in term.screen, "project layer ignored")

            # 草稿首次发送:session_start 的注入赶上前首个请求
            term.send("delete it")
            term.wait_for(lambda: b"AFTERDENYOK" in term.screen, "reply after hook denial")
            first = json.dumps(self.model.requests[0], ensure_ascii=False)
            self.assertIn("E2E_SESSION_REMINDER", first)
            self.assertNotIn("E2E_PROJECT_REMINDER", first)  # 未信任:项目级规则不生效
            # 拒绝:工具没执行、没弹审批卡、原因作为 tool 消息回到模型
            self.assertIn("E2E_RM_DENY", self.last_request_text())
            self.assertIn(b"hook e2e-no-rm", term.screen)
            self.assertIn(b"pre_tool_use", term.screen)
            self.assertNotIn(zh("等待权限确认"), term.screen)
            self.assertNotIn("rm -rf ./build".encode() + b"\n", term.screen[-400:])  # 没有执行痕迹
            self.assertFalse((self.project / "build").exists())

            # post_tool_use 的 inject: true:命令 stdout 进下一次模型请求
            term.send("write it")
            term.wait_for(lambda: b"AFTERLINTOK" in term.screen, "reply after lint reminder")
            last = self.model.requests[-1]["messages"]
            lint = [m for m in last if "E2E_LINT_REMINDER" in json.dumps(m, ensure_ascii=False)]
            self.assertTrue(lint, "lint 输出应作为 system-reminder 进入模型请求")
            self.assertTrue(lint[-1]["content"].startswith("<system-reminder>\nThis is a system reminder from EiCode hook e2e-lint"), lint[-1]["content"][:120])
            self.assertIn(b"hook e2e-lint", term.screen)

            # /trust 后项目级规则生效:下一轮的首个请求带项目注入
            term.send("/trust")
            term.wait_for(lambda: zh("已信任") in term.screen, "trust acknowledged")
            term.send("hello")
            term.wait_for(lambda: b"SAWPROJECTOK" in term.screen, "project reminder reached the model")
            term.send("/hooks")
            term.wait_for(lambda: b"project" in term.screen and zh("1 条规则") in term.screen, "project layer loaded in /hooks")

    def test_zero_with_json_exponent_is_denied(self):
        hooks = self.home / ".eicode" / "hooks.yaml"
        hooks.write_text('''hooks:
  - id: deny-zero
    event: pre_tool_use
    if: tool_name == "write" && tool_input.n == 0
    reject: true
    reason: "E2E_ZERO_DENIED"
''')
        self.model.numeric_writes = {
            "write plain zero": ("0", "plain.txt"),
            "write exponent zero": ("0e-400", "exponent.txt"),
            "write nonzero": ("1e0", "nonzero.txt"),
        }
        with self.launch() as term:
            for prompt, (number, path) in self.model.numeric_writes.items():
                record = self.turn(term, prompt)
                results = [b for m in record["messages"] for b in m["blocks"] if b["kind"] == "tool_result"]
                self.assertEqual(len(results), 1)
                result = results[0]
                with self.subTest(number=number):
                    if path == "nonzero.txt":
                        self.assertFalse(result.get("is_error"))
                        self.assertEqual((self.project / path).read_text(), "fixture\n")
                    else:
                        self.assertTrue(result.get("is_error"), result)
                        self.assertEqual(result["perm_rule"], "hook.deny-zero")
                        self.assertEqual(result["content"], "E2E_ZERO_DENIED")
                        self.assertFalse((self.project / path).exists())

    def test_hooks_file_errors_are_reported(self):
        (self.home / ".eicode" / "hooks.yaml").write_text("hooks:\n  - { id: broken, event: nope }\n")
        with self.launch() as term:
            term.wait_for(lambda: zh("hook 规则未生效") in term.screen, "startup notice about broken hooks.yaml")
            term.wait_for(lambda: b"broken" in term.screen, "error mentions the rule id")
            term.send("/hooks")
            term.wait_for(lambda: zh("校验失败") in term.screen, "/hooks shows validation failure")


if __name__ == "__main__":
    unittest.main()
