// 管理端 ESLint flat config（与 frontend-user-v4-console/eslint.config.js 同源）。
//
// 原 `.eslintrc.js` 是 eslintrc 时代的配置（extends airbnb-base），而本端装的是 ESLint 9，
// 只认 `eslint.config.js`。此前 `npm run lint` 直接报
// "ESLint couldn't find an eslint.config.(js|mjs|cjs) file"，
// 根 package.json 的 lint:admin-v4 与 lint-staged 也一并失效——即这条链路从未跑通过。
// 另外 airbnb-base / eslint-plugin-import 从未安装，即使降级 ESLint 也起不来。
import antfu from '@antfu/eslint-config';
import { globalIgnores } from 'eslint/config';
import prettier from 'eslint-plugin-prettier/recommended';
import simpleImportSort from 'eslint-plugin-simple-import-sort';
import vueCss from 'eslint-plugin-vue-scoped-css';
import globals from 'globals';
import typescript from 'typescript-eslint';

export default antfu(
  {
    typescript: true,
    vue: true,
    jsonc: false,
    yaml: false,
    markdown: false,
    formatters: false,
  },
  [
    ...vueCss.configs['flat/recommended'],
    prettier,
    {
      languageOptions: {
        globals: {
          ...globals.browser,
          ...globals.node,
          defineProps: 'readonly',
          defineEmits: 'readonly',
          defineExpose: 'readonly',
          defineOptions: 'readonly',
          withDefaults: 'readonly',
        },
        ecmaVersion: 2022,
        sourceType: 'module',
        parserOptions: {
          parser: typescript.parser,
          ecmaFeatures: { jsx: true },
        },
      },
      plugins: {
        'simple-import-sort': simpleImportSort,
      },
      settings: {
        'import/extensions': ['.js', '.jsx', '.ts', '.tsx'],
      },
      rules: {
        // 模板/业务代码里 console 属于正常调试输出，且本端有集中日志出口
        'no-console': 'off',
        'ts/no-explicit-any': 'off',

        // antfu 的个人风格规则：与本端既有代码风格冲突，关闭
        'antfu/top-level-function': 'off',
        'antfu/if-newline': 'off',
        'e18e/prefer-static-regex': 'off',
        // e18e 的这两条要求 Array.prototype.at / Object.hasOwn（Chrome 92~93 / Safari 15.4），
        // 超出仓库浏览器基线；esbuild 只降语法不 polyfill 内置方法，故关闭、
        // 代码走基线内等价写法。
        'e18e/prefer-array-at': 'off',
        'e18e/prefer-object-has-own': 'off',
        'n/prefer-global/process': 'off',
        'import/first': 'off',

        // 换行/缩进一律以 prettier 为准。antfu/consistent-list-newline 与 prettier 在
        // 「函数调用内嵌套对象字面量」这类结构上会互相打回（前者要求收成一行、后者要求展开），
        // 两边都开会让文件永远处于「总有一条规则不通过」的状态。
        'antfu/consistent-list-newline': 'off',

        // 下划线前缀表示「故意未使用」（如解构时丢弃的字段）
        '@typescript-eslint/no-unused-vars': ['error', { argsIgnorePattern: '^_', varsIgnorePattern: '^_' }],
        'vue/no-unused-vars': ['error', { ignorePattern: '^_' }],
        'no-unused-vars': 'off',
        '@typescript-eslint/no-use-before-define': 'off',
        'no-use-before-define': 'off',

        // 导入顺序统一交给 simple-import-sort（antfu 内置的 perfectionist 同名规则让位）
        'perfectionist/sort-imports': 'off',
        'perfectionist/sort-named-imports': 'off',
        'simple-import-sort/imports': 'error',
        'simple-import-sort/exports': 'error',
        'unused-imports/no-unused-imports': 'off',
        'unused-imports/no-unused-vars': 'off',
      },
    },
    {
      files: ['**/*.vue'],
      rules: {
        // Arco 组件一律 kebab-case（<a-button>），与模板写法一致
        'vue/component-name-in-template-casing': ['error', 'kebab-case'],
        // 事件名 kebab-case，但 `update:xxx` 是 Vue 3 的 v-model 协议，必须原样保留
        // （改成 update:model-value 会直接让 v-model 失效）。
        'vue/custom-event-name-casing': ['error', 'kebab-case', { ignores: ['update:modelValue', 'update:activeTab'] }],
        'vue/block-order': ['error', { order: ['template', 'script', 'style'] }],
        'vue/block-lang': ['error', { script: { lang: ['ts', 'tsx'] } }],
        'vue/multi-word-component-names': 'off',
        'vue/no-reserved-props': 'off',
        'vue/no-v-html': 'off',
        'vue-scoped-css/no-parsing-error': 'off',
        'vue-scoped-css/no-unused-selector': 'off',
        'vue-scoped-css/enforce-style-type': ['error', { allows: ['scoped'] }],
        'vue/padding-line-between-blocks': ['error', 'never'],
      },
    },
    {
      // scripts/ 是 Node 侧运维脚本（生产构建、e2e 托管、页面巡检），不是应用源码。
      // 它们要写 console、拼字符串、操作 playwright 的页面对象，套用浏览器/组件端的规则
      // 只会产生大量无意义告警；这里只保留「真会出事」的一类规则（未定义变量、语法错误）。
      files: ['**/scripts/**/*.{js,mjs,cjs}'],
      rules: {
        'no-console': 'off',
        'prefer-template': 'off',
        'unicorn/prefer-dom-node-text-content': 'off',
        'prettier/prettier': 'off',
        'simple-import-sort/imports': 'off',
        'ts/no-require-imports': 'off',
        // 守卫脚本用 `(^|\s)` 这类分组做「边界或空白」的语义表达，并不取捕获值；
        // 改成非捕获组或字符类会显著降低可读性，且这些脚本自身不参与业务逻辑。
        'regexp/no-unused-capturing-group': 'off',
        'regexp/prefer-character-class': 'off',
        'regexp/match-any': 'off',
      },
    },
    globalIgnores([
      '**/node_modules',
      '**/dist',
      '**/dist-e2e',
      '**/playwright-report',
      '**/test-results',
      // 页面巡检产物（截图 + 报告），跑完 page-audit-visual 后会让 lint 扫到二进制
      '**/page-audit-visual',
      '**/page-audit-shots',
      '**/page-audit-report.json',
      'public/**',
      'components.d.ts',
    ]),
  ],
);
