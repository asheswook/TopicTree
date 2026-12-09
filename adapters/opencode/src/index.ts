// opencode-topictree: the OpenCode V2 plugin for topictree, a topic-tree memory for coding agents
// (docs/ADAPTERS.md in the topictree repository).
//
// - prompt: records the user's prompt as a pending turn in topictree serve and
//   caches the recall text for that message. The prompt is not edited.
// - context: adds the cached text as a system part on every step of the
//   turn, the same text each time, so the prompt cache stays stable.
// - experimental.idle: reads the session, takes the last assistant message
//   and records it as the reply to the user message before it, once per
//   assistant message.
// - mcp.transform: adds the topictree MCP server (topictree mcp).
//
// Every failure is swallowed (fail open): memory must never block a turn.
import { Plugin } from "@opencode/plugin"
import { createHash } from "node:crypto"
import { readFileSync } from "node:fs"
import { homedir } from "node:os"
import { join } from "node:path"

/** Packet budget requested from topictree serve (upstream's evidence budget). */
export const MAX_BYTES = 32_000
/** Bound on each call to topictree serve, in milliseconds. */
export const TIMEOUT_MS = 8_000

export interface Config {
  /** Base URL of topictree serve, such as http://127.0.0.1:7477. */
  url: string
  token: string
  workspace: string
  /** topictree command for the MCP server. */
  bin: string
}

type Env = Record<string, string | undefined>

/**
 * resolveConfig finds topictree serve the way topictree hook does: plugin options, then
 * TOPICTREE_ADDR / TOPICTREE_TOKEN / TOPICTREE_WORKSPACE / TOPICTREE_BIN, then the topictree config file
 * ($TOPICTREE_CONFIG, else $XDG_CONFIG_HOME/topictree/config.json), then defaults. It
 * returns undefined when there is no token.
 */
export function resolveConfig(options: Record<string, unknown>, env: Env, readFile: (path: string) => string | undefined): Config | undefined {
  const configHome = env.XDG_CONFIG_HOME || join(env.HOME || homedir(), ".config")
  const path = env.TOPICTREE_CONFIG || join(configHome, "topictree", "config.json")
  let file: Record<string, unknown> = {}
  try {
    const text = readFile(path)
    if (text) file = JSON.parse(text)
  } catch {
    // An unreadable config is the same as none.
  }
  const pick = (name: string, envName: string): string | undefined => {
    const v = options[name] ?? env[envName] ?? file[name]
    return typeof v === "string" && v !== "" ? v : undefined
  }
  const token = pick("token", "TOPICTREE_TOKEN")
  if (!token) return undefined
  const user = env.USER || env.LOGNAME || "default"
  return {
    url: baseURL(pick("addr", "TOPICTREE_ADDR") ?? "127.0.0.1:7477"),
    token,
    workspace: (pick("workspace", "TOPICTREE_WORKSPACE") ?? nameUUID("workspace\0" + user)).toLowerCase(),
    bin: pick("bin", "TOPICTREE_BIN") ?? "topictree",
  }
}

/** baseURL turns topictree serve's listen address into a URL, as topictree hook does. */
export function baseURL(addr: string): string {
  if (/^https?:\/\//.test(addr)) return addr.replace(/\/$/, "")
  const i = addr.lastIndexOf(":")
  let host = addr.slice(0, i)
  const port = addr.slice(i + 1)
  if (host === "" || host === "0.0.0.0" || host === "[::]" || host === "::") host = "127.0.0.1"
  return `http://${host}:${port}`
}

/**
 * nameUUID is topictree's tree.NameUUID: the version 5 UUID of name in topictree's
 * namespace 6f1b8a52-3c0e-4f0b-9a57-6b7420000001.
 */
export function nameUUID(name: string): string {
  const ns = Buffer.from("6f1b8a523c0e4f0b9a576b7420000001", "hex")
  const b = createHash("sha1").update(ns).update(name, "utf8").digest().subarray(0, 16)
  b[6] = (b[6]! & 0x0f) | 0x50
  b[8] = (b[8]! & 0x3f) | 0x80
  const h = b.toString("hex")
  return `${h.slice(0, 8)}-${h.slice(8, 12)}-${h.slice(12, 16)}-${h.slice(16, 20)}-${h.slice(20, 32)}`
}

/** The parts of the plugin context the hooks use. */
export type PluginContext = Pick<Plugin.Context, "session" | "mcp">

export interface Deps {
  config: Config | undefined
  fetch: typeof fetch
  log: (message: string) => void
}

/** The most recent prompts whose recall text is kept, per plugin instance. */
const MAX_CACHED = 64

/** setup registers the hooks on ctx. Exported for tests. */
export async function setup(ctx: PluginContext, deps: Deps): Promise<void> {
  const cfg = deps.config
  if (!cfg) {
    deps.log("topictree: no token (TOPICTREE_TOKEN or the topictree config file); memory is off")
    return
  }
  /** Recall text per user message id; "" when there is none. */
  const packets = new Map<string, string>()
  /** The user message being answered, per session. */
  const current = new Map<string, string>()
  /** Assistant messages already recorded. */
  const recorded = new Set<string>()

  const call = async (method: string, path: string, body: unknown): Promise<any> => {
    const res = await deps.fetch(`${cfg.url}/v1/workspaces/${cfg.workspace}${path}`, {
      method,
      headers: { Authorization: `Bearer ${cfg.token}`, "Content-Type": "application/json" },
      body: JSON.stringify(body),
      signal: AbortSignal.timeout(TIMEOUT_MS),
    })
    if (!res.ok) throw new Error(`topictree serve: ${res.status} ${await res.text()}`)
    return res.json()
  }

  await ctx.session.hook("prompt", async (e) => {
    current.set(e.sessionID, e.messageID)
    if (packets.has(e.messageID) || e.prompt.text.trim() === "") return
    packets.set(e.messageID, "")
    if (packets.size > MAX_CACHED) packets.delete(packets.keys().next().value!)
    try {
      const res = await call("POST", "/turns", {
        agent: "opencode",
        session_id: e.sessionID,
        turn_key: e.messageID,
        prompt: e.prompt.text,
        max_bytes: MAX_BYTES,
      })
      if (typeof res?.text === "string") packets.set(e.messageID, res.text)
    } catch (err) {
      deps.log(`topictree: inject: ${err}`)
    }
  })

  await ctx.session.hook("context", (e) => {
    const id = current.get(e.sessionID)
    const text = id === undefined ? "" : packets.get(id)
    if (text) e.system.push({ type: "text", text })
  })

  await ctx.session.hook("experimental.idle", async ({ sessionID }) => {
    try {
      const messages = await ctx.session.context({ sessionID })
      let a = messages.length - 1
      while (a >= 0 && messages[a]!.type !== "assistant") a--
      const reply = messages[a]
      if (reply?.type !== "assistant" || recorded.has(reply.id)) return
      let u = a - 1
      while (u >= 0 && messages[u]!.type !== "user") u--
      const prompt = messages[u]
      if (prompt?.type !== "user") return
      const text = reply.content.flatMap((p) => (p.type === "text" ? [p.text] : [])).join("\n")
      if (text.trim() === "") return
      recorded.add(reply.id)
      const key = prompt.id
      await call("PUT", `/turns/opencode/${encodeURIComponent(sessionID)}/${encodeURIComponent(key)}/reply`, { text })
    } catch (err) {
      // A 404 means the prompt was never recorded (topictree serve was down then).
      deps.log(`topictree: record: ${err}`)
    }
  })

  await ctx.mcp.transform((editor) => {
    editor.set("topictree", { type: "local", command: [cfg.bin, "mcp"] })
  })
}

export default Plugin.define({
  id: "topictree",
  async setup(ctx) {
    const config = resolveConfig(ctx.options, process.env, (path) => {
      try {
        return readFileSync(path, "utf8")
      } catch {
        return undefined
      }
    })
    await setup(ctx, { config, fetch: globalThis.fetch, log: () => {} })
  },
})
