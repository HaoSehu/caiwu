<template>
  <page-container class="user-detail-page">
    <!-- 详情页骨架（docs/DESIGN.md §5.1）：页头承载「返回 + 实体标题 + 右侧操作组」，
         概览区只放状态/联系方式与关键指标，tabs 与主体由页面自理。
         工具栏保留手动刷新：用户在控制台的改绑、工单状态等外部变更不会走本页的保存流程，
         没有刷新入口就只能整路由重载。 -->
    <detail-page-layout
      :mobile-view="isMobile ? 'detail' : undefined"
      :title="user.nickname || user.email || (user.id ? `用户 #${user.id}` : '用户详情')"
      :subtitle="[user.phone, user.company].filter(Boolean).join(' · ')"
      back-text="返回用户列表"
      @back="goBack"
    >
      <template #header-extra>
        <a-button
          v-if="canLoginAs"
          :disabled="!user.id"
          :loading="loginAsLoading"
          type="primary"
          @click="handleLoginAs"
        >
          代登录
        </a-button>
        <a-button :disabled="!user.id" @click="openEditDialog">编辑资料</a-button>
        <a-button :loading="detailLoading" type="outline" @click="refreshDetail">刷新</a-button>
      </template>

      <template #summary>
        <div class="user-detail-overview">
          <div class="user-detail-overview__identity">
            <!-- 首屏未拿到用户数据时出骨架，避免先闪一帧空标签（审查条目 P2-12） -->
            <a-skeleton v-if="detailLoading && !user.id" :animation="true" aria-busy="true">
              <a-skeleton-line :rows="1" :line-height="24" :widths="['160px']" />
              <a-skeleton-line :rows="1" :line-height="16" :widths="['280px']" />
            </a-skeleton>
            <template v-else>
              <div class="user-detail-overview__tags">
                <a-tag :color="arcoTagColor(Number(user.status) === 1 ? 'success' : 'danger')">
                  {{ Number(user.status) === 1 ? '正常' : '禁用' }}
                </a-tag>
                <a-tag :color="arcoTagColor(isVerified ? 'success' : 'warning')">
                  {{ isVerified ? '已实名' : '未实名' }}
                </a-tag>
                <span class="user-detail-overview__id">ID：{{ user.id || '-' }}</span>
                <a-tooltip content="复制用户 ID" position="top">
                  <a-button
                    v-if="user.id"
                    shape="square"
                    size="small"
                    class="copy-btn"
                    aria-label="复制用户 ID"
                    type="text"
                    @click="copyField('用户 ID', user.id)"
                  >
                    <template #icon><icon-copy /></template>
                  </a-button>
                </a-tooltip>
              </div>
              <div class="user-detail-overview__contact">
                <span v-if="user.email">邮箱：{{ user.email }}</span>
                <span v-if="user.phone">手机：{{ user.phone }}</span>
                <span v-if="user.company">公司：{{ user.company }}</span>
              </div>
            </template>
          </div>

          <div class="user-detail-overview__metrics">
            <div v-for="item in statCards" :key="item.key" class="overview-metric" :title="item.hint">
              <span class="overview-metric__label">{{ item.label }}</span>
              <strong class="overview-metric__value" :class="`text-${item.tone}`">{{ item.value }}</strong>
            </div>
          </div>
        </div>
      </template>

      <a-card :bordered="false" class="general-card">
        <a-tabs :active-key="activeTab" @change="handleTabChange">
          <a-tab-pane key="basic" title="基本信息" />
          <a-tab-pane key="referral" title="推荐信息" />
          <a-tab-pane key="services" title="产品/服务" />
          <a-tab-pane key="invoices" title="账单" />
          <a-tab-pane key="orders" title="订单" />
          <a-tab-pane key="recharges" title="充值记录" />
          <a-tab-pane key="apiKeys" title="API 密钥" />
          <a-tab-pane key="tickets" title="工单" />
          <a-tab-pane key="logs" title="操作日志" />
          <a-tab-pane key="notices" title="通知记录" />
        </a-tabs>

        <section v-if="activeTab === 'basic'" class="user-detail-section">
          <div class="basic-grid">
            <div class="user-detail-subpanel">
              <h3 class="user-detail-subpanel__title">基础信息</h3>
              <div class="info-grid">
                <div v-for="item in infoItems" :key="item.label" class="info-field">
                  <span class="info-label">{{ item.label }}</span>
                  <span
                    class="info-value"
                    :class="item.tone ? `text-${item.tone}` : ''"
                    :title="`点击复制 ${item.label}`"
                    role="button"
                    tabindex="0"
                    :aria-label="`复制 ${item.label}：${item.value}`"
                    @click="copyField(item.label, item.value)"
                    @keydown.enter.prevent="copyField(item.label, item.value)"
                    @keydown.space.prevent="copyField(item.label, item.value)"
                  >
                    {{ item.value }}
                  </span>
                </div>
              </div>
            </div>
            <div class="user-detail-subpanel">
              <div class="user-detail-subpanel__header">
                <h3 class="user-detail-subpanel__title">管理员备注</h3>
                <a-button v-if="!noteEditing" size="small" type="primary" @click="startEditNote">编辑</a-button>
              </div>
              <div v-if="!noteEditing" class="user-note" :class="{ 'is-empty': !user.admin_note }">
                {{ user.admin_note || '暂无备注' }}
              </div>
              <div v-else class="note-edit">
                <a-textarea
                  v-model="noteForm"
                  placeholder="输入管理员备注"
                  :maxlength="500"
                  :autosize="{ minRows: 3, maxRows: 6 }"
                />
                <div class="note-edit-footer">
                  <span class="note-char-count" :class="{ 'is-over': noteForm.length >= 500 }"
                    >{{ noteForm.length }} / 500</span
                  >
                  <div class="note-edit-actions">
                    <a-button size="small" @click="noteEditing = false">取消</a-button>
                    <a-button
                      size="small"
                      type="primary"
                      :loading="noteSaving"
                      :disabled="noteForm.length > 500"
                      @click="saveNote"
                      >保存</a-button
                    >
                  </div>
                </div>
              </div>
            </div>
          </div>
        </section>

        <section v-else-if="activeTab === 'referral'" class="user-detail-section">
          <div class="referral-strip">
            <div v-for="item in referralItems" :key="item.label" class="referral-item">
              <span>{{ item.label }}</span>
              <strong :class="item.tone ? `text-${item.tone}` : ''">{{ item.value }}</strong>
            </div>
          </div>
          <a-table
            row-key="id"
            :data="recentReferrals"
            :columns="recentReferralColumns"
            :loading="detailLoading"
            aria-label="推荐关系列表"
            :pagination="false"
          >
            <template #empty>
              <a-empty description="暂无数据" />
            </template>
            <template #referralUser="{ record }">
              <strong>{{ record.nickname || record.display_name || record.email || '-' }}</strong>
              <p class="table-subtext">{{ record.email || '-' }}</p>
            </template>
            <template #referredAt="{ record }">{{ formatDateTime(record.referred_at || record.created_at) }}</template>
          </a-table>
        </section>

        <section v-else-if="activeTab === 'services'" class="user-detail-section">
          <div class="detail-toolbar">
            <a-input
              v-model:model-value="services.filters.keyword as string"
              allow-clear
              placeholder="搜索服务名、域名、账单号、配置名"
              @press-enter="searchServices"
              @clear="searchServices"
            >
              <template #suffix><icon-search /></template>
            </a-input>
            <a-select
              v-model:model-value="services.filters.status as string"
              multiple
              allow-clear
              :min-collapsed-num="1"
              placeholder="状态"
              @change="searchServices"
            >
              <a-option
                v-for="option in serviceStatusOptions"
                :key="option.value"
                :label="option.label"
                :value="option.value"
              />
            </a-select>
            <a-button type="primary" @click="searchServices">查询</a-button>
            <a-button @click="resetServicesFilters">重置</a-button>
            <a-button type="primary" @click="addServiceDialogRef?.open()">新建实例</a-button>
            <a-button :loading="services.refreshingStatus" @click="handleRefreshServicesStatus">批量刷新状态</a-button>
          </div>
          <!-- 手机端改用卡片：服务表 10 列合计 1480px，窄屏只能横向滚，
               金额/到期/状态这些关键信息看不全 -->
          <div v-if="isMobile" class="user-services-cards" data-mobile-view="card">
            <a-spin :loading="services.loading">
              <div v-if="services.list.length" class="user-services-cards__stack">
                <mobile-record-card
                  v-for="row in services.list"
                  :key="row.id"
                  :title="serviceName(row)"
                  :description="row.domain || ''"
                  :status-label="serviceStatusLabel(row.status)"
                  :status-theme="serviceStatusTheme(row.status)"
                  :rows="serviceCardRows(row)"
                  :action-options="serviceCardActions()"
                  @action="(value) => handleServiceCardAction(row, value)"
                />
              </div>
              <a-empty
                v-else
                :description="services.loading ? '加载中…' : hasActiveServiceFilters ? '未找到匹配结果' : '暂无数据'"
              />
            </a-spin>
            <a-pagination
              v-if="services.total > 0"
              :current="services.page"
              :page-size="services.pageSize"
              :total="services.total"
              :page-size-options="[10, 20, 50]"
              class="user-services-cards__pagination"
              @page-change="(page: number) => handleServicesPageChange({ current: page } as any)"
            />
          </div>
          <div v-else class="table-scroll">
            <a-table
              row-key="id"
              :data="services.list"
              :columns="serviceColumns"
              :loading="services.loading"
              :pagination="paginationOf(services)"
              aria-label="用户服务列表"
              @page-change="(page: number) => handleServicesPageChange({ current: page } as any)"
            >
              <template #empty>
                <a-empty
                  :description="services.loading ? '加载中…' : hasActiveServiceFilters ? '未找到匹配结果' : '暂无数据'"
                />
              </template>
              <template #serviceName="{ record }">
                <strong>{{ serviceName(record) }}</strong>
                <p class="table-subtext">{{ record.domain || record.product?.group_name || '-' }}</p>
              </template>
              <template #serviceAmount="{ record }">{{ formatMoney(record.amount) }}</template>
              <template #serviceStatus="{ record }">
                <a-tag :color="arcoTagColor(serviceStatusTheme(record.status))">{{
                  serviceStatusLabel(record.status)
                }}</a-tag>
              </template>
              <template #servicePeriod="{ record }">
                <div class="stack-cell">
                  <strong>{{ formatDateTime(record.created_at) }}</strong>
                  <span>到期 {{ formatDateTime(record.expires_at) }}</span>
                </div>
              </template>
              <template #serviceOperation="{ record }">
                <div class="record-actions">
                  <a-button size="small" type="primary" @click="goToServiceConsole(record)">管理</a-button>
                  <a-button
                    size="small"
                    :loading="services.refreshingId === record.id"
                    type="text"
                    @click="handleRefreshService(record)"
                    >刷新</a-button
                  >
                  <a-button size="small" status="danger" type="text" @click="handleDeleteServiceRow(record)"
                    >删除</a-button
                  >
                </div>
              </template>
            </a-table>
          </div>
        </section>

        <section v-else-if="activeTab === 'invoices'" class="user-detail-section">
          <div class="detail-toolbar compact">
            <a-select v-model="invoices.filters.status" allow-clear placeholder="状态" @change="searchInvoices">
              <a-option
                v-for="option in invoiceStatusOptions"
                :key="option.value"
                :label="option.label"
                :value="option.value"
              />
            </a-select>
            <a-select v-model="invoices.filters.type" allow-clear placeholder="类型" @change="searchInvoices">
              <a-option
                v-for="option in invoiceTypeOptions"
                :key="option.value"
                :label="option.label"
                :value="option.value"
              />
            </a-select>
            <a-button v-if="canManualInvoice" type="primary" @click="openManualInvoiceDialog">补录账单</a-button>
          </div>
          <div class="table-scroll">
            <a-table
              row-key="id"
              :data="invoices.list"
              :columns="invoiceColumns"
              :loading="invoices.loading"
              :pagination="paginationOf(invoices)"
              aria-label="用户账单列表"
              @page-change="(page: number) => handleInvoicesPageChange({ current: page } as any)"
            >
              <template #empty>
                <a-empty
                  :description="invoices.loading ? '加载中…' : hasActiveInvoiceFilters ? '未找到匹配结果' : '暂无数据'"
                />
              </template>
              <template #invoiceAmount="{ record }">{{ formatMoney(record.amount) }}</template>
              <template #invoiceStatus="{ record }">
                <a-tag :color="arcoTagColor(invoiceStatusTheme(record.status))">{{
                  invoiceStatusLabel(record.status)
                }}</a-tag>
              </template>
              <template #invoiceType="{ record }">{{ record.type_label || invoiceTypeLabel(record.type) }}</template>
              <template #invoicePeriod="{ record }">
                <div class="stack-cell">
                  <strong>{{ formatDateTime(record.created_at) }}</strong>
                  <span>支付 {{ record.paid_at ? formatDateTime(record.paid_at) : '未支付' }}</span>
                </div>
              </template>
              <template #invoiceOperation="{ record }">
                <div class="record-actions">
                  <a-button size="small" type="primary" @click="goToInvoiceDetail(record)">详情</a-button>
                  <a-button
                    v-if="isCancelableInvoice(record)"
                    size="small"
                    status="danger"
                    type="text"
                    @click="handleCancelInvoice(record)"
                    >取消</a-button
                  >
                </div>
              </template>
            </a-table>
          </div>
        </section>

        <section v-else-if="activeTab === 'tickets'" class="user-detail-section">
          <div class="table-scroll">
            <a-table
              row-key="id"
              :data="tickets.list"
              :columns="ticketColumns"
              :loading="tickets.loading"
              :pagination="paginationOf(tickets)"
              aria-label="用户工单列表"
              @page-change="(page: number) => handleTicketsPageChange({ current: page } as any)"
            >
              <template #empty>
                <a-empty :description="tickets.loading ? '加载中…' : '暂无数据'" />
              </template>
              <template #ticketPriority="{ record }">
                <a-tag :color="arcoTagColor(priorityTheme(record.priority))">{{
                  priorityLabel(record.priority)
                }}</a-tag>
              </template>
              <template #ticketStatus="{ record }">
                <a-tag :color="arcoTagColor(ticketStatusTheme(record.status))">{{
                  ticketStatusLabel(record.status)
                }}</a-tag>
              </template>
              <template #ticketCreated="{ record }">{{ formatDateTime(record.created_at) }}</template>
            </a-table>
          </div>
        </section>

        <section v-else-if="activeTab === 'logs'" class="user-detail-section">
          <div class="detail-toolbar compact">
            <a-date-picker
              v-model:model-value="logs.filters.start_date as string"
              allow-clear
              placeholder="开始日期"
              @change="searchLogs"
            />
            <a-date-picker
              v-model:model-value="logs.filters.end_date as string"
              allow-clear
              placeholder="结束日期"
              @change="searchLogs"
            />
            <a-input
              v-model:model-value="logs.filters.keyword as string"
              allow-clear
              placeholder="描述"
              @press-enter="searchLogs"
              @clear="searchLogs"
            />
            <a-input
              v-model:model-value="logs.filters.ip_address as string"
              allow-clear
              placeholder="IP 地址"
              @press-enter="searchLogs"
              @clear="searchLogs"
            />
            <a-select v-model="logs.filters.source" allow-clear placeholder="来源" @change="searchLogs">
              <a-option value="web" label="Web" />
              <a-option value="api" label="API" />
            </a-select>
            <a-button type="primary" @click="searchLogs">查询</a-button>
            <a-button @click="resetLogsFilters">重置</a-button>
          </div>
          <div class="table-scroll">
            <a-table
              row-key="id"
              :data="logs.list"
              :columns="logColumns"
              :loading="logs.loading"
              :pagination="paginationOf(logs)"
              aria-label="用户操作日志列表"
              @page-change="(page: number) => handleLogsPageChange({ current: page } as any)"
            >
              <template #empty>
                <a-empty
                  :description="logs.loading ? '加载中…' : hasActiveLogFilters ? '未找到匹配结果' : '暂无数据'"
                />
              </template>
              <template #logTime="{ record }">{{ formatDateTime(record.created_at) }}</template>
            </a-table>
          </div>
        </section>

        <section v-else-if="activeTab === 'notices'" class="user-detail-section">
          <div class="detail-toolbar compact">
            <a-radio-group v-model="notices.channel" type="button" @change="reloadNotices">
              <a-radio value="email">邮件</a-radio>
              <a-radio value="sms">短信</a-radio>
            </a-radio-group>
          </div>
          <div class="table-scroll">
            <a-table
              row-key="id"
              :data="notices.list"
              :columns="noticeColumns"
              :loading="notices.loading"
              :pagination="paginationOf(notices)"
              aria-label="用户通知列表"
              @page-change="(page: number) => handleNoticesPageChange({ current: page } as any)"
            >
              <template #empty>
                <a-empty :description="notices.loading ? '加载中…' : '暂无数据'" />
              </template>
              <template #noticeTarget="{ record }">{{
                notices.channel === 'email' ? record.to_email : record.phone
              }}</template>
              <template #noticeTitle="{ record }">{{
                notices.channel === 'email' ? record.subject : record.template_code
              }}</template>
              <template #noticeStatus="{ record }">
                <a-tag :color="arcoTagColor(noticeTheme(record.status))">{{ noticeLabel(record.status) }}</a-tag>
              </template>
              <template #noticeTime="{ record }">{{ formatDateTime(record.sent_at || record.created_at) }}</template>
            </a-table>
          </div>
        </section>

        <!-- 订单/充值记录 tab：首次激活挂载后常驻（v-show），避免来回切换丢失已加载数据 -->
        <orders-tab
          v-if="loadedTabs.orders"
          v-show="activeTab === 'orders'"
          ref="ordersTabRef"
          :user-id="userId"
          @changed="handleOrdersChanged"
        />
        <recharges-tab
          v-if="loadedTabs.recharges"
          v-show="activeTab === 'recharges'"
          ref="rechargesTabRef"
          :user-id="userId"
          @recharge="openRechargeDialog()"
        />
        <!-- API 密钥：只读检索 + 风控处置；子组件 onMounted 自加载，这里只负责首次挂载 -->
        <api-keys-tab v-if="loadedTabs.apiKeys" v-show="activeTab === 'apiKeys'" :user-id="userId" />
      </a-card>

      <a-modal
        v-model:visible="editVisible"
        title="编辑资料"
        width="min(560px, calc(100vw - 32px))"
        ok-text="确定"
        :ok-loading="saveLoading"
        :on-before-ok="handleSave"
        @cancel="editVisible = false"
      >
        <!-- 弹窗内表单按 docs/DESIGN.md §4.4 固定右对齐：跨断点切换对齐方式会让同一表单
               在手机与桌面呈现两套版式；窄屏靠 label 宽度自适应（下方样式）容纳长标签 -->
        <a-form ref="editFormRef" :model="editForm" :rules="editRules" label-align="right">
          <a-form-item label="邮箱">
            <a-input :value="user.email || '-'" disabled />
          </a-form-item>
          <a-form-item label="昵称" field="nickname">
            <a-input v-model="editForm.nickname" />
          </a-form-item>
          <a-form-item label="手机号" field="phone">
            <a-input v-model="editForm.phone" :maxlength="11" />
          </a-form-item>
          <a-form-item label="新密码" field="password">
            <a-input v-model="editForm.password" type="password" placeholder="留空则不修改" />
          </a-form-item>
          <a-form-item label="状态" field="status">
            <a-switch v-model="editForm.status" :checked-value="1" :unchecked-value="0" />
          </a-form-item>
          <a-form-item label="会员等级" field="member_level_id">
            <!-- 行内控件与说明必须包成同一列：t-form__controls-content 是 flex 行，
                   直接并列会让说明文字被挤到控件右侧成为一条窄栏 -->
            <div class="member-level-edit-field">
              <div class="member-level-edit-row">
                <a-select
                  v-model="editForm.member_level_id"
                  :options="memberLevelOptions"
                  allow-clear
                  placeholder="未分级"
                  @change="handleMemberLevelChange"
                />
                <a-tag v-if="user.member_level_id" color="green">已指定</a-tag>
                <a-tag v-else color="gray">未分级</a-tag>
              </div>
              <div class="member-level-edit-tip">
                会员等级由管理员直接指定（不再按销售额自动升级）；清空下拉即置为未分级。
              </div>
            </div>
          </a-form-item>
          <a-form-item label="推广大使" field="promotion_ambassador_id">
            <div class="member-level-edit-field">
              <div class="member-level-edit-row">
                <a-select
                  v-model="editForm.promotion_ambassador_id"
                  :options="promotionAmbassadorOptions"
                  allow-clear
                  placeholder="未指派"
                  @change="handlePromotionAmbassadorChange"
                />
                <a-tag v-if="user.promotion_ambassador_id" color="green">已指派</a-tag>
                <a-tag v-else color="gray">未指派</a-tag>
              </div>
              <div class="member-level-edit-tip">推广大使决定邀请返利比例；未指派时按系统设置的全局返利比例计算。</div>
            </div>
          </a-form-item>
        </a-form>
      </a-modal>

      <a-modal
        v-model:visible="rechargeVisible"
        title="资金管理"
        width="min(480px, calc(100vw - 32px))"
        ok-text="确定"
        :ok-loading="rechargeLoading"
        :on-before-ok="handleRecharge"
        @cancel="rechargeVisible = false"
      >
        <a-form ref="rechargeFormRef" :model="rechargeForm" :rules="rechargeRules" label-align="right">
          <a-form-item label="用户">
            <a-input :value="rechargeForm.email" disabled />
          </a-form-item>
          <a-form-item label="操作类型" field="type">
            <a-radio-group v-model="rechargeForm.type">
              <a-radio value="increase">增加余额</a-radio>
              <a-radio value="decrease">扣减余额</a-radio>
            </a-radio-group>
          </a-form-item>
          <a-form-item label="金额" field="amount">
            <a-input-number
              v-model="rechargeForm.amount"
              :min="0.01"
              :max="999999"
              :precision="2"
              style="width: 100%"
            />
          </a-form-item>
          <a-form-item label="备注" field="remark">
            <a-input v-model="rechargeForm.remark" placeholder="请填写操作原因" />
          </a-form-item>
        </a-form>
      </a-modal>

      <add-service-dialog ref="addServiceDialogRef" :user-id="userId" @created="handleAddServiceCreated" />

      <a-modal
        v-model:visible="manualInvoiceVisible"
        title="补录账单"
        width="min(560px, calc(100vw - 32px))"
        ok-text="确定"
        :ok-loading="manualInvoiceSubmitting"
        :on-before-ok="handleManualInvoiceSubmit"
        @cancel="manualInvoiceVisible = false"
      >
        <a-alert
          type="info"
          title="补录用于登记系统外收付款，仅生成手工账单与支付记录，不改变用户余额、不产生资金流水。"
        />
        <a-form ref="manualInvoiceFormRef" :model="manualInvoiceForm" :rules="manualInvoiceRules" label-align="right">
          <a-form-item label="金额" field="amount">
            <a-input-number
              v-model="manualInvoiceForm.amount"
              :min="0.01"
              :max="999999"
              :precision="2"
              style="width: 100%"
            />
          </a-form-item>
          <a-form-item label="付款时间">
            <a-date-picker
              v-model="manualInvoiceForm.paid_at"
              enable-time-picker
              allow-clear
              :disable-date="manualInvoicePaidAtLimit"
              placeholder="默认当前时间"
              style="width: 100%"
            />
          </a-form-item>
          <a-form-item label="支付方式" field="payment_gateway">
            <a-select v-model="manualInvoiceForm.payment_gateway" placeholder="登记系统外收款渠道">
              <a-option
                v-for="option in paymentMethodOptions"
                :key="option.value"
                :label="option.label"
                :value="option.value"
              />
            </a-select>
          </a-form-item>
          <a-form-item label="交易号">
            <a-input
              v-model="manualInvoiceForm.trade_no"
              allow-clear
              placeholder="线下收款凭证号（选填，同用户内查重）"
            />
          </a-form-item>
          <a-form-item label="备注" field="remark">
            <a-textarea v-model="manualInvoiceForm.remark" :maxlength="200" placeholder="请填写补录原因" />
          </a-form-item>
        </a-form>
      </a-modal>
    </detail-page-layout>
  </page-container>
</template>
<script setup lang="ts">
import './index.less';

import type { FieldRule, FormInstance, TableColumnData } from '@arco-design/web-vue';
import { Message, Modal } from '@arco-design/web-vue';
import { IconCopy, IconSearch } from '@arco-design/web-vue/es/icon';
import {
  INVOICE_STATUS_MAP,
  MANUAL_PAYMENT_METHOD_MAP,
  SERVICE_STATUS_MAP,
  toSelectOptions,
} from '@caiwu/shared/statusConfig';
import dayjs from 'dayjs';
import { computed, onMounted, reactive, ref, watch } from 'vue';
import { useRoute, useRouter } from 'vue-router';

import { adminApi } from '@/api/admin';
import type { AdminUser, ManualPaymentGateway, PageParams } from '@/api/user';
import { userApi } from '@/api/user';
import DetailPageLayout from '@/components/layout/DetailPageLayout.vue';
import PageContainer from '@/components/layout/PageContainer.vue';
import type { MobileRecordCardAction } from '@/components/mobile-record-card/index.vue';
import MobileRecordCard from '@/components/mobile-record-card/index.vue';
import { AdminPermissions } from '@/constants/permissions';
import { MOBILE_MEDIA_QUERY, useMediaQuery } from '@/hooks/useMediaQuery';
import { arcoTagColor } from '@/utils/arcoStatus';
import { copyToClipboard, fieldValue, formatDateTime, formatMoney } from '@/utils/format';
import { phoneRule, required } from '@/utils/formRules';
import { hasAdminPermission } from '@/utils/permission';
import { errorMessage } from '@/utils/userMessage';

import AddServiceDialog from './components/AddServiceDialog.vue';
import ApiKeysTab from './components/ApiKeysTab.vue';
import OrdersTab from './components/OrdersTab.vue';
import RechargesTab from './components/RechargesTab.vue';
import { useLoginAs } from './composables/useLoginAs';
import { buildServiceListItem } from './serviceDetailModel';
import {
  invoiceStatusLabel,
  invoiceStatusTheme,
  invoiceTypeLabel,
  noticeLabel,
  noticeTheme,
  priorityLabel,
  priorityTheme,
  serviceStatusLabel,
  serviceStatusTheme,
  ticketStatusLabel,
  ticketStatusTheme,
} from './statusDisplay';

defineOptions({ name: 'AdminUserDetail' });

type TabName =
  'basic' | 'referral' | 'services' | 'invoices' | 'orders' | 'recharges' | 'apiKeys' | 'tickets' | 'logs' | 'notices';
type Row = Record<string, any>;

interface PageState {
  loading: boolean;
  /** 行级「刷新」loading：只让被点的那一行转圈，避免整表所有刷新按钮同时 pending。 */
  refreshingId?: number | string | null;
  refreshingStatus?: boolean;
  list: Row[];
  total: number;
  page: number;
  pageSize: number;
  filters: Record<string, string | number | number[]>;
  channel?: 'email' | 'sms';
}

const route = useRoute();
const router = useRouter();

/** 详情与各标签页列表的请求序号，用于丢弃过期响应（docs/FRONTEND.md） */
let detailRequestSeq = 0;
const pageStateRequestSeq: Record<string, number> = {};

// 初值为 true：首帧直接出概览骨架，否则会先闪一帧空白概览卡再被骨架替换（审查条目 P2-12）
const detailLoading = ref(true);
const saveLoading = ref(false);
const rechargeLoading = ref(false);
const VALID_DETAIL_TABS: TabName[] = [
  'basic',
  'referral',
  'services',
  'invoices',
  'orders',
  'recharges',
  'apiKeys',
  'tickets',
  'logs',
  'notices',
];
const initialTab = route.query.tab as string;
const activeTab = ref<TabName>(
  initialTab && VALID_DETAIL_TABS.includes(initialTab as TabName) ? (initialTab as TabName) : 'basic',
);
// 已下线的 tab（如 balance）经旧链接进入时回退基本信息并清掉残留 query，避免地址栏与视图不一致
if (initialTab && !VALID_DETAIL_TABS.includes(initialTab as TabName)) {
  router.replace({ query: { ...route.query, tab: undefined } });
}
const loadedTabs = reactive<Record<string, boolean>>({});
const user = ref<AdminUser>({ id: 0, status: 1 });

// 手机端形态：与 CSS 断点同源；桌面端不渲染 data-mobile-view
const isMobile = useMediaQuery(MOBILE_MEDIA_QUERY);

const stats = ref<Record<string, number | string>>({});
const referral = ref<Record<string, any>>({});

const editVisible = ref(false);
const rechargeVisible = ref(false);
const editFormRef = ref<FormInstance>();
const rechargeFormRef = ref<FormInstance>();
const editForm = reactive({
  nickname: '',
  phone: '',
  password: '',
  status: 1,
  member_level_id: null as number | null,
  member_level_changed: false,
  promotion_ambassador_id: null as number | null,
  promotion_ambassador_changed: false,
});
const noteEditing = ref(false);
const noteSaving = ref(false);
const noteForm = ref('');
const memberLevelOptions = ref<Array<{ label: string; value: number }>>([]);
const promotionAmbassadorOptions = ref<Array<{ label: string; value: number }>>([]);
const rechargeForm = reactive({ email: '', type: 'increase', amount: 0, remark: '' });
// 充值幂等键：打开对话框时生成，提交复用；成功后由 openRechargeDialog 重新生成
const rechargeIdempotencyKey = ref('');
const manualInvoiceVisible = ref(false);
const manualInvoiceSubmitting = ref(false);
const manualInvoiceFormRef = ref<FormInstance>();
const manualInvoiceForm = reactive({
  amount: 0,
  paid_at: '',
  trade_no: '',
  payment_gateway: 'bank_transfer' as ManualPaymentGateway,
  remark: '',
});
const manualInvoiceRules: Record<string, FieldRule[]> = {
  amount: [required('请输入补录金额')],
  payment_gateway: [required('请选择支付方式')],
  remark: [required('请填写补录原因')],
  // 后端以 before_or_equal:now 校验付款时间，未来时间会被 422 拒绝，前端提前拦截
  paid_at: [
    {
      validator: (val) => !val || !dayjs(String(val)).isAfter(dayjs()),
      message: '付款时间不能晚于当前时间',
    },
  ],
};
// 付款日期选择上限（禁用未来日期），打开对话框时刷新，配合 paid_at 校验兜住具体时间
const manualInvoicePaidAtLimit = ref({ after: dayjs().format('YYYY-MM-DD') });
const paymentMethodOptions = toSelectOptions(MANUAL_PAYMENT_METHOD_MAP, false);
const canLoginAs = computed(() => hasAdminPermission(AdminPermissions.USER_LOGIN_AS));
const canManualInvoice = computed(() => hasAdminPermission(AdminPermissions.INVOICE_MANUAL_ENTRY));
const ordersTabRef = ref<InstanceType<typeof OrdersTab>>();
const rechargesTabRef = ref<InstanceType<typeof RechargesTab>>();
const addServiceDialogRef = ref<InstanceType<typeof AddServiceDialog>>();

// 服务列表默认只看「在用」的实例：开通中(0) / 运行中(1) / 已暂停(2) / 异常(4)，
// 「已删除(3)」需要用户主动选才会出现；重置也回到这组默认值
const DEFAULT_SERVICE_STATUS_FILTER = [0, 1, 2, 4];

/** 筛选值是否等于默认值：默认值不算「用户主动筛选」，否则空态永远显示「未找到匹配结果」 */
function isDefaultServiceStatus(value: unknown): boolean {
  const current = Array.isArray(value) ? value.map(Number) : [];
  return (
    current.length === DEFAULT_SERVICE_STATUS_FILTER.length &&
    DEFAULT_SERVICE_STATUS_FILTER.every((item) => current.includes(item))
  );
}

const services = reactive<PageState>({
  loading: false,
  refreshingId: null,
  refreshingStatus: false,
  list: [],
  total: 0,
  page: 1,
  pageSize: 10,
  filters: { keyword: '', status: [...DEFAULT_SERVICE_STATUS_FILTER] },
});
const invoices = reactive<PageState>({
  loading: false,
  list: [],
  total: 0,
  page: 1,
  pageSize: 10,
  filters: { status: '', type: '' },
});
const tickets = reactive<PageState>({ loading: false, list: [], total: 0, page: 1, pageSize: 10, filters: {} });
const logs = reactive<PageState>({
  loading: false,
  list: [],
  total: 0,
  page: 1,
  pageSize: 10,
  filters: { keyword: '', start_date: '', end_date: '', ip_address: '', source: '' },
});
const notices = reactive<PageState>({
  loading: false,
  list: [],
  total: 0,
  page: 1,
  pageSize: 10,
  filters: {},
  channel: 'email',
});

// 空态文案区分「未筛选但无数据」与「筛选后无匹配」（docs/DESIGN.md 术语表）
// 状态默认值属于「未筛选」，只有用户改成别的组合才算主动筛选
const hasActiveServiceFilters = computed(
  () => Boolean(String(services.filters.keyword || '').trim()) || !isDefaultServiceStatus(services.filters.status),
);
const hasActiveInvoiceFilters = computed(() => Boolean(invoices.filters.status) || Boolean(invoices.filters.type));
const hasActiveLogFilters = computed(() =>
  ['keyword', 'start_date', 'end_date', 'ip_address', 'source'].some((key) =>
    Boolean(String(logs.filters[key] ?? '').trim()),
  ),
);

const editRules: Record<string, FieldRule[]> = {
  password: [{ validator: (val) => !val || String(val).length >= 6, message: '密码至少需要 6 位' }],
  phone: [phoneRule()],
};
const rechargeRules: Record<string, FieldRule[]> = {
  amount: [required('请输入金额')],
  remark: [required('请填写操作备注')],
};

const serviceStatusOptions = toSelectOptions(SERVICE_STATUS_MAP, false);
const invoiceStatusOptions = toSelectOptions(INVOICE_STATUS_MAP, false);
const invoiceTypeOptions = [
  { label: '新购', value: 'new' },
  { label: '续费', value: 'renew' },
  { label: '充值', value: 'recharge' },
  { label: '扣款', value: 'deduction' },
  { label: '附加配置', value: 'upgrade' },
  { label: '退款', value: 'refund' },
  { label: '推荐奖励', value: 'referral_credit' },
  { label: '手工', value: 'manual' },
];

const recentReferralColumns: TableColumnData[] = [
  { title: '用户', dataIndex: 'referralUser', width: 260, slotName: 'referralUser' },
  { title: '推荐时间', dataIndex: 'referredAt', width: 180, slotName: 'referredAt' },
];
// 列宽收敛（详情页 tab 内可用宽度比列表页更窄）：
// - 删 ID 列（每行有「管理」进控制台）与「产品类型」列（首列 product_full_path 已含类型层级）
// - 购买/到期合并为双行堆叠（两列各 180px → 170px）
// - 金额 120→130：¥1,234,567.89 需 125px，原 120 会截断金额
const serviceColumns: TableColumnData[] = [
  { title: '配置/服务', dataIndex: 'serviceName', width: 220, slotName: 'serviceName' },
  { title: '公网 IP', dataIndex: 'upstream.dedicated_ip', width: 140 },
  { title: '金额', dataIndex: 'serviceAmount', width: 130, align: 'right', slotName: 'serviceAmount' },
  { title: '计费周期', dataIndex: 'billing_cycle_label', width: 100 },
  { title: '购买 / 到期', dataIndex: 'servicePeriod', width: 170, slotName: 'servicePeriod' },
  { title: '状态', dataIndex: 'serviceStatus', width: 96, slotName: 'serviceStatus' },
  { title: '操作', dataIndex: 'serviceOperation', width: 256, slotName: 'serviceOperation' },
];
// 列宽收敛：生成/支付时间合并双行（省 190px）；金额 120→130（不得截断）；
// 账单编号属允许省略的长文本，加 ellipsis + tooltip，详情页可看全文。
const invoiceColumns: TableColumnData[] = [
  { title: '账单编号', dataIndex: 'invoice_no', width: 170, ellipsis: true, tooltip: true },
  { title: '生成 / 支付', dataIndex: 'invoicePeriod', width: 170, slotName: 'invoicePeriod' },
  { title: '到期时间', dataIndex: 'due_date', width: 120 },
  { title: '金额', dataIndex: 'invoiceAmount', width: 130, align: 'right', slotName: 'invoiceAmount' },
  { title: '支付方式', dataIndex: 'payment_summary.gateway', width: 110, ellipsis: true },
  { title: '状态', dataIndex: 'invoiceStatus', width: 96, slotName: 'invoiceStatus' },
  { title: '账单类型', dataIndex: 'invoiceType', width: 110, slotName: 'invoiceType' },
  { title: '操作', dataIndex: 'invoiceOperation', width: 170, slotName: 'invoiceOperation' },
];
const ticketColumns: TableColumnData[] = [
  { title: 'ID', dataIndex: 'id', width: 80 },
  { title: '标题', dataIndex: 'subject', width: 260 },
  { title: '优先级', dataIndex: 'ticketPriority', width: 120, slotName: 'ticketPriority' },
  { title: '状态', dataIndex: 'ticketStatus', width: 120, slotName: 'ticketStatus' },
  { title: '创建时间', dataIndex: 'ticketCreated', width: 180, slotName: 'ticketCreated' },
];
const logColumns: TableColumnData[] = [
  { title: '时间', dataIndex: 'logTime', width: 180, slotName: 'logTime' },
  { title: '动作', dataIndex: 'action', width: 220 },
  { title: '模块', dataIndex: 'module', width: 140 },
  { title: 'IP', dataIndex: 'ip_address', width: 160 },
];
const noticeColumns: TableColumnData[] = [
  { title: '接收地址', dataIndex: 'noticeTarget', width: 200, slotName: 'noticeTarget' },
  { title: '主题/模板', dataIndex: 'noticeTitle', width: 240, slotName: 'noticeTitle' },
  { title: '状态', dataIndex: 'noticeStatus', width: 120, slotName: 'noticeStatus' },
  { title: '发送时间', dataIndex: 'noticeTime', width: 180, slotName: 'noticeTime' },
];

const userId = computed(() => String(route.params.id || ''));
const { loginAsLoading, handleLoginAs } = useLoginAs({ userId, canLoginAs });
const isVerified = computed(
  () => Number(user.value.is_verified || 0) === 1 || Number(user.value.verification_status || 0) === 2,
);
const recentReferrals = computed(() =>
  Array.isArray(referral.value.recent_referrals) ? referral.value.recent_referrals : [],
);
const statCards = computed(() => {
  // 现服务 = 开通中 + 运行中 + 已暂停（与后端 UserService::detail 的 service_active 口径一致）
  const serviceActive = Number(stats.value.service_active || 0);
  const serviceTotal = Number(stats.value.service_total || 0);
  return [
    {
      key: 'service',
      label: '服务',
      value: `${serviceActive}/${serviceTotal}`,
      tone: 'primary',
      hint: '现服务（开通中 + 运行中 + 已暂停）/ 总服务数',
    },
    { key: 'ticket_open', label: '在线工单', value: stats.value.ticket_open || 0, tone: 'warning', hint: '' },
    {
      key: 'cash_balance',
      label: '余额',
      value: formatMoney(user.value.cash_balance),
      tone: 'success',
      hint: '',
    },
    {
      key: 'total_expense',
      label: '总消费',
      value: formatMoney(stats.value.total_expense),
      tone: 'primary',
      hint: '',
    },
  ];
});
const referralItems = computed(() => [
  { label: '推荐码', value: referral.value.referral_code || '-' },
  { label: '当前等级', value: referral.value.member_level?.name || user.value.member_level?.name || '未分级' },
  {
    label: '推广大使',
    value: referral.value.promotion_ambassador?.name || user.value.promotion_ambassador?.name || '未指派',
  },
  { label: '直推人数', value: stats.value.direct_referral_count || 0 },
  { label: '累计奖励', value: formatMoney(stats.value.total_referral_reward), tone: 'success' },
  { label: '可提现奖励', value: formatMoney(referral.value.referral_available_amount), tone: 'success' },
]);
function memberLevelDisplay(): string {
  const levelName = String(user.value.member_level?.name || '');
  return levelName || '未分级';
}

function promotionAmbassadorDisplay(): string {
  const ambassador = referral.value.promotion_ambassador || user.value.promotion_ambassador;
  const name = String(ambassador?.name || '');
  if (!name) return '未指派';
  const rate = Number(ambassador?.reward_rate || 0);
  return rate > 0 ? `${name}（${rate.toFixed(2)}%）` : name;
}

const infoItems = computed(() => [
  { label: '用户 ID', value: user.value.id || '-' },
  { label: '邮箱', value: fieldValue(user.value.email) },
  { label: '手机号', value: fieldValue(user.value.phone) },
  {
    label: '账号状态',
    value: Number(user.value.status) === 1 ? '正常' : '禁用',
    tone: Number(user.value.status) === 1 ? 'success' : 'danger',
  },
  { label: '公司', value: fieldValue(user.value.company) },
  { label: 'QQ', value: fieldValue(user.value.qq) },
  { label: '账户余额', value: formatMoney(user.value.cash_balance), tone: 'success' },
  { label: '会员等级', value: memberLevelDisplay() },
  { label: '推荐大使等级', value: promotionAmbassadorDisplay() },
  { label: '实名认证', value: verificationText(), tone: isVerified.value ? 'success' : 'warning' },
  { label: '证件号', value: fieldValue(user.value.id_card || user.value.id_card_masked) },
  { label: '推荐人 ID', value: fieldValue(user.value.referrer_user_id) },
  { label: '最后登录时间', value: formatDateTime(user.value.last_login_at) },
  { label: '最后登录 IP', value: fieldValue(user.value.last_login_ip) },
]);

function copyField(label: string, value: unknown) {
  const str = String(value || '').trim();
  if (!str || str === '-') return;
  void copyToClipboard(str, `已复制${label}`);
}

async function loadDetail() {
  if (!userId.value) {
    detailLoading.value = false;
    await router.replace('/admin/users');
    return;
  }
  // 请求竞态防护：快速切换用户时只允许最后一次请求回写结果
  const currentSeq = ++detailRequestSeq;
  detailLoading.value = true;
  try {
    const response = await userApi.detail(userId.value);
    if (currentSeq !== detailRequestSeq) return;
    user.value = { id: userId.value, status: 1, ...(response.user || {}) };
    stats.value = response.stats || {};
    referral.value = response.referral || {};
    syncEditForm();
  } catch (error) {
    if (currentSeq !== detailRequestSeq) return;
    Message.error(errorMessage(error, '加载用户详情失败'));
  } finally {
    if (currentSeq === detailRequestSeq) detailLoading.value = false;
  }
}

function syncEditForm() {
  editForm.nickname = String(user.value.nickname || '');
  editForm.phone = String(user.value.phone || '');
  editForm.password = '';
  editForm.status = Number(user.value.status ?? 1);
  editForm.member_level_id =
    user.value.member_level_id === null || user.value.member_level_id === undefined
      ? null
      : Number(user.value.member_level_id);
  editForm.member_level_changed = false;
  editForm.promotion_ambassador_id =
    user.value.promotion_ambassador_id === null || user.value.promotion_ambassador_id === undefined
      ? null
      : Number(user.value.promotion_ambassador_id);
  editForm.promotion_ambassador_changed = false;
}

function handleTabChange(value: string | number) {
  activeTab.value = String(value) as TabName;
  router.replace({ query: { ...route.query, tab: activeTab.value === 'basic' ? undefined : activeTab.value } });
  if (activeTab.value === 'services' && !loadedTabs.services) loadServices();
  if (activeTab.value === 'invoices' && !loadedTabs.invoices) loadInvoices();
  // 订单/充值记录 tab 由子组件 onMounted 自加载，这里只负责标记首次挂载
  if (activeTab.value === 'orders' && !loadedTabs.orders) loadedTabs.orders = true;
  if (activeTab.value === 'recharges' && !loadedTabs.recharges) loadedTabs.recharges = true;
  if (activeTab.value === 'apiKeys' && !loadedTabs.apiKeys) loadedTabs.apiKeys = true;
  if (activeTab.value === 'tickets' && !loadedTabs.tickets) loadTickets();
  if (activeTab.value === 'logs' && !loadedTabs.logs) loadLogs();
  if (activeTab.value === 'notices' && !loadedTabs.notices) loadNotices();
}

async function loadPageState(
  state: PageState,
  loader: (params: PageParams) => Promise<{ list?: Row[]; total?: number; page?: number; page_size?: number }>,
  loadedKey: string,
) {
  // 请求竞态防护：同一标签页连续筛选/翻页时只允许最后一次请求回写结果
  const currentSeq = (pageStateRequestSeq[loadedKey] || 0) + 1;
  pageStateRequestSeq[loadedKey] = currentSeq;
  state.loading = true;
  try {
    const response = await loader({ ...state.filters, page: state.page, page_size: state.pageSize });
    if (pageStateRequestSeq[loadedKey] !== currentSeq) return;
    state.list = Array.isArray(response.list) ? response.list : [];
    state.total = Number(response.total || 0);
    state.page = Number(response.page || state.page);
    state.pageSize = Number(response.page_size || state.pageSize);
    loadedTabs[loadedKey] = true;
  } catch (error) {
    if (pageStateRequestSeq[loadedKey] !== currentSeq) return;
    Message.error(errorMessage(error, '加载列表数据失败'));
  } finally {
    if (pageStateRequestSeq[loadedKey] === currentSeq) state.loading = false;
  }
}

function loadServices() {
  return loadPageState(services, (params) => userApi.services(userId.value, params), 'services');
}
function loadInvoices() {
  return loadPageState(invoices, (params) => userApi.invoices(userId.value, params), 'invoices');
}
function loadTickets() {
  return loadPageState(tickets, (params) => userApi.tickets(userId.value, params), 'tickets');
}
function loadLogs() {
  return loadPageState(logs, (params) => userApi.operationLogs(userId.value, params), 'logs');
}
function loadNotices() {
  const method = notices.channel === 'email' ? userApi.emailLogs : userApi.smsLogs;
  return loadPageState(notices, (params) => method(userId.value, params), 'notices');
}

function searchServices() {
  services.page = 1;
  loadServices();
}
/** 重置筛选并重新拉取；提交式筛选必须成对提供「查询/重置」（docs/DESIGN.md §5.1） */
function resetServicesFilters() {
  services.filters.keyword = '';
  services.filters.status = [...DEFAULT_SERVICE_STATUS_FILTER];
  searchServices();
}

function resetLogsFilters() {
  logs.filters.keyword = '';
  logs.filters.start_date = '';
  logs.filters.end_date = '';
  logs.filters.ip_address = '';
  logs.filters.source = '';
  searchLogs();
}

function searchInvoices() {
  invoices.page = 1;
  loadInvoices();
}
function searchLogs() {
  logs.page = 1;
  loadLogs();
}
function reloadNotices() {
  notices.page = 1;
  loadNotices();
}
function handlePageChange(
  state: PageState,
  loader: () => Promise<void>,
  pageInfo: { current: number; pageSize: number; total: number },
) {
  state.page = pageInfo.current;
  state.pageSize = pageInfo.pageSize;
  loader();
}
function handleServicesPageChange(pageInfo: { current: number; pageSize: number; total: number }) {
  handlePageChange(services, loadServices, pageInfo);
}
function handleInvoicesPageChange(pageInfo: { current: number; pageSize: number; total: number }) {
  handlePageChange(invoices, loadInvoices, pageInfo);
}
function handleTicketsPageChange(pageInfo: { current: number; pageSize: number; total: number }) {
  handlePageChange(tickets, loadTickets, pageInfo);
}
function handleLogsPageChange(pageInfo: { current: number; pageSize: number; total: number }) {
  handlePageChange(logs, loadLogs, pageInfo);
}
function handleNoticesPageChange(pageInfo: { current: number; pageSize: number; total: number }) {
  handlePageChange(notices, loadNotices, pageInfo);
}

function openEditDialog() {
  syncEditForm();
  editVisible.value = true;
}

function startEditNote() {
  noteForm.value = user.value.admin_note || '';
  noteEditing.value = true;
}

async function saveNote() {
  noteSaving.value = true;
  try {
    await userApi.update(userId.value, { admin_note: noteForm.value });
    user.value.admin_note = noteForm.value;
    noteEditing.value = false;
    Message.success('备注已保存');
  } catch (error) {
    Message.error(errorMessage(error, '备注保存失败'));
  } finally {
    noteSaving.value = false;
  }
}

function handleMemberLevelChange(value: unknown) {
  // TDesign 清空下拉回调 undefined，须归一为 null，否则请求丢键触发后端 present 422
  editForm.member_level_id = (value ?? null) as number | null;
  editForm.member_level_changed = true;
}

async function loadMemberLevelOptions() {
  try {
    const list = await adminApi.memberLevels.list();
    memberLevelOptions.value = (list || [])
      .filter((item) => Number(item.status ?? 1) === 1)
      .map((item) => ({ label: String(item.name || item.id), value: Number(item.id) }));
  } catch (error) {
    Message.error(errorMessage(error, '加载会员等级选项失败'));
  }
}

function handlePromotionAmbassadorChange(value: unknown) {
  // TDesign 清空下拉回调 undefined，须归一为 null，否则请求丢键触发后端 present 422
  editForm.promotion_ambassador_id = (value ?? null) as number | null;
  editForm.promotion_ambassador_changed = true;
}

async function loadPromotionAmbassadorOptions() {
  try {
    const list = await adminApi.promotionAmbassadors.list();
    promotionAmbassadorOptions.value = (list || [])
      .filter((item) => Number(item.status ?? 1) === 1)
      .map((item) => ({ label: String(item.name || item.id), value: Number(item.id) }));
  } catch (error) {
    Message.error(errorMessage(error, '加载推广大使选项失败'));
  }
}

// 作为 a-modal 的 on-before-ok：校验或保存失败返回 false，弹窗保持打开、输入不丢
async function handleSave(): Promise<boolean> {
  const result = await editFormRef.value?.validate?.();
  if (!isValidationPass(result)) return false;
  saveLoading.value = true;
  try {
    await userApi.update(userId.value, {
      nickname: editForm.nickname,
      phone: editForm.phone,
      status: editForm.status,
      ...(editForm.password.trim() ? { password: editForm.password.trim() } : {}),
    });
    if (editForm.member_level_changed) {
      await userApi.adjustMemberLevel(userId.value, editForm.member_level_id);
    }
    if (editForm.promotion_ambassador_changed) {
      await userApi.adjustPromotionAmbassador(userId.value, editForm.promotion_ambassador_id);
    }
    Message.success('用户资料已更新');
    await loadDetail();
  } catch (error) {
    Message.error(errorMessage(error, '保存用户资料失败'));
    return false;
  } finally {
    saveLoading.value = false;
  }
  return true;
}

function newIdempotencyKey() {
  rechargeIdempotencyKey.value =
    typeof crypto !== 'undefined' && 'randomUUID' in crypto
      ? crypto.randomUUID()
      : `rc-${Date.now()}-${Math.random().toString(36).slice(2, 10)}`;
}

function openRechargeDialog() {
  rechargeForm.email = user.value.email || user.value.phone || '-';
  rechargeForm.type = 'increase';
  rechargeForm.amount = 0;
  rechargeForm.remark = '';
  newIdempotencyKey();
  rechargeVisible.value = true;
}

/** 余额增减属不可逆资金操作，提交前必须确认金额与方向（docs/DESIGN.md §4.4）。 */
function confirmRecharge(amount: number) {
  return new Promise<boolean>((resolve) => {
    const dialog = Modal.confirm({
      title: rechargeForm.type === 'decrease' ? '确认扣减余额' : '确认增加余额',
      content: `即将为用户「${rechargeForm.email}」${rechargeForm.type === 'decrease' ? '扣减' : '增加'} ${formatMoney(amount)}，操作提交后不可撤销。`,
      okText: '确定提交',
      cancelText: '取消',
      onOk() {
        dialog.close();
        resolve(true);
      },
      onCancel() {
        resolve(false);
      },
      onClose() {
        resolve(false);
      },
    });
  });
}

// 作为 a-modal 的 on-before-ok：校验/确认取消/接口失败返回 false，弹窗保持打开
async function handleRecharge(): Promise<boolean> {
  const result = await rechargeFormRef.value?.validate?.();
  if (!isValidationPass(result)) return false;
  if (!(await confirmRecharge(rechargeForm.amount))) return false;
  rechargeLoading.value = true;
  try {
    const amount = rechargeForm.type === 'decrease' ? -rechargeForm.amount : rechargeForm.amount;
    await userApi.recharge(userId.value, {
      amount,
      remark: rechargeForm.remark,
      idempotency_key: rechargeIdempotencyKey.value,
    });
    Message.success(rechargeForm.type === 'decrease' ? '扣减成功' : '增加成功');
    await loadDetail();
    rechargesTabRef.value?.reload();
  } catch (error) {
    Message.error(errorMessage(error, '资金操作失败'));
    return false;
  } finally {
    rechargeLoading.value = false;
  }
  return true;
}

function openManualInvoiceDialog() {
  manualInvoiceForm.amount = 0;
  manualInvoiceForm.paid_at = '';
  manualInvoiceForm.trade_no = '';
  manualInvoiceForm.payment_gateway = 'bank_transfer';
  manualInvoiceForm.remark = '';
  manualInvoicePaidAtLimit.value = { after: dayjs().format('YYYY-MM-DD') };
  manualInvoiceVisible.value = true;
}

// 作为 a-modal 的 on-before-ok：校验或提交失败返回 false，弹窗保持打开、输入不丢
async function handleManualInvoiceSubmit(): Promise<boolean> {
  const result = await manualInvoiceFormRef.value?.validate?.();
  if (!isValidationPass(result)) return false;
  manualInvoiceSubmitting.value = true;
  try {
    await userApi.storeManualInvoice(userId.value, {
      amount: manualInvoiceForm.amount,
      ...(manualInvoiceForm.paid_at ? { paid_at: manualInvoiceForm.paid_at } : {}),
      ...(manualInvoiceForm.trade_no.trim() ? { trade_no: manualInvoiceForm.trade_no.trim() } : {}),
      payment_gateway: manualInvoiceForm.payment_gateway,
      remark: manualInvoiceForm.remark,
    });
    Message.success('补录账单成功');
    await loadDetail();
    if (loadedTabs.invoices) await loadInvoices();
  } catch (error) {
    Message.error(errorMessage(error, '补录账单失败'));
    return false;
  } finally {
    manualInvoiceSubmitting.value = false;
  }
  return true;
}

async function handleOrdersChanged() {
  // 补录订单会派生已支付账单：联动刷新账单 tab 与顶部统计（总消费）
  await loadDetail();
  if (loadedTabs.invoices) await loadInvoices();
}

/** 工具栏「刷新」：概览与已加载的列表页签一起重新拉取，未打开过的页签留到切换时再取 */
async function refreshDetail() {
  await Promise.all([
    loadDetail(),
    activeTab.value === 'services' ? loadServices() : Promise.resolve(),
    loadedTabs.invoices ? loadInvoices() : Promise.resolve(),
    loadedTabs.tickets ? loadTickets() : Promise.resolve(),
    loadedTabs.logs ? loadLogs() : Promise.resolve(),
    loadedTabs.notices ? loadNotices() : Promise.resolve(),
    // 订单/充值两个页签由子组件持有自己的列表，通过 ref 触发各自的重新拉取
    loadedTabs.orders ? ordersTabRef.value?.reload?.() : Promise.resolve(),
    loadedTabs.recharges ? rechargesTabRef.value?.reload?.() : Promise.resolve(),
  ]);
}

async function handleAddServiceCreated() {
  // 子组件只负责表单与提交，创建成功后由父级刷新服务列表、概览与已加载的账单 tab
  await Promise.all([loadServices(), loadDetail(), ...(loadedTabs.invoices ? [loadInvoices()] : [])]);
}

async function handleRefreshService(row: Row) {
  if (!row?.id) return;
  services.refreshingId = row.id;
  try {
    const detail = await userApi.serviceRemoteStatus(userId.value, row.id);
    patchServiceListItem(detail);
    Message.success('服务状态已刷新');
  } catch (error) {
    Message.error(errorMessage(error, '刷新服务状态失败'));
  } finally {
    services.refreshingId = null;
  }
}

async function handleRefreshServicesStatus() {
  if (!services.list.length) return;
  services.refreshingStatus = true;
  try {
    await userApi.refreshServiceStatuses(userId.value, { service_ids: services.list.map((item) => item.id) });
    await loadServices();
    Message.success('服务状态已批量刷新');
  } catch (error) {
    Message.error(errorMessage(error, '批量刷新失败'));
  } finally {
    services.refreshingStatus = false;
  }
}

function handleDeleteServiceRow(row: Row) {
  if (!row?.id) return;
  const dialog = Modal.confirm({
    title: '删除实例记录',
    content: `确认删除实例“${serviceName(row)}”记录吗？`,
    okText: '确定',
    cancelText: '取消',
    async onOk() {
      // 行内删除走对话框自身的 confirmLoading，不再借用整表级的 loading 布尔（那会让整表刷新按钮一起转圈）。
      /* okLoading 由页面状态驱动，见迁移手册 */
      try {
        await userApi.serviceDelete(userId.value, row.id);
        Message.success('实例记录已删除');
        dialog.close();
        await Promise.all([loadServices(), loadDetail()]);
      } catch (error) {
        Message.error(errorMessage(error, '删除服务记录失败'));
      } finally {
        /* okLoading 由页面状态驱动，见迁移手册 */
      }
    },
  });
}

/** 打开服务控制台独立页（服务维度聚合订单、账单、日志与跟踪记录）。 */
function goToServiceConsole(row: Row) {
  const id = Number(row?.id ?? 0);
  if (!id) return;
  router.push(`/admin/users/${userId.value}/services/${id}`);
}

/** 账单详情跳转财务账单详情页（与订单 tab 的「详情」行为一致）。 */
function goToInvoiceDetail(row: Row) {
  const id = Number(row?.id ?? 0);
  if (!id) return;
  router.push(`/admin/finance/invoices/${id}`);
}

function isCancelableInvoice(row: Row) {
  const orderId = Number(row?.order?.id || row?.order_id || 0);
  const orderStatus = Number(row?.order?.status ?? 0);
  const invoiceStatus = Number(row?.status ?? -1);
  return orderId > 0 && orderStatus === 0 && [0].includes(invoiceStatus);
}

function handleCancelInvoice(row: Row) {
  if (!row?.id) return;
  const dialog = Modal.confirm({
    title: '取消账单',
    content: '取消账单后将关闭关联流程，确认继续吗？',
    okText: '确定',
    cancelText: '取消',
    async onOk() {
      try {
        await adminApi.invoices.cancel(row.id);
        Message.success('账单已取消');
        dialog.close();
        await Promise.all([loadInvoices(), loadDetail()]);
      } catch (error) {
        Message.error(errorMessage(error, '取消账单失败'));
      }
    },
  });
}

function goBack() {
  if (window.history.length > 1) {
    router.back();
    return;
  }
  router.push('/admin/users');
}

function paginationOf(state: PageState) {
  return {
    current: state.page,
    pageSize: state.pageSize,
    total: state.total,
    pageSizeOptions: [10, 20, 50],
    showJumper: true,
  };
}
function serviceName(row: Row) {
  return (
    row.product_full_path ||
    row.name ||
    row.product_display_name ||
    row.product?.display_name ||
    (row.product_id ? `未配置规格 #${row.product_id}` : '-')
  );
}

/** 手机端卡片信息行：空值行用 show:false 隐藏，避免满屏「-」 */
function serviceCardRows(row: Row) {
  const dedicatedIp = String(row.upstream?.dedicated_ip || '');
  return [
    { label: '服务 ID', value: row.id },
    { label: '金额', value: formatMoney(row.amount), strong: true },
    { label: '公网 IP', value: dedicatedIp, show: Boolean(dedicatedIp) },
    { label: '计费周期', value: row.billing_cycle_label || '', show: Boolean(row.billing_cycle_label) },
    { label: '购买时间', value: formatDateTime(row.created_at) },
    { label: '到期时间', value: formatDateTime(row.expires_at), show: Boolean(row.expires_at) },
  ];
}

/** 手机端行操作与桌面表格的「管理 / 刷新 / 删除」同源 */
function serviceCardActions(): MobileRecordCardAction[] {
  return [
    { label: '管理', value: 'manage' },
    { label: '刷新状态', value: 'refresh' },
    { label: '删除', value: 'delete' },
  ];
}

function handleServiceCardAction(row: Row, value: unknown) {
  switch (value) {
    case 'manage':
      goToServiceConsole(row);
      break;
    case 'refresh':
      void handleRefreshService(row);
      break;
    case 'delete':
      void handleDeleteServiceRow(row);
      break;
    default:
      break;
  }
}
function patchServiceListItem(detail: Row = {}) {
  const target = buildServiceListItem(services.list, detail);
  if (!target) return;
  services.list.splice(target.index, 1, target.item);
}

function isValidationPass(result: unknown) {
  return result === true || result === undefined;
}
function verificationText() {
  if (isVerified.value) return user.value.real_name ? `已实名认证 / ${user.value.real_name}` : '已实名认证';
  if (Number(user.value.verification_status) === 3) return '实名认证失败';
  if ([1, 4].includes(Number(user.value.verification_status))) return '待实名认证';
  return '未实名认证';
}

onMounted(() => {
  // setup 期间已初始化 Tab 与 URL 一致
  // 若直接进入带 ?tab= 的 URL，确保懒加载对应数据
  if (activeTab.value !== 'basic') {
    handleTabChange(activeTab.value);
  }
  loadDetail();
  loadMemberLevelOptions();
  loadPromotionAmbassadorOptions();
});

// 监听 URL tab 变化（同路由复用时触发）
watch(
  () => route.query.tab,
  (val) => {
    const q = Array.isArray(val) ? val[0] : val;
    if (q && VALID_DETAIL_TABS.includes(q as TabName) && activeTab.value !== q) {
      handleTabChange(q);
    }
  },
);
</script>
