import { Input, InputNumber, Radio, Select, Space, Switch, Typography } from '@arco-design/web-react'

import type { ConfigValue } from '../api'
import type { ConfigField, ConfigFormValues } from '../config'

/**
 * 商品配置项表单（受控）。
 *
 * 刻意**不用 `Form`**：字段来自后端 `config_schema`（形态不固定），
 * 用 `Form.Item` + 动态 `field` 会把类型推断拖成 `any`（违反 strict + 禁 any）。
 * 这里每个字段自己渲染 label + 控件，值由页面统一持有，逻辑更直白。
 *
 * 只支持四种最小控件：单选 / 数字 / 文本 / 开关。
 * 复杂控件（联动、多选组合）不在官网做——官网是「选择周期与配置 → 跳用户中心」，
 * 精细配置留给用户中心的下单页。
 */
export function ConfigForm({
  fields,
  values,
  disabled,
  onChange,
}: {
  fields: readonly ConfigField[]
  values: ConfigFormValues
  disabled?: boolean
  onChange: (key: string, value: ConfigValue) => void
}) {
  if (fields.length === 0) {
    return (
      <Typography.Text type="secondary">
        该商品没有可选配置，选择周期后即可前往用户中心下单。
      </Typography.Text>
    )
  }

  return (
    <div style={{ display: 'flex', flexDirection: 'column', gap: 16 }}>
      {fields.map((field) => (
        <div key={field.key} style={{ display: 'flex', flexDirection: 'column', gap: 6 }}>
          <label style={{ fontSize: 13, color: 'var(--color-text-2)' }}>
            {field.label}
            {field.required && <span style={{ color: 'rgb(var(--red-6))', marginLeft: 4 }}>*</span>}
          </label>

          {renderControl(field, values[field.key], disabled === true, onChange)}

          {field.help && (
            <span style={{ fontSize: 12, color: 'var(--color-text-3)' }}>{field.help}</span>
          )}
        </div>
      ))}
    </div>
  )
}

function renderControl(
  field: ConfigField,
  value: ConfigValue | undefined,
  disabled: boolean,
  onChange: (key: string, value: ConfigValue) => void,
) {
  switch (field.kind) {
    case 'select':
      return field.options.length <= 4 ? (
        <Radio.Group
          type="button"
          value={typeof value === 'string' ? value : ''}
          disabled={disabled}
          onChange={(next: unknown) => {
            if (typeof next === 'string') onChange(field.key, next)
          }}
          options={field.options.map((o) => ({ label: o.label, value: o.value }))}
        />
      ) : (
        <Select
          value={typeof value === 'string' ? value : ''}
          disabled={disabled}
          style={{ maxWidth: 320 }}
          options={field.options.map((o) => ({ label: o.label, value: o.value }))}
          onChange={(next: unknown) => {
            if (typeof next === 'string') onChange(field.key, next)
          }}
        />
      )

    case 'number':
      return (
        <Space size={8}>
          <InputNumber
            value={typeof value === 'number' ? value : undefined}
            {...(field.min !== undefined ? { min: field.min } : {})}
            {...(field.max !== undefined ? { max: field.max } : {})}
            disabled={disabled}
            style={{ width: 160 }}
            onChange={(next: number) => {
              if (typeof next === 'number' && Number.isFinite(next)) {
                onChange(field.key, next)
              }
            }}
          />
          {field.unit && <span style={{ color: 'var(--color-text-3)' }}>{field.unit}</span>}
        </Space>
      )

    case 'boolean':
      return (
        <Switch
          checked={value === true}
          disabled={disabled}
          onChange={(next: boolean) => {
            onChange(field.key, next)
          }}
        />
      )

    case 'text':
    default:
      return (
        <Input
          value={typeof value === 'string' ? value : ''}
          disabled={disabled}
          style={{ maxWidth: 320 }}
          onChange={(next: string) => {
            onChange(field.key, next)
          }}
        />
      )
  }
}
