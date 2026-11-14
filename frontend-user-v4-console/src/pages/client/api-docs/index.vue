<template>
  <section class="client-api-docs-page">
    <h1 class="sr-only">开放 API 接入文档</h1>

    <div class="api-docs-head">
      <p class="api-docs-desc">
        开放 API 使用 API ID + API Key 的 HMAC-SHA256 签名鉴权，接口基址为
        <code class="api-docs-code">{{ apiBase }}</code
        >。本页为精简说明，密钥管理请返回
        <router-link class="api-docs-link" :to="{ name: 'ClientApiKeys' }">API 密钥</router-link> 页面。
      </p>
    </div>

    <nav class="api-docs-toc" aria-label="文档目录">
      <a v-for="section in sections" :key="section.id" :href="`#${section.id}`" class="api-docs-toc__item">
        {{ section.title }}
      </a>
    </nav>

    <article class="api-docs-body">
      <section id="auth" class="api-docs-section">
        <h2>1. 鉴权头</h2>
        <p>每个请求都要带 <code>Authorization</code> 头，格式如下：</p>
        <pre><code>Authorization: CAIWU-HMAC-SHA256 api_id=&lt;API ID&gt;, timestamp=&lt;Unix 秒&gt;, nonce=&lt;16 位随机串&gt;, signature=&lt;64 位小写 hex&gt;

Accept: application/json
Content-Type: application/json</code></pre>
        <p>
          时间戳允许与服务端相差 <strong>300 秒</strong>；同一密钥下的 nonce 在 10 分钟内不可重复使用（重复返回
          <code>40100</code> + 409）。签名不通过时统一返回 <code>签名验证失败</code>，不区分密钥不存在、已禁用、已过期、
          IP 不在白名单等真实原因——排障请查看控制台密钥状态与调用记录。
        </p>
      </section>

      <section id="signature" class="api-docs-section">
        <h2>2. 签名算法</h2>
        <p>
          把下列 7 行用 <code>\n</code> 连接成规范串（UTF-8，最后一行后不加换行），再用 API Key 作密钥做 HMAC-SHA256：
        </p>
        <pre><code>GET
/api/open/v1/services
page=1&amp;page_size=10
api.example.com
1760000000
8f3a2b19c4d5e607
e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855</code></pre>
        <ul class="api-docs-list">
          <li><strong>第 1 行</strong>：HTTP 方法，大写。</li>
          <li><strong>第 2 行</strong>：请求路径（含 <code>/api/open/v1</code>，不含域名与 query）。</li>
          <li><strong>第 3 行</strong>：query 按参数名字典序重排后重新拼接（RFC3986 编码）；无 query 时保留空行。</li>
          <li><strong>第 4 行</strong>：请求域名（小写，不含端口，例如 <code>api.example.com</code>）。</li>
          <li><strong>第 5 行</strong>：与鉴权头中相同的 timestamp。</li>
          <li><strong>第 6 行</strong>：与鉴权头中相同的 nonce。</li>
          <li><strong>第 7 行</strong>：请求原始 body 的 SHA-256 十六进制小写；GET/DELETE 无 body 时对空串求值。</li>
        </ul>
        <p>PHP 示例：</p>
        <pre><code>$body = json_encode($payload, JSON_UNESCAPED_UNICODE);
$canonical = implode("\n", [
    'POST',
    '/api/open/v1/services/123/power-actions',
    '',
    'api.example.com',
    (string) $timestamp,
    $nonce,
    hash('sha256', $body),
]);
$signature = hash_hmac('sha256', $canonical, $apiKey);</code></pre>
        <p>bash + curl 示例：</p>
        <pre><code>BODY='{"action":"reboot"}'
TS=$(date +%s)
NONCE=$(openssl rand -hex 8)
BODY_HASH=$(printf '%s' "$BODY" | openssl dgst -sha256 -hex | awk '{print $2}')
CANON=$(printf 'POST\n%s\n\n%s\n%s\n%s\n%s' '/api/open/v1/services/123/power-actions' "$HOST" "$TS" "$NONCE" "$BODY_HASH")
SIG=$(printf '%s' "$CANON" | openssl dgst -sha256 -hmac "$API_KEY" -hex | awk '{print $2}')

curl -sS -X POST "https://$HOST/api/open/v1/services/123/power-actions" \
  -H "Authorization: CAIWU-HMAC-SHA256 api_id=$API_ID, timestamp=$TS, nonce=$NONCE, signature=$SIG" \
  -H 'Content-Type: application/json' -H 'Accept: application/json' \
  --data "$BODY"</code></pre>
      </section>

      <section id="scopes" class="api-docs-section">
        <h2>3. 权限范围</h2>
        <p>创建密钥时选「只读」或「读写」两档模板，后端展开为下列 scope。缺少所需 scope 时返回 <code>40300</code>。</p>
        <t-table :data="scopeRows" :columns="scopeColumns" :pagination="null" row-key="scope" table-layout="auto" />
      </section>

      <section id="endpoints" class="api-docs-section">
        <h2>4. 接口清单</h2>
        <p>
          所有响应都使用统一信封 <code>{ code, message, data, timestamp, request_id }</code>，<code>code === 0</code>
          表示成功。
        </p>
        <t-table :data="endpointRows" :columns="endpointColumns" :pagination="null" row-key="path" table-layout="auto">
          <template #epMethod="{ row }">
            <t-tag variant="light">{{ row.method }}</t-tag>
          </template>
          <template #epPath="{ row }">
            <code class="api-docs-code">{{ row.path }}</code>
          </template>
        </t-table>
        <p class="api-docs-note">
          分页统一使用 <code>page</code> / <code>page_size</code>（上限 100），响应 <code>data</code> 为
          <code>{ list, total, page, page_size }</code>。
        </p>
      </section>

      <section id="limits" class="api-docs-section">
        <h2>5. 限流</h2>
        <ul class="api-docs-list">
          <li>每个密钥有独立的每分钟请求上限（创建时设置，默认 60，最高 600）。</li>
          <li>验签通过后才计入密钥配额；验签失败的请求不消耗配额。</li>
          <li>超限返回 <code>42900</code> 与 <code>Retry-After</code> 响应头（秒）。</li>
          <li>同一来源 IP 另有 120 次/分钟的前置保护，用于阻挡签名爆破。</li>
        </ul>
      </section>

      <section id="errors" class="api-docs-section">
        <h2>6. 错误码</h2>
        <t-table :data="errorRows" :columns="errorColumns" :pagination="null" row-key="code" table-layout="auto">
          <template #errCode="{ row }">
            <code class="api-docs-code">{{ row.code }}</code>
          </template>
        </t-table>
      </section>

      <section id="best-practices" class="api-docs-section">
        <h2>7. 最佳实践</h2>
        <ul class="api-docs-list">
          <li>API Key 只在创建时显示一次；请存入密钥管理系统，不要写进代码仓库或前端。</li>
          <li>生产环境建议配置 IP 白名单，并给密钥设置过期时间，便于定期轮换。</li>
          <li>轮换方式：新建密钥 → 切换程序 → 确认新密钥有调用记录 → 删除旧密钥。</li>
          <li>按需选择权限档位：只读即可完成对账与监控，读写仅用于运维自动化。</li>
          <li>调用记录保留 90 天，可在 API 密钥页按密钥查看。</li>
        </ul>
      </section>
    </article>
  </section>
</template>
<script setup lang="ts">
import type { PrimaryTableCol, TableRowData } from 'tdesign-vue-next';
import { computed } from 'vue';

const apiBase = computed(() => `${window.location.origin.replace(/\/+$/, '')}/api/open/v1`);

const sections = [
  { id: 'auth', title: '鉴权头' },
  { id: 'signature', title: '签名算法' },
  { id: 'scopes', title: '权限范围' },
  { id: 'endpoints', title: '接口清单' },
  { id: 'limits', title: '限流' },
  { id: 'errors', title: '错误码' },
  { id: 'best-practices', title: '最佳实践' },
];

const scopeRows = [
  { scope: 'service:read', desc: '实例列表、详情、电源状态、重装系统选项' },
  { scope: 'service:operate', desc: '开机 / 关机 / 重启 / 重置密码 / 重装系统' },
  { scope: 'network:read', desc: '安全组、安全组规则、端口转发查询' },
  { scope: 'network:write', desc: '安全组与端口转发的新建、应用、删除' },
  { scope: 'billing:read', desc: '账单、订单、余额流水查询' },
  { scope: 'key:read', desc: '本密钥自身的调用记录' },
];

const scopeColumns: PrimaryTableCol<TableRowData>[] = [
  { colKey: 'scope', title: 'scope', width: '30%' },
  { colKey: 'desc', title: '说明' },
];

const endpointRows = [
  { method: 'GET', path: '/api/open/v1/services', desc: '实例列表', scope: 'service:read' },
  { method: 'GET', path: '/api/open/v1/services/{id}', desc: '实例详情', scope: 'service:read' },
  { method: 'GET', path: '/api/open/v1/services/{id}/power-status', desc: '电源状态', scope: 'service:read' },
  {
    method: 'GET',
    path: '/api/open/v1/services/{id}/reinstallations/options',
    desc: '重装系统选项',
    scope: 'service:read',
  },
  { method: 'POST', path: '/api/open/v1/services/{id}/power-actions', desc: '电源操作', scope: 'service:operate' },
  { method: 'POST', path: '/api/open/v1/services/{id}/password-resets', desc: '重置密码', scope: 'service:operate' },
  { method: 'POST', path: '/api/open/v1/services/{id}/reinstallations', desc: '重装系统', scope: 'service:operate' },
  { method: 'GET', path: '/api/open/v1/services/{id}/security-groups', desc: '安全组列表', scope: 'network:read' },
  {
    method: 'GET',
    path: '/api/open/v1/services/{id}/security-groups/{groupId}/rules',
    desc: '安全组规则',
    scope: 'network:read',
  },
  { method: 'GET', path: '/api/open/v1/services/{id}/nat-forwardings', desc: '端口转发列表', scope: 'network:read' },
  { method: 'POST', path: '/api/open/v1/services/{id}/security-groups', desc: '新建安全组', scope: 'network:write' },
  {
    method: 'POST',
    path: '/api/open/v1/services/{id}/security-groups/{groupId}/apply',
    desc: '应用安全组',
    scope: 'network:write',
  },
  {
    method: 'DELETE',
    path: '/api/open/v1/services/{id}/security-groups/{groupId}',
    desc: '删除安全组',
    scope: 'network:write',
  },
  {
    method: 'POST',
    path: '/api/open/v1/services/{id}/security-groups/{groupId}/rules',
    desc: '新建安全组规则',
    scope: 'network:write',
  },
  {
    method: 'DELETE',
    path: '/api/open/v1/services/{id}/security-groups/{groupId}/rules/{ruleId}',
    desc: '删除安全组规则',
    scope: 'network:write',
  },
  { method: 'POST', path: '/api/open/v1/services/{id}/nat-forwardings', desc: '新建端口转发', scope: 'network:write' },
  {
    method: 'DELETE',
    path: '/api/open/v1/services/{id}/nat-forwardings/{forwardingId}',
    desc: '删除端口转发',
    scope: 'network:write',
  },
  { method: 'GET', path: '/api/open/v1/invoices', desc: '账单列表', scope: 'billing:read' },
  { method: 'GET', path: '/api/open/v1/invoices/{id}', desc: '账单详情', scope: 'billing:read' },
  { method: 'GET', path: '/api/open/v1/orders', desc: '订单列表', scope: 'billing:read' },
  { method: 'GET', path: '/api/open/v1/orders/{id}', desc: '订单详情', scope: 'billing:read' },
  { method: 'GET', path: '/api/open/v1/ledger', desc: '余额流水', scope: 'billing:read' },
  { method: 'GET', path: '/api/open/v1/call-logs', desc: '本密钥调用记录', scope: 'key:read' },
];

const endpointColumns: PrimaryTableCol<TableRowData>[] = [
  { colKey: 'method', title: '方法', cell: 'epMethod', width: '9%' },
  { colKey: 'path', title: '路径', cell: 'epPath', width: '50%' },
  { colKey: 'desc', title: '说明', width: '24%' },
  { colKey: 'scope', title: 'scope', width: '17%' },
];

const errorRows = [
  {
    code: '40100',
    http: 401,
    desc: '缺少鉴权头、时间戳过期、签名错误、api_id 不存在 / 已禁用 / 已过期 / IP 不在白名单',
  },
  { code: '40100', http: 409, desc: 'nonce 重复（请求已处理，请勿重放）' },
  { code: '40300', http: 403, desc: '该 API 密钥无权访问此接口（scope 不足）' },
  { code: '40400', http: 404, desc: '资源不存在或不属于当前账号' },
  { code: '40901', http: 409, desc: '同一实例的同类操作正在处理中，请稍后重试' },
  { code: '42200', http: 422, desc: '参数校验失败，明细在 data.errors' },
  { code: '42900', http: 429, desc: '请求过于频繁，按 Retry-After 秒数后重试' },
  { code: '50000', http: 500, desc: '服务端内部错误' },
];

const errorColumns: PrimaryTableCol<TableRowData>[] = [
  { colKey: 'code', title: '业务码', cell: 'errCode', width: '14%' },
  { colKey: 'http', title: 'HTTP', width: '10%' },
  { colKey: 'desc', title: '说明' },
];
</script>
<style scoped lang="less">
// 页面边距由布局层统一提供（桌面 20px 24px，≤991px 12px，docs/FRONTEND.md §5）；
// 根类带 client- 前缀，才能在 ≤991px 命中 theme.css 的 padding: 0 归零规则。
.client-api-docs-page {
  background: var(--td-bg-color-container);
}

.api-docs-desc {
  margin: 0;
  color: var(--td-text-color-secondary);
  line-height: 1.7;
}

.api-docs-link {
  color: var(--td-brand-color);
}

.api-docs-toc {
  display: flex;
  flex-wrap: wrap;
  gap: var(--td-comp-margin-l);
  padding: var(--td-comp-margin-l) 0;
  border-top: thin solid var(--td-component-stroke);
  border-bottom: thin solid var(--td-component-stroke);
}

.api-docs-toc__item {
  color: var(--td-text-color-secondary);
  font-size: var(--td-font-body-small);

  &:hover {
    color: var(--td-brand-color);
  }
}

.api-docs-section {
  padding: var(--td-comp-margin-xl) 0;
  border-bottom: thin solid var(--td-component-stroke);
  scroll-margin-top: var(--td-comp-size-xxl);

  &:last-child {
    border-bottom: 0;
  }

  h2 {
    margin: 0 0 var(--td-comp-margin-m);
    font-size: var(--td-font-title-medium);
  }

  p {
    margin: 0 0 var(--td-comp-margin-m);
    line-height: 1.8;
  }

  pre {
    margin: 0 0 var(--td-comp-margin-m);
    padding: var(--td-comp-margin-m);
    overflow-x: auto;
    border-radius: var(--td-radius-small);
    background: var(--td-bg-color-container-hover);
    font-size: var(--td-font-body-small);
    line-height: 1.6;
  }
}

.api-docs-list {
  margin: 0 0 var(--td-comp-margin-m);
  padding-left: 1.25rem;
  line-height: 1.9;
}

.api-docs-code {
  font-family: var(--caiwu-code-font, ui-monospace, Menlo, Consolas, monospace);
  word-break: break-all;
}

.api-docs-note {
  color: var(--td-text-color-secondary);
  font-size: var(--td-font-body-small);
}
</style>
