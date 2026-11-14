/// <reference types="vite/client" />

declare module '*.vue' {
  import type { DefineComponent } from 'vue';
  // Vue 官方 SFC 类型垫片：这里的 {} 与 any 是 DefineComponent 的必填泛型位置，
  // 不能换成 object/unknown（会导致所有 .vue 导入失去 props 推断）。
  // 新版 typescript-eslint 已把 ban-types 并入 no-empty-object-type，故按新名豁免。
  // eslint-disable-next-line ts/no-empty-object-type
  const component: DefineComponent<{}, {}, any>;
  export default component;
}
interface ImportMetaEnv {
  readonly VITE_API_BASE_URL: string;
}
