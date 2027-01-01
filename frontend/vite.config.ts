import { defineConfig } from 'vite'
import react from '@vitejs/plugin-react'
import tailwindcss from '@tailwindcss/vite'
import path from 'path'

export default defineConfig({
  plugins: [react(), tailwindcss()],
  resolve: {
    alias: {
      '@': path.resolve(__dirname, './src'),
    },
  },
  server: {
    port: 5173,
    proxy: {
      '/api': {
        target: 'http://localhost:8082',
        // Keep the Host header: Alice checks Origin against it.
        changeOrigin: false,
      },
      '/ws': {
        target: 'ws://localhost:8082',
        ws: true,
      },
      '/metrics': {
        target: 'http://localhost:8082',
        // Keep the Host header: Alice checks Origin against it.
        changeOrigin: false,
      },
    },
  },
  build: {
    outDir: '../web',
    emptyOutDir: true,
    sourcemap: false,
  },
})
