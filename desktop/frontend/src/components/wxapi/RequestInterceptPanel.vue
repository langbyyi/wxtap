<script setup lang="ts">
import { computed, onBeforeUnmount, onMounted, ref, watch } from 'vue';
import { backend } from '../../api/bridge';
import { messageOf } from '../../utils/format';

// Request interception panel: the page-side hook holds wx.request; this panel
// shows the queue and sends allow / modify / block decisions through the shell.
// It never talks to Core directly — every action is one IPC call, so the MCP
// tools and the GUI share the same implementation.

type PendingRequest = {
  id: string;
  seq: number;
  appId: string;
  api: string;
  phase: 'request' | 'response';
  isFail: boolean;
  url: string;
  method: string;
  header: Record<string, unknown>;
  data: unknown;
  response?: Record<string, unknown>;
  ts: number;
  ageMs: number;
};
type Decision = { id: string; seq: number; phase?: string; action: string; note?: string; url?: string; method?: string; at: number };
type InterceptState = {
  enabled: boolean;
  requests: boolean;
  responses: boolean;
  timeoutMs: number;
  polling: boolean;
  pending: PendingRequest[];
  history: Decision[];
  lastError?: string;
};
type ResolveResult = { ok: boolean; id?: string; action?: string };

const props = defineProps<{ captureRunning: boolean }>();

const state = ref<InterceptState>({ enabled: false, requests: true, responses: false, timeoutMs: 8000, polling: false, pending: [], history: [] });
const timeoutMs = ref(8000);
const interceptRequests = ref(true);
const interceptResponses = ref(false);
const busy = ref(false);
const error = ref('');
const selectedId = ref('');
const editURL = ref('');
const editMethod = ref('GET');
const editHeader = ref('{}');
const editData = ref('');
const editStatus = ref(200);
const editErrMsg = ref('');

const pending = computed(() => state.value.pending ?? []);
const selected = computed(() => pending.value.find((item) => item.id === selectedId.value) ?? null);
const history = computed(() => (state.value.history ?? []).slice(-8).reverse());
let stopEvent: (() => void) | null = null;
let disposed = false;

watch(pending, (items) => {
  if (!items.length) {
    selectedId.value = '';
    return;
  }
  if (!items.some((item) => item.id === selectedId.value)) {
    select(items[0]);
  }
});

function applyState(next: InterceptState) {
  state.value = {
    enabled: !!next?.enabled,
    requests: next?.requests !== false,
    responses: !!next?.responses,
    timeoutMs: Number(next?.timeoutMs) || 8000,
    polling: !!next?.polling,
    pending: Array.isArray(next?.pending) ? next.pending : [],
    history: Array.isArray(next?.history) ? next.history : [],
    lastError: next?.lastError || '',
  };
  if (!state.value.enabled) return;
  timeoutMs.value = state.value.timeoutMs;
  interceptRequests.value = state.value.requests;
  interceptResponses.value = state.value.responses;
}

function select(item: PendingRequest) {
  selectedId.value = item.id;
  error.value = '';
  if (item.phase === 'response') {
    const response = item.response ?? {};
    editStatus.value = Number(response.statusCode ?? 200);
    editErrMsg.value = String(response.errMsg ?? '');
    editHeader.value = JSON.stringify(response.header ?? {}, null, 2);
    editData.value = JSON.stringify(response.data ?? {}, null, 2);
    return;
  }
  editURL.value = item.url;
  editMethod.value = item.method;
  editHeader.value = JSON.stringify(item.header ?? {}, null, 2);
  editData.value = typeof item.data === 'string' ? item.data : JSON.stringify(item.data ?? {}, null, 2);
}

async function refresh() {
  try {
    applyState(await backend.call<InterceptState>('wxapi.interceptState'));
  } catch (reason) {
    if (!disposed) error.value = messageOf(reason);
  }
}

async function start() {
  if (busy.value || !props.captureRunning) return;
  if (!interceptRequests.value && !interceptResponses.value) {
    error.value = '至少选择请求或响应之一';
    return;
  }
  busy.value = true;
  error.value = '';
  try {
    applyState(await backend.call<InterceptState>('wxapi.interceptStart', {
      timeoutMs: timeoutMs.value,
      requests: interceptRequests.value,
      responses: interceptResponses.value,
    }));
  } catch (reason) {
    if (!disposed) error.value = messageOf(reason);
  } finally {
    if (!disposed) busy.value = false;
  }
}

async function stop() {
  if (busy.value) return;
  busy.value = true;
  error.value = '';
  try {
    applyState(await backend.call<InterceptState>('wxapi.interceptStop'));
  } catch (reason) {
    if (!disposed) error.value = messageOf(reason);
  } finally {
    if (!disposed) busy.value = false;
  }
}

function parseOverride(raw: string, label: string): unknown {
  const text = raw.trim();
  if (!text) return {};
  try {
    return JSON.parse(text);
  } catch {
    throw new Error(`${label} 不是合法 JSON`);
  }
}

async function resolve(action: 'allow' | 'modify' | 'block') {
  const item = selected.value;
  if (!item || busy.value) return;
  busy.value = true;
  error.value = '';
  try {
    const params: Record<string, unknown> = { id: item.id, action };
    if (action === 'modify') {
      if (item.phase === 'response') {
        if (item.isFail) {
          if (!editErrMsg.value.trim()) throw new Error('errMsg 不能为空');
          params.errMsg = editErrMsg.value.trim();
        } else {
          const status = Number(editStatus.value);
          if (!Number.isInteger(status) || status < 100 || status > 599) throw new Error('Status 必须在 100..599 之间');
          params.status = status;
          params.header = parseOverride(editHeader.value, 'Header');
          params.data = parseOverride(editData.value, 'Data');
        }
      } else {
        if (!editURL.value.trim()) throw new Error('URL 不能为空');
        if (!editMethod.value.trim()) throw new Error('Method 不能为空');
        params.url = editURL.value.trim();
        params.method = editMethod.value.trim().toUpperCase();
        params.header = parseOverride(editHeader.value, 'Header');
        params.data = parseOverride(editData.value, 'Data');
      }
    }
    await backend.call<ResolveResult>('wxapi.interceptResolve', params);
    selectedId.value = '';
    await refresh();
  } catch (reason) {
    if (!disposed) error.value = messageOf(reason);
  } finally {
    if (!disposed) busy.value = false;
  }
}

function actionLabel(action: string): string {
  switch (action) {
    case 'allow': return '已放行';
    case 'modify': return '已改写';
    case 'block': return '已阻断';
    default: return action;
  }
}

onMounted(() => {
  stopEvent = backend.on<InterceptState>('wxapi_intercept', (event) => {
    if (!disposed) applyState(event);
  });
  void refresh();
});

onBeforeUnmount(() => {
  disposed = true;
  stopEvent?.();
});
</script>

<template>
  <section class="intercept-panel" data-testid="intercept-panel" aria-label="请求拦截">
    <header class="intercept-header">
      <strong>请求拦截</strong>
      <span v-if="state.enabled" class="status-pill ok" data-testid="intercept-status">拦截中 · {{ state.requests ? '请求' : '' }}{{ state.requests && state.responses ? '+' : '' }}{{ state.responses ? '响应' : '' }} · {{ pending.length }} 待处理</span>
      <span v-else class="status-pill off">未开启</span>
      <span v-if="state.lastError" class="status-line warn" data-testid="intercept-error">{{ state.lastError }}</span>
      <div class="toolbar intercept-actions">
        <template v-if="!state.enabled">
          <label class="check-inline"><input v-model="interceptRequests" data-testid="intercept-requests" type="checkbox"> 请求</label>
          <label class="check-inline"><input v-model="interceptResponses" data-testid="intercept-responses" type="checkbox"> 响应</label>
          <label class="check-inline">超时
            <input v-model.number="timeoutMs" data-testid="intercept-timeout" type="number" min="500" max="60000" step="500" aria-label="拦截超时毫秒"> ms
          </label>
        </template>
        <button v-if="!state.enabled" data-testid="intercept-start" type="button" :disabled="busy || !captureRunning" title="捕获未开启时无法安装 wxapi 钩子" @click="start">开启拦截</button>
        <button v-else data-testid="intercept-stop" type="button" class="secondary" :disabled="busy" @click="stop">停止拦截</button>
      </div>
    </header>

    <p v-if="!state.enabled && !captureRunning" class="status-line intercept-hint">先开启捕获（安装 wxapi 钩子），再开启请求拦截。</p>
    <p v-if="error" class="error error-line" role="alert" data-testid="intercept-action-error">{{ error }}</p>

    <template v-if="state.enabled">
      <div v-if="pending.length" class="intercept-body">
        <ul class="intercept-list" data-testid="intercept-list">
          <li v-for="item in pending" :key="item.id">
            <button type="button" class="intercept-row" :class="{ active: item.id === selectedId }" :data-testid="`intercept-item-${item.id}`" @click="select(item)">
              <span class="record-badge">{{ item.phase === 'response' ? (item.isFail ? '响应失败' : '响应') : '请求' }}</span>
              <span class="record-badge">{{ item.method }}</span>
              <span class="mono intercept-url">{{ item.url }}</span>
              <span class="status-line">{{ Math.round(item.ageMs / 1000) }}s</span>
            </button>
          </li>
        </ul>

        <div v-if="selected" class="intercept-editor" data-testid="intercept-editor">
          <template v-if="selected.phase === 'response'">
            <p class="status-line">响应{{ selected.isFail ? '失败' : '成功' }} · {{ selected.url }}</p>
            <label v-if="!selected.isFail" class="field">Status
              <input v-model.number="editStatus" data-testid="intercept-edit-status" type="number" min="100" max="599">
            </label>
            <label v-else class="field">errMsg
              <input v-model="editErrMsg" data-testid="intercept-edit-errmsg" spellcheck="false">
            </label>
            <template v-if="!selected.isFail">
              <label class="field">Header（JSON）
                <textarea v-model="editHeader" data-testid="intercept-edit-header" rows="4" spellcheck="false" />
              </label>
              <label class="field">Data（JSON）
                <textarea v-model="editData" data-testid="intercept-edit-data" rows="4" spellcheck="false" />
              </label>
            </template>
          </template>
          <template v-else>
            <label class="field">URL
              <input v-model="editURL" data-testid="intercept-edit-url" spellcheck="false">
            </label>
            <label class="field">Method
              <input v-model="editMethod" data-testid="intercept-edit-method" spellcheck="false">
            </label>
            <label class="field">Header（JSON）
              <textarea v-model="editHeader" data-testid="intercept-edit-header" rows="4" spellcheck="false" />
            </label>
            <label class="field">Data（JSON）
              <textarea v-model="editData" data-testid="intercept-edit-data" rows="4" spellcheck="false" />
            </label>
          </template>
          <div class="toolbar intercept-buttons">
            <button data-testid="intercept-allow" type="button" :disabled="busy" @click="resolve('allow')">放行</button>
            <button data-testid="intercept-modify" type="button" class="secondary" :disabled="busy" @click="resolve('modify')">应用改写</button>
            <button data-testid="intercept-block" type="button" class="danger" :disabled="busy" @click="resolve('block')">阻断</button>
          </div>
        </div>
      </div>
      <p v-else class="status-line intercept-hint" data-testid="intercept-empty">拦截已开启，等待 wx.request。</p>

      <ul v-if="history.length" class="intercept-history" data-testid="intercept-history">
        <li v-for="item in history" :key="`${item.id}-${item.at}`">
          <span class="record-badge">{{ item.phase === 'response' ? '响应' : '请求' }}</span>
          <span class="record-badge">{{ actionLabel(item.action) }}</span>
          <span class="mono">{{ item.method }} {{ item.url }}</span>
          <span v-if="item.note" class="status-line">{{ item.note }}</span>
        </li>
      </ul>
    </template>
  </section>
</template>

<style scoped>
.intercept-panel {
  border-bottom: 1px solid var(--border);
  display: grid;
  gap: .45rem;
  padding: .55rem .8rem;
}
.intercept-header { align-items: center; display: flex; flex-wrap: wrap; gap: .45rem; }
.intercept-actions { margin-left: auto; }
.intercept-actions input[type='number'] { width: 6.5rem; }
.intercept-hint { margin: 0; }
.intercept-body { display: grid; gap: .5rem; grid-template-columns: minmax(16rem, 24rem) minmax(0, 1fr); }
.intercept-list { list-style: none; margin: 0; max-height: 16rem; overflow: auto; padding: 0; }
.intercept-row {
  align-items: center;
  background: transparent;
  border: 1px solid transparent;
  border-radius: 4px;
  color: inherit;
  display: flex;
  gap: .4rem;
  padding: .35rem .45rem;
  text-align: left;
  width: 100%;
}
.intercept-row:hover { background: var(--panel-2); }
.intercept-row.active { border-color: var(--accent); }
.intercept-url { flex: 1; min-width: 0; overflow: hidden; text-overflow: ellipsis; white-space: nowrap; }
.intercept-editor { display: grid; gap: .4rem; }
.intercept-editor textarea { font-family: var(--mono); }
.intercept-buttons { justify-content: flex-end; }
.intercept-history { color: var(--muted); display: grid; font-size: .76rem; gap: .2rem; list-style: none; margin: 0; padding: 0; }
.intercept-history li { align-items: center; display: flex; gap: .4rem; }
@media (max-width: 900px) { .intercept-body { grid-template-columns: minmax(0, 1fr); } }
</style>
