---
status: current
updated: 2026-11-22
owner: docs-governance
---

# Nginx 网关规范

## 路由分流

```
/api/v1/*  →  Go API   (127.0.0.1:8080)
/api/v2/*  →  Laravel   (迁移中，逐步下线)
/*         →  Vue 静态资源（三端）
```

**硬规则**
- `/api/v1/` 必须转发到 Go，**不得**回退到 PHP
- 未迁移的 `/api/v2/` 继续走 Laravel，直到对应模块切换
- 静态资源必须带内容哈希，且长缓存

## 反向代理

```nginx
location /api/v1/ {
    proxy_pass http://127.0.0.1:8080;
    proxy_http_version 1.1;
    proxy_set_header Host              $host;
    proxy_set_header X-Real-IP         $remote_addr;
    proxy_set_header X-Forwarded-For   $proxy_add_x_forwarded_for;
    proxy_set_header X-Forwarded-Proto $scheme;
    proxy_set_header X-Request-Id      $request_id;

    proxy_connect_timeout 5s;
    proxy_send_timeout    60s;
    proxy_read_timeout    60s;
}
```

- `X-Forwarded-For` 必须传，否则限流与审计拿不到真实 IP
- `X-Request-Id` 用于全链路追踪，Go 侧会透传到日志

## 静态资源

```nginx
location /assets/ {
    expires 1y;
    add_header Cache-Control "public, immutable";
}
location / {
    try_files $uri $uri/ /index.html;   # SPA 路由回退
}
```

## 超时

| 场景 | 建议值 |
| --- | --- |
| connect | 5s |
| read（普通 API） | 60s |
| read（导出/报表） | 300s |
| WebSocket/VNC | 3600s，且 `proxy_buffering off` |

## 压缩与缓冲

- `gzip on`，至少覆盖 `application/json` 与 `text/*`
- 大响应体需 `proxy_buffering on` + 足够 `proxy_buffers`

## 安全

- 不暴露 `server_tokens`
- 生产必须 HTTPS，`HSTS` 开启
- 管理端 `/admin` 建议限制来源 IP
- 限制请求体大小（`client_max_body_size`）

## 变更流程

1. 改配置
2. `nginx -t` 验证语法
3. `nginx -s reload`（平滑重载，不中断连接）
4. 观察 5 分钟错误率

<!-- TODO: 待人工确认：实际 Nginx 配置文件路径、是否有多层网关（CDN/WAF） -->
