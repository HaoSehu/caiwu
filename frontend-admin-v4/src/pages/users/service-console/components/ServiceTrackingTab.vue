<template>
  <!-- 历史跟踪 tab 是服务控制台详情卡内的页签，不能套 ListPageLayout（会形成卡片套卡片）。
       结构：标题 + 新增 → 三态（DataState，空数据与加载共用）→ 记录列表 → 分页。 -->
  <section class="console-tab-section">
    <div class="console-tab-header">
      <h3 class="console-tab-header__title">历史跟踪</h3>
      <a-button type="primary" @click="openCreateDialog">新增记录</a-button>
    </div>
    <data-state :loading="state.loading" :empty="!state.loading && !state.list.length" description="暂无历史跟踪记录" />
    <div v-if="state.list.length" class="tracking-list">
      <article v-for="record in state.list" :key="record.id" class="tracking-item">
        <div class="tracking-item__head">
          <span class="tracking-item__time">{{ formatDateTime(record.tracked_at) }}</span>
          <span class="tracking-item__operator">操作人：{{ fieldValue(record.operator_name) }}</span>
          <a-button size="small" class="tracking-item__delete" status="danger" type="text" @click="handleDelete(record)"
            >删除</a-button
          >
        </div>
        <p class="tracking-item__content">{{ record.content }}</p>
        <div v-if="recordImages(record).length" class="tracking-item__images">
          <button
            v-for="image in recordImages(record)"
            :key="image.url"
            type="button"
            class="tracking-thumb"
            @click="openPreview(image.url)"
          >
            <img :src="image.url" :alt="image.name || '跟踪截图'" />
          </button>
        </div>
      </article>
    </div>
    <div v-if="state.total > 0" class="console-pagination">
      <a-pagination
        :current="state.page"
        :page-size="state.pageSize"
        :total="state.total"
        :page-size-options="COMPACT_PAGE_SIZE_OPTIONS"
        show-jumper
        @change="(page: number) => handlePageChange({ current: page, pageSize: state.pageSize } as any)"
      />
    </div>

    <a-modal
      v-model:visible="createVisible"
      title="新增跟踪记录"
      width="min(620px, calc(100vw - 32px))"
      ok-text="确定"
      :ok-loading="submitting"
      :on-before-ok="handleSubmit"
      @cancel="createVisible = false"
    >
      <a-form ref="formRef" :model="form" :rules="rules" label-align="right" class="dialog-form">
        <a-form-item label="记录时间" field="tracked_at">
          <a-date-picker
            v-model="form.tracked_at"
            enable-time-picker
            allow-clear
            format="YYYY-MM-DD HH:mm:ss"
            value-type="YYYY-MM-DD HH:mm:ss"
            placeholder="默认当前时间"
            style="width: 100%"
          />
        </a-form-item>
        <a-form-item label="留言" field="content">
          <a-textarea
            v-model="form.content"
            :maxlength="2000"
            :autosize="{ minRows: 4, maxRows: 8 }"
            placeholder="记录跟进过程、沟通结论或待办事项"
          />
        </a-form-item>
        <a-form-item label="图片">
          <!-- Arco Upload：list-type=picture 出缩略图卡片；limit 控制张数；
               custom-request 接管上传（不走 action），在前置校验与 FormData 组装里复用原有逻辑。 -->
          <a-upload
            v-model:file-list="uploadFiles"
            list-type="picture"
            accept="image/jpeg,image/png,image/webp"
            multiple
            :limit="MAX_IMAGE_COUNT"
            :auto-upload="true"
            :custom-request="handleUpload"
            :on-before-upload="beforeUpload"
            :on-before-remove="handleUploadRemove"
            @preview="handleUploadPreview"
          />
        </a-form-item>
      </a-form>
    </a-modal>

    <a-modal v-model:visible="previewVisible" title="图片预览" width="min(720px, calc(100vw - 32px))" :footer="false">
      <img v-if="previewUrl" :src="previewUrl" class="tracking-preview" alt="跟踪截图预览" />
    </a-modal>
  </section>
</template>
<script setup lang="ts">
import type { FieldRule, FileItem, FormInstance, RequestOption } from '@arco-design/web-vue';
import { Message, Modal } from '@arco-design/web-vue';
import { onMounted, reactive, ref } from 'vue';

import type { PageParams } from '@/api/user';
import { userApi } from '@/api/user';
import DataState from '@/components/data-state/index.vue';
import { COMPACT_PAGE_SIZE_OPTIONS } from '@/constants/pagination';
import { fieldValue, formatDateTime } from '@/utils/format';
import { required } from '@/utils/formRules';
import { errorMessage } from '@/utils/userMessage';

type Row = Record<string, any>;

interface TrackingImage {
  url: string;
  name?: string;
}

interface UploadFileLike {
  uid?: string;
  name?: string;
  size?: number;
  type?: string;
  /** Arco 的 FileItem 把原始 File 挂在 `file` 上（TDesign 叫 raw）。 */
  file?: File;
  raw?: File;
  status?: string;
  response?: { url?: string; filename?: string; path?: string; [key: string]: unknown };
  url?: string;
  path?: string;
  [key: string]: unknown;
}

const props = defineProps<{ userId: number | string; serviceId: number | string }>();

/** 与后端 AdminServiceTrackingService::MAX_IMAGE_COUNT 保持一致。 */
const MAX_IMAGE_COUNT = 9;
const IMAGE_TYPES = ['image/jpeg', 'image/png', 'image/webp'];

const state = reactive({
  loading: false,
  list: [] as Row[],
  total: 0,
  page: 1,
  pageSize: 10,
});

const createVisible = ref(false);
const submitting = ref(false);
const uploadFiles = ref<FileItem[]>([]);
const previewVisible = ref(false);
const previewUrl = ref('');
const formRef = ref<FormInstance>();
const form = reactive({
  tracked_at: '',
  content: '',
});
const rules: Record<string, FieldRule[]> = {
  tracked_at: [required('请选择记录时间')],
  content: [required('请填写留言')],
};

/** 列表请求序号，用于丢弃过期响应 */
let requestSeq = 0;

/** 记录图片列表做兜底过滤，兼容接口返回空值。 */
function recordImages(record: Row): TrackingImage[] {
  const images = record?.images;
  if (!Array.isArray(images)) return [];
  return images
    .map((image: Row) => ({ url: String(image?.url || ''), name: String(image?.name || '') }))
    .filter((image: TrackingImage) => Boolean(image.url));
}

async function load() {
  const currentSeq = ++requestSeq;
  state.loading = true;
  try {
    const params: PageParams = { page: state.page, page_size: state.pageSize };
    const response = await userApi.serviceTrackingRecords(props.userId, props.serviceId, params);
    if (currentSeq !== requestSeq) return;
    state.list = Array.isArray(response.list) ? response.list : [];
    state.total = Number(response.total || 0);
    state.page = Number(response.page || state.page);
    state.pageSize = Number(response.page_size || state.pageSize);
  } catch (error) {
    if (currentSeq !== requestSeq) return;
    Message.error(errorMessage(error, '加载历史跟踪失败'));
  } finally {
    if (currentSeq === requestSeq) state.loading = false;
  }
}

function handlePageChange(pageInfo: { current: number; pageSize: number; total: number }) {
  state.page = pageInfo.current;
  state.pageSize = pageInfo.pageSize;
  load();
}

/** 记录时间默认当前时刻，管理员可再调整。 */
function currentDateTime() {
  const now = new Date();
  const pad = (value: number) => String(value).padStart(2, '0');
  return `${now.getFullYear()}-${pad(now.getMonth() + 1)}-${pad(now.getDate())} ${pad(now.getHours())}:${pad(
    now.getMinutes(),
  )}:${pad(now.getSeconds())}`;
}

function openCreateDialog() {
  form.tracked_at = currentDateTime();
  form.content = '';
  uploadFiles.value = [];
  createVisible.value = true;
  formRef.value?.clearValidate?.();
}

/** 图片数量、类型与体积前置校验。Arco 的 on-before-upload 入参是原始 File。 */
function beforeUpload(file: File) {
  if (uploadFiles.value.length >= MAX_IMAGE_COUNT) {
    Message.warning(`最多上传 ${MAX_IMAGE_COUNT} 张图片`);
    return false;
  }
  const type = String(file?.type || '');
  if (type && !IMAGE_TYPES.includes(type)) {
    Message.warning('仅支持 jpg、png、webp 图片');
    return false;
  }
  if (Number(file?.size || 0) / (1024 * 1024) > 5) {
    Message.warning('单张图片不能超过 5MB');
    return false;
  }
  return true;
}

/**
 * Arco 的 customRequest：接管单文件上传。
 * 必须取 FileItem.file（原始 File）——把 FileItem 本身塞进 FormData 会变成 "[object Object]"，
 * 后端 image 规则随即判为「文件必须是图片」。
 */
function handleUpload(option: RequestOption) {
  const rawFile = option.fileItem?.file;
  if (!rawFile) {
    option.onError({ message: '图片读取失败，请重新选择文件' });
    return { abort: () => {} };
  }
  const formData = new FormData();
  formData.append('file', rawFile);
  option.onProgress(10);
  userApi
    .serviceTrackingUpload(props.userId, props.serviceId, formData)
    .then((response) => {
      option.onProgress(100);
      option.onSuccess(response?.image || {});
    })
    .catch((error) => {
      option.onError({ message: errorMessage(error, '上传失败') });
    });
  return { abort: () => {} };
}

/**
 * Arco 的 on-before-remove 需要返回 Promise<boolean>：resolve(false) 阻止移除。
 * 这里只做本地列表同步，始终允许移除。
 */
async function handleUploadRemove(fileItem: FileItem): Promise<boolean> {
  const path = (fileItem?.response as UploadFileLike['response'])?.path;
  if (path) {
    uploadFiles.value = uploadFiles.value.filter(
      (item) => (item.response as UploadFileLike['response'])?.path !== path,
    );
  }
  return true;
}

function handleUploadPreview(fileItem: FileItem) {
  const url = fileItem?.url || (fileItem?.response as UploadFileLike['response'])?.url;
  if (!url) return;
  previewUrl.value = String(url);
  previewVisible.value = true;
}

function openPreview(url: string) {
  previewUrl.value = url;
  previewVisible.value = true;
}

/** 已上传成功的图片按后端要求的 { url, name } 结构提交。 */
function resolveImages(): TrackingImage[] {
  return uploadFiles.value
    .map((file) => {
      const url = String(file?.response?.url || file?.url || '');
      const name = String(file?.response?.filename || file?.name || '');
      return url ? { url, ...(name ? { name } : {}) } : null;
    })
    .filter((image): image is TrackingImage => Boolean(image));
}

async function handleSubmit(): Promise<boolean> {
  const result = await formRef.value?.validate?.();
  if (result && Object.keys(result).length) return false;
  submitting.value = true;
  try {
    await userApi.serviceTrackingStore(props.userId, props.serviceId, {
      tracked_at: form.tracked_at,
      content: form.content.trim(),
      ...(resolveImages().length ? { images: resolveImages() } : {}),
    });
    Message.success('跟踪记录已新增');
    state.page = 1;
    await load();
    return true;
  } catch (error) {
    Message.error(errorMessage(error, '新增跟踪记录失败'));
    return false;
  } finally {
    submitting.value = false;
  }
}

/** 删除跟踪记录：备注类数据不可恢复，必须二次确认。 */
function handleDelete(record: Row) {
  const recordId = Number(record?.id || 0);
  if (!recordId) return;
  const dialog = Modal.confirm({
    title: '删除跟踪记录',
    content: '删除后该条备注与图片不可恢复，确认继续吗？',
    okText: '确定删除',
    cancelText: '取消',
    async onOk() {
      /* okLoading 由页面状态驱动，见迁移手册 */
      try {
        await userApi.serviceTrackingDelete(props.userId, props.serviceId, recordId);
        Message.success('跟踪记录已删除');
        dialog.close();
        await load();
      } catch (error) {
        Message.error(errorMessage(error, '删除跟踪记录失败'));
      } finally {
        /* okLoading 由页面状态驱动，见迁移手册 */
      }
    },
  });
}

defineExpose({ reload: load });

onMounted(load);
</script>
