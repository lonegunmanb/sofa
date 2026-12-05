function createMemoryStorage(): Storage {
  const store = new Map<string, string>()
  return {
    get length() {
      return store.size
    },
    clear() {
      store.clear()
    },
    getItem(key: string) {
      return store.has(key) ? store.get(key)! : null
    },
    key(index: number) {
      return Array.from(store.keys())[index] ?? null
    },
    removeItem(key: string) {
      store.delete(key)
    },
    setItem(key: string, value: string) {
      store.set(String(key), String(value))
    }
  }
}

if (typeof window !== 'undefined') {
  if (!window.localStorage) {
    Object.defineProperty(window, 'localStorage', {
      value: createMemoryStorage(),
      configurable: true
    })
  }
  if (!window.sessionStorage) {
    Object.defineProperty(window, 'sessionStorage', {
      value: createMemoryStorage(),
      configurable: true
    })
  }
}

// --- CodeMirror 6 jsdom polyfills ---------------------------------------------------------
// CodeMirror measures ranges to place the caret and scroll into view. jsdom implements neither
// method, so tests would throw on mount. These are polyfills only; the editor stays real.

function emptyRect(): DOMRect {
  return {
    x: 0,
    y: 0,
    top: 0,
    left: 0,
    right: 0,
    bottom: 0,
    width: 0,
    height: 0,
    toJSON: () => ({})
  } as DOMRect
}

if (typeof Range !== 'undefined') {
  const proto = Range.prototype as Range & {
    getClientRects?: () => DOMRectList
    getBoundingClientRect?: () => DOMRect
  }
  if (!proto.getClientRects) {
    proto.getClientRects = () => [] as unknown as DOMRectList
  }
  if (!proto.getBoundingClientRect) {
    proto.getBoundingClientRect = () => emptyRect()
  }
}

if (typeof Element !== 'undefined') {
  const proto = Element.prototype as Element & { getClientRects?: () => DOMRectList }
  if (!proto.getClientRects) {
    proto.getClientRects = () => [] as unknown as DOMRectList
  }
}

if (typeof document !== 'undefined' && !document.elementFromPoint) {
  document.elementFromPoint = () => null
}

if (typeof globalThis.ResizeObserver === 'undefined') {
  class ResizeObserverStub {
    observe(): void {}
    unobserve(): void {}
    disconnect(): void {}
  }
  ;(globalThis as unknown as { ResizeObserver: unknown }).ResizeObserver = ResizeObserverStub
}
