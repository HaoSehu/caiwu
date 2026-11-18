import { defineConfig } from 'vite'
import react from '@vitejs/plugin-react'
import { fileURLToPath, URL } from 'node:url'

export default defineConfig({
  plugins: [react()],
  resolve: {
    alias: {
      '@': fileURLToPath(new URL('./src', import.meta.url)),
    },
  },
  server: {
    // 用户中心与管理端常同时启动，端口错开避免互相占用
    port: 5174,
    // Playwright/CI 连 127.0.0.1；Vite 默认只绑 localhost(::1)
    host: '127.0.0.1',
    // 开发期代理到 Go 后端；生产由 Nginx 反代
    proxy: {
      '/api': {
        target: process.env.VITE_API_ORIGIN ?? 'http://127.0.0.1:8080',
        changeOrigin: true,
      },
    },
  },
  build: {
    // 体积门禁：超过 2MB 时构建设警（执行卡 §五）
    chunkSizeWarningLimit: 2048,
    sourcemap: true,
  },
})
