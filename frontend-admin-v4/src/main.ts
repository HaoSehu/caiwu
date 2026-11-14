/* eslint-disable simple-import-sort/imports */
import { createApp } from 'vue';

import App from './App.vue';
import { setupGlobalErrorHandling } from './app/runtime/errorHandling';
import { initAdminRuntimeConnectionHints } from './app/runtime/network';
import { initAdminSessionActivityTracking } from './app/runtime/session';
import router from './router';
import { store } from './store';
import i18n from './locales';

// Arco 组件按需引入（见 vite.config.ts 的 ArcoResolver）：
// 模板里的 <a-xxx> 解析到 @arco-design/web-vue/es/<组件>，sideEffect 自动带入该组件样式。
// 不再全量 app.use(ArcoVue)，也不经过包入口 barrel（barrel 会拉起全部组件入口，
// 其样式 sideEffects 不可摇除，导致 CSS 全量进包）。
// 因此这里只需补一份基础变量与基础类。
import '@arco-design/web-vue/es/style/index.css';
// 函数式反馈（Message / Notification）不走模板解析，ArcoResolver 不会为它们带样式；
// 不显式引入时全站 toast 是无样式的裸文本（实测 dist 中 arco-message 规则数为 0）。
import '@arco-design/web-vue/es/message/style/css.js';
import '@arco-design/web-vue/es/notification/style/css.js';
// 管理端主题令牌与基础样式入口（不再引入仓库根 theme.css，改用 Arco 标准令牌）
import '@/style/index.less';
import './permission';

const app = createApp(App);

initAdminSessionActivityTracking();
// 接口域与站点跨域（VITE_API_BASE_URL），启动即预热 dns-prefetch / preconnect（审查条目 D6）
initAdminRuntimeConnectionHints({ apiBaseUrl: import.meta.env.VITE_API_BASE_URL });
setupGlobalErrorHandling(app);

app.use(store);
app.use(router);
app.use(i18n);

app.mount('#app');
