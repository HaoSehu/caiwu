import type { ConfigValue } from './api'

/**
 * 商品配置项（`config_schema`）的防御式解析。
 *
 * 背景：`config_schema` 在 OpenAPI 里是 `additionalProperties: true`（形态不固定），
 * 后端目前也直接透出库里的 JSON。因此这里**不信任任何形状**：
 *   - 不认识的结构一律丢弃，不猜测、不崩溃；
 *   - 解析结果为空时页面退回「仅选择周期」，仍可正常下单；
 *   - 只支持四种最小输入类型（单选 / 数字 / 文本 / 开关），复杂控件不在官网做。
 *
 * 支持的两种外形（其余忽略）：
 *   1. `{ "fields": [ {key,label,type,...}, ... ] }`
 *   2. `{ "key1": {...}, "key2": {...} }` —— 键即字段名
 * 单个字段描述也可写成标量默认值（`"region": "hk"`），此时按文本字段处理。
 */

/** 配置项类型。 */
export type ConfigFieldKind = 'select' | 'number' | 'text' | 'boolean'

export interface ConfigOption {
  value: string
  label: string
}

export interface ConfigField {
  key: string
  label: string
  kind: ConfigFieldKind
  options: ConfigOption[]
  /** 默认值（类型与 kind 对应） */
  defaultValue: ConfigValue
  min?: number
  max?: number
  unit?: string
  required: boolean
  help?: string
}

/** 表单值集合：字段名 → 标量。 */
export type ConfigFormValues = Record<string, ConfigValue>

const MAX_FIELDS = 20
const MAX_OPTIONS = 100
const MAX_KEY_LENGTH = 64

function isPlainObject(v: unknown): v is Record<string, unknown> {
  return typeof v === 'object' && v !== null && !Array.isArray(v)
}

function asString(v: unknown): string | undefined {
  return typeof v === 'string' && v.trim() !== '' ? v.trim() : undefined
}

function asNumber(v: unknown): number | undefined {
  return typeof v === 'number' && Number.isFinite(v) ? v : undefined
}

function asBoolean(v: unknown): boolean | undefined {
  return typeof v === 'boolean' ? v : undefined
}

function parseOptions(raw: unknown): ConfigOption[] {
  if (!Array.isArray(raw)) return []
  const out: ConfigOption[] = []
  for (const item of raw.slice(0, MAX_OPTIONS)) {
    if (typeof item === 'string' || typeof item === 'number') {
      out.push({ value: String(item), label: String(item) })
      continue
    }
    if (!isPlainObject(item)) continue
    const value = item.value ?? item.id ?? item.key
    if (typeof value !== 'string' && typeof value !== 'number') continue
    const label = asString(item.label) ?? asString(item.name) ?? String(value)
    out.push({ value: String(value), label })
  }
  return out
}

/** 由描述对象推断类型（显式 `type` 优先，其次看有无 options）。 */
function inferKind(raw: Record<string, unknown>, options: ConfigOption[]): ConfigFieldKind {
  const declared = asString(raw.type)?.toLowerCase()
  switch (declared) {
    case 'select':
    case 'enum':
    case 'radio':
      return 'select'
    case 'number':
    case 'integer':
    case 'int':
      return 'number'
    case 'boolean':
    case 'bool':
    case 'switch':
      return 'boolean'
    case 'text':
    case 'string':
      return 'text'
    default:
      break
  }
  if (options.length > 0) return 'select'
  const def = raw.default ?? raw.value
  if (typeof def === 'boolean') return 'boolean'
  if (typeof def === 'number') return 'number'
  return 'text'
}

function parseField(key: string, raw: unknown): ConfigField | null {
  if (key === '' || key.length > MAX_KEY_LENGTH) return null

  // 标量简写：键即字段名，值即默认值
  if (typeof raw === 'string' || typeof raw === 'number' || typeof raw === 'boolean') {
    return {
      key,
      label: key,
      kind: typeof raw === 'boolean' ? 'boolean' : typeof raw === 'number' ? 'number' : 'text',
      options: [],
      defaultValue: raw,
      required: false,
    }
  }

  if (!isPlainObject(raw)) return null

  const options = parseOptions(raw.options ?? raw.enum ?? raw.choices)
  const kind = inferKind(raw, options)
  const label = asString(raw.label) ?? asString(raw.title) ?? key
  const unit = asString(raw.unit) ?? asString(raw.suffix)
  const help = asString(raw.help) ?? asString(raw.description)
  const min = asNumber(raw.min ?? raw.minimum)
  const max = asNumber(raw.max ?? raw.maximum)
  const required = raw.required === true

  let defaultValue: ConfigValue
  switch (kind) {
    case 'boolean':
      defaultValue = asBoolean(raw.default) ?? false
      break
    case 'number': {
      const n = asNumber(raw.default)
      defaultValue = n ?? (min !== undefined && Number.isInteger(min) ? min : 1)
      break
    }
    case 'select': {
      const def = raw.default
      const defText = typeof def === 'string' || typeof def === 'number' ? String(def) : ''
      const match = options.find((o) => o.value === defText)
      defaultValue = match?.value ?? options[0]?.value ?? ''
      break
    }
    default:
      defaultValue = asString(raw.default) ?? ''
      break
  }

  return {
    key,
    label,
    kind,
    options,
    defaultValue,
    ...(min !== undefined ? { min } : {}),
    ...(max !== undefined ? { max } : {}),
    ...(unit !== undefined ? { unit } : {}),
    ...(help !== undefined ? { help } : {}),
    required,
  }
}

/**
 * 解析配置项列表。
 *
 * 永远返回数组（可能为空）：解析失败不是错误，产品仍可按周期下单。
 */
export function parseConfigFields(schema: unknown): ConfigField[] {
  if (!isPlainObject(schema)) return []

  const list = Array.isArray(schema.fields) ? schema.fields : null
  const fields: ConfigField[] = []

  if (list) {
    for (const item of list.slice(0, MAX_FIELDS)) {
      if (!isPlainObject(item)) continue
      const key = asString(item.key) ?? asString(item.name) ?? asString(item.field)
      if (!key) continue
      const field = parseField(key, item)
      if (field) fields.push(field)
    }
    return fields
  }

  for (const [key, value] of Object.entries(schema).slice(0, MAX_FIELDS)) {
    const field = parseField(key, value)
    if (field) fields.push(field)
  }
  return fields
}

/** 由字段定义生成初始表单值。 */
export function initialConfigValues(fields: readonly ConfigField[]): ConfigFormValues {
  const values: ConfigFormValues = {}
  for (const field of fields) values[field.key] = field.defaultValue
  return values
}

/** 表单值 → 询价/下单用的 `config`（只保留已定义字段的标量）。 */
export function toConfigPayload(
  fields: readonly ConfigField[],
  values: ConfigFormValues,
): Record<string, ConfigValue> {
  const out: Record<string, ConfigValue> = {}
  for (const field of fields) {
    const value = values[field.key]
    if (value === undefined) continue
    if (field.kind === 'number') {
      if (typeof value === 'number' && Number.isFinite(value)) out[field.key] = value
      continue
    }
    if (field.kind === 'boolean') {
      if (typeof value === 'boolean') out[field.key] = value
      continue
    }
    if (typeof value === 'string' && value !== '') out[field.key] = value
  }
  return out
}

/** 必填字段是否都已填写（返回第一个缺失字段的标签，便于提示）。 */
export function firstMissingField(
  fields: readonly ConfigField[],
  values: ConfigFormValues,
): ConfigField | null {
  for (const field of fields) {
    if (!field.required) continue
    const value = values[field.key]
    if (value === undefined || value === '') return field
  }
  return null
}
