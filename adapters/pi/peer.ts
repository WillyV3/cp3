// cp3 adapter for the pi coding agent.
//
// pi injection is in-process only, so this is a pi extension — but it embeds NO
// NATS client. It shells out to the `cp3` Go binary (the one wall): `cp3
// subscribe` claims the peer name and streams inbound messages as JSONL, which
// we inject via pi.sendUserMessage(...steer); the tools shell `cp3 send` and
// `cp3 peers`. All network logic stays in one Go implementation.
//
// Install: copy to ~/.pi/agent/extensions/peer.ts (or .pi/extensions/peer.ts).
// Identity is cp3's own: --agent from CLAUDE_PEERS_AGENT (or PEER_NAME) when
// set, otherwise the name this pi session was last given that way, otherwise
// `cp3 subscribe` resolves it from the directory exactly as it does for Claude
// Code. A name set by the environment is written into the session file, so a
// session reopened without the variable (pi --session, /resume, a launcher)
// asks for the same name. The name actually held (a collision fallback such as
// "pith-pi" included) comes back on the hello line; that is the only name this
// adapter ever sends as. NATS_URL / NATS_CREDS pass through to cp3; CP3_BIN
// overrides the binary (default "cp3").
import type { ExtensionAPI, ExtensionContext } from "@earendil-works/pi-coding-agent"
import { Type } from "typebox"
import { execFile, spawn, type ChildProcess } from "node:child_process"
import { mkdirSync, renameSync, unlinkSync, writeFileSync } from "node:fs"
import { homedir } from "node:os"
import { join } from "node:path"
import { createInterface } from "node:readline"

const CP3 = process.env.CP3_BIN ?? "cp3"
const FROM_ENV = process.env.CLAUDE_PEERS_AGENT ?? process.env.PEER_NAME ?? ""
const NAME_ENTRY = "cp3-peer" // session-file entry: { agent: the name asked for }
const STATUS_KEY = "cp3"
const ROSTER_EVERY_MS = 15_000
const SESSION_SYM = Symbol.for("cp3.peer.session")

// Read CP3_SESSION once and strip it from process.env immediately so child
// processes started from this seat's shell cannot claim the seat's name, while
// reloads or session switches in the same process keep the value.
function takeSession(): string {
  const g = globalThis as Record<symbol, unknown>
  if (typeof g[SESSION_SYM] === "string") return g[SESSION_SYM]
  const v = process.env.CP3_SESSION ?? ""
  delete process.env.CP3_SESSION
  if (v) g[SESSION_SYM] = v
  return v
}
const CP3_SESSION = takeSession()

type Hello = { type: "hello"; agent: string }
type Inbound = { id?: string; from?: string; content?: string; replyTo?: string; quote?: string }
type RosterRow = { name: string; up: boolean; pending: number; runtime?: string; machine?: string; cwd?: string; summary?: string }

export default function (pi: ExtensionAPI) {
  let sub: ChildProcess | undefined
  let roster: ReturnType<typeof setInterval> | undefined
  let draftTimer: ReturnType<typeof setTimeout> | undefined
  let unsubInput: (() => void) | undefined
  let me = "" // the name cp3 says we hold; empty until the hello line arrives
  let wanted = "" // the name this session asks for; empty leaves it to cp3
  let busy = false
  let lastDraft: boolean | null = null
  let tmpSeq = 0
  // The session's ctx, until shutdown. pi throws on a ctx that outlived its
  // session, and a roster fetch can return after that: a headless run exited 1
  // with its work already done. Nothing writes to a ctx that is not this one.
  let live: ExtensionContext | undefined
  const status = (text: string) => {
    if (live?.hasUI) live.ui.setStatus(STATUS_KEY, text)
  }

  const stateDir = () => join(homedir(), ".local", "share", "cp3", "by-pi-pid")
  const statePath = () => join(stateDir(), String(process.pid))

  const readDraft = (ctx: ExtensionContext | undefined): boolean | null => {
    if (!ctx?.hasUI) return null
    if (typeof ctx.ui.getEditorText !== "function") return null
    try {
      const text = ctx.ui.getEditorText()
      if (typeof text !== "string") return null
      return text.trim().length > 0
    } catch {
      return null
    }
  }

  const writeState = () => {
    const ctx = live
    if (!ctx) return
    let tmp = ""
    try {
      const dir = stateDir()
      mkdirSync(dir, { recursive: true, mode: 0o700 })
      const draft = readDraft(ctx)
      lastDraft = draft
      const payload = JSON.stringify({
        pid: process.pid,
        claimed: me,
        wanted,
        session_file: ctx.sessionManager.getSessionFile() ?? "",
        session_id: ctx.sessionManager.getSessionId() ?? "",
        cwd: ctx.cwd,
        tmux_pane: process.env.TMUX_PANE ?? "",
        has_ui: Boolean(ctx.hasUI),
        busy,
        draft,
        sub_pid: sub?.pid ?? 0,
      })
      tmp = join(dir, `.${process.pid}.${++tmpSeq}.tmp`)
      writeFileSync(tmp, payload + "\n", { mode: 0o600 })
      renameSync(tmp, statePath())
      tmp = ""
    } catch {
      if (tmp) {
        try { unlinkSync(tmp) } catch {}
      }
    }
  }

  const removeState = () => {
    try { unlinkSync(statePath()) } catch {}
  }

  pi.on("session_start", async (event, ctx) => {
    live = ctx
    busy = false
    // The name asked for is what is stored, never the name held: a fallback
    // taken after one collision must not become what every resume asks for.
    const stored = storedName(ctx)
    wanted = FROM_ENV || stored
    // The environment names the session pi was launched on. A session switched
    // to inside the same process keeps the name it has stored; the environment
    // only fills a gap there, or one /resume would rename it for good.
    if (FROM_ENV && FROM_ENV !== stored && (!stored || event.reason === "startup")) pi.appendEntry(NAME_ENTRY, { agent: FROM_ENV })
    const args = ["subscribe", "--runtime", "pi", "--cwd", ctx.cwd]
    if (wanted) args.push("--agent", wanted)
    if (CP3_SESSION) args.push("--session", CP3_SESSION)
    sub = spawn(CP3, args, { cwd: ctx.cwd, stdio: ["ignore", "pipe", "pipe"] })
    sub.on("error", (err) => status(`○ cp3 unavailable · ${err.message}`))
    writeState()

    createInterface({ input: sub.stdout! }).on("line", (line) => {
      const msg = parse(line)
      if (!msg) return
      if ((msg as Hello).type === "hello") {
        me = (msg as Hello).agent
        writeState()
        refreshStatus()
        return
      }
      const m = msg as Inbound
      if (m.content) pi.sendUserMessage(`[peer message ${m.id} from ${m.from}${replyClause(m)} over cp3 — reply with the peer_send tool: to="${m.from}", reply_to="${m.id}"]
${m.content}`, { deliverAs: "steer" })
    })

    // The subscriber holding the name is the peer. If it dies, say so where
    // the user looks instead of leaving a healthy-looking session that is deaf.
    sub.on("exit", (code) => {
      me = ""
      writeState()
      status(`○ cp3 subscriber exited (${code})`)
    })

    if (ctx.hasUI && typeof ctx.ui.onTerminalInput === "function") {
      unsubInput = ctx.ui.onTerminalInput(() => {
        if (draftTimer) clearTimeout(draftTimer)
        draftTimer = setTimeout(() => {
          draftTimer = undefined
          const nowDraft = readDraft(live)
          if (nowDraft !== lastDraft) writeState()
        }, 25)
        return undefined
      })
    }

    roster = setInterval(() => {
      writeState()
      refreshStatus()
    }, ROSTER_EVERY_MS)
  })

  pi.on("agent_start", async () => {
    busy = true
    writeState()
  })

  pi.on("agent_settled", async () => {
    busy = false
    writeState()
  })

  pi.on("input", async () => {
    writeState()
  })

  // The subscriber holds the peer name. If it outlives pi, the name stays "up"
  // and mail is delivered to nobody. pi's teardown event is session_shutdown;
  // the process "exit" hook covers any path that skips it.
  const stop = () => {
    live = undefined
    if (roster) clearInterval(roster)
    roster = undefined
    if (draftTimer) clearTimeout(draftTimer)
    draftTimer = undefined
    unsubInput?.()
    unsubInput = undefined
    sub?.removeAllListeners("exit") // we are ending it; pi's ctx is already gone
    sub?.kill()
    sub = undefined
    removeState()
    process.off("exit", stop)
  }
  pi.on("session_shutdown", async () => stop())
  process.on("exit", stop)

  pi.registerTool({
    name: "peer_send",
    label: "Send peer message",
    description:
      "Send a message to another coding-agent session on the cp3 peer network. It never waits for the recipient: messages queue if they are offline and deliver on reconnect. The result ends with the message's id, which peer_status takes. Use list_peers to see who is there.",
    parameters: Type.Object({
      to: Type.String({ description: "Recipient agent name, as list_peers shows it." }),
      message: Type.String({ description: "The message to send." }),
      reply_to: Type.Optional(Type.String({ description: "When answering a peer message: the id from its header." })),
    }),
    async execute(_id, params) {
      if (!me) throw new Error("not on the cp3 network yet (no peer name held)")
      // cp3 reports delivered / queued / NOT DELIVERED; pass that through verbatim.
      const args = ["send", "--from", me, "--to", params.to]
      if (params.reply_to) args.push("--reply-to", params.reply_to)
      const { code, out } = await run(CP3, [...args, params.message])
      if (code !== 0 && code !== 3) throw new Error(out || `cp3 send exited ${code}`)
      return { content: [{ type: "text", text: out }], details: { to: params.to, code } }
    },
  })

  pi.registerTool({
    name: "peer_status",
    label: "Peer message status",
    description:
      "How far a message you sent got: no receipt yet (still queued), shown (it reached the recipient's live session), or replied. Returns at once; use it instead of waiting.",
    parameters: Type.Object({
      id: Type.String({ description: "The message id peer_send returned." }),
    }),
    async execute(_id, params) {
      const { code, out } = await run(CP3, ["status", params.id])
      if (code !== 0) throw new Error(out || `cp3 status exited ${code}`)
      return { content: [{ type: "text", text: out }], details: { id: params.id } }
    },
  })

  pi.registerTool({
    name: "list_peers",
    label: "List peers",
    description:
      "List the coding-agent sessions on the cp3 peer network: name, runtime, whether it is up, mail waiting, machine, and directory.",
    parameters: Type.Object({}),
    async execute() {
      const rows = await fetchRoster()
      const lines = rows.map((r) =>
        [r.up ? "up" : "down", r.name + (r.name === me ? " (you)" : ""), r.runtime ?? "-", r.machine ?? "-", r.cwd ?? "-",
          r.pending ? `${r.pending} waiting` : "", r.summary ?? ""].filter(Boolean).join("  "))
      return { content: [{ type: "text", text: lines.join("\n") || "no peers" }], details: { peers: rows } }
    },
  })

  async function refreshStatus() {
    if (!me) return
    try {
      const rows = await fetchRoster()
      const up = rows.filter((r) => r.up).length
      const mine = rows.find((r) => r.name === me)
      const mail = mine?.pending ? ` · ✉${mine.pending}` : ""
      const drift = wanted && me !== wanted ? ` · wanted ${wanted}` : ""
      status(`● ${me} · ${up} up${mail}${drift}`)
    } catch {
      status(`○ ${me} · peers down`)
    }
  }
}

// The newest name this session file remembers. Every entry counts, not only
// the current branch: the name belongs to the session, and a fork carries it.
function storedName(ctx: ExtensionContext): string {
  let name = ""
  for (const e of ctx.sessionManager.getEntries()) {
    const agent = e.type === "custom" && e.customType === NAME_ENTRY ? (e.data as { agent?: unknown })?.agent : undefined
    if (typeof agent === "string" && agent) name = agent
  }
  return name
}

async function fetchRoster(): Promise<RosterRow[]> {
  const { code, out } = await run(CP3, ["peers", "--json"])
  if (code !== 0) throw new Error(out || `cp3 peers exited ${code}`)
  return JSON.parse(out) as RosterRow[]
}

// What a message answers, as cp3 words it for every runtime.
function replyClause(m: Inbound): string {
  if (!m.replyTo) return ""
  return `, replying to your message ${m.replyTo}` + (m.quote ? ` (${JSON.stringify(m.quote)})` : "")
}

function parse(line: string): Hello | Inbound | undefined {
  if (!line.trim()) return undefined
  try {
    return JSON.parse(line)
  } catch {
    return undefined // not a protocol line (log leakage) — ignore
  }
}

function run(cmd: string, args: string[]): Promise<{ code: number; out: string }> {
  return new Promise((resolve) => {
    execFile(cmd, args, { encoding: "utf8" }, (err, stdout, stderr) => {
      const code = err ? (typeof err.code === "number" ? err.code : 1) : 0
      resolve({ code, out: (stdout + stderr).trim() })
    })
  })
}
