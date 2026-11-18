import { Typography } from '@arco-design/web-react'

import { SITE_NAME, SUPPORT_CONTACTS } from '@/shared/site/constants'

/**
 * 关于我们（`/about`）。
 *
 * 文案照搬旧站 `pages/website/about/index.vue`：
 *   关于我们 → 站名 → 一句话业务范围 → 「服务能力」与「联系方式」两栏。
 *
 * 两处按新站现状调整（都不是文案取舍）：
 *   1. 旧站的联系方式来自站点配置（客服邮箱 / 服务时间 / 官方群号）。
 *      新后端没有站点配置接口，统一读 `shared/site/constants.ts` 的
 *      `SUPPORT_CONTACTS`——与页脚同一份数据，不会出现「关于页与页脚说的不一样」。
 *   2. 旧站 hero 是渐变底 + 两栏卡片；项目方向要求平实，这里改为
 *      文字流 + 一条分隔线，两栏之间用竖线分开，不加阴影与背景。
 *
 * 缺失值整行不渲染：运营没配置的联系方式不该显示成一个空标签。
 */
export function AboutPage() {
  return (
    <div style={{ maxWidth: 880 }}>
      <Typography.Title heading={4} style={{ margin: 0 }}>
        关于我们
      </Typography.Title>

      <Typography.Title heading={3} style={{ margin: '16px 0 0' }}>
        {SITE_NAME}
      </Typography.Title>

      <Typography.Paragraph
        style={{ margin: '12px 0 0', maxWidth: 720, color: 'var(--color-text-2)', lineHeight: 1.9 }}
      >
        我们专注于云服务器、独立服务器与相关基础设施服务，提供从选型、购买、开通到运维支持的一体化体验。
      </Typography.Paragraph>

      <div
        style={{
          marginTop: 28,
          borderTop: '1px solid var(--color-border-2)',
          borderBottom: '1px solid var(--color-border-2)',
        }}
      >
        <div className="www-about-grid">
          <section className="www-about-cell">
            <Typography.Title heading={5} style={{ margin: 0 }}>
              服务能力
            </Typography.Title>
            <Typography.Paragraph style={{ margin: '10px 0 0', color: 'var(--color-text-2)', lineHeight: 1.8 }}>
              覆盖产品展示、在线购买、统一账单、自动开通、售后支持与服务控制台。
            </Typography.Paragraph>
          </section>

          <section className="www-about-cell www-about-contact">
            <Typography.Title heading={5} style={{ margin: 0 }}>
              联系方式
            </Typography.Title>
            {SUPPORT_CONTACTS.map((item) => (
              <Typography.Paragraph
                key={item.key}
                style={{ margin: '8px 0 0', color: 'var(--color-text-2)', lineHeight: 1.8 }}
              >
                {item.label}：{item.value}
              </Typography.Paragraph>
            ))}
          </section>
        </div>
      </div>

      {/*
        小屏改为上下两栏：窄屏并排会让「联系方式」被挤到不足 150px，
        行内换行后标签与值错位。只切换布局，不做别的视觉处理。
      */}
      <style>{`
.www-about-grid {
  display: grid;
  grid-template-columns: repeat(2, minmax(0, 1fr));
}
.www-about-cell {
  padding: 24px 24px 24px 0;
}
.www-about-contact {
  padding: 24px 0 24px 24px;
  border-left: 1px solid var(--color-border-2);
}
@media (max-width: 768px) {
  .www-about-grid { grid-template-columns: minmax(0, 1fr); }
  .www-about-cell,
  .www-about-contact { padding: 20px 0; }
  .www-about-contact {
    border-left: 0;
    border-top: 1px solid var(--color-border-2);
  }
}
`}</style>
    </div>
  )
}
