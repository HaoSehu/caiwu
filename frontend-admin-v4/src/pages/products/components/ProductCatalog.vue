<template>
  <div class="catalog-page">
    <a-card :bordered="false" class="catalog-shell">
      <aside class="catalog-side">
        <div class="category-panel-head">
          <div class="category-panel-title">
            <strong>商品分类</strong>
          </div>
          <a-space size="small">
            <a-button
              shape="square"
              :loading="categoryLoading"
              aria-label="刷新分类列表"
              type="text"
              @click="loadCategories"
            >
              <template #icon><icon-refresh /></template>
            </a-button>
            <a-tooltip v-if="canManage" content="管理一级分类">
              <a-button shape="square" aria-label="管理一级分类" type="text" @click="openTypeManagerDialog()">
                <template #icon><icon-settings /></template>
              </a-button>
            </a-tooltip>
            <a-button
              v-if="canManage"
              size="small"
              aria-label="新建二级分类"
              type="primary"
              @click="openSecondCategoryDialog()"
            >
              <template #icon><icon-plus /></template>
              新建二级
            </a-button>
          </a-space>
        </div>
        <div class="category-toolbar">
          <a-input v-model="categoryKeyword" allow-clear placeholder="搜索分类">
            <template #prefix-icon><icon-search /></template>
          </a-input>
        </div>

        <div v-if="categoryTreeRows.length" class="category-tree" role="tree" aria-label="商品分类树">
          <div
            v-for="{ node: item, level, childCount } in categoryTreeRows"
            :key="categoryIdKey(item)"
            class="category-tree-row"
            :class="{
              active: isCategoryRowActive(item),
              'active-parent': isCategoryRowParentOfSelected(item),
              disabled: categorySortLoadingId,
            }"
            :style="{ '--category-level': level }"
            role="treeitem"
            :aria-level="level + 1"
            :aria-expanded="isCategoryExpanded(item) ? 'true' : 'false'"
            :aria-selected="isCategoryRowActive(item) ? 'true' : 'false'"
          >
            <button
              type="button"
              class="category-expand"
              :class="{ visible: childCount > 0, expanded: isCategoryExpanded(item) }"
              :disabled="childCount <= 0"
              :aria-label="
                isCategoryExpanded(item) ? `折叠${categoryDisplayName(item)}` : `展开${categoryDisplayName(item)}`
              "
              @click.stop="toggleCategoryExpanded(item)"
            />
            <button type="button" class="category-drag" aria-label="排序占位" disabled>::</button>
            <button type="button" class="category-tree-main" @click="handleCategorySelect(item)">
              <span class="category-title-line">
                <span class="category-name" :class="{ 'is-hidden': !isCategoryVisible(item) }">
                  {{ categoryDisplayName(item) }}
                </span>
              </span>
            </button>
            <a-dropdown
              v-if="canManage && productGroupLevel(item) > 1"
              class="category-menu"
              trigger="click"
              placement="bottom-right"
              :options="categoryMenuOptions(item)"
              @click="handleCategoryMenuClick(item, $event)"
            >
              <a-button
                class="category-menu-trigger"
                size="small"
                shape="square"
                :aria-label="`更多操作：${categoryDisplayName(item)}`"
                type="text"
              >
                <template #icon><icon-more /></template>
              </a-button>
            </a-dropdown>
          </div>
        </div>
        <a-empty v-else-if="categoryOptions.length" description="未找到匹配结果" />
        <a-empty v-else description="暂无分类" />
      </aside>

      <section class="catalog-main product-table-card">
        <div class="catalog-filter-form">
          <div class="catalog-filter-item">
            <label class="catalog-filter-label">商品名称</label>
            <a-input
              v-model="catalogFilters.keyword"
              class="catalog-filter-control"
              allow-clear
              placeholder="请输入商品名称"
              aria-label="商品名称"
              @press-enter="handleCatalogSearch"
              @clear="handleCatalogSearch"
            >
              <template #suffix><icon-search /></template>
            </a-input>
          </div>
          <div class="catalog-filter-item">
            <label class="catalog-filter-label">显示状态</label>
            <a-select
              v-model="catalogFilters.status"
              class="catalog-filter-control"
              allow-clear
              placeholder="请选择显示状态"
              aria-label="显示状态"
              @change="handleCatalogSearch"
            >
              <a-option :value="1" label="显示中" />
              <a-option :value="0" label="已隐藏" />
            </a-select>
          </div>
          <div class="catalog-filter-item">
            <label class="catalog-filter-label">商品范围</label>
            <a-select
              v-model="catalogFilters.lifecycle_status"
              class="catalog-filter-control"
              placeholder="请选择商品范围"
              aria-label="商品范围"
              @change="handleCatalogSearch"
            >
              <a-option
                v-for="item in lifecycleStatusOptions"
                :key="item.value"
                :value="item.value"
                :label="item.label"
              />
            </a-select>
          </div>
          <div class="catalog-filter-actions">
            <a-button type="primary" @click="handleCatalogSearch">查询</a-button>
            <a-button @click="handleCatalogReset">重置</a-button>
            <a-button v-if="canManage" type="primary" @click="router.push({ name: 'AdminProductCreate' })">
              <template #icon><icon-plus /></template>
              新建商品
            </a-button>
          </div>
        </div>

        <button type="button" class="mobile-catalog-sidebar-entry" @click="mobileCatalogDrawerVisible = true">
          <span>筛选分类</span>
          <strong>{{ selectedProductTypeLabel }} / {{ selectedCategoryLabel }}</strong>
        </button>

        <div class="table-toolbar">
          <div class="table-toolbar-info" aria-live="polite">
            <template v-if="selectedProductKeys.length">
              已选 <strong>{{ selectedProductKeys.length }}</strong> 个商品
            </template>
            <template v-else>共 {{ productTotal }} 个商品</template>
          </div>
          <div class="table-toolbar-actions">
            <template v-if="selectedProductKeys.length && canManage">
              <a-button size="small" type="outline" @click="openBatchCategoryDialog">批量归类</a-button>
              <a-button size="small" :loading="splitPreviewLoading" type="outline" @click="openSplitProductDialog">
                拆分商品
              </a-button>
              <a-button
                size="small"
                :loading="provisionHostnameLoading"
                type="outline"
                @click="openProvisionHostnameDialog"
              >
                批量主机名
              </a-button>
              <a-button size="small" type="text" @click="clearProductSelection">清空选择</a-button>
            </template>
          </div>
        </div>

        <div class="table-scroll" :data-mobile-view="isMobile ? 'scroll' : undefined">
          <a-table
            row-key="id"
            :data="products"
            :columns="productColumns"
            :loading="productLoading"
            :scroll="{ x: isMobile ? 560 : 900 }"
            :row-selection="{ type: 'checkbox', showCheckedAll: true, onlyCurrent: true }"
            :selected-keys="selectedProductKeys"
            aria-label="商品列表"
            :pagination="false"
            @select="handleProductSelect"
            @select-all="handleProductSelectAll"
            @sort-change="handleProductSortChange"
          >
            <template #empty>
              <a-empty
                :description="
                  productLoading
                    ? '加载中…'
                    : catalogFilters.keyword ||
                        catalogFilters.status !== '' ||
                        catalogFilters.lifecycle_status !== 'active'
                      ? '未找到匹配结果'
                      : '暂无数据'
                "
              />
            </template>
            <template #name="{ record }">
              <a-tooltip :content="productSpecDisplayName(record)">
                <span class="product-name" :class="{ 'is-hidden': !isProductVisible(record) }">
                  {{ productSpecDisplayName(record) }}
                </span>
              </a-tooltip>
            </template>
            <template #status="{ record }">
              <a-tag :color="arcoTagColor(productVisibilityTheme(record))" size="small">
                {{ productVisibilityLabel(record) }}
              </a-tag>
            </template>
            <template #price="{ record }">
              {{ formatMonthlyPrice(record) }}
            </template>
            <template #stock="{ record }">
              {{ formatStock(record.stock) }}
            </template>
            <template #services_count="{ record }">
              {{ formatCount(record.active_services_count ?? record.services_count) }}
            </template>
            <template #operation="{ record }">
              <div class="product-record-actions">
                <!-- 手机端列宽有限：三个文字按钮横排要 190px，收成「更多」下拉后可把它压到 64px -->
                <a-dropdown v-if="canManage && isMobile" trigger="click" position="br">
                  <template #content>
                    <a-doption
                      v-for="option in productRowActionOptions(record)"
                      :key="option.value"
                      :value="option.value"
                      :disabled="option.disabled"
                      @click="handleProductRowAction(record, option)"
                    >
                      {{ option.label || option.content }}
                    </a-doption>
                  </template>
                  <a-button
                    class="product-record-action-trigger"
                    size="small"
                    shape="square"
                    :aria-label="`更多操作：${productSpecDisplayName(record)}`"
                    type="text"
                  >
                    <template #icon><icon-more /></template>
                  </a-button>
                </a-dropdown>
                <template v-else-if="canManage && record.is_deleted">
                  <a-button
                    size="small"
                    :loading="productActionLoading === `restore:${record.id}`"
                    type="primary"
                    @click="handleRestoreProduct(record)"
                    >恢复</a-button
                  >
                  <a-button
                    size="small"
                    :loading="productActionLoading === `force:${record.id}`"
                    status="danger"
                    type="text"
                    @click="handleForceDeleteProduct(record)"
                    >彻底删除</a-button
                  >
                </template>
                <template v-else-if="canManage">
                  <a-button
                    size="small"
                    type="text"
                    @click="router.push({ name: 'AdminProductEdit', params: { id: record.id } })"
                    >编辑</a-button
                  >
                  <a-button
                    size="small"
                    type="text"
                    :loading="productActionLoading === record.id"
                    @click="handleToggleProduct(record)"
                    >{{ Number(record.status) === 1 ? '隐藏' : '显示' }}</a-button
                  >
                  <a-button size="small" type="text" status="danger" @click="handleDeleteProduct(record)"
                    >删除</a-button
                  >
                </template>
              </div>
            </template>
          </a-table>
        </div>

        <div v-if="productTotal > 0" class="pagination-row">
          <a-pagination
            :current="productPage"
            :page-size="productPageSize"
            :total="productTotal"
            :page-size-options="PAGE_SIZE_OPTIONS"
            show-jumper
            @change="
              (page: number) =>
                handleProductPageChange({ current: page, pageSize: productPageSize, total: productTotal })
            "
          />
        </div>
      </section>
    </a-card>

    <a-drawer
      v-model:visible="mobileCatalogDrawerVisible"
      placement="left"
      width="100vw"
      class="mobile-catalog-drawer"
      :footer="false"
    >
      <template #header>
        <div class="mobile-catalog-header">
          <button type="button" class="mobile-catalog-back" @click="mobileCatalogDrawerVisible = false">返回</button>
          <div class="mobile-catalog-title">
            <strong>筛选商品</strong>
            <span>{{ selectedProductTypeLabel }} / {{ selectedCategoryLabel }}</span>
          </div>
        </div>
      </template>

      <div class="mobile-catalog-drawer-body">
        <aside class="mobile-type-sidebar">
          <button
            v-for="item in productTypeOptions"
            :key="item.value"
            type="button"
            class="mobile-type-item"
            :class="{ active: catalogFilters.product_type === item.value }"
            @click="handleMobileProductTypeChange(item.value)"
          >
            <strong>{{ item.label }}</strong>
            <span>{{ item.usage_count || 0 }}</span>
          </button>
          <button
            v-if="canManage"
            type="button"
            class="mobile-type-tool mobile-type-tool--icon"
            aria-label="管理一级分类"
            title="管理一级分类"
            @click="openTypeManagerDialog()"
          >
            <icon-settings />
          </button>
        </aside>

        <section class="mobile-category-sidebar">
          <div class="category-panel-head">
            <div class="category-panel-title">
              <strong>商品分类</strong>
            </div>
            <a-space size="small">
              <a-button
                shape="square"
                aria-label="刷新商品分类"
                :loading="categoryLoading"
                type="text"
                @click="loadCategories"
              >
                <template #icon><icon-refresh /></template>
              </a-button>
              <a-button v-if="canManage" size="small" type="primary" @click="openSecondCategoryDialog()">
                <template #icon><icon-plus /></template>
                新建二级
              </a-button>
            </a-space>
          </div>
          <div class="category-toolbar">
            <a-input v-model="categoryKeyword" allow-clear placeholder="搜索分类或子菜单">
              <template #prefix-icon><icon-search /></template>
            </a-input>
          </div>

          <div
            v-if="mobileCategoryTreeRows.length"
            class="category-tree mobile-category-tree"
            role="tree"
            aria-label="商品分类树"
          >
            <div
              v-for="{ node: item, level, childCount } in mobileCategoryTreeRows"
              :key="categoryIdKey(item)"
              class="category-tree-row"
              :class="{
                active: isCategoryRowActive(item),
                'active-parent': isCategoryRowParentOfSelected(item),
                disabled: categorySortLoadingId,
              }"
              :style="{ '--category-level': level }"
              role="treeitem"
              :aria-level="level + 1"
              :aria-expanded="isCategoryExpanded(item) ? 'true' : 'false'"
              :aria-selected="isCategoryRowActive(item) ? 'true' : 'false'"
            >
              <button
                type="button"
                class="category-expand"
                :class="{ visible: childCount > 0, expanded: isCategoryExpanded(item) }"
                :disabled="childCount <= 0"
                :aria-label="
                  isCategoryExpanded(item) ? `折叠${categoryDisplayName(item)}` : `展开${categoryDisplayName(item)}`
                "
                @click.stop="toggleCategoryExpanded(item)"
              />
              <button type="button" class="category-drag" aria-label="排序占位" disabled>::</button>
              <button type="button" class="category-tree-main" @click="handleMobileCategorySelect(item)">
                <span class="category-title-line">
                  <span class="category-name" :class="{ 'is-hidden': !isCategoryVisible(item) }">
                    {{ categoryDisplayName(item) }}
                  </span>
                </span>
              </button>
              <a-dropdown v-if="canManage" class="category-menu" trigger="click" position="br">
                <template #content>
                  <a-doption
                    v-for="option in categoryMenuOptions(item)"
                    :key="option.value"
                    :value="option.value"
                    :disabled="option.disabled"
                    @click="handleCategoryMenuClick(item, option)"
                  >
                    {{ option.label || option.content }}
                  </a-doption>
                </template>
                <a-button
                  class="category-menu-trigger"
                  size="small"
                  shape="square"
                  :aria-label="`更多操作：${categoryDisplayName(item)}`"
                  type="text"
                >
                  <template #icon><icon-more /></template>
                </a-button>
              </a-dropdown>
            </div>
          </div>
          <a-empty v-else-if="categoryKeyword.trim()" description="未找到匹配结果" />
          <a-empty v-else description="暂无分类" />
        </section>
      </div>
    </a-drawer>

    <a-drawer
      v-model:visible="productDialogVisible"
      :title="editingProduct ? '编辑商品' : '新建商品'"
      width="min(860px, calc(100vw - 32px))"
      class="product-edit-drawer"
      :mask-closable="false"
      :footer="false"
      @close="closeProductDrawer"
    >
      <div class="product-drawer-shell">
        <div class="product-drawer">
          <aside class="product-drawer-nav">
            <button
              v-for="section in productDrawerSections"
              :key="section.key"
              type="button"
              class="product-drawer-nav-item"
              :class="[{ active: activeProductDrawerSection === section.key }]"
              :aria-current="activeProductDrawerSection === section.key ? 'step' : undefined"
              @click="setProductDrawerSection(section.key)"
            >
              <strong
                >{{ section.label
                }}<span
                  v-if="activeProductDrawerSection !== section.key && productDrawerSectionValid(section.key)"
                  class="nav-dot nav-dot--done"
                  aria-label="已完成"
                  >●</span
                ></strong
              >
              <span>{{ section.description }}</span>
            </button>
          </aside>

          <div class="product-drawer-main">
            <a-form
              ref="productFormRef"
              class="product-drawer-form"
              :model="productForm"
              :rules="productRules"
              label-align="right"
            >
              <section v-show="activeProductDrawerSection === 'basic'" class="product-drawer-section" data-title="详情">
                <div class="product-drawer-grid">
                  <a-form-item label="商品名称" field="display_name">
                    <a-input v-model="productForm.display_name" />
                  </a-form-item>
                  <a-form-item label="所属分类" field="selected_product_group_key">
                    <a-select v-model="productForm.selected_product_group_key" allow-search allow-clear>
                      <a-option
                        v-for="item in selectableProductGroupOptions"
                        :key="productGroupOptionKey(item)"
                        :label="productGroupOptionLabel(item)"
                        :value="productGroupOptionKey(item)"
                      />
                    </a-select>
                  </a-form-item>
                  <a-form-item label="状态" field="status"
                    ><a-switch v-model="productForm.status" :checked-value="1" :unchecked-value="0"
                  /></a-form-item>
                </div>
              </section>

              <section
                v-show="activeProductDrawerSection === 'pricing'"
                class="product-drawer-section"
                data-title="定价"
              >
                <div class="product-pricing-actions">
                  <span class="pricing-hint">输入月付价格后，选择方案并自动计算其他周期</span>
                  <a-select
                    v-model="productPricingPlan"
                    size="small"
                    style="width: 150px"
                    @change="syncProductPricingCycles"
                  >
                    <a-option
                      v-for="item in productPricingPlanOptions"
                      :key="item.value"
                      :label="item.label"
                      :value="item.value"
                    />
                  </a-select>
                </div>
                <div class="product-drawer-grid">
                  <a-form-item label="月付价格" field="monthly_price">
                    <a-input-number v-model="productForm.monthly_price" :min="0" :precision="2" style="width: 100%" />
                  </a-form-item>
                  <a-form-item label="季付价格" field="quarterly_price">
                    <a-input-number v-model="productForm.quarterly_price" :min="0" :precision="2" style="width: 100%" />
                  </a-form-item>
                  <a-form-item label="半年付价格" field="semiannually_price">
                    <a-input-number
                      v-model="productForm.semiannually_price"
                      :min="0"
                      :precision="2"
                      style="width: 100%"
                    />
                  </a-form-item>
                  <a-form-item label="年付价格" field="annually_price">
                    <a-input-number v-model="productForm.annually_price" :min="0" :precision="2" style="width: 100%" />
                  </a-form-item>
                </div>
              </section>

              <section
                v-show="activeProductDrawerSection === 'interface'"
                class="product-drawer-section product-interface-section"
                data-title="自动开通"
              >
                <div class="product-interface-tip">配置开通模块、支付方式和上架状态。</div>
                <div class="product-interface-panel">
                  <a-form-item label="提供商" field="supplier_id">
                    <a-select
                      v-model="productForm.supplier_id"
                      allow-search
                      allow-clear
                      placeholder="请选择提供商接口"
                      :loading="productSupplierLoading"
                      @change="(value: unknown) => handleProductSupplierChange(value as string | number)"
                    >
                      <a-option
                        v-for="item in productSupplierOptions"
                        :key="item.id"
                        :label="supplierOptionLabel(item)"
                        :value="item.id"
                      >
                        <div class="supplier-option-row">
                          <span>{{ item.name || item.id }}</span>
                          <span>{{ supplierInterfaceTypeLabel(item) }}</span>
                        </div>
                      </a-option>
                    </a-select>
                  </a-form-item>
                  <a-form-item label="提供商商品" field="upstream_product_id">
                    <div class="supplier-product-row">
                      <a-cascader
                        v-model="productForm.upstream_product_id"
                        :options="supplierProductCascaderOptions"
                        allow-search
                        allow-clear
                        placeholder="请选择提供商商品"
                        :loading="supplierProductLoading"
                        :disabled="!productForm.supplier_id"
                        :show-all-levels="false"
                      />
                      <a-button
                        :loading="supplierProductLoading"
                        :disabled="!productForm.supplier_id"
                        type="primary"
                        @click="loadProductSupplierProducts(productForm.supplier_id, true)"
                      >
                        同步数据
                      </a-button>
                    </div>
                  </a-form-item>
                  <div class="product-interface-grid">
                    <a-form-item label="自动开通" field="auto_setup">
                      <div class="product-switch-line">
                        <span>手动</span>
                        <a-switch v-model="productForm.auto_setup" :checked-value="1" :unchecked-value="0" />
                        <span>自动</span>
                      </div>
                    </a-form-item>
                  </div>
                </div>
              </section>

              <section
                v-show="activeProductDrawerSection === 'config'"
                class="product-drawer-section"
                data-title="产品配置"
              >
                <div class="product-config-actions">
                  <a-button
                    size="small"
                    :loading="configTemplateLoading"
                    type="outline"
                    @click="pullProductConfigTemplate"
                  >
                    拉取模板
                  </a-button>
                  <a-button size="small" type="primary" @click="openConfigOptionDialog()">新增配置</a-button>
                </div>
                <div class="config-option-panel">
                  <div class="config-option-count">
                    {{ productForm.config_options.length }} 项配置，保存商品后生效。
                  </div>
                  <div v-if="productForm.config_options.length" class="config-option-list">
                    <article v-for="(item, index) in productForm.config_options" :key="item.uid || item.field || index">
                      <div>
                        <strong>{{ item.name || item.option_name || item.field }}</strong>
                        <span>{{ item.field || '-' }} · {{ item.option_mode || 'select' }}</span>
                      </div>
                      <a-space size="small">
                        <a-button size="small" type="primary" @click="openConfigOptionDialog(item, index)"
                          >编辑</a-button
                        >
                        <a-button size="small" status="danger" type="text" @click="removeConfigOption(index)"
                          >删除</a-button
                        >
                      </a-space>
                    </article>
                  </div>
                  <a-empty v-else description="暂无配置项" />
                </div>
              </section>
            </a-form>
          </div>
        </div>

        <div class="product-drawer-footer">
          <a-button type="outline" @click="closeProductDrawer">取消</a-button>
          <a-button :loading="productSubmitting" type="primary" @click="submitProduct">保存更改</a-button>
        </div>
      </div>
    </a-drawer>

    <a-modal
      v-model:visible="configOptionDialogVisible"
      class="config-option-edit-dialog"
      :title="configOptionEditingIndex >= 0 ? '编辑配置项' : '新增配置项'"
      width="min(760px, calc(100vw - 32px))"
      ok-text="确定"
      :ok-loading="configOptionSubmitting"
      :on-before-ok="submitConfigOption"
    >
      <a-form class="config-option-edit-form" :model="configOptionForm" label-align="right">
        <div class="config-option-basic-grid">
          <a-form-item label="配置项名称" field="name" required>
            <a-input v-model="configOptionForm.name" placeholder="例如 CPU、内存" />
          </a-form-item>
          <a-form-item label="配置项类型" field="option_mode" required>
            <a-select
              v-model="configOptionForm.option_mode"
              @change="(value: unknown) => handleConfigOptionModeChange(value as string)"
            >
              <a-option label="单选（固定选项）" value="select" />
              <a-option label="数量范围" value="range" />
            </a-select>
          </a-form-item>
          <a-form-item label="高级设置">
            <a-checkbox v-model="configOptionForm.advanced" />
          </a-form-item>

          <a-form-item label="配置标识" field="field" required>
            <a-input v-model="configOptionForm.field" placeholder="例如 cpu、memory、os" />
          </a-form-item>
          <a-form-item label="选项说明">
            <a-input v-model="configOptionForm.description" placeholder="例如 镜像管理中的操作系统 ID。" />
          </a-form-item>
          <a-form-item label="选项尾部文字">
            <a-input v-model="configOptionForm.suffix_text" placeholder="请输入选项尾部文字" />
          </a-form-item>
        </div>

        <a-form-item v-if="configOptionForm.option_mode !== 'select'" label="参数值" field="parameter">
          <a-input v-model="configOptionForm.parameter" placeholder="例如 1-16 / 1|1核,2|2核" />
        </a-form-item>

        <div v-else class="config-subitem-table">
          <div class="config-subitem-head">
            <strong>子项列表</strong>
            <a-button size="small" type="outline" @click="addConfigSubItemRow">新增子项</a-button>
          </div>
          <div class="config-subitem-grid config-subitem-grid--header">
            <span>子项名称</span>
            <span>传参值</span>
            <span>月付价格</span>
            <span>排序</span>
            <span>操作</span>
          </div>
          <div v-for="(row, index) in configOptionSubItemRows" :key="row.uid" class="config-subitem-grid">
            <a-input v-model="row.name" placeholder="例如 CentOS^CentOS-7.6" />
            <a-input v-model="row.value" placeholder="例如 27" />
            <a-input v-model="row.monthly_price" placeholder="0.00" />
            <a-input-number v-model="row.sort_order" :min="0" theme="column" />
            <a-button
              shape="square"
              aria-label="删除子项"
              :disabled="configOptionSubItemRows.length <= 1"
              type="outline"
              @click="removeConfigSubItemRow(index)"
            >
              <icon-delete />
            </a-button>
          </div>
        </div>

        <div class="config-option-footer-row">
          <a-form-item label="排序" field="sort_order">
            <a-input-number v-model="configOptionForm.sort_order" :min="0" />
          </a-form-item>
          <a-form-item label="开关">
            <a-space>
              <a-checkbox v-model="configOptionForm.required">必选</a-checkbox>
              <a-checkbox v-model="configOptionForm.hidden">隐藏</a-checkbox>
            </a-space>
          </a-form-item>
        </div>
      </a-form>
    </a-modal>

    <batch-category-dialog
      ref="batchCategoryDialogRef"
      :options="selectableProductGroupOptions"
      @done="handleBatchCategoryDone"
      @loading-change="batchCategoryLoading = $event"
    />

    <provision-hostname-dialog
      ref="provisionHostnameDialogRef"
      @done="handleProvisionHostnameDone"
      @loading-change="provisionHostnameLoading = $event"
    />

    <a-modal
      v-model:visible="categoryDialogVisible"
      :title="categoryDialogHeader"
      width="min(560px, calc(100vw - 32px))"
      ok-text="确定"
      :ok-loading="categorySubmitting"
      :on-before-ok="submitCategory"
    >
      <a-form ref="categoryFormRef" :model="categoryForm" :rules="categoryRules" label-align="right">
        <a-form-item label="分类名称" field="name"><a-input v-model="categoryForm.name" /></a-form-item>
        <a-form-item label="一级分类" field="product_type">
          <a-select
            v-model="categoryForm.product_type"
            allow-search
            placeholder="请选择一级分类"
            :disabled="categoryProductTypeDisabled"
            @change="handleCategoryProductTypeChange"
          >
            <a-option
              v-for="item in categoryProductTypeOptions"
              :key="item.value"
              :label="item.label"
              :value="item.value"
            />
          </a-select>
        </a-form-item>
        <a-form-item v-if="categoryParentFieldVisible" label="二级分类父级" field="parent_id">
          <a-select
            v-model="categoryForm.parent_id"
            allow-clear
            allow-search
            placeholder="不选择则新增二级分类，选择后新增三级分类"
            :disabled="categoryParentSelectDisabled"
          >
            <a-option
              v-for="item in categoryParentCategoryOptions"
              :key="item.id"
              :label="categoryParentOptionLabel(item)"
              :value="item.id"
            />
          </a-select>
        </a-form-item>
        <a-form-item label="产品说明" field="slogan"><a-input v-model="categoryForm.slogan" /></a-form-item>
        <a-form-item label="排序" field="sort_order"
          ><a-input-number v-model="categoryForm.sort_order" :min="0"
        /></a-form-item>
        <a-form-item label="前台可见" field="is_visible"
          ><a-switch v-model="categoryForm.is_visible" :checked-value="1" :unchecked-value="0"
        /></a-form-item>
      </a-form>
    </a-modal>

    <split-product-dialog
      ref="splitDialogRef"
      @done="handleSplitProductsDone"
      @loading-change="splitPreviewLoading = $event"
    />

    <type-manager-dialog
      v-model:visible="typeManagerDialogVisible"
      :product-types="productTypes"
      :loading="typeLoading"
      :submitting="typeSubmitting"
      :product-count="typeManagerProductCount"
      :hidden-count="typeManagerHiddenCount"
      :submit-type="submitType"
      :toggle-type-hidden="toggleTypeHidden"
      :move-type="moveType"
      :delete-type="deleteType"
      @refresh="loadProductTypes"
    />
  </div>
</template>
<script setup lang="ts">
import type { TableColumnData } from '@arco-design/web-vue';
import { Message, Modal } from '@arco-design/web-vue';
import { IconDelete, IconMore, IconPlus, IconRefresh, IconSearch, IconSettings } from '@arco-design/web-vue/es/icon';
import { computed, onMounted, reactive, ref } from 'vue';
import { useRouter } from 'vue-router';

import type { ProductCategoryRecord, ProductRecord } from '@/api/product';
import { productApi } from '@/api/product';
import type { MobileRecordCardAction } from '@/components/mobile-record-card/index.vue';
import { PAGE_SIZE_OPTIONS } from '@/constants/pagination';
import { AdminPermissions } from '@/constants/permissions';
import { MOBILE_MEDIA_QUERY, useMediaQuery } from '@/hooks/useMediaQuery';
import { arcoTagColor } from '@/utils/arcoStatus';
import { hasAdminPermission } from '@/utils/permission';

import {
  categoryActiveProductCount,
  categoryDisplayName,
  categoryParentOptionLabel,
  categoryTotalProductCount,
  isProductVisible,
  productSpecDisplayName,
  productVisibilityLabel,
  productVisibilityTheme,
} from '../composables/catalogDisplay';
import type { CategoryTreeNode } from '../composables/catalogTree';
import {
  buildCategoryTree,
  categoryIdKey,
  categoryScopeKey,
  filterCategoryTree,
  findCategoryTreeNode,
  firstDisplayCategoryNode,
  flattenCategoryTreeRows,
  isCategoryVisible,
  toDisplayCategoryTree,
} from '../composables/catalogTree';
import type { ProductConfigOptionRecord } from '../composables/useProductConfigOptions';
import { serializeConfigOptions, useProductConfigOptions } from '../composables/useProductConfigOptions';
import {
  errorMessage,
  findProductGroupByKey,
  flattenCategories,
  formatCount,
  formatMonthlyPrice,
  formatStock,
  isSelectableProductGroup,
  productGroupEffectiveId,
  productGroupLevel,
  productGroupOptionKey,
  productGroupOptionLabel,
  productGroupPayload,
} from '../composables/useProductShared';
import { normalizeBusinessProductType, useProductTypeManager } from '../composables/useProductTypeManager';
import { useSupplierBinding } from '../composables/useSupplierBinding';
import BatchCategoryDialog from './BatchCategoryDialog.vue';
import ProvisionHostnameDialog from './ProvisionHostnameDialog.vue';
import SplitProductDialog from './SplitProductDialog.vue';
import TypeManagerDialog from './TypeManagerDialog.vue';

type ProductLifecycleStatus = 'active' | 'deleted' | 'all';

// 商品目录所有写入口（分类、商品、批量操作）统一走 PRODUCT_MANAGE；只读岗隐藏按钮，
// 后端路由同样以 permission:product.manage 兜底。
const canManage = computed(() => hasAdminPermission(AdminPermissions.PRODUCT_MANAGE));
// 与 responsive.less 的 `max-width: 767.98px` 同源，供 `data-mobile-view` 契约使用。
const isMobile = useMediaQuery(MOBILE_MEDIA_QUERY);

// --- State ---
const router = useRouter();
const categoryLoading = ref(false);
const productLoading = ref(false);
const productSubmitting = ref(false);
const productActionLoading = ref<number | string | null>(null);

const categoryOptions = ref<ProductCategoryRecord[]>([]);
const products = ref<ProductRecord[]>([]);
const productTotal = ref(0);
const productPage = ref(1);
const productPageSize = ref(20);
// 服务端排序状态：sortBy 与后端 sort_by 白名单一致（price/stock/services_count）
const productSort = ref<{ sortBy: string; descending: boolean }>({ sortBy: '', descending: false });
const categoryKeyword = ref('');
const activeProductDrawerSection = ref('basic');
const categoryExpandedKeys = ref<Set<string>>(new Set());
const mobileCatalogDrawerVisible = ref(false);
const typeManagerDialogVisible = ref(false);

const catalogFilters = reactive({
  keyword: '',
  product_type: '',
  product_group_key: '' as string,
  status: '' as number | string,
  lifecycle_status: 'active' as ProductLifecycleStatus,
});
const {
  productTypes,
  typeLoading,
  typeSubmitting,
  typeManagerProductCount,
  typeManagerHiddenCount,
  loadProductTypes,
  submitType,
  toggleTypeHidden,
  moveType,
  deleteType,
} = useProductTypeManager({
  catalogFilters,
  reloadCatalogData,
});

function openTypeManagerDialog() {
  typeManagerDialogVisible.value = true;
}

const productDialogVisible = ref(false);
const editingProduct = ref<ProductRecord | null>(null);
const productFormRef = ref();
const selectedProductKeys = ref<Array<string | number>>([]);
const splitDialogRef = ref<InstanceType<typeof SplitProductDialog>>();
const splitPreviewLoading = ref(false);
const provisionHostnameDialogRef = ref<InstanceType<typeof ProvisionHostnameDialog>>();
const provisionHostnameLoading = ref(false);
const batchCategoryDialogRef = ref<InstanceType<typeof BatchCategoryDialog>>();
const batchCategoryLoading = ref(false);
const productForm = reactive({
  display_name: '',
  custom_display_name: '',
  product_spec_display: '',
  selected_product_group_key: '' as string,
  monthly_price: 0,
  quarterly_price: 0,
  semiannually_price: 0,
  annually_price: 0,
  auto_setup: 1,
  status: 1,
  supplier_id: '' as number | string,
  upstream_product_id: '' as number | string,
  config_options: [] as ProductConfigOptionRecord[],
});
const {
  configOptionDialogVisible,
  configOptionSubmitting,
  configOptionEditingIndex,
  configTemplateLoading,
  configOptionForm,
  configOptionSubItemRows,
  addConfigSubItemRow,
  removeConfigSubItemRow,
  handleConfigOptionModeChange,
  openConfigOptionDialog,
  submitConfigOption,
  removeConfigOption,
  pullProductConfigTemplate,
} = useProductConfigOptions(productForm);
const {
  productSupplierOptions,
  productSupplierLoading,
  supplierProductLoading,
  supplierProductCascaderOptions,
  supplierOptionLabel,
  supplierInterfaceTypeLabel,
  handleProductSupplierChange,
  loadProductSupplierProducts,
} = useSupplierBinding(productForm);
const categoryDialogVisible = ref(false);
const editingCategory = ref<ProductCategoryRecord | null>(null);
const creatingThirdCategoryParent = ref<ProductCategoryRecord | null>(null);
const categoryFormRef = ref();
const categorySubmitting = ref(false);
const categorySortLoadingId = ref('');
let categoryRequestVersion = 0;
let productRequestVersion = 0;
const categoryForm = reactive({
  name: '',
  product_type: '' as string,
  parent_id: '' as number | string,
  slogan: '',
  sort_order: 0,
  is_visible: 1,
});

const productPricingPlan = ref('standard');
const productPricingPlanOptions = [
  { value: 'standard', label: '无优惠', ratios: { quarterly: 3, semiannually: 6, annually: 12 } },
  { value: 'annual', label: '年付优惠', ratios: { quarterly: 3, semiannually: 6, annually: 10 } },
  { value: 'bulk', label: '大额优惠', ratios: { quarterly: 2.7, semiannually: 5.1, annually: 8.4 } },
  { value: 'rule1', label: '规则一', ratios: { quarterly: 3, semiannually: 4.8, annually: 9 } },
  { value: 'rule2', label: '规则二', ratios: { quarterly: 2.7, semiannually: 5.1, annually: 9.6 } },
];
const lifecycleStatusOptions = [
  { value: 'active', label: '正常商品' },
  { value: 'deleted', label: '已删除商品' },
  { value: 'all', label: '全部商品' },
] satisfies Array<{ value: ProductLifecycleStatus; label: string }>;
const productDrawerSections = [
  { key: 'basic', label: '详情', description: '名称、分类、状态' },
  { key: 'pricing', label: '定价', description: '多周期价格' },
  { key: 'interface', label: '接口设置', description: '上游商品绑定' },
  { key: 'config', label: '产品配置', description: '规格与可选项' },
];

const productColumns = computed<TableColumnData[]>(() => {
  const operation: TableColumnData = {
    dataIndex: 'operation',
    title: '操作',
    width: isMobile.value ? 60 : 168,
    fixed: 'right',
    align: 'center',
    slotName: 'operation',
  };
  // 只读角色没有商品操作权限：操作列三个分支都被 canManage 挡掉，
  // 渲染出来只会是一条空白列，手机端还会挤占本已紧张的列宽。
  // 桌面与手机统一：无权限时不渲染操作列。
  const showOperation = canManage.value;
  // 手机端只保留识别商品与决策所需的列：分类由左上角筛选入口与商品名承载，
  // 库存/现存属于后端运营指标，手机窄屏下先让给商品名与价格。
  // 列宽合计 ≈ 408px，配合 responsive.less 去掉 680px 最小宽度，
  // 主流手机宽度下不再横向滚动。
  if (isMobile.value) {
    return [
      { dataIndex: 'id', title: 'ID', width: 52 },
      { dataIndex: 'name', title: '商品', minWidth: 110, slotName: 'name' },
      { dataIndex: 'price', title: '月价格', width: 84, align: 'right', sorter: true, slotName: 'price' },
      { dataIndex: 'status', title: '状态', width: 66, align: 'center', slotName: 'status' },
      ...(showOperation ? [operation] : []),
    ];
  }
  return [
    { dataIndex: 'id', title: 'ID', width: 64 },
    { dataIndex: 'name', title: '商品', minWidth: 180, slotName: 'name' },
    { dataIndex: 'effective_product_group_full_name', title: '分类', minWidth: 120 },
    { dataIndex: 'price', title: '月价格', width: 120, align: 'right', sorter: true, slotName: 'price' },
    { dataIndex: 'stock', title: '库存', width: 80, align: 'right', sorter: true, slotName: 'stock' },
    { dataIndex: 'services_count', title: '现存', width: 80, align: 'right', sorter: true, slotName: 'services_count' },
    { dataIndex: 'status', title: '显示状态', width: 92, align: 'center', slotName: 'status' },
    ...(showOperation ? [operation] : []),
  ];
});

// 手机端「更多」下拉与桌面端三个按钮同源，避免两套操作逻辑分叉
function productRowActionOptions(row: ProductRecord): MobileRecordCardAction[] {
  if (row.is_deleted) {
    return [
      { label: '恢复', value: 'restore' },
      { label: '彻底删除', value: 'force-delete', theme: 'error' },
    ];
  }
  return [
    { label: '编辑', value: 'edit' },
    { content: Number(row.status) === 1 ? '隐藏' : '显示', value: 'toggle' },
    { label: '删除', value: 'delete', theme: 'error' },
  ];
}

function handleProductRowAction(row: ProductRecord, option: MobileRecordCardAction) {
  switch (option.value) {
    case 'restore':
      void handleRestoreProduct(row);
      break;
    case 'force-delete':
      void handleForceDeleteProduct(row);
      break;
    case 'toggle':
      void handleToggleProduct(row);
      break;
    case 'delete':
      handleDeleteProduct(row);
      break;
    case 'edit':
      router.push({ name: 'AdminProductEdit', params: { id: row.id } });
      break;
    default:
      break;
  }
}

const productRules = {
  display_name: [{ required: true, message: '请输入商品名称' }],
  selected_product_group_key: [{ required: true, message: '请选择所属分类' }],
};
const categoryRules = {
  name: [{ required: true, message: '请输入分类名称' }],
  product_type: [{ required: true, message: '请选择一级分类' }],
};

// --- Computeds ---
const productTypeOptions = computed(() => {
  if (productTypes.value.length) return productTypes.value;
  return [{ value: '', label: '全部商品', usage_count: productTotal.value }];
});
const productDrawerSectionValid = (key: string) => {
  switch (key) {
    case 'basic':
      return !!(productForm.display_name || productForm.selected_product_group_key);
    case 'pricing':
      return !!(productForm.monthly_price || productForm.quarterly_price || productForm.annually_price);
    case 'interface':
      return !!(productForm.supplier_id || productForm.upstream_product_id);
    case 'config':
      return productForm.config_options.length > 0;
    default:
      return false;
  }
};
const selectedProductTypeLabel = computed(() => {
  const current = productTypeOptions.value.find((item) => String(item.value) === String(catalogFilters.product_type));
  return current?.label || '全部商品';
});
const categoryProductTypeOptions = computed(() => {
  const options = productTypeOptions.value.filter((item) => String(item.value || '').trim());
  if (options.length) return options;
  return catalogFilters.product_type
    ? [{ value: catalogFilters.product_type, label: selectedProductTypeLabel.value }]
    : [];
});
const categoryTree = computed(() => buildCategoryTree(categoryOptions.value));
// 左树完整展示 一级 → 二级 → 三级 层级，一级节点即商品类型根节点
const displayCategoryTree = computed(() => categoryTree.value);
const filteredCategoryTree = computed(() =>
  filterCategoryTree(displayCategoryTree.value, categoryKeyword.value.trim().toLowerCase()),
);
const categoryTreeRows = computed(() =>
  flattenCategoryTreeRows(filteredCategoryTree.value, {
    expandedKeys: categoryExpandedKeys.value,
    keyword: categoryKeyword.value.trim(),
  }),
);
// 移动端抽屉保留 类型侧栏 + 该类型下二级树 的两段式形态
const scopedDisplayCategoryTree = computed(() => {
  const typeCode = String(catalogFilters.product_type || '').trim();
  if (!typeCode) return displayCategoryTree.value;
  const typeRoot = categoryTree.value.find((node) => String(node.item.first_product_group_code || '') === typeCode);
  return typeRoot ? toDisplayCategoryTree([typeRoot]) : [];
});
const mobileCategoryTreeRows = computed(() =>
  flattenCategoryTreeRows(
    filterCategoryTree(scopedDisplayCategoryTree.value, categoryKeyword.value.trim().toLowerCase()),
    { expandedKeys: categoryExpandedKeys.value, keyword: categoryKeyword.value.trim() },
  ),
);
const scopedCategoryOptions = computed(() => {
  const typeCode = String(catalogFilters.product_type || '').trim();
  if (!typeCode) return categoryOptions.value;
  return categoryOptions.value.filter((item) => String(item.first_product_group_code || '') === typeCode);
});
const selectableProductGroupOptions = computed(() =>
  scopedCategoryOptions.value.filter((item) => isSelectableProductGroup(item)),
);
const editingCategoryHasChildren = computed(() => {
  const current = editingCategory.value;
  if (!current) return false;
  if (Array.isArray(current.children) && current.children.length > 0) return true;
  return Number(current.children_count || 0) > 0;
});
const categoryDialogHeader = computed(() => {
  if (editingCategory.value) return '编辑分类';
  return creatingThirdCategoryParent.value ? '新建三级分类' : '新建二级分类';
});
const categoryParentFieldVisible = computed(() => {
  if (creatingThirdCategoryParent.value) return true;
  return Boolean(editingCategory.value && productGroupLevel(editingCategory.value) === 3);
});
const categoryProductTypeDisabled = computed(() => Boolean(creatingThirdCategoryParent.value));
const categoryParentSelectDisabled = computed(() => {
  if (creatingThirdCategoryParent.value) return true;
  return editingCategoryHasChildren.value || !categoryParentCategoryOptions.value.length;
});
const categoryParentCategoryOptions = computed(() => {
  const editingCategoryKey = editingCategory.value ? productGroupOptionKey(editingCategory.value) : '';
  const selectedFirstGroupCode = String(categoryForm.product_type || catalogFilters.product_type || '');

  return categoryOptions.value.filter((item) => {
    if (editingCategoryKey && productGroupOptionKey(item) === editingCategoryKey) return false;
    if (productGroupLevel(item) !== 2) return false;
    if (
      selectedFirstGroupCode &&
      String(item.first_product_group_code || '') &&
      String(item.first_product_group_code) !== selectedFirstGroupCode
    ) {
      return false;
    }
    return true;
  });
});
const selectedCategoryLabel = computed(() => {
  const selectedKey = String(catalogFilters.product_group_key || '');
  if (!selectedKey) return '全部分类';
  const category = findProductGroupByKey(categoryOptions.value, selectedKey);
  return category ? categoryDisplayName(category) : '全部分类';
});
function syncCategoryExpandedKeys(nodes: CategoryTreeNode[]) {
  const validKeys = new Set<string>();
  const defaultKeys = new Set<string>();
  const selectedKey = String(catalogFilters.product_group_key || '');
  const typeCode = String(catalogFilters.product_type || '').trim();

  function visit(node: CategoryTreeNode): boolean {
    const key = categoryIdKey(node.item);
    validKeys.add(key);
    const hasSelectedDescendant = node.children.some(visit);
    if (hasSelectedDescendant && node.children.length) defaultKeys.add(key);
    return hasSelectedDescendant || (selectedKey !== '' && key === selectedKey);
  }

  nodes.forEach((node) => visit(node));
  // 全量树下仅默认展开当前一级类型根节点，其余一级节点保持折叠
  if (typeCode) {
    const typeRoot = nodes.find((node) => String(node.item.first_product_group_code || '') === typeCode);
    if (typeRoot && typeRoot.children.length) defaultKeys.add(categoryIdKey(typeRoot.item));
  }

  const preserved = Array.from(categoryExpandedKeys.value).filter((key) => validKeys.has(key));
  categoryExpandedKeys.value = new Set([...defaultKeys, ...preserved]);
}

// 全量树下的默认选中：定位当前一级类型根节点，选中其首个可挂筛选的子分类；已选分类仍在该类型下时保留
function ensureCatalogSelection() {
  const typeCode = String(catalogFilters.product_type || '').trim();
  const typeRoot = typeCode
    ? categoryTree.value.find((node) => String(node.item.first_product_group_code || '') === typeCode)
    : null;
  if (!typeRoot) {
    catalogFilters.product_group_key = '';
    return;
  }

  const selectedKey = String(catalogFilters.product_group_key || '');
  const selectedNode = selectedKey ? findCategoryTreeNode([typeRoot], selectedKey) : null;
  catalogFilters.product_group_key = selectedNode
    ? categoryIdKey(firstDisplayCategoryNode(selectedNode))
    : categoryIdKey(firstDisplayCategoryNode(typeRoot));
}

function isCategoryExpanded(row: ProductCategoryRecord) {
  return categoryExpandedKeys.value.has(categoryIdKey(row));
}

function isCategoryRowActive(row: ProductCategoryRecord) {
  const selectedKey = String(catalogFilters.product_group_key || '');
  if (productGroupLevel(row) === 1) {
    // 一级节点即商品类型：未选中具体分类时按当前类型高亮
    return !selectedKey && String(row.first_product_group_code || '') === String(catalogFilters.product_type || '');
  }
  if (!selectedKey) return false;
  // 仅高亮精确选中的行，父节点不再显示选中背景，避免父子背景连成一片
  return categoryIdKey(row) === selectedKey;
}

function isCategoryRowParentOfSelected(row: ProductCategoryRecord) {
  const selectedKey = String(catalogFilters.product_group_key || '');
  if (!selectedKey || categoryIdKey(row) === selectedKey) return false;
  const node = findCategoryTreeNode(categoryTree.value, categoryIdKey(row));
  return Boolean(node?.children.length && findCategoryTreeNode(node.children, selectedKey));
}

function toggleCategoryExpanded(row: ProductCategoryRecord) {
  const next = new Set(categoryExpandedKeys.value);
  const key = categoryIdKey(row);
  if (next.has(key)) {
    next.delete(key);
  } else {
    next.add(key);
  }
  categoryExpandedKeys.value = next;
}

function getCategorySiblings(row: ProductCategoryRecord) {
  const typeCode = catalogFilters.product_type;
  const scopeKey = categoryScopeKey(row, typeCode);
  return categoryOptions.value.filter((item) => categoryScopeKey(item, typeCode) === scopeKey);
}

function getCategorySiblingIndex(row: ProductCategoryRecord) {
  return getCategorySiblings(row).findIndex((item) => String(item.id) === String(row.id));
}

function canMoveCategory(row: ProductCategoryRecord, direction: 'up' | 'down') {
  if (categoryKeyword.value.trim() || categorySortLoadingId.value) return false;
  const siblings = getCategorySiblings(row);
  const currentIndex = getCategorySiblingIndex(row);
  if (currentIndex < 0) return false;
  return direction === 'up' ? currentIndex > 0 : currentIndex < siblings.length - 1;
}

function categoryMenuOptions(row: ProductCategoryRecord): MobileRecordCardAction[] {
  const options: MobileRecordCardAction[] = [
    { label: '上移', value: 'up', disabled: !canMoveCategory(row, 'up') },
    { label: '下移', value: 'down', disabled: !canMoveCategory(row, 'down') },
  ];
  if (productGroupLevel(row) === 2) {
    options.push({ label: '新建三级分类', value: 'create-child', divider: true });
  }
  options.push(
    { label: '编辑', value: 'edit', divider: productGroupLevel(row) !== 2 },
    { label: '删除', value: 'delete', theme: 'error' },
  );
  return options;
}

function handleCategoryMenuClick(row: ProductCategoryRecord, option: MobileRecordCardAction) {
  const action = String(option.value || '');
  if (action === 'up' || action === 'down') {
    void handleMoveCategory(row, action);
    return;
  }
  if (action === 'create-child') {
    openThirdCategoryDialog(row);
    return;
  }
  if (action === 'edit') {
    openCategoryDialog(row);
    return;
  }
  if (action === 'delete') {
    void handleDeleteCategory(row);
  }
}

function handleCategoryProductTypeChange(value: unknown) {
  const selectedParent = categoryOptions.value.find(
    (item) => productGroupLevel(item) === 2 && String(productGroupEffectiveId(item)) === String(categoryForm.parent_id),
  );
  if (selectedParent && String(selectedParent.first_product_group_code || '') !== String(value || '')) {
    categoryForm.parent_id = '';
  }
}

function resolveFirstProductGroupId(firstGroupCode: string) {
  const selectedType = categoryProductTypeOptions.value.find((item) => String(item.value) === String(firstGroupCode));
  return selectedType?.first_product_group_id || null;
}

function resolveSelectedParentCategory() {
  const parentId = String(categoryForm.parent_id || '');
  if (!parentId) return null;
  return (
    categoryOptions.value.find(
      (item) => productGroupLevel(item) === 2 && String(productGroupEffectiveId(item)) === parentId,
    ) || null
  );
}

// --- Data loading ---

async function loadCategories() {
  const requestVersion = ++categoryRequestVersion;
  categoryLoading.value = true;
  try {
    // 一次性加载全量分类树，一级节点在左树中作为商品类型根节点展示
    const response = await productApi.categories();
    if (requestVersion !== categoryRequestVersion) return;

    categoryOptions.value = flattenCategories(response.tree);
    ensureCatalogSelection();
    syncCategoryExpandedKeys(displayCategoryTree.value);
  } catch (error) {
    if (requestVersion !== categoryRequestVersion) return;
    categoryOptions.value = [];
    categoryExpandedKeys.value = new Set();
    Message.error(errorMessage(error, '加载商品分类失败'));
  } finally {
    if (requestVersion === categoryRequestVersion) categoryLoading.value = false;
  }
}

async function handleMoveCategory(row: ProductCategoryRecord, direction: 'up' | 'down') {
  if (!canMoveCategory(row, direction)) return;

  const siblings = getCategorySiblings(row);
  const currentIndex = getCategorySiblingIndex(row);
  const reference = siblings[direction === 'up' ? currentIndex - 1 : currentIndex + 1];
  if (!reference) return;

  const nextSiblings = [...siblings];
  const targetIndex = direction === 'up' ? currentIndex - 1 : currentIndex + 1;
  [nextSiblings[currentIndex], nextSiblings[targetIndex]] = [nextSiblings[targetIndex], nextSiblings[currentIndex]];
  const level = productGroupLevel(row);
  const payload: Record<string, unknown> = {
    effective_product_group_level: level,
  };
  if (level === 1) {
    payload.first_product_group_ids = nextSiblings.map(productGroupEffectiveId);
  } else if (level === 2) {
    payload.first_product_group_id = row.first_product_group_id;
    payload.second_product_group_ids = nextSiblings.map(productGroupEffectiveId);
  } else {
    payload.second_product_group_id = row.second_product_group_id;
    payload.third_product_group_ids = nextSiblings.map(productGroupEffectiveId);
  }

  categorySortLoadingId.value = `${row.id}:${direction}`;
  try {
    await productApi.reorderCategory(payload);
    Message.success('分类排序已更新');
    await reloadCatalogData();
  } catch (error) {
    Message.error(errorMessage(error, '更新分类排序失败'));
  } finally {
    categorySortLoadingId.value = '';
  }
}

function shouldAutoRevealDeletedProducts(row: ProductCategoryRecord | null) {
  if (!row || catalogFilters.lifecycle_status !== 'active') return false;
  return categoryActiveProductCount(row) === 0 && categoryTotalProductCount(row) > 0;
}

async function loadProducts() {
  const requestVersion = ++productRequestVersion;
  const productType = String(catalogFilters.product_type || '').trim();
  productLoading.value = true;
  try {
    const selectedGroup = findProductGroupByKey(categoryOptions.value, catalogFilters.product_group_key);
    if (shouldAutoRevealDeletedProducts(selectedGroup)) {
      catalogFilters.lifecycle_status = 'all';
      Message.info('当前分类仅包含已删除商品，已自动切换到“全部商品”');
    }
    const response = await productApi.list({
      keyword: catalogFilters.keyword,
      first_product_group_code: productType,
      status: catalogFilters.status,
      lifecycle_status: catalogFilters.lifecycle_status,
      ...productGroupPayload(selectedGroup),
      ...(productSort.value.sortBy
        ? { sort_by: productSort.value.sortBy, sort_order: productSort.value.descending ? 'desc' : 'asc' }
        : {}),
      page: productPage.value,
      page_size: productPageSize.value,
    });
    if (requestVersion !== productRequestVersion || productType !== catalogFilters.product_type) return;
    products.value = Array.isArray(response.list) ? response.list : [];
    selectedProductKeys.value = [];
    productTotal.value = Number(response.total || 0);
    productPage.value = Number(response.page || productPage.value);
    productPageSize.value = Number(response.page_size || productPageSize.value);
  } catch (error) {
    if (requestVersion !== productRequestVersion || productType !== catalogFilters.product_type) return;
    products.value = [];
    selectedProductKeys.value = [];
    productTotal.value = 0;
    Message.error(errorMessage(error, '加载商品列表失败'));
  } finally {
    if (requestVersion === productRequestVersion) productLoading.value = false;
  }
}

async function reloadCatalogData() {
  await loadCategories();
  await loadProducts();
}
// --- Event handlers ---
function handleProductTypeChange(value: string) {
  catalogFilters.product_type = value;
  catalogFilters.product_group_key = '';
  selectedProductKeys.value = [];
  productPage.value = 1;
  syncCategoryExpandedKeys(displayCategoryTree.value);
  void loadProducts();
}

function handleMobileProductTypeChange(value: string) {
  handleProductTypeChange(value);
}

function handleCategorySelect(row: ProductCategoryRecord) {
  // 一级节点等价于原商品类型切换：展示该类型下全部商品
  if (productGroupLevel(row) === 1) {
    handleProductTypeChange(String(row.first_product_group_code || '').trim());
    return;
  }
  const node = findCategoryTreeNode(categoryTree.value, categoryIdKey(row));
  const target = node ? firstDisplayCategoryNode(node) : row;
  const targetKey = categoryIdKey(target);
  if (String(catalogFilters.product_group_key || '') === targetKey) return;
  catalogFilters.product_group_key = targetKey;
  productPage.value = 1;
  void loadProducts();
}

function handleMobileCategorySelect(row: ProductCategoryRecord) {
  handleCategorySelect(row);
  mobileCatalogDrawerVisible.value = false;
}

function handleCatalogSearch() {
  productPage.value = 1;
  void loadProducts();
}

function handleCatalogReset() {
  catalogFilters.keyword = '';
  catalogFilters.status = '';
  catalogFilters.lifecycle_status = 'active';
  productPage.value = 1;
  void loadProducts();
}

// Arco 的 row-selection 分别派发单行 select 与表头 select-all，两者都写回同一份 keys。
function handleProductSelect(rowKeys: Array<string | number>, rowKey: string | number) {
  // Arco 的 select 事件给的是「当前全部已选 keys」，直接采用，避免本地集合与表格状态分叉
  selectedProductKeys.value = [...rowKeys];
  void rowKey;
}

function handleProductSelectAll(selected: boolean) {
  selectedProductKeys.value = selected ? products.value.map((item) => item.id) : [];
}

function clearProductSelection() {
  selectedProductKeys.value = [];
}

function selectedProductRows() {
  return products.value.filter((row) => selectedProductKeys.value.some((key) => String(key) === String(row.id)));
}

function openSplitProductDialog() {
  const targetRows = selectedProductRows();
  if (!targetRows.length) {
    Message.warning('请先选择需要拆分的商品');
    return;
  }

  splitDialogRef.value?.open(targetRows.map((row) => row.id));
}

function openBatchCategoryDialog() {
  const targetRows = selectedProductRows();
  if (!targetRows.length) {
    Message.warning('请先选择商品');
    return;
  }

  batchCategoryDialogRef.value?.open(targetRows.map((row) => row.id));
}

async function handleBatchCategoryDone() {
  selectedProductKeys.value = [];
  await reloadCatalogData();
}

function openProvisionHostnameDialog() {
  const targetRows = selectedProductRows();
  if (!targetRows.length) {
    Message.warning('请先选择商品');
    return;
  }

  provisionHostnameDialogRef.value?.open(targetRows);
}

async function handleProvisionHostnameDone() {
  selectedProductKeys.value = [];
  await loadProducts();
}

async function handleSplitProductsDone() {
  selectedProductKeys.value = [];
  await reloadCatalogData();
}

function handleProductPageChange(pageInfo: { current: number; pageSize: number; total: number }) {
  productPage.value = pageInfo.current;
  productPageSize.value = pageInfo.pageSize;
  void loadProducts();
}

function handleProductSortChange(value: unknown) {
  const sort = (Array.isArray(value) ? value[0] : value) as { sortBy?: unknown; descending?: unknown } | undefined;
  productSort.value = {
    sortBy: String(sort?.sortBy ?? '').trim(),
    descending: sort?.descending === true,
  };
  productPage.value = 1;
  void loadProducts();
}

function syncProductPricingCycles(planValue?: unknown) {
  const planKey = String(planValue || productPricingPlan.value || 'standard');
  const plan = productPricingPlanOptions.find((item) => item.value === planKey) || productPricingPlanOptions[0];
  const monthly = Number(productForm.monthly_price || 0);

  if (monthly <= 0) {
    Message.warning('请先填写月付价格');
    return;
  }

  productPricingPlan.value = plan.value;
  productForm.quarterly_price = roundPricingAmount(monthly * plan.ratios.quarterly);
  productForm.semiannually_price = roundPricingAmount(monthly * plan.ratios.semiannually);
  productForm.annually_price = roundPricingAmount(monthly * plan.ratios.annually);
  Message.success('已同步其他计费周期价格');
}

function roundPricingAmount(value: number) {
  return Number(value.toFixed(2));
}

function hasPositiveProductPrice() {
  return [
    productForm.monthly_price,
    productForm.quarterly_price,
    productForm.semiannually_price,
    productForm.annually_price,
  ].some((value) => Number(value || 0) > 0);
}

function closeProductDrawer() {
  productDialogVisible.value = false;
}

function setProductDrawerSection(key: string) {
  activeProductDrawerSection.value = key;
}

function resolveProductCustomDisplayNamePayload() {
  const value = String(productForm.display_name || '').trim();
  if (!value) return null;

  const defaultDisplayName = String(productForm.product_spec_display || '').trim();
  return defaultDisplayName && value === defaultDisplayName ? null : value;
}

async function submitProduct() {
  const validateResult = await productFormRef.value?.validate?.();
  if (validateResult && Object.keys(validateResult).length) return;
  if (!hasPositiveProductPrice()) {
    activeProductDrawerSection.value = 'pricing';
    Message.warning('请至少填写一个大于 0 的计费周期价格');
    return;
  }
  productSubmitting.value = true;
  try {
    const payload = {
      custom_display_name: resolveProductCustomDisplayNamePayload(),
      ...productGroupPayload(findProductGroupByKey(categoryOptions.value, productForm.selected_product_group_key)),
      pricing: {
        monthly: productForm.monthly_price,
        quarterly: productForm.quarterly_price,
        semiannually: productForm.semiannually_price,
        annually: productForm.annually_price,
      },
      auto_setup: productForm.auto_setup,
      status: productForm.status,
      upstream_binding: {
        supplier_id: productForm.supplier_id || undefined,
        upstream_product_id: productForm.upstream_product_id || undefined,
      },
      config_options: serializeConfigOptions(productForm.config_options),
    };
    if (editingProduct.value?.id) {
      await productApi.update(editingProduct.value.id, payload);
      Message.success('商品已更新');
    } else {
      await productApi.create(payload);
      Message.success('商品已创建');
    }
    productDialogVisible.value = false;
    await loadProducts();
  } catch (error) {
    Message.error(errorMessage(error, '保存商品失败'));
  } finally {
    productSubmitting.value = false;
  }
}

async function handleToggleProduct(row: ProductRecord) {
  const newStatus = Number(row.status) !== 1;
  const actionLabel = newStatus ? '显示' : '隐藏';
  const dialog = Modal.confirm({
    title: `${actionLabel}商品`,
    content: `确定${actionLabel}「${row.display_name || row.name || row.id}」吗？${newStatus ? '' : '隐藏后前台不显示，可在筛选中找回。'}`,
    okText: '确定',
    cancelText: '取消',
    async onOk() {
      productActionLoading.value = row.id;
      try {
        await productApi.toggleStatus(row.id, newStatus);
        Message.success({ content: `商品已${actionLabel}`, duration: 3000 });
        dialog.close();
        await loadProducts();
      } catch (error) {
        Message.error(errorMessage(error, '更新状态失败'));
      } finally {
        productActionLoading.value = null;
      }
    },
  });
}

function handleDeleteProduct(row: ProductRecord) {
  const dialog = Modal.confirm({
    title: '删除商品',
    content: `确认删除「${row.display_name || row.name || row.id}」吗？${Number(row.active_services_count ?? row.services_count ?? 0) > 0 ? ` 该商品下有 ${row.active_services_count ?? row.services_count} 个现存服务，删除后可能影响已开通实例。` : ''}`,
    okText: '确定',
    cancelText: '取消',
    async onOk() {
      productActionLoading.value = row.id;
      try {
        await productApi.delete(row.id);
        Message.success({ content: '商品已删除', duration: 3000 });
        dialog.close();
        if (catalogFilters.lifecycle_status === 'all') {
          Message.info('当前筛选为“全部商品”，已删除商品仍会显示在列表中');
        }
        await loadProducts();
      } catch (error) {
        Message.error(errorMessage(error, '删除商品失败'));
      } finally {
        productActionLoading.value = null;
      }
    },
  });
}

function handleRestoreProduct(row: ProductRecord) {
  const dialog = Modal.confirm({
    title: '恢复商品',
    content: `确认恢复《${row.display_name || row.name || row.id}》吗？`,
    okText: '确定',
    cancelText: '取消',
    async onOk() {
      productActionLoading.value = `restore:${row.id}`;
      try {
        await productApi.restore(row.id);
        Message.success('商品已恢复');
        dialog.close();
        await loadProducts();
      } catch (error) {
        Message.error(errorMessage(error, '恢复商品失败'));
      } finally {
        productActionLoading.value = null;
      }
    },
  });
}

function handleForceDeleteProduct(row: ProductRecord) {
  const dialog = Modal.confirm({
    title: '彻底删除商品',
    content: `确认彻底删除《${row.display_name || row.name || row.id}》吗？该操作不可恢复。`,
    okText: '确定',
    cancelText: '取消',
    async onOk() {
      productActionLoading.value = `force:${row.id}`;
      try {
        await productApi.forceDelete(row.id);
        Message.success('商品已彻底删除');
        dialog.close();
        await loadProducts();
      } catch (error) {
        Message.error(errorMessage(error, '彻底删除商品失败'));
      } finally {
        productActionLoading.value = null;
      }
    },
  });
}

function openSecondCategoryDialog() {
  openCategoryDialog();
}

function openThirdCategoryDialog(parent: ProductCategoryRecord) {
  openCategoryDialog(undefined, parent);
}

function openCategoryDialog(row?: ProductCategoryRecord, thirdCategoryParent?: ProductCategoryRecord) {
  editingCategory.value = row || null;
  creatingThirdCategoryParent.value = !row && thirdCategoryParent ? thirdCategoryParent : null;
  const level = row ? productGroupLevel(row) : thirdCategoryParent ? 3 : 2;
  const parentFirstGroupCode = thirdCategoryParent?.first_product_group_code || '';
  Object.assign(categoryForm, {
    name: row?.name || row?.label || '',
    product_type: String(
      row?.first_product_group_code ||
        parentFirstGroupCode ||
        catalogFilters.product_type ||
        categoryProductTypeOptions.value[0]?.value ||
        '',
    ),
    parent_id: level === 3 ? row?.second_product_group_id || productGroupEffectiveId(thirdCategoryParent) || '' : '',
    slogan: String(row?.slogan || ''),
    sort_order: Number(row?.sort_order || 0),
    is_visible: Number(row?.is_visible ?? 1),
  });
  categoryDialogVisible.value = true;
}

async function submitCategory(): Promise<boolean> {
  const validateResult = await categoryFormRef.value?.validate?.();
  if (validateResult && Object.keys(validateResult).length) return false;
  categorySubmitting.value = true;
  try {
    const firstGroupCode = categoryForm.product_type || catalogFilters.product_type || '';
    let firstProductGroupId = resolveFirstProductGroupId(firstGroupCode);
    const selectedParent = resolveSelectedParentCategory();
    const targetLevel = editingCategory.value
      ? productGroupLevel(editingCategory.value)
      : creatingThirdCategoryParent.value
        ? 3
        : 2;
    if (targetLevel === 2 && !firstProductGroupId) {
      await loadProductTypes();
      firstProductGroupId = resolveFirstProductGroupId(firstGroupCode);
    }
    if (targetLevel === 2 && !firstProductGroupId) {
      Message.warning('一级分类数据未同步，请刷新一级分类后重试');
      return false;
    }
    if (targetLevel === 3 && !selectedParent) {
      Message.warning('请选择二级分类父级');
      return false;
    }
    const payload: Record<string, unknown> = {
      name: categoryForm.name,
      effective_product_group_level: targetLevel,
      first_product_group_id: targetLevel === 2 ? firstProductGroupId || undefined : undefined,
      first_product_group_code: targetLevel === 1 ? firstGroupCode || undefined : undefined,
      product_type:
        targetLevel === 1
          ? normalizeBusinessProductType(
              categoryProductTypeOptions.value.find((item) => String(item.value) === String(firstGroupCode))
                ?.product_type,
            )
          : undefined,
      second_product_group_id: targetLevel === 3 ? productGroupEffectiveId(selectedParent) || undefined : undefined,
      slogan: categoryForm.slogan,
      sort_order: categoryForm.sort_order,
      is_visible: categoryForm.is_visible,
    };
    if (editingCategory.value?.id) {
      await productApi.updateCategory(productGroupEffectiveId(editingCategory.value), payload);
      Message.success('分类已更新');
    } else {
      await productApi.createCategory(payload);
      Message.success('分类已创建');
    }
    await reloadCatalogData();
    return true;
  } catch (error) {
    Message.error(errorMessage(error, '保存分类失败'));
    return false;
  } finally {
    categorySubmitting.value = false;
  }
}

function handleDeleteCategory(row: ProductCategoryRecord) {
  const dialog = Modal.confirm({
    title: '删除分类',
    content: `确认删除「${row.name || row.label || row.id}」吗？`,
    okText: '确定',
    cancelText: '取消',
    async onOk() {
      categorySubmitting.value = true;
      try {
        await productApi.deleteCategory(productGroupEffectiveId(row), {
          effective_product_group_level: productGroupLevel(row),
        });
        Message.success('分类已删除');
        dialog.close();
        if (catalogFilters.product_group_key === categoryIdKey(row)) {
          catalogFilters.product_group_key = '';
        }
        await reloadCatalogData();
      } catch (error) {
        Message.error(errorMessage(error, '删除分类失败'));
      } finally {
        categorySubmitting.value = false;
      }
    },
  });
}

// --- Init ---
// 顺序不能变成并发：loadProductTypes 会回填 catalogFilters.product_type，而
// loadCategories 末尾的 ensureCatalogSelection 要基于这个值派生 product_group_key。
// 两者并发时谁先返回不确定，先返回的分类树会按空 product_type 算出空的分组键，
// 首屏商品列表可能按错误分类过滤。列表则必须等这两个都完成后才能请求。
async function loadCatalog() {
  await loadProductTypes();
  await loadCategories();
  await loadProducts();
}

onMounted(() => {
  void loadCatalog();
});
</script>
