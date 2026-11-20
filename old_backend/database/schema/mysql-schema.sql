/*!40103 SET @OLD_TIME_ZONE=@@TIME_ZONE */;
/*!40103 SET TIME_ZONE='+00:00' */;
/*!40014 SET @OLD_UNIQUE_CHECKS=@@UNIQUE_CHECKS, UNIQUE_CHECKS=0 */;
/*!40014 SET @OLD_FOREIGN_KEY_CHECKS=@@FOREIGN_KEY_CHECKS, FOREIGN_KEY_CHECKS=0 */;
/*!40101 SET @OLD_SQL_MODE=@@SQL_MODE, SQL_MODE='NO_AUTO_VALUE_ON_ZERO' */;
/*!40111 SET @OLD_SQL_NOTES=@@SQL_NOTES, SQL_NOTES=0 */;

DROP TABLE IF EXISTS `account_transactions`;
/*!40101 SET @saved_cs_client     = @@character_set_client */;
/*!50503 SET character_set_client = utf8mb4 */;
CREATE TABLE `account_transactions` (
  `id` bigint unsigned NOT NULL AUTO_INCREMENT COMMENT '账户流水自增主键',
  `user_id` bigint unsigned NOT NULL COMMENT '所属用户ID',
  `account_type` varchar(30) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci NOT NULL COMMENT '账户类型：cash/credit/referral 等',
  `event_type` varchar(30) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci NOT NULL COMMENT '流水事件类型：recharge/consume/refund/adjust/reward_frozen/reward_released 等',
  `change_amount` decimal(12,2) NOT NULL DEFAULT '0.00' COMMENT '本次变动金额，收入为正、支出为负',
  `currency` varchar(3) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci NOT NULL DEFAULT 'CNY' COMMENT '币种，固定 CNY',
  `balance_after` decimal(12,2) NOT NULL DEFAULT '0.00' COMMENT '本次变动后的账户余额',
  `source_type` varchar(30) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci DEFAULT NULL COMMENT '业务来源类型，如 invoice/payment/referral_withdrawal',
  `source_id` bigint unsigned DEFAULT NULL COMMENT '业务来源ID',
  `origin_type` varchar(30) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci DEFAULT NULL COMMENT '原始触发对象类型，用于跨域追踪',
  `origin_id` bigint unsigned DEFAULT NULL COMMENT '原始触发对象ID',
  `remark` varchar(255) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci DEFAULT NULL COMMENT '流水备注',
  `operator` varchar(50) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci DEFAULT NULL COMMENT '操作人快照',
  `trace_id` varchar(64) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci DEFAULT NULL COMMENT '链路追踪号',
  `created_at` timestamp NULL DEFAULT NULL COMMENT '创建时间',
  `updated_at` timestamp NULL DEFAULT NULL COMMENT '更新时间',
  PRIMARY KEY (`id`),
  KEY `account_transactions_user_account_created_idx` (`user_id`,`account_type`,`created_at`,`id`),
  KEY `account_transactions_user_event_created_idx` (`user_id`,`event_type`,`created_at`),
  KEY `account_transactions_origin_idx` (`origin_type`,`origin_id`),
  KEY `account_transactions_trace_id_idx` (`trace_id`),
  KEY `account_transactions_created_at_idx` (`created_at`),
  KEY `account_transactions_source_idx` (`source_type`,`source_id`),
  CONSTRAINT `fk_stage2_account_transactions_user_id` FOREIGN KEY (`user_id`) REFERENCES `users` (`id`) ON DELETE RESTRICT
) ENGINE=InnoDB AUTO_INCREMENT=1805 DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci COMMENT='账户流水表，记录现金账户、授信账户、推荐奖励账户的每一次余额变化';
/*!40101 SET character_set_client = @saved_cs_client */;

DROP TABLE IF EXISTS `activity_logs`;
/*!40101 SET @saved_cs_client     = @@character_set_client */;
/*!50503 SET character_set_client = utf8mb4 */;
CREATE TABLE `activity_logs` (
  `id` bigint unsigned NOT NULL AUTO_INCREMENT,
  `event_id` varchar(40) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci DEFAULT NULL,
  `stream` varchar(20) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci DEFAULT NULL,
  `actor_type` varchar(20) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci NOT NULL DEFAULT 'system' COMMENT '操作者类型: admin, client, system, sub_account',
  `actor_id` bigint unsigned DEFAULT NULL COMMENT '操作者ID',
  `actor_name` varchar(100) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci NOT NULL DEFAULT '' COMMENT '操作者名称快照',
  `module` varchar(50) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci NOT NULL COMMENT '模块: invoice, order, service, user, product, ticket, coupon, system',
  `action` varchar(100) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci NOT NULL COMMENT '动作描述: create, pay, refund, suspend, terminate 等',
  `description` text CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci NOT NULL COMMENT '可读描述',
  `subject_type` varchar(50) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci DEFAULT NULL COMMENT '关联对象类型: invoice, service, order, user, ticket',
  `subject_id` bigint unsigned DEFAULT NULL COMMENT '关联对象ID',
  `context` json DEFAULT NULL COMMENT '附加结构化上下文',
  `ip_address` varchar(45) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci DEFAULT NULL,
  `trace_id` varchar(64) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci DEFAULT NULL,
  `created_at` timestamp NULL DEFAULT NULL,
  `updated_at` timestamp NULL DEFAULT NULL,
  `context_status` smallint unsigned GENERATED ALWAYS AS ((case when regexp_like(json_unquote(json_extract(`context`,_utf8mb4'$.status')),_utf8mb4'^[0-9]{1,5}$') then cast(json_unquote(json_extract(`context`,_utf8mb4'$.status')) as unsigned) else NULL end)) STORED COMMENT '从 context.status 解析的 HTTP 状态码（生成列，供索引过滤）',
  `context_request_id` varchar(64) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci GENERATED ALWAYS AS (left(json_unquote(json_extract(`context`,_utf8mb4'$.request_id')),64)) STORED COMMENT '从 context.request_id 解析的链路标识（生成列，截断 64）',
  PRIMARY KEY (`id`),
  UNIQUE KEY `activity_logs_event_id_unique` (`event_id`),
  KEY `activity_logs_module_action_index` (`module`,`action`),
  KEY `activity_logs_subject_type_subject_id_index` (`subject_type`,`subject_id`),
  KEY `activity_logs_created_at_index` (`created_at`),
  KEY `activity_logs_actor_id_index` (`actor_id`),
  KEY `activity_logs_stream_created_at_index` (`stream`,`created_at`),
  KEY `activity_logs_trace_id_index` (`trace_id`),
  KEY `activity_logs_context_status_idx` (`context_status`),
  KEY `activity_logs_context_request_id_idx` (`context_request_id`)
) ENGINE=InnoDB AUTO_INCREMENT=1192814 DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci COMMENT='操作审计流水表，按事件记录管理员、客户与系统的业务操作及上下文';
/*!40101 SET character_set_client = @saved_cs_client */;

DROP TABLE IF EXISTS `admin_login_logs`;
/*!40101 SET @saved_cs_client     = @@character_set_client */;
/*!50503 SET character_set_client = utf8mb4 */;
CREATE TABLE `admin_login_logs` (
  `id` bigint unsigned NOT NULL AUTO_INCREMENT,
  `admin_user_id` bigint unsigned DEFAULT NULL COMMENT '管理员ID；未知账号为 NULL',
  `username` varchar(64) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci NOT NULL COMMENT '登录时输入的账号快照',
  `nickname` varchar(64) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci NOT NULL DEFAULT '' COMMENT '昵称快照；未知账号存当时输入的账号',
  `role_name` varchar(64) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci NOT NULL DEFAULT '' COMMENT '角色名称快照',
  `status` tinyint unsigned NOT NULL DEFAULT '0' COMMENT '登录结果: 1成功, 0失败',
  `failure_reason` varchar(32) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci NOT NULL DEFAULT '' COMMENT '失败原因: invalid_credentials, account_disabled',
  `client_ip` varchar(45) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci NOT NULL DEFAULT '' COMMENT '客户端IP',
  `browser` varchar(64) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci NOT NULL DEFAULT '' COMMENT '浏览器归纳结果',
  `operating_system` varchar(64) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci NOT NULL DEFAULT '' COMMENT '操作系统归纳结果',
  `logged_at` datetime NOT NULL COMMENT '登录尝试时间',
  `created_at` timestamp NULL DEFAULT NULL,
  `updated_at` timestamp NULL DEFAULT NULL,
  PRIMARY KEY (`id`),
  KEY `admin_login_logs_logged_at_id_index` (`logged_at`,`id`),
  KEY `admin_login_logs_admin_user_logged_at_index` (`admin_user_id`,`logged_at`),
  KEY `admin_login_logs_client_ip_logged_at_index` (`client_ip`,`logged_at`),
  KEY `admin_login_logs_status_logged_at_index` (`status`,`logged_at`)
) ENGINE=InnoDB AUTO_INCREMENT=53 DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci COMMENT='管理员登录尝试审计表，保留昵称、角色快照与失败原因、客户端环境';
/*!40101 SET character_set_client = @saved_cs_client */;

DROP TABLE IF EXISTS `admin_user_roles`;
/*!40101 SET @saved_cs_client     = @@character_set_client */;
/*!50503 SET character_set_client = utf8mb4 */;
CREATE TABLE `admin_user_roles` (
  `id` bigint unsigned NOT NULL AUTO_INCREMENT,
  `admin_user_id` bigint unsigned NOT NULL,
  `role_id` bigint unsigned NOT NULL,
  PRIMARY KEY (`id`),
  UNIQUE KEY `admin_user_roles_admin_role_unique` (`admin_user_id`,`role_id`),
  KEY `admin_user_roles_role_id_idx` (`role_id`),
  CONSTRAINT `fk_stage2_admin_user_roles_admin_user_id` FOREIGN KEY (`admin_user_id`) REFERENCES `admin_users` (`id`) ON DELETE CASCADE,
  CONSTRAINT `fk_stage2_admin_user_roles_role_id` FOREIGN KEY (`role_id`) REFERENCES `roles` (`id`) ON DELETE RESTRICT
) ENGINE=InnoDB AUTO_INCREMENT=406 DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci COMMENT='管理员角色关联表，一行一条管理员与角色的绑定';
/*!40101 SET character_set_client = @saved_cs_client */;

DROP TABLE IF EXISTS `admin_users`;
/*!40101 SET @saved_cs_client     = @@character_set_client */;
/*!50503 SET character_set_client = utf8mb4 */;
CREATE TABLE `admin_users` (
  `id` bigint unsigned NOT NULL AUTO_INCREMENT,
  `username` varchar(50) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci NOT NULL COMMENT '管理员登录账号，全局唯一',
  `password` varchar(255) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci NOT NULL COMMENT '登录密码哈希（框架 hashed 转换）',
  `mfa_secret` varchar(512) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci DEFAULT NULL COMMENT '双因素认证 TOTP 密钥密文，未绑定为 NULL',
  `mfa_enabled_at` timestamp NULL DEFAULT NULL COMMENT '双因素认证启用时间，NULL 表示未启用',
  `mfa_recovery_codes` json DEFAULT NULL COMMENT '恢复码哈希数组（JSON），仅存 Hash 结果',
  `role_id` bigint unsigned NOT NULL COMMENT '所属管理员角色ID',
  `nickname` varchar(50) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci DEFAULT NULL COMMENT '显示昵称',
  `status` tinyint NOT NULL DEFAULT '1' COMMENT '0=禁用 1=正常',
  `last_login_at` timestamp NULL DEFAULT NULL COMMENT '最近一次登录成功时间',
  `last_login_ip` varchar(45) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci DEFAULT NULL COMMENT '最近一次登录IP',
  `created_at` timestamp NULL DEFAULT NULL,
  `updated_at` timestamp NULL DEFAULT NULL,
  `email` varchar(100) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci DEFAULT NULL COMMENT '联系邮箱',
  PRIMARY KEY (`id`),
  UNIQUE KEY `admin_users_username_unique` (`username`),
  KEY `admin_users_role_id_index` (`role_id`),
  KEY `admin_users_email_index` (`email`),
  CONSTRAINT `fk_stage2_admin_users_role_id` FOREIGN KEY (`role_id`) REFERENCES `roles` (`id`) ON DELETE RESTRICT
) ENGINE=InnoDB AUTO_INCREMENT=335 DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci COMMENT='管理员账号表，记录登录凭据、MFA 密钥、启用状态与最近登录信息';
/*!40101 SET character_set_client = @saved_cs_client */;

DROP TABLE IF EXISTS `api_call_logs`;
/*!40101 SET @saved_cs_client     = @@character_set_client */;
/*!50503 SET character_set_client = utf8mb4 */;
CREATE TABLE `api_call_logs` (
  `id` bigint unsigned NOT NULL AUTO_INCREMENT,
  `api_key_id` bigint unsigned NOT NULL COMMENT '调用的 API 密钥主键',
  `user_id` bigint unsigned NOT NULL COMMENT '密钥归属客户用户主键',
  `method` char(8) COLLATE utf8mb4_unicode_ci NOT NULL COMMENT 'HTTP 方法，如 GET、POST、DELETE',
  `path` varchar(120) COLLATE utf8mb4_unicode_ci NOT NULL COMMENT '请求路径，不含域名与 query 串',
  `status` smallint NOT NULL COMMENT 'HTTP 响应状态码',
  `business_code` int NOT NULL DEFAULT '0' COMMENT '响应信封中的业务码 code，0 表示成功',
  `ip_address` varchar(45) COLLATE utf8mb4_unicode_ci NOT NULL COMMENT '客户端 IP，兼容 IPv6 最长 45 字符',
  `duration_ms` int unsigned NOT NULL DEFAULT '0' COMMENT '服务端处理耗时（毫秒）',
  `request_id` varchar(64) COLLATE utf8mb4_unicode_ci NOT NULL DEFAULT '' COMMENT '响应信封与响应头同源的链路标识',
  `created_at` datetime NOT NULL COMMENT '调用落库时间',
  PRIMARY KEY (`id`),
  KEY `api_call_logs_api_key_id_index` (`api_key_id`) /*!80000 INVISIBLE */,
  KEY `api_call_logs_user_id_index` (`user_id`) /*!80000 INVISIBLE */,
  KEY `api_call_logs_key_time_index` (`api_key_id`,`created_at`),
  KEY `api_call_logs_user_time_index` (`user_id`,`created_at`)
) ENGINE=InnoDB AUTO_INCREMENT=36 DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci COMMENT='开放 API 调用记录表，仅记录请求元信息与业务码，不保存请求体';
/*!40101 SET character_set_client = @saved_cs_client */;

DROP TABLE IF EXISTS `api_keys`;
/*!40101 SET @saved_cs_client     = @@character_set_client */;
/*!50503 SET character_set_client = utf8mb4 */;
CREATE TABLE `api_keys` (
  `id` bigint unsigned NOT NULL AUTO_INCREMENT,
  `user_id` bigint unsigned NOT NULL COMMENT '归属客户用户主键',
  `name` varchar(50) COLLATE utf8mb4_unicode_ci NOT NULL COMMENT '密钥名称，用户自定义的可读标识',
  `api_id` char(20) COLLATE utf8mb4_unicode_ci NOT NULL COMMENT '对外公开的 API ID，形如 AKID + 16 位 base62',
  `secret_ciphertext` varchar(512) COLLATE utf8mb4_unicode_ci NOT NULL COMMENT 'API Key 明文的加密密文，签名校验需解密，禁止哈希或回显',
  `secret_hint` char(4) COLLATE utf8mb4_unicode_ci NOT NULL COMMENT 'API Key 末 4 位，仅用于控制台列表提示',
  `scopes` json NOT NULL COMMENT '授权范围枚举数组，如 service:read、network:write',
  `allowed_ips` text COLLATE utf8mb4_unicode_ci COMMENT 'IP 白名单，换行或逗号分隔，空表示不限制',
  `rate_limit_per_minute` smallint unsigned NOT NULL DEFAULT '60' COMMENT '每密钥每分钟请求上限，服务端会再夹到全局上限',
  `expires_at` datetime DEFAULT NULL COMMENT '过期时间，空表示长期有效',
  `last_used_at` datetime DEFAULT NULL COMMENT '最近一次验签成功调用时间',
  `last_used_ip` varchar(45) COLLATE utf8mb4_unicode_ci DEFAULT NULL COMMENT '最近一次验签成功调用的客户端 IP',
  `disabled_at` datetime DEFAULT NULL COMMENT '禁用时间，空表示启用中',
  `created_at` timestamp NULL DEFAULT NULL,
  `updated_at` timestamp NULL DEFAULT NULL,
  PRIMARY KEY (`id`),
  UNIQUE KEY `api_keys_api_id_unique` (`api_id`),
  KEY `api_keys_user_id_index` (`user_id`)
) ENGINE=InnoDB AUTO_INCREMENT=3 DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci COMMENT='用户开放 API 密钥表，保存签名校验所需密文与授权、限流、有效期配置';
/*!40101 SET character_set_client = @saved_cs_client */;

DROP TABLE IF EXISTS `approval_requests`;
/*!40101 SET @saved_cs_client     = @@character_set_client */;
/*!50503 SET character_set_client = utf8mb4 */;
CREATE TABLE `approval_requests` (
  `id` bigint unsigned NOT NULL AUTO_INCREMENT,
  `subject_type` varchar(32) COLLATE utf8mb4_unicode_ci NOT NULL COMMENT '审批对象：product_release/template/product',
  `subject_id` bigint unsigned NOT NULL COMMENT '对象主键',
  `action` varchar(32) COLLATE utf8mb4_unicode_ci NOT NULL COMMENT 'publish/price_change/offline/template_change',
  `risk_level` varchar(16) COLLATE utf8mb4_unicode_ci NOT NULL DEFAULT 'medium' COMMENT 'low/medium/high',
  `payload_hash` varchar(64) COLLATE utf8mb4_unicode_ci NOT NULL DEFAULT '' COMMENT '提交内容指纹，防止审批后被篡改',
  `status` varchar(16) COLLATE utf8mb4_unicode_ci NOT NULL DEFAULT 'pending' COMMENT 'pending/approved/rejected/expired',
  `requested_by` bigint unsigned DEFAULT NULL COMMENT '提交人',
  `decided_by` bigint unsigned DEFAULT NULL COMMENT '决策人',
  `reason` varchar(255) COLLATE utf8mb4_unicode_ci NOT NULL DEFAULT '' COMMENT '提交或驳回原因',
  `decided_at` datetime DEFAULT NULL COMMENT '决策时间',
  `created_at` timestamp NULL DEFAULT NULL,
  `updated_at` timestamp NULL DEFAULT NULL,
  PRIMARY KEY (`id`),
  KEY `approval_requests_status_created_idx` (`status`,`created_at`),
  KEY `approval_requests_subject_idx` (`subject_type`,`subject_id`)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci COMMENT='审批队列：编辑与发布分权，决策记录 append-only 语义';
/*!40101 SET character_set_client = @saved_cs_client */;

DROP TABLE IF EXISTS `archive_audit_logs`;
/*!40101 SET @saved_cs_client     = @@character_set_client */;
/*!50503 SET character_set_client = utf8mb4 */;
CREATE TABLE `archive_audit_logs` (
  `id` bigint unsigned NOT NULL AUTO_INCREMENT,
  `batch_id` varchar(64) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci NOT NULL,
  `table_name` varchar(64) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci NOT NULL,
  `mode` varchar(30) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci NOT NULL,
  `row_count` int unsigned NOT NULL DEFAULT '0',
  `file_path` varchar(500) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci DEFAULT NULL,
  `file_size` bigint unsigned DEFAULT NULL,
  `checksum_sha256` char(64) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci DEFAULT NULL,
  `status` varchar(24) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci NOT NULL DEFAULT 'running',
  `error_message` varchar(500) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci DEFAULT NULL,
  `started_at` timestamp NULL DEFAULT NULL,
  `finished_at` timestamp NULL DEFAULT NULL,
  `created_at` timestamp NULL DEFAULT NULL,
  PRIMARY KEY (`id`),
  KEY `archive_batch_idx` (`batch_id`),
  KEY `archive_table_status_idx` (`table_name`,`status`,`created_at`)
) ENGINE=InnoDB AUTO_INCREMENT=554 DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci COMMENT='归档批次审计表，按批次记录归档表名、模式、行数、产出文件与校验值';
/*!40101 SET character_set_client = @saved_cs_client */;

DROP TABLE IF EXISTS `archive_items`;
/*!40101 SET @saved_cs_client     = @@character_set_client */;
/*!50503 SET character_set_client = utf8mb4 */;
CREATE TABLE `archive_items` (
  `id` bigint unsigned NOT NULL AUTO_INCREMENT,
  `batch_id` varchar(64) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci NOT NULL,
  `table_name` varchar(64) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci NOT NULL,
  `status` varchar(24) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci NOT NULL DEFAULT 'planned',
  `cutoff_at` timestamp NULL DEFAULT NULL,
  `id_min` bigint unsigned DEFAULT NULL,
  `id_max` bigint unsigned DEFAULT NULL,
  `expected_rows` bigint unsigned NOT NULL DEFAULT '0',
  `exported_rows` bigint unsigned NOT NULL DEFAULT '0',
  `deleted_rows` bigint unsigned NOT NULL DEFAULT '0',
  `part_path` text CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci,
  `published_path` text CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci,
  `manifest_path` text CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci,
  `checksum_sha256` char(64) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci DEFAULT NULL,
  `file_size` bigint unsigned DEFAULT NULL,
  `error_message` text CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci,
  `started_at` timestamp NULL DEFAULT NULL,
  `verified_at` timestamp NULL DEFAULT NULL,
  `published_at` timestamp NULL DEFAULT NULL,
  `purged_at` timestamp NULL DEFAULT NULL,
  `created_at` timestamp NULL DEFAULT NULL,
  `updated_at` timestamp NULL DEFAULT NULL,
  PRIMARY KEY (`id`),
  KEY `archive_items_batch_idx` (`batch_id`),
  KEY `archive_items_table_status_idx` (`table_name`,`status`),
  KEY `archive_items_status_idx` (`status`),
  KEY `archive_items_created_idx` (`created_at`)
) ENGINE=InnoDB AUTO_INCREMENT=59 DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci COMMENT='归档明细表，按批次记录源数据边界、导出删除进度与各阶段时间戳';
/*!40101 SET character_set_client = @saved_cs_client */;

DROP TABLE IF EXISTS `automation_logs`;
/*!40101 SET @saved_cs_client     = @@character_set_client */;
/*!50503 SET character_set_client = utf8mb4 */;
CREATE TABLE `automation_logs` (
  `id` bigint unsigned NOT NULL AUTO_INCREMENT,
  `task_key` varchar(80) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci NOT NULL,
  `action` varchar(80) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci NOT NULL,
  `object_type` varchar(40) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci NOT NULL,
  `object_id` bigint unsigned NOT NULL,
  `rule_key` varchar(191) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci NOT NULL DEFAULT '',
  `meta` json DEFAULT NULL,
  `executed_at` timestamp NULL DEFAULT NULL,
  `created_at` timestamp NULL DEFAULT NULL,
  `updated_at` timestamp NULL DEFAULT NULL,
  PRIMARY KEY (`id`),
  UNIQUE KEY `automation_logs_unique_rule` (`task_key`,`action`,`object_type`,`object_id`,`rule_key`),
  KEY `automation_logs_object_idx` (`object_type`,`object_id`)
) ENGINE=InnoDB AUTO_INCREMENT=8078 DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci COMMENT='自动化任务执行日志表，记录任务键、动作、操作对象与命中规则';
/*!40101 SET character_set_client = @saved_cs_client */;

DROP TABLE IF EXISTS `catalog_attribute_schemas`;
/*!40101 SET @saved_cs_client     = @@character_set_client */;
/*!50503 SET character_set_client = utf8mb4 */;
CREATE TABLE `catalog_attribute_schemas` (
  `id` bigint unsigned NOT NULL AUTO_INCREMENT,
  `product_type_code` varchar(50) COLLATE utf8mb4_unicode_ci NOT NULL COMMENT '所属产品类型 code',
  `version` int unsigned NOT NULL DEFAULT '1' COMMENT 'Schema 版本',
  `schema_json` json NOT NULL COMMENT '字段定义数组',
  `checksum` varchar(64) COLLATE utf8mb4_unicode_ci NOT NULL DEFAULT '' COMMENT '内容校验和',
  `is_active` tinyint(1) NOT NULL DEFAULT '0' COMMENT '是否为该类型当前生效版本',
  `created_at` timestamp NULL DEFAULT NULL,
  `updated_at` timestamp NULL DEFAULT NULL,
  PRIMARY KEY (`id`),
  UNIQUE KEY `catalog_attribute_schemas_type_version_unique` (`product_type_code`,`version`),
  KEY `catalog_attribute_schemas_active_idx` (`product_type_code`,`is_active`)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci COMMENT='品类属性 Schema：按产品类型版本化的字段字典，驱动服务端配置校验';
/*!40101 SET character_set_client = @saved_cs_client */;

DROP TABLE IF EXISTS `content_articles`;
/*!40101 SET @saved_cs_client     = @@character_set_client */;
/*!50503 SET character_set_client = utf8mb4 */;
CREATE TABLE `content_articles` (
  `id` bigint unsigned NOT NULL AUTO_INCREMENT,
  `content_type` varchar(20) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci NOT NULL COMMENT 'notice|help',
  `category_id` bigint unsigned DEFAULT NULL,
  `title` varchar(200) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci NOT NULL,
  `slug` varchar(220) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci NOT NULL,
  `summary` varchar(500) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci DEFAULT NULL,
  `excerpt` varchar(300) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci DEFAULT NULL COMMENT '摘要缓存：summary 为空时由正文预渲染固化',
  `content` longtext CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci NOT NULL,
  `category_name` varchar(60) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci DEFAULT NULL,
  `keywords` varchar(255) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci DEFAULT NULL,
  `cover_image` varchar(500) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci DEFAULT NULL,
  `status` tinyint NOT NULL DEFAULT '0' COMMENT '0=草稿 1=已发布 2=已下线',
  `is_pinned` tinyint NOT NULL DEFAULT '0',
  `is_recommended` tinyint NOT NULL DEFAULT '0',
  `sort_order` int NOT NULL DEFAULT '0',
  `view_count` int unsigned NOT NULL DEFAULT '0',
  `require_reread_at` timestamp NULL DEFAULT NULL,
  `publish_at` timestamp NULL DEFAULT NULL,
  `last_published_at` timestamp NULL DEFAULT NULL,
  `created_by` bigint unsigned DEFAULT NULL,
  `updated_by` bigint unsigned DEFAULT NULL,
  `operator` varchar(50) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci DEFAULT NULL,
  `remark` varchar(255) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci DEFAULT NULL,
  `trace_id` varchar(64) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci DEFAULT NULL,
  `created_at` timestamp NULL DEFAULT NULL,
  `updated_at` timestamp NULL DEFAULT NULL,
  `deleted_at` timestamp NULL DEFAULT NULL,
  PRIMARY KEY (`id`),
  UNIQUE KEY `content_articles_slug_unique` (`slug`),
  KEY `idx_content_type_status_publish` (`content_type`,`status`,`publish_at`),
  KEY `idx_content_type_pin_sort` (`content_type`,`is_pinned`,`sort_order`,`id`),
  KEY `idx_content_type_recommend` (`content_type`,`is_recommended`,`publish_at`),
  KEY `idx_content_article_type_category` (`content_type`,`category_id`),
  KEY `idx_article_category_published` (`category_id`,`status`,`publish_at`),
  KEY `content_articles_deleted_at_idx` (`deleted_at`),
  CONSTRAINT `fk_stage2_content_articles_category_id` FOREIGN KEY (`category_id`) REFERENCES `content_categories` (`id`) ON DELETE SET NULL
) ENGINE=InnoDB AUTO_INCREMENT=40 DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci COMMENT='公告与帮助文章表，记录正文、分类、发布状态与置顶推荐标记';
/*!40101 SET character_set_client = @saved_cs_client */;

DROP TABLE IF EXISTS `content_categories`;
/*!40101 SET @saved_cs_client     = @@character_set_client */;
/*!50503 SET character_set_client = utf8mb4 */;
CREATE TABLE `content_categories` (
  `id` bigint unsigned NOT NULL AUTO_INCREMENT,
  `content_type` varchar(20) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci NOT NULL COMMENT 'notice|help',
  `name` varchar(80) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci NOT NULL,
  `slug` varchar(120) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci NOT NULL,
  `description` varchar(255) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci DEFAULT NULL,
  `status` tinyint NOT NULL DEFAULT '1' COMMENT '0=禁用 1=启用',
  `sort_order` int NOT NULL DEFAULT '0',
  `created_by` bigint unsigned DEFAULT NULL,
  `updated_by` bigint unsigned DEFAULT NULL,
  `created_at` timestamp NULL DEFAULT NULL,
  `updated_at` timestamp NULL DEFAULT NULL,
  PRIMARY KEY (`id`),
  UNIQUE KEY `uniq_content_category_type_name` (`content_type`,`name`),
  UNIQUE KEY `uniq_content_category_type_slug` (`content_type`,`slug`),
  KEY `idx_content_category_type_status_sort` (`content_type`,`status`,`sort_order`)
) ENGINE=InnoDB AUTO_INCREMENT=11 DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci COMMENT='文章分类表，按内容类型维护分类名称、排序与启用状态';
/*!40101 SET character_set_client = @saved_cs_client */;

DROP TABLE IF EXISTS `coupon_campaigns`;
/*!40101 SET @saved_cs_client     = @@character_set_client */;
/*!50503 SET character_set_client = utf8mb4 */;
CREATE TABLE `coupon_campaigns` (
  `id` bigint unsigned NOT NULL AUTO_INCREMENT,
  `name` varchar(120) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci NOT NULL,
  `description` varchar(255) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci DEFAULT NULL,
  `weekdays` json DEFAULT NULL,
  `trigger_time` varchar(8) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci NOT NULL,
  `issue_quantity` int unsigned NOT NULL DEFAULT '1',
  `valid_duration_hours` int unsigned DEFAULT NULL,
  `discount_scope` varchar(20) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci NOT NULL DEFAULT 'first_month',
  `discount_type` varchar(20) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci NOT NULL,
  `discount_value` decimal(12,2) NOT NULL DEFAULT '0.00',
  `min_amount` decimal(12,2) NOT NULL DEFAULT '0.00',
  `max_discount_amount` decimal(12,2) DEFAULT NULL,
  `billing_cycles` json DEFAULT NULL,
  `product_ids` json DEFAULT NULL,
  `requires_product_ids` json DEFAULT NULL COMMENT '前置持有条件：用户名下须持有任一指定产品的运行中服务才可领/用',
  `first_order_only` tinyint(1) NOT NULL DEFAULT '0',
  `only_old_client` tinyint unsigned NOT NULL DEFAULT '0' COMMENT '仅老客：0=不限 1=仅已有成交订单的用户可领/用（与首单券互斥）',
  `is_discount` tinyint unsigned NOT NULL DEFAULT '1' COMMENT '与会员折扣叠加开关：1=可叠加（默认） 0=互斥（本单有会员折扣减免时券不应用）',
  `per_user_limit` int unsigned DEFAULT NULL,
  `status` tinyint NOT NULL DEFAULT '1' COMMENT '状态：0=禁用 1=启用',
  `sort_order` int unsigned NOT NULL DEFAULT '0',
  `last_dispatched_at` timestamp NULL DEFAULT NULL,
  `last_coupon_id` bigint unsigned DEFAULT NULL,
  `remark` varchar(255) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci DEFAULT NULL,
  `operator` varchar(100) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci DEFAULT NULL,
  `trace_id` varchar(64) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci DEFAULT NULL,
  `created_at` timestamp NULL DEFAULT NULL,
  `updated_at` timestamp NULL DEFAULT NULL,
  PRIMARY KEY (`id`),
  KEY `coupon_campaigns_status_sort_idx` (`status`,`sort_order`),
  KEY `coupon_campaigns_trigger_status_idx` (`trigger_time`,`status`),
  KEY `idx_stage2_coupon_campaigns_last_coupon_id` (`last_coupon_id`),
  CONSTRAINT `fk_stage2_coupon_campaigns_last_coupon_id` FOREIGN KEY (`last_coupon_id`) REFERENCES `coupons` (`id`) ON DELETE SET NULL
) ENGINE=InnoDB AUTO_INCREMENT=15 DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci COMMENT='发券活动表，按星期与触发时刻周期性向会员发放优惠券';
/*!40101 SET character_set_client = @saved_cs_client */;

DROP TABLE IF EXISTS `coupons`;
/*!40101 SET @saved_cs_client     = @@character_set_client */;
/*!50503 SET character_set_client = utf8mb4 */;
CREATE TABLE `coupons` (
  `id` bigint unsigned NOT NULL AUTO_INCREMENT,
  `coupon_campaign_id` bigint unsigned DEFAULT NULL,
  `name` varchar(120) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci NOT NULL,
  `code` varchar(50) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci NOT NULL,
  `description` varchar(255) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci DEFAULT NULL,
  `distribution_type` varchar(20) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci NOT NULL DEFAULT 'public',
  `discount_scope` varchar(20) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci NOT NULL DEFAULT 'first_month',
  `discount_type` varchar(20) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci NOT NULL,
  `discount_value` decimal(12,2) NOT NULL DEFAULT '0.00',
  `min_amount` decimal(12,2) NOT NULL DEFAULT '0.00',
  `max_discount_amount` decimal(12,2) DEFAULT NULL,
  `billing_cycles` json DEFAULT NULL,
  `product_ids` json DEFAULT NULL,
  `requires_product_ids` json DEFAULT NULL COMMENT '前置持有条件：用户名下须持有任一指定产品的运行中服务才可领/用',
  `first_order_only` tinyint(1) NOT NULL DEFAULT '0',
  `only_old_client` tinyint unsigned NOT NULL DEFAULT '0' COMMENT '仅老客：0=不限 1=仅已有成交订单的用户可领/用（与首单券互斥）',
  `is_discount` tinyint unsigned NOT NULL DEFAULT '1' COMMENT '与会员折扣叠加开关：1=可叠加（默认） 0=互斥（本单有会员折扣减免时券不应用）',
  `total_usage_limit` int unsigned DEFAULT NULL,
  `per_user_limit` int unsigned DEFAULT NULL,
  `used_count` int unsigned NOT NULL DEFAULT '0',
  `status` tinyint NOT NULL DEFAULT '1' COMMENT '状态：0=禁用 1=启用',
  `sort_order` int unsigned NOT NULL DEFAULT '0',
  `starts_at` timestamp NULL DEFAULT NULL,
  `expires_at` timestamp NULL DEFAULT NULL,
  `remark` varchar(255) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci DEFAULT NULL,
  `operator` varchar(100) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci DEFAULT NULL,
  `trace_id` varchar(64) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci DEFAULT NULL,
  `created_at` timestamp NULL DEFAULT NULL,
  `updated_at` timestamp NULL DEFAULT NULL,
  `deleted_at` timestamp NULL DEFAULT NULL,
  PRIMARY KEY (`id`),
  UNIQUE KEY `coupons_code_unique` (`code`),
  KEY `coupons_campaign_status_idx` (`coupon_campaign_id`,`status`),
  KEY `coupons_status_sort_idx` (`status`,`sort_order`),
  KEY `coupons_status_expires_idx` (`status`,`expires_at`),
  KEY `coupons_deleted_status_idx` (`deleted_at`,`status`),
  CONSTRAINT `fk_stage2_coupons_coupon_campaign_id` FOREIGN KEY (`coupon_campaign_id`) REFERENCES `coupon_campaigns` (`id`) ON DELETE SET NULL
) ENGINE=InnoDB AUTO_INCREMENT=92 DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci COMMENT='优惠券主体表，记录发放方式、门槛面额、适用范围与领取使用上限';
/*!40101 SET character_set_client = @saved_cs_client */;

DROP TABLE IF EXISTS `customer_menu_profiles`;
/*!40101 SET @saved_cs_client     = @@character_set_client */;
/*!50503 SET character_set_client = utf8mb4 */;
CREATE TABLE `customer_menu_profiles` (
  `id` bigint unsigned NOT NULL AUTO_INCREMENT,
  `customer_type` varchar(16) COLLATE utf8mb4_unicode_ci NOT NULL COMMENT '对应 users.customer_type',
  `menu_keys_json` json NOT NULL COMMENT '菜单键数组，按顺序下发',
  `action_whitelist_json` json DEFAULT NULL COMMENT '该分群允许的动作键；null=按能力与状态判定',
  `version` int unsigned NOT NULL DEFAULT '1' COMMENT '模板版本，进缓存键',
  `created_at` timestamp NULL DEFAULT NULL,
  `updated_at` timestamp NULL DEFAULT NULL,
  PRIMARY KEY (`id`),
  UNIQUE KEY `customer_menu_profiles_type_unique` (`customer_type`)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci COMMENT='客户类型菜单模板：后端下发菜单键，前端按 key 映射静态路由';
/*!40101 SET character_set_client = @saved_cs_client */;

DROP TABLE IF EXISTS `experience_templates`;
/*!40101 SET @saved_cs_client     = @@character_set_client */;
/*!50503 SET character_set_client = utf8mb4 */;
CREATE TABLE `experience_templates` (
  `id` bigint unsigned NOT NULL AUTO_INCREMENT,
  `kind` varchar(16) COLLATE utf8mb4_unicode_ci NOT NULL COMMENT '模板类型：purchase 购买页 / console 控制台',
  `key` varchar(64) COLLATE utf8mb4_unicode_ci NOT NULL COMMENT '模板键，如 compute / port_mapping / package',
  `name` varchar(64) COLLATE utf8mb4_unicode_ci NOT NULL COMMENT '展示名称',
  `version` int unsigned NOT NULL DEFAULT '1' COMMENT '模板版本，前端按此协商',
  `schema_json` json DEFAULT NULL COMMENT '布局与槽位描述',
  `component_whitelist_json` json DEFAULT NULL COMMENT '允许使用的注册组件键',
  `checksum` varchar(64) COLLATE utf8mb4_unicode_ci NOT NULL DEFAULT '' COMMENT 'schema 内容校验和',
  `is_builtin` tinyint(1) NOT NULL DEFAULT '0' COMMENT '是否内置模板（不可删除）',
  `is_enabled` tinyint(1) NOT NULL DEFAULT '1' COMMENT '是否启用',
  `created_at` timestamp NULL DEFAULT NULL,
  `updated_at` timestamp NULL DEFAULT NULL,
  PRIMARY KEY (`id`),
  UNIQUE KEY `experience_templates_kind_key_unique` (`kind`,`key`)
) ENGINE=InnoDB AUTO_INCREMENT=6 DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci COMMENT='体验模板注册表：购买页与控制台模板，kind+key 唯一，前端按 key 渲染';
/*!40101 SET character_set_client = @saved_cs_client */;

DROP TABLE IF EXISTS `failed_jobs`;
/*!40101 SET @saved_cs_client     = @@character_set_client */;
/*!50503 SET character_set_client = utf8mb4 */;
CREATE TABLE `failed_jobs` (
  `id` bigint unsigned NOT NULL AUTO_INCREMENT,
  `uuid` varchar(255) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci NOT NULL,
  `connection` text CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci NOT NULL,
  `queue` text CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci NOT NULL,
  `payload` longtext CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci NOT NULL,
  `exception` longtext CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci NOT NULL,
  `failed_at` timestamp NOT NULL DEFAULT CURRENT_TIMESTAMP,
  PRIMARY KEY (`id`),
  UNIQUE KEY `failed_jobs_uuid_unique` (`uuid`)
) ENGINE=InnoDB AUTO_INCREMENT=122 DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci COMMENT='框架失败队列作业表，保存执行失败作业的载荷与异常堆栈';
/*!40101 SET character_set_client = @saved_cs_client */;

DROP TABLE IF EXISTS `finance_accounts`;
/*!40101 SET @saved_cs_client     = @@character_set_client */;
/*!50503 SET character_set_client = utf8mb4 */;
CREATE TABLE `finance_accounts` (
  `id` bigint unsigned NOT NULL AUTO_INCREMENT,
  `user_id` bigint unsigned NOT NULL COMMENT '会员 users.id',
  `currency` char(3) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci NOT NULL DEFAULT 'CNY' COMMENT '币种，当前仅 CNY',
  `available_amount` decimal(12,2) NOT NULL DEFAULT '0.00' COMMENT '可用余额，单位元；允许负值以保留历史异常',
  `frozen_amount` decimal(12,2) NOT NULL DEFAULT '0.00' COMMENT '冻结余额，单位元；提现阶段当前未启用',
  `version` int unsigned NOT NULL DEFAULT '0' COMMENT '乐观锁版本号，每次余额变更 +1',
  `created_at` timestamp NULL DEFAULT NULL,
  `updated_at` timestamp NULL DEFAULT NULL,
  PRIMARY KEY (`id`),
  UNIQUE KEY `finance_accounts_user_currency_unique` (`user_id`,`currency`),
  KEY `finance_accounts_currency_index` (`currency`),
  CONSTRAINT `finance_accounts_user_id_foreign` FOREIGN KEY (`user_id`) REFERENCES `users` (`id`) ON DELETE RESTRICT
) ENGINE=InnoDB AUTO_INCREMENT=425 DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci COMMENT='会员现金账户表，按币种记录可用与冻结余额，是账户余额的唯一真源';
/*!40101 SET character_set_client = @saved_cs_client */;

DROP TABLE IF EXISTS `finance_consumptions`;
/*!40101 SET @saved_cs_client     = @@character_set_client */;
/*!50503 SET character_set_client = utf8mb4 */;
CREATE TABLE `finance_consumptions` (
  `id` bigint unsigned NOT NULL AUTO_INCREMENT,
  `account_id` bigint unsigned NOT NULL COMMENT 'finance_accounts.id',
  `user_id` bigint unsigned NOT NULL COMMENT '会员 users.id',
  `lot_id` bigint unsigned NOT NULL COMMENT '被消费的资金批次 finance_funding_lots.id',
  `entry_id` bigint unsigned NOT NULL COMMENT '出账台账 finance_ledger_entries.id',
  `source_type` varchar(30) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci DEFAULT NULL COMMENT '消费来源类型：invoice/manual_adjustment/verification/referral_withdrawal',
  `source_id` bigint unsigned DEFAULT NULL COMMENT '消费来源单据主键',
  `amount` decimal(12,2) NOT NULL COMMENT '从该批次扣除的金额，单位元',
  `restored_amount` decimal(12,2) NOT NULL DEFAULT '0.00' COMMENT '已恢复金额，单位元；恢复时批次 remaining 同步回补',
  `refunded_amount` decimal(12,2) NOT NULL DEFAULT '0.00' COMMENT '已退款追认金额，单位元；仅登记，不回补批次',
  `restored_entry_id` bigint unsigned DEFAULT NULL COMMENT '最近一次恢复对应的台账行',
  `created_at` datetime DEFAULT NULL COMMENT '创建时间',
  PRIMARY KEY (`id`),
  UNIQUE KEY `finance_consumptions_entry_lot_unique` (`entry_id`,`lot_id`),
  KEY `finance_consumptions_lot_index` (`lot_id`,`id`),
  KEY `finance_consumptions_source_index` (`source_type`,`source_id`),
  KEY `finance_consumptions_user_index` (`user_id`,`id`),
  KEY `finance_consumptions_account_id_foreign` (`account_id`),
  KEY `finance_consumptions_restored_entry_id_foreign` (`restored_entry_id`),
  CONSTRAINT `finance_consumptions_account_id_foreign` FOREIGN KEY (`account_id`) REFERENCES `finance_accounts` (`id`) ON DELETE RESTRICT,
  CONSTRAINT `finance_consumptions_entry_id_foreign` FOREIGN KEY (`entry_id`) REFERENCES `finance_ledger_entries` (`id`) ON DELETE RESTRICT,
  CONSTRAINT `finance_consumptions_lot_id_foreign` FOREIGN KEY (`lot_id`) REFERENCES `finance_funding_lots` (`id`) ON DELETE RESTRICT,
  CONSTRAINT `finance_consumptions_restored_entry_id_foreign` FOREIGN KEY (`restored_entry_id`) REFERENCES `finance_ledger_entries` (`id`) ON DELETE SET NULL
) ENGINE=InnoDB AUTO_INCREMENT=131 DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci COMMENT='财务消费映射表，记录一笔出账从哪个资金批次扣减及回补追认金额';
/*!40101 SET character_set_client = @saved_cs_client */;

DROP TABLE IF EXISTS `finance_funding_lots`;
/*!40101 SET @saved_cs_client     = @@character_set_client */;
/*!50503 SET character_set_client = utf8mb4 */;
CREATE TABLE `finance_funding_lots` (
  `id` bigint unsigned NOT NULL AUTO_INCREMENT,
  `lot_no` varchar(40) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci NOT NULL COMMENT '批次号：FL+时间+随机',
  `account_id` bigint unsigned NOT NULL COMMENT 'finance_accounts.id',
  `user_id` bigint unsigned NOT NULL COMMENT '会员 users.id，冗余便于按用户回放',
  `entry_id` bigint unsigned NOT NULL COMMENT '创建该批次的入账台账 finance_ledger_entries.id',
  `source_type` varchar(30) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci DEFAULT NULL COMMENT '资金来源类型：payment/refund/manual_adjustment/referral_withdrawal/migration',
  `source_id` bigint unsigned DEFAULT NULL COMMENT '资金来源单据主键',
  `origin_type` varchar(30) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci DEFAULT NULL COMMENT '跨域溯源来源类型',
  `origin_id` bigint unsigned DEFAULT NULL COMMENT '跨域溯源来源主键',
  `amount` decimal(12,2) NOT NULL COMMENT '批次原始入账金额，单位元；仅校准批次可为负',
  `remaining_amount` decimal(12,2) NOT NULL DEFAULT '0.00' COMMENT '剩余可核销金额，单位元；FIFO 只取大于 0',
  `data_quality` varchar(24) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci NOT NULL DEFAULT 'normal' COMMENT '数据质量：normal/replayed/calibration/refund',
  `created_at` datetime DEFAULT NULL COMMENT '批次创建时间，历史回放取原台账时间',
  PRIMARY KEY (`id`),
  UNIQUE KEY `finance_funding_lots_lot_no_unique` (`lot_no`),
  UNIQUE KEY `finance_funding_lots_entry_id_unique` (`entry_id`),
  KEY `finance_funding_lots_account_fifo_index` (`account_id`,`id`),
  KEY `finance_funding_lots_account_remaining_index` (`account_id`,`remaining_amount`),
  KEY `finance_funding_lots_user_index` (`user_id`,`id`),
  KEY `finance_funding_lots_source_index` (`source_type`,`source_id`),
  CONSTRAINT `finance_funding_lots_account_id_foreign` FOREIGN KEY (`account_id`) REFERENCES `finance_accounts` (`id`) ON DELETE RESTRICT,
  CONSTRAINT `finance_funding_lots_entry_id_foreign` FOREIGN KEY (`entry_id`) REFERENCES `finance_ledger_entries` (`id`) ON DELETE RESTRICT,
  CONSTRAINT `finance_funding_lots_user_id_foreign` FOREIGN KEY (`user_id`) REFERENCES `users` (`id`) ON DELETE RESTRICT
) ENGINE=InnoDB AUTO_INCREMENT=93 DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci COMMENT='资金批次表，记录每笔入账形成的可核销来源及其剩余可核销金额';
/*!40101 SET character_set_client = @saved_cs_client */;

DROP TABLE IF EXISTS `finance_ledger_account_type_normalizations`;
/*!40101 SET @saved_cs_client     = @@character_set_client */;
/*!50503 SET character_set_client = utf8mb4 */;
CREATE TABLE `finance_ledger_account_type_normalizations` (
  `id` bigint unsigned NOT NULL AUTO_INCREMENT,
  `source_table` varchar(64) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci NOT NULL COMMENT '被归一的台账表名：finance_ledger_entries / account_transactions',
  `entry_id` bigint unsigned NOT NULL COMMENT '被归一行的主键，供归一迁移 down 精确回退',
  `created_at` datetime DEFAULT NULL COMMENT '归一执行时间',
  PRIMARY KEY (`id`),
  UNIQUE KEY `finance_ledger_account_type_normalizations_source_entry_unique` (`source_table`,`entry_id`)
) ENGINE=InnoDB AUTO_INCREMENT=1055 DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci COMMENT='台账 account_type 归一记录表，仅用于归一迁移的精确回退';
/*!40101 SET character_set_client = @saved_cs_client */;

DROP TABLE IF EXISTS `finance_ledger_entries`;
/*!40101 SET @saved_cs_client     = @@character_set_client */;
/*!50503 SET character_set_client = utf8mb4 */;
CREATE TABLE `finance_ledger_entries` (
  `id` bigint unsigned NOT NULL AUTO_INCREMENT,
  `entry_no` varchar(40) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci NOT NULL COMMENT '流水序号：历史行 LG{id}，新行 FL+时间+随机',
  `account_id` bigint unsigned DEFAULT NULL COMMENT 'finance_accounts.id；返利等非现金子账户为空',
  `user_id` bigint unsigned NOT NULL COMMENT '会员 users.id，冗余便于按用户查询',
  `account_type` varchar(30) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci NOT NULL DEFAULT 'cash' COMMENT '账户类型：cash=现金，referral_*=返利子账户',
  `event_type` varchar(30) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci NOT NULL COMMENT '资金事件类型，见 FinanceLedgerEventType',
  `change_amount` decimal(12,2) NOT NULL COMMENT '变动金额，单位元；收入为正、支出为负',
  `balance_after` decimal(12,2) NOT NULL COMMENT '变动后可用余额快照，单位元',
  `currency` char(3) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci NOT NULL DEFAULT 'CNY' COMMENT '币种，当前仅 CNY',
  `funding_lot_id` bigint unsigned DEFAULT NULL COMMENT '入账行对应的资金批次 finance_funding_lots.id',
  `source_type` varchar(30) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci DEFAULT NULL COMMENT '业务来源类型：invoice/payment/manual_adjustment/referral_withdrawal/verification',
  `source_id` bigint unsigned DEFAULT NULL COMMENT '业务来源单据主键',
  `origin_type` varchar(30) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci DEFAULT NULL COMMENT '跨域溯源来源类型',
  `origin_id` bigint unsigned DEFAULT NULL COMMENT '跨域溯源来源主键',
  `operator_type` varchar(30) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci DEFAULT NULL COMMENT '操作者类型：admin/system/member/legacy',
  `operator_id` bigint unsigned DEFAULT NULL COMMENT '操作者主键；legacy 历史行为空',
  `operator_name` varchar(50) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci DEFAULT NULL COMMENT '操作者名称快照',
  `remark` varchar(255) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci DEFAULT NULL COMMENT '备注，展示用',
  `trace_id` varchar(64) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci DEFAULT NULL COMMENT '链路追踪号',
  `created_at` datetime DEFAULT NULL COMMENT '发生时间；历史行沿用原时间',
  PRIMARY KEY (`id`),
  UNIQUE KEY `finance_ledger_entries_entry_no_unique` (`entry_no`),
  UNIQUE KEY `finance_ledger_entries_funding_lot_unique` (`funding_lot_id`),
  KEY `finance_ledger_entries_user_type_time_index` (`user_id`,`account_type`,`created_at`),
  KEY `finance_ledger_entries_user_event_time_index` (`user_id`,`event_type`,`created_at`),
  KEY `finance_ledger_entries_source_index` (`source_type`,`source_id`),
  KEY `finance_ledger_entries_origin_index` (`origin_type`,`origin_id`),
  KEY `finance_ledger_entries_trace_index` (`trace_id`),
  KEY `finance_ledger_entries_created_at_index` (`created_at`),
  KEY `finance_ledger_entries_account_id_foreign` (`account_id`),
  CONSTRAINT `finance_ledger_entries_account_id_foreign` FOREIGN KEY (`account_id`) REFERENCES `finance_accounts` (`id`) ON DELETE RESTRICT,
  CONSTRAINT `finance_ledger_entries_user_id_foreign` FOREIGN KEY (`user_id`) REFERENCES `users` (`id`) ON DELETE RESTRICT
) ENGINE=InnoDB AUTO_INCREMENT=1833 DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci COMMENT='资金台账表，只插不改地记录每次余额变动、变动后余额与来源凭据';
/*!40101 SET character_set_client = @saved_cs_client */;

DROP TABLE IF EXISTS `finance_operations`;
/*!40101 SET @saved_cs_client     = @@character_set_client */;
/*!50503 SET character_set_client = utf8mb4 */;
CREATE TABLE `finance_operations` (
  `id` bigint unsigned NOT NULL AUTO_INCREMENT,
  `scope` varchar(40) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci NOT NULL COMMENT '操作域：checkout/invoice_pay/recharge/balance_adjust/invoice_refund',
  `request_key` varchar(128) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci NOT NULL COMMENT '客户端幂等键（X-Idempotency-Key）',
  `request_hash` char(64) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci NOT NULL COMMENT '规范化请求 SHA256；同键不同内容拒绝',
  `actor_type` varchar(24) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci NOT NULL COMMENT '发起者类型：admin/member/system',
  `actor_id` bigint unsigned NOT NULL COMMENT '发起者主键',
  `resource_type` varchar(40) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci DEFAULT NULL COMMENT '结果资源类型：invoice/payment/recharge/refund',
  `resource_id` bigint unsigned DEFAULT NULL COMMENT '结果资源主键',
  `status` varchar(16) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci NOT NULL DEFAULT 'processing' COMMENT '状态：processing/succeeded/failed',
  `result_payload` json DEFAULT NULL COMMENT '成功结果快照，用于同键重放',
  `error_code` varchar(64) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci DEFAULT NULL COMMENT '失败错误码',
  `error_msg` varchar(500) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci DEFAULT NULL COMMENT '失败摘要',
  `trace_id` varchar(64) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci DEFAULT NULL COMMENT '链路追踪号',
  `started_at` datetime NOT NULL COMMENT '开始处理时间',
  `finished_at` datetime DEFAULT NULL COMMENT '结束时间',
  `created_at` timestamp NULL DEFAULT NULL,
  `updated_at` timestamp NULL DEFAULT NULL,
  PRIMARY KEY (`id`),
  UNIQUE KEY `finance_operations_scope_actor_key_unique` (`scope`,`actor_type`,`actor_id`,`request_key`),
  KEY `finance_operations_status_time_index` (`status`,`started_at`),
  KEY `finance_operations_resource_index` (`resource_type`,`resource_id`),
  KEY `finance_operations_trace_index` (`trace_id`)
) ENGINE=InnoDB AUTO_INCREMENT=3 DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci COMMENT='财务写操作幂等表，同 scope 与请求键只允许一行，记录执行结果与错误';
/*!40101 SET character_set_client = @saved_cs_client */;

DROP TABLE IF EXISTS `finance_reconciliation_diffs`;
/*!40101 SET @saved_cs_client     = @@character_set_client */;
/*!50503 SET character_set_client = utf8mb4 */;
CREATE TABLE `finance_reconciliation_diffs` (
  `id` bigint unsigned NOT NULL AUTO_INCREMENT,
  `check_type` varchar(40) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci NOT NULL COMMENT '检查项：unallocated_debit/balance_mismatch/duplicate_receipt',
  `scope_type` varchar(40) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci NOT NULL COMMENT '差异对象类型：ledger_entry/account/refund',
  `scope_id` bigint unsigned NOT NULL COMMENT '差异对象主键',
  `expected_value` decimal(12,2) DEFAULT NULL COMMENT '应有值，单位元',
  `actual_value` decimal(12,2) DEFAULT NULL COMMENT '实际值，单位元',
  `diff_value` decimal(12,2) DEFAULT NULL COMMENT '差额，单位元；负数表示缺口',
  `details` json DEFAULT NULL COMMENT '差异上下文快照',
  `status` varchar(16) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci NOT NULL DEFAULT 'open' COMMENT '状态：open/resolved/ignored',
  `detected_at` datetime NOT NULL COMMENT '首次发现时间',
  `resolved_at` datetime DEFAULT NULL COMMENT '处理完成时间',
  `created_at` timestamp NULL DEFAULT NULL,
  `updated_at` timestamp NULL DEFAULT NULL,
  PRIMARY KEY (`id`),
  UNIQUE KEY `finance_recon_diffs_object_unique` (`check_type`,`scope_type`,`scope_id`),
  KEY `finance_recon_diffs_status_time_index` (`status`,`detected_at`)
) ENGINE=InnoDB AUTO_INCREMENT=8 DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci COMMENT='财务对账差异表，一条对象一条记录，保存期望值、实际值与处理状态';
/*!40101 SET character_set_client = @saved_cs_client */;

DROP TABLE IF EXISTS `finance_refund_allocations`;
/*!40101 SET @saved_cs_client     = @@character_set_client */;
/*!50503 SET character_set_client = utf8mb4 */;
CREATE TABLE `finance_refund_allocations` (
  `id` bigint unsigned NOT NULL AUTO_INCREMENT,
  `allocation_key` varchar(160) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci NOT NULL COMMENT '幂等键：refund_id:type:lot_id:consumption_id',
  `refund_id` bigint unsigned NOT NULL COMMENT 'finance_refunds.id',
  `allocation_type` varchar(24) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci NOT NULL COMMENT '分配类型：new_lot=退款新批次，consumption_mark=追认原消费',
  `lot_id` bigint unsigned DEFAULT NULL COMMENT '关联资金批次 finance_funding_lots.id',
  `consumption_id` bigint unsigned DEFAULT NULL COMMENT '关联消费映射 finance_consumptions.id',
  `amount` decimal(12,2) NOT NULL COMMENT '分配金额，单位元',
  `created_at` datetime DEFAULT NULL COMMENT '创建时间',
  PRIMARY KEY (`id`),
  UNIQUE KEY `finance_refund_allocations_key_unique` (`allocation_key`),
  KEY `finance_refund_allocations_refund_index` (`refund_id`),
  KEY `finance_refund_allocations_lot_index` (`lot_id`),
  KEY `finance_refund_allocations_consumption_index` (`consumption_id`),
  CONSTRAINT `finance_refund_allocations_consumption_id_foreign` FOREIGN KEY (`consumption_id`) REFERENCES `finance_consumptions` (`id`) ON DELETE SET NULL,
  CONSTRAINT `finance_refund_allocations_lot_id_foreign` FOREIGN KEY (`lot_id`) REFERENCES `finance_funding_lots` (`id`) ON DELETE SET NULL,
  CONSTRAINT `finance_refund_allocations_refund_id_foreign` FOREIGN KEY (`refund_id`) REFERENCES `finance_refunds` (`id`) ON DELETE RESTRICT
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci COMMENT='退款分配证据表，记录退款进入新资金批次或追认原消费的明细';
/*!40101 SET character_set_client = @saved_cs_client */;

DROP TABLE IF EXISTS `finance_refunds`;
/*!40101 SET @saved_cs_client     = @@character_set_client */;
/*!50503 SET character_set_client = utf8mb4 */;
CREATE TABLE `finance_refunds` (
  `id` bigint unsigned NOT NULL AUTO_INCREMENT,
  `refund_no` varchar(40) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci NOT NULL COMMENT '退款单号：RF+时间+随机',
  `user_id` bigint unsigned NOT NULL COMMENT '会员 users.id',
  `invoice_id` bigint unsigned NOT NULL COMMENT '被退款账单 invoices.id',
  `refund_invoice_id` bigint unsigned DEFAULT NULL COMMENT '退款生成的红字账单 invoices.id',
  `payment_id` bigint unsigned DEFAULT NULL COMMENT '原支付单 payments.id；余额支付为空',
  `plugin_id` bigint unsigned DEFAULT NULL COMMENT '原支付单的支付插件ID快照，余额退款为空',
  `plugin_key` varchar(120) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci DEFAULT NULL COMMENT '原支付单的支付插件标识快照',
  `plugin_name` varchar(120) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci DEFAULT NULL COMMENT '原支付单的支付插件名称快照',
  `gateway_key` varchar(120) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci DEFAULT NULL COMMENT '原支付单的网关标识快照',
  `payment_type` varchar(20) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci DEFAULT NULL COMMENT '原支付单的网关内支付类型快照',
  `amount` decimal(12,2) NOT NULL COMMENT '退款金额，单位元',
  `currency` char(3) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci NOT NULL DEFAULT 'CNY' COMMENT '币种，当前仅 CNY',
  `status` tinyint unsigned NOT NULL DEFAULT '1' COMMENT '状态：0=处理中，1=已完成，2=失败',
  `funds_moved` tinyint unsigned NOT NULL DEFAULT '1' COMMENT '是否真实动账：1=已退回余额，0=历史纯标记行',
  `data_origin` varchar(24) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci NOT NULL DEFAULT 'native' COMMENT '来源：native/legacy_balance/legacy_manual_mark',
  `reason` varchar(255) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci NOT NULL DEFAULT '' COMMENT '退款原因',
  `delivery_evidence` json DEFAULT NULL COMMENT '交付状态核查证据快照，仅余额退款写入',
  `operator_type` varchar(30) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci DEFAULT NULL COMMENT '操作者类型：admin/system/member/legacy',
  `operator_id` bigint unsigned DEFAULT NULL COMMENT '操作者主键',
  `operator_name` varchar(50) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci DEFAULT NULL COMMENT '操作者名称快照',
  `trace_id` varchar(64) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci DEFAULT NULL COMMENT '链路追踪号',
  `refunded_at` datetime DEFAULT NULL COMMENT '退款完成时间',
  `created_at` timestamp NULL DEFAULT NULL,
  `updated_at` timestamp NULL DEFAULT NULL,
  PRIMARY KEY (`id`),
  UNIQUE KEY `finance_refunds_refund_no_unique` (`refund_no`),
  KEY `finance_refunds_invoice_status_index` (`invoice_id`,`status`,`id`),
  KEY `finance_refunds_user_time_index` (`user_id`,`created_at`),
  KEY `finance_refunds_trace_index` (`trace_id`),
  KEY `finance_refunds_refund_invoice_id_foreign` (`refund_invoice_id`),
  KEY `finance_refunds_payment_id_foreign` (`payment_id`),
  CONSTRAINT `finance_refunds_invoice_id_foreign` FOREIGN KEY (`invoice_id`) REFERENCES `invoices` (`id`) ON DELETE RESTRICT,
  CONSTRAINT `finance_refunds_payment_id_foreign` FOREIGN KEY (`payment_id`) REFERENCES `payments` (`id`) ON DELETE SET NULL,
  CONSTRAINT `finance_refunds_refund_invoice_id_foreign` FOREIGN KEY (`refund_invoice_id`) REFERENCES `invoices` (`id`) ON DELETE SET NULL,
  CONSTRAINT `finance_refunds_user_id_foreign` FOREIGN KEY (`user_id`) REFERENCES `users` (`id`) ON DELETE RESTRICT
) ENGINE=InnoDB AUTO_INCREMENT=4 DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci COMMENT='退款单表，记录退款金额、资金来源与退款到余额的唯一执行通道';
/*!40101 SET character_set_client = @saved_cs_client */;

DROP TABLE IF EXISTS `first_product_groups`;
/*!40101 SET @saved_cs_client     = @@character_set_client */;
/*!50503 SET character_set_client = utf8mb4 */;
CREATE TABLE `first_product_groups` (
  `id` bigint unsigned NOT NULL AUTO_INCREMENT,
  `code` varchar(50) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci DEFAULT NULL,
  `product_type` varchar(50) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci DEFAULT NULL,
  `name` varchar(100) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci NOT NULL,
  `slug` varchar(100) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci DEFAULT NULL,
  `description` varchar(255) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci DEFAULT NULL,
  `icon` varchar(100) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci DEFAULT NULL,
  `banner_image` varchar(255) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci DEFAULT NULL,
  `sort_order` int NOT NULL DEFAULT '0',
  `is_visible` tinyint unsigned NOT NULL DEFAULT '1',
  `is_system` tinyint unsigned NOT NULL DEFAULT '0',
  `created_at` timestamp NULL DEFAULT NULL,
  `updated_at` timestamp NULL DEFAULT NULL,
  PRIMARY KEY (`id`),
  UNIQUE KEY `first_product_groups_slug_unique` (`slug`),
  UNIQUE KEY `first_product_groups_code_unique` (`code`)
) ENGINE=InnoDB AUTO_INCREMENT=58 DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci COMMENT='一级商品分组表，承载商品目录的顶层分类与展示配置';
/*!40101 SET character_set_client = @saved_cs_client */;

DROP TABLE IF EXISTS `gateway_logs`;
/*!40101 SET @saved_cs_client     = @@character_set_client */;
/*!50503 SET character_set_client = utf8mb4 */;
CREATE TABLE `gateway_logs` (
  `id` bigint unsigned NOT NULL AUTO_INCREMENT,
  `plugin_id` bigint unsigned DEFAULT NULL,
  `plugin_key` varchar(120) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci DEFAULT NULL COMMENT '网关请求时的支付插件标识快照；gateway 列仍保留插件上报的原始网关串以便排障',
  `gateway_key` varchar(120) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci DEFAULT NULL,
  `gateway` varchar(50) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci NOT NULL COMMENT '网关标识: alipay_f2f, wechat_native 等',
  `action` varchar(50) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci NOT NULL COMMENT '操作: precreate, notify, query, refund',
  `out_trade_no` varchar(128) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci DEFAULT NULL COMMENT '商户订单号',
  `trade_no` varchar(128) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci DEFAULT NULL COMMENT '第三方交易号',
  `invoice_id` bigint unsigned DEFAULT NULL COMMENT '关联账单ID',
  `trace_id` varchar(64) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci DEFAULT NULL,
  `request_data` json DEFAULT NULL COMMENT '请求数据(脱敏后)',
  `response_data` json DEFAULT NULL COMMENT '响应数据',
  `detail_key` varchar(180) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci DEFAULT NULL COMMENT '请求/响应明细所在 gateway-json 日志文件的定位键',
  `result_status` varchar(20) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci NOT NULL DEFAULT 'unknown' COMMENT '结果: success, failed, pending, unknown',
  `error_msg` text CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci COMMENT '错误信息',
  `ip_address` varchar(45) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci DEFAULT NULL,
  `created_at` timestamp NULL DEFAULT NULL,
  `updated_at` timestamp NULL DEFAULT NULL,
  PRIMARY KEY (`id`),
  KEY `gateway_logs_gateway_action_index` (`gateway`,`action`),
  KEY `gateway_logs_created_at_index` (`created_at`),
  KEY `gateway_logs_out_trade_no_index` (`out_trade_no`),
  KEY `gateway_logs_invoice_id_index` (`invoice_id`),
  KEY `gateway_logs_plugin_created_idx` (`plugin_id`,`created_at`),
  KEY `gateway_logs_gateway_key_idx` (`gateway_key`,`created_at`),
  KEY `gateway_logs_trace_idx` (`trace_id`),
  KEY `gateway_logs_plugin_key_created_idx` (`plugin_key`,`created_at`),
  CONSTRAINT `fk_stage2_gateway_logs_invoice_id` FOREIGN KEY (`invoice_id`) REFERENCES `invoices` (`id`) ON DELETE SET NULL,
  CONSTRAINT `gateway_logs_plugin_fk` FOREIGN KEY (`plugin_id`) REFERENCES `integration_plugins` (`id`) ON DELETE SET NULL
) ENGINE=InnoDB AUTO_INCREMENT=1000251 DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci COMMENT='支付网关日志表，记录每次网关请求响应的交易号、处理结果与错误信息';
/*!40101 SET character_set_client = @saved_cs_client */;

DROP TABLE IF EXISTS `integration_plugin_bindings`;
/*!40101 SET @saved_cs_client     = @@character_set_client */;
/*!50503 SET character_set_client = utf8mb4 */;
CREATE TABLE `integration_plugin_bindings` (
  `id` bigint unsigned NOT NULL AUTO_INCREMENT,
  `domain` varchar(32) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci NOT NULL,
  `plugin_id` bigint unsigned NOT NULL,
  `binding_type` varchar(50) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci NOT NULL COMMENT 'global/supplier/product/service/payment/notification/custom',
  `bindable_type` varchar(120) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci NOT NULL DEFAULT 'global',
  `bindable_id` bigint unsigned NOT NULL DEFAULT '0',
  `binding_key` varchar(120) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci NOT NULL COMMENT '同一对象下的绑定名',
  `provider_key` varchar(120) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci DEFAULT NULL COMMENT '外部协议标识快照',
  `priority` int NOT NULL DEFAULT '0',
  `status` tinyint unsigned NOT NULL DEFAULT '1',
  `config_json` json DEFAULT NULL,
  `secret_json` longtext CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci,
  `has_secret_json` json DEFAULT NULL,
  `runtime_policy_json` json DEFAULT NULL,
  `created_by` bigint unsigned DEFAULT NULL,
  `updated_by` bigint unsigned DEFAULT NULL,
  `created_at` timestamp NULL DEFAULT NULL,
  `updated_at` timestamp NULL DEFAULT NULL,
  PRIMARY KEY (`id`),
  UNIQUE KEY `plugin_bindings_unique` (`domain`,`binding_type`,`bindable_type`,`bindable_id`,`binding_key`),
  KEY `plugin_bindings_plugin_status_idx` (`plugin_id`,`status`),
  KEY `plugin_bindings_domain_provider_status_idx` (`domain`,`provider_key`,`status`),
  KEY `plugin_bindings_bindable_idx` (`bindable_type`,`bindable_id`,`domain`),
  CONSTRAINT `integration_plugin_bindings_plugin_id_foreign` FOREIGN KEY (`plugin_id`) REFERENCES `integration_plugins` (`id`) ON DELETE RESTRICT
) ENGINE=InnoDB AUTO_INCREMENT=13 DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci COMMENT='插件业务绑定表，把插件实例绑定到供应商、商品、服务等业务对象';
/*!40101 SET character_set_client = @saved_cs_client */;

DROP TABLE IF EXISTS `integration_plugin_configs`;
/*!40101 SET @saved_cs_client     = @@character_set_client */;
/*!50503 SET character_set_client = utf8mb4 */;
CREATE TABLE `integration_plugin_configs` (
  `id` bigint unsigned NOT NULL AUTO_INCREMENT,
  `plugin_id` bigint unsigned NOT NULL,
  `config_json` json DEFAULT NULL,
  `secret_json` longtext CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci,
  `has_secret_json` json DEFAULT NULL,
  `updated_by` bigint unsigned DEFAULT NULL,
  `created_at` timestamp NULL DEFAULT NULL,
  `updated_at` timestamp NULL DEFAULT NULL,
  PRIMARY KEY (`id`),
  UNIQUE KEY `integration_plugin_configs_plugin_unique` (`plugin_id`),
  CONSTRAINT `integration_plugin_configs_plugin_id_foreign` FOREIGN KEY (`plugin_id`) REFERENCES `integration_plugins` (`id`) ON DELETE CASCADE
) ENGINE=InnoDB AUTO_INCREMENT=11 DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci COMMENT='插件配置表，保存插件级配置与加密凭据及其可用标记';
/*!40101 SET character_set_client = @saved_cs_client */;

DROP TABLE IF EXISTS `integration_plugin_runtime_logs`;
/*!40101 SET @saved_cs_client     = @@character_set_client */;
/*!50503 SET character_set_client = utf8mb4 */;
CREATE TABLE `integration_plugin_runtime_logs` (
  `id` bigint unsigned NOT NULL AUTO_INCREMENT,
  `trace_id` varchar(64) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci DEFAULT NULL,
  `domain` varchar(32) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci NOT NULL,
  `plugin_id` bigint unsigned DEFAULT NULL,
  `plugin_key` varchar(120) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci NOT NULL,
  `slug` varchar(120) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci NOT NULL,
  `action` varchar(120) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci NOT NULL,
  `binding_id` bigint unsigned DEFAULT NULL,
  `bindable_type` varchar(120) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci DEFAULT NULL,
  `bindable_id` bigint unsigned DEFAULT NULL,
  `actor_type` varchar(50) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci DEFAULT NULL,
  `actor_id` bigint unsigned DEFAULT NULL,
  `status` varchar(30) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci NOT NULL DEFAULT 'success',
  `duration_ms` int unsigned DEFAULT NULL,
  `error_code` varchar(80) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci DEFAULT NULL,
  `error_message` varchar(500) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci DEFAULT NULL,
  `request_meta_json` json DEFAULT NULL,
  `response_meta_json` json DEFAULT NULL,
  `created_at` timestamp NULL DEFAULT NULL,
  PRIMARY KEY (`id`),
  KEY `plugin_runtime_trace_idx` (`trace_id`),
  KEY `plugin_runtime_plugin_created_idx` (`plugin_id`,`created_at`),
  KEY `plugin_runtime_domain_action_created_idx` (`domain`,`action`,`created_at`),
  KEY `plugin_runtime_status_created_idx` (`status`,`created_at`),
  KEY `plugin_runtime_bindable_idx` (`bindable_type`,`bindable_id`,`created_at`),
  CONSTRAINT `integration_plugin_runtime_logs_plugin_id_foreign` FOREIGN KEY (`plugin_id`) REFERENCES `integration_plugins` (`id`) ON DELETE SET NULL
) ENGINE=InnoDB AUTO_INCREMENT=1125405 DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci COMMENT='插件运行时日志表，记录每次插件调用的入参摘要、耗时与结果状态';
/*!40101 SET character_set_client = @saved_cs_client */;

DROP TABLE IF EXISTS `integration_plugins`;
/*!40101 SET @saved_cs_client     = @@character_set_client */;
/*!50503 SET character_set_client = utf8mb4 */;
CREATE TABLE `integration_plugins` (
  `id` bigint unsigned NOT NULL AUTO_INCREMENT,
  `domain` varchar(32) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci NOT NULL,
  `slug` varchar(120) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci NOT NULL,
  `plugin_key` varchar(120) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci NOT NULL,
  `name` varchar(120) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci NOT NULL,
  `version` varchar(32) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci NOT NULL DEFAULT '1.0.0',
  `manifest_hash` varchar(64) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci DEFAULT NULL,
  `provider_class` varchar(255) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci DEFAULT NULL,
  `entry_class` varchar(255) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci NOT NULL,
  `capabilities_json` json DEFAULT NULL,
  `config_schema_json` json DEFAULT NULL,
  `status` tinyint unsigned NOT NULL DEFAULT '0',
  `installed_at` timestamp NULL DEFAULT NULL,
  `enabled_at` timestamp NULL DEFAULT NULL,
  `disabled_at` timestamp NULL DEFAULT NULL,
  `installed_by` bigint unsigned DEFAULT NULL,
  `enabled_by` bigint unsigned DEFAULT NULL,
  `source_hash` varchar(128) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci DEFAULT NULL,
  `created_at` timestamp NULL DEFAULT NULL,
  `updated_at` timestamp NULL DEFAULT NULL,
  PRIMARY KEY (`id`),
  UNIQUE KEY `integration_plugins_domain_slug_unique` (`domain`,`slug`),
  UNIQUE KEY `integration_plugins_domain_key_unique` (`domain`,`plugin_key`),
  KEY `integration_plugins_domain_status_index` (`domain`,`status`)
) ENGINE=InnoDB AUTO_INCREMENT=24 DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci COMMENT='插件注册表，记录插件标识、版本、清单指纹、能力清单与安装启用状态';
/*!40101 SET character_set_client = @saved_cs_client */;

DROP TABLE IF EXISTS `invoice_items`;
/*!40101 SET @saved_cs_client     = @@character_set_client */;
/*!50503 SET character_set_client = utf8mb4 */;
CREATE TABLE `invoice_items` (
  `id` bigint unsigned NOT NULL AUTO_INCREMENT COMMENT '账单明细自增主键',
  `invoice_id` bigint unsigned NOT NULL COMMENT '所属账单ID',
  `item_name` varchar(200) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci NOT NULL COMMENT '明细名称',
  `item_type` varchar(30) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci NOT NULL DEFAULT 'normal' COMMENT '明细类型：normal/config/addon/discount/refund 等',
  `quantity` int unsigned NOT NULL DEFAULT '1' COMMENT '明细数量',
  `unit_price` decimal(12,2) NOT NULL DEFAULT '0.00' COMMENT '明细单价',
  `discount_amount` decimal(12,2) NOT NULL DEFAULT '0.00' COMMENT '明细优惠金额',
  `line_amount` decimal(12,2) NOT NULL DEFAULT '0.00' COMMENT '明细小计金额',
  `meta_json` json DEFAULT NULL COMMENT '明细扩展快照 JSON',
  `created_at` timestamp NULL DEFAULT NULL COMMENT '创建时间',
  `updated_at` timestamp NULL DEFAULT NULL COMMENT '更新时间',
  PRIMARY KEY (`id`),
  KEY `invoice_items_invoice_id_index` (`invoice_id`),
  CONSTRAINT `fk_invoice_items_invoice_id` FOREIGN KEY (`invoice_id`) REFERENCES `invoices` (`id`) ON DELETE CASCADE
) ENGINE=InnoDB AUTO_INCREMENT=3099 DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci COMMENT='账单明细表，记录账单内每个收费项目和快照信息';
/*!40101 SET character_set_client = @saved_cs_client */;

DROP TABLE IF EXISTS `invoices`;
/*!40101 SET @saved_cs_client     = @@character_set_client */;
/*!50503 SET character_set_client = utf8mb4 */;
CREATE TABLE `invoices` (
  `id` bigint unsigned NOT NULL AUTO_INCREMENT COMMENT '账单自增主键',
  `invoice_no` varchar(32) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci NOT NULL COMMENT '业务账单号，对外展示和支付关联使用',
  `user_id` bigint unsigned NOT NULL COMMENT '所属用户ID',
  `order_id` bigint unsigned DEFAULT NULL COMMENT '内部订单/开通投影ID，仅用于流程追踪',
  `origin_invoice_id` bigint unsigned DEFAULT NULL COMMENT '原账单ID：退款或调整红字账单指向被冲正的账单',
  `product_id` bigint unsigned DEFAULT NULL COMMENT '关联商品ID，手工账单可为空',
  `product_spec_snapshot` varchar(255) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci DEFAULT NULL COMMENT '账单生成时的商品规格展示快照',
  `product_type_snapshot` varchar(100) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci DEFAULT NULL COMMENT '账单生成时的商品类型快照',
  `service_id` bigint unsigned DEFAULT NULL COMMENT '关联服务实例ID',
  `coupon_id` bigint unsigned DEFAULT NULL COMMENT '使用的优惠券模板ID',
  `user_coupon_id` bigint unsigned DEFAULT NULL COMMENT '使用的用户优惠券ID',
  `coupon_code` varchar(100) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci DEFAULT NULL COMMENT '使用的优惠码快照',
  `type` varchar(20) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci NOT NULL DEFAULT 'normal' COMMENT '账单类型：normal/new/renew/recharge/deduction/referral_credit/manual/upgrade',
  `amount` decimal(12,2) NOT NULL COMMENT '账单应收金额',
  `currency` varchar(3) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci NOT NULL DEFAULT 'CNY' COMMENT '币种，固定 CNY',
  `discount` decimal(12,2) NOT NULL DEFAULT '0.00' COMMENT '账单优惠抵扣金额',
  `member_discount_amount` decimal(12,2) NOT NULL DEFAULT '0.00' COMMENT '会员等级×营销组折扣减免金额',
  `billing_cycle` varchar(30) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci DEFAULT NULL COMMENT '计费周期：monthly/quarterly/annually/onetime 等',
  `quantity` int unsigned NOT NULL DEFAULT '1' COMMENT '购买数量或计费数量',
  `config_snapshot` json DEFAULT NULL COMMENT '下单配置快照 JSON',
  `config_pricing_snapshot` json DEFAULT NULL COMMENT '配置项计价快照 JSON',
  `fulfillment_pending` tinyint(1) NOT NULL DEFAULT '0' COMMENT '已付待履约标记：1=已付款但开通未完成',
  `fulfillment_pending_at` timestamp NULL DEFAULT NULL COMMENT '已付待履约标记写入时间，供超时扫描使用',
  `fulfillment_cleared_at` timestamp NULL DEFAULT NULL COMMENT '待履约标记清除时间，空=尚未清除',
  `requires_refund` tinyint(1) NOT NULL DEFAULT '0' COMMENT '人工退款标记：1=自动履约已放弃，转人工退款',
  `coupon_snapshot` json DEFAULT NULL COMMENT '优惠券使用快照 JSON',
  `member_discount_snapshot` json DEFAULT NULL COMMENT '会员折扣命中快照 JSON',
  `paid_amount` decimal(12,2) NOT NULL DEFAULT '0.00' COMMENT '已支付入账金额',
  `status` tinyint NOT NULL DEFAULT '0' COMMENT '账单状态：0待支付 1已支付 4已取消 5已退款',
  `due_date` date DEFAULT NULL COMMENT '账单到期日（付款期限）',
  `paid_at` timestamp NULL DEFAULT NULL COMMENT '账单支付完成时间',
  `refund_trace_id` varchar(64) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci DEFAULT NULL COMMENT '退款链路追踪号',
  `refund_method` varchar(32) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci DEFAULT NULL COMMENT '退款方式',
  `refund_amount` decimal(12,2) DEFAULT NULL COMMENT '累计已退款金额（含部分退款标记，逐次累加；全额退款时等于可退基数）',
  `refunded_at` timestamp NULL DEFAULT NULL COMMENT '退款完成时间',
  `created_at` timestamp NULL DEFAULT NULL COMMENT '创建时间',
  `updated_at` timestamp NULL DEFAULT NULL COMMENT '更新时间',
  `remark` varchar(255) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci DEFAULT NULL COMMENT '账单备注',
  `operator` varchar(50) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci DEFAULT NULL COMMENT '操作人快照',
  `trace_id` varchar(64) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci DEFAULT NULL COMMENT '链路追踪号',
  PRIMARY KEY (`id`),
  UNIQUE KEY `invoices_invoice_no_unique` (`invoice_no`),
  KEY `invoices_status_due_date_index` (`status`,`due_date`),
  KEY `invoices_user_status_id_idx` (`user_id`,`status`,`id`),
  KEY `invoices_status_paid_at_idx` (`status`,`paid_at`),
  KEY `invoices_order_id_idx` (`order_id`),
  KEY `invoices_trace_id_idx` (`trace_id`),
  KEY `invoices_product_id_idx` (`product_id`),
  KEY `invoices_service_id_idx` (`service_id`) /*!80000 INVISIBLE */,
  KEY `invoices_user_status_created_idx` (`user_id`,`status`,`created_at`),
  KEY `fk_invoices_user_coupon_id` (`user_coupon_id`),
  KEY `idx_stage2_invoices_coupon_id` (`coupon_id`),
  KEY `invoices_origin_invoice_id_foreign` (`origin_invoice_id`),
  KEY `invoices_created_at_idx` (`created_at`),
  KEY `invoices_fulfillment_pending_idx` (`fulfillment_pending`,`fulfillment_pending_at`),
  KEY `invoices_requires_refund_idx` (`requires_refund`,`id`),
  KEY `invoices_service_status_id_idx` (`service_id`,`status`,`id`),
  CONSTRAINT `fk_invoices_order_id` FOREIGN KEY (`order_id`) REFERENCES `orders` (`id`) ON DELETE SET NULL,
  CONSTRAINT `fk_invoices_product_id` FOREIGN KEY (`product_id`) REFERENCES `products` (`id`) ON DELETE RESTRICT,
  CONSTRAINT `fk_invoices_user_coupon_id` FOREIGN KEY (`user_coupon_id`) REFERENCES `user_coupons` (`id`) ON DELETE SET NULL,
  CONSTRAINT `fk_invoices_user_id` FOREIGN KEY (`user_id`) REFERENCES `users` (`id`) ON DELETE RESTRICT,
  CONSTRAINT `fk_stage2_invoices_coupon_id` FOREIGN KEY (`coupon_id`) REFERENCES `coupons` (`id`) ON DELETE SET NULL,
  CONSTRAINT `fk_stage2_invoices_service_id` FOREIGN KEY (`service_id`) REFERENCES `services` (`id`) ON DELETE SET NULL,
  CONSTRAINT `invoices_origin_invoice_id_foreign` FOREIGN KEY (`origin_invoice_id`) REFERENCES `invoices` (`id`) ON DELETE SET NULL
) ENGINE=InnoDB AUTO_INCREMENT=3339 DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci COMMENT='账单主表，所有购买、续费、充值、扣款和退款流程以账单为财务入口';
/*!40101 SET character_set_client = @saved_cs_client */;

DROP TABLE IF EXISTS `jobs`;
/*!40101 SET @saved_cs_client     = @@character_set_client */;
/*!50503 SET character_set_client = utf8mb4 */;
CREATE TABLE `jobs` (
  `id` bigint unsigned NOT NULL AUTO_INCREMENT,
  `queue` varchar(255) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci NOT NULL,
  `payload` longtext CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci NOT NULL,
  `attempts` tinyint unsigned NOT NULL,
  `reserved_at` int unsigned DEFAULT NULL,
  `available_at` int unsigned NOT NULL,
  `created_at` int unsigned NOT NULL,
  PRIMARY KEY (`id`),
  KEY `jobs_queue_index` (`queue`)
) ENGINE=InnoDB AUTO_INCREMENT=89756 DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci COMMENT='框架队列作业表，保存待执行作业的载荷、重试次数与可见时间';
/*!40101 SET character_set_client = @saved_cs_client */;

DROP TABLE IF EXISTS `marketing_product_group_items`;
/*!40101 SET @saved_cs_client     = @@character_set_client */;
/*!50503 SET character_set_client = utf8mb4 */;
CREATE TABLE `marketing_product_group_items` (
  `id` bigint unsigned NOT NULL AUTO_INCREMENT,
  `marketing_product_group_id` bigint unsigned NOT NULL,
  `product_id` bigint unsigned NOT NULL,
  `created_at` timestamp NULL DEFAULT NULL,
  `updated_at` timestamp NULL DEFAULT NULL,
  PRIMARY KEY (`id`),
  UNIQUE KEY `marketing_product_group_items_group_product_unique` (`marketing_product_group_id`,`product_id`),
  KEY `marketing_product_group_items_product_idx` (`product_id`),
  CONSTRAINT `fk_mpgi_group` FOREIGN KEY (`marketing_product_group_id`) REFERENCES `marketing_product_groups` (`id`) ON DELETE RESTRICT,
  CONSTRAINT `fk_mpgi_product` FOREIGN KEY (`product_id`) REFERENCES `products` (`id`) ON DELETE RESTRICT
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci COMMENT='营销产品组成员表，记录营销组包含的商品';
/*!40101 SET character_set_client = @saved_cs_client */;

DROP TABLE IF EXISTS `marketing_product_groups`;
/*!40101 SET @saved_cs_client     = @@character_set_client */;
/*!50503 SET character_set_client = utf8mb4 */;
CREATE TABLE `marketing_product_groups` (
  `id` bigint unsigned NOT NULL AUTO_INCREMENT,
  `name` varchar(50) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci NOT NULL COMMENT '营销组名称',
  `sort_order` int unsigned NOT NULL DEFAULT '0' COMMENT '排序值，越小越靠前',
  `created_at` timestamp NULL DEFAULT NULL,
  `updated_at` timestamp NULL DEFAULT NULL,
  PRIMARY KEY (`id`),
  UNIQUE KEY `marketing_product_groups_name_unique` (`name`),
  KEY `marketing_product_groups_sort_idx` (`sort_order`,`id`)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci COMMENT='营销产品组表，为会员等级折扣等营销规则提供商品分组';
/*!40101 SET character_set_client = @saved_cs_client */;

DROP TABLE IF EXISTS `media_files`;
/*!40101 SET @saved_cs_client     = @@character_set_client */;
/*!50503 SET character_set_client = utf8mb4 */;
CREATE TABLE `media_files` (
  `id` bigint unsigned NOT NULL AUTO_INCREMENT,
  `filename` varchar(255) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci NOT NULL,
  `path` varchar(500) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci NOT NULL COMMENT '相对路径，如 /uploads/content/20260419/cover_xxx.jpg',
  `url` varchar(500) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci NOT NULL COMMENT '完整访问 URL',
  `mime_type` varchar(100) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci DEFAULT NULL,
  `size` bigint unsigned NOT NULL DEFAULT '0' COMMENT '文件大小(字节)',
  `width` int unsigned DEFAULT NULL COMMENT '图片宽度',
  `height` int unsigned DEFAULT NULL COMMENT '图片高度',
  `group` varchar(50) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci NOT NULL DEFAULT 'content' COMMENT '分组: content, avatar, brand 等',
  `disk` varchar(24) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci NOT NULL DEFAULT 'local' COMMENT '存储驱动标识：local 或远程存储插件 slug',
  `object_key` varchar(500) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci DEFAULT NULL COMMENT '远程对象键（完整键，含 media/ 前缀段）；本地行为 NULL',
  `uploaded_by` bigint unsigned NOT NULL DEFAULT '0' COMMENT '上传管理员ID',
  `created_at` timestamp NULL DEFAULT NULL,
  `updated_at` timestamp NULL DEFAULT NULL,
  PRIMARY KEY (`id`),
  KEY `media_files_group_index` (`group`),
  KEY `media_files_uploaded_by_index` (`uploaded_by`),
  KEY `media_files_created_at_index` (`created_at`),
  KEY `media_files_disk_index` (`disk`)
) ENGINE=InnoDB AUTO_INCREMENT=73 DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci COMMENT='媒体文件登记表，记录素材路径、类型、尺寸与所属分组';
/*!40101 SET character_set_client = @saved_cs_client */;

DROP TABLE IF EXISTS `member_level_group_discounts`;
/*!40101 SET @saved_cs_client     = @@character_set_client */;
/*!50503 SET character_set_client = utf8mb4 */;
CREATE TABLE `member_level_group_discounts` (
  `id` bigint unsigned NOT NULL AUTO_INCREMENT,
  `member_level_id` bigint unsigned NOT NULL COMMENT '关联 member_levels.id',
  `marketing_product_group_id` bigint unsigned NOT NULL COMMENT '关联 marketing_product_groups.id',
  `discount_type` tinyint NOT NULL COMMENT '1=百分比(折后保留,bates语义) 2=固定金额减免',
  `discount_value` decimal(12,2) NOT NULL DEFAULT '100.00' COMMENT '百分比时0-100；固定金额时减免额',
  `created_at` timestamp NULL DEFAULT NULL,
  `updated_at` timestamp NULL DEFAULT NULL,
  PRIMARY KEY (`id`),
  UNIQUE KEY `member_level_group_discounts_level_group_unique` (`member_level_id`,`marketing_product_group_id`),
  KEY `member_level_group_discounts_group_idx` (`marketing_product_group_id`),
  CONSTRAINT `fk_mlgd_group` FOREIGN KEY (`marketing_product_group_id`) REFERENCES `marketing_product_groups` (`id`) ON DELETE RESTRICT,
  CONSTRAINT `fk_mlgd_level` FOREIGN KEY (`member_level_id`) REFERENCES `member_levels` (`id`) ON DELETE RESTRICT
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci COMMENT='会员等级与营销组折扣矩阵表，折扣类型为保留比例时 90 表示九折';
/*!40101 SET character_set_client = @saved_cs_client */;

DROP TABLE IF EXISTS `member_levels`;
/*!40101 SET @saved_cs_client     = @@character_set_client */;
/*!50503 SET character_set_client = utf8mb4 */;
CREATE TABLE `member_levels` (
  `id` bigint unsigned NOT NULL AUTO_INCREMENT,
  `name` varchar(50) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci NOT NULL,
  `status` tinyint NOT NULL DEFAULT '1' COMMENT '0=禁用 1=启用',
  `remark` varchar(255) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci DEFAULT NULL,
  `created_at` timestamp NULL DEFAULT NULL,
  `updated_at` timestamp NULL DEFAULT NULL,
  PRIMARY KEY (`id`)
) ENGINE=InnoDB AUTO_INCREMENT=9 DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci COMMENT='会员等级表，记录等级名称、启用状态与备注';
/*!40101 SET character_set_client = @saved_cs_client */;

DROP TABLE IF EXISTS `message_configurations`;
/*!40101 SET @saved_cs_client     = @@character_set_client */;
/*!50503 SET character_set_client = utf8mb4 */;
CREATE TABLE `message_configurations` (
  `id` bigint unsigned NOT NULL AUTO_INCREMENT,
  `audience` varchar(16) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci NOT NULL COMMENT '接收对象：customer 客户、admin 管理员',
  `message_type` varchar(64) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci NOT NULL COMMENT '核心声明的消息场景编码，不允许后台自由新增',
  `configuration_encrypted` mediumtext CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci NOT NULL COMMENT '该场景全部接收组与渠道配置的加密密文，禁止回显',
  `revision` int unsigned NOT NULL DEFAULT '1' COMMENT '整条配置的乐观锁修订号，从 1 递增',
  `created_at` timestamp NULL DEFAULT NULL,
  `updated_at` timestamp NULL DEFAULT NULL,
  PRIMARY KEY (`id`),
  UNIQUE KEY `message_configurations_audience_type_unique` (`audience`,`message_type`)
) ENGINE=InnoDB AUTO_INCREMENT=36 DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci COMMENT='消息场景配置表，按受众与场景加密保存接收组与渠道策略';
/*!40101 SET character_set_client = @saved_cs_client */;

DROP TABLE IF EXISTS `message_deliveries`;
/*!40101 SET @saved_cs_client     = @@character_set_client */;
/*!50503 SET character_set_client = utf8mb4 */;
CREATE TABLE `message_deliveries` (
  `id` bigint unsigned NOT NULL AUTO_INCREMENT,
  `recipient_id` bigint unsigned NOT NULL COMMENT '消息接收对象主键',
  `request_key` char(36) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci NOT NULL COMMENT '固定发送请求 UUID；重试保持不变',
  `channel` varchar(24) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci NOT NULL COMMENT '发送渠道编码',
  `channel_name` varchar(128) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci NOT NULL DEFAULT '' COMMENT '发送通道名称快照',
  `payload_encrypted` mediumtext CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci NOT NULL COMMENT '收件地址与模板渲染结果的加密快照，禁止写入日志或队列',
  `status` varchar(24) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci NOT NULL DEFAULT 'pending' COMMENT 'pending、processing、accepted、delivered、failed、unknown',
  `attempts` int unsigned NOT NULL DEFAULT '0' COMMENT '实际领取次数',
  `next_attempt_at` datetime NOT NULL COMMENT '允许再次投递的时间',
  `queue_after` datetime NOT NULL COMMENT '队列补投租约到期时间',
  `lease_key` varchar(64) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci NOT NULL DEFAULT '' COMMENT '发送进程领取令牌',
  `lease_until` timestamp NULL DEFAULT NULL COMMENT '领取租约截止时间',
  `error_code` varchar(64) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci NOT NULL DEFAULT '' COMMENT '不含厂商响应正文的安全错误编码',
  `created_at` timestamp NULL DEFAULT NULL,
  `updated_at` timestamp NULL DEFAULT NULL,
  PRIMARY KEY (`id`),
  UNIQUE KEY `message_deliveries_recipient_channel_unique` (`recipient_id`,`channel`),
  UNIQUE KEY `message_deliveries_request_key_unique` (`request_key`),
  KEY `message_deliveries_due_idx` (`status`,`next_attempt_at`,`queue_after`)
) ENGINE=InnoDB AUTO_INCREMENT=95 DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci COMMENT='消息投递任务表，承载事务 Outbox 与租约状态机';
/*!40101 SET character_set_client = @saved_cs_client */;

DROP TABLE IF EXISTS `message_delivery_attempt_logs`;
/*!40101 SET @saved_cs_client     = @@character_set_client */;
/*!50503 SET character_set_client = utf8mb4 */;
CREATE TABLE `message_delivery_attempt_logs` (
  `id` bigint unsigned NOT NULL AUTO_INCREMENT,
  `delivery_id` bigint unsigned NOT NULL COMMENT '投递任务主键',
  `attempt_no` int unsigned NOT NULL COMMENT '任务尝试序号',
  `status` varchar(24) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci NOT NULL COMMENT '本次发送状态',
  `error_code` varchar(64) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci NOT NULL DEFAULT '' COMMENT '安全错误编码',
  `duration_ms` int unsigned NOT NULL DEFAULT '0' COMMENT '发送耗时毫秒',
  `created_at` datetime NOT NULL COMMENT '领取开始时间',
  `finished_at` timestamp NULL DEFAULT NULL COMMENT '尝试结束时间',
  PRIMARY KEY (`id`),
  UNIQUE KEY `message_delivery_attempt_logs_unique` (`delivery_id`,`attempt_no`),
  KEY `message_delivery_attempt_logs_time_idx` (`delivery_id`,`created_at`)
) ENGINE=InnoDB AUTO_INCREMENT=101 DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci COMMENT='消息投递逐次尝试表，记录状态、安全错误码与耗时';
/*!40101 SET character_set_client = @saved_cs_client */;

DROP TABLE IF EXISTS `message_delivery_attempts`;
/*!40101 SET @saved_cs_client     = @@character_set_client */;
/*!50503 SET character_set_client = utf8mb4 */;
CREATE TABLE `message_delivery_attempts` (
  `id` bigint unsigned NOT NULL AUTO_INCREMENT,
  `message_log_id` bigint unsigned NOT NULL COMMENT 'message_logs.id',
  `attempt_no` int unsigned NOT NULL COMMENT '同一投递内的尝试序号，从 1 开始',
  `status` varchar(24) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci NOT NULL COMMENT '尝试结果: success, failed',
  `error_code` varchar(64) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci NOT NULL DEFAULT '' COMMENT '异常类名，不含厂商响应正文',
  `error_msg` varchar(500) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci DEFAULT NULL COMMENT '失败摘要，最多 500 字',
  `duration_ms` int unsigned NOT NULL DEFAULT '0' COMMENT '本次尝试耗时毫秒',
  `created_at` datetime NOT NULL COMMENT '尝试开始时间',
  `finished_at` datetime DEFAULT NULL COMMENT '尝试结束时间',
  PRIMARY KEY (`id`),
  UNIQUE KEY `message_delivery_attempts_unique` (`message_log_id`,`attempt_no`),
  KEY `message_delivery_attempts_log_time_index` (`message_log_id`,`created_at`),
  CONSTRAINT `message_delivery_attempts_message_log_id_fk` FOREIGN KEY (`message_log_id`) REFERENCES `message_logs` (`id`) ON DELETE CASCADE
) ENGINE=InnoDB AUTO_INCREMENT=72 DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci COMMENT='消息投递尝试表，同一逻辑投递可有多条尝试，记录结果与耗时';
/*!40101 SET character_set_client = @saved_cs_client */;

DROP TABLE IF EXISTS `message_logs`;
/*!40101 SET @saved_cs_client     = @@character_set_client */;
/*!50503 SET character_set_client = utf8mb4 */;
CREATE TABLE `message_logs` (
  `id` bigint unsigned NOT NULL AUTO_INCREMENT COMMENT '消息日志ID',
  `plugin_id` bigint unsigned DEFAULT NULL COMMENT '插件ID',
  `driver_key` varchar(120) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci DEFAULT NULL COMMENT '驱动标识',
  `trace_id` varchar(64) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci DEFAULT NULL COMMENT '链路追踪ID',
  `delivery_key` varchar(36) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci DEFAULT NULL COMMENT '跨队列重试稳定的投递键；非队列渠道为 NULL',
  `channel` varchar(20) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci NOT NULL COMMENT '消息渠道：email/sms',
  `recipient` varchar(255) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci NOT NULL COMMENT '接收人邮箱或手机号',
  `template_code` varchar(120) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci DEFAULT NULL COMMENT '业务模板编码或供应商模板ID',
  `subject` varchar(255) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci DEFAULT NULL COMMENT '邮件主题',
  `content` mediumtext CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci NOT NULL COMMENT '发送内容快照',
  `params_json` json DEFAULT NULL COMMENT '渲染参数快照',
  `provider` varchar(120) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci DEFAULT NULL COMMENT '供应商或驱动',
  `request_id` varchar(100) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci DEFAULT NULL COMMENT '供应商请求ID',
  `status` varchar(24) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci NOT NULL DEFAULT 'pending' COMMENT '发送状态',
  `error_msg` text CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci COMMENT '失败原因',
  `sent_at` timestamp NULL DEFAULT NULL COMMENT '发送完成时间',
  `origin_type` varchar(50) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci DEFAULT NULL COMMENT '来源类型快照',
  `origin_id` bigint unsigned DEFAULT NULL COMMENT '来源ID快照',
  `created_at` timestamp NULL DEFAULT NULL,
  `updated_at` timestamp NULL DEFAULT NULL,
  PRIMARY KEY (`id`),
  UNIQUE KEY `message_logs_channel_delivery_key_unique` (`channel`,`delivery_key`),
  KEY `message_logs_recipient_created_at_idx` (`recipient`,`created_at`),
  KEY `message_logs_driver_created_idx` (`driver_key`,`created_at`),
  KEY `message_logs_plugin_created_idx` (`plugin_id`,`created_at`),
  KEY `message_logs_channel_driver_idx` (`channel`,`driver_key`,`created_at`),
  KEY `message_logs_origin_idx` (`origin_type`,`origin_id`),
  KEY `message_logs_trace_idx` (`trace_id`),
  KEY `message_logs_request_id_idx` (`request_id`),
  KEY `message_logs_delivery_key_index` (`delivery_key`),
  CONSTRAINT `message_logs_plugin_fk` FOREIGN KEY (`plugin_id`) REFERENCES `integration_plugins` (`id`) ON DELETE SET NULL
) ENGINE=InnoDB AUTO_INCREMENT=4747 DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci COMMENT='消息发送日志表，记录渠道、收件方、模板、投递状态与来源对象';
/*!40101 SET character_set_client = @saved_cs_client */;

DROP TABLE IF EXISTS `message_recipients`;
/*!40101 SET @saved_cs_client     = @@character_set_client */;
/*!50503 SET character_set_client = utf8mb4 */;
CREATE TABLE `message_recipients` (
  `id` bigint unsigned NOT NULL AUTO_INCREMENT,
  `message_id` bigint unsigned NOT NULL COMMENT '逻辑消息主键',
  `audience` varchar(16) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci NOT NULL COMMENT 'customer 客户、admin 管理员、robot 群机器人',
  `account_id` bigint unsigned NOT NULL DEFAULT '0' COMMENT '客户或管理员主键；群机器人为 0',
  `target_key` varchar(64) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci NOT NULL COMMENT '账户或机器人渠道唯一标识',
  `group_key` varchar(64) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci NOT NULL DEFAULT '' COMMENT '来源接收组标识',
  `group_name` varchar(128) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci NOT NULL DEFAULT '' COMMENT '来源接收组名称快照',
  `read_at` timestamp NULL DEFAULT NULL COMMENT '站内消息阅读时间；发送成功不等于已读',
  `created_at` datetime NOT NULL COMMENT '接收对象生成时间',
  PRIMARY KEY (`id`),
  UNIQUE KEY `message_recipients_message_target_unique` (`message_id`,`audience`,`target_key`),
  KEY `message_recipients_audience_account_idx` (`audience`,`account_id`,`read_at`)
) ENGINE=InnoDB AUTO_INCREMENT=95 DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci COMMENT='消息接收对象表，记录收件人与站内已读状态';
/*!40101 SET character_set_client = @saved_cs_client */;

DROP TABLE IF EXISTS `message_scene_templates`;
/*!40101 SET @saved_cs_client     = @@character_set_client */;
/*!50503 SET character_set_client = utf8mb4 */;
CREATE TABLE `message_scene_templates` (
  `id` bigint unsigned NOT NULL AUTO_INCREMENT,
  `audience` varchar(16) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci NOT NULL COMMENT 'customer 客户、admin 管理员',
  `scene_code` varchar(64) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci NOT NULL COMMENT '消息场景编码',
  `channel` varchar(20) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci NOT NULL COMMENT '模板渠道：email、sms',
  `template_code` varchar(64) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci NOT NULL COMMENT '通知模板编码',
  `sort_order` int unsigned NOT NULL DEFAULT '0' COMMENT '同场景同渠道内的候选顺序',
  `created_at` timestamp NULL DEFAULT NULL,
  `updated_at` timestamp NULL DEFAULT NULL,
  PRIMARY KEY (`id`),
  UNIQUE KEY `message_scene_templates_unique` (`audience`,`scene_code`,`channel`,`template_code`),
  KEY `message_scene_templates_scene_channel_idx` (`scene_code`,`channel`)
) ENGINE=InnoDB AUTO_INCREMENT=155 DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci COMMENT='消息场景与通知模板关联表，承载一个场景多渠道多模板关系';
/*!40101 SET character_set_client = @saved_cs_client */;

DROP TABLE IF EXISTS `messages`;
/*!40101 SET @saved_cs_client     = @@character_set_client */;
/*!50503 SET character_set_client = utf8mb4 */;
CREATE TABLE `messages` (
  `id` bigint unsigned NOT NULL AUTO_INCREMENT,
  `event_key` varchar(64) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci NOT NULL COMMENT '业务事件幂等摘要，同一事件重复发布只落一条',
  `scene` varchar(64) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci NOT NULL COMMENT '固定消息场景编码',
  `purpose` varchar(24) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci NOT NULL COMMENT '用途：notification、system、verification',
  `business_type` varchar(64) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci NOT NULL COMMENT '业务对象类型',
  `business_id` bigint unsigned NOT NULL COMMENT '关联业务对象主键',
  `created_at` datetime NOT NULL COMMENT '事件记录时间',
  PRIMARY KEY (`id`),
  UNIQUE KEY `messages_event_key_unique` (`event_key`),
  KEY `messages_scene_created_idx` (`scene`,`created_at`)
) ENGINE=InnoDB AUTO_INCREMENT=101 DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci COMMENT='业务消息流水表，记录幂等事件与业务对象引用';
/*!40101 SET character_set_client = @saved_cs_client */;

DROP TABLE IF EXISTS `migrations`;
/*!40101 SET @saved_cs_client     = @@character_set_client */;
/*!50503 SET character_set_client = utf8mb4 */;
CREATE TABLE `migrations` (
  `id` int unsigned NOT NULL AUTO_INCREMENT,
  `migration` varchar(255) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci NOT NULL,
  `batch` int NOT NULL,
  PRIMARY KEY (`id`)
) ENGINE=InnoDB AUTO_INCREMENT=333 DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci COMMENT='框架迁移账本表，记录已执行迁移文件名与批次';
/*!40101 SET character_set_client = @saved_cs_client */;

DROP TABLE IF EXISTS `notice_reads`;
/*!40101 SET @saved_cs_client     = @@character_set_client */;
/*!50503 SET character_set_client = utf8mb4 */;
CREATE TABLE `notice_reads` (
  `id` bigint unsigned NOT NULL AUTO_INCREMENT,
  `user_id` bigint unsigned NOT NULL,
  `article_id` bigint unsigned NOT NULL,
  `read_at` timestamp NOT NULL,
  `created_at` timestamp NOT NULL DEFAULT CURRENT_TIMESTAMP,
  PRIMARY KEY (`id`),
  UNIQUE KEY `notice_reads_user_id_article_id_unique` (`user_id`,`article_id`),
  KEY `notice_reads_article_id_index` (`article_id`),
  CONSTRAINT `fk_stage2_notice_reads_article_id` FOREIGN KEY (`article_id`) REFERENCES `content_articles` (`id`) ON DELETE CASCADE,
  CONSTRAINT `fk_stage2_notice_reads_user_id` FOREIGN KEY (`user_id`) REFERENCES `users` (`id`) ON DELETE CASCADE
) ENGINE=InnoDB AUTO_INCREMENT=558 DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci COMMENT='公告已读表，记录会员阅读公告的时间';
/*!40101 SET character_set_client = @saved_cs_client */;

DROP TABLE IF EXISTS `notification_templates`;
/*!40101 SET @saved_cs_client     = @@character_set_client */;
/*!50503 SET character_set_client = utf8mb4 */;
CREATE TABLE `notification_templates` (
  `id` bigint unsigned NOT NULL AUTO_INCREMENT,
  `channel` varchar(20) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci NOT NULL,
  `code` varchar(64) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci NOT NULL,
  `name` varchar(120) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci NOT NULL,
  `description` varchar(500) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci NOT NULL DEFAULT '',
  `audience` varchar(20) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci NOT NULL DEFAULT 'user',
  `scene_code` varchar(64) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci DEFAULT NULL COMMENT '所属消息场景编码；未映射为 __unmapped',
  `subject` varchar(255) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci DEFAULT NULL,
  `content` longtext CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci NOT NULL,
  `variables_json` json DEFAULT NULL,
  `provider_variables_json` json DEFAULT NULL,
  `provider_template_id` varchar(120) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci DEFAULT NULL,
  `is_enabled` tinyint(1) NOT NULL DEFAULT '1',
  `is_custom` tinyint(1) NOT NULL DEFAULT '0',
  `sort_order` int unsigned NOT NULL DEFAULT '0',
  `created_at` timestamp NULL DEFAULT NULL,
  `updated_at` timestamp NULL DEFAULT NULL,
  PRIMARY KEY (`id`),
  UNIQUE KEY `notification_templates_channel_code_unique` (`channel`,`code`),
  KEY `notification_templates_channel_audience_enabled_index` (`channel`,`audience`,`is_enabled`),
  KEY `notification_templates_scene_index` (`scene_code`,`channel`)
) ENGINE=InnoDB AUTO_INCREMENT=1031 DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci COMMENT='通知模板表，按渠道维护模板编码、正文、变量与运营商模板号';
/*!40101 SET character_set_client = @saved_cs_client */;

DROP TABLE IF EXISTS `orders`;
/*!40101 SET @saved_cs_client     = @@character_set_client */;
/*!50503 SET character_set_client = utf8mb4 */;
CREATE TABLE `orders` (
  `id` bigint unsigned NOT NULL AUTO_INCREMENT,
  `order_no` varchar(32) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci NOT NULL COMMENT '业务订单号，对外展示与对账使用',
  `user_id` bigint unsigned NOT NULL COMMENT '下单用户ID',
  `product_id` bigint unsigned DEFAULT NULL COMMENT '关联商品ID',
  `product_spec_snapshot` varchar(200) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci DEFAULT NULL COMMENT '下单时的商品规格展示快照',
  `product_type_snapshot` varchar(50) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci DEFAULT NULL COMMENT '下单时的商品类型快照',
  `service_id` bigint unsigned DEFAULT NULL COMMENT '关联服务实例ID',
  `type` varchar(20) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci NOT NULL COMMENT 'new|renew|upgrade|downgrade',
  `coupon_id` bigint unsigned DEFAULT NULL COMMENT '使用的优惠券模板ID',
  `user_coupon_id` bigint unsigned DEFAULT NULL COMMENT '使用的用户优惠券ID',
  `coupon_code` varchar(50) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci DEFAULT NULL COMMENT '使用的优惠码快照',
  `amount` decimal(12,2) NOT NULL COMMENT '订单应收金额',
  `currency` varchar(3) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci NOT NULL DEFAULT 'CNY' COMMENT '币种，固定 CNY',
  `discount` decimal(12,2) NOT NULL DEFAULT '0.00' COMMENT '订单优惠抵扣金额',
  `member_discount_amount` decimal(12,2) NOT NULL DEFAULT '0.00' COMMENT '会员等级×营销组折扣减免金额',
  `paid_amount` decimal(12,2) NOT NULL DEFAULT '0.00' COMMENT '已支付入账金额',
  `refund_amount` decimal(12,2) NOT NULL DEFAULT '0.00' COMMENT '累计已退款金额（账单退款标记投影，由 TradeLifecycleService 唯一写入）',
  `billing_cycle` varchar(20) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci DEFAULT NULL COMMENT '计费周期：monthly/quarterly/semiannually/annually/biennially/triennially/onetime',
  `quantity` int unsigned NOT NULL DEFAULT '1' COMMENT '购买数量',
  `config_snapshot` json DEFAULT NULL COMMENT '下单配置快照 JSON',
  `config_pricing_snapshot` json DEFAULT NULL COMMENT '配置项计价快照 JSON',
  `provision_plan_json` json DEFAULT NULL COMMENT '下单时冻结的履约计划：option_id→value、上游商品、供应商绑定、主机名、os_sub_id',
  `coupon_snapshot` json DEFAULT NULL COMMENT '优惠券使用快照 JSON',
  `member_discount_snapshot` json DEFAULT NULL COMMENT '会员折扣命中快照 JSON',
  `service_snapshot` json DEFAULT NULL COMMENT '服务实例快照：{instance_id, hostname}',
  `status` tinyint NOT NULL DEFAULT '0' COMMENT '订单状态：0待支付 1已支付 4已取消 5已退款',
  `paid_at` timestamp NULL DEFAULT NULL COMMENT '支付完成时间',
  `refunded_at` timestamp NULL DEFAULT NULL COMMENT '最近一次退款标记时间',
  `created_at` timestamp NULL DEFAULT NULL,
  `updated_at` timestamp NULL DEFAULT NULL,
  `remark` varchar(255) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci DEFAULT NULL COMMENT '备注',
  `operator` varchar(50) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci DEFAULT NULL COMMENT '操作人',
  `trace_id` varchar(64) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci DEFAULT NULL COMMENT '链路追踪号',
  `projection_type` varchar(32) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci NOT NULL DEFAULT 'provisioning' COMMENT '内部投影类型：provisioning=开通投影',
  PRIMARY KEY (`id`),
  UNIQUE KEY `orders_order_no_unique` (`order_no`),
  KEY `orders_user_status_id_idx` (`user_id`,`status`,`id`),
  KEY `orders_created_at_idx` (`created_at`),
  KEY `orders_status_type_created_at_idx` (`status`,`type`,`created_at`,`id`),
  KEY `orders_coupon_id_idx` (`coupon_id`),
  KEY `orders_user_coupon_id_idx` (`user_coupon_id`),
  KEY `orders_trace_id_idx` (`trace_id`),
  KEY `orders_product_id_idx` (`product_id`),
  KEY `orders_service_status_id_idx` (`service_id`,`status`,`id`),
  KEY `orders_projection_type_idx` (`projection_type`),
  CONSTRAINT `fk_stage2_orders_coupon_id` FOREIGN KEY (`coupon_id`) REFERENCES `coupons` (`id`) ON DELETE SET NULL,
  CONSTRAINT `fk_stage2_orders_product_id` FOREIGN KEY (`product_id`) REFERENCES `products` (`id`) ON DELETE RESTRICT,
  CONSTRAINT `fk_stage2_orders_service_id` FOREIGN KEY (`service_id`) REFERENCES `services` (`id`) ON DELETE SET NULL,
  CONSTRAINT `fk_stage2_orders_user_coupon_id` FOREIGN KEY (`user_coupon_id`) REFERENCES `user_coupons` (`id`) ON DELETE SET NULL,
  CONSTRAINT `fk_stage2_orders_user_id` FOREIGN KEY (`user_id`) REFERENCES `users` (`id`) ON DELETE RESTRICT
) ENGINE=InnoDB AUTO_INCREMENT=3349 DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci COMMENT='履约工单表，记录购买续费升降配的商品快照、金额、优惠与履约状态';
/*!40101 SET character_set_client = @saved_cs_client */;

DROP TABLE IF EXISTS `password_reset_tokens`;
/*!40101 SET @saved_cs_client     = @@character_set_client */;
/*!50503 SET character_set_client = utf8mb4 */;
CREATE TABLE `password_reset_tokens` (
  `email` varchar(255) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci NOT NULL,
  `token` varchar(255) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci NOT NULL,
  `created_at` timestamp NULL DEFAULT NULL,
  PRIMARY KEY (`email`)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci COMMENT='框架密码重置令牌表，按邮箱保存重置令牌与生成时间';
/*!40101 SET character_set_client = @saved_cs_client */;

DROP TABLE IF EXISTS `payment_callbacks`;
/*!40101 SET @saved_cs_client     = @@character_set_client */;
/*!50503 SET character_set_client = utf8mb4 */;
CREATE TABLE `payment_callbacks` (
  `id` bigint unsigned NOT NULL AUTO_INCREMENT COMMENT '支付回调自增主键',
  `payment_id` bigint unsigned NOT NULL COMMENT '关联支付记录ID',
  `plugin_id` bigint unsigned DEFAULT NULL COMMENT '来源支付插件ID',
  `gateway_key` varchar(120) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci DEFAULT NULL COMMENT '支付网关标识快照',
  `callback_type` varchar(20) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci NOT NULL COMMENT '回调类型：notify/query/refund 等',
  `gateway_trade_no` varchar(100) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci DEFAULT NULL COMMENT '第三方交易号',
  `payload_json` json DEFAULT NULL COMMENT '回调载荷 JSON',
  `is_verified` tinyint NOT NULL DEFAULT '0' COMMENT '验签结果：0未通过/未验签 1已通过',
  `received_at` timestamp NULL DEFAULT NULL COMMENT '收到回调时间',
  `remark` varchar(255) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci DEFAULT NULL COMMENT '回调备注或处理说明',
  `operator` varchar(50) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci DEFAULT NULL COMMENT '操作人快照',
  `trace_id` varchar(64) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci DEFAULT NULL COMMENT '链路追踪号',
  `created_at` timestamp NULL DEFAULT NULL COMMENT '创建时间',
  `updated_at` timestamp NULL DEFAULT NULL COMMENT '更新时间',
  PRIMARY KEY (`id`),
  UNIQUE KEY `payment_callbacks_payment_type_unique` (`payment_id`,`callback_type`),
  KEY `payment_callbacks_verified_received_idx` (`is_verified`,`received_at`),
  KEY `payment_callbacks_gateway_trade_no_idx` (`gateway_trade_no`),
  KEY `payment_callbacks_trace_id_idx` (`trace_id`),
  KEY `payment_callbacks_plugin_received_idx` (`plugin_id`,`received_at`),
  KEY `payment_callbacks_gateway_key_idx` (`gateway_key`,`received_at`),
  CONSTRAINT `fk_payment_callbacks_payment_id` FOREIGN KEY (`payment_id`) REFERENCES `payments` (`id`) ON DELETE CASCADE,
  CONSTRAINT `payment_callbacks_plugin_fk` FOREIGN KEY (`plugin_id`) REFERENCES `integration_plugins` (`id`) ON DELETE SET NULL
) ENGINE=InnoDB AUTO_INCREMENT=682 DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci COMMENT='支付回调审计表，保存第三方通知、查询、退款等回调验签结果';
/*!40101 SET character_set_client = @saved_cs_client */;

DROP TABLE IF EXISTS `payments`;
/*!40101 SET @saved_cs_client     = @@character_set_client */;
/*!50503 SET character_set_client = utf8mb4 */;
CREATE TABLE `payments` (
  `id` bigint unsigned NOT NULL AUTO_INCREMENT COMMENT '支付记录自增主键',
  `payment_no` varchar(32) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci NOT NULL COMMENT '内部支付单号',
  `user_id` bigint unsigned NOT NULL COMMENT '支付用户ID',
  `order_id` bigint unsigned DEFAULT NULL COMMENT '内部订单/开通投影ID，仅用于流程追踪',
  `invoice_id` bigint unsigned DEFAULT NULL COMMENT '关联账单ID',
  `plugin_id` bigint unsigned DEFAULT NULL COMMENT '来源支付插件ID',
  `plugin_key` varchar(120) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci DEFAULT NULL COMMENT '来源支付插件标识快照，卸载插件后仍可追溯',
  `plugin_name` varchar(120) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci DEFAULT NULL COMMENT '来源支付插件名称快照，用于展示与对账',
  `gateway_key` varchar(120) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci DEFAULT NULL COMMENT '支付网关标识快照',
  `payment_type` varchar(20) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci DEFAULT NULL COMMENT '网关内支付类型快照，如 wxpay/alipay，区分同插件下的多条通道',
  `option_key` varchar(120) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci DEFAULT NULL COMMENT '下单所选通道标识快照，如 yipay:wxpay',
  `option_name` varchar(120) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci DEFAULT NULL COMMENT '下单所选通道名称快照，如 易支付 - 微信',
  `trade_no` varchar(128) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci DEFAULT NULL COMMENT '第三方交易号',
  `amount` decimal(12,2) NOT NULL COMMENT '第三方支付金额',
  `currency` varchar(3) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci NOT NULL DEFAULT 'CNY' COMMENT '币种，固定 CNY',
  `status` tinyint NOT NULL DEFAULT '0' COMMENT '支付状态：0待支付 1已支付 4已取消 5已退款',
  `callback_raw` json DEFAULT NULL COMMENT '最近一次回调原始载荷 JSON',
  `paid_at` timestamp NULL DEFAULT NULL COMMENT '第三方确认支付时间',
  `created_at` timestamp NULL DEFAULT NULL COMMENT '创建时间',
  `updated_at` timestamp NULL DEFAULT NULL COMMENT '更新时间',
  `remark` varchar(255) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci DEFAULT NULL COMMENT '支付备注',
  `operator` varchar(50) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci DEFAULT NULL COMMENT '操作人快照',
  `trace_id` varchar(64) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci DEFAULT NULL COMMENT '链路追踪号',
  PRIMARY KEY (`id`),
  UNIQUE KEY `payments_payment_no_unique` (`payment_no`),
  UNIQUE KEY `payments_plugin_trade_unique` (`plugin_id`,`gateway_key`,`trade_no`),
  KEY `payments_trade_no_index` (`trade_no`),
  KEY `payments_invoice_gateway_status_id_idx` (`invoice_id`,`status`,`id`),
  KEY `payments_invoice_status_created_at_idx` (`invoice_id`,`status`,`created_at`,`id`),
  KEY `payments_status_paid_at_idx` (`status`,`paid_at`),
  KEY `payments_user_status_created_idx` (`user_id`,`status`,`created_at`),
  KEY `payments_trace_id_idx` (`trace_id`),
  KEY `payments_order_status_idx` (`order_id`,`status`),
  KEY `payments_plugin_status_paid_idx` (`plugin_id`,`status`,`paid_at`),
  CONSTRAINT `fk_payments_invoice_id` FOREIGN KEY (`invoice_id`) REFERENCES `invoices` (`id`) ON DELETE RESTRICT,
  CONSTRAINT `fk_payments_user_id` FOREIGN KEY (`user_id`) REFERENCES `users` (`id`) ON DELETE RESTRICT,
  CONSTRAINT `fk_stage2_payments_order_id` FOREIGN KEY (`order_id`) REFERENCES `orders` (`id`) ON DELETE SET NULL,
  CONSTRAINT `payments_plugin_fk` FOREIGN KEY (`plugin_id`) REFERENCES `integration_plugins` (`id`) ON DELETE SET NULL
) ENGINE=InnoDB AUTO_INCREMENT=540 DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci COMMENT='第三方支付记录表，仅记录真实外部资金流入和退款状态，不记录余额/免费/手工开服';
/*!40101 SET character_set_client = @saved_cs_client */;

DROP TABLE IF EXISTS `personal_access_tokens`;
/*!40101 SET @saved_cs_client     = @@character_set_client */;
/*!50503 SET character_set_client = utf8mb4 */;
CREATE TABLE `personal_access_tokens` (
  `id` bigint unsigned NOT NULL AUTO_INCREMENT,
  `tokenable_type` varchar(255) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci NOT NULL,
  `tokenable_id` bigint unsigned NOT NULL,
  `name` text CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci NOT NULL,
  `token` varchar(64) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci NOT NULL,
  `abilities` text CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci,
  `last_used_at` timestamp NULL DEFAULT NULL,
  `expires_at` timestamp NULL DEFAULT NULL,
  `created_at` timestamp NULL DEFAULT NULL,
  `updated_at` timestamp NULL DEFAULT NULL,
  PRIMARY KEY (`id`),
  UNIQUE KEY `personal_access_tokens_token_unique` (`token`),
  KEY `personal_access_tokens_tokenable_type_tokenable_id_index` (`tokenable_type`,`tokenable_id`),
  KEY `personal_access_tokens_expires_at_index` (`expires_at`)
) ENGINE=InnoDB AUTO_INCREMENT=1436 DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci COMMENT='Sanctum 访问令牌表，保存 API 令牌、能力清单与最近使用时间';
/*!40101 SET character_set_client = @saved_cs_client */;

DROP TABLE IF EXISTS `product_releases`;
/*!40101 SET @saved_cs_client     = @@character_set_client */;
/*!50503 SET character_set_client = utf8mb4 */;
CREATE TABLE `product_releases` (
  `id` bigint unsigned NOT NULL AUTO_INCREMENT,
  `product_id` bigint unsigned NOT NULL COMMENT '所属商品',
  `version` int unsigned NOT NULL COMMENT '商品维度递增版本号',
  `manifest_json` json NOT NULL COMMENT '冻结的发布内容：类型、模板、价格、配置、购买限制、能力',
  `checksum` varchar(64) COLLATE utf8mb4_unicode_ci NOT NULL COMMENT 'manifest 内容校验和',
  `status` varchar(16) COLLATE utf8mb4_unicode_ci NOT NULL DEFAULT 'draft' COMMENT 'draft/reviewing/approved/scheduled/published/offline/superseded',
  `requested_by` bigint unsigned DEFAULT NULL COMMENT '提交人 admin_users.id',
  `approved_by` bigint unsigned DEFAULT NULL COMMENT '审批人 admin_users.id',
  `publish_at` datetime DEFAULT NULL COMMENT '定时生效时间',
  `published_at` datetime DEFAULT NULL COMMENT '实际生效时间',
  `superseded_by` bigint unsigned DEFAULT NULL COMMENT '被哪个版本替换',
  `reason` varchar(255) COLLATE utf8mb4_unicode_ci NOT NULL DEFAULT '' COMMENT '提交/驳回/回滚原因',
  `created_at` timestamp NULL DEFAULT NULL,
  `updated_at` timestamp NULL DEFAULT NULL,
  PRIMARY KEY (`id`),
  UNIQUE KEY `product_releases_product_version_unique` (`product_id`,`version`),
  KEY `product_releases_product_status_idx` (`product_id`,`status`),
  KEY `product_releases_status_publish_idx` (`status`,`publish_at`)
) ENGINE=InnoDB AUTO_INCREMENT=132 DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci COMMENT='商品发布包：不可变配置快照，发布/灰度/回滚的唯一单元';
/*!40101 SET character_set_client = @saved_cs_client */;

DROP TABLE IF EXISTS `product_types`;
/*!40101 SET @saved_cs_client     = @@character_set_client */;
/*!50503 SET character_set_client = utf8mb4 */;
CREATE TABLE `product_types` (
  `id` bigint unsigned NOT NULL AUTO_INCREMENT,
  `code` varchar(50) COLLATE utf8mb4_unicode_ci NOT NULL COMMENT '稳定业务类型编码，如 cloud_server',
  `label` varchar(50) COLLATE utf8mb4_unicode_ci NOT NULL COMMENT '展示名称',
  `icon` varchar(50) COLLATE utf8mb4_unicode_ci NOT NULL DEFAULT '' COMMENT '前端图标键',
  `purchase_template_key` varchar(64) COLLATE utf8mb4_unicode_ci DEFAULT NULL COMMENT '默认购买页模板 key；null=不可在线购买',
  `console_template_key` varchar(64) COLLATE utf8mb4_unicode_ci DEFAULT NULL COMMENT '默认控制台模板 key；null=无控制台',
  `capabilities_json` json DEFAULT NULL COMMENT '能力清单，如 provisioning/entitlement_grant/manual',
  `billing_mode` varchar(16) COLLATE utf8mb4_unicode_ci NOT NULL DEFAULT 'recurring' COMMENT '计费形态：recurring/one_time/usage',
  `fulfillment_mode` varchar(16) COLLATE utf8mb4_unicode_ci NOT NULL DEFAULT 'provisioning' COMMENT '交付形态：provisioning/entitlement_grant/manual',
  `plugin_driven` tinyint(1) NOT NULL DEFAULT '0' COMMENT '是否由上游插件声明购买/控制台能力',
  `sort_order` smallint unsigned NOT NULL DEFAULT '0' COMMENT '排序值',
  `is_enabled` tinyint(1) NOT NULL DEFAULT '1' COMMENT '是否启用',
  `created_at` timestamp NULL DEFAULT NULL,
  `updated_at` timestamp NULL DEFAULT NULL,
  PRIMARY KEY (`id`),
  UNIQUE KEY `product_types_code_unique` (`code`),
  KEY `product_types_enabled_sort_idx` (`is_enabled`,`sort_order`)
) ENGINE=InnoDB AUTO_INCREMENT=9 DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci COMMENT='产品类型注册表：业务类型即能力契约，替代 8 值 PHP 常量作为运行时真源';
/*!40101 SET character_set_client = @saved_cs_client */;

DROP TABLE IF EXISTS `product_upstream_bindings`;
/*!40101 SET @saved_cs_client     = @@character_set_client */;
/*!50503 SET character_set_client = utf8mb4 */;
CREATE TABLE `product_upstream_bindings` (
  `id` bigint unsigned NOT NULL AUTO_INCREMENT,
  `product_id` bigint unsigned NOT NULL,
  `supplier_plugin_binding_id` bigint unsigned NOT NULL,
  `plugin_id` bigint unsigned NOT NULL,
  `provider_key` varchar(120) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci NOT NULL,
  `upstream_product_id` varchar(120) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci NOT NULL,
  `upstream_product_snapshot_json` json DEFAULT NULL,
  `option_schema_json` json DEFAULT NULL,
  `provision_policy_json` json DEFAULT NULL,
  `auto_setup` tinyint(1) NOT NULL DEFAULT '0',
  `status` tinyint unsigned NOT NULL DEFAULT '1',
  `last_synced_at` timestamp NULL DEFAULT NULL,
  `last_sync_error` varchar(500) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci DEFAULT NULL,
  `created_at` timestamp NULL DEFAULT NULL,
  `updated_at` timestamp NULL DEFAULT NULL,
  PRIMARY KEY (`id`),
  UNIQUE KEY `product_upstream_unique` (`product_id`,`supplier_plugin_binding_id`,`upstream_product_id`),
  KEY `product_upstream_bindings_supplier_plugin_binding_id_foreign` (`supplier_plugin_binding_id`),
  KEY `product_upstream_product_status_idx` (`product_id`,`status`),
  KEY `product_upstream_provider_status_idx` (`provider_key`,`status`),
  KEY `product_upstream_plugin_status_idx` (`plugin_id`,`status`),
  CONSTRAINT `product_upstream_bindings_plugin_id_foreign` FOREIGN KEY (`plugin_id`) REFERENCES `integration_plugins` (`id`) ON DELETE RESTRICT,
  CONSTRAINT `product_upstream_bindings_product_id_foreign` FOREIGN KEY (`product_id`) REFERENCES `products` (`id`) ON DELETE RESTRICT,
  CONSTRAINT `product_upstream_bindings_supplier_plugin_binding_id_foreign` FOREIGN KEY (`supplier_plugin_binding_id`) REFERENCES `supplier_plugin_bindings` (`id`) ON DELETE RESTRICT
) ENGINE=InnoDB AUTO_INCREMENT=277 DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci COMMENT='商品上游绑定表，记录商品对应的上游商品、开通策略与同步状态';
/*!40101 SET character_set_client = @saved_cs_client */;

DROP TABLE IF EXISTS `products`;
/*!40101 SET @saved_cs_client     = @@character_set_client */;
/*!50503 SET character_set_client = utf8mb4 */;
CREATE TABLE `products` (
  `id` bigint unsigned NOT NULL AUTO_INCREMENT COMMENT '商品自增主键',
  `name` varchar(190) COLLATE utf8mb4_unicode_ci NOT NULL DEFAULT '' COMMENT '稳定商品名，发布与审计的标识',
  `product_group_id` bigint unsigned DEFAULT NULL COMMENT '当前所属商品分组ID',
  `service_type_code` varchar(50) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci DEFAULT NULL COMMENT '服务类型代码，用于前后端能力分流',
  `product_type` varchar(30) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci NOT NULL COMMENT '商品类型：vps/dedicated/hosting/domain/other',
  `console_template` varchar(32) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci NOT NULL DEFAULT 'compute' COMMENT '用户控制台模板：compute 或 port_mapping',
  `purchase_template_key` varchar(64) COLLATE utf8mb4_unicode_ci DEFAULT NULL,
  `active_release_id` bigint unsigned DEFAULT NULL COMMENT '当前生效的发布包 ID；读路径以它为准',
  `custom_display_name` varchar(190) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci DEFAULT NULL COMMENT '自定义展示名称',
  `remark` varchar(255) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci DEFAULT NULL COMMENT '商品备注',
  `pricing` json NOT NULL COMMENT '周期价格 JSON，如 monthly/quarterly/annually',
  `setup_fee` decimal(12,2) NOT NULL DEFAULT '0.00' COMMENT '初装费',
  `config_options` json DEFAULT NULL COMMENT '可选配置项 JSON',
  `purchase_requires` json DEFAULT NULL COMMENT '购买限制 JSON，如实名认证、手机号要求',
  `stock` int NOT NULL DEFAULT '-1' COMMENT '库存数量，-1 表示不限',
  `status` tinyint NOT NULL DEFAULT '1' COMMENT '商品状态：0下架 1上架',
  `sort_order` int NOT NULL DEFAULT '0' COMMENT '排序值，越小越靠前',
  `auto_setup` tinyint NOT NULL DEFAULT '0' COMMENT '是否自动开通：0手动 1自动',
  `created_at` timestamp NULL DEFAULT NULL COMMENT '创建时间',
  `updated_at` timestamp NULL DEFAULT NULL COMMENT '更新时间',
  `deleted_at` timestamp NULL DEFAULT NULL COMMENT '软删除时间',
  PRIMARY KEY (`id`),
  KEY `products_type_status_index` (`product_type`,`status`),
  KEY `products_group_status_sort_id_idx` (`product_group_id`,`status`,`sort_order`,`id`),
  KEY `products_deleted_at_idx` (`deleted_at`),
  KEY `products_active_release_idx` (`active_release_id`),
  CONSTRAINT `products_product_group_fk` FOREIGN KEY (`product_group_id`) REFERENCES `third_product_groups` (`id`) ON DELETE RESTRICT
) ENGINE=InnoDB AUTO_INCREMENT=386 DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci COMMENT='商品表，记录可售卖产品的分类、定价、库存、上游绑定和开通策略';
/*!40101 SET character_set_client = @saved_cs_client */;

DROP TABLE IF EXISTS `promotion_ambassadors`;
/*!40101 SET @saved_cs_client     = @@character_set_client */;
/*!50503 SET character_set_client = utf8mb4 */;
CREATE TABLE `promotion_ambassadors` (
  `id` bigint unsigned NOT NULL AUTO_INCREMENT,
  `name` varchar(50) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci NOT NULL COMMENT '大使名称',
  `reward_rate` decimal(5,2) NOT NULL DEFAULT '0.00' COMMENT '返利比例（%）0-100',
  `status` tinyint NOT NULL DEFAULT '1' COMMENT '0=禁用 1=启用',
  `remark` varchar(255) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci DEFAULT NULL COMMENT '备注',
  `created_at` timestamp NULL DEFAULT NULL,
  `updated_at` timestamp NULL DEFAULT NULL,
  `renewal_reward_rate` decimal(5,2) NOT NULL DEFAULT '0.00' COMMENT '续费返利比例（%）0-100',
  PRIMARY KEY (`id`),
  KEY `idx_promotion_ambassador_status` (`status`)
) ENGINE=InnoDB AUTO_INCREMENT=2 DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci COMMENT='推广大使表，记录新购与续费返利比例及启用状态';
/*!40101 SET character_set_client = @saved_cs_client */;

DROP TABLE IF EXISTS `recharge_records`;
/*!40101 SET @saved_cs_client     = @@character_set_client */;
/*!50503 SET character_set_client = utf8mb4 */;
CREATE TABLE `recharge_records` (
  `id` bigint unsigned NOT NULL AUTO_INCREMENT,
  `record_no` varchar(32) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci NOT NULL COMMENT '充值流水号，对外展示',
  `user_id` bigint unsigned NOT NULL COMMENT '充值所属用户ID',
  `order_id` bigint unsigned DEFAULT NULL COMMENT '关联订单ID',
  `invoice_id` bigint unsigned DEFAULT NULL COMMENT '关联账单ID',
  `payment_id` bigint unsigned DEFAULT NULL COMMENT '关联支付记录ID',
  `account_transaction_id` bigint unsigned DEFAULT NULL COMMENT '关联账户流水ID',
  `refund_id` bigint unsigned DEFAULT NULL COMMENT '关联退款记录ID',
  `origin_recharge_record_id` bigint unsigned DEFAULT NULL COMMENT '原充值记录ID：退款红字充值指向被冲正的记录',
  `scene` varchar(30) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci NOT NULL COMMENT '业务场景：recharge=支付充值 admin_recharge=管理员充值 refund=退款 等',
  `direction` varchar(8) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci NOT NULL COMMENT '资金方向：in=入账 out=出账',
  `amount` decimal(12,2) NOT NULL COMMENT '充值金额',
  `currency` varchar(3) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci NOT NULL DEFAULT 'CNY' COMMENT '币种，固定 CNY',
  `entry_type` varchar(30) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci NOT NULL COMMENT '入账类型：third_party_payment/manual_recharge/account_recharge/refund_offset',
  `remark` varchar(255) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci DEFAULT NULL COMMENT '充值备注',
  `operator_type` varchar(30) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci DEFAULT NULL COMMENT '操作人类型：admin/member/client/system/legacy',
  `operator_id` bigint unsigned DEFAULT NULL COMMENT '操作人ID，空=系统自动',
  `operator_name` varchar(50) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci DEFAULT NULL COMMENT '操作人名称快照',
  `trace_id` varchar(64) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci DEFAULT NULL COMMENT '链路追踪号',
  `created_at` timestamp NULL DEFAULT NULL,
  `updated_at` timestamp NULL DEFAULT NULL,
  PRIMARY KEY (`id`),
  UNIQUE KEY `recharge_records_record_no_unique` (`record_no`),
  UNIQUE KEY `recharge_records_payment_id_unique` (`payment_id`),
  UNIQUE KEY `recharge_records_account_transaction_id_unique` (`account_transaction_id`),
  KEY `recharge_records_refund_id_foreign` (`refund_id`),
  KEY `recharge_records_invoice_id_id_index` (`invoice_id`,`id`),
  KEY `recharge_records_order_id_id_index` (`order_id`,`id`),
  KEY `recharge_records_origin_recharge_record_id_id_index` (`origin_recharge_record_id`,`id`),
  KEY `recharge_records_user_id_created_at_index` (`user_id`,`created_at`),
  KEY `recharge_records_trace_id_index` (`trace_id`),
  CONSTRAINT `recharge_records_account_transaction_id_foreign` FOREIGN KEY (`account_transaction_id`) REFERENCES `finance_ledger_entries` (`id`) ON DELETE SET NULL,
  CONSTRAINT `recharge_records_invoice_id_foreign` FOREIGN KEY (`invoice_id`) REFERENCES `invoices` (`id`) ON DELETE SET NULL,
  CONSTRAINT `recharge_records_order_id_foreign` FOREIGN KEY (`order_id`) REFERENCES `orders` (`id`) ON DELETE SET NULL,
  CONSTRAINT `recharge_records_origin_recharge_record_id_foreign` FOREIGN KEY (`origin_recharge_record_id`) REFERENCES `recharge_records` (`id`) ON DELETE SET NULL,
  CONSTRAINT `recharge_records_payment_id_foreign` FOREIGN KEY (`payment_id`) REFERENCES `payments` (`id`) ON DELETE SET NULL,
  CONSTRAINT `recharge_records_refund_id_foreign` FOREIGN KEY (`refund_id`) REFERENCES `finance_refunds` (`id`) ON DELETE SET NULL,
  CONSTRAINT `recharge_records_user_id_foreign` FOREIGN KEY (`user_id`) REFERENCES `users` (`id`) ON DELETE RESTRICT
) ENGINE=InnoDB AUTO_INCREMENT=131 DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci COMMENT='充值记录表，记录充值场景、方向、金额与关联订单支付流水';
/*!40101 SET character_set_client = @saved_cs_client */;

DROP TABLE IF EXISTS `referral_account_logs`;
/*!40101 SET @saved_cs_client     = @@character_set_client */;
/*!50503 SET character_set_client = utf8mb4 */;
CREATE TABLE `referral_account_logs` (
  `id` bigint unsigned NOT NULL AUTO_INCREMENT,
  `user_id` bigint unsigned NOT NULL,
  `event_type` varchar(30) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci NOT NULL COMMENT 'reward_frozen|reward_released|withdraw_apply|withdraw_approved|withdraw_rejected',
  `change_amount` decimal(12,2) NOT NULL COMMENT '正=增加 负=减少',
  `frozen_balance` decimal(12,2) NOT NULL DEFAULT '0.00',
  `available_balance` decimal(12,2) NOT NULL DEFAULT '0.00',
  `pending_withdrawal_balance` decimal(12,2) NOT NULL DEFAULT '0.00',
  `withdrawn_balance` decimal(12,2) NOT NULL DEFAULT '0.00',
  `remark` varchar(255) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci NOT NULL DEFAULT '',
  `reference_id` bigint unsigned DEFAULT NULL,
  `reference_type` varchar(30) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci DEFAULT NULL,
  `operator` varchar(50) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci DEFAULT NULL,
  `trace_id` varchar(64) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci DEFAULT NULL,
  `created_at` timestamp NOT NULL DEFAULT CURRENT_TIMESTAMP,
  PRIMARY KEY (`id`),
  KEY `idx_referral_account_user_type` (`user_id`,`event_type`),
  KEY `idx_referral_account_related` (`reference_type`,`reference_id`),
  KEY `referral_account_logs_created_at_index` (`created_at`),
  KEY `idx_referral_account_user_created_idx` (`user_id`,`created_at`,`id`),
  CONSTRAINT `fk_stage2_referral_account_logs_user_id` FOREIGN KEY (`user_id`) REFERENCES `users` (`id`) ON DELETE RESTRICT
) ENGINE=InnoDB AUTO_INCREMENT=7 DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci COMMENT='推荐账户流水表，记录奖励冻结释放与提现各事件后的余额快照';
/*!40101 SET character_set_client = @saved_cs_client */;

DROP TABLE IF EXISTS `referral_rewards`;
/*!40101 SET @saved_cs_client     = @@character_set_client */;
/*!50503 SET character_set_client = utf8mb4 */;
CREATE TABLE `referral_rewards` (
  `id` bigint unsigned NOT NULL AUTO_INCREMENT,
  `referrer_user_id` bigint unsigned NOT NULL,
  `referred_user_id` bigint unsigned NOT NULL,
  `order_id` bigint unsigned DEFAULT NULL,
  `invoice_id` bigint unsigned DEFAULT NULL,
  `product_id` bigint unsigned DEFAULT NULL,
  `order_amount` decimal(12,2) NOT NULL DEFAULT '0.00',
  `reward_rate` decimal(5,2) NOT NULL DEFAULT '0.00',
  `reward_amount` decimal(12,2) NOT NULL DEFAULT '0.00',
  `available_at` timestamp NULL DEFAULT NULL,
  `released_at` timestamp NULL DEFAULT NULL,
  `status` tinyint NOT NULL DEFAULT '0' COMMENT '0=冻结中 1=已发放 2=已回退',
  `operator` varchar(50) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci DEFAULT NULL,
  `remark` varchar(255) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci DEFAULT NULL,
  `trace_id` varchar(64) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci DEFAULT NULL,
  `rewarded_at` timestamp NULL DEFAULT NULL,
  `created_at` timestamp NULL DEFAULT NULL,
  `updated_at` timestamp NULL DEFAULT NULL,
  PRIMARY KEY (`id`),
  UNIQUE KEY `referral_rewards_order_id_unique` (`order_id`),
  UNIQUE KEY `referral_rewards_invoice_id_unique` (`invoice_id`),
  KEY `idx_referral_reward_referrer_status` (`referrer_user_id`,`status`),
  KEY `idx_referral_reward_referred_status` (`referred_user_id`,`status`),
  KEY `referral_rewards_product_id_index` (`product_id`),
  KEY `referral_rewards_rewarded_at_index` (`rewarded_at`),
  KEY `referral_rewards_status_available_idx` (`status`,`available_at`),
  CONSTRAINT `fk_stage2_referral_rewards_invoice_id` FOREIGN KEY (`invoice_id`) REFERENCES `invoices` (`id`) ON DELETE SET NULL,
  CONSTRAINT `fk_stage2_referral_rewards_order_id` FOREIGN KEY (`order_id`) REFERENCES `orders` (`id`) ON DELETE RESTRICT,
  CONSTRAINT `fk_stage2_referral_rewards_product_id` FOREIGN KEY (`product_id`) REFERENCES `products` (`id`) ON DELETE SET NULL,
  CONSTRAINT `fk_stage2_referral_rewards_referred_user_id` FOREIGN KEY (`referred_user_id`) REFERENCES `users` (`id`) ON DELETE RESTRICT,
  CONSTRAINT `fk_stage2_referral_rewards_referrer_user_id` FOREIGN KEY (`referrer_user_id`) REFERENCES `users` (`id`) ON DELETE RESTRICT
) ENGINE=InnoDB AUTO_INCREMENT=12 DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci COMMENT='推荐奖励表，记录被推荐人订单金额、返利比例、奖励金额与发放状态';
/*!40101 SET character_set_client = @saved_cs_client */;

DROP TABLE IF EXISTS `referral_withdrawals`;
/*!40101 SET @saved_cs_client     = @@character_set_client */;
/*!50503 SET character_set_client = utf8mb4 */;
CREATE TABLE `referral_withdrawals` (
  `id` bigint unsigned NOT NULL AUTO_INCREMENT,
  `user_id` bigint unsigned NOT NULL,
  `amount` decimal(12,2) NOT NULL DEFAULT '0.00',
  `method` varchar(20) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci NOT NULL DEFAULT 'alipay' COMMENT 'balance|alipay',
  `account_name` varchar(80) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci NOT NULL DEFAULT '',
  `account_no` varchar(120) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci NOT NULL DEFAULT '',
  `status` tinyint NOT NULL DEFAULT '0' COMMENT '0=待处理 1=已通过 2=已拒绝',
  `payment_no` varchar(120) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci DEFAULT NULL,
  `remark` varchar(255) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci DEFAULT NULL,
  `operator` varchar(50) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci DEFAULT NULL,
  `paid_at` timestamp NULL DEFAULT NULL,
  `trace_id` varchar(64) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci NOT NULL,
  `processed_at` timestamp NULL DEFAULT NULL,
  `created_at` timestamp NULL DEFAULT NULL,
  `updated_at` timestamp NULL DEFAULT NULL,
  PRIMARY KEY (`id`),
  UNIQUE KEY `referral_withdrawals_trace_id_unique` (`trace_id`),
  KEY `idx_referral_withdraw_user_status` (`user_id`,`status`),
  KEY `idx_referral_withdraw_status_created` (`status`,`created_at`),
  CONSTRAINT `fk_stage2_referral_withdrawals_user_id` FOREIGN KEY (`user_id`) REFERENCES `users` (`id`) ON DELETE RESTRICT
) ENGINE=InnoDB AUTO_INCREMENT=4 DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci COMMENT='推荐提现表，记录提现金额、收款方式、处理状态与打款单号';
/*!40101 SET character_set_client = @saved_cs_client */;

DROP TABLE IF EXISTS `refunds`;
/*!40101 SET @saved_cs_client     = @@character_set_client */;
/*!50503 SET character_set_client = utf8mb4 */;
CREATE TABLE `refunds` (
  `id` bigint unsigned NOT NULL AUTO_INCREMENT,
  `refund_no` varchar(40) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci NOT NULL COMMENT '退款单号，对外展示',
  `user_id` bigint unsigned NOT NULL COMMENT '退款所属用户ID',
  `invoice_id` bigint unsigned NOT NULL COMMENT '被退款的账单ID',
  `refund_invoice_id` bigint unsigned DEFAULT NULL COMMENT '退款红字账单ID',
  `payment_id` bigint unsigned DEFAULT NULL COMMENT '关联支付记录ID',
  `amount` decimal(12,2) NOT NULL COMMENT '退款金额',
  `status` tinyint unsigned NOT NULL DEFAULT '1' COMMENT '退款状态：0=进行中 1=已完成 2=失败',
  `refund_method` varchar(32) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci NOT NULL DEFAULT 'balance' COMMENT '退款方式：balance=退回余额（真退款） manual_mark=线下补标记（纯标记不动资金）',
  `currency` varchar(3) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci NOT NULL DEFAULT 'CNY' COMMENT '币种，固定 CNY',
  `reason` varchar(255) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci DEFAULT NULL COMMENT '退款原因',
  `gateway_refund_no` varchar(100) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci DEFAULT NULL COMMENT '第三方退款单号',
  `operator_type` varchar(30) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci DEFAULT NULL COMMENT '操作人类型：admin/member/client/system/legacy',
  `operator_id` bigint unsigned DEFAULT NULL COMMENT '操作人ID，空=系统自动',
  `operator_name` varchar(50) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci DEFAULT NULL COMMENT '操作人名称快照',
  `trace_id` varchar(64) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci DEFAULT NULL COMMENT '链路追踪号',
  `refunded_at` timestamp NULL DEFAULT NULL COMMENT '退款完成时间',
  `created_at` timestamp NULL DEFAULT NULL,
  `updated_at` timestamp NULL DEFAULT NULL,
  PRIMARY KEY (`id`),
  UNIQUE KEY `refunds_refund_no_unique` (`refund_no`),
  KEY `refunds_refund_invoice_id_foreign` (`refund_invoice_id`),
  KEY `refunds_payment_id_foreign` (`payment_id`),
  KEY `refunds_invoice_id_status_id_index` (`invoice_id`,`status`,`id`),
  KEY `refunds_user_id_created_at_index` (`user_id`,`created_at`),
  KEY `refunds_trace_id_index` (`trace_id`),
  CONSTRAINT `refunds_invoice_id_foreign` FOREIGN KEY (`invoice_id`) REFERENCES `invoices` (`id`) ON DELETE RESTRICT,
  CONSTRAINT `refunds_payment_id_foreign` FOREIGN KEY (`payment_id`) REFERENCES `payments` (`id`) ON DELETE SET NULL,
  CONSTRAINT `refunds_refund_invoice_id_foreign` FOREIGN KEY (`refund_invoice_id`) REFERENCES `invoices` (`id`) ON DELETE SET NULL,
  CONSTRAINT `refunds_user_id_foreign` FOREIGN KEY (`user_id`) REFERENCES `users` (`id`) ON DELETE RESTRICT
) ENGINE=InnoDB AUTO_INCREMENT=4 DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci COMMENT='旧退款表，仅保留历史数据，退款功能已移除不再产生新行';
/*!40101 SET character_set_client = @saved_cs_client */;

DROP TABLE IF EXISTS `release_events`;
/*!40101 SET @saved_cs_client     = @@character_set_client */;
/*!50503 SET character_set_client = utf8mb4 */;
CREATE TABLE `release_events` (
  `id` bigint unsigned NOT NULL AUTO_INCREMENT,
  `release_id` bigint unsigned DEFAULT NULL COMMENT '关联发布包',
  `product_id` bigint unsigned DEFAULT NULL COMMENT '关联商品',
  `event` varchar(32) COLLATE utf8mb4_unicode_ci NOT NULL COMMENT 'submitted/approved/rejected/published/rollout_changed/rolled_back/offline',
  `actor_id` bigint unsigned DEFAULT NULL COMMENT '操作人 admin_users.id',
  `actor_name` varchar(100) COLLATE utf8mb4_unicode_ci NOT NULL DEFAULT '' COMMENT '操作人快照',
  `before_json` json DEFAULT NULL COMMENT '变更前快照',
  `after_json` json DEFAULT NULL COMMENT '变更后快照',
  `checksum` varchar(64) COLLATE utf8mb4_unicode_ci NOT NULL DEFAULT '' COMMENT '事件内容校验和',
  `reason` varchar(255) COLLATE utf8mb4_unicode_ci NOT NULL DEFAULT '' COMMENT '原因',
  `trace_id` varchar(64) COLLATE utf8mb4_unicode_ci NOT NULL DEFAULT '' COMMENT '链路 ID',
  `occurred_at` datetime NOT NULL COMMENT '发生时间',
  `created_at` timestamp NULL DEFAULT NULL,
  PRIMARY KEY (`id`),
  KEY `release_events_product_time_idx` (`product_id`,`occurred_at`),
  KEY `release_events_release_time_idx` (`release_id`,`occurred_at`)
) ENGINE=InnoDB AUTO_INCREMENT=132 DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci COMMENT='发布事件账本，append-only，无删除入口，用于发布/回滚/灰度举证';
/*!40101 SET character_set_client = @saved_cs_client */;

DROP TABLE IF EXISTS `release_rollouts`;
/*!40101 SET @saved_cs_client     = @@character_set_client */;
/*!50503 SET character_set_client = utf8mb4 */;
CREATE TABLE `release_rollouts` (
  `id` bigint unsigned NOT NULL AUTO_INCREMENT,
  `release_id` bigint unsigned NOT NULL COMMENT '目标发布包',
  `scope_type` varchar(16) COLLATE utf8mb4_unicode_ci NOT NULL DEFAULT 'all' COMMENT 'all/user/segment/percent',
  `scope_value` json DEFAULT NULL COMMENT '白名单用户 ID 或分群值',
  `percentage` tinyint unsigned NOT NULL DEFAULT '100' COMMENT '百分比 0-100，按 user_id+salt 稳定哈希',
  `starts_at` datetime DEFAULT NULL COMMENT '开始时间',
  `ends_at` datetime DEFAULT NULL COMMENT '结束时间',
  `is_enabled` tinyint(1) NOT NULL DEFAULT '1' COMMENT '是否启用',
  `created_at` timestamp NULL DEFAULT NULL,
  `updated_at` timestamp NULL DEFAULT NULL,
  PRIMARY KEY (`id`),
  KEY `release_rollouts_release_enabled_idx` (`release_id`,`is_enabled`)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci COMMENT='发布灰度定向：白名单、分群、百分比，按稳定哈希命中';
/*!40101 SET character_set_client = @saved_cs_client */;

DROP TABLE IF EXISTS `roles`;
/*!40101 SET @saved_cs_client     = @@character_set_client */;
/*!50503 SET character_set_client = utf8mb4 */;
CREATE TABLE `roles` (
  `id` bigint unsigned NOT NULL AUTO_INCREMENT,
  `name` varchar(50) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci NOT NULL,
  `label` varchar(100) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci DEFAULT NULL,
  `permissions` json NOT NULL COMMENT '权限标识数组',
  `created_at` timestamp NULL DEFAULT NULL,
  `updated_at` timestamp NULL DEFAULT NULL,
  PRIMARY KEY (`id`),
  UNIQUE KEY `roles_name_unique` (`name`)
) ENGINE=InnoDB AUTO_INCREMENT=606 DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci COMMENT='角色表，记录角色标识、显示名与权限标识数组';
/*!40101 SET character_set_client = @saved_cs_client */;

DROP TABLE IF EXISTS `schedule_run_logs`;
/*!40101 SET @saved_cs_client     = @@character_set_client */;
/*!50503 SET character_set_client = utf8mb4 */;
CREATE TABLE `schedule_run_logs` (
  `id` bigint unsigned NOT NULL AUTO_INCREMENT,
  `task_name` varchar(100) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci NOT NULL COMMENT '任务名称',
  `status` varchar(24) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci NOT NULL DEFAULT 'success' COMMENT '执行状态: success, failed, skipped',
  `duration_ms` int unsigned NOT NULL DEFAULT '0' COMMENT '执行耗时(毫秒)',
  `summary` json DEFAULT NULL COMMENT '执行摘要数据',
  `error_msg` text CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci COMMENT '错误信息',
  `started_at` timestamp NULL DEFAULT NULL COMMENT '开始时间',
  `finished_at` timestamp NULL DEFAULT NULL COMMENT '结束时间',
  `created_at` timestamp NULL DEFAULT NULL,
  `updated_at` timestamp NULL DEFAULT NULL,
  PRIMARY KEY (`id`),
  KEY `schedule_run_logs_created_at_index` (`created_at`),
  KEY `schedule_run_logs_task_name_created_at_index` (`task_name`,`created_at`),
  KEY `schedule_run_logs_status_created_at_index` (`status`,`created_at`),
  KEY `schedule_run_logs_started_at_id_index` (`started_at`,`id`)
) ENGINE=InnoDB AUTO_INCREMENT=254879 DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci COMMENT='调度任务执行日志表，记录任务名、执行结果、耗时与失败摘要';
/*!40101 SET character_set_client = @saved_cs_client */;

DROP TABLE IF EXISTS `schedule_task_runs`;
/*!40101 SET @saved_cs_client     = @@character_set_client */;
/*!50503 SET character_set_client = utf8mb4 */;
CREATE TABLE `schedule_task_runs` (
  `id` bigint unsigned NOT NULL AUTO_INCREMENT,
  `parent_run_id` bigint unsigned DEFAULT NULL,
  `schedule_tick_id` bigint unsigned DEFAULT NULL,
  `task_key` varchar(120) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci NOT NULL,
  `task_name` varchar(160) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci NOT NULL,
  `rule_description` varchar(160) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci DEFAULT NULL,
  `source` varchar(40) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci NOT NULL DEFAULT 'heartbeat',
  `queue` varchar(80) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci DEFAULT NULL,
  `status` varchar(24) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci NOT NULL DEFAULT 'queued',
  `attempt` smallint unsigned NOT NULL DEFAULT '1',
  `duration_ms` int unsigned DEFAULT NULL,
  `summary` json DEFAULT NULL,
  `error_msg` text CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci,
  `queued_at` timestamp NULL DEFAULT NULL,
  `started_at` timestamp NULL DEFAULT NULL,
  `finished_at` timestamp NULL DEFAULT NULL,
  `manual_retry_at` timestamp NULL DEFAULT NULL,
  `manual_retry_by` bigint unsigned DEFAULT NULL,
  `created_at` timestamp NULL DEFAULT NULL,
  `updated_at` timestamp NULL DEFAULT NULL,
  PRIMARY KEY (`id`),
  UNIQUE KEY `schedule_task_runs_tick_task_source_unique` (`schedule_tick_id`,`task_key`,`source`),
  KEY `schedule_task_runs_task_key_created_at_index` (`task_key`,`created_at`),
  KEY `schedule_task_runs_status_created_at_index` (`status`,`created_at`),
  KEY `schedule_task_runs_source_created_at_index` (`source`,`created_at`),
  KEY `schedule_task_runs_active_lookup_index` (`task_key`,`status`,`queued_at`),
  KEY `schedule_task_runs_parent_created_at_index` (`parent_run_id`,`created_at`),
  CONSTRAINT `schedule_task_runs_schedule_tick_id_foreign` FOREIGN KEY (`schedule_tick_id`) REFERENCES `schedule_ticks` (`id`) ON DELETE SET NULL
) ENGINE=InnoDB AUTO_INCREMENT=108739 DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci COMMENT='调度任务运行记录表，按节拍记录每次任务尝试的状态、重试与耗时';
/*!40101 SET character_set_client = @saved_cs_client */;

DROP TABLE IF EXISTS `schedule_ticks`;
/*!40101 SET @saved_cs_client     = @@character_set_client */;
/*!50503 SET character_set_client = utf8mb4 */;
CREATE TABLE `schedule_ticks` (
  `id` bigint unsigned NOT NULL AUTO_INCREMENT,
  `slot_started_at` timestamp NOT NULL,
  `global_number` bigint unsigned NOT NULL,
  `daily_index` tinyint unsigned NOT NULL,
  `triggered_at` timestamp NULL DEFAULT NULL,
  `created_at` timestamp NULL DEFAULT NULL,
  `updated_at` timestamp NULL DEFAULT NULL,
  PRIMARY KEY (`id`),
  UNIQUE KEY `schedule_ticks_slot_started_at_unique` (`slot_started_at`),
  UNIQUE KEY `schedule_ticks_global_number_unique` (`global_number`),
  KEY `schedule_ticks_daily_index_index` (`daily_index`),
  KEY `schedule_ticks_triggered_at_index` (`triggered_at`)
) ENGINE=InnoDB AUTO_INCREMENT=9937 DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci COMMENT='调度节拍表，记录每个调度槽位的触发时间与全局当日序号';
/*!40101 SET character_set_client = @saved_cs_client */;

DROP TABLE IF EXISTS `second_product_groups`;
/*!40101 SET @saved_cs_client     = @@character_set_client */;
/*!50503 SET character_set_client = utf8mb4 */;
CREATE TABLE `second_product_groups` (
  `id` bigint unsigned NOT NULL AUTO_INCREMENT,
  `first_product_group_id` bigint unsigned NOT NULL,
  `name` varchar(100) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci NOT NULL,
  `slug` varchar(100) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci DEFAULT NULL,
  `description` varchar(255) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci DEFAULT NULL,
  `banner_image` varchar(255) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci DEFAULT NULL,
  `sort_order` int NOT NULL DEFAULT '0',
  `is_visible` tinyint unsigned NOT NULL DEFAULT '1',
  `created_at` timestamp NULL DEFAULT NULL,
  `updated_at` timestamp NULL DEFAULT NULL,
  PRIMARY KEY (`id`),
  UNIQUE KEY `uq_second_first_slug` (`first_product_group_id`,`slug`),
  KEY `idx_second_first_visible_sort` (`first_product_group_id`,`is_visible`,`sort_order`),
  CONSTRAINT `fk_second_first_group` FOREIGN KEY (`first_product_group_id`) REFERENCES `first_product_groups` (`id`) ON DELETE RESTRICT
) ENGINE=InnoDB AUTO_INCREMENT=45 DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci COMMENT='二级商品分组表，挂在一级分组下并承载展示配置';
/*!40101 SET character_set_client = @saved_cs_client */;

DROP TABLE IF EXISTS `service_connection_snapshots`;
/*!40101 SET @saved_cs_client     = @@character_set_client */;
/*!50503 SET character_set_client = utf8mb4 */;
CREATE TABLE `service_connection_snapshots` (
  `id` bigint unsigned NOT NULL AUTO_INCREMENT,
  `service_id` bigint unsigned NOT NULL,
  `service_upstream_binding_id` bigint unsigned DEFAULT NULL,
  `plugin_id` bigint unsigned DEFAULT NULL,
  `provider_key` varchar(120) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci DEFAULT NULL,
  `connection_type` varchar(60) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci NOT NULL DEFAULT 'default',
  `hostname` varchar(255) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci DEFAULT NULL,
  `ip_address` varchar(120) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci DEFAULT NULL,
  `port` int unsigned DEFAULT NULL,
  `connection_json` json DEFAULT NULL,
  `secret_json` longtext CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci,
  `has_secret_json` json DEFAULT NULL,
  `checked_at` timestamp NULL DEFAULT NULL,
  `created_at` timestamp NULL DEFAULT NULL,
  `updated_at` timestamp NULL DEFAULT NULL,
  PRIMARY KEY (`id`),
  UNIQUE KEY `service_connection_service_type_unique` (`service_id`,`connection_type`),
  KEY `service_connection_snapshots_service_upstream_binding_id_foreign` (`service_upstream_binding_id`),
  KEY `service_connection_plugin_checked_idx` (`plugin_id`,`checked_at`),
  KEY `service_connection_provider_type_idx` (`provider_key`,`connection_type`),
  CONSTRAINT `service_connection_snapshots_plugin_id_foreign` FOREIGN KEY (`plugin_id`) REFERENCES `integration_plugins` (`id`) ON DELETE SET NULL,
  CONSTRAINT `service_connection_snapshots_service_id_foreign` FOREIGN KEY (`service_id`) REFERENCES `services` (`id`) ON DELETE CASCADE,
  CONSTRAINT `service_connection_snapshots_service_upstream_binding_id_foreign` FOREIGN KEY (`service_upstream_binding_id`) REFERENCES `service_upstream_bindings` (`id`) ON DELETE SET NULL
) ENGINE=InnoDB AUTO_INCREMENT=246 DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci COMMENT='服务连接快照表，记录上游连接地址、端口与加密凭据及探测时间';
/*!40101 SET character_set_client = @saved_cs_client */;

DROP TABLE IF EXISTS `service_provision_attempts`;
/*!40101 SET @saved_cs_client     = @@character_set_client */;
/*!50503 SET character_set_client = utf8mb4 */;
CREATE TABLE `service_provision_attempts` (
  `id` bigint unsigned NOT NULL AUTO_INCREMENT,
  `service_id` bigint unsigned DEFAULT NULL,
  `service_upstream_binding_id` bigint unsigned DEFAULT NULL,
  `plugin_id` bigint unsigned DEFAULT NULL,
  `provider_key` varchar(120) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci DEFAULT NULL,
  `action` varchar(80) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci NOT NULL,
  `attempt_status` varchar(30) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci NOT NULL,
  `trace_id` varchar(64) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci DEFAULT NULL,
  `request_meta_json` json DEFAULT NULL,
  `response_meta_json` json DEFAULT NULL,
  `error_code` varchar(80) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci DEFAULT NULL,
  `error_message` varchar(500) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci DEFAULT NULL,
  `attempted_at` timestamp NULL DEFAULT NULL,
  `created_at` timestamp NULL DEFAULT NULL,
  `updated_at` timestamp NULL DEFAULT NULL,
  PRIMARY KEY (`id`),
  KEY `service_provision_attempts_service_upstream_binding_id_foreign` (`service_upstream_binding_id`),
  KEY `service_attempt_service_action_idx` (`service_id`,`action`,`attempted_at`),
  KEY `service_attempt_plugin_status_idx` (`plugin_id`,`attempt_status`,`attempted_at`),
  KEY `service_attempt_trace_idx` (`trace_id`),
  CONSTRAINT `service_provision_attempts_plugin_id_foreign` FOREIGN KEY (`plugin_id`) REFERENCES `integration_plugins` (`id`) ON DELETE SET NULL,
  CONSTRAINT `service_provision_attempts_service_id_foreign` FOREIGN KEY (`service_id`) REFERENCES `services` (`id`) ON DELETE SET NULL,
  CONSTRAINT `service_provision_attempts_service_upstream_binding_id_foreign` FOREIGN KEY (`service_upstream_binding_id`) REFERENCES `service_upstream_bindings` (`id`) ON DELETE SET NULL
) ENGINE=InnoDB AUTO_INCREMENT=6722 DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci COMMENT='开通尝试表，记录每次开通续费调用的请求应答摘要与错误';
/*!40101 SET character_set_client = @saved_cs_client */;

DROP TABLE IF EXISTS `service_runtime_snapshots`;
/*!40101 SET @saved_cs_client     = @@character_set_client */;
/*!50503 SET character_set_client = utf8mb4 */;
CREATE TABLE `service_runtime_snapshots` (
  `id` bigint unsigned NOT NULL AUTO_INCREMENT,
  `service_id` bigint unsigned NOT NULL,
  `service_upstream_binding_id` bigint unsigned DEFAULT NULL,
  `plugin_id` bigint unsigned DEFAULT NULL,
  `provider_key` varchar(120) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci DEFAULT NULL,
  `status_key` varchar(60) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci DEFAULT NULL,
  `status_text` varchar(120) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci DEFAULT NULL,
  `resource_json` json DEFAULT NULL,
  `metrics_json` json DEFAULT NULL,
  `snapshot_json` json DEFAULT NULL,
  `synced_at` timestamp NULL DEFAULT NULL,
  `created_at` timestamp NULL DEFAULT NULL,
  `updated_at` timestamp NULL DEFAULT NULL,
  PRIMARY KEY (`id`),
  UNIQUE KEY `service_runtime_service_unique` (`service_id`),
  KEY `service_runtime_snapshots_service_upstream_binding_id_foreign` (`service_upstream_binding_id`),
  KEY `service_runtime_plugin_synced_idx` (`plugin_id`,`synced_at`),
  KEY `service_runtime_provider_status_idx` (`provider_key`,`status_key`),
  CONSTRAINT `service_runtime_snapshots_plugin_id_foreign` FOREIGN KEY (`plugin_id`) REFERENCES `integration_plugins` (`id`) ON DELETE SET NULL,
  CONSTRAINT `service_runtime_snapshots_service_id_foreign` FOREIGN KEY (`service_id`) REFERENCES `services` (`id`) ON DELETE CASCADE,
  CONSTRAINT `service_runtime_snapshots_service_upstream_binding_id_foreign` FOREIGN KEY (`service_upstream_binding_id`) REFERENCES `service_upstream_bindings` (`id`) ON DELETE SET NULL
) ENGINE=InnoDB AUTO_INCREMENT=246 DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci COMMENT='服务运行态快照表，保存上游同步的状态、资源与指标数据';
/*!40101 SET character_set_client = @saved_cs_client */;

DROP TABLE IF EXISTS `service_tracking_records`;
/*!40101 SET @saved_cs_client     = @@character_set_client */;
/*!50503 SET character_set_client = utf8mb4 */;
CREATE TABLE `service_tracking_records` (
  `id` bigint unsigned NOT NULL AUTO_INCREMENT,
  `service_id` bigint unsigned NOT NULL,
  `user_id` bigint unsigned NOT NULL,
  `tracked_at` datetime NOT NULL COMMENT '跟踪时间',
  `content` text CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci NOT NULL COMMENT '留言内容',
  `images` json DEFAULT NULL COMMENT '截图列表',
  `operator_id` bigint unsigned NOT NULL DEFAULT '0' COMMENT '操作管理员ID',
  `operator_name` varchar(64) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci NOT NULL DEFAULT '' COMMENT '操作管理员名称快照',
  `created_at` timestamp NULL DEFAULT NULL,
  `updated_at` timestamp NULL DEFAULT NULL,
  PRIMARY KEY (`id`),
  KEY `service_tracking_service_time_idx` (`service_id`,`tracked_at`),
  KEY `service_tracking_user_idx` (`user_id`)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci COMMENT='服务跟踪留言表，记录用户针对服务提交的跟踪内容与图片';
/*!40101 SET character_set_client = @saved_cs_client */;

DROP TABLE IF EXISTS `service_upstream_bindings`;
/*!40101 SET @saved_cs_client     = @@character_set_client */;
/*!50503 SET character_set_client = utf8mb4 */;
CREATE TABLE `service_upstream_bindings` (
  `id` bigint unsigned NOT NULL AUTO_INCREMENT,
  `service_id` bigint unsigned NOT NULL,
  `product_upstream_binding_id` bigint unsigned DEFAULT NULL,
  `supplier_plugin_binding_id` bigint unsigned DEFAULT NULL,
  `plugin_id` bigint unsigned NOT NULL,
  `provider_key` varchar(120) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci NOT NULL,
  `upstream_service_id` varchar(120) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci NOT NULL,
  `upstream_account_id` varchar(120) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci DEFAULT NULL,
  `runtime_snapshot_json` json DEFAULT NULL,
  `connection_snapshot_json` json DEFAULT NULL,
  `status_snapshot` varchar(60) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci DEFAULT NULL,
  `last_synced_at` timestamp NULL DEFAULT NULL,
  `last_sync_error` varchar(500) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci DEFAULT NULL,
  `created_at` timestamp NULL DEFAULT NULL,
  `updated_at` timestamp NULL DEFAULT NULL,
  PRIMARY KEY (`id`),
  UNIQUE KEY `service_upstream_unique` (`service_id`,`plugin_id`,`upstream_service_id`),
  KEY `service_upstream_bindings_product_upstream_binding_id_foreign` (`product_upstream_binding_id`),
  KEY `service_upstream_bindings_supplier_plugin_binding_id_foreign` (`supplier_plugin_binding_id`),
  KEY `service_upstream_provider_status_idx` (`provider_key`,`status_snapshot`),
  KEY `service_upstream_plugin_sync_idx` (`plugin_id`,`last_synced_at`),
  CONSTRAINT `service_upstream_bindings_plugin_id_foreign` FOREIGN KEY (`plugin_id`) REFERENCES `integration_plugins` (`id`) ON DELETE RESTRICT,
  CONSTRAINT `service_upstream_bindings_product_upstream_binding_id_foreign` FOREIGN KEY (`product_upstream_binding_id`) REFERENCES `product_upstream_bindings` (`id`) ON DELETE SET NULL,
  CONSTRAINT `service_upstream_bindings_service_id_foreign` FOREIGN KEY (`service_id`) REFERENCES `services` (`id`) ON DELETE RESTRICT,
  CONSTRAINT `service_upstream_bindings_supplier_plugin_binding_id_foreign` FOREIGN KEY (`supplier_plugin_binding_id`) REFERENCES `supplier_plugin_bindings` (`id`) ON DELETE SET NULL
) ENGINE=InnoDB AUTO_INCREMENT=332 DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci COMMENT='服务上游绑定表，记录服务实例对应的上游服务账号与同步状态';
/*!40101 SET character_set_client = @saved_cs_client */;

DROP TABLE IF EXISTS `services`;
/*!40101 SET @saved_cs_client     = @@character_set_client */;
/*!50503 SET character_set_client = utf8mb4 */;
CREATE TABLE `services` (
  `id` bigint unsigned NOT NULL AUTO_INCREMENT COMMENT '服务实例自增主键',
  `user_id` bigint unsigned NOT NULL COMMENT '所属用户ID',
  `product_id` bigint unsigned NOT NULL COMMENT '关联商品ID',
  `order_id` bigint unsigned DEFAULT NULL COMMENT '内部订单/开通投影ID，仅用于流程追踪',
  `invoice_id` bigint unsigned DEFAULT NULL COMMENT '最近一次关联账单ID',
  `name` varchar(200) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci NOT NULL DEFAULT '' COMMENT '服务自定义名称',
  `domain` varchar(200) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci NOT NULL DEFAULT '' COMMENT '服务域名或主机名',
  `billing_cycle` varchar(20) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci NOT NULL COMMENT '计费周期',
  `amount` decimal(12,2) NOT NULL COMMENT '服务续费/购买金额',
  `locked_pricing` json DEFAULT NULL COMMENT '锁定续费定价 JSON，null 表示跟随商品定价',
  `renew_coupon_id` bigint unsigned DEFAULT NULL COMMENT '续费持续优惠绑定的优惠券 ID（溯源，运行时以快照为准）',
  `renew_coupon_snapshot` json DEFAULT NULL COMMENT '续费持续优惠参数快照（discount_type/discount_value/max_discount_amount 等，续费自动折算依据）',
  `status` tinyint NOT NULL DEFAULT '0' COMMENT '服务状态：0开通中 1运行中 2已暂停 3已删除 4异常',
  `provision_data` json DEFAULT NULL COMMENT '开通和上游实例数据 JSON',
  `expires_at` timestamp NULL DEFAULT NULL COMMENT '服务到期时间',
  `auto_renew` tinyint NOT NULL DEFAULT '0' COMMENT '是否自动续费：0关闭 1开启',
  `suspended_reason` varchar(200) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci DEFAULT NULL COMMENT '暂停原因',
  `created_at` timestamp NULL DEFAULT NULL COMMENT '创建时间',
  `updated_at` timestamp NULL DEFAULT NULL COMMENT '更新时间',
  `remark` varchar(255) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci DEFAULT NULL COMMENT '服务备注',
  `operator` varchar(50) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci DEFAULT NULL COMMENT '操作人快照',
  `trace_id` varchar(64) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci DEFAULT NULL COMMENT '链路追踪号',
  `provision_lease_token` char(48) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci DEFAULT NULL COMMENT '开通租约令牌，非空表示有执行者正在开通',
  `provision_lease_until` datetime DEFAULT NULL COMMENT '开通租约到期时间，过期允许他人抢占',
  `provision_attempts` int unsigned NOT NULL DEFAULT '0' COMMENT '累计开通尝试次数',
  PRIMARY KEY (`id`),
  KEY `services_expires_at_index` (`expires_at`),
  KEY `services_user_status_id_idx` (`user_id`,`status`,`id`),
  KEY `services_status_expires_at_id_idx` (`status`,`expires_at`,`id`),
  KEY `services_trace_id_idx` (`trace_id`),
  KEY `services_product_id_idx` (`product_id`),
  KEY `services_order_id_idx` (`order_id`),
  KEY `services_invoice_id_idx` (`invoice_id`),
  KEY `services_provision_lease_until_index` (`provision_lease_until`),
  CONSTRAINT `fk_services_invoice_id` FOREIGN KEY (`invoice_id`) REFERENCES `invoices` (`id`) ON DELETE SET NULL,
  CONSTRAINT `fk_services_product_id` FOREIGN KEY (`product_id`) REFERENCES `products` (`id`) ON DELETE RESTRICT,
  CONSTRAINT `fk_services_user_id` FOREIGN KEY (`user_id`) REFERENCES `users` (`id`) ON DELETE RESTRICT,
  CONSTRAINT `fk_stage2_services_order_id` FOREIGN KEY (`order_id`) REFERENCES `orders` (`id`) ON DELETE SET NULL
) ENGINE=InnoDB AUTO_INCREMENT=352 DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci COMMENT='服务实例表，记录用户已购买产品的生命周期、计费、上游和续费状态';
/*!40101 SET character_set_client = @saved_cs_client */;

DROP TABLE IF EXISTS `sessions`;
/*!40101 SET @saved_cs_client     = @@character_set_client */;
/*!50503 SET character_set_client = utf8mb4 */;
CREATE TABLE `sessions` (
  `id` varchar(255) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci NOT NULL,
  `user_id` bigint unsigned DEFAULT NULL,
  `ip_address` varchar(45) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci DEFAULT NULL,
  `user_agent` text CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci,
  `payload` longtext CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci NOT NULL,
  `last_activity` int NOT NULL,
  PRIMARY KEY (`id`),
  KEY `sessions_user_id_index` (`user_id`),
  KEY `sessions_last_activity_index` (`last_activity`),
  CONSTRAINT `fk_stage2_sessions_user_id` FOREIGN KEY (`user_id`) REFERENCES `users` (`id`) ON DELETE CASCADE
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci COMMENT='框架会话表，保存会话载荷、客户端信息与最后活跃时间';
/*!40101 SET character_set_client = @saved_cs_client */;

DROP TABLE IF EXISTS `settings`;
/*!40101 SET @saved_cs_client     = @@character_set_client */;
/*!50503 SET character_set_client = utf8mb4 */;
CREATE TABLE `settings` (
  `id` bigint unsigned NOT NULL AUTO_INCREMENT,
  `group_key` varchar(50) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci NOT NULL,
  `item_key` varchar(100) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci NOT NULL,
  `item_value` text CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci,
  PRIMARY KEY (`id`),
  UNIQUE KEY `settings_group_key_unique` (`group_key`,`item_key`)
) ENGINE=InnoDB AUTO_INCREMENT=800 DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci COMMENT='系统设置表，按分组键与条目键保存键值配置';
/*!40101 SET character_set_client = @saved_cs_client */;

DROP TABLE IF EXISTS `sms_accounts`;
/*!40101 SET @saved_cs_client     = @@character_set_client */;
/*!50503 SET character_set_client = utf8mb4 */;
CREATE TABLE `sms_accounts` (
  `id` bigint unsigned NOT NULL AUTO_INCREMENT,
  `user_id` bigint unsigned NOT NULL COMMENT '租户用户主键',
  `status` varchar(16) COLLATE utf8mb4_unicode_ci NOT NULL DEFAULT 'active' COMMENT '账户状态：active 正常、suspended 停用',
  `payg_enabled` tinyint(1) NOT NULL DEFAULT '0' COMMENT '是否开通按量计费（关=只能用资源包）',
  `billing_status` varchar(16) COLLATE utf8mb4_unicode_ci NOT NULL DEFAULT 'ok' COMMENT '计费状态：ok 正常、insufficient 欠费',
  `pricing_rule_id` bigint unsigned DEFAULT NULL COMMENT '绑定的租户专属单价规则，空=用全局阶梯',
  `allow_channel_choice` tinyint(1) NOT NULL DEFAULT '0' COMMENT '是否允许租户自选通道；默认关闭，避免绕开成本路由',
  `allow_template_submit` tinyint(1) DEFAULT NULL COMMENT '是否允许该租户提交模板；null=跟随平台开关',
  `observation_until` datetime DEFAULT NULL COMMENT '智能检查观察期截止时间，首次开通时按全局值固化',
  `notify_email` varchar(191) COLLATE utf8mb4_unicode_ci NOT NULL DEFAULT '' COMMENT '用量异常提醒收件邮箱，空=回落到账号邮箱',
  `anti_abuse_interval_seconds` int unsigned NOT NULL DEFAULT '30' COMMENT '同一号码最小发送间隔（秒），0=不限',
  `anti_abuse_phone_hour_limit` smallint unsigned NOT NULL DEFAULT '5' COMMENT '同一号码每小时上限，0=不限',
  `anti_abuse_phone_day_limit` smallint unsigned NOT NULL DEFAULT '10' COMMENT '同一号码每天上限，0=不限',
  `anti_abuse_account_day_limit` int unsigned NOT NULL DEFAULT '0' COMMENT '本账号每天发送上限，0=不限',
  `anti_abuse_enabled` tinyint(1) NOT NULL DEFAULT '1' COMMENT '防刷总开关',
  `smart_check_enabled` tinyint(1) NOT NULL DEFAULT '0' COMMENT '智能检查开关（告警型，不阻断发送）',
  `smart_check_overrides_json` json DEFAULT NULL COMMENT '租户覆盖的智能检查阈值，null=全用平台默认',
  `created_at` timestamp NULL DEFAULT NULL,
  `updated_at` timestamp NULL DEFAULT NULL,
  PRIMARY KEY (`id`),
  UNIQUE KEY `sms_accounts_user_unique` (`user_id`),
  KEY `sms_accounts_status_payg_idx` (`status`,`payg_enabled`),
  KEY `sms_accounts_pricing_rule_idx` (`pricing_rule_id`)
) ENGINE=InnoDB AUTO_INCREMENT=2 DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci COMMENT='租户短信账户，与 users 1:1；承载按量开通、观察期与租户级配置覆盖';
/*!40101 SET character_set_client = @saved_cs_client */;

DROP TABLE IF EXISTS `sms_anomaly_events`;
/*!40101 SET @saved_cs_client     = @@character_set_client */;
/*!50503 SET character_set_client = utf8mb4 */;
CREATE TABLE `sms_anomaly_events` (
  `id` bigint unsigned NOT NULL AUTO_INCREMENT,
  `user_id` bigint unsigned NOT NULL COMMENT '所属租户',
  `rule_code` varchar(32) COLLATE utf8mb4_unicode_ci NOT NULL COMMENT '规则：hourly_surge、recipient_surge、phone_frequency、quota_blocked',
  `window_start` datetime NOT NULL COMMENT '判定窗口开始',
  `window_end` datetime NOT NULL COMMENT '判定窗口结束',
  `metric_value` int unsigned NOT NULL DEFAULT '0' COMMENT '实际观测值',
  `threshold` int unsigned NOT NULL DEFAULT '0' COMMENT '触发阈值',
  `baseline_value` int unsigned NOT NULL DEFAULT '0' COMMENT '基线值（如 7 天同小时均值）',
  `status` varchar(20) COLLATE utf8mb4_unicode_ci NOT NULL DEFAULT 'triggered' COMMENT '状态：triggered 已触发、suppressed 观察期内抑制、alerted 已发信、no_channel 无邮箱',
  `email_sent_at` datetime DEFAULT NULL COMMENT '告警邮件发送时间',
  `detail_json` json DEFAULT NULL COMMENT '判定明细（样本量、窗口内批次等）',
  `created_at` datetime NOT NULL COMMENT '创建时间',
  PRIMARY KEY (`id`),
  UNIQUE KEY `sms_anomaly_events_dedupe_unique` (`user_id`,`rule_code`,`window_start`),
  KEY `sms_anomaly_events_user_time_idx` (`user_id`,`created_at`),
  KEY `sms_anomaly_events_rule_time_idx` (`rule_code`,`created_at`)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci COMMENT='智能检查触发记录：只告警不阻断；观察期内写 suppressed，未绑定邮箱写 no_channel';
/*!40101 SET character_set_client = @saved_cs_client */;

DROP TABLE IF EXISTS `sms_channel_routes`;
/*!40101 SET @saved_cs_client     = @@character_set_client */;
/*!50503 SET character_set_client = utf8mb4 */;
CREATE TABLE `sms_channel_routes` (
  `id` bigint unsigned NOT NULL AUTO_INCREMENT,
  `user_id` bigint unsigned DEFAULT NULL COMMENT '生效租户，null=全局规则',
  `channel_id` bigint unsigned NOT NULL COMMENT '命中的通道',
  `priority` smallint unsigned NOT NULL DEFAULT '100' COMMENT '匹配优先级，越小越先',
  `match_type` varchar(24) COLLATE utf8mb4_unicode_ci NOT NULL DEFAULT 'all' COMMENT '匹配方式：all、phone_prefix、signature',
  `match_value` varchar(128) COLLATE utf8mb4_unicode_ci NOT NULL DEFAULT '' COMMENT '匹配值（前缀或签名归一化名）',
  `status` tinyint(1) NOT NULL DEFAULT '1' COMMENT '启用状态',
  `created_at` timestamp NULL DEFAULT NULL,
  `updated_at` timestamp NULL DEFAULT NULL,
  PRIMARY KEY (`id`),
  KEY `sms_channel_routes_status_priority_idx` (`status`,`priority`),
  KEY `sms_channel_routes_user_status_idx` (`user_id`,`status`),
  KEY `sms_channel_routes_channel_idx` (`channel_id`)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci COMMENT='通道路由规则：租户专线 → 租户规则 → 全局规则 → 驱动默认';
/*!40101 SET character_set_client = @saved_cs_client */;

DROP TABLE IF EXISTS `sms_channels`;
/*!40101 SET @saved_cs_client     = @@character_set_client */;
/*!50503 SET character_set_client = utf8mb4 */;
CREATE TABLE `sms_channels` (
  `id` bigint unsigned NOT NULL AUTO_INCREMENT,
  `code` varchar(32) COLLATE utf8mb4_unicode_ci NOT NULL COMMENT '通道编码，平台内唯一',
  `name` varchar(64) COLLATE utf8mb4_unicode_ci NOT NULL COMMENT '通道展示名称',
  `provider_key` varchar(64) COLLATE utf8mb4_unicode_ci NOT NULL COMMENT '上游驱动 key（如 stay33、aliyun）',
  `provider_channel_id` int NOT NULL DEFAULT '0' COMMENT '上游通道 ID（参考文档 channel_id），0=由上游选默认',
  `status` tinyint(1) NOT NULL DEFAULT '1' COMMENT '启用状态',
  `priority` smallint unsigned NOT NULL DEFAULT '100' COMMENT '路由优先级，越小越优先',
  `weight` smallint unsigned NOT NULL DEFAULT '100' COMMENT '同优先级分流权重',
  `price_cents_per_segment` int unsigned NOT NULL DEFAULT '0' COMMENT '成本单价（分/条），仅成本核算',
  `daily_cap` int unsigned NOT NULL DEFAULT '0' COMMENT '单日条数上限，0=不限',
  `supports_regions_json` json DEFAULT NULL COMMENT '支持地区列表，null=不限制',
  `last_health_at` datetime DEFAULT NULL COMMENT '最近一次健康检查/测试发送时间',
  `created_at` timestamp NULL DEFAULT NULL,
  `updated_at` timestamp NULL DEFAULT NULL,
  PRIMARY KEY (`id`),
  UNIQUE KEY `sms_channels_code_unique` (`code`),
  KEY `sms_channels_status_priority_idx` (`status`,`priority`),
  KEY `sms_channels_provider_idx` (`provider_key`)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci COMMENT='平台可用发信通道，对应上游 channel_id；provider_key 必须等于当前短信驱动绑定';
/*!40101 SET character_set_client = @saved_cs_client */;

DROP TABLE IF EXISTS `sms_guard_events`;
/*!40101 SET @saved_cs_client     = @@character_set_client */;
/*!50503 SET character_set_client = utf8mb4 */;
CREATE TABLE `sms_guard_events` (
  `id` bigint unsigned NOT NULL AUTO_INCREMENT,
  `user_id` bigint unsigned NOT NULL COMMENT '所属租户',
  `batch_id` bigint unsigned DEFAULT NULL COMMENT '来源批次，未产生批次时为空',
  `scope` varchar(16) COLLATE utf8mb4_unicode_ci NOT NULL DEFAULT 'phone' COMMENT '判定维度：phone 单号码、account 账号',
  `rule_code` varchar(48) COLLATE utf8mb4_unicode_ci NOT NULL COMMENT '规则码：abuse_interval、abuse_phone_hour、abuse_phone_day、abuse_account_day',
  `recipient_hash` char(64) COLLATE utf8mb4_unicode_ci NOT NULL DEFAULT '' COMMENT '号码 HMAC，账号级规则为空',
  `recipient_masked` varchar(32) COLLATE utf8mb4_unicode_ci NOT NULL DEFAULT '' COMMENT '掩码号码',
  `limit_value` int unsigned NOT NULL DEFAULT '0' COMMENT '命中时的规则上限',
  `current_value` int unsigned NOT NULL DEFAULT '0' COMMENT '命中时的实际值',
  `hit_at` datetime NOT NULL COMMENT '命中时间',
  PRIMARY KEY (`id`),
  KEY `sms_guard_events_user_time_idx` (`user_id`,`hit_at`),
  KEY `sms_guard_events_user_rule_time_idx` (`user_id`,`rule_code`,`hit_at`),
  KEY `sms_guard_events_batch_idx` (`batch_id`)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci COMMENT='防刷命中记录：解释「这个号码为什么被拦」，也是智能检查额度规则的输入';
/*!40101 SET character_set_client = @saved_cs_client */;

DROP TABLE IF EXISTS `sms_message_recipients`;
/*!40101 SET @saved_cs_client     = @@character_set_client */;
/*!50503 SET character_set_client = utf8mb4 */;
CREATE TABLE `sms_message_recipients` (
  `id` bigint unsigned NOT NULL AUTO_INCREMENT,
  `batch_id` bigint unsigned NOT NULL COMMENT '所属批次 sms_messages.id',
  `message_id` varchar(24) COLLATE utf8mb4_unicode_ci NOT NULL COMMENT '批次号冗余，便于按对外号查询',
  `seq` int unsigned NOT NULL DEFAULT '0' COMMENT '批次内序号，保持请求号码顺序',
  `recipient` varchar(255) COLLATE utf8mb4_unicode_ci NOT NULL DEFAULT '' COMMENT '号码（可逆加密），仅供导出与合规查看',
  `recipient_masked` varchar(32) COLLATE utf8mb4_unicode_ci NOT NULL DEFAULT '' COMMENT '掩码号码 138****1234，列表默认展示',
  `recipient_hash` char(64) COLLATE utf8mb4_unicode_ci NOT NULL DEFAULT '' COMMENT '号码 HMAC，所有筛选与防刷计数只走此列',
  `status` varchar(16) COLLATE utf8mb4_unicode_ci NOT NULL DEFAULT 'pending' COMMENT '状态：pending、success、failed、blocked',
  `blocked_by` varchar(24) COLLATE utf8mb4_unicode_ci NOT NULL DEFAULT '' COMMENT '拦截方：空=未拦截、anti_abuse 防刷、quota 额度、provider 上游风控',
  `reason_code` varchar(48) COLLATE utf8mb4_unicode_ci NOT NULL DEFAULT '' COMMENT '原因码，如 abuse_interval、quota_exhausted、recipient_invalid',
  `reason_text` varchar(255) COLLATE utf8mb4_unicode_ci NOT NULL DEFAULT '' COMMENT '原因文案（面向用户）',
  `provider_code` varchar(32) COLLATE utf8mb4_unicode_ci NOT NULL DEFAULT '' COMMENT '上游返回码',
  `billable_count` smallint unsigned NOT NULL DEFAULT '0' COMMENT '该号码计费条数（成功才 >0）',
  `created_at` datetime NOT NULL COMMENT '创建时间',
  PRIMARY KEY (`id`),
  KEY `sms_recipients_batch_seq_idx` (`batch_id`,`seq`),
  KEY `sms_recipients_message_id_idx` (`message_id`),
  KEY `sms_recipients_batch_status_idx` (`batch_id`,`status`),
  KEY `sms_recipients_hash_time_idx` (`recipient_hash`,`created_at`)
) ENGINE=InnoDB AUTO_INCREMENT=2 DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci COMMENT='短信号码级明细：逐号状态、拦截原因与计费条数，防刷与智能检查的共同数据基础';
/*!40101 SET character_set_client = @saved_cs_client */;

DROP TABLE IF EXISTS `sms_messages`;
/*!40101 SET @saved_cs_client     = @@character_set_client */;
/*!50503 SET character_set_client = utf8mb4 */;
CREATE TABLE `sms_messages` (
  `id` bigint unsigned NOT NULL AUTO_INCREMENT,
  `message_id` varchar(24) COLLATE utf8mb4_unicode_ci NOT NULL COMMENT '平台批次号 SMS+YYMMDD+8 位序列，对外唯一',
  `user_id` bigint unsigned NOT NULL COMMENT '发起租户',
  `api_key_id` bigint unsigned DEFAULT NULL COMMENT '开放 API 调用时的密钥主键，控制台为 null',
  `source` varchar(16) COLLATE utf8mb4_unicode_ci NOT NULL DEFAULT 'console_test' COMMENT '来源：console_test 在线测试、open_api 开放接口',
  `idempotency_key` varchar(128) COLLATE utf8mb4_unicode_ci NOT NULL DEFAULT '' COMMENT '客户端幂等键；(user_id,idempotency_key) 唯一',
  `request_hash` char(64) COLLATE utf8mb4_unicode_ci NOT NULL DEFAULT '' COMMENT '请求内容摘要，同键异内容判 409',
  `signature_id` bigint unsigned DEFAULT NULL COMMENT '使用的签名主键',
  `signature_name_snapshot` varchar(64) COLLATE utf8mb4_unicode_ci NOT NULL DEFAULT '' COMMENT '签名原文快照',
  `channel_id` bigint unsigned DEFAULT NULL COMMENT '使用的平台通道主键，空=驱动默认',
  `channel_name_snapshot` varchar(64) COLLATE utf8mb4_unicode_ci NOT NULL DEFAULT '' COMMENT '通道名称快照',
  `provider_message_id` varchar(120) COLLATE utf8mb4_unicode_ci NOT NULL DEFAULT '' COMMENT '上游回执号，与平台 message_id 分开存',
  `template_code` varchar(32) COLLATE utf8mb4_unicode_ci NOT NULL DEFAULT '' COMMENT '使用的平台业务模板码，空=正文直发',
  `template_id` bigint unsigned DEFAULT NULL COMMENT '命中的租户/平台模板主键，正文直发时为空',
  `content_rendered` mediumtext COLLATE utf8mb4_unicode_ci NOT NULL COMMENT '渲染后的正文（已替换变量）',
  `request_snapshot_json` json DEFAULT NULL COMMENT '脱敏后的原始请求快照（掩码号码/变量/通道等）',
  `total_count` int unsigned NOT NULL DEFAULT '0' COMMENT '去重后号码数',
  `success_count` int unsigned NOT NULL DEFAULT '0' COMMENT '受理成功号码数',
  `failed_count` int unsigned NOT NULL DEFAULT '0' COMMENT '发送失败号码数',
  `blocked_count` int unsigned NOT NULL DEFAULT '0' COMMENT '被拦截号码数（平台防刷/额度/上游风控）',
  `consumed_count` int unsigned NOT NULL DEFAULT '0' COMMENT '上游计费条数（长短信按 per_count 累加），成本口径',
  `billable_count` int unsigned NOT NULL DEFAULT '0' COMMENT '平台计费条数（=受理成功条数），售价口径',
  `package_consumed` int unsigned NOT NULL DEFAULT '0' COMMENT '本次由资源包抵扣的条数',
  `unit_price_cents` int unsigned NOT NULL DEFAULT '0' COMMENT '结算时单价快照（分/条）',
  `balance_cost_cents` int unsigned NOT NULL DEFAULT '0' COMMENT '本次从余额扣除金额（分）',
  `status` varchar(16) COLLATE utf8mb4_unicode_ci NOT NULL DEFAULT 'pending' COMMENT '批次状态：pending、partial、success、failed、blocked、unknown',
  `settlement_status` varchar(16) COLLATE utf8mb4_unicode_ci NOT NULL DEFAULT 'none' COMMENT '结算状态：none、settled、released、failed',
  `error_code` smallint unsigned NOT NULL DEFAULT '0' COMMENT '请求级错误业务码，0=无',
  `error_message` varchar(500) COLLATE utf8mb4_unicode_ci NOT NULL DEFAULT '' COMMENT '请求级错误文案',
  `ip_address` varchar(45) COLLATE utf8mb4_unicode_ci NOT NULL DEFAULT '' COMMENT '发起方 IP（开放 API 排障用）',
  `trace_id` varchar(64) COLLATE utf8mb4_unicode_ci NOT NULL DEFAULT '' COMMENT '链路追踪号',
  `finished_at` datetime DEFAULT NULL COMMENT '批次结束时间',
  `created_at` timestamp NULL DEFAULT NULL,
  `updated_at` timestamp NULL DEFAULT NULL,
  PRIMARY KEY (`id`),
  UNIQUE KEY `sms_messages_message_id_unique` (`message_id`),
  UNIQUE KEY `sms_messages_user_idem_unique` (`user_id`,`idempotency_key`),
  KEY `sms_messages_user_time_idx` (`user_id`,`created_at`),
  KEY `sms_messages_user_status_time_idx` (`user_id`,`status`,`created_at`),
  KEY `sms_messages_api_key_time_idx` (`api_key_id`,`created_at`),
  KEY `sms_messages_signature_time_idx` (`signature_id`,`created_at`),
  KEY `sms_messages_provider_msg_idx` (`provider_message_id`)
) ENGINE=InnoDB AUTO_INCREMENT=2 DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci COMMENT='短信发送批次（一次请求一条）：请求快照、计费结果与状态机';
/*!40101 SET character_set_client = @saved_cs_client */;

DROP TABLE IF EXISTS `sms_pack_transactions`;
/*!40101 SET @saved_cs_client     = @@character_set_client */;
/*!50503 SET character_set_client = utf8mb4 */;
CREATE TABLE `sms_pack_transactions` (
  `id` bigint unsigned NOT NULL AUTO_INCREMENT,
  `pack_id` bigint unsigned NOT NULL COMMENT '资源包主键',
  `user_id` bigint unsigned NOT NULL COMMENT '所属租户（冗余，便于按租户查询）',
  `type` varchar(24) COLLATE utf8mb4_unicode_ci NOT NULL COMMENT '类型：grant 发放、consume 消耗、restore 恢复、expire 过期、revoke 收回、adjust 调整',
  `delta_count` int NOT NULL COMMENT '变动条数，消耗为负、发放为正',
  `count_after` int unsigned NOT NULL COMMENT '变动后剩余条数快照',
  `message_id` bigint unsigned DEFAULT NULL COMMENT '来源发送批次（消耗/恢复时）',
  `operator_type` varchar(16) COLLATE utf8mb4_unicode_ci NOT NULL DEFAULT 'system' COMMENT '操作者类型：system、admin、client',
  `operator_id` bigint unsigned DEFAULT NULL COMMENT '操作者主键',
  `remark` varchar(255) COLLATE utf8mb4_unicode_ci NOT NULL DEFAULT '' COMMENT '备注',
  `created_at` datetime NOT NULL COMMENT '发生时间',
  PRIMARY KEY (`id`),
  KEY `sms_pack_tx_pack_id_idx` (`pack_id`,`id`),
  KEY `sms_pack_tx_user_time_idx` (`user_id`,`created_at`),
  KEY `sms_pack_tx_message_idx` (`message_id`)
) ENGINE=InnoDB AUTO_INCREMENT=2 DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci COMMENT='资源包只增流水：发放/消耗/恢复/过期/调整，可在任意时刻重算剩余对账';
/*!40101 SET character_set_client = @saved_cs_client */;

DROP TABLE IF EXISTS `sms_package_skus`;
/*!40101 SET @saved_cs_client     = @@character_set_client */;
/*!50503 SET character_set_client = utf8mb4 */;
CREATE TABLE `sms_package_skus` (
  `id` bigint unsigned NOT NULL AUTO_INCREMENT,
  `code` varchar(32) COLLATE utf8mb4_unicode_ci NOT NULL COMMENT '货架编码，对外稳定标识',
  `name` varchar(100) COLLATE utf8mb4_unicode_ci NOT NULL COMMENT '展示名称',
  `count` int unsigned NOT NULL COMMENT '包含发送条数',
  `valid_days` int unsigned NOT NULL COMMENT '有效期天数（自发放起算）',
  `price_cents` int unsigned NOT NULL DEFAULT '0' COMMENT '售价（分）：短信域自持价格，不再借用商品 pricing',
  `status` tinyint(1) NOT NULL DEFAULT '1' COMMENT '上下架状态',
  `sort_order` int unsigned NOT NULL DEFAULT '0' COMMENT '排序值，越小越前',
  `description` varchar(500) COLLATE utf8mb4_unicode_ci NOT NULL DEFAULT '' COMMENT '货架说明',
  `created_at` timestamp NULL DEFAULT NULL,
  `updated_at` timestamp NULL DEFAULT NULL,
  PRIMARY KEY (`id`),
  UNIQUE KEY `sms_package_skus_code_unique` (`code`),
  KEY `sms_package_skus_status_sort_idx` (`status`,`sort_order`)
) ENGINE=InnoDB AUTO_INCREMENT=3 DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci COMMENT='资源包货架：绑定 product_type=sms 的商品，复用优惠券/会员折扣/账单展示';
/*!40101 SET character_set_client = @saved_cs_client */;

DROP TABLE IF EXISTS `sms_payg_charges`;
/*!40101 SET @saved_cs_client     = @@character_set_client */;
/*!50503 SET character_set_client = utf8mb4 */;
CREATE TABLE `sms_payg_charges` (
  `id` bigint unsigned NOT NULL AUTO_INCREMENT,
  `user_id` bigint unsigned NOT NULL COMMENT '扣费租户',
  `batch_id` bigint unsigned NOT NULL COMMENT '来源批次 sms_messages.id',
  `message_id` varchar(24) COLLATE utf8mb4_unicode_ci NOT NULL DEFAULT '' COMMENT '批次号冗余',
  `quantity` int unsigned NOT NULL COMMENT '按量计费条数',
  `unit_price_cents` int unsigned NOT NULL COMMENT '单价快照（分/条）',
  `amount_cents` int unsigned NOT NULL COMMENT '扣款金额（分）',
  `status` varchar(16) COLLATE utf8mb4_unicode_ci NOT NULL DEFAULT 'charged' COMMENT '状态：charged 已扣、refunded 已退、waived 免收、failed 失败',
  `ledger_entry_id` bigint unsigned DEFAULT NULL COMMENT '对应 finance_ledger_entries.id',
  `created_at` datetime NOT NULL COMMENT '创建时间',
  PRIMARY KEY (`id`),
  UNIQUE KEY `sms_payg_charges_batch_unique` (`batch_id`),
  KEY `sms_payg_charges_user_time_idx` (`user_id`,`created_at`),
  KEY `sms_payg_charges_status_idx` (`status`)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci COMMENT='短信按量扣费账：一次批次一条，关联台账行，便于对账与冲正';
/*!40101 SET character_set_client = @saved_cs_client */;

DROP TABLE IF EXISTS `sms_pricing_rules`;
/*!40101 SET @saved_cs_client     = @@character_set_client */;
/*!50503 SET character_set_client = utf8mb4 */;
CREATE TABLE `sms_pricing_rules` (
  `id` bigint unsigned NOT NULL AUTO_INCREMENT,
  `scope` varchar(16) COLLATE utf8mb4_unicode_ci NOT NULL COMMENT '生效范围：global 全局、tenant 租户专属',
  `user_id` bigint unsigned DEFAULT NULL COMMENT 'scope=tenant 时的租户主键',
  `min_count` int unsigned NOT NULL DEFAULT '0' COMMENT '阶梯起点（按月计费条数），用于阶梯命中',
  `unit_price_cents` int unsigned NOT NULL COMMENT '每条单价（分）',
  `currency` char(3) COLLATE utf8mb4_unicode_ci NOT NULL DEFAULT 'CNY' COMMENT '币种',
  `effective_from` datetime DEFAULT NULL COMMENT '生效开始时间，空=立即',
  `effective_to` datetime DEFAULT NULL COMMENT '生效结束时间，空=长期',
  `status` tinyint(1) NOT NULL DEFAULT '1' COMMENT '启用状态',
  `created_at` timestamp NULL DEFAULT NULL,
  `updated_at` timestamp NULL DEFAULT NULL,
  PRIMARY KEY (`id`),
  KEY `sms_pricing_scope_user_status_idx` (`scope`,`user_id`,`status`),
  KEY `sms_pricing_scope_min_idx` (`scope`,`min_count`)
) ENGINE=InnoDB AUTO_INCREMENT=5 DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci COMMENT='短信按量单价规则：全局阶梯与租户专属，发送时快照进账单批次';
/*!40101 SET character_set_client = @saved_cs_client */;

DROP TABLE IF EXISTS `sms_provider_templates`;
/*!40101 SET @saved_cs_client     = @@character_set_client */;
/*!50503 SET character_set_client = utf8mb4 */;
CREATE TABLE `sms_provider_templates` (
  `id` bigint unsigned NOT NULL AUTO_INCREMENT,
  `plugin_key` varchar(64) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci NOT NULL COMMENT '短信插件 key（字符串关联，不外键；卸载插件不硬删本表）',
  `title` varchar(120) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci NOT NULL DEFAULT '' COMMENT '模板名称（提交运营商审核时作为 TemplateName，对齐 ZJMF message_template.title）',
  `business_code` varchar(32) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci DEFAULT NULL COMMENT '映射的 notification_templates.code（channel=sms）；NULL=未挂接业务码',
  `provider_template_id` varchar(120) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci DEFAULT NULL COMMENT '运营商原生模板 ID（SMS_xxx / 数字码）；draft 未提交模板为 NULL',
  `provider_sign` varchar(64) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci NOT NULL DEFAULT '' COMMENT '短信签名（部分运营商模板与签名成对提交）',
  `content` longtext CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci NOT NULL COMMENT '运营商侧模板原文（${var} 占位语法，与本地 {{var}} 语法不同）',
  `remark` varchar(500) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci NOT NULL DEFAULT '' COMMENT '申请备注（提交运营商审核时作为 Remark，对齐 ZJMF message_template.remark）',
  `variables_json` json DEFAULT NULL COMMENT '运营商模板变量名列表（发送解析时与渲染参数求交集校验）',
  `status` varchar(20) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci NOT NULL DEFAULT 'draft' COMMENT '生命周期：draft=未提交（本地草稿） pending=审核中 approved=通过（解析唯一有效态） rejected=驳回 deleted=运营商侧已删除',
  `reject_reason` varchar(500) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci NOT NULL DEFAULT '' COMMENT '审核驳回原因（管理端回显）',
  `raw_json` json DEFAULT NULL COMMENT '运营商原始响应摘要（脱敏后，仅审计用）',
  `synced_at` timestamp NULL DEFAULT NULL COMMENT '最近一次同步时间（approved 多条时按此取最新，并列按 id）',
  `created_at` timestamp NULL DEFAULT NULL,
  `updated_at` timestamp NULL DEFAULT NULL,
  PRIMARY KEY (`id`),
  UNIQUE KEY `sms_provider_templates_plugin_template_unique` (`plugin_key`,`provider_template_id`),
  KEY `sms_provider_templates_lookup_index` (`plugin_key`,`business_code`,`status`)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci COMMENT='短信运营商模板映射（插件同步运营商 API 审核状态，发送解析唯一有效态为 approved）';
/*!40101 SET character_set_client = @saved_cs_client */;

DROP TABLE IF EXISTS `sms_resource_packs`;
/*!40101 SET @saved_cs_client     = @@character_set_client */;
/*!50503 SET character_set_client = utf8mb4 */;
CREATE TABLE `sms_resource_packs` (
  `id` bigint unsigned NOT NULL AUTO_INCREMENT,
  `user_id` bigint unsigned NOT NULL COMMENT '所属租户',
  `package_no` varchar(40) COLLATE utf8mb4_unicode_ci NOT NULL COMMENT '资源包编号，对外展示与对账',
  `sku_id` bigint unsigned DEFAULT NULL COMMENT '来源货架项，管理端发放可为空',
  `invoice_id` bigint unsigned DEFAULT NULL COMMENT '购买来源账单，管理端发放为空',
  `source` varchar(24) COLLATE utf8mb4_unicode_ci NOT NULL DEFAULT 'purchase' COMMENT '来源：purchase 购买、admin_grant 赠予、compensation 补偿',
  `name_snapshot` varchar(100) COLLATE utf8mb4_unicode_ci NOT NULL DEFAULT '' COMMENT '发放时的名称快照，改价改名不影响存量',
  `total_count` int unsigned NOT NULL COMMENT '总条数',
  `used_count` int unsigned NOT NULL DEFAULT '0' COMMENT '已消耗条数',
  `remaining_count` int unsigned NOT NULL COMMENT '剩余条数 = total - used（过期后归零）',
  `unit_price_cents` int unsigned NOT NULL DEFAULT '0' COMMENT '购买时折算单价（分），仅供成本核算',
  `status` varchar(16) COLLATE utf8mb4_unicode_ci NOT NULL DEFAULT 'active' COMMENT '状态：active 有效、expired 已过期、depleted 已耗尽',
  `effective_at` datetime NOT NULL COMMENT '生效时间',
  `expires_at` datetime NOT NULL COMMENT '过期时间',
  `remark` varchar(255) COLLATE utf8mb4_unicode_ci NOT NULL DEFAULT '' COMMENT '备注（管理端发放原因等）',
  `created_at` timestamp NULL DEFAULT NULL,
  `updated_at` timestamp NULL DEFAULT NULL,
  PRIMARY KEY (`id`),
  UNIQUE KEY `sms_resource_packs_no_unique` (`package_no`),
  UNIQUE KEY `sms_resource_packs_invoice_unique` (`invoice_id`),
  KEY `sms_resource_packs_user_status_exp_idx` (`user_id`,`status`,`expires_at`)
) ENGINE=InnoDB AUTO_INCREMENT=2 DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci COMMENT='租户资源包实例：剩余条数按 FEFO 扣减，过期后剩余冻结不可用';
/*!40101 SET character_set_client = @saved_cs_client */;

DROP TABLE IF EXISTS `sms_signatures`;
/*!40101 SET @saved_cs_client     = @@character_set_client */;
/*!50503 SET character_set_client = utf8mb4 */;
CREATE TABLE `sms_signatures` (
  `id` bigint unsigned NOT NULL AUTO_INCREMENT,
  `user_id` bigint unsigned NOT NULL COMMENT '所属租户',
  `name` varchar(64) COLLATE utf8mb4_unicode_ci NOT NULL COMMENT '签名原文（可含【】〖〗）',
  `normalized_name` varchar(64) COLLATE utf8mb4_unicode_ci NOT NULL COMMENT '归一化签名（去括号与空白），发送按它匹配',
  `status` varchar(24) COLLATE utf8mb4_unicode_ci NOT NULL DEFAULT 'draft' COMMENT '状态：draft 草稿、pending 审核中、approved 通过、rejected 驳回、offline 已下线',
  `channel_type` varchar(16) COLLATE utf8mb4_unicode_ci NOT NULL DEFAULT '' COMMENT '短信通道类型：personal 个人、enterprise 企业；空=未填写',
  `sign_type` varchar(16) COLLATE utf8mb4_unicode_ci NOT NULL DEFAULT '' COMMENT '签名类型：app、website、other；空=未填写',
  `remark` varchar(255) COLLATE utf8mb4_unicode_ci NOT NULL DEFAULT '' COMMENT '申请备注',
  `reject_reason` varchar(500) COLLATE utf8mb4_unicode_ci NOT NULL DEFAULT '' COMMENT '驳回原因',
  `provider_sign_id` varchar(120) COLLATE utf8mb4_unicode_ci NOT NULL DEFAULT '' COMMENT '上游（运营商/短信平台）签名 ID，审核通过后回填',
  `provider_sign_name` varchar(64) COLLATE utf8mb4_unicode_ci NOT NULL DEFAULT '' COMMENT '上游签名名称快照',
  `provider_key` varchar(64) COLLATE utf8mb4_unicode_ci NOT NULL DEFAULT '' COMMENT '承接提审的上游插件 key（如 mcloud）；空=尚未提交上游',
  `provider_status` varchar(16) COLLATE utf8mb4_unicode_ci NOT NULL DEFAULT '' COMMENT '上游审核状态：pending 待审、approved 通过、rejected 驳回、deleted 删除、failed 提交失败',
  `provider_status_text` varchar(32) COLLATE utf8mb4_unicode_ci NOT NULL DEFAULT '' COMMENT '上游状态原文（如「待审核」「已通过」），直接展示给租户',
  `provider_reason` varchar(500) COLLATE utf8mb4_unicode_ci NOT NULL DEFAULT '' COMMENT '上游驳回/失败原因原文',
  `provider_submitted_at` datetime DEFAULT NULL COMMENT '最近一次提交上游审核的时间',
  `provider_synced_at` datetime DEFAULT NULL COMMENT '最近一次从上游同步状态的时间',
  `is_default` tinyint(1) NOT NULL DEFAULT '0' COMMENT '是否该租户默认签名，发送未指定时使用',
  `usage_count` int unsigned NOT NULL DEFAULT '0' COMMENT '累计使用条数，仅用于展示',
  `submitted_at` datetime DEFAULT NULL COMMENT '最近一次提交审核时间',
  `reviewed_by` bigint unsigned DEFAULT NULL COMMENT '审核管理员主键',
  `reviewed_at` datetime DEFAULT NULL COMMENT '审核时间',
  `created_at` timestamp NULL DEFAULT NULL,
  `updated_at` timestamp NULL DEFAULT NULL,
  PRIMARY KEY (`id`),
  UNIQUE KEY `sms_signatures_user_name_unique` (`user_id`,`normalized_name`),
  KEY `sms_signatures_user_status_idx` (`user_id`,`status`),
  KEY `sms_signatures_status_submitted_idx` (`status`,`submitted_at`),
  KEY `sms_signatures_provider_status_idx` (`provider_status`)
) ENGINE=InnoDB AUTO_INCREMENT=10 DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci COMMENT='租户短信签名：状态机约束发送，只有 approved 且已回填上游签名 ID 才可用';
/*!40101 SET character_set_client = @saved_cs_client */;

DROP TABLE IF EXISTS `sms_templates`;
/*!40101 SET @saved_cs_client     = @@character_set_client */;
/*!50503 SET character_set_client = utf8mb4 */;
CREATE TABLE `sms_templates` (
  `id` bigint unsigned NOT NULL AUTO_INCREMENT,
  `user_id` bigint unsigned NOT NULL COMMENT '所属租户；0=平台免审核模板（全租户可用）',
  `is_platform` tinyint(1) NOT NULL DEFAULT '0' COMMENT '是否平台预置免审核模板',
  `name` varchar(64) COLLATE utf8mb4_unicode_ci NOT NULL COMMENT '模板名称，提审时作为模板名',
  `scene` varchar(16) COLLATE utf8mb4_unicode_ci NOT NULL DEFAULT 'notify' COMMENT '场景：verify 验证码、notify 通知、marketing 营销',
  `content` text COLLATE utf8mb4_unicode_ci NOT NULL COMMENT '模板正文，变量用 ${name} 占位',
  `variables_json` json DEFAULT NULL COMMENT '正文中解析出的变量名列表',
  `remark` varchar(255) COLLATE utf8mb4_unicode_ci NOT NULL DEFAULT '' COMMENT '申请说明',
  `status` varchar(16) COLLATE utf8mb4_unicode_ci NOT NULL DEFAULT 'draft' COMMENT '状态：draft 草稿、pending 审核中、approved 通过、rejected 驳回、offline 已下线',
  `reject_reason` varchar(500) COLLATE utf8mb4_unicode_ci NOT NULL DEFAULT '' COMMENT '驳回原因',
  `provider_key` varchar(64) COLLATE utf8mb4_unicode_ci NOT NULL DEFAULT '' COMMENT '承接提审的上游插件 key',
  `provider_template_id` varchar(120) COLLATE utf8mb4_unicode_ci NOT NULL DEFAULT '' COMMENT '上游（运营商/短信平台）模板 ID',
  `provider_status` varchar(24) COLLATE utf8mb4_unicode_ci NOT NULL DEFAULT '' COMMENT '运营商审核状态：空/not_required/pending/approved/rejected/deleted/failed',
  `provider_status_text` varchar(32) COLLATE utf8mb4_unicode_ci NOT NULL DEFAULT '' COMMENT '运营商状态原文',
  `provider_reason` varchar(500) COLLATE utf8mb4_unicode_ci NOT NULL DEFAULT '' COMMENT '运营商驳回/失败原因',
  `provider_submitted_at` datetime DEFAULT NULL COMMENT '最近一次提交运营商时间',
  `provider_synced_at` datetime DEFAULT NULL COMMENT '最近一次同步运营商状态时间',
  `submitted_at` datetime DEFAULT NULL COMMENT '最近一次提交审核时间',
  `reviewed_by` bigint unsigned DEFAULT NULL COMMENT '审核管理员主键',
  `reviewed_at` datetime DEFAULT NULL COMMENT '审核时间',
  `usage_count` int unsigned NOT NULL DEFAULT '0' COMMENT '累计使用条数，仅用于展示',
  `created_at` timestamp NULL DEFAULT NULL,
  `updated_at` timestamp NULL DEFAULT NULL,
  PRIMARY KEY (`id`),
  KEY `sms_templates_user_status_idx` (`user_id`,`status`),
  KEY `sms_templates_status_submitted_idx` (`status`,`submitted_at`)
) ENGINE=InnoDB AUTO_INCREMENT=100031 DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci COMMENT='租户/平台短信模板：租户提交后经插件推送运营商审核；平台模板免审核直接可用';
/*!40101 SET character_set_client = @saved_cs_client */;

DROP TABLE IF EXISTS `supplier_plugin_bindings`;
/*!40101 SET @saved_cs_client     = @@character_set_client */;
/*!50503 SET character_set_client = utf8mb4 */;
CREATE TABLE `supplier_plugin_bindings` (
  `id` bigint unsigned NOT NULL AUTO_INCREMENT,
  `supplier_id` bigint unsigned NOT NULL,
  `plugin_id` bigint unsigned NOT NULL,
  `provider_key` varchar(120) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci NOT NULL,
  `environment` varchar(30) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci NOT NULL DEFAULT 'production',
  `status` tinyint unsigned NOT NULL DEFAULT '1',
  `priority` int NOT NULL DEFAULT '0',
  `base_url` varchar(255) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci DEFAULT NULL,
  `account_name` varchar(120) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci DEFAULT NULL,
  `config_json` json DEFAULT NULL,
  `secret_json` longtext CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci,
  `has_secret_json` json DEFAULT NULL,
  `last_checked_at` timestamp NULL DEFAULT NULL,
  `last_check_status` varchar(30) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci DEFAULT NULL,
  `last_check_error` varchar(500) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci DEFAULT NULL,
  `created_by` bigint unsigned DEFAULT NULL,
  `updated_by` bigint unsigned DEFAULT NULL,
  `created_at` timestamp NULL DEFAULT NULL,
  `updated_at` timestamp NULL DEFAULT NULL,
  PRIMARY KEY (`id`),
  UNIQUE KEY `supplier_plugin_unique` (`supplier_id`,`plugin_id`,`environment`),
  KEY `supplier_plugin_provider_status_idx` (`provider_key`,`status`),
  KEY `supplier_plugin_plugin_status_idx` (`plugin_id`,`status`),
  CONSTRAINT `supplier_plugin_bindings_plugin_id_foreign` FOREIGN KEY (`plugin_id`) REFERENCES `integration_plugins` (`id`) ON DELETE RESTRICT,
  CONSTRAINT `supplier_plugin_bindings_supplier_id_foreign` FOREIGN KEY (`supplier_id`) REFERENCES `suppliers` (`id`) ON DELETE RESTRICT
) ENGINE=InnoDB AUTO_INCREMENT=105 DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci COMMENT='供应商插件绑定表，记录供应商接入的插件、环境、优先级与连通状态';
/*!40101 SET character_set_client = @saved_cs_client */;

DROP TABLE IF EXISTS `suppliers`;
/*!40101 SET @saved_cs_client     = @@character_set_client */;
/*!50503 SET character_set_client = utf8mb4 */;
CREATE TABLE `suppliers` (
  `id` bigint unsigned NOT NULL AUTO_INCREMENT,
  `name` varchar(120) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci NOT NULL,
  `code` varchar(50) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci NOT NULL,
  `contact_name` varchar(60) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci DEFAULT NULL,
  `contact_phone` varchar(30) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci DEFAULT NULL,
  `contact_email` varchar(100) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci DEFAULT NULL,
  `website` varchar(255) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci DEFAULT NULL,
  `status` tinyint NOT NULL DEFAULT '1' COMMENT '0=停用 1=启用',
  `sort_order` int NOT NULL DEFAULT '0',
  `notes` text CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci,
  `created_at` timestamp NULL DEFAULT NULL,
  `updated_at` timestamp NULL DEFAULT NULL,
  PRIMARY KEY (`id`),
  UNIQUE KEY `suppliers_code_unique` (`code`),
  KEY `suppliers_status_sort_order_index` (`status`,`sort_order`)
) ENGINE=InnoDB AUTO_INCREMENT=93 DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci COMMENT='供应商表，记录供应商编码、联系方式、启用状态与备注';
/*!40101 SET character_set_client = @saved_cs_client */;

DROP TABLE IF EXISTS `system_installation`;
/*!40101 SET @saved_cs_client     = @@character_set_client */;
/*!50503 SET character_set_client = utf8mb4 */;
CREATE TABLE `system_installation` (
  `id` tinyint unsigned NOT NULL COMMENT '安装记录主键，固定为 1',
  `app_version` varchar(32) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci NOT NULL COMMENT '数据库最后成功升级到的代码版本号',
  `adopted_at` timestamp NULL DEFAULT NULL COMMENT '首次采纳既有数据库的时间，空表示未采纳',
  `upgraded_at` timestamp NULL DEFAULT NULL COMMENT '最近一次成功升级完成时间',
  `created_at` timestamp NULL DEFAULT NULL,
  `updated_at` timestamp NULL DEFAULT NULL,
  PRIMARY KEY (`id`)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci COMMENT='系统安装版本账本：单行记录数据库最后成功升级到的代码版本';
/*!40101 SET character_set_client = @saved_cs_client */;

DROP TABLE IF EXISTS `system_upgrade_runs`;
/*!40101 SET @saved_cs_client     = @@character_set_client */;
/*!50503 SET character_set_client = utf8mb4 */;
CREATE TABLE `system_upgrade_runs` (
  `id` bigint unsigned NOT NULL AUTO_INCREMENT COMMENT '升级记录自增主键',
  `from_version` varchar(32) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci DEFAULT NULL COMMENT '来源代码版本；首次采纳时为 NULL',
  `to_version` varchar(32) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci NOT NULL COMMENT '目标代码版本',
  `status` varchar(20) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci NOT NULL COMMENT '执行状态：running 执行中 / completed 成功 / failed 未产生结构变更的失败 / recovery_required 已产生结构变更需人工恢复 / adopted 首次采纳',
  `pending_count` int unsigned NOT NULL DEFAULT '0' COMMENT '本次开始时的待执行迁移数量',
  `executed_count` int unsigned NOT NULL DEFAULT '0' COMMENT '本次实际执行的迁移数量',
  `executed_migrations` json DEFAULT NULL COMMENT '本次执行的迁移文件名列表（JSON 数组）',
  `backup_path` varchar(500) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci DEFAULT NULL COMMENT '升级前数据库备份文件的绝对路径；跳过备份时为 NULL',
  `error_message` text CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci COMMENT '失败摘要，最多保留 1000 字符',
  `operator` varchar(50) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci DEFAULT NULL COMMENT '执行升级的命令行操作者，系统任务记为 SYSTEM',
  `client_ip` varchar(45) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci DEFAULT NULL COMMENT '操作者 IP；命令行执行时为 NULL',
  `started_at` timestamp NOT NULL COMMENT '升级开始时间',
  `finished_at` timestamp NULL DEFAULT NULL COMMENT '升级结束时间，未结束时为 NULL',
  `created_at` timestamp NULL DEFAULT NULL,
  `updated_at` timestamp NULL DEFAULT NULL,
  PRIMARY KEY (`id`),
  KEY `system_upgrade_runs_status_started_idx` (`status`,`started_at`),
  KEY `system_upgrade_runs_started_idx` (`started_at`)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci COMMENT='系统升级执行记录：每次升级的来源/目标版本、状态、备份与失败摘要';
/*!40101 SET character_set_client = @saved_cs_client */;

DROP TABLE IF EXISTS `third_product_groups`;
/*!40101 SET @saved_cs_client     = @@character_set_client */;
/*!50503 SET character_set_client = utf8mb4 */;
CREATE TABLE `third_product_groups` (
  `id` bigint unsigned NOT NULL AUTO_INCREMENT,
  `second_product_group_id` bigint unsigned NOT NULL,
  `name` varchar(100) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci NOT NULL,
  `slug` varchar(100) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci DEFAULT NULL,
  `description` varchar(255) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci DEFAULT NULL,
  `sort_order` int NOT NULL DEFAULT '0',
  `is_visible` tinyint unsigned NOT NULL DEFAULT '1',
  `created_at` timestamp NULL DEFAULT NULL,
  `updated_at` timestamp NULL DEFAULT NULL,
  PRIMARY KEY (`id`),
  UNIQUE KEY `uq_third_second_slug` (`second_product_group_id`,`slug`),
  KEY `idx_third_second_visible_sort` (`second_product_group_id`,`is_visible`,`sort_order`),
  CONSTRAINT `fk_third_second_group` FOREIGN KEY (`second_product_group_id`) REFERENCES `second_product_groups` (`id`) ON DELETE RESTRICT
) ENGINE=InnoDB AUTO_INCREMENT=50 DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci COMMENT='三级商品分组表，挂在二级分组下并承载展示配置';
/*!40101 SET character_set_client = @saved_cs_client */;

DROP TABLE IF EXISTS `ticket_replies`;
/*!40101 SET @saved_cs_client     = @@character_set_client */;
/*!50503 SET character_set_client = utf8mb4 */;
CREATE TABLE `ticket_replies` (
  `id` bigint unsigned NOT NULL AUTO_INCREMENT,
  `ticket_id` bigint unsigned NOT NULL,
  `user_id` bigint unsigned NOT NULL,
  `content` text CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci NOT NULL,
  `is_staff` tinyint NOT NULL DEFAULT '0',
  `attachments` json DEFAULT NULL,
  `quote_reply_id` bigint unsigned DEFAULT NULL,
  `recalled_at` timestamp NULL DEFAULT NULL,
  `created_at` timestamp NOT NULL DEFAULT CURRENT_TIMESTAMP,
  PRIMARY KEY (`id`),
  KEY `ticket_replies_ticket_created_id_idx` (`ticket_id`,`created_at`,`id`),
  KEY `idx_stage2_ticket_replies_quote_reply_id` (`quote_reply_id`),
  CONSTRAINT `fk_stage2_ticket_replies_quote_reply_id` FOREIGN KEY (`quote_reply_id`) REFERENCES `ticket_replies` (`id`) ON DELETE SET NULL,
  CONSTRAINT `fk_ticket_replies_ticket_id` FOREIGN KEY (`ticket_id`) REFERENCES `tickets` (`id`) ON DELETE CASCADE
) ENGINE=InnoDB AUTO_INCREMENT=213 DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci COMMENT='工单回复表，记录回复正文、附件、员工标记与引用回复';
/*!40101 SET character_set_client = @saved_cs_client */;

DROP TABLE IF EXISTS `tickets`;
/*!40101 SET @saved_cs_client     = @@character_set_client */;
/*!50503 SET character_set_client = utf8mb4 */;
CREATE TABLE `tickets` (
  `id` bigint unsigned NOT NULL AUTO_INCREMENT,
  `user_id` bigint unsigned NOT NULL,
  `department` varchar(30) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci NOT NULL DEFAULT 'support',
  `subject` varchar(200) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci NOT NULL,
  `priority` tinyint NOT NULL DEFAULT '1' COMMENT '1=低 2=中 3=高 4=紧急',
  `status` tinyint NOT NULL DEFAULT '0' COMMENT '0=开启 1=客户回复 2=员工回复 3=已关闭',
  `service_id` bigint unsigned DEFAULT NULL,
  `assignee_id` bigint unsigned DEFAULT NULL,
  `created_at` timestamp NULL DEFAULT NULL,
  `updated_at` timestamp NULL DEFAULT NULL,
  `close_reason` varchar(20) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci DEFAULT NULL COMMENT 'admin, client, auto',
  PRIMARY KEY (`id`),
  KEY `tickets_user_status_updated_at_idx` (`user_id`,`status`,`updated_at`),
  KEY `tickets_status_updated_at_idx` (`status`,`updated_at`),
  KEY `tickets_user_updated_at_idx` (`user_id`,`updated_at`,`id`),
  KEY `tickets_service_id_idx` (`service_id`),
  KEY `idx_stage2_tickets_assignee_id` (`assignee_id`),
  CONSTRAINT `fk_stage2_tickets_assignee_id` FOREIGN KEY (`assignee_id`) REFERENCES `admin_users` (`id`) ON DELETE SET NULL,
  CONSTRAINT `fk_stage2_tickets_service_id` FOREIGN KEY (`service_id`) REFERENCES `services` (`id`) ON DELETE SET NULL,
  CONSTRAINT `fk_tickets_user_id` FOREIGN KEY (`user_id`) REFERENCES `users` (`id`) ON DELETE RESTRICT
) ENGINE=InnoDB AUTO_INCREMENT=90 DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci COMMENT='工单表，记录会员提交的问题、优先级、处理状态与关闭原因';
/*!40101 SET character_set_client = @saved_cs_client */;

DROP TABLE IF EXISTS `user_accounts`;
/*!40101 SET @saved_cs_client     = @@character_set_client */;
/*!50503 SET character_set_client = utf8mb4 */;
CREATE TABLE `user_accounts` (
  `user_id` bigint unsigned NOT NULL COMMENT '用户ID，同时作为账户主键',
  `cash_balance` decimal(12,2) NOT NULL DEFAULT '0.00' COMMENT '现金余额',
  `credit_limit` decimal(12,2) NOT NULL DEFAULT '0.00' COMMENT '授信额度',
  `referral_frozen_balance` decimal(12,2) NOT NULL DEFAULT '0.00' COMMENT '冻结中的推荐奖励余额',
  `referral_available_balance` decimal(12,2) NOT NULL DEFAULT '0.00' COMMENT '可用推荐奖励余额',
  `referral_pending_withdrawal_balance` decimal(12,2) NOT NULL DEFAULT '0.00' COMMENT '提现审核中的推荐奖励余额',
  `referral_withdrawn_balance` decimal(12,2) NOT NULL DEFAULT '0.00' COMMENT '已提现推荐奖励累计金额',
  `version` int unsigned NOT NULL DEFAULT '0' COMMENT '乐观锁版本号',
  `created_at` timestamp NULL DEFAULT NULL COMMENT '创建时间',
  `updated_at` timestamp NULL DEFAULT NULL COMMENT '更新时间',
  PRIMARY KEY (`user_id`),
  CONSTRAINT `fk_user_accounts_user_id` FOREIGN KEY (`user_id`) REFERENCES `users` (`id`) ON DELETE RESTRICT
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci COMMENT='用户账户余额源表，集中承载现金余额、授信和推荐奖励余额';
/*!40101 SET character_set_client = @saved_cs_client */;

DROP TABLE IF EXISTS `user_coupons`;
/*!40101 SET @saved_cs_client     = @@character_set_client */;
/*!50503 SET character_set_client = utf8mb4 */;
CREATE TABLE `user_coupons` (
  `id` bigint unsigned NOT NULL AUTO_INCREMENT,
  `uid` varchar(32) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci DEFAULT NULL,
  `coupon_id` bigint unsigned NOT NULL,
  `user_id` bigint unsigned NOT NULL,
  `receive_type` varchar(20) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci NOT NULL DEFAULT 'claim',
  `status` tinyint NOT NULL DEFAULT '1' COMMENT '优惠券状态：1=持有 2=已使用 3=已回收',
  `claimed_at` timestamp NULL DEFAULT NULL,
  `used_at` timestamp NULL DEFAULT NULL,
  `revoked_at` timestamp NULL DEFAULT NULL,
  `reserved_until` timestamp NULL DEFAULT NULL,
  `granted_at` timestamp NULL DEFAULT NULL,
  `last_used_at` timestamp NULL DEFAULT NULL,
  `remark` varchar(255) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci DEFAULT NULL,
  `operator` varchar(100) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci DEFAULT NULL,
  `trace_id` varchar(64) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci DEFAULT NULL,
  `created_at` timestamp NULL DEFAULT NULL,
  `updated_at` timestamp NULL DEFAULT NULL,
  PRIMARY KEY (`id`),
  UNIQUE KEY `user_coupons_coupon_user_unique` (`coupon_id`,`user_id`),
  UNIQUE KEY `user_coupons_uid_unique` (`uid`),
  KEY `user_coupons_user_status_idx` (`user_id`,`status`),
  KEY `user_coupons_coupon_status_idx` (`coupon_id`,`status`),
  CONSTRAINT `fk_stage2_user_coupons_user_id` FOREIGN KEY (`user_id`) REFERENCES `users` (`id`) ON DELETE RESTRICT,
  CONSTRAINT `fk_user_coupons_coupon_id` FOREIGN KEY (`coupon_id`) REFERENCES `coupons` (`id`) ON DELETE RESTRICT
) ENGINE=InnoDB AUTO_INCREMENT=101 DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci COMMENT='用户持券表，记录领取方式、持有使用回收状态与占用时间';
/*!40101 SET character_set_client = @saved_cs_client */;

DROP TABLE IF EXISTS `user_notifications`;
/*!40101 SET @saved_cs_client     = @@character_set_client */;
/*!50503 SET character_set_client = utf8mb4 */;
CREATE TABLE `user_notifications` (
  `id` bigint unsigned NOT NULL AUTO_INCREMENT,
  `user_id` bigint unsigned NOT NULL,
  `type` varchar(50) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci NOT NULL COMMENT '消息类型：order_paid/service_renew_reminder/service_expire_reminder 等',
  `title` varchar(191) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci NOT NULL,
  `content` text CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci,
  `link` varchar(255) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci DEFAULT NULL COMMENT '点击跳转的前端路由',
  `data` json DEFAULT NULL COMMENT '附加业务数据',
  `read_at` timestamp NULL DEFAULT NULL,
  `created_at` timestamp NULL DEFAULT NULL,
  `updated_at` timestamp NULL DEFAULT NULL,
  PRIMARY KEY (`id`),
  KEY `user_notifications_user_id_read_at_index` (`user_id`,`read_at`),
  KEY `user_notifications_user_id_created_at_index` (`user_id`,`created_at`),
  KEY `user_notifications_type_index` (`type`),
  CONSTRAINT `fk_stage2_user_notifications_user_id` FOREIGN KEY (`user_id`) REFERENCES `users` (`id`) ON DELETE CASCADE
) ENGINE=InnoDB AUTO_INCREMENT=574 DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci COMMENT='站内通知表，记录通知类型、标题正文、跳转链接与已读时间';
/*!40101 SET character_set_client = @saved_cs_client */;

DROP TABLE IF EXISTS `users`;
/*!40101 SET @saved_cs_client     = @@character_set_client */;
/*!50503 SET character_set_client = utf8mb4 */;
CREATE TABLE `users` (
  `id` bigint unsigned NOT NULL AUTO_INCREMENT,
  `email` varchar(100) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci DEFAULT NULL COMMENT '登录邮箱，全局唯一（软删时释放）',
  `password` varchar(255) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci NOT NULL COMMENT '登录密码哈希（框架 hashed 转换）',
  `nickname` varchar(50) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci NOT NULL DEFAULT '' COMMENT '显示昵称，空串=未设置',
  `phone` varchar(20) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci DEFAULT NULL COMMENT '手机号，全局唯一（软删时释放）',
  `company` varchar(100) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci NOT NULL DEFAULT '' COMMENT '公司名称，空串=未填写',
  `qq` varchar(30) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci NOT NULL DEFAULT '' COMMENT 'QQ 号，空串=未填写',
  `alipay_real_name` varchar(80) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci NOT NULL DEFAULT '' COMMENT '支付宝收款人姓名（退款打款用）',
  `alipay_account` varchar(254) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci DEFAULT NULL COMMENT '支付宝收款账号（退款打款用）',
  `referral_code` varchar(24) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci DEFAULT NULL COMMENT '推荐码，全局唯一（软删时释放）',
  `referrer_user_id` bigint unsigned DEFAULT NULL COMMENT '推荐人用户ID，空=无推荐关系',
  `member_level_id` bigint unsigned DEFAULT NULL COMMENT '会员等级ID，空=未分级',
  `customer_type` varchar(16) COLLATE utf8mb4_unicode_ci NOT NULL DEFAULT 'personal' COMMENT '商业分群：personal 个人 / enterprise 企业 / channel 渠道；不授予管理权限',
  `promotion_ambassador_id` bigint unsigned DEFAULT NULL COMMENT '推广大使档位，空=未指派',
  `total_sales_amount` decimal(12,2) NOT NULL DEFAULT '0.00' COMMENT '该用户累计消费金额，推荐业绩口径',
  `referred_at` timestamp NULL DEFAULT NULL COMMENT '推荐关系建立时间',
  `status` tinyint NOT NULL DEFAULT '1' COMMENT '0=禁用 1=正常',
  `login_email_alert` tinyint NOT NULL DEFAULT '1' COMMENT '登录邮件提醒 0关闭 1开启',
  `login_notify` tinyint(1) NOT NULL DEFAULT '1' COMMENT '账号登录提醒 0关闭 1开启',
  `login_location_alert` tinyint(1) NOT NULL DEFAULT '1' COMMENT '异地登录提醒 0关闭 1开启',
  `password_change_alert` tinyint(1) NOT NULL DEFAULT '1' COMMENT '密码变更提醒 0关闭 1开启',
  `phone_change_alert` tinyint(1) NOT NULL DEFAULT '1' COMMENT '手机号变更提醒 0关闭 1开启',
  `email_change_alert` tinyint(1) NOT NULL DEFAULT '1' COMMENT '邮箱变更提醒 0关闭 1开启',
  `marketing_alert` tinyint(1) NOT NULL DEFAULT '0' COMMENT '营销提醒接收 0关闭 1开启',
  `is_verified` tinyint NOT NULL DEFAULT '0' COMMENT '0=未认证 1=已认证',
  `real_name` varchar(50) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci NOT NULL DEFAULT '' COMMENT '真实姓名',
  `id_card` varchar(512) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci NOT NULL DEFAULT '' COMMENT '证件号，加密存储（LegacyEncrypted）',
  `verification_status` tinyint NOT NULL DEFAULT '0' COMMENT '0=未认证 1=认证中 2=已认证 3=认证失败',
  `verification_message` varchar(255) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci NOT NULL DEFAULT '' COMMENT '实名认证状态描述',
  `verification_certify_id` varchar(100) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci DEFAULT NULL COMMENT '实名认证平台 certify_id',
  `verified_at` timestamp NULL DEFAULT NULL COMMENT '实名认证通过时间',
  `last_login_ip` varchar(45) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci DEFAULT NULL COMMENT '最近一次登录IP',
  `last_login_at` timestamp NULL DEFAULT NULL COMMENT '最近一次登录时间',
  `admin_note` text CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci COMMENT '管理员备注，空串归一为 null',
  `created_at` timestamp NULL DEFAULT NULL,
  `updated_at` timestamp NULL DEFAULT NULL,
  `deleted_at` timestamp NULL DEFAULT NULL,
  PRIMARY KEY (`id`),
  UNIQUE KEY `users_phone_unique` (`phone`),
  UNIQUE KEY `users_email_unique` (`email`),
  UNIQUE KEY `users_referral_code_unique` (`referral_code`),
  KEY `users_status_id_idx` (`status`,`id`),
  KEY `users_verification_mix_idx` (`is_verified`,`verification_status`,`id`),
  KEY `users_verification_status_id_idx` (`verification_status`,`id`),
  KEY `users_created_at_idx` (`created_at`),
  KEY `users_verification_certify_id_idx` (`verification_certify_id`),
  KEY `users_member_level_id_index` (`member_level_id`),
  KEY `users_promotion_ambassador_id_index` (`promotion_ambassador_id`),
  KEY `users_referrer_referred_idx` (`referrer_user_id`,`referred_at`),
  KEY `users_deleted_at_idx` (`deleted_at`),
  KEY `users_customer_type_idx` (`customer_type`),
  CONSTRAINT `fk_stage2_users_member_level_id` FOREIGN KEY (`member_level_id`) REFERENCES `member_levels` (`id`) ON DELETE SET NULL,
  CONSTRAINT `fk_stage2_users_referrer_user_id` FOREIGN KEY (`referrer_user_id`) REFERENCES `users` (`id`) ON DELETE SET NULL,
  CONSTRAINT `users_promotion_ambassador_id_foreign` FOREIGN KEY (`promotion_ambassador_id`) REFERENCES `promotion_ambassadors` (`id`) ON DELETE SET NULL
) ENGINE=InnoDB AUTO_INCREMENT=517 DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci COMMENT='会员账号表，记录登录凭据、资料、等级、推荐关系与实名认证状态';
/*!40101 SET character_set_client = @saved_cs_client */;

DROP TABLE IF EXISTS `verification_challenges`;
/*!40101 SET @saved_cs_client     = @@character_set_client */;
/*!50503 SET character_set_client = utf8mb4 */;
CREATE TABLE `verification_challenges` (
  `id` bigint unsigned NOT NULL AUTO_INCREMENT,
  `challenge_id` char(32) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci NOT NULL COMMENT '挑战标识，随机 16 字节十六进制',
  `purpose` varchar(32) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci NOT NULL COMMENT '用途：register、login、password_reset',
  `method` varchar(16) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci NOT NULL COMMENT '发送方式：sms、email',
  `target_hash` varchar(64) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci NOT NULL COMMENT '目标账号的 HMAC-SHA256 摘要，不存明文',
  `binding_hash` varchar(64) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci NOT NULL COMMENT '会话绑定值的 HMAC-SHA256 摘要',
  `code_hash` varchar(64) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci NOT NULL COMMENT 'challenge_id 与验证码拼接后的 HMAC-SHA256 摘要',
  `status` varchar(16) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci NOT NULL DEFAULT 'pending' COMMENT 'pending、active、consumed、expired',
  `attempts` int unsigned NOT NULL DEFAULT '0' COMMENT '已校验次数',
  `expires_at` datetime NOT NULL COMMENT '过期时间',
  `created_at` datetime NOT NULL COMMENT '创建时间',
  PRIMARY KEY (`id`),
  UNIQUE KEY `verification_challenges_challenge_unique` (`challenge_id`),
  KEY `verification_challenges_status_expiry_idx` (`status`,`expires_at`)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci COMMENT='验证码挑战表，仅保存 HMAC 摘要不存明文';
/*!40101 SET character_set_client = @saved_cs_client */;

DROP TABLE IF EXISTS `verification_histories`;
/*!40101 SET @saved_cs_client     = @@character_set_client */;
/*!50503 SET character_set_client = utf8mb4 */;
CREATE TABLE `verification_histories` (
  `id` bigint unsigned NOT NULL AUTO_INCREMENT,
  `user_id` bigint unsigned NOT NULL,
  `real_name` varchar(50) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci NOT NULL DEFAULT '',
  `id_card` varchar(512) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci NOT NULL DEFAULT '',
  `verification_status` tinyint NOT NULL DEFAULT '1' COMMENT '1=认证中 2=已认证 3=认证失败',
  `verification_message` varchar(255) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci NOT NULL DEFAULT '',
  `verification_certify_id` varchar(100) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci DEFAULT NULL,
  `verification_biz_code` varchar(30) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci NOT NULL DEFAULT 'FACE',
  `verification_type` varchar(20) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci NOT NULL DEFAULT 'personal',
  `plugin_id` bigint unsigned DEFAULT NULL COMMENT '本次认证使用的实名认证插件ID快照',
  `plugin_key` varchar(120) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci DEFAULT NULL COMMENT '本次认证使用的实名认证插件标识快照',
  `plugin_name` varchar(120) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci DEFAULT NULL COMMENT '本次认证使用的实名认证插件名称快照，如 百度智能云人脸实名认证',
  `driver_key` varchar(120) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci DEFAULT NULL COMMENT '本次认证使用的驱动标识快照，渠道排障用',
  `submitted_at` timestamp NOT NULL DEFAULT CURRENT_TIMESTAMP,
  `completed_at` timestamp NULL DEFAULT NULL,
  `created_at` timestamp NULL DEFAULT NULL,
  `updated_at` timestamp NULL DEFAULT NULL,
  PRIMARY KEY (`id`),
  KEY `verification_histories_user_id_submitted_at_index` (`user_id`,`submitted_at`),
  KEY `verification_histories_verification_certify_id_index` (`verification_certify_id`),
  KEY `verification_histories_user_id_id_idx` (`user_id`,`id`),
  KEY `verification_histories_plugin_submitted_idx` (`plugin_id`,`submitted_at`),
  CONSTRAINT `fk_stage2_verification_histories_user_id` FOREIGN KEY (`user_id`) REFERENCES `users` (`id`) ON DELETE RESTRICT
) ENGINE=InnoDB AUTO_INCREMENT=130 DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci COMMENT='实名认证历史表，记录每次提交的证件信息、认证状态与完成时间';
/*!40101 SET character_set_client = @saved_cs_client */;

INSERT INTO `migrations` (`id`, `migration`, `batch`) VALUES (1,'0001_01_01_000000_create_users_table',1);
INSERT INTO `migrations` (`id`, `migration`, `batch`) VALUES (2,'0001_01_01_000001_create_admin_tables',1);
INSERT INTO `migrations` (`id`, `migration`, `batch`) VALUES (3,'0001_01_01_000002_create_product_tables',1);
INSERT INTO `migrations` (`id`, `migration`, `batch`) VALUES (4,'0001_01_01_000003_create_order_tables',1);
INSERT INTO `migrations` (`id`, `migration`, `batch`) VALUES (5,'0001_01_01_000004_create_finance_tables',1);
INSERT INTO `migrations` (`id`, `migration`, `batch`) VALUES (6,'0001_01_01_000005_create_support_tables',1);
INSERT INTO `migrations` (`id`, `migration`, `batch`) VALUES (7,'0001_01_01_000006_create_suppliers_table',1);
INSERT INTO `migrations` (`id`, `migration`, `batch`) VALUES (8,'2026_03_11_135826_create_personal_access_tokens_table',1);
INSERT INTO `migrations` (`id`, `migration`, `batch`) VALUES (9,'2026_03_12_000001_add_verification_to_users_table',1);
INSERT INTO `migrations` (`id`, `migration`, `batch`) VALUES (10,'2026_03_12_000002_enhance_verification_fields_on_users_table',1);
INSERT INTO `migrations` (`id`, `migration`, `batch`) VALUES (11,'2026_03_12_000003_expand_encrypted_id_card_column',1);
INSERT INTO `migrations` (`id`, `migration`, `batch`) VALUES (12,'2026_03_12_000005_create_sms_logs_table',1);
INSERT INTO `migrations` (`id`, `migration`, `batch`) VALUES (13,'2026_03_12_000006_create_email_logs_table',1);
INSERT INTO `migrations` (`id`, `migration`, `batch`) VALUES (14,'2026_03_13_000007_create_verification_histories_table',1);
INSERT INTO `migrations` (`id`, `migration`, `batch`) VALUES (15,'2026_03_13_000008_add_interface_type_to_suppliers_table',1);
INSERT INTO `migrations` (`id`, `migration`, `batch`) VALUES (16,'2026_03_13_000009_add_zjmf_credentials_to_suppliers_table',1);
INSERT INTO `migrations` (`id`, `migration`, `batch`) VALUES (17,'2026_03_13_000010_enhance_product_catalog_tables',1);
INSERT INTO `migrations` (`id`, `migration`, `batch`) VALUES (18,'2026_03_13_000020_add_supplier_mapping_fields_to_products_table',1);
INSERT INTO `migrations` (`id`, `migration`, `batch`) VALUES (19,'2026_03_16_000021_add_product_type_to_product_groups_table',1);
INSERT INTO `migrations` (`id`, `migration`, `batch`) VALUES (20,'2026_03_18_000022_add_query_indexes_to_users_table',1);
INSERT INTO `migrations` (`id`, `migration`, `batch`) VALUES (21,'2026_03_18_000023_add_login_email_alert_to_users_table',1);
INSERT INTO `migrations` (`id`, `migration`, `batch`) VALUES (22,'2026_03_18_000024_enable_login_email_alert_by_default',1);
INSERT INTO `migrations` (`id`, `migration`, `batch`) VALUES (23,'2026_03_18_000025_add_performance_indexes_to_hot_tables',1);
INSERT INTO `migrations` (`id`, `migration`, `batch`) VALUES (24,'2026_03_19_000026_create_content_articles_table',1);
INSERT INTO `migrations` (`id`, `migration`, `batch`) VALUES (25,'2026_03_19_000027_create_content_categories_table',1);
INSERT INTO `migrations` (`id`, `migration`, `batch`) VALUES (26,'2026_03_19_000028_add_referral_fields_to_users_table',1);
INSERT INTO `migrations` (`id`, `migration`, `batch`) VALUES (27,'2026_03_19_000029_create_referral_rewards_table',1);
INSERT INTO `migrations` (`id`, `migration`, `batch`) VALUES (28,'2026_03_19_000030_create_member_levels_table',1);
INSERT INTO `migrations` (`id`, `migration`, `batch`) VALUES (29,'2026_03_19_000031_upgrade_referral_reward_workflow',1);
INSERT INTO `migrations` (`id`, `migration`, `batch`) VALUES (30,'2026_03_19_000032_create_referral_account_logs_table',1);
INSERT INTO `migrations` (`id`, `migration`, `batch`) VALUES (31,'2026_03_20_000033_add_alipay_qr_code_to_referral_withdrawals',1);
INSERT INTO `migrations` (`id`, `migration`, `batch`) VALUES (32,'2026_03_20_000033_add_company_qq_admin_note_to_users_table',1);
INSERT INTO `migrations` (`id`, `migration`, `batch`) VALUES (33,'2026_03_20_000034_add_alipay_account_fields_to_users_table',1);
INSERT INTO `migrations` (`id`, `migration`, `batch`) VALUES (34,'2026_03_23_223800_create_queue_tables',2);
INSERT INTO `migrations` (`id`, `migration`, `batch`) VALUES (35,'2026_03_24_000035_create_automation_logs_table',3);
INSERT INTO `migrations` (`id`, `migration`, `batch`) VALUES (36,'2026_03_27_000001_add_missing_performance_indexes',4);
INSERT INTO `migrations` (`id`, `migration`, `batch`) VALUES (37,'2026_03_28_000002_make_user_contacts_nullable_and_add_phone_index',4);
INSERT INTO `migrations` (`id`, `migration`, `batch`) VALUES (38,'2026_03_29_000003_add_purchase_requires_to_products_table',4);
INSERT INTO `migrations` (`id`, `migration`, `batch`) VALUES (39,'2026_03_31_000004_add_locked_pricing_to_services_table',5);
INSERT INTO `migrations` (`id`, `migration`, `batch`) VALUES (40,'2026_03_31_000005_refine_schema_naming',5);
INSERT INTO `migrations` (`id`, `migration`, `batch`) VALUES (41,'2026_03_31_000006_refine_product_relation_naming',6);
INSERT INTO `migrations` (`id`, `migration`, `batch`) VALUES (42,'2026_03_31_000007_refine_product_type_naming',7);
INSERT INTO `migrations` (`id`, `migration`, `batch`) VALUES (43,'2026_03_31_000008_refine_content_type_naming',8);
INSERT INTO `migrations` (`id`, `migration`, `batch`) VALUES (44,'2026_03_31_000009_refine_content_category_naming',9);
INSERT INTO `migrations` (`id`, `migration`, `batch`) VALUES (45,'2026_04_01_120000_add_email_to_admin_users_table',10);
INSERT INTO `migrations` (`id`, `migration`, `batch`) VALUES (46,'2026_04_01_130000_add_template_code_to_email_logs_table',10);
INSERT INTO `migrations` (`id`, `migration`, `batch`) VALUES (47,'2026_04_02_000001_drop_alipay_qr_code_columns',11);
INSERT INTO `migrations` (`id`, `migration`, `batch`) VALUES (48,'2026_04_03_190000_add_config_pricing_snapshot_to_orders_table',12);
INSERT INTO `migrations` (`id`, `migration`, `batch`) VALUES (49,'2026_04_11_000001_enable_coupon_feature_tables',13);
INSERT INTO `migrations` (`id`, `migration`, `batch`) VALUES (50,'2026_04_15_000001_drop_title_from_product_groups_table',14);
INSERT INTO `migrations` (`id`, `migration`, `batch`) VALUES (51,'2026_04_16_000001_add_order_id_to_payments_table',15);
INSERT INTO `migrations` (`id`, `migration`, `batch`) VALUES (52,'2026_04_17_000001_repair_database_analysis_indexes',16);
INSERT INTO `migrations` (`id`, `migration`, `batch`) VALUES (53,'2026_04_17_000002_repair_database_structure_drift',17);
INSERT INTO `migrations` (`id`, `migration`, `batch`) VALUES (54,'2026_04_17_000003_restore_account_transactions_table',18);
INSERT INTO `migrations` (`id`, `migration`, `batch`) VALUES (55,'2026_04_17_000004_relax_notification_log_origin_index',19);
INSERT INTO `migrations` (`id`, `migration`, `batch`) VALUES (56,'2026_04_18_000002_expand_id_card_column_length',20);
INSERT INTO `migrations` (`id`, `migration`, `batch`) VALUES (57,'2026_04_18_093001_add_seo_fields_to_content_articles',21);
INSERT INTO `migrations` (`id`, `migration`, `batch`) VALUES (58,'2026_04_18_093002_add_seo_fields_to_products',22);
INSERT INTO `migrations` (`id`, `migration`, `batch`) VALUES (59,'2026_04_18_120000_repair_users_email_index_and_cleanup_redundant_indexes',23);
INSERT INTO `migrations` (`id`, `migration`, `batch`) VALUES (60,'2026_04_19_180000_create_media_files_table',24);
INSERT INTO `migrations` (`id`, `migration`, `batch`) VALUES (61,'2026_04_20_161200_add_close_reason_to_tickets',25);
INSERT INTO `migrations` (`id`, `migration`, `batch`) VALUES (62,'2026_04_06_000001_optimize_financial_core_tables',26);
INSERT INTO `migrations` (`id`, `migration`, `batch`) VALUES (63,'2026_04_06_000002_remove_redundant_balance_columns_from_users',26);
INSERT INTO `migrations` (`id`, `migration`, `batch`) VALUES (64,'2026_04_06_000003_consolidate_user_domain_into_users',26);
INSERT INTO `migrations` (`id`, `migration`, `batch`) VALUES (65,'2026_04_06_000004_drop_redundant_user_domain_tables',26);
INSERT INTO `migrations` (`id`, `migration`, `batch`) VALUES (66,'2026_04_06_000005_drop_redundant_product_projection_tables',26);
INSERT INTO `migrations` (`id`, `migration`, `batch`) VALUES (67,'2026_04_06_000006_drop_redundant_service_projection_tables',26);
INSERT INTO `migrations` (`id`, `migration`, `batch`) VALUES (68,'2026_04_06_000007_drop_supplier_mapping_projection_table',26);
INSERT INTO `migrations` (`id`, `migration`, `batch`) VALUES (69,'2026_04_06_000008_add_supplier_product_fields_to_products',26);
INSERT INTO `migrations` (`id`, `migration`, `batch`) VALUES (70,'2026_04_06_000009_add_product_type_to_product_categories',26);
INSERT INTO `migrations` (`id`, `migration`, `batch`) VALUES (71,'2026_04_06_000010_drop_product_types_table',26);
INSERT INTO `migrations` (`id`, `migration`, `batch`) VALUES (72,'2026_04_06_000011_drop_product_groups_table',26);
INSERT INTO `migrations` (`id`, `migration`, `batch`) VALUES (73,'2026_04_06_000012_add_product_snapshots_to_orders_table',26);
INSERT INTO `migrations` (`id`, `migration`, `batch`) VALUES (74,'2026_04_06_000013_drop_order_projection_tables',26);
INSERT INTO `migrations` (`id`, `migration`, `batch`) VALUES (75,'2026_04_07_000014_drop_referral_account_logs_table',26);
INSERT INTO `migrations` (`id`, `migration`, `batch`) VALUES (76,'2026_04_07_133000_consolidate_content_and_coupon_domains',26);
INSERT INTO `migrations` (`id`, `migration`, `batch`) VALUES (77,'2026_04_07_181000_merge_user_withdraw_accounts_into_users',26);
INSERT INTO `migrations` (`id`, `migration`, `batch`) VALUES (78,'2026_04_07_190000_drop_server_configs_table',26);
INSERT INTO `migrations` (`id`, `migration`, `batch`) VALUES (79,'2026_04_07_210000_add_quantity_to_orders_and_invoice_items',26);
INSERT INTO `migrations` (`id`, `migration`, `batch`) VALUES (80,'2026_04_07_211000_enforce_users_phone_uniqueness',26);
INSERT INTO `migrations` (`id`, `migration`, `batch`) VALUES (81,'2026_04_18_000001_add_cover_image_to_content_articles',26);
INSERT INTO `migrations` (`id`, `migration`, `batch`) VALUES (82,'2026_04_21_000001_sync_user_accounts_cash_balance_from_users_balance',27);
INSERT INTO `migrations` (`id`, `migration`, `batch`) VALUES (83,'2026_04_22_000001_add_order_fields_to_invoices_table',28);
INSERT INTO `migrations` (`id`, `migration`, `batch`) VALUES (84,'2026_04_22_000001_expand_notification_log_content_columns',28);
INSERT INTO `migrations` (`id`, `migration`, `batch`) VALUES (85,'2026_04_22_000002_migrate_services_to_invoice_drop_orders',29);
INSERT INTO `migrations` (`id`, `migration`, `batch`) VALUES (86,'2026_04_22_020000_drop_orders_and_order_id_columns',30);
INSERT INTO `migrations` (`id`, `migration`, `batch`) VALUES (87,'2026_04_23_000001_normalize_hosting_panel_provider_keys',31);
INSERT INTO `migrations` (`id`, `migration`, `batch`) VALUES (88,'2026_05_08_000001_seed_instance_spec_catalog_setting',31);
INSERT INTO `migrations` (`id`, `migration`, `batch`) VALUES (89,'2026_05_08_000002_seed_cpu_model_catalog_setting',31);
INSERT INTO `migrations` (`id`, `migration`, `batch`) VALUES (90,'2026_05_10_000001_add_product_spec_snapshots_and_cleanup_product_names',32);
INSERT INTO `migrations` (`id`, `migration`, `batch`) VALUES (91,'2026_05_10_000002_drop_legacy_product_name_columns',33);
INSERT INTO `migrations` (`id`, `migration`, `batch`) VALUES (92,'2026_05_12_000001_add_remark_to_products',34);
INSERT INTO `migrations` (`id`, `migration`, `batch`) VALUES (93,'2026_05_15_210000_normalize_core_relation_columns',35);
INSERT INTO `migrations` (`id`, `migration`, `batch`) VALUES (94,'2026_05_15_210100_enforce_database_engineering_foreign_keys',35);
INSERT INTO `migrations` (`id`, `migration`, `batch`) VALUES (95,'2026_06_07_000001_create_gateway_logs_table',36);
INSERT INTO `migrations` (`id`, `migration`, `batch`) VALUES (96,'2026_06_07_000002_create_activity_logs_table',36);
INSERT INTO `migrations` (`id`, `migration`, `batch`) VALUES (97,'2026_06_07_000003_create_schedule_run_logs_table',36);
INSERT INTO `migrations` (`id`, `migration`, `batch`) VALUES (98,'2026_05_17_000001_add_client_notification_preferences_to_users_table',37);
INSERT INTO `migrations` (`id`, `migration`, `batch`) VALUES (99,'2026_05_27_120000_add_recall_and_quote_to_ticket_replies',37);
INSERT INTO `migrations` (`id`, `migration`, `batch`) VALUES (100,'2026_06_02_120000_remove_default_from_suppliers_interface_type',37);
INSERT INTO `migrations` (`id`, `migration`, `batch`) VALUES (101,'2026_06_08_000001_add_refund_projection_to_invoices_table',37);
INSERT INTO `migrations` (`id`, `migration`, `batch`) VALUES (102,'2026_06_08_000004_remove_seo_fields_from_products_and_content_articles',37);
INSERT INTO `migrations` (`id`, `migration`, `batch`) VALUES (103,'2026_06_09_000001_add_custom_display_name_to_products',37);
INSERT INTO `migrations` (`id`, `migration`, `batch`) VALUES (104,'2026_06_11_000001_create_notice_reads_table',38);
INSERT INTO `migrations` (`id`, `migration`, `batch`) VALUES (105,'2026_06_11_000002_add_require_reread_at_to_content_articles',38);
INSERT INTO `migrations` (`id`, `migration`, `batch`) VALUES (106,'2026_06_11_000003_create_user_notifications_table',39);
INSERT INTO `migrations` (`id`, `migration`, `batch`) VALUES (107,'2026_06_15_150000_devin_safe_engineering_fixes',40);
INSERT INTO `migrations` (`id`, `migration`, `batch`) VALUES (108,'2026_06_16_000002_mark_orders_as_internal_projections',41);
INSERT INTO `migrations` (`id`, `migration`, `batch`) VALUES (109,'2026_06_15_000001_create_product_group_hierarchy_tables',42);
INSERT INTO `migrations` (`id`, `migration`, `batch`) VALUES (110,'2026_06_16_000003_add_core_foreign_keys_batch_two',43);
INSERT INTO `migrations` (`id`, `migration`, `batch`) VALUES (111,'2026_06_16_000004_drop_redundant_left_prefix_indexes',44);
INSERT INTO `migrations` (`id`, `migration`, `batch`) VALUES (112,'2026_06_16_000005_add_core_table_and_column_comments',45);
INSERT INTO `migrations` (`id`, `migration`, `batch`) VALUES (113,'2026_06_16_000006_normalize_database_default_charset',46);
INSERT INTO `migrations` (`id`, `migration`, `batch`) VALUES (115,'2026_06_19_123723_add_unique_index_to_referral_withdrawals_trace_id',47);
INSERT INTO `migrations` (`id`, `migration`, `batch`) VALUES (116,'2026_06_19_195114_add_performance_indexes_for_site_queries',47);
INSERT INTO `migrations` (`id`, `migration`, `batch`) VALUES (117,'2026_06_21_000001_add_invoices_user_status_created_idx',48);
INSERT INTO `migrations` (`id`, `migration`, `batch`) VALUES (119,'2026_06_23_200000_upgrade_user_coupons_for_redemption',49);
INSERT INTO `migrations` (`id`, `migration`, `batch`) VALUES (120,'2026_06_23_201000_add_coupon_foreign_keys',50);
INSERT INTO `migrations` (`id`, `migration`, `batch`) VALUES (121,'2026_06_30_000001_drop_ai_customer_service_tables_and_settings',51);
INSERT INTO `migrations` (`id`, `migration`, `batch`) VALUES (122,'2026_07_01_120000_create_integration_plugin_tables',51);
INSERT INTO `migrations` (`id`, `migration`, `batch`) VALUES (123,'2026_07_02_210000_add_provider_config_to_suppliers_table',52);
INSERT INTO `migrations` (`id`, `migration`, `batch`) VALUES (124,'2026_07_03_000001_normalize_order_type_addon_to_upgrade',52);
INSERT INTO `migrations` (`id`, `migration`, `batch`) VALUES (125,'2026_07_03_130000_create_plugin_binding_runtime_and_audit_tables',53);
INSERT INTO `migrations` (`id`, `migration`, `batch`) VALUES (126,'2026_07_03_140000_drop_legacy_payments_gateway_column',54);
INSERT INTO `migrations` (`id`, `migration`, `batch`) VALUES (127,'2026_07_03_120000_ensure_builtin_admin_roles',55);
INSERT INTO `migrations` (`id`, `migration`, `batch`) VALUES (128,'2026_07_04_150000_drop_legacy_upstream_binding_columns',55);
INSERT INTO `migrations` (`id`, `migration`, `batch`) VALUES (129,'2026_07_04_160000_clear_orphan_invoice_order_ids',56);
INSERT INTO `migrations` (`id`, `migration`, `batch`) VALUES (130,'2026_07_04_170000_add_soft_deletes_to_financial_tables',57);
INSERT INTO `migrations` (`id`, `migration`, `batch`) VALUES (131,'2026_07_04_180000_make_invoices_due_date_nullable',58);
INSERT INTO `migrations` (`id`, `migration`, `batch`) VALUES (132,'2026_07_04_190000_drop_balance_logs_table',59);
INSERT INTO `migrations` (`id`, `migration`, `batch`) VALUES (133,'2026_07_04_200000_fix_invoices_order_id_fk_on_delete',59);
INSERT INTO `migrations` (`id`, `migration`, `batch`) VALUES (134,'2026_07_04_210000_drop_duplicate_indexes',59);
INSERT INTO `migrations` (`id`, `migration`, `batch`) VALUES (135,'2026_07_04_220000_enforce_referral_withdrawal_trace_id',59);
INSERT INTO `migrations` (`id`, `migration`, `batch`) VALUES (136,'2026_07_04_230000_drop_users_legacy_balance_columns',60);
INSERT INTO `migrations` (`id`, `migration`, `batch`) VALUES (137,'2026_07_04_240000_enforce_users_email_phone_not_null',60);
INSERT INTO `migrations` (`id`, `migration`, `batch`) VALUES (138,'2026_07_04_250000_drop_servers_table',60);
INSERT INTO `migrations` (`id`, `migration`, `batch`) VALUES (139,'2026_07_04_260000_drop_product_groups_legacy_table',61);
INSERT INTO `migrations` (`id`, `migration`, `batch`) VALUES (140,'2026_07_06_120000_create_notification_templates_table',62);
INSERT INTO `migrations` (`id`, `migration`, `batch`) VALUES (141,'2026_07_06_123000_expand_notification_templates_code_length',63);
INSERT INTO `migrations` (`id`, `migration`, `batch`) VALUES (142,'2026_07_06_124000_seed_notification_templates_defaults',64);
INSERT INTO `migrations` (`id`, `migration`, `batch`) VALUES (143,'2026_07_06_125000_convert_sms_template_variables_to_single_braces',65);
INSERT INTO `migrations` (`id`, `migration`, `batch`) VALUES (144,'2026_07_05_120000_create_schedule_ticks_table',66);
INSERT INTO `migrations` (`id`, `migration`, `batch`) VALUES (145,'2026_07_05_120001_create_schedule_task_runs_table',66);
INSERT INTO `migrations` (`id`, `migration`, `batch`) VALUES (146,'2026_07_06_130000_renumber_sms_notification_template_codes',66);
INSERT INTO `migrations` (`id`, `migration`, `batch`) VALUES (147,'2026_07_07_000001_add_product_type_to_first_product_groups',67);
INSERT INTO `migrations` (`id`, `migration`, `batch`) VALUES (148,'2026_07_07_000002_backfill_fixed_product_type_values',68);
INSERT INTO `migrations` (`id`, `migration`, `batch`) VALUES (149,'2026_07_07_090000_update_email_notification_templates_html',69);
INSERT INTO `migrations` (`id`, `migration`, `batch`) VALUES (150,'2026_07_07_100000_replace_email_notification_templates_with_legacy_catalog',69);
INSERT INTO `migrations` (`id`, `migration`, `batch`) VALUES (151,'2026_07_08_003000_refine_email_notification_template_visuals',70);
INSERT INTO `migrations` (`id`, `migration`, `batch`) VALUES (152,'2026_07_08_004000_remove_email_template_visual_cards',71);
INSERT INTO `migrations` (`id`, `migration`, `batch`) VALUES (153,'2026_07_08_020000_add_stage_two_foreign_keys',72);
INSERT INTO `migrations` (`id`, `migration`, `batch`) VALUES (154,'2026_07_08_030000_create_message_logs_and_drop_legacy_logs',73);
INSERT INTO `migrations` (`id`, `migration`, `batch`) VALUES (155,'2026_07_08_040000_rebuild_product_groups_as_self_referencing_tree',74);
INSERT INTO `migrations` (`id`, `migration`, `batch`) VALUES (156,'2026_07_08_050000_add_product_groups_table_comment',75);
INSERT INTO `migrations` (`id`, `migration`, `batch`) VALUES (157,'2026_07_11_000001_create_agent_applications_table',76);
INSERT INTO `migrations` (`id`, `migration`, `batch`) VALUES (158,'2026_07_11_000002_add_api_key_to_agent_applications',76);
INSERT INTO `migrations` (`id`, `migration`, `batch`) VALUES (159,'2026_07_15_022500_make_users_identity_columns_nullable',77);
INSERT INTO `migrations` (`id`, `migration`, `batch`) VALUES (160,'2026_07_15_041000_repair_first_product_groups_compatibility_view',78);
INSERT INTO `migrations` (`id`, `migration`, `batch`) VALUES (161,'2026_07_15_042000_normalize_imported_product_group_tree',79);
INSERT INTO `migrations` (`id`, `migration`, `batch`) VALUES (162,'2026_07_16_000001_rebuild_product_groups_as_separate_tables',79);
INSERT INTO `migrations` (`id`, `migration`, `batch`) VALUES (163,'2026_07_17_000001_drop_redundant_product_status_indexes',80);
INSERT INTO `migrations` (`id`, `migration`, `batch`) VALUES (164,'2026_07_17_000002_rename_zjmf_finance_plugin_identity',81);
INSERT INTO `migrations` (`id`, `migration`, `batch`) VALUES (165,'2026_07_17_000003_replace_remaining_legacy_identifiers_with_zjmf',82);
INSERT INTO `migrations` (`id`, `migration`, `batch`) VALUES (166,'2026_07_17_000004_replace_legacy_case_variants_with_zjmf',83);
INSERT INTO `migrations` (`id`, `migration`, `batch`) VALUES (167,'2026_07_17_000005_allow_uninstalling_plugins_with_payment_history',84);
INSERT INTO `migrations` (`id`, `migration`, `batch`) VALUES (168,'2026_07_17_233547_update_product_type_to_business_values',85);
INSERT INTO `migrations` (`id`, `migration`, `batch`) VALUES (169,'2026_07_18_190000_create_finance_document_records',86);
INSERT INTO `migrations` (`id`, `migration`, `batch`) VALUES (170,'2026_07_18_191000_add_currency_to_finance_documents',87);
INSERT INTO `migrations` (`id`, `migration`, `batch`) VALUES (171,'2026_07_18_230906_add_service_snapshot_to_orders_table',88);
INSERT INTO `migrations` (`id`, `migration`, `batch`) VALUES (172,'2026_07_15_001918_create_personal_access_tokens_table',89);
INSERT INTO `migrations` (`id`, `migration`, `batch`) VALUES (173,'2026_07_20_002550_replace_id_card_encrypted_with_plaintext',90);
INSERT INTO `migrations` (`id`, `migration`, `batch`) VALUES (174,'2026_07_21_000001_add_active_lookup_index_to_schedule_task_runs_table',91);
INSERT INTO `migrations` (`id`, `migration`, `batch`) VALUES (175,'2026_07_21_000002_drop_legacy_product_group_mapping_columns',92);
INSERT INTO `migrations` (`id`, `migration`, `batch`) VALUES (176,'2026_07_24_000001_add_soft_deletes_to_services_table',93);
INSERT INTO `migrations` (`id`, `migration`, `batch`) VALUES (177,'2026_07_27_000001_add_console_template_to_products_table',94);
INSERT INTO `migrations` (`id`, `migration`, `batch`) VALUES (178,'2026_08_10_000001_add_retry_lineage_to_schedule_task_runs_table',95);
INSERT INTO `migrations` (`id`, `migration`, `batch`) VALUES (179,'2026_08_01_000001_default_services_auto_renew_to_disabled',96);
INSERT INTO `migrations` (`id`, `migration`, `batch`) VALUES (180,'2026_08_12_000001_change_schedule_task_runs_tick_foreign_to_null_on_delete',96);
INSERT INTO `migrations` (`id`, `migration`, `batch`) VALUES (181,'2026_08_13_000001_add_payment_voucher_to_referral_withdrawals_table',97);
INSERT INTO `migrations` (`id`, `migration`, `batch`) VALUES (182,'2026_08_13_000002_add_manifest_hash_to_integration_plugins_table',98);
INSERT INTO `migrations` (`id`, `migration`, `batch`) VALUES (183,'2026_08_13_000003_add_index_to_schedule_ticks_triggered_at',99);
INSERT INTO `migrations` (`id`, `migration`, `batch`) VALUES (184,'2026_08_13_234137_cleanup_redundant_database_indexes',99);
INSERT INTO `migrations` (`id`, `migration`, `batch`) VALUES (185,'2026_08_13_234138_add_source_composite_index_to_account_transactions',99);
INSERT INTO `migrations` (`id`, `migration`, `batch`) VALUES (186,'2026_08_13_234138_backfill_status_enum_comments',99);
INSERT INTO `migrations` (`id`, `migration`, `batch`) VALUES (187,'2026_08_14_000001_drop_product_groups_compatibility_table',100);
INSERT INTO `migrations` (`id`, `migration`, `batch`) VALUES (188,'2026_08_19_000002_add_log_query_indexes',101);
INSERT INTO `migrations` (`id`, `migration`, `batch`) VALUES (189,'2026_08_22_000001_add_activity_log_event_columns',101);
INSERT INTO `migrations` (`id`, `migration`, `batch`) VALUES (190,'2026_08_23_000001_update_refunds_status_comment',102);
INSERT INTO `migrations` (`id`, `migration`, `batch`) VALUES (196,'2026_08_23_000001_create_archive_items_table',104);
INSERT INTO `migrations` (`id`, `migration`, `batch`) VALUES (197,'2026_08_24_000001_add_detail_key_to_gateway_logs_table',105);
INSERT INTO `migrations` (`id`, `migration`, `batch`) VALUES (198,'2026_08_23_000001_sync_email_templates_to_latest_defaults',106);
INSERT INTO `migrations` (`id`, `migration`, `batch`) VALUES (199,'2026_08_26_000001_add_excerpt_to_content_articles_table',107);
INSERT INTO `migrations` (`id`, `migration`, `batch`) VALUES (200,'2026_08_27_000001_create_marketing_product_groups_table',107);
INSERT INTO `migrations` (`id`, `migration`, `batch`) VALUES (201,'2026_08_27_000002_create_marketing_product_group_items_table',107);
INSERT INTO `migrations` (`id`, `migration`, `batch`) VALUES (202,'2026_08_27_000003_create_member_level_group_discounts_table',107);
INSERT INTO `migrations` (`id`, `migration`, `batch`) VALUES (203,'2026_08_27_000004_add_member_level_source_to_users_table',107);
INSERT INTO `migrations` (`id`, `migration`, `batch`) VALUES (204,'2026_08_27_000005_add_member_discount_columns_to_invoices_and_orders_table',107);
INSERT INTO `migrations` (`id`, `migration`, `batch`) VALUES (205,'2026_08_27_000006_remove_member_level_auto_assignment_fields',107);
INSERT INTO `migrations` (`id`, `migration`, `batch`) VALUES (206,'2026_08_27_000007_remove_member_level_sort_order_field',107);
INSERT INTO `migrations` (`id`, `migration`, `batch`) VALUES (207,'2026_08_27_000008_create_promotion_ambassadors_table',107);
INSERT INTO `migrations` (`id`, `migration`, `batch`) VALUES (208,'2026_08_27_000009_add_promotion_ambassador_id_to_users_table',107);
INSERT INTO `migrations` (`id`, `migration`, `batch`) VALUES (209,'2026_08_27_000010_remove_reward_rate_from_member_levels_table',107);
INSERT INTO `migrations` (`id`, `migration`, `batch`) VALUES (210,'2026_08_27_000011_add_renewal_reward_rate_to_promotion_ambassadors_table',107);
INSERT INTO `migrations` (`id`, `migration`, `batch`) VALUES (211,'2026_08_28_000001_add_unique_index_to_referral_rewards_invoice_id',107);
INSERT INTO `migrations` (`id`, `migration`, `batch`) VALUES (212,'2026_08_28_100000_update_orders_status_comment_external_states',108);
INSERT INTO `migrations` (`id`, `migration`, `batch`) VALUES (213,'2026_08_29_100000_normalize_order_status_to_four_states',108);
INSERT INTO `migrations` (`id`, `migration`, `batch`) VALUES (214,'2026_08_29_110000_normalize_invoice_payment_status_to_four_states',108);
INSERT INTO `migrations` (`id`, `migration`, `batch`) VALUES (215,'2026_08_30_000001_add_created_at_index_to_invoices_table',109);
INSERT INTO `migrations` (`id`, `migration`, `batch`) VALUES (216,'2026_08_31_000001_fix_auto_renew_ledger_source_mismatch',109);
INSERT INTO `migrations` (`id`, `migration`, `batch`) VALUES (217,'2026_10_02_000001_make_referral_rewards_order_id_nullable',110);
INSERT INTO `migrations` (`id`, `migration`, `batch`) VALUES (218,'2026_10_05_000001_normalize_renew_order_amount_to_payable',110);
INSERT INTO `migrations` (`id`, `migration`, `batch`) VALUES (219,'2026_10_07_000001_replay_invoice_items_with_member_discount',110);
INSERT INTO `migrations` (`id`, `migration`, `batch`) VALUES (220,'2026_10_07_000002_normalize_new_purchase_invoice_type',110);
INSERT INTO `migrations` (`id`, `migration`, `batch`) VALUES (221,'2026_10_10_000001_drop_residual_product_groups_table',110);
INSERT INTO `migrations` (`id`, `migration`, `batch`) VALUES (222,'2026_10_10_000002_drop_prefix_redundant_indexes',110);
INSERT INTO `migrations` (`id`, `migration`, `batch`) VALUES (223,'2026_10_10_000003_add_marketing_domain_foreign_keys',110);
INSERT INTO `migrations` (`id`, `migration`, `batch`) VALUES (224,'2026_10_10_000004_normalize_invoice_item_type',110);
INSERT INTO `migrations` (`id`, `migration`, `batch`) VALUES (225,'2026_10_10_000005_fix_log_status_column_defaults',110);
INSERT INTO `migrations` (`id`, `migration`, `batch`) VALUES (226,'2026_10_11_000001_add_refund_projection_to_orders_table',110);
INSERT INTO `migrations` (`id`, `migration`, `batch`) VALUES (227,'2026_10_11_000002_sync_email_template_100004_changed_at',110);
INSERT INTO `migrations` (`id`, `migration`, `batch`) VALUES (228,'2026_10_11_000003_sync_email_templates_100023_100024_variables',110);
INSERT INTO `migrations` (`id`, `migration`, `batch`) VALUES (229,'2026_10_11_110001_create_sms_provider_templates_table',110);
INSERT INTO `migrations` (`id`, `migration`, `batch`) VALUES (230,'2026_10_11_120000_normalize_service_status_to_five_states',110);
INSERT INTO `migrations` (`id`, `migration`, `batch`) VALUES (231,'2026_10_11_120001_make_sms_provider_template_id_nullable',110);
INSERT INTO `migrations` (`id`, `migration`, `batch`) VALUES (232,'2026_10_11_130001_add_renew_coupon_binding_to_services_table',110);
INSERT INTO `migrations` (`id`, `migration`, `batch`) VALUES (233,'2026_10_11_140001_add_targeting_and_stacking_to_coupons',110);
INSERT INTO `migrations` (`id`, `migration`, `batch`) VALUES (234,'2026_10_20_000001_create_admin_login_logs_table',110);
INSERT INTO `migrations` (`id`, `migration`, `batch`) VALUES (235,'2026_10_20_000002_add_legacy_activity_log_id_to_admin_login_logs_table',110);
INSERT INTO `migrations` (`id`, `migration`, `batch`) VALUES (236,'2026_10_20_000003_add_message_delivery_attempts',110);
INSERT INTO `migrations` (`id`, `migration`, `batch`) VALUES (237,'2026_10_20_000004_create_finance_accounts_table',110);
INSERT INTO `migrations` (`id`, `migration`, `batch`) VALUES (238,'2026_10_20_000005_create_finance_ledger_entries_table',110);
INSERT INTO `migrations` (`id`, `migration`, `batch`) VALUES (239,'2026_10_20_000006_create_finance_funding_lots_table',110);
INSERT INTO `migrations` (`id`, `migration`, `batch`) VALUES (240,'2026_10_20_000007_create_finance_consumptions_table',110);
INSERT INTO `migrations` (`id`, `migration`, `batch`) VALUES (241,'2026_10_20_000008_create_finance_refunds_table',110);
INSERT INTO `migrations` (`id`, `migration`, `batch`) VALUES (242,'2026_10_20_000009_create_finance_refund_allocations_table',110);
INSERT INTO `migrations` (`id`, `migration`, `batch`) VALUES (243,'2026_10_20_000010_create_finance_operations_table',110);
INSERT INTO `migrations` (`id`, `migration`, `batch`) VALUES (244,'2026_10_20_000011_create_finance_migration_runs_table',110);
INSERT INTO `migrations` (`id`, `migration`, `batch`) VALUES (245,'2026_10_20_000012_create_finance_cutover_inbox_table',110);
INSERT INTO `migrations` (`id`, `migration`, `batch`) VALUES (246,'2026_10_20_000014_create_finance_reconciliation_diffs_table',111);
INSERT INTO `migrations` (`id`, `migration`, `batch`) VALUES (247,'2026_10_20_000013_repoint_recharge_record_foreign_keys',112);
INSERT INTO `migrations` (`id`, `migration`, `batch`) VALUES (248,'2026_10_21_000015_drop_user_accounts_cash_balance_column',112);
INSERT INTO `migrations` (`id`, `migration`, `batch`) VALUES (249,'2026_10_21_000016_archive_legacy_finance_tables',112);
INSERT INTO `migrations` (`id`, `migration`, `batch`) VALUES (250,'2026_10_21_000017_add_fulfillment_columns_to_invoices_table',112);
INSERT INTO `migrations` (`id`, `migration`, `batch`) VALUES (251,'2026_10_21_000018_add_missing_scan_indexes',112);
INSERT INTO `migrations` (`id`, `migration`, `batch`) VALUES (252,'2026_10_21_000019_widen_users_alipay_account',112);
INSERT INTO `migrations` (`id`, `migration`, `batch`) VALUES (253,'2026_10_21_000020_add_message_delivery_attempts_foreign_key',112);
INSERT INTO `migrations` (`id`, `migration`, `batch`) VALUES (254,'2026_10_21_000021_add_activity_log_generated_columns',112);
INSERT INTO `migrations` (`id`, `migration`, `batch`) VALUES (255,'2026_10_21_000022_add_soft_deletes_to_coupons',112);
INSERT INTO `migrations` (`id`, `migration`, `batch`) VALUES (256,'2026_10_21_000023_drop_agent_applications_table',112);
INSERT INTO `migrations` (`id`, `migration`, `batch`) VALUES (257,'2026_10_21_000024_create_system_upgrade_ledger',112);
INSERT INTO `migrations` (`id`, `migration`, `batch`) VALUES (258,'2026_10_21_000025_add_system_upgrade_table_comments',112);
INSERT INTO `migrations` (`id`, `migration`, `batch`) VALUES (259,'2026_10_21_000026_add_mfa_columns_to_admin_users',112);
INSERT INTO `migrations` (`id`, `migration`, `batch`) VALUES (260,'2026_10_21_000027_add_provision_lease_to_services',112);
INSERT INTO `migrations` (`id`, `migration`, `batch`) VALUES (261,'2026_10_21_000028_delete_legacy_automation_cleanup_settings',112);
INSERT INTO `migrations` (`id`, `migration`, `batch`) VALUES (262,'2026_10_25_000029_create_service_tracking_records_table',112);
INSERT INTO `migrations` (`id`, `migration`, `batch`) VALUES (263,'2026_10_25_100000_drop_prefix_redundant_index_users',112);
INSERT INTO `migrations` (`id`, `migration`, `batch`) VALUES (264,'2026_10_25_110000_drop_legacy_operation_logs_table',112);
INSERT INTO `migrations` (`id`, `migration`, `batch`) VALUES (265,'2026_10_25_110100_remove_soft_deletes_from_trade_tables',112);
INSERT INTO `migrations` (`id`, `migration`, `batch`) VALUES (266,'2026_10_25_110200_drop_finance_cutover_scaffolding',112);
INSERT INTO `migrations` (`id`, `migration`, `batch`) VALUES (267,'2026_10_25_110300_drop_backfill_trace_columns',112);
INSERT INTO `migrations` (`id`, `migration`, `batch`) VALUES (268,'2026_10_25_120000_add_missing_table_comments',112);
INSERT INTO `migrations` (`id`, `migration`, `batch`) VALUES (269,'2026_10_25_120100_converge_same_domain_column_types',112);
INSERT INTO `migrations` (`id`, `migration`, `batch`) VALUES (270,'2026_10_26_100000_add_plugin_snapshot_columns',112);
INSERT INTO `migrations` (`id`, `migration`, `batch`) VALUES (271,'2026_10_27_100000_add_deleted_at_index_to_soft_delete_tables',112);
INSERT INTO `migrations` (`id`, `migration`, `batch`) VALUES (272,'2026_10_28_000001_move_alipay_settings_to_plugin_config',112);
INSERT INTO `migrations` (`id`, `migration`, `batch`) VALUES (273,'2026_10_28_000002_add_core_column_comments',112);
INSERT INTO `migrations` (`id`, `migration`, `batch`) VALUES (274,'2026_10_31_000001_add_email_template_100030_service_transferred',112);
INSERT INTO `migrations` (`id`, `migration`, `batch`) VALUES (275,'2026_10_31_000002_add_service_transfer_scan_indexes',112);
INSERT INTO `migrations` (`id`, `migration`, `batch`) VALUES (276,'2026_11_01_000001_add_storage_columns_to_media_files',112);
INSERT INTO `migrations` (`id`, `migration`, `batch`) VALUES (277,'2026_11_03_000001_create_message_runtime_tables',112);
INSERT INTO `migrations` (`id`, `migration`, `batch`) VALUES (278,'2026_11_03_000002_add_scene_code_to_notification_templates',112);
INSERT INTO `migrations` (`id`, `migration`, `batch`) VALUES (279,'2026_11_04_000001_backfill_sms_templates_for_all_email_scenes',112);
INSERT INTO `migrations` (`id`, `migration`, `batch`) VALUES (280,'2026_11_04_000002_complete_email_sms_parity',112);
INSERT INTO `migrations` (`id`, `migration`, `batch`) VALUES (281,'2026_11_04_000003_fix_account_bound_sms_template_mismatch',112);
INSERT INTO `migrations` (`id`, `migration`, `batch`) VALUES (282,'2026_11_04_000004_add_service_expired_scene',112);
INSERT INTO `migrations` (`id`, `migration`, `batch`) VALUES (283,'2026_11_04_000005_rekey_account_bound_email_template',112);
INSERT INTO `migrations` (`id`, `migration`, `batch`) VALUES (284,'2026_11_04_000006_dedupe_account_bound_sms',112);
INSERT INTO `migrations` (`id`, `migration`, `batch`) VALUES (285,'2026_11_04_000007_unify_email_sms_template_codes',112);
INSERT INTO `migrations` (`id`, `migration`, `batch`) VALUES (286,'2026_11_04_000009_backfill_missing_config_channels',112);
INSERT INTO `migrations` (`id`, `migration`, `batch`) VALUES (287,'2026_11_04_000010_backfill_channels_from_templates',112);
INSERT INTO `migrations` (`id`, `migration`, `batch`) VALUES (288,'2026_11_04_000011_create_message_channel_templates',112);
INSERT INTO `migrations` (`id`, `migration`, `batch`) VALUES (289,'2026_11_04_000012_create_ticket_inbox_templates',112);
INSERT INTO `migrations` (`id`, `migration`, `batch`) VALUES (290,'2026_11_04_000013_enable_inbox_channel',112);
INSERT INTO `migrations` (`id`, `migration`, `batch`) VALUES (291,'2026_11_04_000014_add_inbox_templates_for_remaining_scenes',112);
INSERT INTO `migrations` (`id`, `migration`, `batch`) VALUES (292,'2026_11_04_000015_add_email_sms_for_ticket_inbox_scenes',112);
INSERT INTO `migrations` (`id`, `migration`, `batch`) VALUES (293,'2026_11_04_000016_fix_scene_channel_gaps',112);
INSERT INTO `migrations` (`id`, `migration`, `batch`) VALUES (294,'2026_11_04_000017_seed_message_configurations',112);
INSERT INTO `migrations` (`id`, `migration`, `batch`) VALUES (295,'2026_11_04_000018_fix_auto_renew_inbox_template',112);
INSERT INTO `migrations` (`id`, `migration`, `batch`) VALUES (296,'2026_11_04_000019_add_unique_index_to_message_logs_delivery_key',112);
INSERT INTO `migrations` (`id`, `migration`, `batch`) VALUES (297,'2026_11_04_000020_reset_multitier_reminder_config_body',112);
INSERT INTO `migrations` (`id`, `migration`, `batch`) VALUES (298,'2026_11_05_000001_backfill_verified_user_nickname_from_real_name',112);
INSERT INTO `migrations` (`id`, `migration`, `batch`) VALUES (299,'2026_11_07_000001_remove_email_sms_channels_for_four_scenes',113);
INSERT INTO `migrations` (`id`, `migration`, `batch`) VALUES (300,'2026_11_08_000001_seed_missing_sms_notification_templates',113);
INSERT INTO `migrations` (`id`, `migration`, `batch`) VALUES (301,'2026_11_08_000002_backfill_missing_config_channels',113);
INSERT INTO `migrations` (`id`, `migration`, `batch`) VALUES (302,'2026_11_08_000003_seed_missing_email_notification_templates',113);
INSERT INTO `migrations` (`id`, `migration`, `batch`) VALUES (303,'2026_11_08_000004_backfill_scene_template_links',113);
INSERT INTO `migrations` (`id`, `migration`, `batch`) VALUES (304,'2026_11_09_000001_normalize_ledger_account_type',113);
INSERT INTO `migrations` (`id`, `migration`, `batch`) VALUES (305,'2026_11_10_000001_add_payments_trade_no_index',113);
INSERT INTO `migrations` (`id`, `migration`, `batch`) VALUES (306,'2026_11_10_000002_restore_security_notice_sms_templates',114);
INSERT INTO `migrations` (`id`, `migration`, `batch`) VALUES (307,'2026_11_10_000003_remove_admin_sms_channels',114);
INSERT INTO `migrations` (`id`, `migration`, `batch`) VALUES (308,'2026_11_10_000004_delete_admin_sms_templates',114);
INSERT INTO `migrations` (`id`, `migration`, `batch`) VALUES (309,'2026_11_11_000001_create_api_keys_table',115);
INSERT INTO `migrations` (`id`, `migration`, `batch`) VALUES (310,'2026_11_11_000002_create_api_call_logs_table',115);
INSERT INTO `migrations` (`id`, `migration`, `batch`) VALUES (311,'2026_11_11_000003_remove_instance_spec_note_from_catalog',116);
INSERT INTO `migrations` (`id`, `migration`, `batch`) VALUES (312,'2026_11_12_000001_create_sms_service_tables',117);
INSERT INTO `migrations` (`id`, `migration`, `batch`) VALUES (313,'2026_11_14_000001_create_product_experience_registry_tables',118);
INSERT INTO `migrations` (`id`, `migration`, `batch`) VALUES (314,'2026_11_14_000002_create_release_and_provision_plan_tables',118);
INSERT INTO `migrations` (`id`, `migration`, `batch`) VALUES (315,'2026_11_14_000003_add_customer_type_and_menu_profiles',118);
INSERT INTO `migrations` (`id`, `migration`, `batch`) VALUES (316,'2026_11_14_000004_seed_product_types_and_templates',119);
INSERT INTO `migrations` (`id`, `migration`, `batch`) VALUES (317,'2026_11_14_000005_add_name_and_active_release_to_products',119);
INSERT INTO `migrations` (`id`, `migration`, `batch`) VALUES (318,'2026_11_14_000006_add_unique_invoice_id_to_sms_resource_packs',120);
INSERT INTO `migrations` (`id`, `migration`, `batch`) VALUES (319,'2026_11_14_000007_decouple_sms_skus_from_products',121);
INSERT INTO `migrations` (`id`, `migration`, `batch`) VALUES (320,'2026_11_14_000008_make_sms_sku_product_id_nullable',122);
INSERT INTO `migrations` (`id`, `migration`, `batch`) VALUES (321,'2026_11_14_000009_drop_product_id_from_sms_package_skus',123);
INSERT INTO `migrations` (`id`, `migration`, `batch`) VALUES (322,'2026_11_14_000010_reclassify_sms_invoices_as_new_purchase',124);
INSERT INTO `migrations` (`id`, `migration`, `batch`) VALUES (323,'2026_11_15_000001_add_channel_and_sign_type_to_sms_signatures',125);
INSERT INTO `migrations` (`id`, `migration`, `batch`) VALUES (324,'2026_11_15_000002_add_provider_review_to_sms_signatures',126);
INSERT INTO `migrations` (`id`, `migration`, `batch`) VALUES (325,'2026_11_15_000003_create_sms_templates_table',127);
INSERT INTO `migrations` (`id`, `migration`, `batch`) VALUES (326,'2026_11_15_000004_drop_code_from_sms_templates',128);
INSERT INTO `migrations` (`id`, `migration`, `batch`) VALUES (327,'2026_11_15_000005_set_sms_templates_id_start',129);
INSERT INTO `migrations` (`id`, `migration`, `batch`) VALUES (328,'2026_11_15_000006_seed_platform_sms_templates',130);
INSERT INTO `migrations` (`id`, `migration`, `batch`) VALUES (330,'2026_11_15_000007_make_prefix_redundant_indexes_invisible',131);
INSERT INTO `migrations` (`id`, `migration`, `batch`) VALUES (331,'2026_11_15_000008_add_comments_to_retired_tables',132);
INSERT INTO `migrations` (`id`, `migration`, `batch`) VALUES (332,'2026_11_15_000009_drop_retired_tables',133);

/*!40111 SET SQL_NOTES=@OLD_SQL_NOTES */;
/*!40101 SET SQL_MODE=@OLD_SQL_MODE */;
/*!40014 SET FOREIGN_KEY_CHECKS=@OLD_FOREIGN_KEY_CHECKS */;
/*!40014 SET UNIQUE_CHECKS=@OLD_UNIQUE_CHECKS */;
/*!40103 SET TIME_ZONE=@OLD_TIME_ZONE */;
