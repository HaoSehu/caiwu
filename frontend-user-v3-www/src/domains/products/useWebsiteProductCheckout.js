import { computed, onBeforeUnmount, ref, watch } from "vue";
import { MessagePlugin } from "tdesign-vue-next/es/message/plugin";
// DialogPlugin 只在「移除优惠券」的二次确认里用，惰性加载避免把 dialog 整包并进
// 商品页的报价/库存/下单链路都集中在本模块（实测分片曾达 196 KB，超 180 KB 单分片门禁）。
import siteApi from "@/api/site";
import {
  resolvePurchaseRequirementList,
  resolvePurchaseRequirementSummary,
} from "@/utils/productPurchaseRequirements";
import {
  normalizeMoneyText,
  resolveProductDisplayName,
  toMoneyNumber,
} from "@/utils/websiteProductConfig";
import { buildConsoleUrl, isConsolePath, navigateToConsole } from "@/utils/consoleUrl";
import {
  buildIdempotencyKey,
  encodePendingWebsiteCheckout,
  savePendingWebsiteCheckout,
} from "@caiwu/shared/utils/websiteCheckout";
import {
  buildPendingCouponRedirectUrl,
  clearPendingWebsiteCoupon,
  getPendingWebsiteCouponId,
} from "@/utils/websiteCoupon";
import { createAbortController } from "@/utils/compat";

// 二次确认弹层的惰性加载器：全模块共享一个 promise（首次点「移除」才拉 chunk），
// 失败时由下面的 catch 清空，让下一次点击能重试，而不是永久缓存一个 rejected promise。
let dialogPluginLoader = null;

function reportConfirmUnavailable() {
  // MessagePlugin 已在文件头静态引入，可直接用来兜底提示，无需再动态加载。
  MessagePlugin.error("确认弹层加载失败，请刷新页面后重试");
}

export function useWebsiteProductCheckout({
  productDetail,
  configForm: _configForm,
  pricingEntries,
  buildConfigPayload,
  initProductDefaults,
  resetConfigForm,
}) {
  const configLoading = ref(false);
  const submitting = ref(false);
  const selectedCycle = ref("");
  const quantity = ref(1);
  const quoteResult = ref(null);
  const quoteLoading = ref(false);
  const quoteError = ref(false);
  const quoteToken = ref("");
  // 后端报价凭证的有效期（CheckoutSecurityService::QUOTE_TTL_SECONDS = 600 秒）。
  // 首页停留超过这个时间再点购买，token 已在服务端失效，跳过去只会被建单接口拒绝，
  // 而那时人已经在控制台、回不到官网重新询价 —— 所以在跳转前本地先拦一次。
  const quoteExpiresAt = ref("");
  const productStock = ref(null);
  const productStockLoading = ref(false);
  const productStockError = ref("");
  const selectedCouponId = ref(getPendingWebsiteCouponId());
  const productDetailCache = {};
  const productDetailPending = {};
  const PRODUCT_DETAIL_PREFETCH_CONCURRENCY = 1;
  // 单分类详情预取上限：仅预取列表前若干个（多在首屏视口附近），
  // 避免大分类（page_size=50）对全部商品逐个发请求
  const PRODUCT_DETAIL_PREFETCH_LIMIT = 4;

  let currentProductId = 0;
  let detailToken = 0;
  let stockToken = 0;
  let quoteTokenId = 0;
  let prefetchToken = 0;
  let quoteTimer = null;
  let detailAbortController = null;
  let stockAbortController = null;
  let quoteAbortController = null;
  let prefetchAbortController = null;
  let quoteWatchSuspendCount = 0;
  // 配置版本守卫：配置/周期/数量每变化一次递增；报价成功时记录发起时的版本。
  // canSubmit 要求当前配置版本与报价版本一致，杜绝「旧报价 token + 新配置」提交。
  let quoteVersion = 0;
  let quoteSnapshotVersion = -1;

  const selectedProduct = computed(() => productDetail.value);
  const selectedProductDisplayName = computed(() =>
    resolveProductDisplayName(selectedProduct.value),
  );
  const selectedPricingEntry = computed(
    () =>
      pricingEntries.value.find((item) => item.cycle === selectedCycle.value) ||
      null,
  );
  const cyclePrice = computed(
    () => selectedPricingEntry.value?.amount || "0.00",
  );
  const baseAmount = computed(
    () => quoteResult.value?.base_amount ?? cyclePrice.value,
  );
  const setupFee = computed(
    () =>
      quoteResult.value?.setup_fee ??
      productDetail.value?.setup_fee_display ??
      normalizeMoneyText(productDetail.value?.setup_fee || 0),
  );
  const quoteItems = computed(() => quoteResult.value?.items || []);
  const appliedCoupon = computed(() => quoteResult.value?.coupon || null);
  const memberDiscount = computed(
    () => quoteResult.value?.member_discount || null,
  );
  const memberDiscountAmount = computed(() =>
    Number(memberDiscount.value?.amount || 0),
  );
  const availableCoupons = computed(
    () => quoteResult.value?.available_coupons || [],
  );
  const totalPrice = computed(() => {
    if (quoteResult.value) {
      return quoteResult.value.total_amount || "0.00";
    }

    // 无报价时估算：开通费按一次性计（每单仅收一次），基础价按台数计。
    // amount 可能是千分位展示文本，必须经 toMoneyNumber 回读
    const amount = toMoneyNumber(selectedPricingEntry.value?.amount);
    const setup = toMoneyNumber(productDetail.value?.setup_fee);
    return (amount * quantity.value + setup).toFixed(2);
  });
  const selectedCycleLabel = computed(
    () => selectedPricingEntry.value?.label || "",
  );
  const resolvedStock = computed(() => {
    if (productStock.value !== null && productStock.value !== undefined) {
      return Number(productStock.value);
    }

    return null;
  });
  const stockClass = computed(() => {
    if (productStockLoading.value || productStockError.value) return "sync";
    const stock = resolvedStock.value;
    if (stock === null) return "sync";
    if (stock === -1 || stock > 10) return "ok";
    if (stock > 0) return "warn";
    return "empty";
  });
  const stockLabel = computed(() => {
    if (productStockLoading.value) return "库存同步中";
    if (productStockError.value) return "库存同步失败";
    const stock = resolvedStock.value;
    if (stock === null) return "库存同步中";
    if (stock === -1 || stock > 10) return "库存充足";
    if (stock > 0) return "库存紧张";
    return "暂无库存";
  });
  const stockHint = computed(() => {
    if (productStockLoading.value) return "正在同步实时库存，请稍候。";
    if (productStockError.value) return "实时库存同步失败，请稍后重试。";
    const stock = resolvedStock.value;
    if (stock === null) return "正在同步实时库存，请稍候。";
    if (stock === -1 || stock > 10) return "当前库存充足，可直接提交账单。";
    if (stock > 0) return `剩余 ${stock} 台，请尽快购买。`;
    return "当前库存不足，请联系客服。";
  });
  const canSubmit = computed(() => {
    const stock = resolvedStock.value;
    // 后端明确声明不可在线购买时直接阻断：模板未注册的品类不允许回落到默认页下单。
    const purchasable = selectedProduct.value?.purchase_available !== false;
    return (
      purchasable &&
      Boolean(
        selectedCycle.value && selectedProduct.value && quoteToken.value,
      ) &&
      // 报价必须对应当前配置（周期/数量/配置项），防抖窗口内旧报价不可提交
      quoteSnapshotVersion === quoteVersion &&
      !productStockLoading.value &&
      !productStockError.value &&
      stock !== null &&
      stock !== 0
    );
  });
  const purchaseRequirementList = computed(() =>
    resolvePurchaseRequirementList(selectedProduct.value),
  );
  const purchaseRequirementSummary = computed(() =>
    resolvePurchaseRequirementSummary(selectedProduct.value),
  );

  function resetQuoteState() {
    quoteResult.value = null;
    quoteToken.value = "";
    quoteExpiresAt.value = "";
    quoteSnapshotVersion = -1;
  }

  // 配置/周期/数量/优惠券变化：递增版本并立即使旧报价凭证失效，
  // 防抖窗口内旧 token 无法用于提交（canSubmit 依赖版本匹配）
  function invalidateQuoteState() {
    quoteVersion += 1;
    quoteResult.value = null;
    quoteToken.value = "";
    quoteExpiresAt.value = "";
  }

  function suspendQuoteWatch() {
    quoteWatchSuspendCount += 1;
  }

  function resumeQuoteWatch(triggerQuote = false) {
    quoteWatchSuspendCount = Math.max(quoteWatchSuspendCount - 1, 0);

    if (quoteWatchSuspendCount === 0 && triggerQuote) {
      fetchQuote();
    }
  }

  function applyQuoteResult(
    payload,
    requestVersion,
    nextCouponId = selectedCouponId.value,
  ) {
    quoteResult.value = payload || null;
    quoteToken.value = String(payload?.quote_token || "");
    quoteExpiresAt.value = String(payload?.quote_expires_at || "");
    selectedCouponId.value = Number(
      nextCouponId || payload?.user_coupon_id || 0,
    );
    // 报价结果只对发起时的配置版本有效；配置已变化时旧响应即使写回也无法通过 canSubmit
    quoteSnapshotVersion = requestVersion;
    quoteError.value = false;
  }

  function normalizeProductId(id) {
    const productId = Number(id || 0);
    return Number.isFinite(productId) && productId > 0 ? productId : 0;
  }

  function isCanceledError(error) {
    return error?.code === "ERR_CANCELED" || error?.name === "CanceledError";
  }

  function getCachedProductDetail(id) {
    return productDetailCache[normalizeProductId(id)] || null;
  }

  function cacheProductDetail(id, product) {
    const productId = normalizeProductId(id);
    if (productId > 0 && product) {
      productDetailCache[productId] = product;
    }
  }

  function fetchProductDetail(id, options = {}) {
    const productId = normalizeProductId(id);
    if (!productId) {
      return Promise.resolve(null);
    }

    const cached = getCachedProductDetail(productId);
    if (cached) {
      return Promise.resolve(cached);
    }

    if (productDetailPending[productId]) {
      return productDetailPending[productId];
    }

    const request = siteApi
      .product(
        productId,
        options.signal ? { signal: options.signal } : undefined,
      )
      .then((res) => {
        const product = res.data.product || null;
        cacheProductDetail(productId, product);
        return product;
      })
      .finally(() => {
        if (productDetailPending[productId] === request) {
          delete productDetailPending[productId];
        }
      });

    productDetailPending[productId] = request;
    return request;
  }

  function applyProductDetail(product) {
    productDetail.value = product;
    // 切换到新商品：配置从零开始，旧报价版本整体失效
    quoteVersion = 0;
    quoteSnapshotVersion = -1;
    // 切换商品后旧商品的报价失败态不再有意义，防抖窗口内不闪错误提示
    quoteError.value = false;
    suspendQuoteWatch();
    try {
      initProductDefaults({
        selectedCycleRef: selectedCycle,
        quantityRef: quantity,
        resetQuoteState,
      });
    } finally {
      resumeQuoteWatch(true);
    }
  }

  function resetSelection() {
    currentProductId = 0;
    detailAbortController?.abort();
    stockAbortController?.abort();
    quoteAbortController?.abort();
    productDetail.value = null;
    resetConfigForm();
    selectedCycle.value = "";
    quantity.value = 1;
    resetQuoteState();
    quoteError.value = false;
    productStock.value = null;
    productStockLoading.value = false;
    productStockError.value = "";
  }

  function buildOrderPayload() {
    const payload = {
      product_id: Number(selectedProduct.value?.id || 0),
      billing_cycle: selectedCycle.value,
      quantity: quantity.value,
      config: buildConfigPayload(),
      quote_token: quoteToken.value,
    };

    if (selectedCouponId.value > 0) {
      payload.user_coupon_id = selectedCouponId.value;
    }

    return payload;
  }

  function redirectToConsoleCheckout(orderPayload, idempotencyKey) {
    const pendingCheckout = {
      source: "website-products",
      savedAt: Date.now(),
      createdAt: Date.now(),
      idempotencyKey,
      orderPayload,
    };

    savePendingWebsiteCheckout(pendingCheckout);
    const checkoutPayload = encodePendingWebsiteCheckout(pendingCheckout);
    const checkoutPath = buildPendingCouponRedirectUrl(
      "/client/checkout-resume",
      orderPayload.user_coupon_id,
    );

    const checkoutQuery = checkoutPayload
      ? { checkout_payload: checkoutPayload }
      : {};

    // buildConsoleUrl 解析出控制台源站时返回绝对 URL，推断失败时退回「站内 /client/* 路径」。
    // 后者在官网只有 404（官网没有 /client/* 路由），所以仍是站内路径就报错不跳。
    // 注意 isConsolePath 对绝对 URL 必须返回 false——它此前先过 normalizeConsolePath，
    // 绝对 URL 会被那个防开放重定向的兜底回落成 "/client/dashboard"，导致守卫恒真：
    // 配好 VITE_CONSOLE_SITE_URL 的正常环境反而被拦下报「控制台地址未配置」。
    const targetUrl = buildConsoleUrl(checkoutPath, checkoutQuery);
    if (isConsolePath(targetUrl)) {
      MessagePlugin.error(
        "控制台地址未配置（VITE_CONSOLE_SITE_URL），暂时无法继续创建账单，请联系客服",
      );
      return;
    }

    // 先发起跳转再提示：navigateToConsole 内部同步执行 window.location.assign，
    // assign 之后的代码仍会执行，因此提示一定在跳转动作已提交后才出现。
    navigateToConsole(checkoutPath, checkoutQuery);
    MessagePlugin.success("正在进入控制台继续创建账单");
  }

  async function requestQuote(nextCouponId = selectedCouponId.value) {
    return siteApi.productQuote(
      selectedProduct.value.id,
      {
        billing_cycle: selectedCycle.value,
        config: buildConfigPayload(),
        quantity: quantity.value,
        user_coupon_id: Number(nextCouponId || 0) || undefined,
      },
      {
        signal: quoteAbortController?.signal,
      },
    );
  }

  function looksLikeCouponError(error) {
    const message = String(
      error?.response?.data?.message || error?.message || "",
    );
    return message.includes("优惠券") || message.includes("优惠码");
  }

  async function executeQuote(
    nextCouponId = selectedCouponId.value,
    options = {},
  ) {
    if (!selectedProduct.value || !selectedCycle.value) {
      resetQuoteState();
      return false;
    }

    const snapshot = options.rollbackOnError
      ? {
          quoteResult: quoteResult.value,
          quoteToken: quoteToken.value,
          selectedCouponId: selectedCouponId.value,
          quoteSnapshotVersion,
        }
      : null;

    const token = ++quoteTokenId;
    const requestVersion = quoteVersion;
    quoteAbortController?.abort();
    quoteAbortController = createAbortController();
    quoteLoading.value = true;

    try {
      const res = await requestQuote(nextCouponId);
      if (
        token !== quoteTokenId ||
        currentProductId !== Number(selectedProduct.value?.id || 0)
      ) {
        return false;
      }

      applyQuoteResult(res.data || null, requestVersion, nextCouponId);
      return true;
    } catch (error) {
      if (error?.code === "ERR_CANCELED" || error?.name === "CanceledError") {
        return false;
      }

      if (snapshot) {
        quoteResult.value = snapshot.quoteResult;
        quoteToken.value = snapshot.quoteToken;
        selectedCouponId.value = snapshot.selectedCouponId;
        quoteSnapshotVersion = snapshot.quoteSnapshotVersion;
        return false;
      }

      if (
        Number(nextCouponId || 0) > 0 &&
        options.fallbackInvalidCoupon &&
        looksLikeCouponError(error)
      ) {
        selectedCouponId.value = 0;
        clearPendingWebsiteCoupon();

        try {
          const fallbackRes = await requestQuote(0);
          // 与主路径一致：回退报价同样校验是否已被更新的请求/商品取代
          if (
            token !== quoteTokenId ||
            currentProductId !== Number(selectedProduct.value?.id || 0)
          ) {
            return false;
          }
          applyQuoteResult(fallbackRes.data || null, requestVersion, 0);
          return false;
        } catch {
          if (token !== quoteTokenId) {
            return false;
          }
          resetQuoteState();
          quoteError.value = true;
          return false;
        }
      }

      if (token !== quoteTokenId) {
        return false;
      }
      resetQuoteState();
      quoteError.value = true;
      return false;
    } finally {
      if (token === quoteTokenId) {
        quoteLoading.value = false;
      }
    }
  }

  function handleCouponChange(value) {
    if (!selectedProduct.value || !selectedCycle.value) {
      selectedCouponId.value = Number(value || 0);
      return;
    }

    selectedCouponId.value = Number(value || 0);
    invalidateQuoteState();
    fetchQuote();
  }

  async function clearCoupon() {
    selectedCouponId.value = 0;
    clearPendingWebsiteCoupon();
    await executeQuote(0, { fallbackInvalidCoupon: false });
  }

  // 移除优惠券是「不可撤销 + 会立刻改变价格」的破坏性操作，误点后既找不回券也看不到价格变化原因，
  // 因此统一加二次确认。返回 true 表示确实移除了，调用方可据此决定是否收起移动抽屉。
  async function confirmClearCoupon() {
    if (!selectedCouponId.value) {
      return false;
    }

    // 惰性加载本身也可能失败（部署后旧 hash 失效、弱网中断）。旧实现外面有 try/catch，
    // 失败时静默返回 false；迁移后若不加兜底，这里会抛未捕获 rejection，用户点「移除」
    // 将没有任何反馈。用 ??= 缓存 promise：成功后复用，失败时清空以便下次重试。
    dialogPluginLoader ||= import("tdesign-vue-next/es/dialog/plugin").catch(
      (error) => {
        dialogPluginLoader = null;
        throw error;
      },
    );
    let DialogPlugin;
    try {
      ({ DialogPlugin } = await dialogPluginLoader);
    } catch {
      reportConfirmUnavailable();
      return false;
    }

    const confirmed = await new Promise((resolve) => {
      // 三个回调需要去重：TDesign 点「取消」时会先触发 onCancel，随后 emitCloseEvent
      // 再触发 onClose（es/dialog/dialog.mjs 的 cancelBtnAction），不去重会对同一个
      // 弹层调用两次 destroy()，多排一个空转的 300ms 销毁定时器。
      let settled = false;
      let dialog = null;
      const close = (result) => {
        if (settled) return;
        settled = true;
        dialog?.destroy();
        resolve(result);
      };
      dialog = DialogPlugin.confirm({
        header: "移除优惠券",
        body: "移除后优惠券将不再生效，费用会按原价重新计算。确定移除吗？",
        theme: "warning",
        confirmBtn: { content: "移除", theme: "danger" },
        cancelBtn: "取消",
        onConfirm: () => close(true),
        onCancel: () => close(false),
        onClose: () => close(false),
      });
    });
    if (!confirmed) {
      // 用户取消或关闭弹层：保持当前优惠券不变
      return false;
    }

    await clearCoupon();
    return true;
  }

  function fetchQuote() {
    if (quoteWatchSuspendCount > 0) {
      return;
    }

    clearTimeout(quoteTimer);
    // 防抖 400ms：连续切系统/版本时会并成一次询价，避免把询价接口打到限流阈值
    quoteTimer = setTimeout(() => {
      executeQuote(selectedCouponId.value, { fallbackInvalidCoupon: true });
    }, 400);
  }

  // 报价失败后的用户重试入口：清错误态并按当前配置重新询价
  function retryQuote() {
    quoteError.value = false;
    void executeQuote(selectedCouponId.value, { fallbackInvalidCoupon: true });
  }

  // 后端未下发 quote_expires_at（或格式异常）时视为「不判定」，避免误拦正常提交。
  function isQuoteExpired() {
    const raw = quoteExpiresAt.value;
    if (!raw) return false;

    const expiresAt = Date.parse(raw);
    if (!Number.isFinite(expiresAt)) return false;

    return expiresAt <= Date.now();
  }

  async function submitOrder() {
    if (productStockLoading.value) {
      MessagePlugin.warning("库存同步中，请稍候");
      return;
    }

    if (productStockError.value) {
      MessagePlugin.warning("库存同步失败，请稍后重试");
      return;
    }

    if (resolvedStock.value === 0) {
      MessagePlugin.warning("当前库存不足，暂时无法购买");
      return;
    }

    // 报价在途或防抖窗口内（配置已变、旧 token 已失效）：禁止提交，防止旧报价凭证配新配置
    if (quoteLoading.value || quoteSnapshotVersion !== quoteVersion) {
      MessagePlugin.warning("价格计算中，请稍候");
      return;
    }

    if (!quoteToken.value) {
      MessagePlugin.warning("报价凭证已失效，请稍后重试");
      return;
    }

    // 报价凭证有效期只有 10 分钟（后端 CheckoutSecurityService::QUOTE_TTL_SECONDS）。
    // 首页/列表页停留久了再点购买，token 早已失效：跳转本身会成功（只是个 URL），
    // 但控制台建单必被拒，而那时用户已经离开官网、无法重新询价。所以这里就地拦截并自动重算。
    if (isQuoteExpired()) {
      MessagePlugin.warning("报价已超时，正在重新计算价格，请稍候再提交");
      void executeQuote(selectedCouponId.value, { fallbackInvalidCoupon: true });
      return;
    }

    if (!canSubmit.value) {
      MessagePlugin.warning("请选择计费周期");
      return;
    }

    submitting.value = true;

    try {
      const orderPayload = buildOrderPayload();
      const idempotencyKey = buildIdempotencyKey("website-order");

      redirectToConsoleCheckout(orderPayload, idempotencyKey);
    } catch (error) {
      MessagePlugin.error(
        error?.response?.data?.message || "跳转控制台失败，请重试",
      );
    } finally {
      submitting.value = false;
    }
  }

  async function loadProductDetail(id) {
    const productId = normalizeProductId(id);
    if (!productId) {
      return false;
    }

    const token = ++detailToken;
    const cached = getCachedProductDetail(productId);
    if (cached) {
      if (token !== detailToken || currentProductId !== productId) {
        return false;
      }

      applyProductDetail(cached);
      return true;
    }

    detailAbortController?.abort();
    detailAbortController = createAbortController();
    configLoading.value = true;
    try {
      let product = await fetchProductDetail(productId, {
        signal: detailAbortController.signal,
      }).catch(async (error) => {
        if (isCanceledError(error) && token === detailToken && currentProductId === productId) {
          detailAbortController = createAbortController();
          return fetchProductDetail(productId, {
            signal: detailAbortController.signal,
          });
        }
        throw error;
      });
      if (token !== detailToken || currentProductId !== productId) {
        return false;
      }

      if (product) {
        applyProductDetail(product);
        return true;
      }

      productDetail.value = null;
      resetConfigForm();
      selectedCycle.value = "";
      quantity.value = 1;
      resetQuoteState();
      return false;
    } catch (error) {
      if (isCanceledError(error)) {
        return false;
      }

      if (token === detailToken && currentProductId === productId) {
        productDetail.value = null;
        resetConfigForm();
        selectedCycle.value = "";
        quantity.value = 1;
        resetQuoteState();
      }

      return false;
    } finally {
      if (token === detailToken && currentProductId === productId) {
        configLoading.value = false;
      }
    }
  }

  function loadSelectedProduct(id, options = {}) {
    currentProductId = normalizeProductId(id);

    if (options.refreshStockOnly && productDetail.value) {
      refreshProductStock(currentProductId);
      return;
    }

    const cached = getCachedProductDetail(currentProductId);
    detailAbortController?.abort();
    stockAbortController?.abort();
    quoteAbortController?.abort();
    // 用户已选中商品，中止对该分类其余商品的详情预取，避免与当前商品的请求争抢连接
    cancelProductDetailPrefetch();
    if (!cached) {
      productDetail.value = null;
      resetConfigForm();
      selectedCycle.value = "";
      quantity.value = 1;
    }
    resetQuoteState();
    quoteError.value = false;
    productStock.value = null;
    productStockLoading.value = false;
    productStockError.value = "";

    // 详情与实时库存无数据依赖，并行发起省一个关键路径 RTT
    const productId = currentProductId;
    void loadProductDetail(productId);
    void refreshProductStock(productId);
  }

  function cancelProductDetailPrefetch() {
    prefetchToken += 1;
    prefetchAbortController?.abort();
    prefetchAbortController = null;
  }

  function prefetchProductDetails(products = []) {
    cancelProductDetailPrefetch();

    const ids = Array.from(
      new Set(
        (Array.isArray(products) ? products : [])
          .map((product) => normalizeProductId(product?.id || product))
          .filter(
            (id) =>
              id > 0 &&
              id !== currentProductId &&
              !getCachedProductDetail(id) &&
              !productDetailPending[id],
          ),
      ),
    ).slice(0, PRODUCT_DETAIL_PREFETCH_LIMIT);

    if (!ids.length) {
      return;
    }

    const token = ++prefetchToken;
    prefetchAbortController = createAbortController();
    let cursor = 0;

    const runWorker = async () => {
      while (token === prefetchToken && cursor < ids.length) {
        const productId = ids[cursor];
        cursor += 1;

        try {
          await fetchProductDetail(productId, {
            signal: prefetchAbortController?.signal,
          });
        } catch (error) {
          if (isCanceledError(error)) {
            return;
          }
        }
      }
    };

    const workerCount = Math.min(
      PRODUCT_DETAIL_PREFETCH_CONCURRENCY,
      ids.length,
    );
    for (let index = 0; index < workerCount; index += 1) {
      void runWorker();
    }
  }

  async function refreshProductStock(id) {
    const productId = normalizeProductId(id);
    if (!productId) {
      return;
    }

    const token = ++stockToken;
    stockAbortController?.abort();
    stockAbortController = createAbortController();
    productStockLoading.value = true;
    productStockError.value = "";
    productStock.value = null;

    try {
      const res = await siteApi.productStock(productId, {
        signal: stockAbortController.signal,
      });
      if (token !== stockToken || currentProductId !== productId) {
        return;
      }

      productStock.value = Number(res.data?.stock ?? 0);
    } catch (error) {
      if (isCanceledError(error)) {
        return;
      }

      if (token !== stockToken || currentProductId !== productId) {
        return;
      }

      productStockError.value =
        error?.response?.data?.message || "库存同步失败";
    } finally {
      if (token === stockToken && currentProductId === productId) {
        productStockLoading.value = false;
      }
    }
  }

  // 供「页面自行加载商品详情」的场景注入已获取的商品，
  // 复用同一套默认配置初始化、报价触发与竞态守卫；同时中止上一个商品的在途请求。
  function applyLoadedProduct(product) {
    const productId = normalizeProductId(product?.id);
    if (!productId || !product) {
      return false;
    }

    currentProductId = productId;
    detailAbortController?.abort();
    stockAbortController?.abort();
    quoteAbortController?.abort();
    cancelProductDetailPrefetch();
    productStock.value = null;
    productStockLoading.value = false;
    productStockError.value = "";
    applyProductDetail(product);
    refreshProductStock(productId);
    return true;
  }

  // 用序列化键替代 deep watch，避免每次 configForm 深层遍历
  const quoteTrigger = computed(() => {
    const payload = buildConfigPayload();
    return `${selectedCycle.value}|${quantity.value}|${JSON.stringify(payload)}`;
  });
  watch(
    quoteTrigger,
    () => {
      // 配置变化立即失效旧报价凭证，防抖窗口内提交会被 canSubmit 拦截
      invalidateQuoteState();
      fetchQuote();
    },
    { flush: "post" },
  );
  onBeforeUnmount(() => {
    clearTimeout(quoteTimer);
    detailAbortController?.abort();
    stockAbortController?.abort();
    quoteAbortController?.abort();
    cancelProductDetailPrefetch();
    clearPendingWebsiteCoupon();
  });

  return {
    configLoading,
    submitting,
    selectedProduct,
    selectedCycle,
    quantity,
    quoteLoading,
    quoteError,
    retryQuote,
    // 供页面层判断「首屏报价已完成」：报价 token 非空代表关键路径（详情→库存→报价）
    // 已跑完，此时再发非关键的预取请求不会抢带宽。
    quoteToken,
    productStockLoading,
    productStockError,
    selectedProductDisplayName,
    baseAmount,
    setupFee,
    quoteItems,
    appliedCoupon,
    memberDiscount,
    memberDiscountAmount,
    availableCoupons,
    totalPrice,
    selectedCycleLabel,
    resolvedStock,
    stockClass,
    stockLabel,
    stockHint,
    selectedCouponId,
    canSubmit,
    purchaseRequirementList,
    purchaseRequirementSummary,
    handleCouponChange,
    confirmClearCoupon,
    handleSubmit: submitOrder,
    loadSelectedProduct,
    applyLoadedProduct,
    prefetchProductDetails,
    resetSelection,
  };
}
