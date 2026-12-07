// devmonitor adapter for the Pi coding agent (installed by `devmonitor install agent pi`).
// Sends neutral events to `devmonitor event` (JSON on stdin), fire and forget.
// Never sends tool arguments, results or file contents.
import { spawn } from "node:child_process";

const DEVMONITOR = "__DEVMONITOR__";

export default function (pi: any) {
  const usage: Record<string, Record<string, number>> = {};
  let model: string | undefined;

  const send = (ctx: any, event: string, extra: Record<string, unknown> = {}) => {
    try {
      const sessionId = ctx?.sessionManager?.getSessionId?.();
      if (!sessionId) return;
      const body = JSON.stringify({
        agent: "pi", session_id: sessionId, event, cwd: ctx?.cwd, pid: process.pid, model, ...extra,
      });
      const child = spawn(DEVMONITOR, ["event"], { stdio: ["pipe", "ignore", "ignore"], detached: true });
      child.on("error", () => {});
      child.stdin.end(body);
      child.unref();
    } catch {
      // never disturb Pi
    }
  };
  const total = () => {
    const name = model ?? "pi";
    const u = usage[name];
    return u ? { usage: { model: name, ...u } } : {};
  };

  pi.on("session_start", async (_e: any, ctx: any) => send(ctx, "session_start"));
  pi.on("before_agent_start", async (e: any, ctx: any) =>
    send(ctx, "prompt", typeof e?.prompt === "string" ? { prompt: e.prompt } : {}));
  pi.on("tool_execution_start", async (e: any, ctx: any) =>
    send(ctx, "tool_start", { tool: e?.toolName, tool_use_id: e?.toolCallId }));
  pi.on("tool_execution_end", async (e: any, ctx: any) =>
    send(ctx, e?.isError ? "tool_error" : "tool_end", { tool: e?.toolName, tool_use_id: e?.toolCallId }));
  pi.on("ui_prompt_start", async (_e: any, ctx: any) => send(ctx, "waiting", { tool: "prompt" }));
  pi.on("message_end", async (e: any) => {
    const m = e?.message;
    if (m?.role !== "assistant" || !m?.usage) return;
    model = m.responseModel ?? m.model ?? model;
    const name = model ?? "pi";
    const u = (usage[name] ??= { input_tokens: 0, output_tokens: 0, cache_read_tokens: 0, cache_creation_tokens: 0 });
    u.input_tokens += m.usage.input ?? 0;
    u.output_tokens += m.usage.output ?? 0;
    u.cache_read_tokens += m.usage.cacheRead ?? 0;
    u.cache_creation_tokens += m.usage.cacheWrite ?? 0;
  });
  pi.on("agent_settled", async (_e: any, ctx: any) => send(ctx, "turn_end", total()));
  pi.on("session_shutdown", async (_e: any, ctx: any) => send(ctx, "session_end", total()));
}
