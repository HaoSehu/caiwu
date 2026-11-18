import type { ReactNode } from 'react'
import { Button, Empty, Space, Typography } from '@arco-design/web-react'
import { useNavigate } from 'react-router'

/**
 * 服务条款 / 隐私政策页（`/terms`、`/privacy`）。
 *
 * 内容照搬旧站 `pages/website/legal-document/index.vue`：旧站这一页本身
 * **不存正文**，只呈现标题、说明与「打开原文」；真正的文档地址来自站点配置
 * （`terms_url` / `privacy_url`），未配置时展示空态「站点暂未配置该文档地址」。
 *
 * 新后端暂无站点配置接口（见 `shared/site/constants.ts` 的说明），因此这里
 * 保留同一形态：地址常量默认空串，运营在拿到正式文档地址后填入即可，
 * 不编造条款文本。两页共用一个组件，只靠 `doc` 区分文案。
 */
export type LegalDocument = 'terms' | 'privacy'

/**
 * 外部文档地址。空串 = 未配置（与旧站初始值一致）。
 *
 * 为什么不从环境变量读：旧站是运营在后台改的，不是构建期变量；新站还没有
 * 对应接口，固定成常量至少让「改地址」只有一处。填入后请只使用 http(s)。
 */
const TERMS_URL = ''
const PRIVACY_URL = ''

const DOC_META: Record<LegalDocument, { title: string; description: string }> = {
  terms: {
    title: '服务条款',
    description: '查看平台的服务条款、使用约定与相关说明。',
  },
  privacy: {
    title: '隐私政策',
    description: '查看平台的隐私政策与个人信息处理说明。',
  },
}

/** 只允许 http/https：`javascript:` / `data:` 之类的配置错误不能变成可点链接。 */
function safeExternalUrl(raw: string): string | null {
  const text = raw.trim()
  if (text === '') return null
  try {
    const url = new URL(text)
    if (url.protocol !== 'http:' && url.protocol !== 'https:') return null
    return url.toString()
  } catch {
    return null
  }
}

/**
 * 静态页外壳：标题 + 说明 + 一条 1px 分隔线。
 *
 * 旧站是「居中卡片」；新站方向是平实，去掉卡片阴影与居中留白，
 * 直接按文档流排版，与公告/帮助正文页的阅读宽度一致。
 */
function LegalShell(props: { title: string; description: string; children: ReactNode }) {
  return (
    <div style={{ maxWidth: 760 }}>
      <Typography.Title heading={4} style={{ margin: 0 }}>
        {props.title}
      </Typography.Title>
      <Typography.Paragraph style={{ margin: '10px 0 0', color: 'var(--color-text-2)' }}>
        {props.description}
      </Typography.Paragraph>
      <div style={{ borderTop: '1px solid var(--color-border-2)', margin: '20px 0' }} />
      {props.children}
    </div>
  )
}

export function LegalPage({ doc }: { doc: LegalDocument }) {
  const navigate = useNavigate()
  const meta = DOC_META[doc]
  // 两页共用一个组件，地址按 doc 选；未配置/协议非法都收敛为 null
  const targetUrl = safeExternalUrl(doc === 'privacy' ? PRIVACY_URL : TERMS_URL)

  return (
    <LegalShell title={meta.title} description={meta.description}>
      <Space>
        {targetUrl !== null ? (
          <Button
            type="primary"
            // 外部文档新开标签：站内路由不应把访客带走，又无返回入口
            onClick={() => {
              window.open(targetUrl, '_blank', 'noopener,noreferrer')
            }}
          >
            打开原文
          </Button>
        ) : null}
        <Button
          onClick={() => {
            void navigate('/')
          }}
        >
          返回首页
        </Button>
      </Space>

      {targetUrl === null ? (
        <div style={{ marginTop: 24 }} role="status" aria-live="polite">
          <Empty description="站点暂未配置该文档地址" />
        </div>
      ) : null}
    </LegalShell>
  )
}
