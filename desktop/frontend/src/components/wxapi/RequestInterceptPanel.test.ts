import { flushPromises, mount } from '@vue/test-utils';
import { beforeEach, describe, expect, it, vi } from 'vitest';
import RequestInterceptPanel from './RequestInterceptPanel.vue';

const { call, listeners } = vi.hoisted(() => ({
  call: vi.fn(),
  listeners: {} as Record<string, (payload: unknown) => void>,
}));
vi.mock('../../api/bridge', () => ({
  backend: {
    call,
    on: (event: string, listener: (payload: unknown) => void) => {
      listeners[event] = listener;
      return vi.fn();
    },
  },
}));

const pending = {
  id: 'i1', seq: 7, appId: 'wx1', api: 'request',
  url: 'https://api.test/original', method: 'POST',
  header: { A: '1' }, data: { uid: 1 }, ts: 1, ageMs: 1200,
};

function enabledState(extra: Record<string, unknown> = {}) {
  return { enabled: true, requests: true, responses: false, timeoutMs: 8000, polling: true, pending: [pending], history: [], ...extra };
}

beforeEach(() => {
  call.mockReset();
  call.mockImplementation((method: string) => {
    if (method === 'wxapi.interceptState') return Promise.resolve({ enabled: false, timeoutMs: 8000, polling: false, pending: [], history: [] });
    if (method === 'wxapi.interceptStart') return Promise.resolve(enabledState());
    if (method === 'wxapi.interceptStop') return Promise.resolve({ enabled: false, timeoutMs: 8000, polling: false, pending: [], history: [] });
    if (method === 'wxapi.interceptResolve') return Promise.resolve({ ok: true });
    return Promise.resolve({ ok: true });
  });
});

describe('RequestInterceptPanel', () => {
  it('starts interception with the chosen timeout and lists held requests', async () => {
    const wrapper = mount(RequestInterceptPanel, { props: { captureRunning: true } });
    await flushPromises();

    await wrapper.get('[data-testid="intercept-timeout"]').setValue('5000');
    await wrapper.get('[data-testid="intercept-start"]').trigger('click');
    await flushPromises();

    expect(call).toHaveBeenCalledWith('wxapi.interceptStart', { timeoutMs: 5000, requests: true, responses: false });
    expect(wrapper.get('[data-testid="intercept-list"]').text()).toContain('https://api.test/original');
    expect(wrapper.get('[data-testid="intercept-edit-url"]').element).toHaveProperty('value', 'https://api.test/original');
  });

  it('sends modify resolutions with the edited URL and method', async () => {
    const wrapper = mount(RequestInterceptPanel, { props: { captureRunning: true } });
    await flushPromises();
    await wrapper.get('[data-testid="intercept-start"]').trigger('click');
    await flushPromises();

    await wrapper.get('[data-testid="intercept-edit-url"]').setValue('https://api.test/changed');
    await wrapper.get('[data-testid="intercept-edit-method"]').setValue('put');
    await wrapper.get('[data-testid="intercept-modify"]').trigger('click');
    await flushPromises();

    expect(call).toHaveBeenCalledWith('wxapi.interceptResolve', {
      id: 'i1', action: 'modify',
      url: 'https://api.test/changed', method: 'PUT', header: { A: '1' }, data: { uid: 1 },
    });
  });

  it('allows and blocks without overrides', async () => {
    const wrapper = mount(RequestInterceptPanel, { props: { captureRunning: true } });
    await flushPromises();
    await wrapper.get('[data-testid="intercept-start"]').trigger('click');
    await flushPromises();

    await wrapper.get('[data-testid="intercept-allow"]').trigger('click');
    await flushPromises();
    expect(call).toHaveBeenCalledWith('wxapi.interceptResolve', { id: 'i1', action: 'allow' });

    call.mockImplementation((method: string) => {
      if (method === 'wxapi.interceptState') return Promise.resolve(enabledState());
      if (method === 'wxapi.interceptStart') return Promise.resolve(enabledState());
      if (method === 'wxapi.interceptResolve') return Promise.resolve({ ok: true });
      return Promise.resolve({ ok: true });
    });
    await wrapper.get('[data-testid="intercept-start"]').trigger('click');
    await flushPromises();
    await wrapper.get('[data-testid="intercept-item-i1"]').trigger('click');
    await wrapper.get('[data-testid="intercept-block"]').trigger('click');
    await flushPromises();
    expect(call).toHaveBeenCalledWith('wxapi.interceptResolve', { id: 'i1', action: 'block' });
  });

  it('disables starting until capture is running and explains why', async () => {
    const wrapper = mount(RequestInterceptPanel, { props: { captureRunning: false } });
    await flushPromises();
    expect(wrapper.get('[data-testid="intercept-start"]').attributes('disabled')).toBeDefined();
    expect(wrapper.text()).toContain('先开启捕获');
  });

  it('reflects pushed interception state and decisions', async () => {
    const wrapper = mount(RequestInterceptPanel, { props: { captureRunning: true } });
    await flushPromises();

    listeners.wxapi_intercept?.(enabledState({
      pending: [],
      history: [{ id: 'i0', seq: 6, action: 'allow', note: '等待超时，自动放行', url: 'https://api.test/x', method: 'GET', at: 1 }],
    }));
    await flushPromises();

    expect(wrapper.get('[data-testid="intercept-empty"]').text()).toContain('等待 wx.request');
    expect(wrapper.get('[data-testid="intercept-history"]').text()).toContain('已放行');
    expect(wrapper.get('[data-testid="intercept-history"]').text()).toContain('等待超时');
  });

  it('reviews and rewrites a response status, header and data', async () => {
    const responsePending = {
      id: 'i2', seq: 8, appId: 'wx1', api: 'request', phase: 'response', isFail: false,
      url: 'https://api.test/response', method: 'GET', header: {}, data: {}, ts: 1, ageMs: 800,
      response: { statusCode: 200, header: { Server: 'test' }, data: { ok: true } },
    };
    call.mockImplementation((method: string) => {
      if (method === 'wxapi.interceptState') return Promise.resolve({ enabled: false, requests: true, responses: false, timeoutMs: 8000, polling: false, pending: [], history: [] });
      if (method === 'wxapi.interceptStart') {
        return Promise.resolve({ enabled: true, requests: false, responses: true, timeoutMs: 8000, polling: true, pending: [responsePending], history: [] });
      }
      if (method === 'wxapi.interceptResolve') return Promise.resolve({ ok: true });
      return Promise.resolve({ ok: true });
    });

    const wrapper = mount(RequestInterceptPanel, { props: { captureRunning: true } });
    await flushPromises();
    await wrapper.get('[data-testid="intercept-requests"]').setValue(false);
    await wrapper.get('[data-testid="intercept-responses"]').setValue(true);
    await wrapper.get('[data-testid="intercept-start"]').trigger('click');
    await flushPromises();

    expect(call).toHaveBeenCalledWith('wxapi.interceptStart', { timeoutMs: 8000, requests: false, responses: true });
    expect(wrapper.get('[data-testid="intercept-item-i2"]').text()).toContain('响应');
    expect((wrapper.get('[data-testid="intercept-edit-status"]').element as HTMLInputElement).value).toBe('200');

    await wrapper.get('[data-testid="intercept-edit-status"]').setValue('201');
    await wrapper.get('[data-testid="intercept-edit-header"]').setValue('{"X-Rewritten":"1"}');
    await wrapper.get('[data-testid="intercept-edit-data"]').setValue('{"changed":true}');
    await wrapper.get('[data-testid="intercept-modify"]').trigger('click');
    await flushPromises();

    expect(call).toHaveBeenCalledWith('wxapi.interceptResolve', {
      id: 'i2', action: 'modify', status: 201, header: { 'X-Rewritten': '1' }, data: { changed: true },
    });
  });
});
