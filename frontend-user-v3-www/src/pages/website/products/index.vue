<template>
  <!-- data-mobile-view：手机端主容器形态标记（form）。商品页在手机上以纵向表单
       一列排列配置项，桌面端不渲染该属性。 -->
  <div
    class="shop-wrap"
    :class="{ 'shop-wrap--no-product': !selectedProduct }"
    :data-mobile-view="isPhone ? 'form' : undefined"
  >
    <div class="shop-body">
      <!-- 主配置流：与同类 IDC 配置页同构——左侧 92px 区块标签列 + 右侧内容，
           自上而下依次是地区 / 可用区 / 产品说明 / 套餐 / 其余配置项。 -->
      <div class="shop-main">
        <!-- 页面标题视觉隐藏：产品页是目录型界面，视觉层级由各区块标签
             与配置区标题承担，再叠一个大标题会挤掉首屏配置区。
             h1 仍保留在无障碍树里，读屏与 SEO 有明确页面主题。 -->
        <h1 class="sr-only">产品与服务 - 配置选型与报价</h1>

        <!-- 地区：横向选项块（按钮网格），手机端同样直接点选，不再走抽屉。
             即使当前类型下没有任何分组也保留这一行（显示占位文案），
             否则整行消失会让用户以为页面缺了一块。 -->
        <div class="qj-row">
          <div class="qj-label">地区</div>
          <div class="qj-content">
            <div v-if="rootGroups.length" class="qj-chips">
              <button
                v-for="group in rootGroups"
                :key="group.id"
                type="button"
                class="qj-chip"
                :class="{ active: activeGroupId === group.id }"
                :aria-pressed="activeGroupId === group.id"
                @click="handleDesktopGroupChange(group.id)"
              >
                {{ group.name }}
              </button>
            </div>
            <span v-else class="qj-static">暂无地区</span>
          </div>
        </div>

        <!-- 可用区 -->
        <div v-if="childGroups.length" class="qj-row">
          <div class="qj-label">可用区</div>
          <div class="qj-content">
            <div class="qj-chips">
              <button
                v-for="group in childGroups"
                :key="group.id"
                type="button"
                class="qj-chip"
                :class="{ active: activeChildId === group.id }"
                :aria-pressed="activeChildId === group.id"
                @click="handleDesktopChildChange(group.id)"
              >
                {{ group.name }}
              </button>
            </div>
          </div>
        </div>

        <!-- 产品说明：提示条形态（斜切浅蓝徽标 + 一行文案），与参考站同构；
             文案来自管理端产品分类的「产品说明」（slogan），为空时整条不渲染 -->
        <div v-if="selectedProduct && productIntroText" class="config-notice">
          <div class="config-notice__badge">
            <strong>产品说明</strong>
          </div>
          <p class="config-notice__copy">{{ productIntroText }}</p>
        </div>

        <!-- 手机端：产品规格入口（桌面由下方套餐表承担；有卡片表时不再重复渲染） -->
        <div
          v-if="isMobile && visibleProducts.length && !desktopMachineSpecRows.length"
          class="qj-row qj-row--mobile-picker"
        >
          <div class="qj-label">产品规格</div>
          <div class="qj-content">
            <button
              type="button"
              class="mobile-picker-trigger"
              @click="openMobileSpecPicker"
            >
              <span>{{ mobileSpecPickerLabel || "请选择产品规格" }}</span>
              <svg
                viewBox="0 0 12 12"
                fill="none"
                width="12"
                height="12"
                aria-hidden="true"
              >
                <path
                  d="M3 4.5l3 3 3-3"
                  stroke="currentColor"
                  stroke-width="1.5"
                  stroke-linecap="round"
                  stroke-linejoin="round"
                />
              </svg>
            </button>
          </div>
        </div>

        <!-- 商品配置区 -->
        <t-loading v-if="selectedProduct" :loading="configLoading" size="small">
          <div class="config-area">
            <!-- 套餐：桌面与手机都出表（表自身横向滚动） -->
            <div class="config-block" v-if="machineConfigs.length">
              <h2 class="config-block-title">套餐</h2>
              <div
                v-if="desktopMachineSpecRows.length"
                class="desktop-machine-spec-panel"
              >
                <!-- 图例：卡片右下角的立体图标不带文字，用同款小圆点把映射关系说清楚，
                     新用户不用猜颜色含义 -->
                <p v-if="hasStockHint" class="machine-spec-legend">
                  <span class="machine-spec-legend__item">
                    <span
                      class="machine-spec-legend__dot is-low"
                      aria-hidden="true"
                    ></span>
                    低库存
                  </span>
                  <span class="machine-spec-legend__item">
                    <span
                      class="machine-spec-legend__dot is-sold"
                      aria-hidden="true"
                    ></span>
                    已售罄
                  </span>
                </p>
                <div class="desktop-machine-table-scroll">
                  <!-- 表格语义要成对：只有 role="row"/"columnheader" 而没有 role="table"
                       容器时，读屏不会把它当表格，列标题也不会关联到单元格 -->
                  <div
                    class="desktop-machine-table"
                    role="table"
                    aria-label="机型规格"
                  >
                    <div class="desktop-machine-table-head" role="row">
                      <span
                        class="machine-spec-cell machine-spec-cell--name"
                        role="columnheader"
                        >实例规格</span
                      >
                      <span
                        class="machine-spec-cell machine-spec-cell--sortable"
                        role="columnheader"
                        :aria-sort="
                          machineSpecSort.key === 'cpu'
                            ? machineSpecSort.direction === 'asc'
                              ? 'ascending'
                              : 'descending'
                            : 'none'
                        "
                      >
                        <span>vCPU</span>
                        <span
                          class="machine-spec-sort-controls"
                          aria-label="vCPU 排序"
                        >
                          <button
                            type="button"
                            class="machine-spec-sort-btn"
                            :class="{
                              active:
                                machineSpecSort.key === 'cpu' &&
                                machineSpecSort.direction === 'asc',
                            }"
                            aria-label="vCPU 从小到大排序"
                            @click="setMachineSpecSort('cpu', 'asc')"
                          >
                            <CaretUpIcon />
                          </button>
                          <button
                            type="button"
                            class="machine-spec-sort-btn"
                            :class="{
                              active:
                                machineSpecSort.key === 'cpu' &&
                                machineSpecSort.direction === 'desc',
                            }"
                            aria-label="vCPU 从大到小排序"
                            @click="setMachineSpecSort('cpu', 'desc')"
                          >
                            <CaretDownIcon />
                          </button>
                        </span>
                      </span>
                      <span
                        class="machine-spec-cell machine-spec-cell--sortable"
                        role="columnheader"
                        :aria-sort="
                          machineSpecSort.key === 'memory'
                            ? machineSpecSort.direction === 'asc'
                              ? 'ascending'
                              : 'descending'
                            : 'none'
                        "
                      >
                        <span>内存</span>
                        <span
                          class="machine-spec-sort-controls"
                          aria-label="内存排序"
                        >
                          <button
                            type="button"
                            class="machine-spec-sort-btn"
                            :class="{
                              active:
                                machineSpecSort.key === 'memory' &&
                                machineSpecSort.direction === 'asc',
                            }"
                            aria-label="内存从小到大排序"
                            @click="setMachineSpecSort('memory', 'asc')"
                          >
                            <CaretUpIcon />
                          </button>
                          <button
                            type="button"
                            class="machine-spec-sort-btn"
                            :class="{
                              active:
                                machineSpecSort.key === 'memory' &&
                                machineSpecSort.direction === 'desc',
                            }"
                            aria-label="内存从大到小排序"
                            @click="setMachineSpecSort('memory', 'desc')"
                          >
                            <CaretDownIcon />
                          </button>
                        </span>
                      </span>
                      <span
                        class="machine-spec-cell machine-spec-cell--processor"
                        role="columnheader"
                        >处理器</span
                      >
                      <span class="machine-spec-cell" role="columnheader"
                        >主频/睿频</span
                      >
                      <span
                        class="machine-spec-cell machine-spec-cell--price machine-spec-cell--sortable"
                        role="columnheader"
                        :aria-sort="
                          machineSpecSort.key === 'price'
                            ? machineSpecSort.direction === 'asc'
                              ? 'ascending'
                              : 'descending'
                            : 'none'
                        "
                      >
                        <span>基础价格</span>
                        <span
                          class="machine-spec-sort-controls"
                          aria-label="基础价格排序"
                        >
                          <button
                            type="button"
                            class="machine-spec-sort-btn"
                            :class="{
                              active:
                                machineSpecSort.key === 'price' &&
                                machineSpecSort.direction === 'asc',
                            }"
                            aria-label="基础价格从小到大排序"
                            @click="setMachineSpecSort('price', 'asc')"
                          >
                            <CaretUpIcon />
                          </button>
                          <button
                            type="button"
                            class="machine-spec-sort-btn"
                            :class="{
                              active:
                                machineSpecSort.key === 'price' &&
                                machineSpecSort.direction === 'desc',
                            }"
                            aria-label="基础价格从大到小排序"
                            @click="setMachineSpecSort('price', 'desc')"
                          >
                            <CaretDownIcon />
                          </button>
                        </span>
                      </span>
                    </div>
                    <button
                      v-for="row in desktopMachineSpecRows"
                      :key="row.id"
                      v-memo="[row]"
                      type="button"
                      class="desktop-machine-table-row"
                      role="row"
                      :class="{ active: row.active, 'is-sold-out': row.soldOut }"
                      :aria-selected="row.active"
                      :aria-disabled="row.soldOut ? 'true' : undefined"
                      :tabindex="row.soldOut ? -1 : undefined"
                      @click="handleDesktopSpecRowClick(row)"
                    >
                      <span
                        class="machine-spec-cell machine-spec-cell--name"
                        role="cell"
                      >
                        <span class="machine-spec-radio" aria-hidden="true"></span>
                        <span class="machine-spec-name-wrap">
                          <span class="machine-spec-name">{{ row.name }}</span>
                          <!-- 库存状态不再用文字标签：右下角一枚低图层 3D 图标表达，
                               文字只留给读屏（见下方 sr-only 与 .machine-spec-stock-orb） -->
                          <span v-if="row.stockTag" class="sr-only">{{ row.stockTag }}</span>
                        </span>
                      </span>
                      <!-- 规格明细：桌面用 display:contents 让四个单元格直接落进表格网格；
                           手机端整组换行成卡片第二行（见 page.scss 的移动断点） -->
                      <span class="machine-spec-meta" role="presentation">
                        <span
                          class="machine-spec-cell machine-spec-cell--cpu"
                          role="cell"
                          >{{ row.cpuText }}</span
                        >
                        <span
                          class="machine-spec-cell machine-spec-cell--memory"
                          role="cell"
                          >{{ row.memoryText }}</span
                        >
                        <span
                          class="machine-spec-cell machine-spec-cell--processor"
                          role="cell"
                          >{{ row.processorLabel }}</span
                        >
                        <span
                          class="machine-spec-cell machine-spec-cell--freq"
                          role="cell"
                          >{{ row.frequencyText }}</span
                        >
                      </span>
                      <span
                        class="machine-spec-cell machine-spec-cell--price"
                        role="cell"
                        >{{ row.basePriceText }}</span
                      >
                      <!-- 库存状态图标：绝对定位在卡片右下角、图层压在文字下方；
                           桌面端悬停时原生 tooltip 补充说明 -->
                      <span
                        v-if="row.stockTag"
                        class="machine-spec-stock-orb"
                        :class="row.soldOut ? 'is-sold' : 'is-low'"
                        :title="
                          row.soldOut
                            ? '已售罄，暂不可购买'
                            : '低库存，售完即止'
                        "
                        aria-hidden="true"
                      ></span>
                    </button>
                  </div>
                </div>
              </div>
              <div v-else class="spec-rows">
                <template v-for="cfg in machineConfigs" :key="cfg.key">
                  <MobileRangePicker
                    v-if="cfg.isNumber"
                    v-model="configForm[cfg.key + '_num']"
                    :label="cfg.label"
                    :min="cfg.min ?? 1"
                    :max="cfg.max ?? 9999"
                  />
                  <div v-else class="spec-row">
                    <span class="spec-label">{{ cfg.label }}</span>
                    <div class="opt-row" v-if="cfg.options.length > 1">
                      <button
                        v-for="opt in cfg.options"
                        :key="opt.id"
                        type="button"
                        class="opt-btn"
                        :class="{ active: configForm[cfg.key] === opt.id }"
                        @click="configForm[cfg.key] = opt.id"
                      >
                        {{ opt.label }}
                      </button>
                    </div>
                    <span v-else class="spec-fixed">{{
                      cfg.options[0]?.label
                    }}</span>
                  </div>
                </template>
              </div>
            </div>

            <!-- 操作系统（含系统盘 / 数据盘等附加配置）：排在套餐之后，
                 先选规格再选系统，与同类配置页的决策顺序一致 -->
            <div v-if="osConfig" class="config-block">
              <h2 class="config-block-title">系统安装</h2>
              <div class="os-section">
                <div class="qj-subrow">
                  <span class="qj-sublabel">系统</span>
                  <div v-if="osGroups.length" class="os-cards">
                    <div
                      v-for="os in osGroups"
                      :key="os.id"
                      class="os-card"
                      :class="{ active: configForm.os_group === os.id }"
                    >
                      <button
                        type="button"
                        class="os-card-pick"
                        :aria-pressed="configForm.os_group === os.id"
                        @click="selectOsGroup(os)"
                      >
                        <span class="os-card-head">
                          <img
                            v-if="os.icon"
                            :src="os.icon"
                            :alt="os.label"
                            class="os-logo-img"
                            width="28"
                            height="28"
                            loading="lazy"
                            decoding="async"
                          />
                          <span v-else class="os-logo">{{
                            os.label.slice(0, 2)
                          }}</span>
                          <span class="os-label-name">{{ os.label }}</span>
                        </span>
                      </button>

                      <!-- 手机端：选中的系统卡内直接下拉选版本（对齐参考站）；
                           桌面仍用下方独立的一行版本按钮 -->
                      <t-select
                        v-if="
                          isMobile &&
                          configForm.os_group === os.id &&
                          os.versions?.length
                        "
                        class="os-version-select"
                        size="small"
                        :value="configForm.os || undefined"
                        :options="osVersionSelectOptions(os)"
                        @change="configForm.os = $event"
                      />
                      <!-- 手机端未选中的系统：不显示版本占位框，整卡灰化，点卡头即选中（版本取第一个） -->
                      <div v-else-if="!isMobile" class="os-card-ver">
                        <span v-if="configForm.os_group === os.id">{{
                          currentOsVersionLabel
                        }}</span>
                        <span v-else class="os-placeholder">选择版本</span>
                      </div>

                      <span
                        class="os-check-mark"
                        v-if="configForm.os_group === os.id"
                        >✓</span
                      >
                    </div>
                  </div>
                  <div v-else class="spec-fixed">
                    当前商品未提供可切换的系统版本
                  </div>
                </div>
                <div
                  class="qj-subrow"
                  v-if="!isMobile && currentOsGroup?.versions?.length"
                >
                  <span class="qj-sublabel">版本</span>
                  <!-- 桌面：版本按钮组全量展示；手机端在选中的系统卡内用下拉选择 -->
                  <div class="os-ver-btns">
                    <button
                      v-for="ver in currentOsGroup.versions"
                      :key="ver.id"
                      type="button"
                      class="ver-btn"
                      :class="{ active: configForm.os === ver.id }"
                      @click="configForm.os = ver.id"
                    >
                      {{ ver.label }}
                    </button>
                  </div>
                </div>

                <!-- 系统盘 / 数据盘等附加配置：与「系统 / 版本」同一组子行 -->
                <div
                  v-for="cfg in desktopMachineExtraConfigs"
                  :key="`dx-${cfg.key}`"
                  class="qj-subrow"
                >
                  <span class="qj-sublabel">{{ cfg.label }}</span>
                  <MobileRangePicker
                    v-if="cfg.isNumber"
                    v-model="configForm[cfg.key + '_num']"
                    label=""
                    :min="cfg.min ?? 1"
                    :max="cfg.max ?? 9999"
                  />
                  <div class="opt-row" v-else-if="cfg.options.length > 1">
                    <button
                      v-for="opt in cfg.options"
                      :key="opt.id"
                      type="button"
                      class="opt-btn"
                      :class="{ active: configForm[cfg.key] === opt.id }"
                      @click="configForm[cfg.key] = opt.id"
                    >
                      {{ opt.label }}
                    </button>
                  </div>
                  <span v-else class="spec-fixed">{{
                    cfg.options[0]?.label
                  }}</span>
                </div>
              </div>
            </div>

            <!-- 网络配置 -->
            <div class="config-block" v-if="networkConfigs.length">
              <h2 class="config-block-title">网络配置</h2>
              <div class="spec-rows">
                <template v-for="cfg in networkConfigs" :key="cfg.key">
                  <MobileRangePicker
                    v-if="isMobile && isRangeConfig(cfg)"
                    v-model="configForm[cfg.key + '_num']"
                    :label="cfg.label"
                    :min="cfg.min ?? 1"
                    :max="cfg.max ?? 9999"
                  />
                  <MobileRangePicker
                    v-else-if="cfg.isNumber"
                    v-model="configForm[cfg.key + '_num']"
                    :label="cfg.label"
                    :min="cfg.min ?? 1"
                    :max="cfg.max ?? 9999"
                  />
                  <div v-else class="spec-row">
                    <span class="spec-label">{{ cfg.label }}</span>
                    <div class="opt-row" v-if="cfg.options.length > 1">
                      <button
                        v-for="opt in cfg.options"
                        :key="opt.id"
                        type="button"
                        class="opt-btn"
                        :class="{ active: configForm[cfg.key] === opt.id }"
                        @click="configForm[cfg.key] = opt.id"
                      >
                        {{ opt.label }}
                      </button>
                    </div>
                    <span v-else class="spec-fixed">{{
                      cfg.options[0]?.label
                    }}</span>
                  </div>
                </template>
              </div>
            </div>

            <!-- 其他配置（兜底） -->
            <div class="config-block" v-if="otherConfigs.length">
              <h2 class="config-block-title">其他配置</h2>
              <div class="spec-rows">
                <template v-for="cfg in otherConfigs" :key="cfg.key">
                  <MobileRangePicker
                    v-if="isMobile && isRangeConfig(cfg)"
                    v-model="configForm[cfg.key + '_num']"
                    :label="cfg.label"
                    :min="cfg.min ?? 1"
                    :max="cfg.max ?? 9999"
                  />
                  <MobileRangePicker
                    v-else-if="cfg.isNumber"
                    v-model="configForm[cfg.key + '_num']"
                    :label="cfg.label"
                    :min="cfg.min ?? 1"
                    :max="cfg.max ?? 9999"
                  />
                  <div v-else class="spec-row">
                    <span class="spec-label">{{ cfg.label }}</span>
                    <div class="opt-row" v-if="cfg.options.length > 1">
                      <button
                        v-for="opt in cfg.options"
                        :key="opt.id"
                        type="button"
                        class="opt-btn"
                        :class="{ active: configForm[cfg.key] === opt.id }"
                        @click="configForm[cfg.key] = opt.id"
                      >
                        {{ opt.label }}
                      </button>
                    </div>
                    <!-- 单选项必须显示固定值：没有 spec-fixed 兜底时整行只剩标签，
                         用户看不到当前生效的值（网络配置块一直保留了同样的兜底）。 -->
                    <span v-else class="spec-fixed">{{
                      cfg.options[0]?.label
                    }}</span>
                  </div>
                </template>
              </div>
            </div>

            <!-- 基础设置 -->
            <div class="config-block">
              <h2 class="config-block-title">基础设置</h2>
              <div class="spec-rows">
                <div class="spec-row">
                  <span class="spec-label">计费周期</span>
                  <div class="opt-row">
                    <button
                      v-for="item in pricingEntries"
                      :key="item.cycle"
                      type="button"
                      class="opt-btn cycle-btn"
                      :class="{ active: selectedCycle === item.cycle }"
                      @click="selectedCycle = item.cycle"
                    >
                      <span class="cycle-name">{{ item.label }}</span>
                      <span class="cycle-amt">¥{{ item.amount }}</span>
                    </button>
                  </div>
                </div>

                <!-- 单笔订单仅支持创建一台服务实例，避免多台计价但仅开通一台。 -->
                <div class="spec-row">
                  <span class="spec-label">购买数量</span>
                  <span>1 台（多台请分次下单）</span>
                </div>
              </div>
            </div>
          </div>
        </t-loading>

        <!-- 首屏加载态：此前只有全屏遮罩，去掉后 main 区在加载期间是纯空白，
             慢网下用户看不到任何「正在加载」的反馈。 -->
        <div
          v-if="pageLoading"
          class="catalog-loading"
          role="status"
          aria-live="polite"
        >
          <span class="catalog-loading__spinner" aria-hidden="true"></span>
          <span class="catalog-loading__text">产品数据加载中…</span>
        </div>

        <div v-else-if="pageError" class="catalog-error" role="alert">
          <p class="catalog-error__text">产品数据加载失败，请检查网络连接</p>
          <button type="button" class="catalog-error__retry" @click="retryInit">
            重新加载
          </button>
        </div>

        <t-empty
          v-else-if="
            !configLoading && !selectedProduct && visibleProducts.length
          "
          role="status"
          aria-live="polite"
          class="catalog-empty"
          title="请选择商品后查看配置与报价"
          style="padding: 60px 0"
        />

        <t-empty
          v-else-if="
            !configLoading && !selectedProduct && !visibleProducts.length
          "
          role="status"
          aria-live="polite"
          class="catalog-empty"
          title="当前分类暂无商品，可切换其他分类查看"
          style="padding: 60px 0"
        />

        <!-- 商品详情加载中：此前 pageLoading 已结束、selectedProduct 还没回来时，
             上面两个空态都被 !configLoading 挡掉，主区是一整片空白，用户无法
             判断是在加载还是坏了。补一个与目录加载同款的状态位，配置区到达后自然消失。 -->
        <div
          v-else-if="configLoading && !selectedProduct"
          class="catalog-loading"
          role="status"
          aria-live="polite"
        >
          <span class="catalog-loading__spinner" aria-hidden="true"></span>
          <span class="catalog-loading__text">商品配置加载中…</span>
        </div>
      </div>
    </div>

    <!-- 计费条：与参考站同构——左侧行内「费用合计 + 金额/周期」，
         右侧「当前配置」入口与橙色主按钮。
         点「当前配置」在按钮上方浮起「配置费用明细」气泡（表格式：计费项 / 价格），
         会员折扣按行折成折后价并标注折标与划线原价；手机端固定吸底，不随滚动切换定位。 -->
    <div v-if="selectedProduct" class="allocation-footer">
      <div class="allocation-footer-inner">
        <div class="allocation-footer-main">
          <span class="allocation-footer-label">配置费用</span>
          <div class="allocation-footer-price">
            <template v-if="quoteError && !quoteLoading">
              <span class="allocation-footer-quote-error">价格计算失败</span>
              <button
                type="button"
                class="allocation-footer-quote-retry"
                @click="retryQuote"
              >
                重试
              </button>
            </template>
            <template v-else>
              <span class="allocation-footer-symbol">¥</span>
              <span v-if="quoteLoading" class="allocation-footer-num">…</span>
              <span v-else class="allocation-footer-num">{{ totalPrice }}</span>
            </template>
          </div>
          <span class="allocation-footer-cycle">/{{ selectedCycleLabel || "月付" }}</span>
          <span v-if="hasDiscount" class="allocation-footer-saved">
            共省 ¥{{ totalDiscountAmount }}
          </span>
        </div>

        <div class="allocation-footer-actions">
          <div v-if="!isMobile" class="allocation-footer-coupon coupon-panel">
            <t-select
              :value="selectedCouponId || undefined"
              clearable
              placeholder="请选择优惠券"
              :options="couponSelectOptions"
              @change="handleCouponChange"
            />
          </div>
          <button
            v-else
            type="button"
            class="allocation-footer-coupon-btn"
            :class="{ 'has-coupon': appliedCoupon }"
            :aria-label="
              appliedCoupon
                ? `优惠券已减免 ${appliedCoupon.discount_amount} 元`
                : '使用优惠券'
            "
            @click="mobileCouponDrawer = true"
          >
            <TicketIcon class="allocation-footer-coupon-icon" />
            <span class="allocation-footer-coupon-text"
              >{{ appliedCoupon
                ? `优惠券 -¥${appliedCoupon.discount_amount}`
                : "使用优惠券" }}</span
            >
          </button>

          <!-- 「当前配置」及其气泡：气泡以按钮为锚点向上浮起，不挤压页面版式。
               手机端不放这个入口（参考站吸底条只有「合计 + 主按钮」），
               费用明细在手机端随配置区块的摘要与报价直接呈现。 -->
          <div
            v-if="!isMobile"
            ref="costPopoverAnchorEl"
            class="allocation-footer-config"
          >
            <button
              type="button"
              class="allocation-footer-toggle"
              :aria-expanded="String(costPanelOpen)"
              aria-controls="footer-cost-panel"
              @click="toggleCostPanel"
            >
              当前配置
              <chevron-down-icon class="allocation-footer-toggle__icon" />
            </button>

            <div
              v-if="costPanelOpen"
              id="footer-cost-panel"
              ref="costPopoverEl"
              class="cost-popover"
              role="region"
              aria-label="配置费用明细"
              :style="costPopoverMaxHeight ? { maxHeight: costPopoverMaxHeight } : undefined"
            >
              <!-- 内容整体可滚动：配置项多时气泡封顶在视口内滚动，
                   而不是把顶部（标题/表头）顶出屏幕 -->
              <div class="cost-popover__scroll">
                <p class="cost-popover__title">配置费用明细</p>
                <div class="cost-popover__head" aria-hidden="true">
                  <span>计费项</span>
                  <span>价格</span>
                </div>
                <div
                  v-for="row in costPopoverRows"
                  :key="row.key"
                  class="cost-popover__row"
                >
                  <span class="cost-popover__label">
                    {{ row.label }}
                    <span v-if="row.detail" class="cost-popover__detail">{{
                      row.detail
                    }}</span>
                  </span>
                  <span class="cost-popover__price">
                    <span v-if="row.tag" class="cost-popover__tag">{{ row.tag }}</span>
                    <span
                      class="cost-popover__amount"
                      :class="{ 'is-discount': row.isDiscount }"
                      >{{ row.amountText }}</span
                    >
                    <span v-if="row.originalText" class="cost-popover__origin"
                      >¥{{ row.originalText }}</span
                    >
                  </span>
                </div>
                <div class="cost-popover__row cost-popover__row--total">
                  <span class="cost-popover__label">配置费用合计</span>
                  <span class="cost-popover__amount cost-popover__amount--total"
                    >¥{{ totalPrice }}</span
                  >
                </div>
                <p v-if="hasDiscount" class="cost-popover__saved">
                  共省 ¥{{ totalDiscountAmount }}
                </p>
                <p
                  v-if="purchaseRequirementList.length"
                  class="cost-popover__note"
                  role="alert"
                >
                  购买要求：{{ purchaseRequirementSummary }}
                </p>
              </div>
              <span class="cost-popover__arrow" aria-hidden="true"></span>
            </div>
          </div>

          <button
            class="allocation-footer-action"
            :disabled="!canSubmit || submitting || quoteLoading"
            :class="{ loading: submitting, 'is-sold-out': soldOut }"
            @click="handleSubmit"
          >
            <span>{{ buyButtonLabel }}</span>
          </button>
        </div>
      </div>
    </div>

    <!-- 移动专属抽屉必须用 isMobile 门控：defineAsyncComponent 只把 chunk 从路由
         chunk 里切出去，父组件一渲染该 vnode 就会触发 loader（实测桌面端仍会下载
         MobileSheet / MobileOsPicker 等约 12.5KB gzip）。 -->
    <MobileSheet
      v-if="isMobile"
      v-model="mobileIntroDrawer"
      size="40%"
      title="商品介绍"
      confirm-text="关闭"
      @confirm="mobileIntroDrawer = false"
    >
      <div class="mobile-intro-sheet-body">
        <p>{{ productIntroText }}</p>
      </div>
    </MobileSheet>

    <MobileSheet
      v-model="mobileCostDrawer"
      size="78%"
      title="费用明细"
      confirm-text="关闭"
      @confirm="mobileCostDrawer = false"
    >
      <div class="mobile-cost-sheet-body">
        <CostDetailPanel
          :purchase-requirement-list="purchaseRequirementList"
          :purchase-requirement-summary="purchaseRequirementSummary"
          :setup-fee="setupFeeText"
          :base-row="costBaseRow"
          :rows="mobileCostRows"
          :extra-rows="costExtraRows"
          :discount-rows="costDiscountRows"
          :total-price="totalPrice"
          :cycle-label="selectedCycleLabel"
        />
      </div>
    </MobileSheet>

    <MobileSheet
      v-model="mobileCouponDrawer"
      size="42%"
      title="选择优惠券"
      confirm-text="关闭"
      @confirm="mobileCouponDrawer = false"
    >
      <div class="mobile-coupon-sheet-body">
        <div v-if="appliedCoupon" class="mobile-coupon-applied">
          <span class="mobile-coupon-applied__text">{{
            appliedCoupon.name }}，{{
              appliedCoupon.discount_label
            }}，本次已减免 ¥{{ appliedCoupon.discount_amount }}</span>
          <button
            type="button"
            class="coupon-clear-btn"
            @click="removeMobileCoupon"
          >
            移除
          </button>
        </div>
        <button
          v-for="item in availableCoupons"
          :key="item.id"
          type="button"
          class="mobile-coupon-option"
          :class="{ 'is-active': selectedCouponId === item.id }"
          :aria-pressed="selectedCouponId === item.id"
          @click="applyMobileCoupon(item.id)"
        >
          <span class="mobile-coupon-option__label">{{
            item.name }} · {{ item.discount_label }}</span>
          <span class="mobile-coupon-option__mark" aria-hidden="true">✓</span>
        </button>
        <div
          v-if="!availableCoupons.length"
          class="coupon-panel-tip coupon-panel-tip--muted"
        >
          {{
            selectedProduct
              ? "当前暂无可用优惠券，登录后如有优惠券会自动展示在这里。"
              : "请选择商品后查看可用优惠券。"
          }}
        </div>
      </div>
    </MobileSheet>

    <MobileOsPicker
      v-if="isMobile"
      :visible="mobileOsDrawer"
      :os-groups="osGroups"
      :active-os-group-id="configForm.os_group || ''"
      :active-os-version-id="configForm.os || ''"
      @close="mobileOsDrawer = false"
      @confirm="confirmOsSelection"
    />

    <MobileOptionPicker
      v-if="isMobile && cpuConfig"
      :visible="mobileCpuDrawer"
      :title="cpuConfig.label"
      :options="cpuConfig.options"
      :active-id="configForm[cpuConfig.key] || ''"
      @close="mobileCpuDrawer = false"
      @confirm="confirmCpuSelection"
    />

    <MobileOptionPicker
      v-if="isMobile && memConfig"
      :visible="mobileMemDrawer"
      :title="memConfig.label"
      :options="memConfig.options"
      :active-id="configForm[memConfig.key] || ''"
      @close="mobileMemDrawer = false"
      @confirm="confirmMemSelection"
    />

    <MobileOptionPicker
      v-if="isMobile && hasMobileProductGroups"
      :visible="mobileSpecFamilyDrawer"
      title="产品规格"
      :options="mobileSpecFamilyOptions"
      :active-id="selectedMobileSpecFamily?.key || ''"
      @close="mobileSpecFamilyDrawer = false"
      @confirm="confirmMobileSpecFamilySelection"
    />

    <MobileOptionPicker
      v-if="isMobile && hasMobileProductGroups"
      :visible="mobileGroupedCpuDrawer"
      title="CPU"
      :options="mobileGroupedCpuOptions"
      :active-id="selectedMobileProductGroup?.key || ''"
      @close="mobileGroupedCpuDrawer = false"
      @confirm="confirmMobileGroupedCpuSelection"
    />

    <MobileOptionPicker
      v-if="isMobile && hasMobileProductGroups"
      :visible="mobileGroupedMemoryDrawer"
      title="内存"
      :options="mobileGroupedMemoryOptions"
      :active-id="String(selectedProductId || '')"
      @close="mobileGroupedMemoryDrawer = false"
      @confirm="confirmMobileGroupedMemorySelection"
    />

    <MobileSheet
      v-if="isMobile"
      v-model="mobileProductDrawer"
      size="40%"
      title="请选择产品规格"
      cancel-text="取消"
      confirm-text="确定"
      @confirm="confirmMobileProductSelection"
    >
      <div class="mobile-product-sheet-list">
        <template v-if="hasMobileProductGroups">
          <button
            v-for="group in mobileProductGroups"
            :key="group.key"
            type="button"
            class="mobile-product-sheet-item"
            :class="{ active: mobilePendingProductGroupKey === group.key }"
            :aria-pressed="mobilePendingProductGroupKey === group.key"
            @click="mobilePendingProductGroupKey = group.key"
          >
            <span class="mobile-product-sheet-name-wrap">
              <span class="mobile-product-sheet-name">{{ group.label }}</span>
            </span>
            <span class="mobile-product-sheet-meta">{{ group.cpuText }}</span>
          </button>
        </template>
        <template v-else>
          <button
            v-for="p in visibleProducts"
            :key="p.id"
            type="button"
            class="mobile-product-sheet-item"
            :class="{ active: mobilePendingProductId === p.id }"
            :aria-pressed="mobilePendingProductId === p.id"
            @click="mobilePendingProductId = p.id"
          >
            <span class="mobile-product-sheet-name-wrap">
              <span class="mobile-product-sheet-name">{{
                resolveProductDisplayName(p)
              }}</span>
            </span>
            <span
              v-if="formatProductListPrice(p)"
              class="mobile-product-sheet-price"
              >{{ formatProductListPrice(p) }}</span
            >
          </button>
        </template>
      </div>
    </MobileSheet>
  </div>
</template>

<script setup>
import {
  computed,
  defineAsyncComponent,
  onBeforeUnmount,
  onMounted,
  ref,
  watch,
} from "vue";
import {
  CaretDownIcon,
  CaretUpIcon,
  ChevronDownIcon,
  TicketIcon,
} from "tdesign-icons-vue-next";
import { MessagePlugin } from "tdesign-vue-next/es/message/plugin";
import { useWebsiteProductsPage } from "@/domains/products/useWebsiteProductsPage";
import { usePhoneBreakpoint } from "@/composables/useMobileBreakpoint";
import MobileRangePicker from "@/components/MobileRangePicker.vue";
import CostDetailPanel from "@/pages/website/products/components/CostDetailPanel.vue";
// 抽屉类移动组件只在移动端真正打开时才需要，桌面访问者永远用不到；
// 静态引入会让它们随 products 路由 chunk 一起下发（实测移动端专属部分 gzip 约 16KB）。
// MobileRangePicker 保持静态：它是移动端配置区的行内控件，首次渲染就要到位。
const MobileOsPicker = defineAsyncComponent(
  () => import("@/components/MobileOsPicker.vue"),
);
const MobileOptionPicker = defineAsyncComponent(
  () => import("@/components/MobileOptionPicker.vue"),
);
const MobileSheet = defineAsyncComponent(
  () => import("@/components/MobileSheet.vue"),
);
import {
  resolveProductDisplayName,
  toMoneyNumber,
} from "@/utils/websiteProductConfig";
import {
  buildInstanceSpecName,
  buildMachineSpecDisplayName,
  isCpuConfigKey,
  isMemoryConfigKey,
  normalizeMemorySpecText,
  parseMachineSpecFromText,
  resolveMachineSpecSelection,
} from "@/domains/products/machineSpecResolver";
import { useUserStore } from "@/app/stores/user";
import { getToken, isSessionExpired } from "@/utils/auth";
import { formatMoneyAmount, formatMoneyText } from "@caiwu/shared/finance";

const {
  pageLoading,
  pageError,
  retryInit,
  configLoading,
  submitting,
  isMobile,
  mobileProductDrawer,
  mobilePendingProductId,
  rootGroups,
  childGroups,
  activeGroupId,
  activeChildId,
  selectedProductId,
  selectedProduct,
  configForm,
  selectedCycle,
  quoteLoading,
  quoteError,
  retryQuote,
  productStockLoading,
  productStockError,
  selectedProductDisplayName,
  activeGroupName,
  activeChildName,
  osConfig,
  osGroups,
  currentOsGroup,
  currentOsVersionLabel,
  machineConfigs,
  networkConfigs,
  otherConfigs,
  pricingEntries,
  baseAmount,
  setupFee,
  quoteItems,
  appliedCoupon,
  memberDiscount,
  memberDiscountAmount,
  availableCoupons,
  totalPrice,
  selectedCycleLabel,
  summaryItems,
  resolvedStock,
  selectedCouponId,
  canSubmit,
  purchaseRequirementList,
  purchaseRequirementSummary,
  handleCouponChange,
  confirmClearCoupon,
  visibleProducts,
  selectOsGroup,
  handleSubmit,
  openMobileProductDrawer,
  confirmMobileProductSelection: confirmRawMobileProductSelection,
  switchGroup,
  switchChild,
  selectProduct,
} = useWebsiteProductsPage();

const userStore = useUserStore();

// 手机形态标记：与 $breakpoint-mobile-max 同口径。商品页的布局换轨（侧栏隐藏、
// picker 行出现）仍按 992 判定；这里只用于 data-mobile-view 契约标记。
const { isMobile: isPhone } = usePhoneBreakpoint();

const mobileOsDrawer = ref(false);
// 「当前配置」气泡：桌面在合计条上方浮起，手机改走底部「费用明细」抽屉。
const costPanelOpen = ref(false);
const costPopoverAnchorEl = ref(null);
const costPopoverEl = ref(null);
// 气泡最大高度按锚点上方实际可用空间算（见 syncCostPopoverMaxHeight）
const costPopoverMaxHeight = ref("");

const mobileIntroDrawer = ref(false);
const mobileCostDrawer = ref(false);
const mobileCouponDrawer = ref(false);

// 手机形态（≤992 换轨）与地区/系统/CPU 等选择器同一范式，用抽屉而不是气泡：
// 小屏上气泡会盖住半个页面，抽屉还能滚动长名单。
function toggleCostPanel() {
  if (isMobile.value) {
    costPanelOpen.value = false;
    mobileCostDrawer.value = true;
    return;
  }

  costPanelOpen.value = !costPanelOpen.value;

  if (costPanelOpen.value) {
    syncCostPopoverMaxHeight();
  }
}

// 配置项逐行列出后气泡很高：按锚点上方的可用空间封顶（±8px 安全边距），
// 内容超出时在气泡内部滚动，而不是把气泡顶到视口外面去。
// 吸底条在页面底部会跟着内容上移，所以滚动/缩放时也要重算。
function syncCostPopoverMaxHeight() {
  const anchorTop = costPopoverAnchorEl.value?.getBoundingClientRect().top;

  if (!anchorTop) {
    costPopoverMaxHeight.value = "";
    return;
  }

  costPopoverMaxHeight.value = `${Math.max(Math.round(anchorTop - 18), 200)}px`;
}

// 气泡是页内浮层（不是 Teleport 弹层），关闭时机得自己管：
// 点外部 / 按 Esc 收起，锚点与气泡内部的点击不触发
function handleCostPopoverPointerDown(event) {
  if (!costPanelOpen.value) return;

  const target = event.target;
  if (
    costPopoverAnchorEl.value?.contains(target) ||
    costPopoverEl.value?.contains(target)
  ) {
    return;
  }

  costPanelOpen.value = false;
}

function handleCostPopoverKeydown(event) {
  if (event.key === "Escape" && costPanelOpen.value) {
    costPanelOpen.value = false;
  }
}

function handleCostPopoverViewportChange() {
  if (costPanelOpen.value) {
    syncCostPopoverMaxHeight();
  }
}

// 移动端优惠券改用底部抽屉内的选项卡片（替代桌面下拉弹层），
// 与地区/CPU/内存等选择器保持同一交互范式；点选即应用并收起抽屉
function applyMobileCoupon(id) {
  handleCouponChange(id);
  mobileCouponDrawer.value = false;
}

async function removeMobileCoupon() {
  // 二次确认通过后才收起抽屉：取消时保留原优惠券与抽屉，用户可继续切换
  if (await confirmClearCoupon()) {
    mobileCouponDrawer.value = false;
  }
}

// 会员折扣 + 优惠券合计让利，用于浮动合计条与费用明细的折扣文案
const totalDiscountAmount = computed(() => {
  const member = memberDiscountAmount.value;
  const coupon = Number(appliedCoupon.value?.discount_amount || 0);
  return (member + coupon).toFixed(2);
});
const hasDiscount = computed(() => Number(totalDiscountAmount.value) > 0);

// 优惠券下拉：TDesign TSelect 的 options 需显式 label/value
const couponSelectOptions = computed(() =>
  availableCoupons.value.map((item) => ({
    value: item.id,
    label: `${item.name} · ${item.discount_label}`,
  })),
);

onMounted(() => {
  document.addEventListener(
    "pointerdown",
    handleCostPopoverPointerDown,
    true,
  );
  document.addEventListener("keydown", handleCostPopoverKeydown);
  window.addEventListener("scroll", handleCostPopoverViewportChange, {
    passive: true,
  });
  window.addEventListener("resize", handleCostPopoverViewportChange);
});

onBeforeUnmount(() => {
  document.removeEventListener(
    "pointerdown",
    handleCostPopoverPointerDown,
    true,
  );
  document.removeEventListener("keydown", handleCostPopoverKeydown);
  window.removeEventListener("scroll", handleCostPopoverViewportChange);
  window.removeEventListener("resize", handleCostPopoverViewportChange);
});

// 跨断点切换为桌面形态时，收起 view 层的移动抽屉，避免 DOM 被 v-if 隐藏后状态残留。
// 抽屉外层现在统一带 v-if="isMobile"，切到桌面会整块卸载，若不在这里复位 ref，
// 切回移动端时组件重新挂载会凭残留的 true 立刻弹出上次的抽屉。
watch(isMobile, (mobile) => {
  // 跨断点换轨时气泡一律收起：手机形态下它本来就不存在
  costPanelOpen.value = false;

  if (!mobile) {
    mobileOsDrawer.value = false;
    mobileIntroDrawer.value = false;
    mobileCostDrawer.value = false;
    mobileCouponDrawer.value = false;
    mobileProductDrawer.value = false;
    mobileCpuDrawer.value = false;
    mobileMemDrawer.value = false;
    mobileSpecFamilyDrawer.value = false;
    mobileGroupedCpuDrawer.value = false;
    mobileGroupedMemoryDrawer.value = false;
  }
});

function formatProductListPrice(product) {
  const pricingEntries = Array.isArray(product?.pricing_entries)
    ? product.pricing_entries
    : [];
  const monthlyEntry = pricingEntries.find(
    (item) => item?.cycle === "monthly" && Number(item?.amount || 0) > 0,
  );
  const fallbackEntry =
    monthlyEntry ||
    pricingEntries.find((item) => Number(item?.amount || 0) > 0);

  if (fallbackEntry) {
    return `${formatMoneyText(fallbackEntry.amount)}/${fallbackEntry.label || "月"}`;
  }

  const pricing =
    product?.pricing && typeof product.pricing === "object"
      ? product.pricing
      : {};
  const monthlyAmount = Number(pricing.monthly || 0);
  if (monthlyAmount > 0) {
    return `${formatMoneyText(monthlyAmount)}/月`;
  }

  if (Number(product?.primary_price || 0) > 0) {
    return `${formatMoneyText(product.primary_price)}/${product.primary_cycle === "monthly" ? "月" : "起"}`;
  }

  return "";
}

function formatMobileSpecNumber(value) {
  const number = Number(value);
  if (!Number.isFinite(number)) {
    return String(value || "").trim();
  }

  return Number.isInteger(number) ? String(number) : String(number);
}

function normalizeMobileModelBaseName(value, cpuText, memoryText) {
  let text = String(value || "").trim();
  const cpuSlug = buildMobileCpuSlug(cpuText);
  const memorySlug = buildMobileMemorySlug(memoryText);
  const cpuNumber = parseMachineSpecNumber(cpuText);
  const memoryNumber = parseMachineSpecNumber(memoryText);
  const cpuAliases = Number.isFinite(cpuNumber)
    ? [
        `${formatMobileSpecNumber(cpuNumber)}vcpu`,
        `${formatMobileSpecNumber(cpuNumber)}cpu`,
        `${formatMobileSpecNumber(cpuNumber)}核`,
      ]
    : [];
  const memoryAliases = Number.isFinite(memoryNumber)
    ? [
        `${formatMobileSpecNumber(memoryNumber)}gib`,
        `${formatMobileSpecNumber(memoryNumber)}gb`,
        `${formatMobileSpecNumber(memoryNumber)}g`,
      ]
    : [];
  const cleanupSegments = [
    memorySlug,
    ...memoryAliases,
    normalizeMemorySpecText(memoryText),
    memoryText,
    cpuSlug,
    ...cpuAliases,
    cpuText,
  ]
    .filter(Boolean)
    .sort((left, right) => String(right).length - String(left).length);

  cleanupSegments.forEach((segment) => {
    const escaped = String(segment).replace(/[.*+?^${}()|[\]\\]/g, "\\$&");
    text = text
      .replace(new RegExp(`[-_\\s]*${escaped}\\s*$`, "i"), "")
      .replace(
        new RegExp(`[-_\\s]*${escaped.replace(/\\s\\+/g, "\\s*")}\\s*$`, "i"),
        "",
      );
  });

  // 兜底：清理上面未捕获的 vCPU / 内存规格片段
  // （例如 cpuText / memoryText 未单独提供时）。
  text = text.replace(/[-_\s]+\d+vcpu\s*$/i, "");
  text = text.replace(/[-_\s]+\d+g(?:ib?)?\s*$/i, "");

  return text.replace(/[-_\s]+$/g, "").trim();
}

function buildMobileCpuSlug(value) {
  const number = parseMachineSpecNumber(value);
  return Number.isFinite(number) ? `${formatMobileSpecNumber(number)}vcpu` : "";
}

function buildMobileMemorySlug(value) {
  const normalized = normalizeMemorySpecText(value);
  const number = parseMachineSpecNumber(normalized || value);
  return Number.isFinite(number) ? `${formatMobileSpecNumber(number)}g` : "";
}

function resolveMobileProductSpec(product) {
  const detailProduct =
    selectedProduct.value?.id === product.id ? selectedProduct.value : null;
  const sourceProduct = mergeProductPresentationSource(product, detailProduct);
  const displayName = resolveProductDisplayName(sourceProduct);
  const specSource = String(
    sourceProduct.instance_spec_text ||
      sourceProduct.instance_spec_alias ||
      displayName ||
      "",
  ).trim();
  const cpuMemoryDisplay = String(
    sourceProduct.cpu_memory_display || "",
  ).trim();
  const configSpec = resolveMachineSpecSelection(sourceProduct.config_options, {
    cpu: sourceProduct.purchase_requires?.upstream_default_config?.cpu,
    memory: sourceProduct.purchase_requires?.upstream_default_config?.memory,
  });
  const spec = parseMachineSpecFromText(
    [
      cpuMemoryDisplay,
      specSource,
      displayName,
      configSpec.cpuRaw,
      configSpec.memoryRaw,
    ]
      .filter(Boolean)
      .join(" "),
  );
  const cpuText =
    String(sourceProduct.cpu_display || "").trim() ||
    configSpec.cpuText ||
    spec.cpuText ||
    "";
  const memoryText =
    normalizeMemorySpecText(sourceProduct.memory_display) ||
    configSpec.memoryText ||
    spec.memoryText ||
    "";
  const cpuValue = parseMachineSpecNumber(cpuText);
  const memoryValue = parseMachineSpecNumber(memoryText);
  const explicitSpecText = String(
    sourceProduct.instance_spec_text || sourceProduct.instance_spec_alias || "",
  ).trim();
  const baseName = normalizeMobileModelBaseName(
    explicitSpecText ||
      buildMachineSpecDisplayName({
        combinedDisplayName: sourceProduct.combined_display_name,
        displayName,
        cpuText,
        memoryText,
      }) ||
      displayName,
    cpuText,
    memoryText,
  );
  const cpuSlug = buildMobileCpuSlug(cpuText);
  const memorySlug = buildMobileMemorySlug(memoryText);

  return {
    product,
    productId: product.id,
    displayName,
    baseName,
    cpuText,
    memoryText,
    cpuValue,
    memoryValue,
    cpuSlug,
    memorySlug,
    priceText: formatProductListPrice(product),
  };
}

function sortMobileSpecRows(left, right) {
  const leftValid = Number.isFinite(left.memoryValue);
  const rightValid = Number.isFinite(right.memoryValue);

  if (leftValid && rightValid && left.memoryValue !== right.memoryValue) {
    return left.memoryValue - right.memoryValue;
  }

  if (leftValid !== rightValid) {
    return leftValid ? -1 : 1;
  }

  return left.originalIndex - right.originalIndex;
}

// 费用明细分组（桌面内联面板用）：
//   基础 → 商品本体 + 开通费；配置 → 各配置项；优惠 → 会员折扣 / 优惠券。
// 金额一律走 formatMoneyAmount，保证千分位与两位小数一致。
const baseAmountText = computed(() =>
  formatMoneyAmount(toMoneyNumber(baseAmount.value)),
);
const setupFeeText = computed(() =>
  formatMoneyAmount(toMoneyNumber(setupFee.value)),
);

const costBaseRow = computed(() => ({
  label: selectedProductSummaryName.value || selectedProductDisplayName.value || "商品",
  amount: baseAmountText.value,
}));

const costExtraRows = computed(() =>
  quoteItems.value.map((item) => ({
    key: item.field,
    label: item.label,
    amount: formatMoneyAmount(item.amount),
  })),
);

const costDiscountRows = computed(() => {
  const rows = [];
  if (memberDiscountAmount.value > 0) {
    const level = memberDiscount.value?.level_name;
    rows.push({
      key: "member",
      label: level ? `会员折扣（${level}）` : "会员折扣",
      amount: `-${formatMoneyAmount(memberDiscountAmount.value)}`,
    });
  }
  if (appliedCoupon.value) {
    rows.push({
      key: "coupon",
      label: appliedCoupon.value.name || appliedCoupon.value.code,
      amount: `-${formatMoneyAmount(appliedCoupon.value.discount_amount)}`,
    });
  }
  return rows;
});

// 「当前配置」气泡的费用明细：按「实例 → 各配置项 → 开通费 → 优惠券」
// 逐行列出，与参考站的费用气泡同构（表头 计费项 / 价格）。
// 会员折扣是订单级、按比例折算，这里按金额占比摊到各行：
// 行内显示折后价 + 折标 + 划线原价，合计仍直接取后端 total_amount。
const toCents = (value) => Math.round(toMoneyNumber(value) * 100);

// 会员折扣折扣率：小计 = 合计 + 全部折扣，折扣 ÷ 小计即统一折率。
const memberDiscountRate = computed(() => {
  const subtotalCents =
    toCents(totalPrice.value) + toCents(totalDiscountAmount.value);
  const discountCents = toCents(memberDiscountAmount.value);

  if (subtotalCents <= 0 || discountCents <= 0) {
    return 0;
  }

  return Math.min(discountCents / subtotalCents, 0.99);
});

// 折标文案：折后价 ÷ 原价 × 10，向下截断到一位小数（宁少报优惠，不夸大）
function formatDiscountTag(rate) {
  if (!(rate > 0)) return "";

  const discountInTenths = Math.floor((1 - rate) * 100) / 10;
  if (!(discountInTenths > 0) || discountInTenths >= 10) return "";

  return `${discountInTenths.toFixed(1).replace(/\.0$/, "")}折`;
}

const costPopoverRows = computed(() => {
  const rate = memberDiscountRate.value;
  const tag = formatDiscountTag(rate);
  // 配置项一行不漏：摘要里每个已选项都占一行（未额外计价的显示 ¥0.00，
  // 与参考站「镜像 / 系统盘 / 数据盘 / 带宽」同构），金额取后端 items 的同名项。
  const matchedLabels = new Set();
  const configRows = summaryItems.value.map((item) => {
    const matchedQuote = quoteItems.value.find(
      (quoteItem) => quoteItem.label === item.label,
    );
    if (matchedQuote) {
      matchedLabels.add(matchedQuote.label);
    }

    return {
      key: `cfg-${item.key}`,
      label: item.label,
      detail: item.value || "",
      cents: toCents(matchedQuote?.amount || 0),
    };
  });
  // 兜底：报价里有、摘要里没有的项（后端 label 与前端不一致时）补在末尾，
  // 否则会漏掉真正计费的行
  const extraRows = quoteItems.value
    .filter((quoteItem) => !matchedLabels.has(quoteItem.label))
    .map((quoteItem) => ({
      key: `quote-${quoteItem.field || quoteItem.label}`,
      label: quoteItem.label,
      detail: "",
      cents: toCents(quoteItem.amount),
    }));

  const sourceRows = [
    { key: "base", label: "实例", detail: "", cents: toCents(baseAmount.value) },
    ...configRows,
    ...extraRows,
  ];

  if (toCents(setupFee.value) > 0) {
    sourceRows.push({
      key: "setup",
      label: "开通费",
      detail: "",
      cents: toCents(setupFee.value),
    });
  }

  const memberCents = toCents(memberDiscountAmount.value);
  const totalCents = sourceRows.reduce((sum, row) => sum + row.cents, 0);
  // 折扣在「分」上做整数摊分，最后一个正价行吃掉舍入余数：
  // 各行折后价之和恒等于「小计 - 会员折扣」，不会与合计差出零头。
  const absorbIndex = sourceRows.reduce(
    (lastIndex, row, index) => (row.cents > 0 ? index : lastIndex),
    -1,
  );
  let allocatedCents = 0;

  const rows = sourceRows.map((row, index) => {
    let discountCents = 0;

    if (memberCents > 0 && totalCents > 0 && row.cents > 0) {
      discountCents =
        index === absorbIndex
          ? Math.max(Math.min(memberCents - allocatedCents, row.cents), 0)
          : Math.floor((memberCents * row.cents) / totalCents);
      allocatedCents += discountCents;
    }

    return {
      key: row.key,
      label: row.label,
      detail: row.detail,
      amountText: `¥${formatMoneyAmount((row.cents - discountCents) / 100)}`,
      tag: discountCents > 0 ? tag : "",
      originalText:
        discountCents > 0 ? formatMoneyAmount(row.cents / 100) : "",
      isDiscount: false,
    };
  });

  // 优惠券以「会员折后价」为基数，是行价之外的独立减免，单列一行
  const couponCents = toCents(appliedCoupon.value?.discount_amount);
  if (couponCents > 0) {
    rows.push({
      key: "coupon",
      label: appliedCoupon.value?.name || "优惠券",
      detail: "",
      amountText: `-¥${formatMoneyAmount(couponCents / 100)}`,
      tag: "",
      originalText: "",
      isDiscount: true,
    });
  }

  return rows;
});

// 配置项逐条列出：商品本身（含开通费）在「基础费用」里，这里不再重复。
const mobileCostRows = computed(() =>
  summaryItems.value.map((item) => {
    const matchedQuote = quoteItems.value.find(
      (quoteItem) => quoteItem.label === item.label,
    );
    return {
      key: item.key,
      label: item.label,
      detail: item.value,
      amount: formatMoneyAmount(matchedQuote?.amount || 0),
    };
  }),
);

const selectedProductGroup = computed(
  () => selectedProduct.value?.group || null,
);
const productIntroText = computed(() =>
  String(selectedProductGroup.value?.slogan || "").trim(),
);
const soldOut = computed(
  () =>
    resolvedStock.value !== null &&
    !productStockLoading.value &&
    !productStockError.value &&
    resolvedStock.value === 0,
);

// 购买按钮文案（桌面端与手机端共用同一个按钮）：未登录时说「登录购买」——
// 点下去仍是走控制台结算，未登录会被控制台路由守卫引到登录页再回来。
// 登录态优先读 store；用户信息还没拉回时用 token 兑底，
// 并且要排除「本地残留了过期 token」的伪登录态。
const buyerLoggedIn = computed(
  () => userStore.isLoggedIn || (Boolean(getToken()) && !isSessionExpired()),
);
const buyButtonLabel = computed(() => {
  // 后端声明不可在线购买（模板未注册/品类不支持）时优先展示，不再提示「登录购买」
  if (selectedProduct.value?.purchase_available === false) {
    return "暂不支持在线购买";
  }
  if (soldOut.value) return "已售罄";
  if (submitting.value) return "提交中...";

  return buyerLoggedIn.value ? "立即购买" : "登录购买";
});

const FREQUENCY_UNIT = "GHz";

function isCpuConfig(cfg) {
  return isCpuConfigKey(cfg.key, cfg.label);
}

function isMemConfig(cfg) {
  return isMemoryConfigKey(cfg.key, cfg.label);
}

function stripFrequencyUnit(value) {
  const text = String(value || "").trim();

  if (!text) {
    return "";
  }

  return text.replace(/\s*GHz$/i, "");
}

function formatFrequencyValue(value) {
  const text = stripFrequencyUnit(value);

  if (!text) {
    return "";
  }

  return /^[+-]?\d+(?:\.\d+)?$/.test(text) ? `${text}${FREQUENCY_UNIT}` : text;
}

function formatFrequencyPair(baseFrequency, turboFrequency) {
  const base = formatFrequencyValue(baseFrequency);
  const turbo = formatFrequencyValue(turboFrequency);

  if (base && turbo) {
    return `${base}/${turbo}`;
  }

  if (base) {
    return base;
  }

  if (turbo) {
    return turbo;
  }

  // 两个主频都没有时返回空串：调用方按空值直接不渲染这一格，
  // 避免表格里出现一个孤零零的「-」
  return "";
}

const cpuConfigs = computed(() => machineConfigs.value.filter(isCpuConfig));
const memConfigs = computed(() => machineConfigs.value.filter(isMemConfig));
const cpuConfig = computed(() => cpuConfigs.value[0] || null);
const memConfig = computed(() => memConfigs.value[0] || null);
const otherMachineConfigs = computed(() =>
  machineConfigs.value.filter((cfg) => !isCpuConfig(cfg) && !isMemConfig(cfg)),
);
const desktopMachineExtraConfigs = computed(() => otherMachineConfigs.value);
const machineSpecSort = ref({
  key: "",
  direction: "",
});
const mobilePendingProductGroupKey = ref("");
const PRODUCT_DISPLAY_FIELDS = [
  "combined_display_name",
  "product_display_name",
  "display_name",
  "instance_spec_text",
  "instance_spec_alias",
  "cpu_memory_display",
  "cpu_display",
  "memory_display",
];

function parseMachineSpecNumber(value) {
  const text = String(value || "").trim();
  const match = text.match(/\d+(?:\.\d+)?/);
  return match ? Number(match[0]) : Number.NaN;
}

function resolveProductPriceNumber(product) {
  const pricingEntries = Array.isArray(product?.pricing_entries)
    ? product.pricing_entries
    : [];
  const monthlyEntry = pricingEntries.find(
    (item) => item?.cycle === "monthly" && Number(item?.amount || 0) > 0,
  );
  const fallbackEntry =
    monthlyEntry ||
    pricingEntries.find((item) => Number(item?.amount || 0) > 0);
  if (fallbackEntry) {
    return Number(fallbackEntry.amount || 0);
  }

  const pricing =
    product?.pricing && typeof product.pricing === "object"
      ? product.pricing
      : {};
  const monthlyAmount = Number(pricing.monthly || 0);
  if (monthlyAmount > 0) {
    return monthlyAmount;
  }

  const primaryPrice = Number(product?.primary_price || 0);
  return primaryPrice > 0 ? primaryPrice : Number.NaN;
}

function mergeProductPresentationSource(product, detailProduct = null) {
  if (!detailProduct) {
    return product || {};
  }

  const sourceProduct = { ...product, ...detailProduct };

  PRODUCT_DISPLAY_FIELDS.forEach((field) => {
    const listValue = String(product?.[field] || "").trim();
    if (listValue) {
      sourceProduct[field] = product[field];
    }
  });

  return sourceProduct;
}

function resolveMachineSpecSortValue(row) {
  if (machineSpecSort.value.key === "cpu") {
    return row.cpuValue;
  }

  if (machineSpecSort.value.key === "memory") {
    return row.memoryValue;
  }

  if (machineSpecSort.value.key === "price") {
    return row.basePriceValue;
  }

  return Number.NaN;
}

function setMachineSpecSort(key, direction) {
  machineSpecSort.value = { key, direction };
}

// 机器规格解析缓存：按 product.id 缓存解析结果，命中条件为 product 与选中 detail 的引用未变，
// 避免每次选中切换对所有 SKU 重复正则解析（仅重算选中商品那一行）
const desktopSpecRowCache = new Map();
const mobileSpecCache = new Map();

function resolveDesktopSpecRowBase(product) {
  const cacheKey = Number(product?.id || 0);
  if (!cacheKey) return null;

  const detailProduct =
    selectedProduct.value?.id === product.id ? selectedProduct.value : null;
  const detailRef = detailProduct || null;
  const cached = desktopSpecRowCache.get(cacheKey);
  if (
    cached &&
    cached.productRef === product &&
    cached.detailRef === detailRef
  ) {
    return cached.base;
  }

  const sourceProduct = mergeProductPresentationSource(product, detailProduct);
  const displayName = resolveProductDisplayName(sourceProduct);
  const specSource = String(
    sourceProduct.instance_spec_text ||
      sourceProduct.instance_spec_alias ||
      displayName ||
      "",
  ).trim();
  const cpuMemoryDisplay = String(
    sourceProduct.cpu_memory_display || "",
  ).trim();
  const configSpec = resolveMachineSpecSelection(sourceProduct.config_options, {
    cpu: sourceProduct.purchase_requires?.upstream_default_config?.cpu,
    memory: sourceProduct.purchase_requires?.upstream_default_config?.memory,
  });
  const spec = parseMachineSpecFromText(
    [
      cpuMemoryDisplay,
      specSource,
      displayName || "",
      configSpec.cpuRaw,
      configSpec.memoryRaw,
    ]
      .filter(Boolean)
      .join(" "),
  );
  const cpuText = String(sourceProduct.cpu_display || "").trim();
  const memoryText = normalizeMemorySpecText(sourceProduct.memory_display);
  const resolvedCpuText = cpuText || configSpec.cpuText || spec.cpuText || "";
  const resolvedMemoryText =
    memoryText || configSpec.memoryText || spec.memoryText || "";
  const rowName = buildMachineSpecDisplayName({
    combinedDisplayName: sourceProduct.combined_display_name,
    displayName,
    cpuText: resolvedCpuText,
    memoryText: resolvedMemoryText,
  });

  const base = {
    productId: product.id,
    name:
      rowName ||
      displayName ||
      buildInstanceSpecName(specSource, spec, product.id),
    family: spec.family,
    cpuText: resolvedCpuText || "-",
    memoryText: resolvedMemoryText || "-",
    processor: spec.processor,
    processorLabel: sourceProduct.cpu_model_name || spec.processor,
    // 主频文案在构建行数据时算一次（列表在配置/系统切换时会反复重渲染，
    // 模板里逐行调 formatFrequencyPair 是白跑）
    frequencyText: formatFrequencyPair(
      sourceProduct.cpu_base_frequency || "",
      sourceProduct.cpu_turbo_frequency || "",
    ),
    basePriceText: formatProductListPrice(product) || "-",
    cpuValue: parseMachineSpecNumber(resolvedCpuText),
    memoryValue: parseMachineSpecNumber(resolvedMemoryText),
    basePriceValue: resolveProductPriceNumber(product),
  };
  desktopSpecRowCache.set(cacheKey, {
    productRef: product,
    detailRef,
    base,
  });
  return base;
}

function resolveMobileSpecCached(product) {
  const cacheKey = Number(product?.id || 0);
  if (!cacheKey) return null;

  const detailProduct =
    selectedProduct.value?.id === product.id ? selectedProduct.value : null;
  const detailRef = detailProduct || null;
  const cached = mobileSpecCache.get(cacheKey);
  if (
    cached &&
    cached.productRef === product &&
    cached.detailRef === detailRef
  ) {
    return cached.value;
  }

  const value = resolveMobileProductSpec(product);
  mobileSpecCache.set(cacheKey, {
    productRef: product,
    detailRef,
    value,
  });
  return value;
}

// 库存标签：-1 = 不限库存；0 = 售罄；1~10 = 低库存（与吸底条 stockClass
// 的 10 台阈值同一口径，避免「低库存」与「库存紧张」两处判定分叉）
const LOW_STOCK_THRESHOLD = 10;

function resolveStockTag(stockValue) {
  const stock = Number(stockValue ?? -1);

  if (!Number.isFinite(stock) || stock < 0 || stock > LOW_STOCK_THRESHOLD) {
    return "";
  }

  return stock === 0 ? "售罄" : "低库存";
}

const desktopMachineSpecRows = computed(() => {
  if (!visibleProducts.value.length) {
    return [];
  }

  const rows = visibleProducts.value
    .map((product, index) => {
      const base = resolveDesktopSpecRowBase(product);
      if (!base) {
        return null;
      }

      // 库存不跟着展示字段缓存：列表接口带 stock（live_stock 净值），
      // 售罄行要同时阻止点击，所以在这里逐行读当前值
      const stock = Number(product?.stock ?? -1);

      return {
        ...base,
        id: `product-${product.id}`,
        active: selectedProductId.value === product.id,
        stockTag: resolveStockTag(stock),
        soldOut: stock === 0,
        // family 的上下文回退（当前分组名）不缓存，取实时值
        family:
          base.family ||
          activeChildName.value ||
          activeGroupName.value ||
          "通用型",
        originalIndex: index,
      };
    })
    .filter(Boolean);

  if (!machineSpecSort.value.key || !machineSpecSort.value.direction) {
    return rows;
  }

  return rows.slice().sort((left, right) => {
    const leftValue = resolveMachineSpecSortValue(left);
    const rightValue = resolveMachineSpecSortValue(right);
    const leftValid = Number.isFinite(leftValue);
    const rightValid = Number.isFinite(rightValue);

    if (!leftValid && !rightValid) {
      return left.originalIndex - right.originalIndex;
    }

    if (!leftValid) {
      return 1;
    }

    if (!rightValid) {
      return -1;
    }

    const factor = machineSpecSort.value.direction === "desc" ? -1 : 1;
    const result = (leftValue - rightValue) * factor;
    return result === 0 ? left.originalIndex - right.originalIndex : result;
  });
});

// 列表里出现任一库存状态（低库存 / 售罄）时才显示图例：
// 全部可售时没必要解释右下角那枚图标。
const hasStockHint = computed(() =>
  desktopMachineSpecRows.value.some((row) => Boolean(row.stockTag)),
);

const mobileProductSpecRows = computed(() =>
  visibleProducts.value
    .map((product, index) => {
      const base = resolveMobileSpecCached(product);
      return base ? { ...base, originalIndex: index } : null;
    })
    .filter(Boolean),
);
const selectedProductSummaryName = computed(() => {
  const productId = Number(
    selectedProductId.value || selectedProduct.value?.id || 0,
  );
  const listProduct =
    visibleProducts.value.find(
      (product) => Number(product.id || 0) === productId,
    ) || null;
  const sourceProduct = mergeProductPresentationSource(
    listProduct || selectedProduct.value,
    selectedProduct.value,
  );
  const displayName = resolveProductDisplayName(sourceProduct);
  const specSource = String(
    sourceProduct.instance_spec_text ||
      sourceProduct.instance_spec_alias ||
      displayName ||
      "",
  ).trim();
  const cpuMemoryDisplay = String(
    sourceProduct.cpu_memory_display || "",
  ).trim();
  const configSpec = resolveMachineSpecSelection(sourceProduct.config_options, {
    cpu: sourceProduct.purchase_requires?.upstream_default_config?.cpu,
    memory: sourceProduct.purchase_requires?.upstream_default_config?.memory,
  });
  const spec = parseMachineSpecFromText(
    [
      cpuMemoryDisplay,
      specSource,
      displayName,
      configSpec.cpuRaw,
      configSpec.memoryRaw,
    ]
      .filter(Boolean)
      .join(" "),
  );
  const cpuText =
    String(sourceProduct.cpu_display || "").trim() ||
    configSpec.cpuText ||
    spec.cpuText ||
    "";
  const memoryText =
    normalizeMemorySpecText(sourceProduct.memory_display) ||
    configSpec.memoryText ||
    spec.memoryText ||
    "";

  return (
    buildMachineSpecDisplayName({
      combinedDisplayName: sourceProduct.combined_display_name,
      displayName,
      cpuText,
      memoryText,
    }) || displayName
  );
});
const mobileProductSpecFamilies = computed(() => {
  const families = new Map();

  mobileProductSpecRows.value.forEach((row) => {
    if (!row.baseName || !row.cpuSlug || !row.memorySlug) {
      return;
    }

    const key = row.baseName.toLowerCase();
    if (!families.has(key)) {
      families.set(key, {
        key,
        label: row.baseName,
        baseName: row.baseName,
        products: [],
        originalIndex: row.originalIndex,
      });
    }

    families.get(key).products.push(row);
  });

  return Array.from(families.values()).sort(
    (left, right) => left.originalIndex - right.originalIndex,
  );
});
const mobileProductGroups = computed(() => {
  const groups = new Map();

  mobileProductSpecRows.value.forEach((row) => {
    if (!row.baseName || !row.cpuSlug || !row.memorySlug) {
      return;
    }

    const key = `${row.baseName.toLowerCase()}|${row.cpuSlug}`;
    if (!groups.has(key)) {
      groups.set(key, {
        key,
        label: row.baseName ? `${row.baseName}-${row.cpuSlug}` : row.cpuSlug,
        baseName: row.baseName,
        cpuText: row.cpuText,
        cpuValue: row.cpuValue,
        products: [],
        originalIndex: row.originalIndex,
      });
    }

    const group = groups.get(key);
    group.products.push(row);
  });

  return Array.from(groups.values())
    .map((group) => ({
      ...group,
      products: group.products.slice().sort(sortMobileSpecRows),
    }))
    .sort((left, right) => {
      const leftValid = Number.isFinite(left.cpuValue);
      const rightValid = Number.isFinite(right.cpuValue);

      if (leftValid && rightValid && left.cpuValue !== right.cpuValue) {
        return left.cpuValue - right.cpuValue;
      }

      if (leftValid !== rightValid) {
        return leftValid ? -1 : 1;
      }

      return left.originalIndex - right.originalIndex;
    });
});
const hasMobileProductGroups = computed(
  () =>
    visibleProducts.value.length > 0 &&
    mobileProductGroups.value.length > 0 &&
    mobileProductSpecRows.value.every(
      (row) => row.baseName && row.cpuSlug && row.memorySlug,
    ),
);
const selectedMobileSpecFamily = computed(() => {
  if (!hasMobileProductGroups.value) {
    return null;
  }

  const selectedGroup = selectedMobileProductGroup.value;
  return (
    mobileProductSpecFamilies.value.find(
      (family) => family.baseName === selectedGroup?.baseName,
    ) ||
    mobileProductSpecFamilies.value[0] ||
    null
  );
});
const selectedMobileProductGroup = computed(() => {
  if (!hasMobileProductGroups.value) {
    return null;
  }

  const selectedId = Number(selectedProductId.value || 0);
  return (
    mobileProductGroups.value.find((group) =>
      group.products.some((row) => row.productId === selectedId),
    ) ||
    mobileProductGroups.value[0] ||
    null
  );
});
const selectedMobileProductModelLabel = computed(() => {
  if (hasMobileProductGroups.value) {
    return selectedMobileProductGroup.value?.label || "";
  }
  const selectedId = Number(selectedProductId.value || 0);
  const matched = mobileProductSpecRows.value.find(
    (row) => row.productId === selectedId,
  );
  return matched?.baseName || selectedProductDisplayName.value;
});
const mobileSpecPickerLabel = computed(() =>
  hasMobileProductGroups.value
    ? selectedMobileSpecFamily.value?.label || ""
    : selectedMobileProductModelLabel.value,
);
const mobileGroupedCpuOptions = computed(() =>
  mobileProductGroups.value
    .filter(
      (group) =>
        !selectedMobileSpecFamily.value ||
        group.baseName === selectedMobileSpecFamily.value.baseName,
    )
    .map((group) => ({
      id: group.key,
      label: group.cpuText || group.label,
    })),
);
const mobileSpecFamilyOptions = computed(() =>
  mobileProductSpecFamilies.value.map((family) => ({
    id: family.key,
    label: family.label,
  })),
);
const mobileGroupedMemoryOptions = computed(
  () =>
    selectedMobileProductGroup.value?.products.map((row) => ({
      id: String(row.productId),
      label:
        row.memoryText ||
        row.memorySlug ||
        resolveProductDisplayName(row.product),
    })) || [],
);

const mobileCpuDrawer = ref(false);
const mobileMemDrawer = ref(false);
const mobileSpecFamilyDrawer = ref(false);
const mobileGroupedCpuDrawer = ref(false);
const mobileGroupedMemoryDrawer = ref(false);

async function openMobileProductGroupDrawer() {
  await openMobileProductDrawer();

  if (hasMobileProductGroups.value) {
    mobilePendingProductGroupKey.value =
      selectedMobileProductGroup.value?.key ||
      mobileProductGroups.value[0]?.key ||
      "";
  } else {
    mobilePendingProductGroupKey.value = "";
  }
}

function openMobileSpecPicker() {
  if (hasMobileProductGroups.value) {
    if (!mobileSpecFamilyOptions.value.length) {
      MessagePlugin.warning("当前商品没有可选的规格");
      return;
    }
    mobileSpecFamilyDrawer.value = true;
    return;
  }

  void openMobileProductGroupDrawer();
}

function findPreferredMobileProductId(group) {
  if (!group?.products?.length) {
    return 0;
  }

  const selectedId = Number(selectedProductId.value || 0);
  const currentMemory =
    mobileProductSpecRows.value.find((row) => row.productId === selectedId)
      ?.memorySlug || "";
  const matchedMemory = currentMemory
    ? group.products.find((row) => row.memorySlug === currentMemory)
    : null;

  return matchedMemory?.productId || group.products[0]?.productId || 0;
}

function findPreferredMobileGroup(groups) {
  if (!groups?.length) {
    return null;
  }

  const selectedId = Number(selectedProductId.value || 0);
  const currentRow = mobileProductSpecRows.value.find(
    (row) => row.productId === selectedId,
  );
  const currentCpuSlug = currentRow?.cpuSlug || "";
  const matchedCpu = currentCpuSlug
    ? groups.find((group) =>
        group.products.some((row) => row.cpuSlug === currentCpuSlug),
      )
    : null;

  return matchedCpu || groups[0];
}

function confirmMobileGroupedMemorySelection(productId) {
  mobileGroupedMemoryDrawer.value = false;
  const nextProductId = Number(productId || 0);
  if (nextProductId > 0) {
    selectProduct(nextProductId, { syncRoute: true });
  }
}

function confirmMobileGroupedCpuSelection(groupKey) {
  mobileGroupedCpuDrawer.value = false;
  const targetGroup = mobileProductGroups.value.find(
    (group) => group.key === groupKey,
  );
  const nextProductId = findPreferredMobileProductId(targetGroup);
  if (nextProductId > 0) {
    selectProduct(nextProductId, { syncRoute: true });
  }
}

function confirmMobileSpecFamilySelection(familyKey) {
  mobileSpecFamilyDrawer.value = false;
  const targetFamily = mobileProductSpecFamilies.value.find(
    (family) => family.key === familyKey,
  );
  if (!targetFamily) {
    return;
  }

  const targetGroups = mobileProductGroups.value.filter(
    (group) => group.baseName === targetFamily.baseName,
  );
  const targetGroup = findPreferredMobileGroup(targetGroups);
  const nextProductId = findPreferredMobileProductId(targetGroup);
  if (nextProductId > 0) {
    selectProduct(nextProductId, { syncRoute: true });
  }
}

function confirmMobileProductSelection() {
  if (hasMobileProductGroups.value) {
    const targetGroup =
      mobileProductGroups.value.find(
        (group) => group.key === mobilePendingProductGroupKey.value,
      ) ||
      selectedMobileProductGroup.value ||
      mobileProductGroups.value[0];
    const nextProductId = findPreferredMobileProductId(targetGroup);
    if (nextProductId > 0) {
      selectProduct(nextProductId, { syncRoute: true });
    }

    mobileProductDrawer.value = false;
    return;
  }

  if (mobilePendingProductId.value) {
    confirmRawMobileProductSelection();
  } else {
    mobileProductDrawer.value = false;
  }
}

function confirmCpuSelection(optionId) {
  mobileCpuDrawer.value = false;
  if (optionId && cpuConfig.value) {
    configForm[cpuConfig.value.key] = optionId;
  }
}

function confirmMemSelection(optionId) {
  mobileMemDrawer.value = false;
  if (optionId && memConfig.value) {
    configForm[memConfig.value.key] = optionId;
  }
}

function selectDesktopMachineSpec(row) {
  if (row.productId) {
    selectProduct(row.productId, { syncRoute: true });
  }
}

// 售罄行不可选：按钮留在 DOM 里（保留价格与说明可见），只是不进 Tab 序、
// 点上去也不切商品
function handleDesktopSpecRowClick(row) {
  if (row.soldOut) return;

  selectDesktopMachineSpec(row);
}

function isRangeConfig(cfg) {
  return cfg.isNumber;
}

function confirmOsSelection(groupId, versionId) {
  mobileOsDrawer.value = false;
  const group = osGroups.value.find((g) => g.id === groupId);
  if (group) {
    selectOsGroup(group);
    if (versionId) {
      configForm.os = versionId;
    }
  }
}

// 手机端系统卡内下拉的选项：与桌面版本按钮组同一份 currentOsGroup.versions
function osVersionSelectOptions(os) {
  return (os?.versions || []).map((item) => ({
    value: item.id,
    label: item.label,
  }));
}

async function handleDesktopGroupChange(value) {
  const nextGroupId = Number(value || 0);
  if (!nextGroupId) {
    return;
  }

  try {
    await switchGroup(nextGroupId);
  } catch {
    // 品类目录请求失败会 throw；桌面下拉切换此前是 void 调用，失败后
    // 下拉已切到新值但列表还是旧数据，且控制台只有 unhandled rejection。
    MessagePlugin.warning("目录加载失败，请重新选择地区");
  }
}

function handleDesktopChildChange(value) {
  const nextChildId = Number(value || 0);
  if (!nextChildId) {
    return;
  }

  switchChild(nextChildId);
}
</script>

<style scoped lang="scss" src="./page.scss"></style>
