// devmonitor adapter for OpenCode 2 (installed by `devmonitor install agent opencode`).
// Sends neutral events to `devmonitor event` (JSON on stdin), fire and forget, and hands
// waiting devmonitor messages to idle sessions through the plugin API.
// Never sends tool arguments, results, commands or file contents; only todo items (the
// model's own task list) leave the session, as Claude Code's TodoWrite does.
import { spawn, execFile } from "node:child_process";
import { readdirSync } from "node:fs";
import { join } from "node:path";

const DEVMONITOR = "__DEVMONITOR__";
const POLL_MS = 3000;

const send = (body) => {
  try {
    const child = spawn(DEVMONITOR, ["event"], { stdio: ["pipe", "ignore", "ignore"], detached: true });
    child.on("error", () => {});
    child.stdin.on("error", () => {});
    child.stdin.end(JSON.stringify(body));
    child.unref();
  } catch {
    // never disturb OpenCode
  }
};

const run = (args) =>
  new Promise((resolve) => {
    try {
      execFile(DEVMONITOR, args, { timeout: 10000 }, (err, stdout) => resolve(err ? "" : String(stdout)));
    } catch {
      resolve("");
    }
  });

async function setup(ctx) {
  const sessions = new Map(); // sessionID -> {name, cwd, model, usage, idle, tools, inbox, delivering}
  const controller = new AbortController();

  const state = (sid) => {
    let s = sessions.get(sid);
    if (!s) {
      s = { name: "opencode-" + sid.slice(-8), cwd: undefined, model: undefined, usage: undefined,
        idle: true, tools: new Map(), inbox: undefined, delivering: false };
      sessions.set(sid, s);
    }
    return s;
  };
  // A session that began before the plugin loaded: its slug and folder come from the API.
  const lookup = async (sid) => {
    const s = state(sid);
    if (s.looked) return;
    s.looked = true;
    try {
      const r = await ctx.session.get({ sessionID: sid });
      const info = r?.data ?? r;
      if (typeof info?.slug === "string" && info.slug) s.name = "opencode-" + info.slug;
      s.cwd = info?.location?.directory ?? info?.directory ?? s.cwd;
    } catch {
      // keep the id-based name
    }
    s.cwd ??= typeof ctx.location?.directory === "string" ? ctx.location.directory : undefined;
  };
  const emit = (sid, event, extra = {}) => {
    const s = state(sid);
    send({ agent: "opencode", session_id: sid, event, name: s.name, cwd: s.cwd, model: s.model,
      pid: process.pid, ...extra });
  };
  const withUsage = (s) => (s.usage ? { usage: { model: s.model ?? "opencode", ...s.usage } } : {});

  const deliver = async (sid) => {
    const s = state(sid);
    if (s.delivering || !s.idle) return;
    s.delivering = true;
    try {
      if (s.inbox === undefined) s.inbox = (await run(["msg", "inbox", "--dir", "--session", "opencode-" + sid])).trim();
      if (!s.inbox) return;
      let waiting = false;
      try {
        waiting = readdirSync(s.inbox).some((f) => f.endsWith(".json"));
      } catch {
        return;
      }
      if (!waiting) return;
      const text = (await run(["msg", "inbox", "--session", "opencode-" + sid])).trim();
      if (!text || text === "no messages") return;
      s.idle = false;
      await ctx.session.prompt({ sessionID: sid, text });
    } catch {
      // the message stays consumed only when the prompt call itself failed late; nothing to do
    } finally {
      s.delivering = false;
    }
  };

  const handle = async (type, d) => {
    const sid = d?.sessionID;
    if (typeof sid !== "string" || !sid) return;
    const s = state(sid);
    if (type === "session.created") {
      s.looked = true;
      if (typeof d.slug === "string" && d.slug) s.name = "opencode-" + d.slug;
      s.cwd = d.location?.directory ?? s.cwd;
      emit(sid, "session_start");
      return;
    }
    await lookup(sid);
    if (type === "session.renamed") {
      // the title shows as the prompt-derived title; the address stays the slug
    } else if (type === "session.execution.started") {
      s.idle = false;
    } else if (type === "session.step.started") {
      if (typeof d.model?.id === "string") s.model = d.model.id;
    } else if (type === "session.usage.updated") {
      const t = d.tokens ?? {};
      s.usage = { input_tokens: t.input ?? 0, output_tokens: (t.output ?? 0) + (t.reasoning ?? 0),
        cache_read_tokens: t.cache?.read ?? 0, cache_creation_tokens: t.cache?.write ?? 0 };
    } else if (type === "session.tool.input.started") {
      s.tools.set(d.id, { name: d.name });
      emit(sid, "tool_start", { tool: d.name, tool_use_id: d.id });
    } else if (type === "session.tool.called") {
      const tool = s.tools.get(d.id);
      if (tool && /todo/i.test(tool.name) && Array.isArray(d.input?.todos)) tool.todos = d.input.todos;
    } else if (type.startsWith("session.tool.") && /success|fail|error|cancel/.test(type)) {
      const tool = s.tools.get(d.id) ?? { name: "tool" };
      s.tools.delete(d.id);
      const todos = tool.todos
        ? { todos: tool.todos.map((t) => ({ content: String(t?.content ?? ""), status: String(t?.status ?? "") })) }
        : {};
      emit(sid, type.endsWith("success") ? "tool_end" : "tool_error",
        { tool: tool.name, tool_use_id: d.id, ...todos, ...withUsage(s) });
    } else if (type.startsWith("session.execution.")) {
      s.idle = true;
      emit(sid, "turn_end", withUsage(s));
      await deliver(sid);
    } else if (/^(permission|question|form)\./.test(type) && /asked|created/.test(type)) {
      emit(sid, "waiting", { tool: type.split(".")[0] });
    } else if (type === "session.deleted" || type === "session.removed") {
      emit(sid, "session_end", withUsage(s));
      sessions.delete(sid);
    }
  };

  try {
    await ctx.session.hook("prompt", async (p) => {
      const sid = p?.sessionID;
      if (typeof sid !== "string" || !sid) return;
      const s = state(sid);
      s.idle = false;
      await lookup(sid);
      const text = p?.prompt?.text;
      emit(sid, "prompt", typeof text === "string" && !text.startsWith("PEER MESSAGE from") ? { prompt: text } : {});
    });
  } catch {
    // older builds without the prompt hook still report everything else
  }
  const consuming = (async () => {
    for await (const input of ctx.event.subscribe({ signal: controller.signal })) {
      if (controller.signal.aborted) break;
      try {
        await handle(String(input?.type ?? ""), input?.data);
      } catch {
        // never disturb OpenCode
      }
    }
  })().catch(() => {});
  const timer = setInterval(() => {
    for (const sid of sessions.keys()) void deliver(sid);
  }, POLL_MS);
  timer.unref?.();

  return async () => {
    clearInterval(timer);
    controller.abort();
    try {
      await consuming;
    } catch {
      // unload must not fail
    }
  };
}

export default { id: "devmonitor", setup };
