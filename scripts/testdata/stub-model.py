#!/usr/bin/env python3
"""Minimal scripted OpenAI-compatible model on 127.0.0.1 for local e2e tests."""
import json
import sys
import time
from http.server import BaseHTTPRequestHandler, HTTPServer


def text_of(content):
    if isinstance(content, str):
        return content
    return "".join(block.get("text", "") for block in (content or []))


class Handler(BaseHTTPRequestHandler):
    def log_message(self, *args):
        pass

    def do_POST(self):
        body = json.loads(self.rfile.read(int(self.headers["Content-Length"])))
        messages = body["messages"]
        prompt = text_of([m for m in messages if m["role"] == "user"][-1]["content"]).strip()

        if messages[-1]["role"] == "tool":
            delta, finish = {"role": "assistant", "content": "bash-done"}, "stop"
        elif prompt.startswith("<engine-handover"):
            delta, finish = {"role": "assistant", "content": "ready"}, "stop"
        elif prompt.startswith("say: "):
            delta, finish = {"role": "assistant", "content": prompt[5:]}, "stop"
        elif prompt.startswith("slow: "):
            time.sleep(float(prompt[6:].strip()))
            delta, finish = {"role": "assistant", "content": "done-slow"}, "stop"
        elif prompt.startswith("bash: "):
            call = {
                "index": 0,
                "id": "call_stub",
                "type": "function",
                "function": {"name": "bash", "arguments": json.dumps({"command": prompt[6:]})},
            }
            delta, finish = {"role": "assistant", "tool_calls": [call]}, "tool_calls"
        elif prompt.startswith("[peer message "):
            delta, finish = {"role": "assistant", "content": "got-mail"}, "stop"
        else:
            delta, finish = {"role": "assistant", "content": "ack"}, "stop"

        chunks = [
            {"choices": [{"index": 0, "delta": delta, "finish_reason": None}]},
            {"choices": [{"index": 0, "delta": {}, "finish_reason": finish}],
             "usage": {"prompt_tokens": 1, "completion_tokens": 1, "total_tokens": 2}},
        ]
        self.send_response(200)
        self.send_header("Content-Type", "text/event-stream")
        self.end_headers()
        for chunk in chunks:
            chunk.update(id="stub", object="chat.completion.chunk", created=0, model="scripted")
            self.wfile.write(f"data: {json.dumps(chunk)}\n\n".encode())
        self.wfile.write(b"data: [DONE]\n\n")


HTTPServer(("127.0.0.1", int(sys.argv[1])), Handler).serve_forever()
