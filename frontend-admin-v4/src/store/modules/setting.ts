import { defineStore } from 'pinia';

import STYLE_CONFIG from '@/config/style';
import { store } from '@/store';
import type { ModeType } from '@/types/interface';

const state: Record<string, any> = {
  ...STYLE_CONFIG,
  showSettingPanel: false,
  isMobileSidebarVisible: false,
};

export type TState = typeof state;
export type TStateKey = keyof typeof state;

// 管理端迁 Arco 后不再做品牌色阶生成（原 tvision-color 逻辑）：
// 主题色取 Arco 的 --primary-* 变量，需要改品牌色时改 Arco 的 CSS 变量，而不是运行时插入 stylesheet。
export const useSettingStore = defineStore('setting', {
  state: () => state,
  getters: {
    showSidebar: (state) => state.layout !== 'top',
    showSidebarLogo: (state) => state.layout === 'side',
    showHeaderLogo: (state) => state.layout !== 'side' && !state.hideHeaderLogo,
    // docs/DESIGN.md §2：系统仅提供浅色（Light）模式，暂时不提供暗黑主题。
    displayMode: (): ModeType => 'light',
    displaySideMode: (state): ModeType => {
      return state.sideMode as ModeType;
    },
  },
  actions: {
    async changeMode() {
      // 仅浅色：Arco 的暗色由 body[arco-theme='dark'] 驱动，这里显式移除，避免残留属性。
      document.body.removeAttribute('arco-theme');
    },
    async changeSideMode(mode: ModeType) {
      // sideMode 是侧边菜单配色（深/浅），不是暗色主题，docs/DESIGN.md §2 不约束此项
      document.documentElement.setAttribute('side-mode', mode === 'dark' ? 'dark' : '');
    },
    updateConfig(payload: Partial<TState>) {
      for (const key in payload) {
        if (payload[key as TStateKey] !== undefined) {
          this[key as TStateKey] = payload[key as TStateKey];
        }
        if (key === 'mode') {
          this.changeMode();
        }
        if (key === 'sideMode') {
          this.changeSideMode(payload[key] as ModeType);
        }
      }
    },
  },
  persist: {
    pick: [...Object.keys(STYLE_CONFIG), 'isMobileSidebarVisible'],
  },
});

export function getSettingStore() {
  return useSettingStore(store);
}
