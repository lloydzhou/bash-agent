"""ACP wire tests for a compiled port. Run with its binary as the argument."""
import json
import os
import queue
import subprocess
import sys
import tempfile
import threading
import time
from pathlib import Path

from fixtures.mock_server import H, _HTTPD_CLASS


class Client:
    def __init__(self, binary, env):
        self.stderr = tempfile.TemporaryFile()
        self.process = subprocess.Popen(
            [binary, "--acp", "--model", 'group/smart"测试'],
            stdin=subprocess.PIPE, stdout=subprocess.PIPE,
            stderr=self.stderr, text=True, encoding="utf-8", env=env,
        )
        self.frames = queue.Queue()
        self.pending = {}
        self.reader = threading.Thread(target=self.read, daemon=True)
        self.reader.start()

    def read(self):
        for line in self.process.stdout:
            self.frames.put(line)
        self.frames.put(None)

    def send(self, method, id=None, **params):
        frame = dict(jsonrpc="2.0", method=method, params=params)
        if id is not None:
            frame["id"] = id
        self.process.stdin.write(json.dumps(frame, ensure_ascii=False) + "\n")
        self.process.stdin.flush()

    def next(self, timeout=15):
        line = self.frames.get(timeout=timeout)
        assert line is not None, "ACP stdout closed before the expected response"
        frame = json.loads(line)
        assert frame["jsonrpc"] == "2.0", frame
        if "id" in frame:
            self.pending[frame["id"]] = frame
        return frame

    def receive(self, id):
        frames = []
        deadline = time.monotonic() + 15
        while id not in self.pending:
            frames.append(self.next(max(0, deadline - time.monotonic())))
        return self.pending.pop(id), frames

    def call(self, method, id, **params):
        self.send(method, id, **params)
        return self.receive(id)[0]

    def prompt(self, sid, id, *text):
        self.send("session/prompt", id, sessionId=sid,
                  prompt=[dict(type="text", text=part) for part in text])

    def close(self):
        try:
            self.process.stdin.close()
            assert self.process.wait(timeout=5) == 0
        finally:
            if self.process.poll() is None:
                self.process.kill()
                self.process.wait()

    def __enter__(self):
        return self

    def __exit__(self, exc_type, _exc, _tb):
        try:
            self.close()
        finally:
            self.reader.join(timeout=2)
            self.process.stdout.close()
            if exc_type is not None:
                self.stderr.seek(0)
                sys.stderr.write(self.stderr.read().decode(errors="replace"))
            self.stderr.close()


BASE_USAGE = dict(inputTokens=10, outputTokens=7,
                  cachedReadTokens=0, cachedWriteTokens=0, totalTokens=17)
GUARD_USAGE = dict(inputTokens=20, outputTokens=20,
                   cachedReadTokens=3, cachedWriteTokens=2, totalTokens=45)
MODEL = 'group/smart"测试'


def updates(frames, sid):
    return [f["params"]["update"] for f in frames if f.get("method") == "session/update"
            and f["params"]["sessionId"] == sid]


def check(binary, env, cwd):
    with Client(binary, env) as client:
        client.process.stdin.write("{broken\n")
        client.process.stdin.flush()
        assert client.next()["error"]["code"] == -32700
        init = client.call("initialize", "init-初始化", protocolVersion=1)["result"]
        assert init["protocolVersion"] == 1 and init["agentCapabilities"]["sessionCapabilities"] == {"resume": {}}, init
        assert client.call('unknown"\\', 0)["error"]["code"] == -32601
        assert client.call("session/resume", 1, sessionId="missing", cwd=cwd)["error"]["code"] == -32002
        assert client.call("session/resume", 2, sessionId="../outside", cwd=cwd)["error"]["code"] == -32602
        new = client.call("session/new", 3, cwd=cwd)["result"]
        assert new["models"]["currentModelId"] == MODEL, new
        sid = new["sessionId"]

        assert client.call("session/prompt", 4, sessionId=sid,
                           prompt=[dict(type="image", data="xxx", mimeType="image/png")])["error"]["code"] == -32602
        long_prompt = "起点\n" + "a" * 70000
        client.prompt(sid, 5, long_prompt, "终点")
        response, frames = client.receive(5)
        assert response["result"] == dict(stopReason="end_turn", usage=BASE_USAGE), response
        assert any(update["sessionUpdate"] == "agent_message_chunk" for update in updates(frames, sid)), frames
        assert any(f.get("method") == "_bash-agent/usage" for f in frames), frames
        sent = json.loads(H.last_body)["messages"][-1]["content"]
        if isinstance(sent, list):
            sent = next(part["text"] for part in sent if part["type"] == "text")
        assert sent == long_prompt + "\n终点", sent[-100:]

        client.prompt(sid, 6, "ACP_GUARD_MARKER")
        response, frames = client.receive(6)
        assert response["result"] == dict(stopReason="end_turn", usage=GUARD_USAGE), response
        assert sum(f.get("method") == "_bash-agent/usage" for f in frames) == 2, frames
        called = [u for u in updates(frames, sid) if u.get("toolCallId") == "toolu_acp_guard"]
        assert [u["status"] for u in called] == ["in_progress", "failed"], called
        assert called[0]["_meta"]["bash-agent"]["name"] == "Bash", called

        slow = client.call("session/new", 7, cwd=cwd)["result"]["sessionId"]
        other = client.call("session/new", 8, cwd=cwd)["result"]["sessionId"]
        client.prompt(slow, 9, "ACP_SLOW_MARKER")
        deadline = time.monotonic() + 10
        while not any(u["sessionUpdate"] == "tool_call"
                      for u in updates([client.next(max(0, deadline - time.monotonic()))], slow)):
            pass
        client.prompt(slow, 10, "busy")
        assert client.receive(10)[0]["error"]["code"] == -32600
        client.prompt(other, 11, "Independent turn")
        client.send("session/cancel", sessionId=slow)
        assert client.receive(9)[0]["result"]["stopReason"] == "cancelled"
        assert client.receive(11)[0]["result"] == dict(stopReason="end_turn", usage=BASE_USAGE)
        client.prompt(slow, 12, "ACP_SLOW_MARKER")
        deadline = time.monotonic() + 10
        while not updates([client.next(max(0, deadline - time.monotonic()))], slow):
            pass
        # Leaving the context closes stdin while a turn is still active.

    with Client(binary, env) as client:
        resumed = client.call("session/resume", 13, sessionId=other, cwd=cwd)["result"]
        assert resumed["models"]["currentModelId"] == MODEL, resumed
        client.prompt(other, 14, "After resume")
        response, frames = client.receive(14)
        assert response["result"] == dict(stopReason="end_turn", usage=BASE_USAGE), response
        messages = json.loads(H.last_body)["messages"]
        assert len(messages) >= 3, messages
        assert "Independent turn" in json.dumps(messages[0]), messages

    no_key = env.copy()
    for var in ("ANTHROPIC_API_KEY", "ANTHROPIC_BASE_URL", "DEEPSEEK_API_KEY"):
        no_key.pop(var, None)
    with Client(binary, no_key) as client:
        assert client.call("initialize", 15)["result"]["protocolVersion"] == 1
        sid = client.call("session/new", 16, cwd=cwd)["result"]["sessionId"]
        client.prompt(sid, 17, "No credential")
        assert client.receive(17)[0]["error"]["code"] == -32000


def main():
    binary = Path(sys.argv[1]).resolve()
    with tempfile.TemporaryDirectory(prefix="acp-ports-") as temp:
        cwd = Path(temp, "working dir")
        cwd.mkdir()
        install_dir = Path(temp, "bin")
        install_dir.mkdir()
        install_dir.joinpath(binary.name).symlink_to(binary)
        with _HTTPD_CLASS(("127.0.0.1", 0), H) as server:
            threading.Thread(target=server.serve_forever, daemon=True).start()
            env = os.environ.copy()
            env["PATH"] = os.pathsep.join((os.path.relpath(install_dir), env.get("PATH", os.defpath)))
            env.update(BASH_AGENT_HOME=temp, BASH_AGENT_BASH_MODE="0467", ANTHROPIC_API_KEY="test",
                       ANTHROPIC_BASE_URL=f"http://127.0.0.1:{server.server_port}/v1")
            try:
                check(binary.name, env, str(cwd))
            finally:
                server.shutdown()
    print(f"ACP port tests passed for {binary}")


if __name__ == "__main__":
    main()
