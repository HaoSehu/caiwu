import { resolve } from 'node:path';

import vue from '@vitejs/plugin-vue';
import vueJsx from '@vitejs/plugin-vue-jsx';
import { ArcoResolver } from 'unplugin-vue-components/resolvers';
import Components from 'unplugin-vue-components/vite';
import { defineConfig, loadEnv } from 'vite';
import svgLoader from 'vite-svg-loader';

const CWD = process.cwd();

export default defineConfig(({ mode }) => {
  const env = loadEnv(mode, CWD, '');
  const assetBase = env.VITE_BASE_URL || '/';

  return {
    base: assetBase,
    plugins: [
      vue(),
      vueJsx(),
      // Arco 组件按需解析并自动带样式。
      // 图标由页面显式 import（@arco-design/web-vue/es/icon），不开 resolveIcons，
      // 避免模板里任何 <xxx-icon> 都被接管后与显式 import 冲突。
      Components({
        dts: false,
        resolvers: [ArcoResolver({ sideEffect: true })],
      }),
      svgLoader(),
    ],
    resolve: {
      alias: {
        '@': resolve(CWD, 'src'),
        assets: resolve(CWD, 'src/assets'),
        // tsconfig 已声明 @caiwu/shared/* → ../shared/*，vite 侧必须同步，
        // 否则 build 时 Rollup 解析不到 TS 源（dev 走 esbuild 预构建看不出来）。
        '@caiwu/shared': resolve(CWD, '../shared'),
      },
      extensions: ['.ts', '.tsx', '.vue', '.js', '.json'],
    },
    css: {
      preprocessorOptions: {
        less: {
          javascriptEnabled: true,
          // 页面与壳层的 scoped less 直接消费 @starter-prefix / @anim-* / @z-index-* 等变量，
          // 需全局注入（与 v3 的约定一致）。
          additionalData: `@import (reference) "${resolve(CWD, 'src/style/variables.less')}";`,
        },
      },
    },
    server: {
      port: 5199,
      strictPort: true,
      // 开发期同源代理：浏览器只跟 dev server 打交道，跨域限制与后端 CORS 白名单都绕开了。
      // 生产由 Nginx 反代同域，无需改后端配置。
      proxy: {
        '/api': {
          target: env.VITE_API_PROXY_TARGET || 'http://127.0.0.1:8000',
          changeOrigin: true,
        },
      },
    },
    // preview 供 e2e 使用：必须监听 127.0.0.1（默认只听 [::1]），
    // 否则 playwright 的 baseURL http://127.0.0.1:4173 会 ERR_CONNECTION_REFUSED。
    preview: {
      host: '127.0.0.1',
      port: 4173,
      strictPort: true,
    },
    build: {
      chunkSizeWarningLimit: 1200,
      rollupOptions: {
        output: {
          manualChunks: {
            'vendor-vue': ['vue', 'vue-router', 'pinia', '@vueuse/core'],
            'vendor-i18n': ['vue-i18n'],
            'vendor-arco': ['@arco-design/web-vue'],
          },
        },
      },
    },
  };
});
