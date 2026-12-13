// 请求拦截（wx.request hold / edit / block）的跨层形状。
// 页面侧 wxApiAudit 持有请求，Go 的 InterceptService 缓存快照并转发决策；
// GUI 与 MCP 工具读到的是同一份 InterceptState。

export type InterceptPending = {
  id: string; // "i<seq>"，页面侧生成
  seq: number; // 对应流量记录 seq
  appId: string;
  api: string; // 目前只会是 "request"
  phase: 'request' | 'response';
  isFail: boolean; // response 阶段：成功响应为 false，失败回调为 true
  url: string;
  method: string;
  header: Record<string, unknown>;
  data: unknown;
  response?: Record<string, unknown>; // phase=response：原始 statusCode/header/data 或 errMsg
  ts: number; // epoch ms
  ageMs: number; // 页面侧计算的等待时长
};

export type InterceptDecision = {
  id: string;
  seq: number;
  phase?: 'request' | 'response';
  action: 'allow' | 'modify' | 'block' | string;
  note?: string; // 超时 / 队列已满 / 停止拦截等自动决策原因
  url?: string;
  method?: string;
  at: number;
};

export type InterceptState = {
  enabled: boolean;
  requests: boolean; // 是否持有请求
  responses: boolean; // 是否持有响应回调
  timeoutMs: number; // 500..60000；超时后页面自动放行
  polling: boolean;
  pending: InterceptPending[];
  history: InterceptDecision[]; // 最近 100 条
  lastError?: string; // 钩子随 realm 消失等
};

// wxapi.interceptResolve 的参数。请求阶段用 url/method/header/data；
// 响应阶段成功响应用 status/header/data，失败响应用 errMsg。
export type InterceptResolveParams = {
  id: string;
  action: 'allow' | 'modify' | 'block';
  url?: string;
  method?: string;
  header?: Record<string, unknown>;
  data?: unknown;
  status?: number;
  errMsg?: string;
};

// 事件 wxapi_intercept 的载荷就是 InterceptState。
export type InterceptResolveResult = {
  ok: boolean;
  id?: string;
  action?: string;
  error?: string;
};
