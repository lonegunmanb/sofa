function createMemoryStorage(): Storage {
  const values = new Map<string, string>()
  return {
    get length() {
      return values.size
    },
    clear() {
      values.clear()
    },
    getItem(key: string) {
      return values.get(String(key)) ?? null
    },
    key(index: number) {
      return Array.from(values.keys())[index] ?? null
    },
    removeItem(key: string) {
      values.delete(String(key))
    },
    setItem(key: string, value: string) {
      values.set(String(key), String(value))
    }
  }
}

const localStorageShim = createMemoryStorage()
const descriptor = {
  configurable: true,
  enumerable: true,
  value: localStorageShim,
  writable: true
}

Object.defineProperty(globalThis, 'localStorage', descriptor)
if (typeof window !== 'undefined' && (window as unknown) !== globalThis) {
  Object.defineProperty(window, 'localStorage', descriptor)
}

export {}
