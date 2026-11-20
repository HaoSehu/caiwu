-- 回滚 content 域（按依赖倒序：article 依赖 category 外键，先删 article）
-- 注意：生产环境不自动执行 down；仅在测试/演练环境使用

DROP TABLE IF EXISTS content_articles;
DROP TABLE IF EXISTS content_categories;
DROP TABLE IF EXISTS content_media_files;
