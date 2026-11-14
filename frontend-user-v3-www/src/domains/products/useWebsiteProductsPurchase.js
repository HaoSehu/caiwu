import { shallowRef } from "vue";
import { useWebsiteProductConfigurator } from "./useWebsiteProductConfigurator";
import { useWebsiteProductCheckout } from "./useWebsiteProductCheckout";

export function useWebsiteProductsPurchase() {
  // 详情整对象替换，shallowRef 足够，避免对规格/周期/价格嵌套结构建深代理
  const productDetail = shallowRef(null);

  const configurator = useWebsiteProductConfigurator(productDetail);
  const checkout = useWebsiteProductCheckout({
    productDetail,
    configForm: configurator.configForm,
    pricingEntries: configurator.pricingEntries,
    buildConfigPayload: configurator.buildConfigPayload,
    initProductDefaults: configurator.initProductDefaults,
    resetConfigForm: configurator.resetConfigForm,
  });

  return {
    ...configurator,
    ...checkout,
  };
}
