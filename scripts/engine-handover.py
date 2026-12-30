#!/usr/bin/env python3
"""Build a bounded handover delta between Claude Code and pi transcripts.

Read-only on transcripts; never saves marks or modifies session files.
Standard library only.
"""
import argparse
import contextlib
import io
import json
import os
import re
import sys
import tempfile

MAX_BYTES = 100_000
HARNESS_NOTICE = re.compile(
    r"<(system-reminder|task-notification|local-command-[a-z]+|command-[a-z]+)>.*?</\1>",
    re.S,
)
INSTRUCTION = (
    "This message is a record of what happened, not a task. "
    "Do not use any tool, do not check or save anything. "
    "Reply with the single word: ready"
)


def load(path):
    with open(path, encoding="utf-8") as f:
        return [json.loads(line) for line in f if line.strip()]


def _walk(by_key, node, id_key, parent_key, stop=None):
    branch, seen = [], set()
    while node and node[id_key] not in seen:
        if stop and stop(node):
            break
        seen.add(node[id_key])
        branch.append(node)
        node = by_key.get(node.get(parent_key))
    return list(reversed(branch))


def active_branch(entries):
    msgs = [
        e for e in entries
        if e.get("type") in ("user", "assistant") and not e.get("isSidechain")
    ]
    if not msgs:
        return []
    by_uuid = {e["uuid"]: e for e in entries if "uuid" in e}
    stop = lambda n: n.get("type") == "system" and n.get("subtype") == "compact_boundary"
    return [
        e for e in _walk(by_uuid, msgs[-1], "uuid", "parentUuid", stop)
        if e.get("type") in ("user", "assistant") and not e.get("isMeta")
    ]


def pi_branch(entries):
    tree = [e for e in entries if e.get("type") != "session" and "id" in e]
    return _walk({e["id"]: e for e in tree}, tree[-1], "id", "parentId") if tree else []


def tool_line(block):
    args = block.get("arguments") or block.get("input") or {}
    what = (
        (
            args.get("description")
            or args.get("command")
            or args.get("file_path")
            or args.get("path")
            or json.dumps(args, ensure_ascii=False)
        )
        if isinstance(args, dict)
        else args
    )
    return f"· {block['name']}: {' '.join(str(what).split())[:120]}"


def as_text(content):
    if isinstance(content, str):
        return HARNESS_NOTICE.sub("", content).strip()
    parts = []
    for b in content or ():
        t = b.get("type")
        if t == "text":
            parts.append(HARNESS_NOTICE.sub("", b.get("text", "")).strip())
        elif t in ("tool_use", "toolCall"):
            parts.append(tool_line(b))
        elif t == "image":
            parts.append("[image]")
    return "\n".join(p for p in parts if p)


def turns(branch):
    out = []
    for e in branch:
        msg = e.get("message") or {}
        role = msg.get("role")
        if role not in ("user", "assistant"):
            continue
        text = as_text(msg.get("content"))
        if not text or (role == "user" and text.startswith("<engine-handover")):
            continue
        if out and out[-1]["role"] == role:
            out[-1]["text"] += "\n\n" + text
        else:
            out.append({"role": role, "text": text})
    return out


def slice_after(branch, seen, key, label):
    if not seen:
        return branch
    for i, e in enumerate(branch):
        if e.get(key) == seen:
            return branch[i + 1 :]
    print(
        f"engine-handover.py: warning: {label}_seen {seen} not on active branch; using full active branch",
        file=sys.stderr,
    )
    return branch


def _render(src, dst, label, abs_path, formatted_turns, omitted):
    header = (
        f'<engine-handover from="{src}" to="{dst}">\n'
        f"{INSTRUCTION}\n"
        f"This conversation continued in {label} while you were paused. "
        f"Below is what was said there, in order. "
        f"Tool output is left out; the full record (one JSON object per line) is at {abs_path}. "
        f"Search that file before saying a detail is missing. Do not redo this work."
    )
    if omitted > 0:
        header += (
            f"\n[{omitted} older turn(s) were left out to stay within the size limit; "
            f"they are in the full file at {abs_path}.]"
        )
    body = "\n\n".join(formatted_turns)
    return f"{header}\n\n{body}\n</engine-handover>"


def _truncate_utf8(s, max_bytes):
    if max_bytes <= 0:
        return ""
    b = s.encode("utf-8")
    if len(b) <= max_bytes:
        return s
    return b[:max_bytes].decode("utf-8", "ignore")


def handover(src, dst, label, path, conv, max_bytes=MAX_BYTES):
    abs_path = os.path.abspath(path)
    formatted = [f"{t['role'].upper()}: {t['text']}" for t in conv]
    full = _render(src, dst, label, abs_path, formatted, 0)
    if len(full.encode("utf-8")) <= max_bytes:
        return full, 0

    # Keep the newest whole turns that fit within max_bytes.
    total = len(formatted)
    kept = []
    for i in range(total - 1, -1, -1):
        candidate = [formatted[i]] + kept
        omitted = total - len(candidate)
        rendered = _render(src, dst, label, abs_path, candidate, omitted)
        if len(rendered.encode("utf-8")) <= max_bytes:
            kept = candidate
        else:
            break

    if kept:
        omitted = total - len(kept)
        return _render(src, dst, label, abs_path, kept, omitted), omitted

    # Even the single newest turn exceeds max_bytes: keep a UTF-8-safe truncated copy.
    omitted = total - 1
    suffix = f"\n[...truncated; see full file at {abs_path}]"
    shell = _render(src, dst, label, abs_path, [suffix], omitted)
    budget = max_bytes - len(shell.encode("utf-8"))
    trimmed = _truncate_utf8(formatted[-1], max(0, budget)) + suffix
    return _render(src, dst, label, abs_path, [trimmed], omitted), omitted


def _branch_for(src, path):
    entries = load(path)
    if src == "claude":
        return active_branch(entries), "uuid", "pi", "Claude Code", False
    return pi_branch(entries), "id", "claude", "pi", True


def compute_delta(src, path, seen="", max_bytes=MAX_BYTES):
    branch, id_key, dst, label, msg_only = _branch_for(src, path)
    new_mark = branch[-1][id_key] if branch else ""
    delta = slice_after(branch, seen or None, id_key, src)
    conv = turns([e for e in delta if not msg_only or e.get("type") == "message"])
    if not conv:
        return "", new_mark, 0
    text, omitted = handover(src, dst, label, path, conv, max_bytes=max_bytes)
    return text, new_mark, omitted


def write_private_file(path, text):
    parent = os.path.dirname(os.path.abspath(path))
    os.makedirs(parent, mode=0o700, exist_ok=True)
    fd, tmp = tempfile.mkstemp(dir=parent, prefix=".handover.", suffix=".tmp")
    try:
        os.fchmod(fd, 0o600)
        with os.fdopen(fd, "w", encoding="utf-8") as f:
            f.write(text)
        os.replace(tmp, path)
    except BaseException:
        if os.path.exists(tmp):
            os.unlink(tmp)
        raise


def selftest():
    def w(p, rows):
        with open(p, "w", encoding="utf-8") as f:
            f.writelines(json.dumps(r, ensure_ascii=False) + "\n" for r in rows)

    def run_delta(src, path, seen="", max_bytes=MAX_BYTES):
        err = io.StringIO()
        with contextlib.redirect_stderr(err):
            text, mark, omitted = compute_delta(src, path, seen=seen, max_bytes=max_bytes)
        return text, mark, omitted, err.getvalue()

    cm = lambda u, p, r, c: {"type": r, "uuid": u, "parentUuid": p, "message": {"role": r, "content": c}}
    pm = lambda i, p, r, c: {"type": "message", "id": i, "parentId": p, "message": {"role": r, "content": c}}

    with tempfile.TemporaryDirectory() as d:
        c_path = os.path.join(d, "c.jsonl")
        p_path = os.path.join(d, "p.jsonl")

        # Claude delta, skipping handover/thinking/tool_result/harness notices.
        c_rows = [
            cm("u1", None, "user", "hi"),
            cm("a1", "u1", "assistant", [{"type": "text", "text": "hello"}]),
        ]
        w(c_path, c_rows)
        before_bytes = open(c_path, "rb").read()
        text, mark, omitted, err = run_delta("claude", c_path, seen="a1")
        assert text == "" and mark == "a1" and omitted == 0 and err == ""
        assert open(c_path, "rb").read() == before_bytes

        c_rows += [
            cm("u2", "a1", "user", '<engine-handover from="pi" to="claude">\nold\n</engine-handover>'),
            cm("a2", "u2", "assistant", [
                {"type": "thinking", "thinking": "sec"},
                {"type": "tool_use", "name": "Bash", "input": {"command": "x" * 150}},
            ]),
            cm("u3", "a2", "user", [{"type": "tool_result", "content": "RAW_OUT"}]),
            cm("a3", "u3", "assistant", [{"type": "text", "text": "after-ho"}]),
            cm("u4", "a3", "user", "<system-reminder>drop</system-reminder>next"),
        ]
        w(c_path, c_rows)
        text, mark, omitted, err = run_delta("claude", c_path, seen="a1")
        lines = text.splitlines()
        assert lines[0] == '<engine-handover from="claude" to="pi">'
        assert INSTRUCTION in lines[1]
        assert mark == "u4" and omitted == 0 and err == ""
        assert "continued in Claude Code" in text and os.path.abspath(c_path) in text
        assert f"· Bash: {'x' * 120}\n" in text and "after-ho" in text and "USER: next" in text
        assert all(bad not in text for bad in ("old", "sec", "RAW_OUT", "drop"))

        # Compaction boundary resets active branch and warns when seen is before it.
        c_rows += [
            {"type": "system", "subtype": "compact_boundary", "uuid": "cb", "parentUuid": "a3"},
            cm("u5", "cb", "user", "post-compact"),
        ]
        w(c_path, c_rows)
        text, mark, omitted, err = run_delta("claude", c_path, seen="a1")
        assert mark == "u5" and "post-compact" in text and "after-ho" not in text and err.count("\n") == 1

        # Pi delta, skipping system/abandoned/handover/toolResult.
        w(p_path, [
            {"type": "session", "version": 3, "id": "sess-uuid", "cwd": d},
            pm("p0", None, "system", "SYS"),
            pm("dead", "p0", "user", "abandoned"),
            pm("p1", "p0", "user", [{"type": "text", "text": '<engine-handover from="claude" to="pi">\nskip\n</engine-handover>'}]),
            pm("p2", "p1", "assistant", [
                {"type": "thinking", "thinking": "t"},
                {"type": "toolCall", "name": "read", "arguments": {"path": "f.txt"}},
            ]),
            pm("p3", "p2", "toolResult", [{"type": "text", "text": "RAW_PI"}]),
            pm("p4", "p3", "assistant", [{"type": "text", "text": "pi-reply"}]),
        ])
        text, mark, omitted, err = run_delta("pi", p_path, seen="p0")
        assert mark == "p4" and omitted == 0 and err == ""
        assert text.splitlines()[0] == '<engine-handover from="pi" to="claude">'
        assert INSTRUCTION in text.splitlines()[1]
        assert "continued in pi" in text and "· read: f.txt" in text and "pi-reply" in text
        assert all(bad not in text for bad in ("SYS", "abandoned", "skip", "RAW_PI"))
        text2, mark2, _, _ = run_delta("pi", p_path, seen="p4")
        assert text2 == "" and mark2 == "p4"

        # Size rule: >100000 UTF-8 bytes keeps newest whole turns and notes count + path.
        big_path = os.path.join(d, "big.jsonl")
        big_rows = []
        prev = None
        for i in range(12):
            role = "user" if i % 2 == 0 else "assistant"
            uid = f"m{i}"
            # Mix ASCII + multi-byte UTF-8 ("é" is 2 bytes) so UTF-8 byte counting is exercised.
            payload = f"TURN_{i:02d}_" + ("é" * 8000)
            big_rows.append(cm(uid, prev, role, payload))
            prev = uid
        w(big_path, big_rows)
        text, mark, omitted, err = run_delta("claude", big_path, seen="")
        raw_len = len(text.encode("utf-8"))
        assert raw_len <= MAX_BYTES, f"exceeded MAX_BYTES: {raw_len}"
        assert omitted > 0 and f"{omitted} older turn(s) were left out" in text
        assert os.path.abspath(big_path) in text
        assert "TURN_11_" in text and "TURN_00_" not in text
        assert mark == "m11" and err == ""

        # Size rule edge case: single newest turn alone exceeds MAX_BYTES.
        giant_path = os.path.join(d, "giant.jsonl")
        w(giant_path, [
            cm("g0", None, "user", "small older"),
            cm("g1", "g0", "assistant", "Ω" * 60000),  # 120000 UTF-8 bytes
        ])
        text, mark, omitted, err = run_delta("claude", giant_path, seen="")
        assert len(text.encode("utf-8")) <= MAX_BYTES
        assert omitted == 1 and "1 older turn(s) were left out" in text
        assert os.path.abspath(giant_path) in text and text.endswith("</engine-handover>")
        assert INSTRUCTION in text.splitlines()[1]

    print("selftest ok")


def main():
    p = argparse.ArgumentParser(prog="engine-handover.py")
    sub = p.add_subparsers(dest="cmd", required=True)

    p_delta = sub.add_parser("delta")
    p_delta.add_argument("--from", dest="src", choices=("claude", "pi"), required=True)
    p_delta.add_argument("--transcript", required=True)
    p_delta.add_argument("--seen", default="")
    p_delta.add_argument("--out", default="")

    p_mark = sub.add_parser("last-mark")
    p_mark.add_argument("--from", dest="src", choices=("claude", "pi"), required=True)
    p_mark.add_argument("--transcript", required=True)

    sub.add_parser("selftest")

    args = p.parse_args()
    if args.cmd == "selftest":
        selftest()
        return
    if args.cmd == "last-mark":
        branch, id_key, _, _, _ = _branch_for(args.src, args.transcript)
        print(branch[-1][id_key] if branch else "")
        return

    text, new_mark, omitted = compute_delta(args.src, args.transcript, seen=args.seen)
    has_handover = bool(text)
    if has_handover:
        if args.out:
            write_private_file(args.out, text)
        else:
            sys.stdout.write(text)
            return
    print(json.dumps({
        "new_mark": new_mark,
        "has_handover": has_handover,
        "omitted_turns": omitted,
        "bytes": len(text.encode("utf-8")) if has_handover else 0,
    }))


if __name__ == "__main__":
    main()
