// Node 25/26 在未指定 --localstorage-file 时将 globalThis.localStorage 定义为 undefined，
// 导致 Vitest 在 jsdom 环境下无法把 window.localStorage 绑定到全局标识符。
function createMemoryStorage(): Storage {
  const store = new Map<string, string>();
  return {
    get length() {
      return store.size;
    },
    clear() {
      store.clear();
    },
    getItem(key: string) {
      return store.get(String(key)) ?? null;
    },
    key(index: number) {
      return Array.from(store.keys())[index] ?? null;
    },
    removeItem(key: string) {
      store.delete(String(key));
    },
    setItem(key: string, value: string) {
      store.set(String(key), String(value));
    },
  };
}

function ensureStorage(name: 'localStorage' | 'sessionStorage') {
  const current = Reflect.get(globalThis, name) as Storage | undefined;
  if (current && typeof current.getItem === 'function') return;

  let candidate: Storage | undefined;
  if (typeof window !== 'undefined') {
    try {
      const winStorage = window[name];
      if (winStorage && typeof winStorage.getItem === 'function') {
        candidate = winStorage;
      }
    } catch {
      // jsdom opaque origin fallback
    }
  }
  const storage = candidate ?? createMemoryStorage();
  Object.defineProperty(globalThis, name, {
    value: storage,
    configurable: true,
    writable: true,
  });
  if (typeof window !== 'undefined' && window !== globalThis) {
    Object.defineProperty(window, name, {
      value: storage,
      configurable: true,
      writable: true,
    });
  }
}

ensureStorage('localStorage');
ensureStorage('sessionStorage');
