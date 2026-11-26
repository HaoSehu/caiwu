<template>
  <form-page-layout class="content-edit-page" :mobile-view="isMobile ? 'form' : undefined">
    <a-card :bordered="false">
      <div class="content-edit-head">
        <a-button type="text" @click="goBack">
          <template #icon><icon-left /></template>
          返回列表
        </a-button>
        <span class="content-edit-head__title">{{ isEditing ? `编辑${articleLabel}` : `新建${articleLabel}` }}</span>
      </div>
    </a-card>

    <a-card :bordered="false" :loading="pageLoading">
      <a-form ref="formRef" :model="form" :rules="rules" layout="vertical" class="content-edit-form">
        <section class="edit-section">
          <h3 class="edit-section__title">基本信息</h3>
          <div class="edit-section__body">
            <a-form-item class="edit-span-full" field="title" label="标题">
              <a-input v-model="form.title" size="large" placeholder="请输入标题" />
            </a-form-item>
            <a-form-item field="category_id" label="所属分类">
              <a-select v-model="form.category_id" allow-search placeholder="请选择分类">
                <a-option v-for="item in categories" :key="item.id" :label="item.name || '-'" :value="item.id" />
              </a-select>
            </a-form-item>
            <a-form-item field="status" label="状态" extra="状态由「发布 / 下线」操作变更，保存表单不会改变它">
              <a-select v-model="form.status" disabled placeholder="请选择状态">
                <a-option v-for="item in statusOptions" :key="item.value" :label="item.label" :value="item.value" />
              </a-select>
            </a-form-item>
            <a-form-item field="slug" label="别名">
              <a-input v-model="form.slug" placeholder="留空自动生成" />
            </a-form-item>
          </div>
        </section>

        <section class="edit-section">
          <h3 class="edit-section__title">发布设置</h3>
          <div class="edit-section__body">
            <a-form-item field="publish_at" label="发布时间">
              <a-date-picker
                v-model="form.publish_at"
                show-time
                value-format="YYYY-MM-DD HH:mm:ss"
                format="YYYY-MM-DD HH:mm:ss"
                allow-clear
                placeholder="请选择发布时间"
                style="width: 100%"
              />
            </a-form-item>
            <a-form-item field="sort_order" label="排序值">
              <a-input-number v-model="form.sort_order" :min="0" :max="999999" style="width: 100%" />
            </a-form-item>
            <a-form-item field="operator" label="操作人">
              <a-input v-model="form.operator" placeholder="例如：admin#1" />
            </a-form-item>
          </div>
          <div class="edit-flag-row">
            <a-form-item field="is_pinned" label="置顶">
              <a-switch v-model="form.is_pinned" :checked-value="1" :unchecked-value="0" @change="handlePinnedChange">
                <template #checked>置顶</template>
                <template #unchecked>普通</template>
              </a-switch>
            </a-form-item>
            <a-form-item field="is_recommended" label="推荐">
              <a-switch
                v-model="form.is_recommended"
                :checked-value="1"
                :unchecked-value="0"
                @change="handleRecommendedChange"
              >
                <template #checked>推荐</template>
                <template #unchecked>不推荐</template>
              </a-switch>
            </a-form-item>
            <a-form-item v-if="isEditing && contentType === 'notice'" field="require_reread" label="要求重新查看">
              <a-switch v-model="form.require_reread">
                <template #checked>是</template>
                <template #unchecked>否</template>
              </a-switch>
              <template #extra>勾选后所有用户的已读状态将被重置</template>
            </a-form-item>
          </div>
        </section>

        <section class="edit-section">
          <h3 class="edit-section__title">封面与摘要</h3>
          <div class="edit-section__body edit-section__body--single">
            <a-form-item field="cover_image" label="封面">
              <div
                class="cover-image-selector"
                role="button"
                tabindex="0"
                aria-label="选择封面图片或视频"
                @click="openCoverImageDrawer"
                @keydown.enter.prevent="openCoverImageDrawer"
                @keydown.space.prevent="openCoverImageDrawer"
              >
                <icon-video-camera v-if="isCoverVideo" />
                <icon-image v-else />
                <span v-if="form.cover_image" class="cover-image-selector__name">{{
                  form.cover_image.split('/').pop()
                }}</span>
                <span v-else class="cover-image-selector__placeholder">点击选择封面图片或视频</span>
                <icon-right />
              </div>
            </a-form-item>
            <a-form-item field="summary" label="摘要">
              <a-textarea
                v-model="form.summary"
                :auto-size="{ minRows: 2, maxRows: 4 }"
                :max-length="500"
                placeholder="简要描述内容，用于列表预览"
              />
            </a-form-item>
            <a-form-item field="keywords" label="关键词">
              <a-input v-model="form.keywords" placeholder="多个关键词用逗号分隔" />
            </a-form-item>
          </div>
        </section>

        <section class="edit-section">
          <h3 class="edit-section__title">正文内容</h3>
          <div class="edit-section__body edit-section__body--single">
            <a-form-item field="content">
              <a-textarea
                v-model="form.content"
                :auto-size="{ minRows: 14, maxRows: 24 }"
                :max-length="30000"
                placeholder="请输入正文内容"
              />
            </a-form-item>
          </div>
        </section>

        <section class="edit-section">
          <h3 class="edit-section__title">备注</h3>
          <div class="edit-section__body edit-section__body--single">
            <a-form-item field="remark">
              <a-textarea
                v-model="form.remark"
                :auto-size="{ minRows: 2, maxRows: 4 }"
                :max-length="255"
                placeholder="内部备注，不对外展示"
              />
            </a-form-item>
          </div>
        </section>

        <a-alert
          v-if="loadFailed"
          class="content-edit-load-error"
          type="error"
          title="详情加载失败，为避免覆盖线上数据已禁用保存。请返回列表重试。"
        />
      </a-form>
    </a-card>

    <template #actions>
      <a-button type="outline" @click="goBack">取消</a-button>
      <a-button type="primary" :loading="saving" :disabled="loadFailed" @click="submit"
        >保存{{ articleLabel }}</a-button
      >
    </template>

    <a-drawer
      :visible="coverImageDrawerVisible"
      title="选择封面媒体"
      :width="520"
      placement="right"
      :footer="false"
      @cancel="closeCoverImageDrawer"
    >
      <div class="cover-drawer-toolbar">
        <a-select v-model="coverMediaType" placeholder="全部类型" @change="loadCoverMediaList">
          <a-option v-for="item in coverMediaTypeOptions" :key="item.value" :label="item.label" :value="item.value" />
        </a-select>
        <a-button type="outline" @click="openCoverImagePicker">
          <template #icon><icon-upload /></template>
          上传新文件
        </a-button>
      </div>
      <div class="cover-drawer-grid">
        <div
          v-for="item in coverImageList"
          :key="item.url"
          class="cover-drawer-card"
          :class="{ 'is-selected': form.cover_image === item.url }"
          role="button"
          tabindex="0"
          :aria-label="`选择封面：${item.filename || item.url}`"
          :aria-pressed="form.cover_image === item.url"
          @click="selectCoverImage(item.url)"
          @keydown.enter.prevent="selectCoverImage(item.url)"
          @keydown.space.prevent="selectCoverImage(item.url)"
        >
          <video
            v-if="item.isVideo"
            class="cover-drawer-card__img"
            :src="item.url"
            muted
            preload="metadata"
            playsinline
          ></video>
          <img v-else class="cover-drawer-card__img" :src="item.url" :alt="item.filename" loading="lazy" />
          <div class="cover-drawer-card__label">
            <icon-check-circle-fill v-if="form.cover_image === item.url" class="cover-drawer-card__check" />
            <span>{{ item.filename }}</span>
          </div>
        </div>
        <div v-if="!coverImageList.length && !coverImageLoading" class="cover-drawer-empty">
          暂无已上传媒体，请先上传
        </div>
      </div>
    </a-drawer>

    <input
      ref="coverImageInputRef"
      type="file"
      accept="image/jpeg,image/png,image/webp,video/mp4,video/webm,video/ogg,video/quicktime,video/x-m4v"
      style="display: none"
      @change="handleCoverImageUpload"
    />
  </form-page-layout>
</template>
<script setup lang="ts">
import './index.less';

import type { FieldRule, FormInstance } from '@arco-design/web-vue';
import { Message } from '@arco-design/web-vue';
import {
  IconCheckCircleFill,
  IconImage,
  IconLeft,
  IconRight,
  IconUpload,
  IconVideoCamera,
} from '@arco-design/web-vue/es/icon';
import { computed, onMounted, reactive, ref } from 'vue';
import { useRoute, useRouter } from 'vue-router';

import type { ContentArticlePayload, ContentArticleRecord, ContentCategoryRecord, MediaFileRecord } from '@/api/admin';
import { adminApi } from '@/api/admin';
import FormPageLayout from '@/components/layout/FormPageLayout.vue';
import { MOBILE_MEDIA_QUERY, useMediaQuery } from '@/hooks/useMediaQuery';
import { useUnsavedGuard } from '@/hooks/useUnsavedGuard';
import { errorMessage } from '@/utils/userMessage';

defineOptions({ name: 'AdminContentEditor' });

interface CoverMediaItem {
  url: string;
  filename: string;
  isVideo: boolean;
}

function isMediaVideo(row: MediaFileRecord): boolean {
  return String(row.type || '').toLowerCase() === 'video' || String(row.mime_type || '').startsWith('video/');
}

function isUrlVideo(url: string): boolean {
  const lower = url.toLowerCase();
  return (
    lower.endsWith('.mp4') ||
    lower.endsWith('.webm') ||
    lower.endsWith('.ogg') ||
    lower.endsWith('.mov') ||
    lower.endsWith('.m4v')
  );
}

interface ArticleForm {
  id: number | string | null;
  content_type: string;
  title: string;
  category_id: number | string | null;
  slug: string;
  summary: string;
  content: string;
  keywords: string;
  // 状态用 Go 的字符串枚举（draft / published / offline），见 internal/content/model.go
  status: string;
  is_pinned: boolean;
  is_recommended: boolean;
  cover_image: string;
  sort_order: number;
  publish_at: string;
  operator: string;
  remark: string;
  require_reread: boolean;
}

const route = useRoute();
const router = useRouter();
// 手机端形态契约：表单标记只在手机断点渲染，桌面端保持无属性
const isMobile = useMediaQuery(MOBILE_MEDIA_QUERY);

const pageLoading = ref(false);
const saving = ref(false);
// 详情拉取失败时必须禁用保存，否则空表单提交会把线上数据整体覆盖（docs/DESIGN.md §4.4）
const loadFailed = ref(false);
const formRef = ref<FormInstance>();
const coverImageInputRef = ref<HTMLInputElement>();
const coverImageDrawerVisible = ref(false);
const coverImageLoading = ref(false);
const coverImageList = ref<CoverMediaItem[]>([]);
const coverMediaType = ref('');
const coverMediaTypeOptions = [
  { label: '全部类型', value: '' },
  { label: '图片', value: 'image' },
  { label: '视频', value: 'video' },
];
const categories = ref<ContentCategoryRecord[]>([]);

const contentType = computed<string>(() => String(route.meta.contentType || route.query.type || 'notice'));
const articleLabel = computed(() => (contentType.value === 'help' ? '帮助文章' : '公告'));
const isCoverVideo = computed(() => isUrlVideo(form.cover_image));

const statusOptions = [
  { label: '草稿', value: 'draft' },
  { label: '已发布', value: 'published' },
  { label: '已下线', value: 'offline' },
];

const rules: Record<string, FieldRule[]> = {
  title: [{ required: true, message: '请输入标题' }],
  category_id: [{ required: true, message: '请选择分类' }],
  content: [{ required: true, message: '请输入正文内容' }],
};

function createDefault(): ArticleForm {
  return {
    id: null,
    content_type: '',
    title: '',
    category_id: null,
    slug: '',
    summary: '',
    content: '',
    keywords: '',
    status: 'draft',
    is_pinned: false,
    is_recommended: false,
    cover_image: '',
    sort_order: 0,
    publish_at: '',
    operator: '',
    remark: '',
    require_reread: false,
  };
}

const form = reactive<ArticleForm>(createDefault());
// 未保存离开保护：以表单快照判定脏状态，详情回填与保存成功后重新取快照
const formSnapshot = ref(JSON.stringify(form));
const formDirty = computed(() => JSON.stringify(form) !== formSnapshot.value);
useUnsavedGuard(() => formDirty.value, {
  message: '内容编辑页存在未保存的修改，离开后这些修改会丢失。',
});
const isEditing = computed(() => !!form.id);
const articleId = computed(() => route.params.id || route.query.id || null);

function goBack() {
  const basePath = contentType.value === 'help' ? '/admin/content/help' : '/admin/content/notices';
  router.push(basePath);
}

function handlePinnedChange(value: unknown) {
  if (Boolean(value) && form.is_recommended) form.is_recommended = false;
}

function handleRecommendedChange(value: unknown) {
  if (Boolean(value) && form.is_pinned) form.is_pinned = false;
}

function fillForm(row: ContentArticleRecord) {
  Object.assign(form, {
    id: row.id,
    content_type: String(row.content_type || row.type || ''),
    title: String(row.title || ''),
    category_id: row.category_id ?? row.content_category?.id ?? null,
    slug: String(row.slug || ''),
    summary: String(row.summary || ''),
    content: String(row.content || ''),
    keywords: String(row.keywords || ''),
    status: String(row.status || 'draft'),
    is_pinned: Boolean(Number(row.is_pinned || 0)),
    is_recommended: Boolean(Number(row.is_recommended || 0)),
    cover_image: String(row.cover_image || ''),
    sort_order: Number(row.sort_order || 0),
    publish_at: String(row.publish_at || ''),
    operator: String(row.operator || ''),
    remark: String(row.remark || ''),
    require_reread: false,
  });
  formSnapshot.value = JSON.stringify(form);
}

function buildPayload(): ContentArticlePayload | null {
  if (!form.category_id) {
    Message.warning('请选择分类');
    return null;
  }
  // Go 侧 articleWriteRequest 的字段契约（用 DisallowUnknownFields，多一个字段就 422）：
  //   - 内容类型键是 `kind`，不是 `content_type`
  //   - 布尔字段是 boolean，不是 0/1
  //   - **没有** `status`：创建一律为草稿，上线走 publish 端点；
  //   - **没有** `require_reread`：详情响应里是 `require_reread_at`（时间戳语义）。
  // 这里按契约构造，避免旧 /v2 的字段名把请求打成 422。
  return {
    kind: contentType.value,
    category_id: String(form.category_id),
    title: form.title.trim(),
    slug: form.slug.trim() || '',
    summary: form.summary.trim() || null,
    content: form.content,
    keywords: form.keywords.trim() || null,
    is_pinned: form.is_pinned,
    is_recommended: form.is_recommended,
    cover_image: form.cover_image.trim() || null,
    sort_order: Number(form.sort_order || 0),
    publish_at: form.publish_at.trim() || null,
    operator: form.operator.trim() || null,
    remark: form.remark.trim() || null,
  };
}

async function submit() {
  if (loadFailed.value) {
    Message.warning('详情加载失败，请返回列表重新进入后再保存');
    return;
  }
  const errors = await formRef.value?.validate();
  if (errors) return;
  const payload = buildPayload();
  if (!payload) return;

  saving.value = true;
  try {
    if (form.id) {
      await adminApi.content.articles.update(form.id, payload);
      Message.success(`${articleLabel.value}已更新`);
    } else {
      await adminApi.content.articles.create(payload);
      Message.success(`${articleLabel.value}已创建`);
    }
    formSnapshot.value = JSON.stringify(form);
    goBack();
  } catch (error) {
    const record = error as Record<string, unknown>;
    const resp = record.response as Record<string, unknown> | undefined;
    const data = resp?.data as Record<string, unknown> | undefined;
    Message.error(String(data?.message || record.message || '保存失败'));
  } finally {
    saving.value = false;
  }
}

// 封面图库抽屉
async function openCoverImageDrawer() {
  coverImageDrawerVisible.value = true;
  await loadCoverMediaList();
}

async function loadCoverMediaList() {
  coverImageLoading.value = true;
  try {
    const res = await adminApi.media.list({
      type: coverMediaType.value || undefined,
      page_size: 100,
    });
    coverImageList.value = (res.list || [])
      .map((item) => ({
        url: String(item.url || ''),
        filename:
          String(item.filename || '')
            .split('/')
            .pop() || '',
        isVideo: isMediaVideo(item),
      }))
      .filter((item) => item.url);
  } catch (error) {
    // 封面图库是辅助选择器：失败时清空列表并提示，避免用户以为「图库本来就没有图片」
    coverImageList.value = [];
    Message.error(errorMessage(error, '封面图库加载失败'));
  } finally {
    coverImageLoading.value = false;
  }
}

function closeCoverImageDrawer() {
  coverImageDrawerVisible.value = false;
}

function selectCoverImage(url: string) {
  form.cover_image = form.cover_image === url ? '' : url;
  closeCoverImageDrawer();
}

function openCoverImagePicker() {
  if (coverImageInputRef.value) {
    coverImageInputRef.value.value = '';
    coverImageInputRef.value.click();
  }
}

async function handleCoverImageUpload(event: Event) {
  const file = (event.target as HTMLInputElement).files?.[0];
  if (!file) return;
  const data = new FormData();
  data.append('file', file);
  data.append('group', 'content');
  try {
    const response = await adminApi.media.upload(data);
    const url = String(response.url || '');
    form.cover_image = url;
    if (url) {
      coverImageList.value.unshift({
        url,
        filename:
          String(response.filename || '')
            .split('/')
            .pop() || file.name,
        isVideo: isMediaVideo(response),
      });
    }
    Message.success('封面上传成功');
  } catch (error) {
    const record = error as Record<string, unknown>;
    const resp = record.response as Record<string, unknown> | undefined;
    const d = resp?.data as Record<string, unknown> | undefined;
    Message.error(String(d?.message || record.message || '封面上传失败'));
  }
}

onMounted(async () => {
  pageLoading.value = true;
  try {
    const id = articleId.value;
    const [catRes] = await Promise.allSettled([adminApi.content.categories.list({ content_type: contentType.value })]);
    if (catRes.status === 'fulfilled') categories.value = catRes.value;

    if (id) {
      const detail = await adminApi.content.articles.detail(Array.isArray(id) ? id[0] : id);
      fillForm(detail);
    } else if (categories.value.length) {
      form.category_id = categories.value[0]?.id ?? null;
    }
    // 新建页填入默认分类后也要重置快照，否则一进页面就被判定为脏
    formSnapshot.value = JSON.stringify(form);
  } catch (error) {
    loadFailed.value = true;
    const record = error as Record<string, unknown>;
    Message.error(String(record.message || `加载${articleLabel.value}详情失败，暂不可保存`));
  } finally {
    pageLoading.value = false;
  }
});
</script>
