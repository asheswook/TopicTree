import { describe, expect, test } from "bun:test"
import { baseURL, nameUUID, resolveConfig, setup, MAX_BYTES, type Config, type PluginContext } from "../src/index.ts"

type Handler = (e: any) => Promise<void> | void

/** fakeCtx records hook registrations and serves a scripted session. */
function fakeCtx(messages: () => any[]) {
  const hooks = new Map<string, Handler>()
  const mcp = new Map<string, unknown>()
  const ctx = {
    session: {
      hook: async (name: string, fn: Handler) => {
        hooks.set(name, fn)
        return { dispose: async () => {} }
      },
      context: async () => messages(),
    },
    mcp: {
      transform: async (fn: (editor: any) => void) => {
        fn({ set: (name: string, config: unknown) => mcp.set(name, config) })
        return { dispose: async () => {} }
      },
    },
  }
  return { ctx: ctx as unknown as PluginContext, hooks, mcp }
}

interface Call {
  method: string
  url: string
  body: any
}

/** fakeFetch answers like topictree serve and records each call. */
function fakeFetch(answer: (c: Call) => Response | Promise<Response>) {
  const calls: Call[] = []
  const fn = (async (url: string, init: RequestInit) => {
    const c = { method: init.method!, url, body: JSON.parse(String(init.body)) }
    calls.push(c)
    expect((init.headers as Record<string, string>).Authorization).toBe("Bearer t0k")
    return answer(c)
  }) as unknown as typeof fetch
  return { fn, calls }
}

const config: Config = { url: "http://127.0.0.1:7477", token: "t0k", workspace: "00000000-0000-4000-8000-000000000009", bin: "topictree" }
const base = `${config.url}/v1/workspaces/${config.workspace}`

const user = (id: string, text: string) => ({ id, type: "user", text, time: { created: 1 } })
const assistant = (id: string, ...texts: string[]) => ({
  id,
  type: "assistant",
  content: [...texts.map((text) => ({ type: "text", text })), { type: "reasoning", text: "hidden" }],
})

describe("opencode-topictree", () => {
  test("prompt injects once per message, context re-sends the cached text, idle records once", async () => {
    let session: any[] = []
    const { ctx, hooks, mcp } = fakeCtx(() => session)
    const { fn, calls } = fakeFetch((c) =>
      c.method === "POST" ? Response.json({ text: "PACKET", user_message_id: "u" }) : Response.json({ outcome: "created" }, { status: 201 }),
    )
    await setup(ctx, { config, fetch: fn, log: () => {} })
    expect(mcp.get("topictree")).toEqual({ type: "local", command: ["topictree", "mcp"] })

    const prompt = { sessionID: "ses_1", messageID: "msg_u1", prompt: { text: "Kafka replicas?" } }
    await hooks.get("prompt")!(prompt)
    await hooks.get("prompt")!(prompt) // the same message again: cached
    expect(calls).toHaveLength(1)
    expect(calls[0]).toEqual({
      method: "POST",
      url: `${base}/turns`,
      body: { agent: "opencode", session_id: "ses_1", turn_key: "msg_u1", prompt: "Kafka replicas?", max_bytes: MAX_BYTES },
    })
    expect(prompt.prompt.text).toBe("Kafka replicas?") // not edited

    for (let step = 0; step < 2; step++) {
      const e = { sessionID: "ses_1", system: [{ type: "text", text: "base" }] }
      await hooks.get("context")!(e)
      expect(e.system).toEqual([{ type: "text", text: "base" }, { type: "text", text: "PACKET" }])
    }
    const other = { sessionID: "ses_2", system: [] as any[] }
    await hooks.get("context")!(other)
    expect(other.system).toEqual([])

    session = [user("msg_u1", "Kafka replicas?"), assistant("msg_a1", "Three", "brokers.")]
    await hooks.get("experimental.idle")!({ sessionID: "ses_1" })
    await hooks.get("experimental.idle")!({ sessionID: "ses_1" }) // same assistant message: deduplicated
    expect(calls).toHaveLength(2)
    expect(calls[1]).toEqual({ method: "PUT", url: `${base}/turns/opencode/ses_1/msg_u1/reply`, body: { text: "Three\nbrokers." } })
  })

  test("fails open: topictree serve down, errors and empty prompts change nothing", async () => {
    let session: any[] = []
    const { ctx, hooks } = fakeCtx(() => session)
    const logs: string[] = []
    const { fn, calls } = fakeFetch(() => {
      throw new TypeError("fetch failed: connection refused")
    })
    await setup(ctx, { config, fetch: fn, log: (m) => logs.push(m) })
    await hooks.get("prompt")!({ sessionID: "s", messageID: "m1", prompt: { text: "  " } })
    expect(calls).toHaveLength(0)
    await hooks.get("prompt")!({ sessionID: "s", messageID: "m2", prompt: { text: "hello" } })
    const e = { sessionID: "s", system: [] as any[] }
    await hooks.get("context")!(e)
    expect(e.system).toEqual([])
    session = [user("m2", "hello"), assistant("a2", "hi")]
    await hooks.get("experimental.idle")!({ sessionID: "s" })
    expect(calls).toHaveLength(2)
    expect(logs.length).toBe(2)
    // An assistant message with no text, or no user message before it, is skipped.
    session = [assistant("a3")]
    await hooks.get("experimental.idle")!({ sessionID: "s" })
    session = [user("m4", "x"), assistant("a4")]
    await hooks.get("experimental.idle")!({ sessionID: "s" })
    expect(calls).toHaveLength(2)
  })

  test("a null recall adds nothing", async () => {
    const { ctx, hooks } = fakeCtx(() => [])
    const { fn } = fakeFetch(() => Response.json({ text: null }))
    await setup(ctx, { config, fetch: fn, log: () => {} })
    await hooks.get("prompt")!({ sessionID: "s", messageID: "m", prompt: { text: "q" } })
    const e = { sessionID: "s", system: [] as any[] }
    await hooks.get("context")!(e)
    expect(e.system).toEqual([])
  })

  test("without a token the plugin registers nothing", async () => {
    const { ctx, hooks, mcp } = fakeCtx(() => [])
    const logs: string[] = []
    await setup(ctx, { config: undefined, fetch: fetch, log: (m) => logs.push(m) })
    expect(hooks.size).toBe(0)
    expect(mcp.size).toBe(0)
    expect(logs).toHaveLength(1)
  })

  test("config: options, then environment, then the topictree config file", () => {
    const file = JSON.stringify({ token: "from-file", addr: "0.0.0.0:9000" })
    const read = (p: string) => (p === "/cfg/topictree/config.json" ? file : undefined)
    expect(resolveConfig({}, { XDG_CONFIG_HOME: "/cfg", USER: "ann" }, read)).toEqual({
      url: "http://127.0.0.1:9000",
      token: "from-file",
      workspace: nameUUID("workspace\0ann"),
      bin: "topictree",
    })
    expect(resolveConfig({ token: "opt" }, { XDG_CONFIG_HOME: "/cfg", TOPICTREE_TOKEN: "env", TOPICTREE_ADDR: "http://h:1/" }, read)?.token).toBe("opt")
    expect(resolveConfig({}, { XDG_CONFIG_HOME: "/cfg", TOPICTREE_TOKEN: "env", TOPICTREE_ADDR: "http://h:1/" }, read)?.url).toBe("http://h:1")
    expect(resolveConfig({}, { XDG_CONFIG_HOME: "/none" }, read)).toBeUndefined()
    expect(baseURL("localhost:7477")).toBe("http://localhost:7477")
  })

  test("nameUUID matches topictree's tree.NameUUID", () => {
    // The same vector is checked in Go (internal/tree TestNameUUID).
    expect(nameUUID("workspace\0ann")).toBe(NAME_UUID_VECTOR)
  })
})

/** tree.NameUUID("workspace\x00ann"), from the Go side. */
const NAME_UUID_VECTOR = "ddf3b56e-2735-5c76-8664-65320a3a157f"
