import { useMemo, useState } from 'react'
import { Button, InputNumber, Typography } from '@arco-design/web-react'
import { IconMinus, IconPlus } from '@arco-design/web-react/icon'

import { formatCents } from '@/shared/format/money'
import { consoleUrl } from '@/shared/site/constants'

import { SMS_PACKAGE_SKUS } from '../data'
import type { SmsPackageSku } from '../data'

const { Paragraph } = Typography

/**
 * 短信产品页（官网 `/products/sms`）。
 *
 * 结构照搬旧站 `frontend-user-v3-www/src/pages/website/sms/index.vue`：
 *   产品说明 → 资源包（横向选项）→ 规格（只读信息行）→ 购买份数 →
 *   计费与限制（FAQ 列表）→ 吸底合计条（合计在左、动作在右）。
 * 旧站还有一条 `/products/sms/:code` 详情路由（同一组件靠 code 预选），
 * 本批未迁：货架是静态数据，深链预选没有可对齐的真实编码，等接口就绪后补。
 *
 * 视觉按项目方向**重做**：平实——纯白底、1px 分隔线、无渐变/无浮卡/无发光，
 * 区块层级只靠「左侧 92px 标签列 + 右侧内容」与留白表达。
 *
 * 数据：**后端接口未实现，暂用静态数据**（见 `../data.ts` 顶部说明）。
 * 本页不发任何请求，也不伪造端点；价格是整数分，一律 `formatCents` 展示。
 * 购买动作同样没有可用接口，按钮只做「去控制台登录」的真实跳转（与旧站
 * 未登录分支一致），不在这里调用不存在的建单 API。
 */

/** 单次最多买 10 份：与旧站前端校验、旧后端下单参数口径一致。 */
const MAX_QUANTITY = 10

/** 把份数钳制到 [1, MAX_QUANTITY] 的整数；非法输入按 1 处理。 */
function clampQuantity(value: number): number {
  if (!Number.isFinite(value)) return 1
  const num = Math.floor(value)
  if (num < 1) return 1
  return Math.min(MAX_QUANTITY, num)
}

/** 计费与限制：逐字沿用旧站文案（运营口径，不在这里改写）。 */
const BILLING_FAQS: readonly { readonly question: string; readonly answer: string }[] = [
  {
    question: '怎么计费',
    answer: '每条按单价计费（长短信按拆分条数计）；先扣资源包，不足部分从账户余额按量扣除。',
  },
  {
    question: '哪些不计费',
    answer: '被防刷规则拦截、额度不足或号码非法的发送不会产生费用。',
  },
  {
    question: '签名要求',
    answer: '发送前需先申请短信签名并审核通过，未同步到上游的签名无法发送。',
  },
  {
    question: '资源包有效期',
    answer: '到期后剩余条数失效、不退款；系统会优先消耗先到期的资源包。',
  },
  {
    question: '购买流程',
    answer:
      '点击购买即创建账单并直接进入支付页；同一资源包存在同数量的待支付账单时会直接复用，不会重复建单。',
  },
]

/** 控制台短信中心：购买/续购的落点（需登录）。 */
const CONSOLE_SMS_PATH = '/client/sms'

export function SmsPage() {
  // 选中态存 code 而不是 id：code 是对外稳定标识，接口就绪后可直接由 URL 段值驱动。
  const [selectedCode, setSelectedCode] = useState<string>(
    SMS_PACKAGE_SKUS[0]?.code ?? '',
  )
  const [quantity, setQuantity] = useState<number>(1)

  const selected: SmsPackageSku | undefined = useMemo(
    () => SMS_PACKAGE_SKUS.find((sku) => sku.code === selectedCode),
    [selectedCode],
  )

  const safeQuantity = clampQuantity(quantity)
  // 金额只在整数分域相乘：不存在浮点误差
  const totalCents = selected === undefined ? 0 : selected.price_cents * safeQuantity
  const totalCount = selected === undefined ? 0 : selected.count * safeQuantity

  const loginHref = consoleUrl(
    `/client/login?redirect=${encodeURIComponent(CONSOLE_SMS_PATH)}`,
  )

  return (
    <div className="www-sms">
      <style>{PAGE_CSS}</style>

      {/* h1 视觉隐藏：购买页是配置型界面，层级由区块标签承担；
          h1 留在无障碍树与 SEO 里说明页面主题（与旧站同口径）。 */}
      <h1 className="www-sms-sr-only">短信服务 - 资源包选购与计价</h1>

      <section className="www-sms-notice" aria-label="产品说明">
        <strong className="www-sms-notice-badge">产品说明</strong>
        <Paragraph className="www-sms-notice-copy">
          购买资源包后即可通过控制台或开放 API 发送业务短信；先扣资源包，不足部分按量从余额扣费，被防刷拦截的号码不计费。
        </Paragraph>
      </section>

      {/* 资源包：横向选项块，形态对齐旧站「地区 / 可用区」选项 */}
      <div className="www-sms-row">
        <div className="www-sms-label">资源包</div>
        <div className="www-sms-content">
          {SMS_PACKAGE_SKUS.length === 0 ? (
            <Paragraph className="www-sms-static">暂无可购买的资源包，请联系客服。</Paragraph>
          ) : (
            <div className="www-sms-chips" role="group" aria-label="资源包">
              {SMS_PACKAGE_SKUS.map((sku) => {
                const active = sku.code === selectedCode
                return (
                  <Button
                    key={sku.code}
                    className="www-sms-chip"
                    type={active ? 'primary' : 'secondary'}
                    aria-pressed={active}
                    onClick={() => {
                      setSelectedCode(sku.code)
                      setQuantity(1)
                    }}
                  >
                    {sku.name}
                  </Button>
                )
              })}
            </div>
          )}
        </div>
      </div>

      {selected !== undefined ? (
        <>
          {/* 规格：随资源包切换的只读信息 */}
          <div className="www-sms-row">
            <div className="www-sms-label">规格</div>
            <div className="www-sms-content">
              <p className="www-sms-spec">
                <span>{selected.count.toLocaleString()} 条</span>
                <span>有效期 {selected.valid_days} 天</span>
                <span className="www-sms-spec-price">
                  {formatCents(selected.price_cents)} / 份
                </span>
              </p>
              {selected.description === '' ? null : (
                <Paragraph className="www-sms-spec-desc" style={{ margin: '6px 0 0' }}>
                  {selected.description}
                </Paragraph>
              )}
            </div>
          </div>

          {/* 购买份数 */}
          <div className="www-sms-row">
            <div className="www-sms-label">购买份数</div>
            <div className="www-sms-content">
              <div className="www-sms-qty">
                <Button
                  aria-label="减少一份"
                  disabled={safeQuantity <= 1}
                  icon={<IconMinus />}
                  onClick={() => {
                    setQuantity(clampQuantity(safeQuantity - 1))
                  }}
                />
                <InputNumber
                  aria-label="购买份数"
                  className="www-sms-qty-input"
                  min={1}
                  max={MAX_QUANTITY}
                  precision={0}
                  value={safeQuantity}
                  onChange={(value) => {
                    setQuantity(clampQuantity(value))
                  }}
                />
                <Button
                  aria-label="增加一份"
                  disabled={safeQuantity >= MAX_QUANTITY}
                  icon={<IconPlus />}
                  onClick={() => {
                    setQuantity(clampQuantity(safeQuantity + 1))
                  }}
                />
                <span className="www-sms-qty-hint">
                  共 {totalCount.toLocaleString()} 条短信用量
                </span>
              </div>
            </div>
          </div>
        </>
      ) : null}

      {/* 计费与限制：配置区内的说明块，标题占左标签列 */}
      <div className="www-sms-block">
        <h2 className="www-sms-block-title">计费与限制</h2>
        <dl className="www-sms-faq">
          {BILLING_FAQS.map((item) => (
            <div key={item.question} className="www-sms-faq-item">
              <dt>{item.question}</dt>
              <dd>{item.answer}</dd>
            </div>
          ))}
        </dl>
      </div>

      {/* 费用合计条：吸底，合计在左、动作在右（与旧站同一条形态） */}
      <div className="www-sms-footer">
        <div className="www-sms-footer-inner">
          <div className="www-sms-footer-main">
            <span className="www-sms-footer-label">合计</span>
            <span className="www-sms-footer-price">{formatCents(totalCents)}</span>
            {selected === undefined ? null : (
              <span className="www-sms-footer-cycle">
                {safeQuantity} 份 · {totalCount.toLocaleString()} 条
              </span>
            )}
          </div>
          <div className="www-sms-footer-actions">
            {/* 建单接口尚未实现：按钮只做「去控制台登录」的真实跳转，
                不在官网伪造下单请求。接口就绪后改为旧站的建单→收银台链路。 */}
            {selected === undefined ? (
              // 没有可选货架时给真正的 <button disabled>：带 href 的按钮渲染成
              // <a>，`disabled` 属性对链接没有约束力，会变成一个「看着禁用但能点」的假入口。
              <Button type="primary" size="large" disabled>
                暂不可购买
              </Button>
            ) : (
              <Button type="primary" size="large" href={loginHref}>
                登录后购买
              </Button>
            )}
          </div>
        </div>
      </div>
    </div>
  )
}

/**
 * 页面样式。
 *
 * 数值与旧站 `sms/index.vue` 的区块骨架保持同口径（92px 标签列、18px 行距、
 * 1px 分隔线），但**不复用**它的 SCSS 变量与吸底阴影：新站只用边框与留白。
 */
const PAGE_CSS = `
.www-sms { background: #fff; }
.www-sms-sr-only {
  position: absolute;
  width: 1px;
  height: 1px;
  padding: 0;
  margin: -1px;
  overflow: hidden;
  clip: rect(0, 0, 0, 0);
  white-space: nowrap;
  border: 0;
}

/* 产品说明条：左侧标签 + 正文，1px 边框，不用底色强调 */
.www-sms-notice {
  display: grid;
  grid-template-columns: 92px minmax(0, 1fr);
  gap: 20px;
  align-items: start;
  padding: 18px 0;
  border-bottom: 1px solid var(--color-border-2);
}
.www-sms-notice-badge { font-size: 14px; line-height: 22px; }
.www-sms-notice-copy {
  margin: 0;
  color: var(--color-text-2);
  font-size: 14px;
  line-height: 22px;
}

/* 区块行：左标签 + 右内容 */
.www-sms-row {
  display: grid;
  grid-template-columns: 92px minmax(0, 1fr);
  gap: 20px;
  padding: 18px 0;
  border-bottom: 1px solid var(--color-border-2);
}
.www-sms-label {
  color: var(--color-text-1);
  font-size: 14px;
  line-height: 32px;
  white-space: nowrap;
}
.www-sms-content { min-width: 0; }
.www-sms-static {
  display: inline-block;
  margin: 0;
  padding: 6px 0;
  color: var(--color-text-1);
  font-size: 14px;
  line-height: 22px;
}

/* 资源包选项：横向排列，窄屏自动换行 */
.www-sms-chips {
  display: flex;
  flex-wrap: wrap;
  gap: 8px;
}
.www-sms-chip { font-size: 14px; }

/* 规格行 */
.www-sms-spec {
  display: flex;
  flex-wrap: wrap;
  gap: 8px 24px;
  margin: 0;
  font-size: 14px;
  line-height: 32px;
  color: var(--color-text-1);
}
.www-sms-spec-price { font-weight: 500; }
.www-sms-spec-desc { color: var(--color-text-2); font-size: 13px; }

/* 份数步进 */
.www-sms-qty {
  display: flex;
  align-items: center;
  gap: 8px;
  flex-wrap: wrap;
}
.www-sms-qty-input { width: 88px; }
.www-sms-qty-hint {
  margin-left: 8px;
  color: var(--color-text-2);
  font-size: 13px;
}

/* 计费与限制 */
.www-sms-block {
  display: grid;
  grid-template-columns: 92px minmax(0, 1fr);
  gap: 20px;
  padding: 18px 0;
  border-bottom: 1px solid var(--color-border-2);
}
.www-sms-block-title {
  margin: 0;
  font-size: 14px;
  font-weight: 400;
  line-height: 22px;
  color: var(--color-text-1);
  white-space: nowrap;
}
.www-sms-faq { margin: 0; padding: 0; }
.www-sms-faq-item { margin: 0 0 14px; }
.www-sms-faq-item:last-child { margin-bottom: 0; }
.www-sms-faq-item dt {
  margin: 0;
  font-size: 14px;
  line-height: 22px;
  color: var(--color-text-1);
}
.www-sms-faq-item dd {
  margin: 4px 0 0;
  font-size: 14px;
  line-height: 22px;
  color: var(--color-text-2);
}

/* 吸底合计条：纯白底 + 上边框，不用阴影 */
.www-sms-footer {
  position: sticky;
  bottom: 0;
  z-index: 10;
  margin-top: 16px;
  background: #fff;
  border-top: 1px solid var(--color-border-2);
}
.www-sms-footer-inner {
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: 16px;
  padding: 14px 0;
}
.www-sms-footer-main {
  display: flex;
  align-items: baseline;
  gap: 10px;
  flex-wrap: wrap;
}
.www-sms-footer-label { font-size: 14px; color: var(--color-text-2); }
.www-sms-footer-price {
  font-size: 24px;
  font-weight: 500;
  color: var(--color-text-1);
}
.www-sms-footer-cycle { font-size: 13px; color: var(--color-text-3); }
.www-sms-footer-actions { display: flex; align-items: center; gap: 12px; }

/* 窄屏：标签列折到上方，吸底条改为两行 */
@media (max-width: 768px) {
  .www-sms-notice,
  .www-sms-row,
  .www-sms-block {
    grid-template-columns: minmax(0, 1fr);
    gap: 8px;
  }
  .www-sms-label { line-height: 22px; }
  .www-sms-footer-inner {
    flex-direction: column;
    align-items: stretch;
    gap: 12px;
  }
  .www-sms-footer-actions .arco-btn { width: 100%; }
}
`
