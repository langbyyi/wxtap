import type { Writable } from "node:stream";

import { wmpfTargetFailureCode } from "../engine/wmpf-target-error.js";
import { parseRequest, serialiseError, serialiseResult, type RpcRequest } from "./protocol.js";

export type RpcHandler = (request: RpcRequest) => Promise<unknown>;

export class RpcFailure extends Error {
  constructor(
    readonly code: number,
    message: string,
    readonly retryable: boolean,
  ) {
    super(message);
  }
}

export async function serve(
  input: AsyncIterable<Buffer | string>,
  output: Writable,
  handle: RpcHandler,
): Promise<void> {
  // A broken output pipe (the host died or closed its read end) must end
  // this process gracefully; an unhandled 'error' event would crash it.
  const onOutputError = () => process.exit(0);
  output.on("error", onOutputError);

  // Accumulate raw byte chunks and concatenate only when a newline (0x0A)
  // arrives, avoiding O(N^2) buffer copies on large multi-megabyte requests
  // while keeping multibyte UTF-8 sequences intact across chunk boundaries.
  let chunks: Buffer[] = [];
  let chunkBytes = 0;
  const inflight = new Set<Promise<void>>();
  let fatalError: Error | undefined;
  const dispatch = (rawLine: string) => {
    const line = rawLine.endsWith("\r") ? rawLine.slice(0, -1) : rawLine;
    if (line.length === 0) return;
    const task = handleLine(line, output, handle);
    const tracked = task
      .catch((error: unknown) => {
        fatalError ??= error instanceof Error ? error : new Error(String(error));
      })
      .finally(() => {
        inflight.delete(tracked);
      });
    inflight.add(tracked);
  };

  const checkFatal = (): void => {
    const err = fatalError;
    if (err !== undefined) throw err;
  };

  try {
    for await (const raw of input) {
      checkFatal();
      const buf = Buffer.isBuffer(raw) ? raw : Buffer.from(raw);
      chunks.push(buf);
      chunkBytes += buf.length;
      if (!buf.includes(0x0a)) continue;

      let pending = chunks.length === 1 ? chunks[0] : Buffer.concat(chunks, chunkBytes);
      let index: number;
      while ((index = pending.indexOf(0x0a)) !== -1) {
        const line = pending.subarray(0, index).toString("utf8");
        pending = pending.subarray(index + 1);
        dispatch(line);
        checkFatal();
      }
      chunks = pending.length > 0 ? [pending] : [];
      chunkBytes = pending.length;
    }

    if (chunkBytes > 0) {
      const tail = chunks.length === 1 ? chunks[0] : Buffer.concat(chunks, chunkBytes);
      dispatch(tail.toString("utf8"));
    }
    await Promise.all([...inflight]);
    checkFatal();
  } finally {
    output.off("error", onOutputError);
  }
}

async function handleLine(line: string, output: Writable, handle: RpcHandler): Promise<void> {
  let request: RpcRequest;
  try {
    request = parseRequest(line);
  } catch (error) {
    const message = error instanceof Error ? error.message : "invalid request";
    output.write(`${serialiseError(null, 1000, `invalid request: ${message}`, false)}\n`);
    return;
  }
  try {
    const result = await handle(request);
    output.write(`${serialiseResult(request.id, result)}\n`);
  } catch (error) {
    const failure = error instanceof RpcFailure
      ? error
      : new RpcFailure(1000, error instanceof Error ? error.message : "internal error", isTransientError(error));
    output.write(`${serialiseError(request.id, failure.code, failure.message, failure.retryable)}\n`);
  }
}

function isTransientError(error: unknown): boolean {
  const code = wmpfTargetFailureCode(error);
  if (code === "no_host" || code === "no_main_process" || code === "no_ancestor") {
    return true;
  }
  const message = error instanceof Error ? error.message : "";
  return message.startsWith("CDP command timed out:")
    || message.includes("端口已被占用")
    || message.includes("自动检测地址表超时")
    || message.includes("微信小程序进程已退出")
    || message.includes("请稍后重试");
}
