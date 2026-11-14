<template>
  <page-container class="ticket-conversation-page">
    <detail-page-layout
      :title="detail?.subject || '工单交流'"
      :subtitle="detail ? `工单 #${detail.id} · ${departmentLabel(detail.department)}` : ''"
      back-text="返回工单列表"
      back-to="/admin/tickets"
      :mobile-view="isMobile ? 'detail' : undefined"
    >
      <template #header-extra>
        <a-button
          v-if="detail && !isClosed(detail.status)"
          :loading="closeLoading"
          status="danger"
          type="outline"
          @click="handleClose"
        >
          <template #icon><icon-close-circle /></template>
          关闭工单
        </a-button>
      </template>

      <!-- v-if 必须留在具名插槽上：detail 首屏为 null（异步取数），
             内容里的 detail.status / detail.priority 会在挂载瞬间读 null 抛
             "Cannot read properties of null (reading 'status')"，被全局错误处理捕获后
             弹「页面出现异常」toast。放在插槽上（而不是内部 div）才能让 $slots.summary 整体缺席，
             避免 DetailPageLayout 渲染一张空概览卡。 -->
      <template v-if="detail" #summary>
        <div class="overview-heading">工单信息</div>
        <a-descriptions :column="{ xs: 1, md: 2, xl: 3 }">
          <a-descriptions-item label="提交用户">
            <button class="overview-user" type="button" @click="goUserDetail(detail.user?.id || detail.user_id)">
              {{ userName }}
            </button>
          </a-descriptions-item>
          <a-descriptions-item label="工单分类">{{ departmentLabel(detail.department) }}</a-descriptions-item>
          <a-descriptions-item label="优先级">
            <a-tag :color="arcoTagColor(priorityTheme(detail.priority))">{{ priorityLabel(detail.priority) }}</a-tag>
          </a-descriptions-item>
          <a-descriptions-item label="状态">
            <status-tag :status-map="TICKET_STATUS_MAP" :status="detail.status" />
          </a-descriptions-item>
          <a-descriptions-item label="处理人">{{ assigneeName }}</a-descriptions-item>
          <a-descriptions-item label="关联服务">{{ linkedServiceId }}</a-descriptions-item>
          <a-descriptions-item label="创建时间">{{ formatDateTime(detail.created_at) }}</a-descriptions-item>
          <a-descriptions-item v-if="detail.close_reason_label" label="关闭原因">
            {{ detail.close_reason_label }}
          </a-descriptions-item>
        </a-descriptions>

        <div v-if="!isClosed(detail.status)" class="assign-box">
          <a-select v-model="assignForm.assignee_id" allow-clear allow-search placeholder="选择处理人">
            <a-option v-for="admin in adminUsers" :key="admin.id" :label="adminOptionLabel(admin)" :value="admin.id" />
          </a-select>
          <a-button :loading="assignLoading" type="primary" @click="handleAssign">保存指派</a-button>
        </div>
      </template>

      <!-- 三态：加载中 / 工单不存在 / 详情内容。详情加载失败与「不存在」同一表达，与原 a-empty 文案保持一致 -->
      <data-state v-if="!detail" :loading="detailLoading" :empty="!detailLoading" description="工单不存在">
        <template #empty-action>
          <a-button type="primary" @click="goBack">返回工单列表</a-button>
        </template>
      </data-state>

      <template v-else>
        <!-- 概览：工单字段与指派操作统一放进骨架的 summary 卡（页面不再自建卡片）。
             桌面多列、手机单列由 a-descriptions 的响应式 column 完成。 -->

        <div class="conversation-layout">
          <a-card :bordered="false" class="conversation-card">
            <template #title>
              <div class="card-headline">
                <span>沟通记录</span>
                <small>{{ messages.length }} 条消息</small>
              </div>
            </template>

            <div class="message-list">
              <article
                v-for="message in messages"
                :key="message.messageKey"
                class="message-item"
                :class="message.is_staff ? 'is-staff' : 'is-client'"
              >
                <div class="message-item__body">
                  <div class="message-meta">
                    <span>{{ message.sender_name || (message.is_staff ? '客服' : '客户') }}</span>
                    <time>{{ formatDateTime(message.created_at) }}</time>
                  </div>

                  <div class="message-bubble">
                    <div v-if="message.recalled" class="recalled-text">消息已撤回</div>
                    <template v-else>
                      <div v-if="message.quote" class="quote-box">
                        <span>{{ message.quote.sender_name || '用户' }}:</span>
                        <strong>{{ message.quote.recalled ? '消息已撤回' : message.quote.content || '-' }}</strong>
                      </div>
                      <div class="message-content">{{ message.content || '无文字内容' }}</div>
                      <div v-if="parseAttachments(message).length" class="attachment-list">
                        <button
                          v-for="attachment in parseAttachments(message)"
                          :key="String(attachment.id || attachment.path || attachment.url)"
                          type="button"
                          class="attachment-thumb"
                          :class="{ 'is-deleted': attachment.deleted || !attachment.url }"
                          @click="previewAttachment(attachment)"
                        >
                          <img
                            v-if="attachment.url"
                            :src="attachment.url"
                            :alt="attachment.name || '附件'"
                            loading="lazy"
                            decoding="async"
                          />
                          <span v-else>已删除</span>
                        </button>
                      </div>
                    </template>
                  </div>

                  <div v-if="!message.recalled && !message.isInitial" class="message-actions">
                    <a-button size="small" type="primary" @click="handleQuote(message)">引用</a-button>
                    <a-button
                      v-if="canRecall(message)"
                      size="small"
                      :loading="recallLoading === message.id"
                      status="danger"
                      type="text"
                      @click="handleRecall(message.id)"
                    >
                      撤回
                    </a-button>
                  </div>
                </div>
              </article>

              <a-empty v-if="messages.length === 0" description="暂无沟通记录" />
            </div>

            <section v-if="!isClosed(detail.status)" class="reply-composer">
              <div v-if="quoteReply" class="composer-quote">
                <div>
                  <span>回复 {{ quoteReply.sender_name }}</span>
                  <strong>{{ quoteReply.content || '无文字内容' }}</strong>
                </div>
                <a-button size="small" type="text" @click="cancelQuote">取消引用</a-button>
              </div>

              <a-textarea
                v-model="replyForm.content"
                :autosize="{ minRows: 3, maxRows: 6 }"
                :maxlength="10000"
                placeholder="输入回复内容，或只上传图片后发送"
              />

              <div class="composer-actions">
                <a-upload
                  v-model="uploadFiles"
                  theme="image"
                  accept="image/jpeg,image/png,image/webp"
                  multiple
                  :max="MAX_TICKET_IMAGES"
                  :auto-upload="true"
                  :size-limit="{ size: 5, unit: 'MB', message: '单张图片不能超过 5MB' }"
                  :request-method="handleUpload"
                  :before-upload="beforeUpload"
                  :on-remove="handleUploadRemove"
                  :on-preview="handleUploadPreview"
                >
                  <a-button :disabled="replyUploadDisabled || replyLoading" type="outline">
                    <template #icon><icon-upload /></template>
                    上传图片
                  </a-button>
                </a-upload>

                <a-button :loading="replyLoading" :disabled="replySubmitDisabled" type="primary" @click="handleReply">
                  发送
                </a-button>
              </div>
            </section>

            <a-alert v-else type="warning" title="此工单已关闭，不能继续回复。" />
          </a-card>

          <a-card :bordered="false" title="关联服务信息" class="conversation-side">
            <div class="service-grid">
              <div>
                <span>商品名称</span>
                <strong>{{ linkedServiceDisplayName }}</strong>
              </div>
              <div>
                <span>公网 IP</span>
                <button type="button" @click="copyText(linkedServiceConnection.dedicated_ip)">
                  {{ linkedServiceConnection.dedicated_ip || '--' }}
                </button>
              </div>
              <div>
                <span>登录账号</span>
                <button type="button" @click="copyText(linkedServiceConnection.username)">
                  {{ linkedServiceConnection.username || '--' }}
                </button>
              </div>
              <div>
                <span>登录密码</span>
                <button type="button" @click="toggleLinkedServicePassword">
                  {{ linkedServicePassword }}
                </button>
              </div>
              <div>
                <span>登录端口</span>
                <strong>{{ linkedServiceConnection.port || '--' }}</strong>
              </div>
              <div>
                <span>到期时间</span>
                <strong>{{ formatDateTime(detail.service?.expires_at) }}</strong>
              </div>
            </div>

            <div class="service-specs">
              <div v-for="item in linkedServiceSpecs" :key="item.label" class="service-spec">
                <span>{{ item.label }}</span>
                <strong>{{ item.value }}</strong>
              </div>
              <a-empty v-if="linkedServiceSpecs.length === 0" description="暂无规格信息" />
            </div>
          </a-card>
        </div>
      </template>
    </detail-page-layout>

    <a-modal v-model:visible="previewVisible" title="图片预览" width="min(720px, calc(100vw - 32px))" :footer="false">
      <img v-if="previewUrl" class="preview-image" :src="previewUrl" alt="图片预览" loading="lazy" decoding="async" />
      <div class="preview-dialog-actions">
        <a-button type="outline" @click="previewVisible = false">
          <template #icon><icon-close-circle /></template>
          关闭
        </a-button>
      </div>
    </a-modal>
  </page-container>
</template>
<script setup lang="ts">
import './index.less';

import { Message, Modal } from '@arco-design/web-vue';
import { IconCloseCircle, IconUpload } from '@arco-design/web-vue/es/icon';
import { TICKET_STATUS_MAP } from '@caiwu/shared/statusConfig';
import { computed, onMounted, reactive, ref } from 'vue';
import { useRoute, useRouter } from 'vue-router';

import type { TicketAdminUser, TicketAttachment, TicketDetail, TicketReply } from '@/api/admin';
import { adminApi } from '@/api/admin';
import DataState from '@/components/data-state/index.vue';
import DetailPageLayout from '@/components/layout/DetailPageLayout.vue';
import PageContainer from '@/components/layout/PageContainer.vue';
import StatusTag from '@/components/status-tag/index.vue';
import { MOBILE_MEDIA_QUERY, useMediaQuery } from '@/hooks/useMediaQuery';
import { arcoTagColor } from '@/utils/arcoStatus';
import { copyToClipboard, formatDateTime } from '@/utils/format';
import { errorMessage } from '@/utils/userMessage';

defineOptions({ name: 'AdminTicketConversation' });

const MAX_TICKET_IMAGES = 9;
const IMAGE_TYPES = ['image/jpeg', 'image/png', 'image/webp'];

interface UploadFileLike {
  name?: string;
  size?: number;
  type?: string;
  /** t-upload 把上传中的文件包成普通对象，原始 File 只挂在 raw 上。 */
  raw?: File;
  response?: TicketAttachment;
  url?: string;
  path?: string;
  [key: string]: unknown;
}

type ConversationMessage = TicketReply & {
  messageKey: string;
  isInitial?: boolean;
};

const route = useRoute();
const router = useRouter();
// 手机端形态契约：详情标记只在手机断点渲染，桌面端保持无属性
const isMobile = useMediaQuery(MOBILE_MEDIA_QUERY);

const detailLoading = ref(false);
const detail = ref<TicketDetail | null>(null);
const adminUsers = ref<TicketAdminUser[]>([]);
const assignForm = reactive<{ assignee_id: number | string | null }>({ assignee_id: null });
const assignLoading = ref(false);
const closeLoading = ref(false);
const recallLoading = ref<number | string | null>(null);
const replyLoading = ref(false);
const uploadFiles = ref<UploadFileLike[]>([]);
const replyAttachments = ref<TicketAttachment[]>([]);
const previewVisible = ref(false);
const previewUrl = ref('');
const quoteReply = ref<{ id: number | string; sender_name: string; content: string } | null>(null);
const replyForm = reactive({ content: '' });
const linkedServicePasswordVisible = ref(false);

const priorityOptions = [
  { label: '低', value: 1 },
  { label: '中', value: 2 },
  { label: '高', value: 3 },
  { label: '紧急', value: 4 },
];

const departmentOptions = [
  { label: '销售', value: 'sales' },
  { label: '技术支持', value: 'support' },
  { label: '财务', value: 'billing' },
  { label: '投诉', value: 'abuse' },
];

const messages = computed<ConversationMessage[]>(() => {
  if (!detail.value) return [];
  const list: ConversationMessage[] = [];
  if (detail.value.content || parseAttachments(detail.value).length) {
    list.push({
      id: `initial-${detail.value.id}`,
      messageKey: `initial-${detail.value.id}`,
      content: detail.value.content,
      is_staff: 0,
      sender_name: userName.value,
      attachments: parseAttachments(detail.value),
      created_at: detail.value.created_at,
      isInitial: true,
    });
  }
  return list.concat(
    (detail.value.replies || []).map((reply) => ({
      ...reply,
      messageKey: String(reply.id),
    })),
  );
});

const userName = computed(() => {
  const user = detail.value?.user || {};
  return String(user.display_name || user.nickname || user.email || `用户 #${detail.value?.user_id || '--'}`);
});

const assigneeName = computed(() => {
  const assignee = detail.value?.assignee || {};
  return String(assignee.nickname || assignee.username || '未指派');
});

const linkedServiceId = computed(() => detail.value?.service?.id || detail.value?.service_id || '--');
const linkedServiceDisplayName = computed(
  () =>
    detail.value?.service?.display_name || detail.value?.service?.product_name || detail.value?.service?.name || '--',
);
const linkedServiceConnection = computed(() => ({
  dedicated_ip: '',
  internal_ip: '',
  username: '',
  password: '',
  has_password: false,
  port: '',
  ...(detail.value?.service?.connection || {}),
}));
const linkedServicePassword = computed(() =>
  linkedServiceConnection.value.has_password
    ? linkedServicePasswordVisible.value
      ? linkedServiceConnection.value.password || '******'
      : '******'
    : '--',
);
const linkedServiceSpecs = computed(() => {
  const specs = detail.value?.service?.specs;
  if (!Array.isArray(specs)) return [];
  return specs
    .filter((item) => item && (item.label || item.name))
    .map((item) => ({
      label: String(item.label || item.name),
      value: String(item.value ?? item.text ?? '--'),
    }));
});
const currentAssigneeId = computed(() => (detail.value?.assignee_id ? String(detail.value.assignee_id) : ''));
const replyUploadDisabled = computed(() => replyAttachments.value.length >= MAX_TICKET_IMAGES);
const replySubmitDisabled = computed(
  () => replyLoading.value || (!replyForm.content.trim() && replyAttachments.value.length === 0),
);

function resolveTicketId() {
  return String(route.params.id || '');
}

function priorityLabel(value: unknown) {
  return priorityOptions.find((item) => item.value === Number(value))?.label || '--';
}

function priorityTheme(value: unknown): 'default' | 'success' | 'warning' | 'danger' {
  const number = Number(value);
  if (number === 2) return 'success';
  if (number === 3) return 'warning';
  if (number === 4) return 'danger';
  return 'default';
}

function departmentLabel(value: unknown) {
  return departmentOptions.find((item) => item.value === value)?.label || String(value || '--');
}

function adminOptionLabel(admin: TicketAdminUser) {
  const name = admin.nickname || admin.username || `管理员 #${admin.id}`;
  return admin.email ? `${name}(${admin.email})` : name;
}

function isClosed(status: unknown) {
  return Number(status) === 3;
}

function parseAttachments(
  item: { attachments?: TicketAttachment[]; attachment_urls?: Array<string | TicketAttachment> } | null,
) {
  const attachments = item?.attachments || item?.attachment_urls || [];
  return attachments
    .map((attachment, index) => {
      if (typeof attachment === 'string') {
        return { id: index, url: attachment, path: attachment, name: '图片', type: 'image' } satisfies TicketAttachment;
      }
      return attachment;
    })
    .filter(Boolean);
}

function normalizeAttachmentPayload() {
  return replyAttachments.value
    .map((item) => item.path)
    .filter((path): path is string => typeof path === 'string' && path.trim() !== '');
}

async function loadAdmins() {
  try {
    const response = await adminApi.tickets.adminUsers();
    adminUsers.value = Array.isArray(response) ? response : response.list || [];
  } catch (error) {
    adminUsers.value = [];
    Message.error(errorMessage(error, '加载管理员列表失败'));
  }
}

// 竞态防护：切换工单或重试时只认最后一次请求的结果（docs/FRONTEND.md:27）
let detailRequestSeq = 0;

async function loadDetail() {
  const id = resolveTicketId();
  if (!id) {
    await router.replace('/admin/tickets');
    return;
  }

  const currentSeq = ++detailRequestSeq;
  detailLoading.value = true;
  detail.value = null;
  linkedServicePasswordVisible.value = false;
  resetReplyDraft();
  try {
    const response = await adminApi.tickets.detail(id);
    if (currentSeq !== detailRequestSeq) return;
    detail.value = response;
    assignForm.assignee_id = response.assignee_id || null;
  } catch (error) {
    if (currentSeq !== detailRequestSeq) return;
    detail.value = null;
    Message.error(errorMessage(error, '加载工单详情失败'));
  } finally {
    if (currentSeq === detailRequestSeq) detailLoading.value = false;
  }
}

async function reloadCurrentDetail() {
  if (!detail.value?.id) return;
  try {
    const response = await adminApi.tickets.detail(detail.value.id);
    detail.value = response;
    linkedServicePasswordVisible.value = false;
    assignForm.assignee_id = response.assignee_id || null;
  } catch (error) {
    // 操作已提交成功，仅刷新失败；不能复用调用方的「操作失败」文案，否则用户会重复提交
    Message.error(errorMessage(error, '操作已成功，但刷新工单详情失败，请手动刷新页面'));
  }
}

function toggleLinkedServicePassword() {
  if (!linkedServiceConnection.value.has_password) return;
  linkedServicePasswordVisible.value = !linkedServicePasswordVisible.value;
}

function goBack() {
  router.push('/admin/tickets');
}

function goUserDetail(userId: unknown) {
  if (!userId) return;
  router.push(`/admin/users/${userId}`);
}

function copyText(text: unknown) {
  const value = String(text || '').trim();
  if (!value || value === '--') return;
  // 统一走 utils/format 的复制实现：失败时提示，不让异常冒泡成 unhandledrejection
  void copyToClipboard(value, '已复制');
}

async function handleAssign() {
  if (!detail.value?.id) return;
  if (!assignForm.assignee_id) {
    Message.warning('请选择处理人');
    return;
  }
  if (String(assignForm.assignee_id) === currentAssigneeId.value) {
    Message.warning('处理人未发生变化');
    return;
  }

  assignLoading.value = true;
  try {
    await adminApi.tickets.assign(detail.value.id, { assignee_id: assignForm.assignee_id });
    Message.success('指派成功');
    await reloadCurrentDetail();
  } catch (error) {
    Message.error(errorMessage(error, '指派失败'));
  } finally {
    assignLoading.value = false;
  }
}

async function handleReply() {
  if (!detail.value?.id) return;
  if (!replyForm.content.trim() && replyAttachments.value.length === 0) {
    Message.warning('请输入回复内容或上传图片');
    return;
  }

  replyLoading.value = true;
  try {
    await adminApi.tickets.reply(detail.value.id, {
      content: replyForm.content.trim(),
      attachments: normalizeAttachmentPayload(),
      quote_reply_id: quoteReply.value?.id,
    });
    resetReplyDraft();
    Message.success('回复成功');
    await reloadCurrentDetail();
  } catch (error) {
    Message.error(errorMessage(error, '回复失败'));
  } finally {
    replyLoading.value = false;
  }
}

function handleClose() {
  if (!detail.value?.id) return;
  const ticketId = detail.value.id;
  const dialog = Modal.confirm({
    title: '关闭工单',
    content: '确认关闭该工单吗？关闭后图片会被物理删除。',
    okText: '确定',
    cancelText: '取消',
    async onOk() {
      closeLoading.value = true;
      try {
        await adminApi.tickets.close(ticketId);
        Message.success('工单已关闭');
        dialog.close();
        await reloadCurrentDetail();
      } catch (error) {
        Message.error(errorMessage(error, '关闭失败'));
      } finally {
        closeLoading.value = false;
      }
    },
  });
}

function canRecall(reply: TicketReply) {
  if (!reply || reply.recalled || !reply.is_staff || !reply.created_at) return false;
  const created = new Date(String(reply.created_at).replace(/-/g, '/')).getTime();
  return !Number.isNaN(created) && Date.now() - created <= 120_000;
}

async function handleRecall(replyId: number | string) {
  if (!detail.value?.id) return;
  recallLoading.value = replyId;
  try {
    await adminApi.tickets.recall(detail.value.id, replyId);
    Message.success('消息已撤回');
    await reloadCurrentDetail();
  } catch (error) {
    Message.error(errorMessage(error, '撤回失败'));
  } finally {
    recallLoading.value = null;
  }
}

function handleQuote(reply: TicketReply) {
  if (!reply || reply.recalled) return;
  quoteReply.value = {
    id: reply.id,
    sender_name: reply.sender_name || '用户',
    content: reply.content || '',
  };
}

function cancelQuote() {
  quoteReply.value = null;
}

function resetReplyDraft() {
  replyForm.content = '';
  quoteReply.value = null;
  replyAttachments.value = [];
  uploadFiles.value = [];
}

function beforeUpload(fileItem: any) {
  const file: UploadFileLike = (fileItem?.file ?? fileItem?.originFile ?? fileItem) as UploadFileLike;
  if (replyAttachments.value.length >= MAX_TICKET_IMAGES) {
    Message.warning(`最多上传 ${MAX_TICKET_IMAGES} 张图片`);
    return false;
  }
  if (file.type && !IMAGE_TYPES.includes(file.type)) {
    Message.warning('仅支持 jpg、png、webp 图片');
    return false;
  }
  return true;
}

async function handleUpload(files: UploadFileLike | UploadFileLike[]) {
  const file = Array.isArray(files) ? files[0] : files;
  // 只能取 raw：UploadFile 本身是普通对象，直接塞进 FormData 会变成 "[object Object]"，
  // 后端 image 规则随即判为「文件必须是图片」。
  const rawFile = file?.raw;
  if (!rawFile) return { status: 'fail', error: '图片读取失败，请重新选择文件', response: {} };
  const formData = new FormData();
  formData.append('file', rawFile);

  try {
    const response = await adminApi.tickets.uploadImage(formData);
    replyAttachments.value = [...replyAttachments.value, response].slice(0, MAX_TICKET_IMAGES);
    return {
      status: 'success',
      response: {
        ...response,
        url: response.url || undefined,
      },
    };
  } catch (error) {
    return {
      status: 'fail',
      error: errorMessage(error, '上传失败'),
      response: {},
    };
  }
}

function handleUploadRemove(context: any) {
  const file = (context?.file ?? context ?? {}) as UploadFileLike;
  const path = file.response?.path || file.path;
  if (path) {
    replyAttachments.value = replyAttachments.value.filter((item) => item.path !== path);
    return;
  }
  if (typeof context.index === 'number') {
    replyAttachments.value.splice(context.index, 1);
  }
}

function handleUploadPreview(context: any) {
  const file = (context?.file ?? context ?? {}) as UploadFileLike;
  const url = file.response?.url || file.url;
  if (url) {
    previewUrl.value = url;
    previewVisible.value = true;
  }
}

function previewAttachment(attachment: TicketAttachment) {
  if (!attachment.url) return;
  previewUrl.value = attachment.url;
  previewVisible.value = true;
}

onMounted(() => {
  void Promise.allSettled([loadAdmins(), loadDetail()]);
});
</script>
