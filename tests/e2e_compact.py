#!/usr/bin/env python3
"""CLI acceptance tests: real PTY, local scripted SSE, isolated EiCode home.

Run with python3 tests/e2e_compact.py -v (macOS/Linux, Python 3.11+, Go required).
"""

import errno
import fcntl
import http.server
import json
import os
from pathlib import Path
import pty
import re
import signal
import select
import shlex
import shutil
import struct
import subprocess
import tempfile
import termios
import threading
import time
import unittest
from contextlib import contextmanager

ROOT = Path(__file__).resolve().parents[1]
OLD = "E2E_OLD_USER_MESSAGE"
RECENT = "E2E_RECENT_USER_MESSAGE"
SUMMARY = "E2E_COMPACT_SUMMARY"
SECOND_SUMMARY = "E2E_SECOND_COMPACT_SUMMARY"
DRAFT = "E2E_DISCARDED_DRAFT"
USAGE_PRIMER = "raise measured usage"
AUTO_TRIGGER = "trigger auto compact"
OVERFLOW_TRIGGER = "recover overflow"
AUTO_REPLY = "E2E_AUTO_COMPACT_REPLY"
OVERFLOW_REPLY = "E2E_OVERFLOW_COMPACT_REPLY"
MID_TURN = "E2E_MID_TURN_READS"
MID_REPLY = "E2E_MID_TURN_REPLY"
MID_FILES = tuple(f"mid_{i}.txt" for i in range(1, 5))
MAX_AGGREGATE_BYTES = 100 * 1024


def message(prompt):
    return {"role": "user", "content": prompt}


def output(text):
    return {"content": text}, "stop"


def reads(*names):
    return {"tool_calls": [
        {"id": f"read_{name}", "index": i, "type": "function", "function": {
            "name": "read", "arguments": json.dumps({"path": name}),
        }} for i, name in enumerate(names)
    ]}, "tool_calls"


class Model:
    def __init__(self):
        self.requests = []
        self.overflows = 0
        self.hold_prompt = None
        self.held = threading.Event()
        self.release = threading.Event()

    def reply(self, body):
        self.requests.append(body)
        if self.hold_prompt is not None and body["messages"][-1] == message(self.hold_prompt):
            self.held.set()
            self.release.wait(12)
        if body["messages"][0]["content"].startswith("You are performing a CONTEXT COMPACTION"):
            transcript = body["messages"][-1]["content"]
            summary = SECOND_SUMMARY if SUMMARY in transcript else SUMMARY
            return output(f"<analysis>{DRAFT}</analysis><summary>{summary}</summary>")
        last = body["messages"][-1]
        if last == message("parallel reads"):
            return reads("a.txt", "b.txt", "c.txt")
        if last == message(OLD):
            return reads("old.txt")
        if last == message(OVERFLOW_TRIGGER):
            if self.overflows == 0:
                self.overflows += 1
                return None
            return output(OVERFLOW_REPLY)
        if last == message(AUTO_TRIGGER):
            return output(AUTO_REPLY)
        if last == message(MID_TURN):
            return reads(MID_FILES[0])
        if last["role"] == "tool":
            tool_id = last.get("tool_call_id")
            for finished, following in zip(MID_FILES, MID_FILES[1:]):
                if tool_id == f"read_{finished}":
                    return reads(following)
            if tool_id == f"read_{MID_FILES[-1]}":
                return output(MID_REPLY)
        if last == message(RECENT) or last == message("large response"):
            return output(("retained line with synthetic test content\n" * 600) + "RETAINED_ASSISTANT")
        return output("E2E_REPLY")


@contextmanager
def fake_provider(model):
    class Handler(http.server.BaseHTTPRequestHandler):
        def do_POST(self):
            if self.path != "/v1/chat/completions":
                self.send_error(404)
                return
            req = json.loads(self.rfile.read(int(self.headers["Content-Length"])))
            reply = model.reply(req)
            if reply is None:
                data = b'{"error":{"code":"context_length_exceeded","message":"maximum context length exceeded"}}'
                self.send_response(400)
                self.send_header("Content-Type", "application/json")
            else:
                delta, finish = reply
                last = req["messages"][-1]
                prime_usage = (last == message(USAGE_PRIMER)
                               or last.get("tool_call_id") == f"read_{MID_FILES[-2]}")
                prompt_tokens = 160_000 if prime_usage else 300
                data = ("data: " + json.dumps({"choices": [{"delta": delta, "finish_reason": finish}],
                    "usage": {"prompt_tokens": prompt_tokens, "completion_tokens": 10}})
                    + "\n\ndata: [DONE]\n\n").encode()
                self.send_response(200)
                self.send_header("Content-Type", "text/event-stream")
            self.send_header("Content-Length", str(len(data)))
            try:
                self.end_headers()
                self.wfile.write(data)
            except (BrokenPipeError, ConnectionResetError):
                pass  # Cancellation/restart tests deliberately disconnect.

        def log_message(self, *args):
            pass

    with http.server.ThreadingHTTPServer(("127.0.0.1", 0), Handler) as server:
        thread = threading.Thread(target=server.serve_forever, kwargs={"poll_interval": 0.05})
        thread.start()
        try:
            yield f"http://127.0.0.1:{server.server_port}"
        finally:
            server.shutdown()
            thread.join()


class Terminal:
    def __init__(self, binary, home, cwd, config, extra_env=None):
        self.screen = b""
        env = {**os.environ, "HOME": str(home), "TERM": "xterm-256color",
               "EICODE_API_KEY": "local-test-key", **(extra_env or {})}
        self.fd, slave = pty.openpty()
        try:
            fcntl.ioctl(slave, termios.TIOCSWINSZ, struct.pack("HHHH", 32, 112, 0, 0))
            self.process = subprocess.Popen([binary, "--config", config], cwd=cwd, env=env,
                                            stdin=slave, stdout=slave, stderr=slave, start_new_session=True)
        except BaseException:
            os.close(self.fd)
            raise
        finally:
            os.close(slave)

    def poll_until(self, predicate, timeout):
        end = time.monotonic() + timeout
        while True:
            value = predicate()
            if value:
                return value
            remaining = end - time.monotonic()
            if remaining <= 0:
                return None
            if select.select([self.fd], [], [], min(0.05, remaining))[0]:
                try:
                    data = os.read(self.fd, 65536)
                except OSError as exc:
                    if exc.errno != errno.EIO:
                        raise
                    data = b""
                if not data:
                    return predicate()
                self.screen = (self.screen + data)[-65536:]

    def wait_for(self, predicate, description):
        value = self.poll_until(predicate, timeout=12)
        if value:
            return value
        raise AssertionError(f"Timed out waiting for {description}; terminal tail: {self.screen[-1500:]!r}")

    def send(self, text):
        os.write(self.fd, text.encode() + b"\r")

    def close(self):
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


def contents(body):
    return [m["content"] for m in body["messages"] if m["role"] == "tool"]


def is_git_reminder(text):
    return text.startswith("<system-reminder>\n") and any(
        phrase in text.lower() for phrase in ("git state of the working directory", "git status of the working directory")
    )


def git_reminders(turn):
    return [block["text"] for msg in turn["messages"] if msg.get("origin") == "reminder"
            for block in msg["blocks"] if block["kind"] == "text" and is_git_reminder(block["text"])]


class CompactE2E(unittest.TestCase):
    @classmethod
    def setUpClass(cls):
        build = tempfile.TemporaryDirectory(prefix="eicode-e2e-build-")
        cls.addClassCleanup(build.cleanup)
        cls.binary = Path(build.name) / "eicode"
        subprocess.run(["go", "build", "-o", cls.binary, "./cmd/eicode"], cwd=ROOT, check=True)

    def setUp(self):
        temp = tempfile.TemporaryDirectory(prefix="eicode-e2e-")
        self.addCleanup(temp.cleanup)
        self.home = Path(temp.name)
        self.project = self.home / "project"
        self.project.mkdir()
        self.config = self.home / "config.yaml"
        self.model = Model()
        base = self.enterContext(fake_provider(self.model))
        self.config.write_text(f"provider: openai\nmodel: e2e-fixture\nbase_url: {base}\n"
                               "log:\n  dev: off\nsession_summary:\n  enabled: false\n")
        data = self.home / ".eicode"
        data.mkdir()
        (data / "memory.yaml").write_text("enabled: false\n")

    @contextmanager
    def launch(self, restored=False, extra_env=None):
        term = Terminal(self.binary, self.home, self.project, self.config, extra_env)
        try:
            ready = ("已恢复会话" if restored else "就绪").encode()
            term.wait_for(lambda: ready in term.screen, "startup status")
            yield term
        finally:
            term.close()

    def archives(self):
        return list((self.home / ".eicode" / "projects").glob("*/session-*.jsonl"))

    def records(self):
        files = self.archives()
        if not files:
            return []
        # Ignore only an incomplete record while the process is writing it.
        return [json.loads(line) for line in files[0].read_bytes().split(b"\n")[:-1]]

    def turn(self, term, prompt, *, keys=None):
        count = len(self.records())
        if keys is None:
            term.send(prompt)
        else:
            os.write(term.fd, keys)
        def completed():
            return next((r for r in self.records()[count:]
                         if r["type"] == "turn" and r["user"] == prompt), None)
        record = term.wait_for(completed, f"saved turn: {prompt}")
        self.assertEqual(record["end"], "done", record.get("error"))
        return record

    def parallel_fixture(self):
        for name in ("a", "b", "c"):
            (self.project / f"{name}.txt").write_text((name * 199 + "\n") * 200)

    def test_slash_command_fallback_and_valid_exit(self):
        with self.launch() as term:
            term.send("/resume missing-session")
            term.wait_for(lambda: "没有匹配的会话".encode() in term.screen, "local resume lookup failure")
            self.assertEqual(self.model.requests, [])
            self.assertEqual(self.archives(), [])

            prompts = ("/help status extra", "/resume 1 2", "/exit later", "/quit later")
            for i, prompt in enumerate(prompts, 1):
                with self.subTest(prompt=prompt):
                    self.turn(term, prompt)
                    self.assertEqual(len(self.model.requests), i)
                    self.assertEqual(self.model.requests[-1]["messages"][-1], message(prompt))

            term.send("/quit")
            term.wait_for(lambda: b"\x1b[?1049l" in term.screen, "clean terminal exit")
            self.assertEqual(term.process.wait(timeout=5), 0)
            self.assertEqual(len(self.model.requests), len(prompts))
            self.assertEqual([r["user"] for r in self.records() if r["type"] == "turn"], list(prompts))

    def test_slash_completion_and_pasted_arguments_stay_local(self):
        with self.launch() as term:
            os.write(term.fd, b"/m\t")
            term.wait_for(lambda: "Enter 填入".encode() in term.screen, "multiple completion choices")
            os.write(term.fd, b"\x1b[A\r")  # Wrap to /mode, then fill without executing.
            term.wait_for(lambda: "已填入 /mode".encode() in term.screen, "completion filled but not submitted")
            self.assertEqual(self.model.requests, [])
            self.assertEqual(self.archives(), [])

            # A physical Tab here would run single-match completion again and replace the status.
            term.screen = b""  # Check only output after filling /mode.
            os.write(term.fd, b"\x1b[200~\tstrict\r\x1b[201~")
            term.wait_for(lambda: b"strict" in term.screen, "pasted mode argument")
            moved = term.poll_until(lambda: "切换权限档位".encode() in term.screen, timeout=0.25)
            self.assertFalse(moved, "pasted Tab ran completion again")
            self.assertNotIn("default → strict".encode(), term.screen, "pasted newline submitted /mode")
            self.assertEqual(self.model.requests, [])
            self.assertEqual(self.archives(), [])
            os.write(term.fd, b"\r")
            term.wait_for(lambda: "default → strict".encode() in term.screen, "mode changed on Enter")
            self.assertEqual(self.model.requests, [])
            self.assertEqual(self.archives(), [])

    def test_split_paste_opener_does_not_submit_completion_draft(self):
        with self.launch() as term:
            os.write(term.fd, b"/m\t")
            term.wait_for(lambda: "Enter 填入".encode() in term.screen, "completion choices")
            term.screen = b""
            os.write(term.fd, b"\x1b")
            closed = term.poll_until(lambda: "已关闭候选".encode() in term.screen, timeout=0.06)
            self.assertFalse(closed, "first byte of the paste opener was treated as Escape")

            os.write(term.fd, b"[200~ PASTED\rLINE\x1b[201~")

            def submitted():
                return b"\x1b[?25l" in term.screen or self.archives() or self.model.requests

            term.wait_for(lambda: b"LINE" in term.screen or submitted(), "pasted text in the draft")
            self.assertFalse(term.poll_until(submitted, timeout=0.25), "pasted Enter submitted the draft")
            prompt = "/m PASTED\nLINE"
            self.turn(term, prompt, keys=b"\r")
            self.assertEqual([req["messages"][-1] for req in self.model.requests], [message(prompt)])

    def test_escape_and_later_text_remain_separate_keys(self):
        with self.launch() as term:
            os.write(term.fd, b"/m\t")
            term.wait_for(lambda: "Enter 填入".encode() in term.screen, "completion choices")
            os.write(term.fd, b"\x1b")
            time.sleep(0.08)
            self.turn(term, "/mx", keys=b"x\r")
            self.assertEqual([req["messages"][-1] for req in self.model.requests], [message("/mx")])

    def test_escape_with_nothing_open_keeps_draft_and_focus(self):
        with self.launch() as term:
            os.write(term.fd, b"/m")
            term.wait_for(lambda: b"/m" in term.screen, "draft")
            os.write(term.fd, b"\x1b")
            time.sleep(1.3)  # The lone Escape is delivered well before the next key.
            term.screen = b""
            term.poll_until(lambda: False, timeout=0.3)
            self.assertIn(b"/m", term.screen, "Escape with nothing open cleared the draft")
            self.assertEqual(self.model.requests, [])
            self.turn(term, "/mX", keys=b"X\r")

    def test_escape_after_paste_expiry_closes_completion(self):
        with self.launch() as term:
            os.write(term.fd, b"/m\t")
            term.wait_for(lambda: "Enter 填入".encode() in term.screen, "completion choices")
            os.write(term.fd, b"\x1b[200~abandoned")
            time.sleep(1.25)
            os.write(term.fd, b"\x1b")
            time.sleep(0.08)
            self.turn(term, "/mx", keys=b"x\r")
            self.assertEqual([req["messages"][-1] for req in self.model.requests], [message("/mx")])

    def test_bracketed_paste_preserves_tabs_and_newlines(self):
        with self.launch() as term:
            os.write(term.fd, b"\x1b[200~//plan\tkeep\tspacing\r\nsecond line\nPASTE-LAST-LINE\x1b[201~")
            term.wait_for(lambda: b"PASTE-LAST-LINE" in term.screen, "multiline paste ready to edit")
            term.screen = b""
            os.write(term.fd, b"!")

            def edit_at_input_cursor():
                # The frame ends with the visible cursor immediately after the edit.
                echo = re.search(rb"\x1b\[(\d+);(\d+)H(?:\x1b\[[0-9;]*m)*!", term.screen)
                if echo is None:
                    return False
                row, column = map(int, echo.groups())
                tail, frame_end, _ = term.screen[echo.end():].partition(b"\x1b[?2026l")
                cursor = b"\x1b[%d;%dH\x1b[?25h" % (row, column + 1)
                return bool(frame_end) and tail.endswith(cursor)

            def started_submission():
                # The TUI hides the input cursor as soon as first-turn preparation starts.
                return (b"\x1b[?25l" in term.screen or term.process.poll() is not None
                        or bool(self.archives()) or bool(self.model.requests))

            term.wait_for(lambda: edit_at_input_cursor() or started_submission(), "edit at the input cursor")
            self.assertFalse(term.poll_until(started_submission, timeout=0.5),
                             "paste submitted before the physical Enter")
            self.assertTrue(edit_at_input_cursor(), "the edit must still be in the input box")

            os.write(term.fd, b"\r")
            term.wait_for(lambda: self.model.requests, "edited paste submitted on Enter")
            self.assertEqual(len(self.model.requests), 1)
            self.assertEqual(self.model.requests[0]["messages"][-1],
                             message("/plan\tkeep\tspacing\nsecond line\nPASTE-LAST-LINE!"),
                             "paste must preserve literal Tabs, normalized newlines, and the edit")

    def test_unterminated_paste_preserves_draft_and_next_keys(self):
        with self.launch() as term:
            os.write(term.fd, b"DRAFT-\x1b[200~/quit\r\x1b[20")
            term.wait_for(lambda: b"DRAFT-" in term.screen, "draft before interrupted paste")
            time.sleep(1.25)  # Exercise the reader's real one-second idle deadline.
            self.turn(term, "DRAFT-KEPT", keys=b"KEPT\r")
            self.assertEqual(len(self.model.requests), 1)
            self.assertEqual(self.model.requests[-1]["messages"][-1], message("DRAFT-KEPT"))

    def test_late_paste_tail_cannot_submit_draft(self):
        with self.launch() as term:
            os.write(term.fd, b"DRAFT-\x1b[200~abandoned")
            term.wait_for(lambda: b"DRAFT-" in term.screen, "draft before paste expiry")
            time.sleep(1.25)  # Let the terminal reader discard the incomplete frame while idle.
            term.screen = b""
            os.write(term.fd, b"LATE-PASTE-TAIL\r\x1b[201~KEPT")

            def submitted():
                return (b"\x1b[?25l" in term.screen or term.process.poll() is not None
                        or bool(self.archives()) or bool(self.model.requests))

            term.wait_for(lambda: b"KEPT" in term.screen or submitted(), "input after the late close")
            self.assertFalse(term.poll_until(submitted, timeout=0.5), "late paste sent the draft")
            self.assertNotIn(b"LATE-PASTE-TAIL", term.screen)
            self.turn(term, "DRAFT-KEPT", keys=b"\r")
            self.assertEqual([req["messages"][-1] for req in self.model.requests], [message("DRAFT-KEPT")])

    def test_delayed_late_close_keeps_following_keys_and_paste(self):
        self.check_split_late_close((b"LATE-TAIL\r\x1b[20",), b"1~")

    def test_late_close_split_after_escape_preserves_focus(self):
        self.check_split_late_close((b"\x1b",), b"[201~")

    def test_late_close_after_prefix_mismatch_cannot_submit_draft(self):
        self.check_split_late_close((b"LATE-TAIL\r\x1b[20", b"x"), b"\x1b[201~")

    def test_damaged_marker_in_same_read_cannot_submit_draft(self):
        self.check_split_late_close((b"LATE-TAIL\r\x1b[20x",), b"\x1b[201~")

    def test_complete_mouse_report_cannot_release_paste_enter(self):
        self.check_split_late_close((b"\x1b", b"[DLATE-TAIL\r\x1b[<64;23;9M"), b"\x1b[201~")

    def test_shortened_marker_cannot_release_paste_enter(self):
        self.check_split_late_close((b"LATE-TAIL\x1b[20", b"~\r"), b"\x1b[201~")

    def test_missing_marker_digit_cannot_release_paste_enter(self):
        self.check_split_late_close((b"LATE-TAIL\x1b[21~\r",), b"\x1b[201~")

    def test_kitty_spelled_marker_cannot_release_paste_enter(self):
        self.check_split_late_close((b"LATE-TAIL\x1b[200u\r",), b"\x1b[201~")

    def test_release_escape_keeps_later_bytes_quarantined(self):
        with self.launch() as term:
            os.write(term.fd, b"/m\t")
            term.wait_for(lambda: "Enter 填入".encode() in term.screen, "completion choices")
            os.write(term.fd, b"\x1b[200~abandoned")
            time.sleep(1.25)
            term.screen = b""
            os.write(term.fd, b"\x1b")
            time.sleep(0.08)
            os.write(term.fd, b"x\x1b[21~\r")
            term.wait_for(lambda: "已关闭候选".encode() in term.screen, "Escape closed completion")

            def submitted():
                return (b"\x1b[?25l" in term.screen or term.process.poll() is not None
                        or bool(self.archives()) or bool(self.model.requests))

            self.assertFalse(term.poll_until(submitted, timeout=0.25), "Enter after a released Escape submitted the draft")
            os.write(term.fd, b"\x1b[201~KEPT")
            term.wait_for(lambda: b"KEPT" in term.screen, "keys after the old close")
            self.assertFalse(term.poll_until(submitted, timeout=0.25), "old close submitted the draft")
            self.turn(term, "/mKEPT", keys=b"\r")

    def test_expired_escape_still_swallows_late_close(self):
        with self.launch() as term:
            os.write(term.fd, b"/m\t")
            term.wait_for(lambda: "Enter 填入".encode() in term.screen, "completion choices")
            os.write(term.fd, b"\x1b[200~abandoned")
            time.sleep(1.25)
            os.write(term.fd, b"\x1b")
            time.sleep(1.25)  # The Escape quarantine expires before the close arrives.
            self.turn(term, "/mKEPT", keys=b"[201~KEPT\r")
            term.wait_for(lambda: "已关闭候选".encode() in term.screen, "Escape closed completion")

    def test_escape_and_rune_within_join_window_form_alt_after_paste_expiry(self):
        with self.launch() as term:
            os.write(term.fd, b"/m\t")
            term.wait_for(lambda: "Enter 填入".encode() in term.screen, "completion choices")
            os.write(term.fd, b"\x1b[200~abandoned")
            time.sleep(1.25)
            term.screen = b""
            os.write(term.fd, b"\x1b")
            os.write(term.fd, b"x")
            os.write(term.fd, b"\r")
            term.wait_for(lambda: "已填入 /m".encode() in term.screen, "completion filled by Enter")
            self.assertNotIn("已关闭候选".encode(), term.screen, "Escape and x were split")
            self.assertEqual(self.model.requests, [])

    def test_escape_does_not_join_following_paste_opener_after_paste_expiry(self):
        with self.launch() as term:
            os.write(term.fd, b"/m\t")
            term.wait_for(lambda: "Enter 填入".encode() in term.screen, "completion choices")
            os.write(term.fd, b"\x1b[200~abandoned")
            time.sleep(1.25)
            term.screen = b""
            os.write(term.fd, b"\x1b")
            time.sleep(0.006)
            os.write(term.fd, b"\x1b")  # First byte of the new opener, within the key-join window.
            term.wait_for(lambda: "已关闭候选".encode() in term.screen, "typed Escape closed completion")
            os.write(term.fd, b"[200~ PASTED\rLINE\x1b[201~")

            def submitted():
                return b"\x1b[?25l" in term.screen or self.archives() or self.model.requests

            term.wait_for(lambda: b"LINE" in term.screen or submitted(), "pasted text in the draft")
            self.assertFalse(term.poll_until(submitted, timeout=0.25), "pasted Enter submitted the draft")
            self.turn(term, "/m PASTED\nLINE", keys=b"\r")

    def test_expired_escape_matches_fragmented_late_close(self):
        with self.launch() as term:
            os.write(term.fd, b"/m\t")
            term.wait_for(lambda: "Enter 填入".encode() in term.screen, "completion choices")
            os.write(term.fd, b"\x1b[200~abandoned")
            time.sleep(1.25)
            os.write(term.fd, b"\x1b")
            time.sleep(1.25)  # The Escape quarantine expires before the close arrives.
            term.wait_for(lambda: "已关闭候选".encode() in term.screen, "Escape closed completion")
            term.screen = b""
            os.write(term.fd, b"[20")
            self.assertFalse(term.poll_until(lambda: b"/m[20" in term.screen, timeout=0.06),
                             "close fragment after the expired Escape leaked into the draft")
            self.turn(term, "/mKEPT", keys=b"1~KEPT\r")

    def test_expired_escape_quarantines_damaged_close(self):
        with self.launch() as term:
            os.write(term.fd, b"/m\t")
            term.wait_for(lambda: "Enter 填入".encode() in term.screen, "completion choices")
            os.write(term.fd, b"\x1b[200~abandoned")
            time.sleep(1.25)
            os.write(term.fd, b"\x1b")
            time.sleep(1.25)
            term.wait_for(lambda: "已关闭候选".encode() in term.screen, "Escape closed completion")
            term.screen = b""
            os.write(term.fd, b"[20x\r")

            def submitted():
                return b"\x1b[?25l" in term.screen or self.archives() or self.model.requests

            self.assertFalse(term.poll_until(submitted, timeout=0.5), "damaged close after the expired Escape submitted the draft")
            os.write(term.fd, b"\x1b[201~KEPT")
            term.wait_for(lambda: b"KEPT" in term.screen, "keys after the old close")
            self.assertFalse(term.poll_until(submitted, timeout=0.25), "old close submitted the draft")
            self.turn(term, "/mKEPT", keys=b"\r")

    def test_close_fragment_queued_across_deadline_is_retained(self):
        with self.launch() as term:
            os.write(term.fd, b"/m\t")
            term.wait_for(lambda: "Enter 填入".encode() in term.screen, "completion choices")
            os.write(term.fd, b"\x1b[200~abandoned")
            time.sleep(1.25)
            os.write(term.fd, b"\x1b")
            time.sleep(0.1)  # The Escape is read into quarantine before the process stops.
            term.process.send_signal(signal.SIGSTOP)
            stopped = term.poll_until(
                lambda: os.WIFSTOPPED(os.waitpid(term.process.pid, os.WUNTRACED | os.WNOHANG)[1]), timeout=2)
            self.assertTrue(stopped, "process did not stop while the Escape was quarantined")
            time.sleep(1.3)
            os.write(term.fd, b"[20")  # Queued while the process is stopped past its deadline.
            term.process.send_signal(signal.SIGCONT)
            term.wait_for(lambda: "已关闭候选".encode() in term.screen, "Escape closed completion")
            term.screen = b""
            time.sleep(0.3)
            term.poll_until(lambda: False, timeout=0.1)
            self.assertNotIn(b"/m[20", term.screen, "queued close fragment leaked after resume")
            self.turn(term, "/mKEPT", keys=b"1~KEPT\r")

    def test_frame_trailing_escape_quarantines_damaged_close(self):
        with self.launch() as term:
            os.write(term.fd, b"DRAFT-\x1b[200~abandoned\x1b")
            term.wait_for(lambda: b"DRAFT-" in term.screen, "draft before paste expiry")
            time.sleep(1.25)
            term.screen = b""
            os.write(term.fd, b"[20x\r")

            def submitted():
                return b"\x1b[?25l" in term.screen or self.archives() or self.model.requests

            self.assertFalse(term.poll_until(submitted, timeout=0.5), "damaged close after the frame Escape submitted the draft")
            self.assertNotIn(b"/m[20", term.screen, "damaged close leaked into the draft")
            os.write(term.fd, b"\x1b[201~KEPT")
            term.wait_for(lambda: b"KEPT" in term.screen, "keys after the old close")
            self.assertFalse(term.poll_until(submitted, timeout=0.25), "old close submitted the draft")
            self.turn(term, "DRAFT-KEPT", keys=b"\r")

    def test_split_arrow_in_slow_fragments_moves_cursor_after_paste_expiry(self):
        with self.launch() as term:
            os.write(term.fd, b"DRAFT-\x1b[200~abandoned")
            term.wait_for(lambda: b"DRAFT-" in term.screen, "draft before paste expiry")
            time.sleep(1.25)
            for fragment in (b"\x1b", b"[", b"1;1"):
                os.write(term.fd, fragment)
                time.sleep(0.65)
            self.turn(term, "DRAFTX-", keys=b"DX\r")

    def test_frame_trailing_escape_holds_slow_damaged_fragments(self):
        with self.launch() as term:
            os.write(term.fd, b"DRAFT-\x1b[200~abandoned\x1b")
            term.wait_for(lambda: b"DRAFT-" in term.screen, "draft before paste expiry")
            time.sleep(1.25)
            term.screen = b""
            for fragment in (b"[", b"20", b"x\r"):
                os.write(term.fd, fragment)
                time.sleep(0.65)

            def submitted():
                return b"\x1b[?25l" in term.screen or self.archives() or self.model.requests

            self.assertFalse(term.poll_until(submitted, timeout=0.5), "slow damaged close submitted the draft")
            os.write(term.fd, b"\x1b[201~KEPT")
            term.wait_for(lambda: b"KEPT" in term.screen, "keys after the old close")
            self.assertFalse(term.poll_until(submitted, timeout=0.25), "old close submitted the draft")
            self.turn(term, "DRAFT-KEPT", keys=b"\r")

    def test_dispatched_escape_is_not_borrowed_by_late_opener(self):
        with self.launch() as term:
            os.write(term.fd, b"/m\t")
            term.wait_for(lambda: "Enter 填入".encode() in term.screen, "completion choices")
            os.write(term.fd, b"\x1b[200~abandoned")
            time.sleep(1.25)
            os.write(term.fd, b"\x1b")
            term.wait_for(lambda: "已关闭候选".encode() in term.screen, "Escape closed completion")
            term.screen = b""
            # An opener without its own Escape cannot be a fresh paste; the late close still matches.
            self.turn(term, "/mKEPT", keys=b"[200~OLD-TAIL\r\x1b[201~KEPT\r")
            self.assertNotIn(b"OLD-TAIL", term.screen, "late opener was pasted into the draft")

    def test_second_lone_escape_after_release_reaches_app(self):
        with self.launch() as term:
            os.write(term.fd, b"/m\t")
            term.wait_for(lambda: "Enter 填入".encode() in term.screen, "completion choices")
            os.write(term.fd, b"\x1b[200~abandoned")
            time.sleep(1.25)
            os.write(term.fd, b"\x1b")
            term.wait_for(lambda: "已关闭候选".encode() in term.screen, "first Escape closed completion")
            os.write(term.fd, b"\x1b")
            time.sleep(1.25)  # The second Escape expires while no completion is open.
            term.screen = b""
            os.write(term.fd, b"x\r")
            # With no completion open, go-tui's TextArea blurs on Escape and drops later keys;
            # a submitted /mx here would mean the second Escape never reached the app.
            term.poll_until(lambda: False, timeout=0.8)
            self.assertIsNone(term.process.poll(), "app exited")
            self.assertEqual(self.model.requests, [], "second Escape was swallowed; x and Enter went through")

    def test_split_ss3_arrow_joins_after_paste_expiry(self):
        with self.launch() as term:
            os.write(term.fd, b"DRAFT-\x1b[200~abandoned")
            term.wait_for(lambda: b"DRAFT-" in term.screen, "draft before paste expiry")
            time.sleep(1.25)
            os.write(term.fd, b"\x1bO")
            time.sleep(0.1)
            self.turn(term, "DRAFTX-", keys=b"DX\r")

    def test_split_left_key_moves_cursor_after_paste_expiry(self):
        with self.launch() as term:
            os.write(term.fd, b"DRAFT-\x1b[200~abandoned")
            term.wait_for(lambda: b"DRAFT-" in term.screen, "draft before paste expiry")
            time.sleep(1.25)
            os.write(term.fd, b"\x1b")
            time.sleep(0.06)
            self.turn(term, "DRAFTX-", keys=b"[DX\r")
            self.assertEqual([req["messages"][-1] for req in self.model.requests], [message("DRAFTX-")])

    def check_split_late_close(self, fragments, close):
        with self.launch() as term:
            os.write(term.fd, b"DRAFT-\x1b[200~abandoned")
            term.wait_for(lambda: b"DRAFT-" in term.screen, "draft before paste expiry")
            time.sleep(1.25)
            term.screen = b""

            def submitted():
                return (b"\x1b[?25l" in term.screen or term.process.poll() is not None
                        or bool(self.archives()) or bool(self.model.requests))

            for fragment in fragments:
                os.write(term.fd, fragment)
                self.assertFalse(term.poll_until(submitted, timeout=0.06),
                                 "partial close submitted the draft or hid the input cursor")
            os.write(term.fd, close + b"KEPT-\x1b[200~NEW\tPASTE\r\nLINE\x1b[201~")
            term.wait_for(lambda: b"NEW PASTE" in term.screen or submitted(), "keys and new paste after the old close")
            self.assertFalse(term.poll_until(submitted, timeout=0.25), "paste sent the draft")
            self.assertNotIn(b"LATE-TAIL", term.screen)
            prompt = "DRAFT-KEPT-NEW\tPASTE\nLINE"
            self.turn(term, prompt, keys=b"\r")
            self.assertEqual([req["messages"][-1] for req in self.model.requests], [message(prompt)])

    def test_drafts_do_not_archive_until_first_send(self):
        with self.launch() as term:
            self.assertEqual(self.archives(), [])
            term.send("/new")
            term.wait_for(lambda: "已开启新会话".encode() in term.screen, "new draft")
            term.send("/clear")
            term.send("/rename DRAFT-TITLE")
            term.wait_for(lambda: b"DRAFT-TITLE" in term.screen, "draft rename")
            self.assertEqual(self.archives(), [])
            self.assertEqual(self.model.requests, [])
            row = self.turn(term, "FIRST-CHAT-MESSAGE")
            self.assertTrue(row["completes_first_prompt"])
            self.assertEqual([r["type"] for r in self.records()],
                             ["meta", "env", "rename", "first_prompt", "turn"])
        with self.launch(restored=True) as term:
            self.turn(term, "NEXT-CHAT-MESSAGE")
            self.assertEqual(self.model.requests[-1]["messages"].count(message("FIRST-CHAT-MESSAGE")), 1)

    def test_unfinished_first_prompt_restores_without_resending(self):
        prompt = "INTERRUPTED-FIRST-PROMPT"
        self.model.hold_prompt = prompt
        try:
            with self.launch() as term:
                term.send(prompt)
                term.wait_for(self.model.held.is_set, "first request held by provider")
                self.assertEqual([r["type"] for r in self.records()], ["meta", "env", "first_prompt"])
                self.assertEqual(self.records()[-1]["user"], prompt)
                term.process.kill()
                term.process.wait(timeout=5)
        finally:
            self.model.release.set()
        with self.launch(restored=True) as term:
            term.wait_for(lambda: prompt.encode() in term.screen and "首轮未完成".encode() in term.screen,
                          "unfinished first input restored")
            self.turn(term, "MANUAL-FOLLOWUP")
            self.assertEqual(len(self.model.requests), 2)
            self.assertEqual(self.model.requests[-1]["messages"].count(message(prompt)), 1)

    def test_cancel_first_preparation_preserves_first_plan_reminder(self):
        git = self.init_git_project()
        (self.project / "unsaved.txt").write_text("untracked change\n")
        marker = self.home / "git-status-started"
        allow_status = self.home / "allow-git-status"
        wrapper = self.home / "git"
        wrapper.write_text("#!/bin/sh\n"
                           f'if [ "$3" = status ] && [ ! -f {shlex.quote(str(allow_status))} ]; then\n'
                           f"  touch {shlex.quote(str(marker))}\n  exec sleep 30\nfi\n"
                           f'exec {shlex.quote(git)} "$@"\n')
        wrapper.chmod(0o700)
        with self.launch(extra_env={"PATH": f"{self.home}{os.pathsep}{os.environ['PATH']}"}) as term:
            term.send("/plan")
            term.wait_for(lambda: "已进入 Plan".encode() in term.screen, "entered Plan")
            term.send("CANCEL-DURING-GIT")
            term.wait_for(lambda: marker.exists() and b"CANCEL-DURING-GIT" in term.screen, "slow Git probe")
            os.write(term.fd, b"\x03")
            term.wait_for(lambda: "已取消".encode() in term.screen, "first preparation canceled")
            rows = self.records()
            self.assertEqual(self.model.requests, [])
            self.assertEqual(rows[-2]["user"], "CANCEL-DURING-GIT")
            self.assertEqual(rows[-1]["end"], "canceled")
            self.assertIn("Git state: unknown", rows[1]["message"]["blocks"][0]["text"])

            timed_out = self.turn(term, "FIRST-ACTUAL-PLAN-REQUEST")
            self.assertEqual(git_reminders(timed_out), [], "timed-out probe must not say the worktree is clean")
            self.assertEqual(len(self.model.requests), 1)
            messages = self.model.requests[-1]["messages"]
            self.assertTrue(any("Plan mode is active." in m["content"] for m in messages))
            self.assertFalse(any(is_git_reminder(m["content"]) for m in messages))

            allow_status.touch()
            resolved = self.turn(term, "GIT-AVAILABLE-AGAIN")
            status, = git_reminders(resolved)
            self.assertIn("1 file(s) changed", status)
            self.assertIn(message(status), self.model.requests[-1]["messages"])
            self.assertEqual(self.records()[1], rows[1], "the original snapshot must not be rewritten")

    def init_git_project(self):
        git = shutil.which("git")
        if git is None:
            self.skipTest("Git is required for the probe fixture")
        subprocess.run([git, "init", "-q", self.project], check=True)
        self.git(git, "config", "user.email", "fixture@example.test")
        self.git(git, "config", "user.name", "EiCode fixture")
        self.git(git, "config", "status.showUntrackedFiles", "normal")
        self.git(git, "commit", "--allow-empty", "-qm", "initial")
        return git

    def git(self, executable, *args):
        return subprocess.check_output([executable, "-C", self.project, *args], text=True).strip()

    def test_restored_session_detects_git_head_change(self):
        git = self.init_git_project()
        with self.launch() as term:
            self.turn(term, "SNAPSHOT-BEFORE-GIT-CHANGE")
            self.git(git, "commit", "--allow-empty", "-qm", "reported before exit")
            old_head = self.git(git, "rev-parse", "--short", "HEAD")
            old_status, = git_reminders(self.turn(term, "STORE-HEAD-BEFORE-EXIT"))
            self.assertIn(old_head, old_status)

        self.git(git, "commit", "--allow-empty", "-qm", "changed while exited")
        new_head = self.git(git, "rev-parse", "--short", "HEAD")
        with self.launch(restored=True) as term:
            new_status, = git_reminders(self.turn(term, "GIT-HEAD-AFTER-RESTART"))
            self.assertIn(new_head, new_status)
            self.assertNotIn(old_head, new_status)
            messages = self.model.requests[-1]["messages"]
            self.assertIn(message(old_status), messages)
            self.assertIn(message(new_status), messages)
            self.assertEqual(git_reminders(self.turn(term, "GIT-HEAD-UNCHANGED")), [])

    def test_legacy_session_detects_change_after_environment_snapshot_append(self):
        git = self.init_git_project()
        old_head = self.git(git, "rev-parse", "--short", "HEAD")
        archive = self.home / ".eicode" / "projects" / "legacy" / "session-legacy.jsonl"
        archive.parent.mkdir(parents=True)
        header = {"type": "meta", "id": "legacy-session", "cwd": str(self.project.resolve()),
                  "provider": "openai", "model": "e2e-fixture"}
        first_turn = {"type": "turn", "user": "Legacy question", "blocks": [{"kind": "text", "text": "Legacy reply"}]}
        archive.write_text(json.dumps(header) + "\n" + json.dumps(first_turn) + "\n")
        original = archive.read_bytes()

        with self.launch(restored=True) as term:
            rows = self.records()
            self.assertEqual([r["type"] for r in rows], ["meta", "turn", "env"])
            snapshot = rows[-1]["message"]["blocks"][0]["text"]
            self.assertIn(old_head, snapshot)
            self.assertEqual(self.model.requests, [])

            self.git(git, "commit", "--allow-empty", "-qm", "after startup appended env")
            new_head = self.git(git, "rev-parse", "--short", "HEAD")
            status, = git_reminders(self.turn(term, "LEGACY-SESSION-NEW-HEAD"))
            self.assertIn(new_head, status)
            self.assertIn(message(snapshot), self.model.requests[-1]["messages"])
            self.assertIn(message(status), self.model.requests[-1]["messages"])
            self.assertEqual(self.records()[:len(rows)], rows)
            self.assertTrue(archive.read_bytes().startswith(original))

    def test_unreadable_git_head_does_not_claim_worktree_changed(self):
        git = self.init_git_project()
        with self.launch() as term:
            self.turn(term, "BEFORE-BROKEN-HEAD")
            head = self.project / ".git" / "HEAD"
            previous = head.read_bytes()
            head.write_text("broken HEAD\n")
            damaged = self.turn(term, "DURING-BROKEN-HEAD")
            self.assertEqual(git_reminders(damaged), [])
            self.assertFalse(any(is_git_reminder(m["content"]) for m in self.model.requests[-1]["messages"]))

            head.write_bytes(previous)
            self.assertEqual(git_reminders(self.turn(term, "RESTORED-SAME-HEAD")), [])
            self.git(git, "commit", "--allow-empty", "-qm", "after restoring the repository")
            changed, = git_reminders(self.turn(term, "AFTER-HEAD-RECOVERY"))
            self.assertIn(self.git(git, "rev-parse", "--short", "HEAD"), changed)

    def test_branch_named_detached_and_detaching_are_distinct(self):
        git = self.init_git_project()
        self.git(git, "checkout", "-qb", "(detached)")
        head = self.git(git, "rev-parse", "--short", "HEAD")
        with self.launch() as term:
            self.turn(term, "ON-BRANCH-NAMED-DETACHED")
            snapshot = self.records()[1]["message"]["blocks"][0]["text"]
            self.assertIn(f"Git: branch (detached) @ {head}", snapshot)
            self.git(git, "checkout", "--detach", "-q")
            self.assertEqual(self.git(git, "rev-parse", "--short", "HEAD"), head)
            status, = git_reminders(self.turn(term, "NOW-ACTUALLY-DETACHED"))
            self.assertIn(f"branch HEAD @ {head}", status)

    def test_resume_uses_new_rename_with_stale_index_and_large_archive(self):
        with self.launch() as term:
            self.turn(term, "QUESTION-WITH-TITLE")
            archive, = self.archives()
            index = archive.with_suffix(".meta.json")
            term.send("/rename OLD-TITLE-FROM-INDEX")
            term.wait_for(lambda: b"OLD-TITLE-FROM-INDEX" in term.screen, "indexed rename")
            stale_index = index.read_bytes()
            meta = json.loads(stale_index)
            self.assertEqual(meta["title"], "OLD-TITLE-FROM-INDEX")
            self.assertEqual(meta["archive_size"], archive.stat().st_size)
            term.send("/rename NEW-TITLE-FROM-ARCHIVE")
            term.wait_for(lambda: json.loads(index.read_bytes())["title"] == "NEW-TITLE-FROM-ARCHIVE",
                          "persisted newer rename")

        # Emulate an archive that advanced without its index, beyond the preview limit.
        index.write_bytes(stale_index)
        with archive.open("a") as out:
            out.write(json.dumps({"type": "turn", "user": "large record", "padding": "x" * (256 << 10)}) + "\n")
        before = archive.read_bytes()
        with self.launch(restored=True) as term:
            term.send("/resume")
            term.wait_for(lambda: b"NEW-TITLE-FROM-ARCHIVE" in term.screen, "newer title in resume list")
            self.assertNotIn(b"OLD-TITLE-FROM-INDEX", term.screen)
            self.assertEqual(len(self.model.requests), 1)
            self.assertEqual(archive.read_bytes(), before)

    def test_l1_request_view_and_original_jsonl(self):
        self.parallel_fixture()
        with self.launch() as term:
            record = self.turn(term, "parallel reads")
            prefix = self.model.requests[-1]["messages"]
            first = contents(self.model.requests[-1])
            self.assertEqual(len(first), 3)
            self.assertLessEqual(sum(len(s.encode()) for s in first), MAX_AGGREGATE_BYTES)
            self.assertEqual(sum("is saved to" in s for s in first), 1)
            originals = [b["content"] for m in record["messages"] for b in m["blocks"]
                         if b["kind"] == "tool_result"]
            self.assertEqual(len(originals), 3)
            self.assertTrue(all(len(s) >= 40_000 and "is saved to" not in s for s in originals))
            spills = list((self.home / ".eicode" / "projects").glob("*/tool-results/*.txt"))
            self.assertEqual(len(spills), 1)
            self.assertIn(spills[0].read_text(), originals)
            self.turn(term, "another turn")
            self.assertEqual(self.model.requests[-1]["messages"][:len(prefix)], prefix)

    def test_l1_frozen_preview_after_restart(self):
        self.parallel_fixture()
        with self.launch() as term:
            self.turn(term, "parallel reads")
            first = contents(self.model.requests[-1])
        with self.launch(restored=True) as term:
            self.turn(term, "after restart")
            resumed = contents(self.model.requests[-1])
        self.assertTrue(any("is saved to" in c for c in first))
        self.assertTrue(first == resumed, "restored request changed the frozen preview (including its spill path)")

    def seed_compactable_history(self, term):
        (self.project / "old.txt").write_text("E2E_FILE_SNIPPET\n")
        for prompt in (OLD, "middle one", "middle two", "large response", RECENT):
            self.turn(term, prompt)

    def compact_manually(self, term, summary=SUMMARY, *, focus=""):
        before = len(self.records())
        term.send(f"/compact {focus}" if focus else "/compact")
        record = term.wait_for(lambda: next((r for r in self.records()[before:]
                                             if r["type"] == "compact"), None),
                               "new manual compaction record")
        self.assertEqual(record["trigger"], "manual")
        self.assertEqual(record["summary"], summary)
        self.assertNotIn(DRAFT, json.dumps(record))
        req = self.model.requests[-1]
        self.assertFalse(req.get("tools"))
        if summary == SUMMARY:
            term.wait_for(lambda: "手动压缩".encode() in term.screen, "visible compaction divider")
            self.assertIn("E2E_FILE_SNIPPET", json.dumps(record))
            self.assertIn(OLD, json.dumps(req))
        self.assertTrue(any(r.get("user") == OLD for r in self.records()))
        return req

    def assert_compact_context(self, summary=SUMMARY):
        body = self.model.requests[-1]
        text = json.dumps(body["messages"])
        self.assertIn(RECENT, text)
        self.assertIn("RETAINED_ASSISTANT", text)
        self.assertTrue(summary in text and OLD not in text,
                        f"summary in API request: {summary in text}; raw old user message in API request: {OLD in text}")

    def assert_compact_followup(self, term, previous, reply, trigger):
        before = len(self.model.requests)
        self.turn(term, f"follow up after {trigger}")
        self.assertEqual(len(self.model.requests) - before, 1, "follow-up should not summarize again")
        self.assertEqual([r["trigger"] for r in self.records() if r["type"] == "compact"], [trigger])
        self.assert_compact_context()
        messages = self.model.requests[-1]["messages"]
        self.assertTrue(message(previous) in messages, f"follow-up lost the {trigger} trigger prompt")
        self.assertTrue({"role": "assistant", "content": reply} in messages,
                        f"follow-up lost the assistant reply after {trigger} compaction")

    def test_manual_compact_next_turn(self):
        with self.launch() as term:
            self.seed_compactable_history(term)
            self.compact_manually(term)
            self.turn(term, "after compact")
            self.assert_compact_context()

    def test_manual_compact_focus_is_not_a_chat_turn(self):
        focus = "Keep migration decisions and follow-ups"
        with self.launch() as term:
            self.seed_compactable_history(term)
            before = self.records()
            requests = len(self.model.requests)
            req = self.compact_manually(term, focus=focus)
            self.assertEqual(len(self.model.requests), requests + 1)
            self.assertIn(f"<focus>\n{focus}\n</focus>", req["messages"][-1]["content"])
            self.assertEqual(self.records()[:-1], before)
            self.assertEqual(self.records()[-1]["type"], "compact")
            self.assertNotIn(focus, json.dumps(self.records()))
            self.turn(term, "after focused compact")
            self.assert_compact_context()
            self.assertNotIn(focus, json.dumps(self.model.requests[-1]["messages"]))

    def test_manual_compact_after_restart(self):
        with self.launch() as term:
            self.seed_compactable_history(term)
            self.compact_manually(term)
        with self.launch(restored=True) as term:
            self.turn(term, "resume compacted chat")
            self.assert_compact_context()

    def test_repeated_manual_compact_uses_latest_summary(self):
        fresh = "E2E_FRESH_USER_MESSAGE"
        def assert_second_context():
            text = json.dumps(self.model.requests[-1]["messages"])
            self.assertIn(SECOND_SUMMARY, text)
            self.assertIn(fresh, text)
            self.assertIn("RETAINED_ASSISTANT", text)
            for archived in (SUMMARY, OLD, RECENT):
                self.assertTrue(archived not in text, f"request still contains {archived}")

        with self.launch() as term:
            self.seed_compactable_history(term)
            self.compact_manually(term)
            # Move the recent raw turns beyond the next retention window.
            for prompt in ("new intervening turn", "large response", fresh):
                self.turn(term, prompt)
            req = self.compact_manually(term, summary=SECOND_SUMMARY)
            text = json.dumps(req["messages"])
            self.assertIn(SUMMARY, text)
            self.assertIn(RECENT, text)
            self.assertNotIn(OLD, text)
            self.assertEqual([r["summary"] for r in self.records() if r["type"] == "compact"],
                             [SUMMARY, SECOND_SUMMARY])
            self.turn(term, "continue after second compact")
            assert_second_context()
        with self.launch(restored=True) as term:
            self.turn(term, "resume after second compact")
            assert_second_context()

    def test_overflow_compacts_and_retries(self):
        with self.launch() as term:
            self.seed_compactable_history(term)
            before = len(self.model.requests)
            self.turn(term, OVERFLOW_TRIGGER)
            self.assertEqual(len(self.model.requests) - before, 3, "main request, summary, retry")
            self.assertEqual([r["trigger"] for r in self.records() if r["type"] == "compact"], ["overflow"])
            self.assert_compact_context()
            self.assert_compact_followup(term, OVERFLOW_TRIGGER, OVERFLOW_REPLY, "overflow")

    def test_auto_compacts_before_request(self):
        with self.launch() as term:
            self.seed_compactable_history(term)
            self.turn(term, USAGE_PRIMER)
            before = len(self.model.requests)
            self.turn(term, AUTO_TRIGGER)
            self.assertEqual(len(self.model.requests) - before, 2, "summary, then main request")
            self.assertEqual([r["trigger"] for r in self.records() if r["type"] == "compact"], ["auto"])
            self.assert_compact_context()
            self.assert_compact_followup(term, AUTO_TRIGGER, AUTO_REPLY, "auto")

    def test_auto_compacts_mid_turn_but_archives_full_turn(self):
        for filename in MID_FILES:
            (self.project / filename).write_text("synthetic mid-turn material\n" * 700)
        ids = [f"read_{name}" for name in MID_FILES]
        with self.launch() as term:
            record = self.turn(term, MID_TURN)
            blocks = [b for m in record["messages"] for b in m["blocks"]]
            self.assertEqual([b["text"] for b in blocks if b["kind"] == "text"], [MID_TURN, MID_REPLY])
            for kind in ("tool_use", "tool_result"):
                self.assertEqual([b["tool_id"] for b in blocks if b["kind"] == kind], ids)
            self.assertEqual([r["trigger"] for r in self.records() if r["type"] == "compact"], ["auto"])
            self.assert_mid_turn_context(ids[1:])
        with self.launch(restored=True) as term:
            self.turn(term, "resume after compaction during reads")
            self.assert_mid_turn_context(ids[1:])
            self.assertIn({"role": "assistant", "content": MID_REPLY}, self.model.requests[-1]["messages"])

    def assert_mid_turn_context(self, kept_ids):
        messages = self.model.requests[-1]["messages"]
        self.assertEqual([m["tool_call_id"] for m in messages if m["role"] == "tool"], kept_ids)
        self.assertNotIn(message(MID_TURN), messages)
        self.assertIn(SUMMARY, json.dumps(messages))

    def test_l1_failed_spill_stays_frozen(self):
        self.parallel_fixture()
        # Set up the obstructed spill path without assuming startup creates an archive.
        project_key = "".join(c if c.isascii() and c.isalnum() else "-" for c in str(self.project.resolve()))
        spill_dir = self.home / ".eicode" / "projects" / project_key / "tool-results"
        spill_dir.parent.mkdir(parents=True)
        spill_dir.write_text("fixture")
        with self.launch() as term:
            self.turn(term, "parallel reads")
            first = contents(self.model.requests[-1])
            self.assertEqual(len(first), 3)
            self.assertEqual(sum("[truncated " in c for c in first), 1)
            self.assertFalse(any("is saved to" in c for c in first))
            spill_dir.unlink()
            spill_dir.mkdir()
            self.turn(term, "after spill storage recovers")
            self.assertEqual(contents(self.model.requests[-1]), first)
            self.assertFalse(list(spill_dir.iterdir()), "frozen truncation must not retry the spill")
        with self.launch(restored=True) as term:
            self.turn(term, "after restart with writable spill storage")
            self.assertTrue(contents(self.model.requests[-1]) == first,
                            "restart changed the frozen tool results after a failed spill")
            self.assertFalse(list(spill_dir.iterdir()), "restarting must not retry the failed spill")


if __name__ == "__main__":
    unittest.main()
