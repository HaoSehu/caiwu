<template>
  <page-container>
    <list-page-layout class="content-page" :mobile-view="isMobile ? 'card' : undefined">
      <template #filter>
        <a-input
          v-model="filters.keyword"
          allow-clear
          :placeholder="`搜索${articleLabel}标题 / 摘要 / 正文 / 别名`"
          class="content-filter-keyword"
          @press-enter="handleSearch"
          @clear="handleSearch"
        >
          <template #suffix><icon-search /></template>
        </a-input>
        <a-select
          v-model="filters.category_id"
          allow-clear
          allow-search
          placeholder="全部分类"
          class="content-filter-select"
          @change="handleSearch"
        >
          <a-option v-for="item in categories" :key="item.id" :label="fieldValue(item.name)" :value="item.id" />
        </a-select>
        <a-select
          v-model="filters.status"
          allow-clear
          placeholder="全部状态"
          class="content-filter-select"
          @change="handleSearch"
        >
          <a-option v-for="item in statusOptions" :key="item.value" :label="item.label" :value="item.value" />
        </a-select>
        <a-select
          v-model="filters.is_pinned"
          allow-clear
          placeholder="置顶状态"
          class="content-filter-select"
          @change="handleSearch"
        >
          <a-option label="仅看置顶" :value="1" />
          <a-option label="仅看普通" :value="0" />
        </a-select>
      </template>
      <template #filter-actions>
        <a-button type="primary" @click="handleSearch">查询</a-button>
        <a-button @click="resetFilters">重置</a-button>
        <a-button v-if="canManage" type="outline" @click="openCategoryDialog">
          <template #icon><icon-folder /></template>
          分类管理
        </a-button>
        <a-button v-if="canManage" type="outline" @click="goCreateArticle">
          <template #icon><icon-plus /></template>
          新建{{ articleLabel }}
        </a-button>
      </template>

      <div class="category-strip">
        <button
          type="button"
          class="category-chip"
          :class="{ active: filters.category_id === '' }"
          @click="applyCategoryFilter('')"
        >
          全部分类
        </button>
        <button
          v-for="item in categories"
          :key="item.id"
          type="button"
          class="category-chip"
          :class="{ active: String(filters.category_id) === String(item.id) }"
          @click="applyCategoryFilter(item.id)"
        >
          <span>{{ item.name }}</span>
          <small>{{ item.articles_count || 0 }}</small>
        </button>
      </div>

      <div class="content-list-head">
        <strong>{{ pageTitle }}列表</strong>
        <span>共 {{ total }} 条</span>
      </div>

      <div v-if="!isMobile" class="table-scroll">
        <a-table
          row-key="id"
          :data="articles"
          :columns="columns"
          :loading="loading"
          :hoverable="true"
          :pagination="false"
          :bordered="false"
          aria-label="内容文章列表"
        >
          <template #empty>
            <a-empty :description="loading ? '加载中…' : hasActiveFilters ? '未找到匹配结果' : '暂无数据'" />
          </template>
          <template #title="{ record: row }">
            <button class="title-button" type="button" @click="goEditArticle(row.id)">
              {{ fieldValue(row.title) }}
            </button>
            <p>{{ fieldValue(row.summary || row.excerpt) }}</p>
          </template>
          <template #category="{ record: row }">
            <div class="stack-cell">
              <strong>{{ fieldValue(row.category_name || row.content_category?.name) }}</strong>
              <span>{{ fieldValue(row.slug) }}</span>
            </div>
          </template>
          <template #statusFlags="{ record: row }">
            <div class="stack-cell">
              <status-tag :status-map="CONTENT_STATUS_MAP" :status="row.status" />
              <span>
                <a-tag v-if="Number(row.is_pinned) === 1" color="red" size="small">置顶</a-tag>
                <a-tag v-if="Number(row.is_recommended) === 1" color="green" size="small">推荐</a-tag>
                <span v-if="Number(row.is_pinned) !== 1 && Number(row.is_recommended) !== 1" class="muted-text"
                  >普通</span
                >
              </span>
            </div>
          </template>
          <template #publish="{ record: row }">
            <div class="stack-cell">
              <strong>{{ formatDateTime(row.publish_at || row.created_at) }}</strong>
              <span>浏览 {{ row.view_count || 0 }}</span>
            </div>
          </template>
          <template #updated="{ record: row }">
            <div class="stack-cell">
              <strong>{{ formatDateTime(row.updated_at) }}</strong>
              <span>{{ fieldValue(row.operator) }}</span>
            </div>
          </template>
          <template #actions="{ record: row }">
            <a-space v-if="canManage" size="small">
              <a-button type="text" @click="goEditArticle(row.id)">编辑</a-button>
              <a-button type="text" status="danger" @click="handleDeleteArticle(row)">删除</a-button>
            </a-space>
            <span v-else class="muted-text">只读</span>
          </template>
        </a-table>
      </div>

      <div v-else class="mobile-list" data-mobile-view="card">
        <article v-for="row in articles" :key="row.id" class="content-mobile-card">
          <div class="content-mobile-card__head">
            <button class="content-mobile-card__title" type="button" @click="goEditArticle(row.id)">
              {{ fieldValue(row.title) }}
            </button>
            <div class="content-mobile-card__tools">
              <status-tag :status-map="CONTENT_STATUS_MAP" :status="row.status" />
              <a-dropdown
                v-if="canManage"
                trigger="click"
                position="br"
                @select="(value: unknown) => handleMobileAction(value, row)"
              >
                <a-button class="content-mobile-card__more" type="text" shape="square" aria-label="更多操作">
                  <template #icon><icon-more /></template>
                </a-button>
                <template #content>
                  <a-doption value="edit">编辑</a-doption>
                  <a-doption value="delete">删除</a-doption>
                </template>
              </a-dropdown>
            </div>
          </div>
          <dl class="content-mobile-card__meta">
            <div>
              <dt>分类</dt>
              <dd>{{ fieldValue(row.category_name || row.content_category?.name) }}</dd>
            </div>
            <div>
              <dt>属性</dt>
              <dd>{{ Number(row.is_pinned) === 1 ? '置顶' : Number(row.is_recommended) === 1 ? '推荐' : '普通' }}</dd>
            </div>
            <div>
              <dt>发布</dt>
              <dd>{{ formatDateTime(row.publish_at || row.created_at) }}</dd>
            </div>
            <div>
              <dt>浏览</dt>
              <dd>{{ row.view_count || 0 }}</dd>
            </div>
          </dl>
        </article>
      </div>

      <template #pagination>
        <a-pagination
          v-if="total > 0"
          :current="pagination.page"
          :page-size="pagination.page_size"
          :total="total"
          :page-size-options="pagination.pageSizeOptions"
          show-jumper
          show-total
          @change="(current: number) => handlePaginationChange({ current, pageSize: pagination.page_size })"
        />
      </template>

      <a-modal
        v-model:visible="categoryDialogVisible"
        title="分类管理"
        :width="880"
        :mask-closable="false"
        :footer="false"
      >
        <div class="category-dialog">
          <a-card :bordered="false" :title="categoryForm.id ? '编辑分类' : '新建分类'">
            <a-form ref="categoryFormRef" :model="categoryForm" :rules="categoryRules" layout="vertical">
              <div class="category-form-grid">
                <a-form-item field="name" label="分类名称">
                  <a-input v-model="categoryForm.name" placeholder="请输入分类名称" />
                </a-form-item>
                <a-form-item field="slug" label="别名">
                  <a-input v-model="categoryForm.slug" placeholder="留空自动生成" />
                </a-form-item>
                <a-form-item field="sort_order" label="排序值">
                  <a-input-number v-model="categoryForm.sort_order" :min="0" :max="999999" />
                </a-form-item>
                <a-form-item field="status" label="状态">
                  <a-switch v-model="categoryForm.status" :checked-value="1" :unchecked-value="0">
                    <template #checked>启用</template>
                    <template #unchecked>停用</template>
                  </a-switch>
                </a-form-item>
                <a-form-item class="category-form-span" field="description" label="分类说明">
                  <a-textarea
                    v-model="categoryForm.description"
                    :auto-size="{ minRows: 3, maxRows: 5 }"
                    :max-length="255"
                  />
                </a-form-item>
              </div>
            </a-form>
            <div v-if="canManage" class="category-actions">
              <a-button v-if="categoryForm.id" type="outline" @click="resetCategoryForm">取消编辑</a-button>
              <a-button type="primary" :loading="categorySaving" @click="submitCategory">
                {{ categoryForm.id ? '保存分类' : '新建分类' }}
              </a-button>
              <a-button type="outline" @click="categoryDialogVisible = false">关闭</a-button>
            </div>
          </a-card>

          <a-card :bordered="false" title="分类列表" :loading="categoryLoading">
            <a-table
              row-key="id"
              :data="categories"
              :columns="categoryColumns"
              :loading="categoryLoading"
              :hoverable="true"
              :pagination="false"
              :bordered="false"
              aria-label="内容分类列表"
            >
              <template #empty>
                <a-empty :description="categoryLoading ? '加载中…' : '暂无数据'" />
              </template>
              <template #status="{ record: row }">
                <a-tag :color="Number(row.status) === 1 ? 'green' : 'gray'">
                  {{ Number(row.status) === 1 ? '启用' : '停用' }}
                </a-tag>
              </template>
              <template #actions="{ record: row }">
                <a-space v-if="canManage" size="small">
                  <a-button type="text" @click="fillCategoryForm(row)">编辑</a-button>
                  <a-button type="text" status="danger" @click="handleDeleteCategory(row)">删除</a-button>
                </a-space>
                <span v-else class="muted-text">只读</span>
              </template>
            </a-table>
          </a-card>
        </div>
      </a-modal>
    </list-page-layout>
  </page-container>
</template>
<script setup lang="ts">
import './index.less';

import type { FieldRule, FormInstance, TableColumnData } from '@arco-design/web-vue';
import { Message, Modal } from '@arco-design/web-vue';
import { IconFolder, IconMore, IconPlus, IconSearch } from '@arco-design/web-vue/es/icon';
import { computed, onMounted, reactive, ref } from 'vue';
import { useRoute, useRouter } from 'vue-router';

import type {
  ContentArticleRecord,
  ContentCategoryPayload,
  ContentCategoryRecord,
  ContentListParams,
} from '@/api/admin';
import { adminApi } from '@/api/admin';
import PageContainer from '@/components/layout/PageContainer.vue';
import StatusTag from '@/components/status-tag/index.vue';
import { AdminPermissions } from '@/constants/permissions';
import { useListPage } from '@/hooks/useListPage';
import { MOBILE_MEDIA_QUERY, useMediaQuery } from '@/hooks/useMediaQuery';
import { fieldValue, formatDateTime } from '@/utils/format';
import { required } from '@/utils/formRules';
import { hasAdminPermission } from '@/utils/permission';
import { errorMessage } from '@/utils/userMessage';

defineOptions({ name: 'AdminContentList' });

type ContentType = 'notice' | 'help';

const route = useRoute();
const router = useRouter();
// 内容写入口与后端内容写路由同权限码：只读岗不显示新建/编辑/删除与分类管理
const canManage = computed(() => hasAdminPermission(AdminPermissions.CONTENT_MANAGE));
const categoryLoading = ref(false);
const categorySaving = ref(false);
const categoryDialogVisible = ref(false);
const categoryFormRef = ref<FormInstance>();
const categories = ref<ContentCategoryRecord[]>([]);

interface ArticleFilter {
  keyword: string;
  category_id: string | number;
  status: string | number;
  is_pinned: string | number;
}

const {
  filters,
  list: articles,
  total,
  loading,
  pagination,
  loadList,
  handleSearch,
  resetFilters,
  handlePaginationChange,
} = useListPage<ArticleFilter, ContentArticleRecord>({
  defaultFilters: { keyword: '', category_id: '', status: '', is_pinned: '' },
  defaultPageSize: 20,
  onError: (error) => Message.error(errorMessage(error, '加载内容列表失败')),
  fetch: (params) => {
    const requestParams: Record<string, unknown> = {
      content_type: contentType.value,
      page: params.page,
      page_size: params.page_size,
    };
    if (String(params.keyword || '').trim()) requestParams.keyword = String(params.keyword).trim();
    if (params.category_id !== '') requestParams.category_id = params.category_id;
    if (params.status !== '') requestParams.status = params.status;
    if (params.is_pinned !== '') requestParams.is_pinned = params.is_pinned;
    return adminApi.content.articles.list(requestParams as ContentListParams);
  },
});

const categoryForm = reactive({
  id: null as number | string | null,
  name: '',
  slug: '',
  description: '',
  status: 1,
  sort_order: 0,
});

const statusOptions = [
  { label: '草稿', value: 'draft' },
  { label: '已发布', value: 'published' },
  { label: '已下线', value: 'offline' },
];
const categoryRules: Record<string, FieldRule[]> = {
  name: [required('请输入分类名称')],
};

// 内容状态：Go 侧是字符串枚举（internal/content/model.go 的 ArticleStatus：
// draft / published / offline）。旧 /v2 用数字 0/1/2，切 Go 后必须同步改，
// 否则状态列会永远显示「未知」、按状态筛选也永远筛不到东西。
const CONTENT_STATUS_MAP = {
  draft: { label: '草稿', tagType: 'info' },
  published: { label: '已发布', tagType: 'success' },
  offline: { label: '已下线', tagType: 'warning' },
};

const contentType = computed<ContentType>(() => (route.meta.contentType === 'help' ? 'help' : 'notice'));
const pageTitle = computed(() => (contentType.value === 'help' ? '帮助中心' : '系统公告'));
const articleLabel = computed(() => (contentType.value === 'help' ? '帮助文章' : '公告'));
const isMobile = useMediaQuery(MOBILE_MEDIA_QUERY);
// 空态文案区分「未筛选但无数据」与「筛选后无匹配」（docs/DESIGN.md 术语表）
const hasActiveFilters = computed(
  () =>
    Boolean(String(filters.keyword || '').trim()) ||
    filters.category_id !== '' ||
    filters.status !== '' ||
    filters.is_pinned !== '',
);

// 列宽收敛（1440 可用 1138px，原声明合计 1350px）：
// - 删除 ID 列（点标题即进编辑页，ID 不参与任何检索入口）
// - 「属性」并入「状态」列双行堆叠（置顶/推荐与状态同属「这文现在什么状态」）
// - 操作列 130→160：两个文字按钮实测需 128px + 内边距，130 会把它们挤到换行
const columns: TableColumnData[] = [
  { dataIndex: 'title', title: '标题', slotName: 'title', width: 276 },
  { dataIndex: 'category', title: '分类', slotName: 'category', width: 150 },
  { dataIndex: 'statusFlags', title: '状态 / 属性', slotName: 'statusFlags', width: 150 },
  { dataIndex: 'publish', title: '发布 / 浏览', slotName: 'publish', width: 182 },
  { dataIndex: 'updated', title: '更新信息', slotName: 'updated', width: 182 },
  { dataIndex: 'actions', title: '操作', slotName: 'actions', fixed: 'right', width: 160 },
];
const categoryColumns: TableColumnData[] = [
  { dataIndex: 'name', title: '分类名称', width: 160 },
  { dataIndex: 'slug', title: '别名', width: 140 },
  { dataIndex: 'status', title: '状态', slotName: 'status', width: 100 },
  { dataIndex: 'sort_order', title: '排序', width: 90, align: 'right' },
  { dataIndex: 'articles_count', title: '文章数', width: 90, align: 'right' },
  { dataIndex: 'actions', title: '操作', slotName: 'actions', fixed: 'right', width: 130 },
];

function getBasePath() {
  return contentType.value === 'help' ? '/admin/content/help' : '/admin/content/notices';
}

function goCreateArticle() {
  if (!categories.value.length) {
    Message.warning(`请先创建${articleLabel.value}分类`);
    openCategoryDialog();
    return;
  }
  router.push(`${getBasePath()}/create`);
}

function goEditArticle(id: number | string) {
  router.push(`${getBasePath()}/${id}`);
}

function resetCategoryForm() {
  categoryForm.id = null;
  categoryForm.name = '';
  categoryForm.slug = '';
  categoryForm.description = '';
  categoryForm.status = 1;
  categoryForm.sort_order = 0;
  categoryFormRef.value?.clearValidate?.();
}

function applyCategoryFilter(value: string | number) {
  filters.category_id = value;
  handleSearch();
}

function handleMobileAction(value: unknown, row: ContentArticleRecord) {
  if (value === 'edit') goEditArticle(row.id);
  if (value === 'delete') handleDeleteArticle(row);
}

async function loadCategories() {
  categoryLoading.value = true;
  try {
    categories.value = await adminApi.content.categories.list({ content_type: contentType.value });
  } catch (error) {
    Message.error(errorMessage(error, '加载分类失败'));
  } finally {
    categoryLoading.value = false;
  }
}

function openCategoryDialog() {
  resetCategoryForm();
  categoryDialogVisible.value = true;
}

function fillCategoryForm(row: ContentCategoryRecord) {
  categoryForm.id = row.id;
  categoryForm.name = String(row.name || '');
  categoryForm.slug = String(row.slug || '');
  categoryForm.description = String(row.description || '');
  categoryForm.status = Number(row.status ?? 1);
  categoryForm.sort_order = Number(row.sort_order || 0);
}

async function submitCategory() {
  const errors = await categoryFormRef.value?.validate();
  if (errors) return;

  const payload: ContentCategoryPayload = {
    content_type: contentType.value,
    name: categoryForm.name.trim(),
    slug: categoryForm.slug.trim() || null,
    description: categoryForm.description.trim() || null,
    status: Number(categoryForm.status),
    sort_order: Number(categoryForm.sort_order || 0),
  };

  categorySaving.value = true;
  try {
    if (categoryForm.id) {
      await adminApi.content.categories.update(categoryForm.id, payload);
      Message.success('分类已更新');
    } else {
      await adminApi.content.categories.create(payload);
      Message.success('分类已创建');
    }
    resetCategoryForm();
    await Promise.allSettled([loadCategories(), loadList()]);
  } catch (error) {
    Message.error(errorMessage(error, '保存分类失败'));
  } finally {
    categorySaving.value = false;
  }
}

function handleDeleteCategory(row: ContentCategoryRecord) {
  Modal.confirm({
    title: '删除分类',
    content: `确认删除分类"${fieldValue(row.name)}"吗？`,
    okText: '确定',
    okButtonProps: { status: 'danger' },
    maskClosable: false,
    onOk: async () => {
      await adminApi.content.categories.delete(row.id);
      Message.success('分类已删除');
      if (String(filters.category_id) === String(row.id)) filters.category_id = '';
      await Promise.allSettled([loadCategories(), loadList()]);
    },
  });
}

function handleDeleteArticle(row: ContentArticleRecord) {
  Modal.confirm({
    title: '删除内容',
    content: `确认删除"${fieldValue(row.title)}"吗？`,
    okText: '确定',
    okButtonProps: { status: 'danger' },
    maskClosable: false,
    onOk: async () => {
      try {
        await adminApi.content.articles.delete(row.id);
        Message.success(`${articleLabel.value}已删除`);
        await loadList();
      } catch (error) {
        Message.error(errorMessage(error, '删除内容失败'));
      }
    },
  });
}

onMounted(() => {
  // 分类是筛选选项源与分类管理弹窗的公共数据，与文章列表并行加载互不影响
  loadCategories();
});
</script>
