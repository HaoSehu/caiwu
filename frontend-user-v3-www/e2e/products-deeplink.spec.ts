import { test, expect } from "@playwright/test";

// 回归：从导航「云电脑 → 西安」进入商品页时，
// 目录必须加载该类型自己的地区与商品，不能落进「当前分类暂无商品」的假空态。
// 背景：purchase-context 默认只返回首个类型（云服务器）的 root_groups，
// 前端曾把按目标类型过滤后的空数组写入类型缓存，导致深链页永不请求 product-groups。

const TYPES = [
  {
    id: 1,
    value: "vps",
    label: "云服务器",
    product_type: "cloud_server",
    first_product_group_id: 52,
    first_product_group_code: "vps",
    first_product_group_name: "云服务器",
    group_count: 1,
    product_count: 8,
  },
  {
    id: 4,
    value: "domain",
    label: "云电脑",
    product_type: "cloud_desktop",
    first_product_group_id: 53,
    first_product_group_code: "domain",
    first_product_group_name: "云电脑",
    group_count: 1,
    product_count: 4,
  },
];

const VPS_GROUPS = [
  {
    id: 31,
    name: "襄阳",
    product_type: "cloud_server",
    first_product_group_code: "vps",
    effective_product_group_id: 31,
    children_count: 1,
    product_count: 8,
  },
];

const DOMAIN_GROUPS = [
  {
    id: 5,
    parent_id: 53,
    name: "云电脑",
    product_type: "cloud_desktop",
    first_product_group_code: "domain",
    effective_product_group_id: 5,
    children_count: 1,
    product_count: 4,
  },
];

const CHILD_XIAN = {
  id: 23,
  parent_id: 5,
  name: "西安",
  first_product_group_code: "domain",
  effective_product_group_id: 23,
  product_count: 4,
};

function makeProduct(id: number, name: string, price: string) {
  return {
    id,
    name,
    display_name: name,
    product_display_name: name,
    combined_display_name: name,
    instance_spec_id: "spec_1779808456820_payznq",
    instance_spec_value: "gscs_nat",
    instance_spec_text: name.replace(/-\d.*$/, ""),
    instance_spec_alias: "",
    instance_spec_note: "NAT通用共享",
    cpu_display: "2 vCPU",
    memory_display: "1G",
    cpu_memory_display: name,
    cpu_model_name: "",
    cpu_base_frequency: "",
    cpu_turbo_frequency: "",
    product_type: "cloud_desktop",
    type: "cloud_desktop",
    type_label: "云电脑",
    first_product_group_id: 53,
    first_product_group_code: "domain",
    first_product_group_name: "云电脑",
    second_product_group_id: 5,
    second_product_group_name: "云电脑",
    third_product_group_id: 23,
    third_product_group_name: "西安",
    effective_product_group_id: 23,
    effective_product_group_level: 3,
    group_path: ["云电脑", "西安"],
    group_path_text: "云电脑 / 西安",
    pricing: { monthly: price },
    pricing_entries: [
      { cycle: "monthly", label: "月付", amount: price, setup_fee: "0.00", total_amount: price },
    ],
    primary_cycle: "monthly",
    primary_price: price,
    setup_fee: "0.00",
    stock: 33,
    auto_setup: 1,
  };
}

const DOMAIN_PRODUCTS = [
  makeProduct(74, "gscs-nat-2vcpu-1gib", "5.00"),
  makeProduct(75, "gscs-nat-2vcpu-2gib", "10.00"),
  makeProduct(76, "gscs-nat-4vcpu-4gib", "14.00"),
  makeProduct(77, "gscs-nat-8vcpu-8gib", "18.00"),
];

const DOMAIN_CATALOG = {
  effective_product_group_id: 5,
  children: [CHILD_XIAN],
  items_by_group: [
    { effective_product_group_id: 23, products: DOMAIN_PRODUCTS },
  ],
};

const CHILD_GW = {
  id: 33,
  parent_id: 31,
  name: "高宽",
  product_type: "cloud_server",
  first_product_group_code: "vps",
  effective_product_group_id: 33,
  product_count: 1,
};

const VPS_CATALOG = {
  effective_product_group_id: 31,
  children: [CHILD_GW],
  items_by_group: [
    {
      effective_product_group_id: 33,
      products: [
        {
          id: 82,
          name: "vps-e2e-2c2g",
          display_name: "vps-e2e-2c2g",
          product_type: "cloud_server",
          first_product_group_code: "vps",
          effective_product_group_id: 33,
          group_path: ["襄阳", "高宽"],
          group_path_text: "襄阳 / 高宽",
          pricing: { monthly: "48.00" },
          pricing_entries: [
            { cycle: "monthly", label: "月付", amount: "48.00", setup_fee: "0.00", total_amount: "48.00" },
          ],
          primary_cycle: "monthly",
          primary_price: "48.00",
          setup_fee: "0.00",
          stock: 10,
          auto_setup: 1,
        },
      ],
    },
  ],
};

async function mockSiteApi(page: import("@playwright/test").Page) {
  await page.route("**/api/v2/site/product-purchase-context*", (route) => {
    const groupCode = new URL(route.request().url()).searchParams.get(
      "first_product_group_code",
    );
    const payload =
      groupCode === "domain"
        ? { types: TYPES, root_groups: DOMAIN_GROUPS, catalog: DOMAIN_CATALOG }
        : { types: TYPES, root_groups: VPS_GROUPS, catalog: null };
    return route.fulfill({ json: { code: 0, message: "ok", data: payload } });
  });
  await page.route("**/api/v2/site/product-types*", (route) =>
    route.fulfill({ json: { code: 0, message: "ok", data: { list: TYPES } } }),
  );
  await page.route("**/api/v2/site/product-groups/5/catalog*", (route) =>
    route.fulfill({ json: { code: 0, message: "ok", data: DOMAIN_CATALOG } }),
  );
  await page.route("**/api/v2/site/product-groups/31/catalog*", (route) =>
    route.fulfill({ json: { code: 0, message: "ok", data: VPS_CATALOG } }),
  );
  await page.route("**/api/v2/site/product-groups/5/children*", (route) =>
    route.fulfill({
      json: { code: 0, message: "ok", data: { list: [CHILD_XIAN] } },
    }),
  );
  await page.route("**/api/v2/site/product-groups?*", (route) => {
    const code = new URL(route.request().url()).searchParams.get(
      "first_product_group_code",
    );
    const list =
      code === "domain" ? DOMAIN_GROUPS : code === "vps" ? VPS_GROUPS : [];
    return route.fulfill({ json: { code: 0, message: "ok", data: { list } } });
  });
  await page.route("**/api/v2/site/products/*", (route) =>
    route.fulfill({ json: { code: 0, message: "ok", data: {} } }),
  );
}

test("桌面端路径深链到云电脑地区时加载该地区商品，而非空态", async ({ page }) => {
  await mockSiteApi(page);
  await page.setViewportSize({ width: 1280, height: 800 });
  await page.goto("/products/cloud_desktop/5", {
    waitUntil: "domcontentloaded",
  });

  // 目录加载成功后会自动选中首个商品并把路由补齐为完整四段深链
  await expect(page).toHaveURL(/\/products\/cloud_desktop\/5\/23\/74$/, {
    timeout: 15_000,
  });
  await expect(page.getByText("当前分类暂无商品")).toHaveCount(0);
});

test("旧版 query 深链不再解析，回到默认目录", async ({ page }) => {
  await mockSiteApi(page);
  await page.setViewportSize({ width: 390, height: 844 });
  await page.goto("/products?type=domain&group=5", {
    waitUntil: "domcontentloaded",
  });

  // 查询串不再参与类型/地区解析：落到默认类型（cloud_server）而不是云电脑
  await expect(page.locator(".mobile-picker-trigger").first()).toContainText(
    "襄阳 · 高宽",
    { timeout: 15_000 },
  );
  await expect(page).toHaveURL(/\/products\/cloud_server\/31\/33\/82$/, {
    timeout: 15_000,
  });
});

test("顶部产品导航的地区链接使用路径格式", async ({ page }) => {
  await mockSiteApi(page);
  await page.setViewportSize({ width: 1280, height: 800 });
  await page.goto("/products", { waitUntil: "domcontentloaded" });

  await page.locator(".main-nav__link", { hasText: "产品" }).first().hover();
  await expect(page.locator("#mega-menu")).toBeVisible({ timeout: 15_000 });
  await page.locator(".mega-type-btn", { hasText: "云电脑" }).click();

  await expect(
    page.locator(".mega-group-card").first(),
  ).toHaveAttribute("href", "/products/cloud_desktop/5");
});

test("地区下无商品时地址保持目录级路径，不回退到 /products", async ({
  page,
}) => {
  const emptyCatalog = {
    effective_product_group_id: 5,
    children: [],
    items_by_group: [],
  };
  await page.route("**/api/v2/site/product-purchase-context*", (route) =>
    route.fulfill({
      json: {
        code: 0,
        message: "ok",
        data: { types: TYPES, root_groups: DOMAIN_GROUPS, catalog: emptyCatalog },
      },
    }),
  );
  await page.route("**/api/v2/site/product-types*", (route) =>
    route.fulfill({ json: { code: 0, message: "ok", data: { list: TYPES } } }),
  );
  await page.route("**/api/v2/site/product-groups?*", (route) =>
    route.fulfill({ json: { code: 0, message: "ok", data: { list: DOMAIN_GROUPS } } }),
  );

  await page.setViewportSize({ width: 1280, height: 800 });
  await page.goto("/products/cloud_desktop/5", { waitUntil: "domcontentloaded" });

  await expect(page.getByText("当前分类暂无商品")).toBeVisible({
    timeout: 15_000,
  });
  // 没有商品可指向时仍停留在该地区的目录级深链，不能偷偷改成 /products
  await expect(page).toHaveURL(/\/products\/cloud_desktop\/5$/);
});

test("旧类型代号的路径深链不再兼容，回到默认目录", async ({ page }) => {
  await mockSiteApi(page);
  await page.setViewportSize({ width: 1280, height: 800 });
  // domain 是旧代号，不能按云电脑解析，只能落回默认目录
  await page.goto("/products/domain/5", { waitUntil: "domcontentloaded" });

  await expect(page).toHaveURL(/\/products\/cloud_server\/31\/33\/82$/, {
    timeout: 15_000,
  });
  await expect(page.getByText("西安", { exact: true })).toHaveCount(0);
});
