import { Card, Tabs } from '@arco-design/web-react'

import { BindEmailForm } from '../components/BindEmailForm'
import { BindPhoneForm } from '../components/BindPhoneForm'
import { ChangePasswordForm } from '../components/ChangePasswordForm'
import { ProfileSummary } from '../components/ProfileSummary'

/** 安全设置可用的标签页。 */
type SecurityTab = 'password' | 'phone' | 'email'

/**
 * 安全设置页。
 *
 * 三段互相独立（改密码 / 换绑手机 / 换绑邮箱），用标签页分开：
 * 三个表单字段高度相似（都要当前密码），并排展示会让人点错提交按钮。
 *
 * 切换标签用 `activeTab` 受控 + `destroyOnHide`：未激活的表单被卸载，
 * 切回来是干净状态——避免「在手机页填了一半，切到邮箱页提交」这种串台。
 */
export function SecuritySettingsPage() {
  return (
    <div style={{ display: 'flex', flexDirection: 'column', gap: 16 }}>
      <ProfileSummary />
      <Card title="安全设置">
        <Tabs defaultActiveTab="password" destroyOnHide>
          <Tabs.TabPane key="password" title="修改密码">
            <ChangePasswordForm />
          </Tabs.TabPane>
          <Tabs.TabPane key="phone" title="换绑手机">
            <BindPhoneForm />
          </Tabs.TabPane>
          <Tabs.TabPane key="email" title="换绑邮箱">
            <BindEmailForm />
          </Tabs.TabPane>
        </Tabs>
      </Card>
    </div>
  )
}

/** 供路由/文档引用的标签名（避免字符串在别处重复硬编码）。 */
export const SECURITY_TABS: readonly SecurityTab[] = ['password', 'phone', 'email']
