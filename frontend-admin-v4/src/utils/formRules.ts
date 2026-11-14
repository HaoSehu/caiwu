/**
 * 管理端表单校验规则工厂。
 *
 * 返回结构同时满足 Arco `a-form` 的 `FieldRule` 与尚未迁移页面的 TDesign `FormRule`
 * （两者共有 required / message；Arco 用 match / minLength，TDesign 用 pattern / min）。
 * 为保证「同一份规则对象」在两端都不报类型错，这里用项目内结构化声明，
 * 不直接引用任一框架类型；规则只在 Arco 表单上实际执行。
 */
export interface FormRuleLike {
  required?: boolean;
  message?: string;
  match?: RegExp;
  minLength?: number;
}

/** 必填规则 */
export function required(message: string): FormRuleLike {
  return { required: true, message };
}

/** 手机号规则（中国大陆 11 位） */
export function phoneRule(message = '请输入正确的手机号'): FormRuleLike {
  return { match: /^1[3-9]\d{9}$/, message };
}

/** 密码规则（最少 min 位） */
export function passwordRule(min = 6, message?: string): FormRuleLike {
  return { minLength: min, message: message || `密码至少 ${min} 位` };
}

/** 组合规则工厂：返回 FormRuleLike[] */
export function composeRules(...rules: FormRuleLike[]): FormRuleLike[] {
  return rules;
}
