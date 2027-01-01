import { defineConfig } from 'vitest/config'
import vue from '@vitejs/plugin-vue'

const outDir = process.env.WEBUI_OUT_DIR || '../internal/webui/dist'

export default defineConfig({
  plugins: [vue()],
  server: {
    proxy: {
      '/api': {
        target: 'http://127.0.0.1:8080',
        ws: true
      },
      '/healthz': 'http://127.0.0.1:8080'
    }
  },
  build: {
    outDir,
    emptyOutDir: true,
    // CodeMirror + the HCL grammar are only needed once a diverge modal opens, so they live in
    // their own lazily-fetched chunk instead of the initial dashboard bundle.
    chunkSizeWarningLimit: 900,
    rollupOptions: {
      output: {
        manualChunks(id: string) {
          if (
            id.includes('/node_modules/codemirror/') ||
            id.includes('/node_modules/@codemirror/') ||
            id.includes('/node_modules/@lezer/') ||
            id.includes('/node_modules/codemirror-lang-hcl/') ||
            id.includes('/node_modules/style-mod/') ||
            id.includes('/node_modules/w3c-keyname/') ||
            id.includes('/node_modules/crelt/')
          ) {
            return 'hcl-editor'
          }
          return undefined
        }
      }
    }
  },
  test: {
    environment: 'jsdom',
    environmentOptions: {
      jsdom: {
        url: 'http://127.0.0.1:8080/'
      }
    },
    setupFiles: ['./src/test/setup.ts', './src/__tests__/setup.ts'],
    // SFC styles are injected so tests can assert the real responsive contract (100vw/100dvh,
    // overflow-x) instead of inferring it from which branch rendered.
    css: true,
    globals: true
  }
})
