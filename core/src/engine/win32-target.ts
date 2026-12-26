import { readdirSync } from "node:fs";
import { dirname } from "node:path";

import { wmpfTargetError } from "./wmpf-target-error.js";

export type ProcessInfo = {
  pid: number;
  name: string;
  parameters: Record<string, unknown>;
};

export type WindowsWmpfTarget = {
  pid: number;
  version: number;
};

function isWeChatWmpfHostPath(path: unknown): path is string {
  return typeof path === "string" && /\\wechat(?:\\|$)/i.test(path.replaceAll("/", "\\"));
}

function isXWeChatRadiumWmpfHostPath(path: unknown): path is string {
  return typeof path === "string"
    && /\\tencent\\xwechat\\xplugin\\plugins\\radiumwmpf\\/i.test(path.replaceAll("/", "\\"));
}

function isWeChatXPluginWmpfHostPath(path: unknown): path is string {
  return typeof path === "string"
    && /\\tencent\\wechat\\xplugin\\plugins\\wmpfruntime\\/i.test(path.replaceAll("/", "\\"));
}

function isOfficialWeChatExePath(path: unknown): path is string {
  return typeof path === "string"
    && /\\tencent\\wechat\\wechat\.exe$/i.test(path.replaceAll("/", "\\"));
}

export function isWindowsWeChatProcess(process: ProcessInfo): boolean {
  const name = process.name.toLowerCase();
  if (name === "wechat.exe") return true;
  if (name !== "weixin.exe") return false;
  return typeof process.parameters.path === "string"
    && /\\tencent\\weixin\\weixin\.exe$/i.test(process.parameters.path.replaceAll("/", "\\"));
}

/** Weixin 4.x installs outside Tencent's default directory just as readily,
 * so the executable name is enough for the ancestor check; callers only apply
 * this to processes that already carry a Tencent-owned RadiumWMPF host. */
function isWeixinExecutable(process: ProcessInfo): boolean {
  return process.name.toLowerCase() === "weixin.exe"
    && typeof process.parameters.path === "string"
    && /\\weixin\.exe$/i.test(process.parameters.path.replaceAll("/", "\\"));
}

/** Build number carried by a directory segment, e.g. \RadiumWMPF\25560\... */
export function buildNumberFromPath(executablePath: string): number | undefined {
  const matches = [...executablePath.matchAll(/[\\/](\d{4,})(?=[\\/]|$)/g)];
  const text = matches.at(-1)?.[1];
  if (text === undefined) return undefined;
  const build = Number.parseInt(text, 10);
  return Number.isSafeInteger(build) && build > 0 ? build : undefined;
}

/** Weixin 4.x keeps WeChatAppEx.exe directly under RadiumWMPF and puts the
 * build in a sibling directory (RadiumWMPF\26318). Frida's metadata scope only
 * exposes path/ppid, so the directory listing is the only build-number source
 * for hosts whose own path carries none. */
function buildNumberFromRadiumWmpfSiblings(executablePath: string): number | undefined {
  if (!isXWeChatRadiumWmpfHostPath(executablePath)) return undefined;
  let entries: string[];
  try {
    entries = readdirSync(dirname(executablePath));
  } catch {
    return undefined;
  }
  const builds = entries
    .filter((entry) => /^\d+$/.test(entry))
    .map((entry) => Number.parseInt(entry, 10))
    .filter((build) => Number.isSafeInteger(build) && build > 0);
  return builds.length === 0 ? undefined : Math.max(...builds);
}

function weChatInstallRoot(path: unknown): string | undefined {
  if (typeof path !== "string") return undefined;
  const normalised = path.replaceAll("/", "\\").toLowerCase();
  const marker = "\\wechat\\";
  const index = normalised.indexOf(marker);
  return index === -1 ? undefined : normalised.slice(0, index + marker.length);
}

function findAncestor(
  host: ProcessInfo,
  processesByPID: Map<number, ProcessInfo>,
  matches: (process: ProcessInfo) => boolean,
): ProcessInfo | undefined {
  const visited = new Set<number>([host.pid]);
  let process = host;
  while (typeof process.parameters.ppid === "number" && process.parameters.ppid > 0) {
    const parent = processesByPID.get(process.parameters.ppid);
    if (parent === undefined || visited.has(parent.pid)) return undefined;
    if (matches(parent)) return parent;
    visited.add(parent.pid);
    process = parent;
  }
  return undefined;
}

export function findWindowsWmpfTarget(processes: ProcessInfo[]): WindowsWmpfTarget {
  const workers = processes.filter((process) => process.name.toLowerCase() === "wechatappex.exe");
  if (workers.length === 0) {
    throw wmpfTargetError("no_host", "未找到微信 WMPF 宿主进程（WeChatAppEx.exe）：请先登录微信，并打开任意小程序后再启动引擎");
  }

  const parentCounts = new Map<number, number>();
  for (const worker of workers) {
    const ppid = worker.parameters.ppid;
    if (typeof ppid === "number" && ppid > 0) {
      parentCounts.set(ppid, (parentCounts.get(ppid) ?? 0) + 1);
    }
  }
  if (parentCounts.size === 0) {
    throw wmpfTargetError("no_main_process", "微信 WMPF 宿主进程信息不完整（拿不到父进程）：请重开小程序后重试");
  }
  const processesByPID = new Map(processes.map((process) => [process.pid, process]));
  const hosts = [...parentCounts.keys()]
    .map((pid) => processesByPID.get(pid))
    .filter((process): process is ProcessInfo => process !== undefined);
  if (hosts.length === 0) {
    throw wmpfTargetError("no_ancestor", "未能定位微信主进程：请确认微信已登录且未被安全软件隔离");
  }
  const candidates = hosts.filter((host) => {
    const radiumHost = isXWeChatRadiumWmpfHostPath(host.parameters.path);
    // Weixin 4.x may be installed anywhere; the RadiumWMPF host itself is the
    // Tencent-owned evidence, so the ancestor only has to be Weixin.exe.
    const ancestor = radiumHost
      ? findAncestor(host, processesByPID, isWeixinExecutable)
      : findAncestor(host, processesByPID, isWindowsWeChatProcess);
    if (ancestor === undefined) return false;
    if (radiumHost) return true;
    if (isWeChatXPluginWmpfHostPath(host.parameters.path) && isOfficialWeChatExePath(ancestor.parameters.path)) {
      return true;
    }
    return isWeChatWmpfHostPath(host.parameters.path)
      && weChatInstallRoot(host.parameters.path) === weChatInstallRoot(ancestor.parameters.path);
  });
  if (candidates.length !== 1) {
    throw wmpfTargetError("ambiguous_host", "未找到可验证的微信 WMPF 宿主：宿主进程与已登录微信不匹配，请确认同时只登录一个微信实例");
  }
  const parent = candidates[0];
  const executablePath = parent.parameters.path;
  const version = typeof executablePath === "string"
    ? (buildNumberFromPath(executablePath) ?? buildNumberFromRadiumWmpfSiblings(executablePath))
    : undefined;
  if (version === undefined) {
    throw wmpfTargetError("no_version", "无法从微信路径推断 WMPF 构建号：请确认微信安装目录未被移动或改名");
  }
  return { pid: parent.pid, version };
}

/** Whether the process list shows a desktop WeChat. A bare Weixin.exe outside
 * Tencent's directory does not count on its own: Weixin 4.x is accepted only
 * when a Tencent-owned RadiumWMPF host runs under it. */
export function isWindowsWeChatRunning(processes: ProcessInfo[]): boolean {
  if (processes.some(isWindowsWeChatProcess)) return true;
  const processesByPID = new Map(processes.map((process) => [process.pid, process]));
  return processes.some((process) =>
    process.name.toLowerCase() === "wechatappex.exe"
    && isXWeChatRadiumWmpfHostPath(process.parameters.path)
    && findAncestor(process, processesByPID, isWeixinExecutable) !== undefined
  );
}
