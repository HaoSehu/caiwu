import 'nprogress/nprogress.css';

import { toUserMessage } from '@caiwu/shared/runtime/http/userMessage';
import NProgress from 'nprogress';
import { MessagePlugin } from 'tdesign-vue-next/es/message/plugin';

import { getClientToken } from '@/app/runtime/session';
import { isUnauthorized } from '@/domains/auth/passwordLogin';
import router from '@/router';
import { getPermissionStore, useSiteBrandingStore, useUserStore } from '@/store';
import { CLIENT_LOGIN_PATH, resolveLoginRedirectPath } from '@/utils/loginRedirect';

const DYNAMIC_IMPORT_RELOAD_KEY = 'client-router-dynamic-import-reload';
const dynamicImportErrorPattern = /Failed to fetch dynamically imported module|Importing a module script failed/i;

NProgress.configure({ showSpinner: false });

function resolvePageTitle(raw: unknown) {
  return typeof raw === 'string' ? raw : '';
}

router.beforeEach(async (to, _from, next) => {
  NProgress.start();

  const siteBranding = useSiteBrandingStore();
  siteBranding.applyPageTitle(resolvePageTitle(to.meta.title));
  void siteBranding.fetchSiteConfig();

  const permissionStore = getPermissionStore();
  await permissionStore.initRoutes();

  const token = getClientToken();
  const allowGuestWithToken = to.name === 'ClientLoginAs';

  if (to.meta.guest) {
    if (token && !allowGuestWithToken) {
      next(resolveLoginRedirectPath(to.query.redirect));
      return;
    }
    next();
    return;
  }

  if (to.meta.requireAuth) {
    if (!token) {
      useUserStore().clearLocalSession();
      next({
        path: CLIENT_LOGIN_PATH,
        query: { redirect: to.fullPath },
      });
      return;
    }

    const userStore = useUserStore();
    userStore.syncTokenFromSession();

    if (!userStore.profileHydrated) {
      try {
        await userStore.ensureUserInfo();
      } catch (error) {
        const current = getClientToken();
        if (!current || (current === token && isUnauthorized(error))) {
          userStore.clearLocalSession();
          next({ path: CLIENT_LOGIN_PATH, query: { redirect: to.fullPath } });
          return;
        }
        if (current === token) MessagePlugin.warning('账户资料暂时无法读取，请稍后重试');
      }
    }
  }

  next();
});

router.afterEach((to) => {
  if (typeof window !== 'undefined' && window.sessionStorage.getItem(DYNAMIC_IMPORT_RELOAD_KEY) === to.fullPath) {
    window.sessionStorage.removeItem(DYNAMIC_IMPORT_RELOAD_KEY);
  }
  NProgress.done();
});

router.onError((error, to) => {
  if (typeof window === 'undefined') {
    return;
  }

  if (!dynamicImportErrorPattern.test(String(error?.message || ''))) {
    const rawMessage = error instanceof Error ? error.message : '';
    MessagePlugin.error(toUserMessage(rawMessage, '页面加载失败，请稍后重试'));
    return;
  }

  const targetPath =
    typeof to?.fullPath === 'string'
      ? to.fullPath
      : `${window.location.pathname}${window.location.search}${window.location.hash}`;

  if (window.sessionStorage.getItem(DYNAMIC_IMPORT_RELOAD_KEY) === targetPath) {
    window.sessionStorage.removeItem(DYNAMIC_IMPORT_RELOAD_KEY);
    return;
  }

  window.sessionStorage.setItem(DYNAMIC_IMPORT_RELOAD_KEY, targetPath);
  window.location.assign(targetPath);
});
