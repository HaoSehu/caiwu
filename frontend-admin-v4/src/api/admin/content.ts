import { request, unwrapData } from '@/utils/request';

import type {
  ContentArticlePayload,
  ContentArticleRecord,
  ContentCategoryPayload,
  ContentCategoryRecord,
  ContentListParams,
  HomeHeroFeature,
  HomeHeroPayload,
  HomeHeroSlide,
  MediaFileRecord,
  MediaMigrationProgress,
  MediaReindexResult,
  MediaStorageDriver,
} from './types';

type MediaReindexV2Result = MediaReindexResult & {
  detail?: {
    media?: MediaReindexResult;
  };
};

function normalizeMediaReindex(response: MediaReindexV2Result): MediaReindexResult {
  return response.detail?.media || response;
}

export const contentApi = {
  // 已切 Go：全量口径五计数（软删文章不计入）。
  summary: async () => unwrapData<Record<string, unknown>>(await request.get({ url: '/admin/content/summary' })),
  categories: {
    // 已切 Go。两点与旧 /v2 不同：
    //   1. Go 返回的是**全部**分类（含禁用），不接受 `content_type` 过滤参数；
    //      前端按 kind 自行筛选即可，不要把参数当过滤条件依赖。
    //   2. 响应比常规端点多一层：`{code,message,data:{data:[...]}}`
    //      （`adminCategoryListResponse{Data: ...}` 再套成功信封）。
    // 分类的「修改 / 删除」Go 侧尚无路由（admin_write.go 只挂了文章删除与分类创建），
    // 因此这两条暂时保留 /v2，等后端补齐再切。
    list: async (params?: { content_type?: string }) => {
      const payload = unwrapData<{ data?: ContentCategoryRecord[] } | ContentCategoryRecord[]>(
        await request.get({ url: '/admin/content/categories', params }),
      );
      const rows = Array.isArray(payload) ? payload : payload?.data || [];
      // 保留原有的「按内容类型过滤」行为：Go 侧不过滤，这里本地筛。
      return params?.content_type ? rows.filter((row) => !row.kind || row.kind === params.content_type) : rows;
    },
    create: async (data: ContentCategoryPayload) =>
      unwrapData<ContentCategoryRecord>(await request.post({ url: '/admin/content/categories', data })),
    update: (id: number | string, data: ContentCategoryPayload) =>
      request.put<ContentCategoryRecord>({ url: `/v2/admin/content/categories/${id}`, data }),
    delete: (id: number | string) => request.delete({ url: `/v2/admin/content/categories/${id}` }),
  },
  articles: {
    list: async (params: ContentListParams) =>
      unwrapData<{ list?: ContentArticleRecord[]; total?: number; page?: number; page_size?: number }>(
        await request.get({ url: '/admin/content/articles', params }),
      ),
    detail: async (id: number | string) =>
      unwrapData<ContentArticleRecord>(await request.get({ url: `/admin/content/articles/${id}` })),
    create: async (data: ContentArticlePayload) =>
      unwrapData<ContentArticleRecord>(await request.post({ url: '/admin/content/articles', data })),
    // Go 侧更新是 PATCH（部分更新）；旧 /v2 是 PUT 全量覆盖。
    // 用 PATCH 与后端语义一致：只发要改的字段，未提供的字段保持不变。
    update: async (id: number | string, data: ContentArticlePayload) =>
      unwrapData<ContentArticleRecord>(await request.patch({ url: `/admin/content/articles/${id}`, data })),
    delete: (id: number | string) => request.delete({ url: `/admin/content/articles/${id}` }),
    // Go 侧新增：上线走独立状态机（创建一律为草稿，不存在「创建即上线」后门）。
    publish: async (id: number | string) =>
      unwrapData<ContentArticleRecord>(await request.post({ url: `/admin/content/articles/${id}/publish` })),
  },
};

export const mediaApi = {
  list: (params?: { group?: string; keyword?: string; type?: string; page?: number; page_size?: number }) =>
    request.get<{ list?: MediaFileRecord[]; total?: number; page?: number; page_size?: number }>({
      url: '/v2/admin/media-files',
      params,
    }),
  /** 上传媒体文件；onUploadProgress 透传 axios 进度回调（AdminRequestConfig extends AxiosRequestConfig） */
  upload: (data: FormData, onUploadProgress?: (event: { loaded: number; total?: number }) => void) =>
    request.post<MediaFileRecord>({
      url: '/v2/admin/media-files',
      data,
      headers: { 'Content-Type': 'multipart/form-data' },
      onUploadProgress,
    }),
  reindex: () =>
    request
      .post<MediaReindexV2Result>({
        url: '/v2/admin/media-file-reindexes',
      })
      .then(normalizeMediaReindex),
  remove: (id: number | string) =>
    request.delete({
      url: `/v2/admin/media-files/${id}`,
    }),
  references: (id: number | string) =>
    request.get<{ references?: string[] }>({
      url: `/v2/admin/media-files/${id}/references`,
    }),
  /** 可用存储区列表（只含可用渠道） */
  drivers: () =>
    request.get<{ drivers?: MediaStorageDriver[] }>({
      url: '/v2/admin/media-storage-drivers',
    }),
  /** 发起转存，返回进度快照（含 id） */
  migrateCreate: (data: {
    direction: 'to_remote' | 'to_local';
    driver?: string;
    scope: 'ids';
    ids: Array<number | string>;
    delete_source?: boolean;
  }) =>
    request.post<MediaMigrationProgress>({
      url: '/v2/admin/media-migrations',
      data,
    }),
  /** 查询转存进度 */
  migrateProgress: (batchId: number | string) =>
    request.get<MediaMigrationProgress>({
      url: `/v2/admin/media-migrations/${batchId}`,
    }),
};

export const siteHeroApi = {
  get: () => request.get<HomeHeroPayload>({ url: '/v2/admin/site/home-hero' }),
  save: (data: { slides: HomeHeroSlide[]; features: HomeHeroFeature[] }) =>
    request.post<HomeHeroPayload>({ url: '/v2/admin/site/home-hero', data }),
};
