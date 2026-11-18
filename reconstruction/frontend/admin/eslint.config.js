import js from '@eslint/js'
import tseslint from 'typescript-eslint'
import reactHooks from 'eslint-plugin-react-hooks'

export default tseslint.config(
  { ignores: ['dist', 'node_modules', 'vite.config.ts'] },
  js.configs.recommended,
  ...tseslint.configs.strictTypeChecked,
  ...tseslint.configs.stylisticTypeChecked,
  {
    languageOptions: {
      parserOptions: {
        projectService: true,
        tsconfigRootDir: import.meta.dirname,
      },
    },
    plugins: {
      'react-hooks': reactHooks,
    },
    rules: {
      ...reactHooks.configs.recommended.rules,

      // 硬约束（执行卡 §四）：金额禁浮点
      'no-restricted-globals': [
        'error',
        { name: 'parseFloat', message: '金额禁用浮点；用 shared/format/money.ts 的整数运算' },
      ],
      'no-restricted-properties': [
        'error',
        { property: 'toFixed', message: '金额禁用 toFixed；用 shared/format/money.ts' },
      ],

      // 禁 any（strictTypeChecked 已包含大部分，这里明确禁止显式 any）
      '@typescript-eslint/no-explicit-any': 'error',
      // 允许 void 返回的 promise 被显式丢弃（如 fire-and-forget 的 Message.error）
      '@typescript-eslint/no-floating-promises': ['error', { ignoreVoid: true }],
      // 模板字符串里允许数字（日志与文案常见）
      '@typescript-eslint/restrict-template-expressions': [
        'error',
        { allowNumber: true, allowBoolean: true },
      ],
    },
  },
)
