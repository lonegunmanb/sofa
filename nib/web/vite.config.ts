import vue from '@vitejs/plugin-vue'
import { defineConfig } from 'vitest/config'

const target = 'http://127.0.0.1:8080'

export default defineConfig({
  plugins: [vue()],
  server: { proxy: { '/api': { target, ws: true }, '/healthz': { target } } },
  build: { outDir: 'dist', emptyOutDir: true },
  test: {
    css: true,
    environment: 'jsdom',
    environmentOptions: { jsdom: { url: `${target}/` } },
    setupFiles: ['./src/__tests__/setup.ts'],
    globals: true,
  },
})
