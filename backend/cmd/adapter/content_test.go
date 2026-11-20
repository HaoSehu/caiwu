package adapter

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/go-sql-driver/mysql"

	"caiwu/reconstruction/db/gen"
	"caiwu/reconstruction/internal/content"
)

// ─────────────────────────────────────────────────────────────
// 构造与 fail-closed
// ─────────────────────────────────────────────────────────────

// TestContentReposRejectNilDB 三个构造函数都必须拒绝 nil DB。
func TestContentReposRejectNilDB(t *testing.T) {
	if _, err := NewContentArticleRepo(nil); err == nil {
		t.Fatal("nil DB 应拒绝构造文章适配器")
	}
	if _, err := NewContentCategoryRepo(nil); err == nil {
		t.Fatal("nil DB 应拒绝构造分类适配器")
	}
	if _, err := NewContentMediaRepo(nil); err == nil {
		t.Fatal("nil DB 应拒绝构造媒体适配器")
	}
}

// TestContentReposZeroValueReturnsError 零值适配器必须报错而不是 panic。
//
// panic 在 HTTP handler 里会变成 500，把「忘了注入」伪装成「服务端 bug」。
func TestContentReposZeroValueReturnsError(t *testing.T) {
	ctx := context.Background()
	article := &ContentArticleRepo{}
	category := &ContentCategoryRepo{}
	media := &ContentMediaRepo{}

	if err := article.Insert(ctx, &content.Article{}); !errors.Is(err, errContentAdapterNotReady) {
		t.Fatalf("文章 Insert 应返回未初始化错误，实际 %v", err)
	}
	if _, err := article.GetByID(ctx, 1); !errors.Is(err, errContentAdapterNotReady) {
		t.Fatalf("文章 GetByID 应返回未初始化错误，实际 %v", err)
	}
	if _, err := article.ListPublic(ctx, content.TypeNotice, nil, time.Now(), 10, 0); !errors.Is(err, errContentAdapterNotReady) {
		t.Fatalf("文章 ListPublic 应返回未初始化错误，实际 %v", err)
	}
	if _, err := article.CountPublic(ctx, content.TypeNotice, nil, time.Now()); !errors.Is(err, errContentAdapterNotReady) {
		t.Fatalf("文章 CountPublic 应返回未初始化错误，实际 %v", err)
	}
	if err := article.UpdateStatus(ctx, 1, content.ArticleDraft, content.ArticlePublished, nil, nil, 1); !errors.Is(err, errContentAdapterNotReady) {
		t.Fatalf("文章 UpdateStatus 应返回未初始化错误，实际 %v", err)
	}
	if _, err := category.ListAll(ctx); !errors.Is(err, errContentAdapterNotReady) {
		t.Fatalf("分类 ListAll 应返回未初始化错误，实际 %v", err)
	}
	if _, err := category.GetByID(ctx, 1); !errors.Is(err, errContentAdapterNotReady) {
		t.Fatalf("分类 GetByID 应返回未初始化错误，实际 %v", err)
	}
	if err := media.Insert(ctx, &content.MediaFile{}); !errors.Is(err, errContentAdapterNotReady) {
		t.Fatalf("媒体 Insert 应返回未初始化错误，实际 %v", err)
	}
	if _, err := media.GetByID(ctx, 1); !errors.Is(err, errContentAdapterNotReady) {
		t.Fatalf("媒体 GetByID 应返回未初始化错误，实际 %v", err)
	}
	if _, err := media.List(ctx, "", 10, 0); !errors.Is(err, errContentAdapterNotReady) {
		t.Fatalf("媒体 List 应返回未初始化错误，实际 %v", err)
	}
	if _, err := media.Count(ctx, ""); !errors.Is(err, errContentAdapterNotReady) {
		t.Fatalf("媒体 Count 应返回未初始化错误，实际 %v", err)
	}
	if _, err := media.FindByDigest(ctx, "abc"); !errors.Is(err, errContentAdapterNotReady) {
		t.Fatalf("媒体 FindByDigest 应返回未初始化错误，实际 %v", err)
	}
}

// TestInsertRejectsNilModel 传 nil 模型必须报错。
func TestInsertRejectsNilModel(t *testing.T) {
	if err := (&ContentArticleRepo{contentStore{db: &sql.DB{}, q: &dbgen.Queries{}}}).Insert(context.Background(), nil); err == nil {
		t.Fatal("nil 文章应报错")
	}
	if err := (&ContentMediaRepo{contentStore{db: &sql.DB{}, q: &dbgen.Queries{}}}).Insert(context.Background(), nil); err == nil {
		t.Fatal("nil 媒体应报错")
	}
}

// ─────────────────────────────────────────────────────────────
// 行 → 域模型
// ─────────────────────────────────────────────────────────────

// TestToArticleMapsAllColumns 字段搬运必须逐列到位，尤其是 nullable 列。
func TestToArticleMapsAllColumns(t *testing.T) {
	published := time.Date(2026, 4, 19, 10, 30, 0, 0, time.UTC)
	deleted := time.Date(2026, 5, 1, 0, 0, 0, 0, time.UTC)
	created := time.Date(2026, 4, 1, 8, 0, 0, 0, time.UTC)
	updated := time.Date(2026, 4, 2, 9, 0, 0, 0, time.UTC)

	row := &dbgen.ContentArticle{
		ID:              7,
		ContentType:     "notice",
		CategoryID:      sql.NullInt64{Int64: 3, Valid: true},
		Title:           "标题",
		Slug:            "a-title",
		Summary:         sql.NullString{String: "摘要", Valid: true},
		Excerpt:         sql.NullString{},
		Content:         "正文",
		CategoryName:    sql.NullString{String: "公告", Valid: true},
		Keywords:        sql.NullString{},
		CoverImage:      sql.NullString{String: "/uploads/a.jpg", Valid: true},
		Status:          2,
		IsPinned:        1,
		IsRecommended:   0,
		SortOrder:       5,
		ViewCount:       42,
		RequireRereadAt: sql.NullTime{Time: published, Valid: true},
		PublishAt:       sql.NullTime{Time: published, Valid: true},
		LastPublishedAt: sql.NullTime{},
		CreatedBy:       sql.NullInt64{Int64: 11, Valid: true},
		UpdatedBy:       sql.NullInt64{},
		Operator:        sql.NullString{String: "ops", Valid: true},
		Remark:          sql.NullString{},
		TraceID:         sql.NullString{String: "trace-1", Valid: true},
		CreatedAt:       created,
		UpdatedAt:       updated,
		DeletedAt:       sql.NullTime{Time: deleted, Valid: true},
	}

	got, err := toArticle(row)
	if err != nil {
		t.Fatalf("转换失败: %v", err)
	}
	if got.ID != 7 || got.Type != content.TypeNotice || got.Title != "标题" || got.Slug != "a-title" {
		t.Fatalf("基础列搬运错误: %+v", got)
	}
	if got.CategoryID == nil || *got.CategoryID != 3 {
		t.Fatalf("category_id 应搬运为 3，实际 %v", got.CategoryID)
	}
	if got.Summary == nil || *got.Summary != "摘要" {
		t.Fatalf("summary 搬运错误: %v", got.Summary)
	}
	if got.Excerpt != nil || got.Keywords != nil || got.Remark != nil {
		t.Fatal("NULL 列必须保持 nil，不得伪造成空串")
	}
	if got.Status != content.ArticleOffline {
		t.Fatalf("status=2 应映射为 offline，实际 %q", got.Status)
	}
	if !got.IsPinned || got.IsRecommended {
		t.Fatal("布尔标记搬运错误")
	}
	if got.PublishAt == nil || !got.PublishAt.Equal(published) {
		t.Fatalf("publish_at 搬运错误: %v", got.PublishAt)
	}
	if got.LastPublishedAt != nil {
		t.Fatal("NULL last_published_at 必须保持 nil")
	}
	if got.CreatedBy == nil || *got.CreatedBy != 11 || got.UpdatedBy != nil {
		t.Fatal("审计字段搬运错误")
	}
	if !got.CreatedAt.Equal(created) || !got.UpdatedAt.Equal(updated) {
		t.Fatal("时间列必须原样搬运（DATETIME(3) → time.Time，不做时区换算）")
	}
	if got.DeletedAt == nil || !got.DeletedAt.Equal(deleted) {
		t.Fatalf("deleted_at 搬运错误: %v", got.DeletedAt)
	}
	if !got.Deleted() {
		t.Fatal("deleted_at 非空必须报告为已删")
	}
}

// TestToArticleRejectsInvalidEnums 非法类型/状态必须报错而不是猜默认值。
func TestToArticleRejectsInvalidEnums(t *testing.T) {
	badType := &dbgen.ContentArticle{ID: 1, ContentType: "banner", Status: 1}
	if _, err := toArticle(badType); err == nil {
		t.Fatal("非法 content_type 应报错")
	}
	badStatus := &dbgen.ContentArticle{ID: 1, ContentType: "notice", Status: 3}
	if _, err := toArticle(badStatus); err == nil {
		t.Fatal("非法 status 应报错")
	}
	if _, err := toArticle(nil); err == nil {
		t.Fatal("nil 行应报错")
	}
}

// TestToCategoryMapsColumnsAndRejectsInvalidStatus 分类行搬运与非法状态。
func TestToCategoryMapsColumnsAndRejectsInvalidStatus(t *testing.T) {
	row := &dbgen.ContentCategory{
		ID:          2,
		ContentType: "help",
		Name:        "帮助",
		Slug:        "help-center",
		Description: sql.NullString{String: "说明", Valid: true},
		Status:      0,
		SortOrder:   9,
		CreatedBy:   sql.NullInt64{Int64: 1, Valid: true},
		UpdatedBy:   sql.NullInt64{},
		CreatedAt:   time.Unix(1, 0).UTC(),
		UpdatedAt:   time.Unix(2, 0).UTC(),
	}
	got, err := toCategory(row)
	if err != nil {
		t.Fatalf("转换失败: %v", err)
	}
	if got.Type != content.TypeHelp || got.Status != content.CategoryDisabled {
		t.Fatalf("枚举搬运错误: %+v", got)
	}
	// 当前 schema 无 parent_id 列：适配器必须传 nil，树组装由域服务负责。
	if got.ParentID != nil {
		t.Fatalf("parent_id 应为 nil（当前迁移无该列），实际 %v", *got.ParentID)
	}
	if got.Description == nil || *got.Description != "说明" {
		t.Fatal("description 搬运错误")
	}

	bad := &dbgen.ContentCategory{ID: 3, ContentType: "help", Status: 5}
	if _, err := toCategory(bad); err == nil {
		t.Fatal("非法分类状态应报错")
	}
}

// TestToMediaFileMapsColumns 媒体行搬运：size_bytes 原样搬运，不做换算。
func TestToMediaFileMapsColumns(t *testing.T) {
	row := &dbgen.ContentMediaFile{
		ID:         9,
		Filename:   "a.png",
		Path:       "/uploads/content/a.png",
		Url:        "/uploads/content/a.png",
		MimeType:   sql.NullString{String: "image/png", Valid: true},
		SizeBytes:  1024,
		Width:      sql.NullInt32{Int32: 640, Valid: true},
		Height:     sql.NullInt32{},
		GroupName:  "content",
		Disk:       "local",
		ObjectKey:  sql.NullString{},
		UploadedBy: 3,
	}
	got, err := toMediaFile(row)
	if err != nil {
		t.Fatalf("转换失败: %v", err)
	}
	if got.SizeBytes != 1024 {
		t.Fatalf("size_bytes 必须原样搬运（文件字节数，非金额），实际 %d", got.SizeBytes)
	}
	if got.Width == nil || *got.Width != 640 || got.Height != nil {
		t.Fatal("宽高搬运错误")
	}
	if got.Group != content.MediaGroupContent || got.Disk != content.MediaDiskLocal {
		t.Fatalf("分组/磁盘搬运错误: %+v", got)
	}
	if got.ObjectKey != nil {
		t.Fatal("NULL object_key 必须保持 nil")
	}
}

// TestToMediaFileRejectsSizeOverflow BIGINT UNSIGNED 超出 int64 必须报错而不是回绕。
func TestToMediaFileRejectsSizeOverflow(t *testing.T) {
	row := &dbgen.ContentMediaFile{ID: 1, SizeBytes: 1 << 63}
	if _, err := toMediaFile(row); err == nil {
		t.Fatal("超出 int64 的 size_bytes 应报错")
	}
}

// TestNullUint64RejectsNegative 无符号列出现负数说明数据被绕过约束改写。
func TestNullUint64RejectsNegative(t *testing.T) {
	if _, err := nullUint64(sql.NullInt64{Int64: -1, Valid: true}); err == nil {
		t.Fatal("负值应报错")
	}
	got, err := nullUint64(sql.NullInt64{})
	if err != nil || got != nil {
		t.Fatal("NULL 应转为 nil")
	}
}

// ─────────────────────────────────────────────────────────────
// slug 冲突与状态 CAS
// ─────────────────────────────────────────────────────────────

// TestIsDuplicateKey 只有 MySQL 1062 才算 slug 冲突。
func TestIsDuplicateKey(t *testing.T) {
	if !isDuplicateKey(&mysql.MySQLError{Number: 1062}) {
		t.Fatal("1062 应识别为唯一键冲突")
	}
	if isDuplicateKey(&mysql.MySQLError{Number: 1452}) {
		t.Fatal("1452（外键）不应识别为唯一键冲突")
	}
	if isDuplicateKey(errors.New("boom")) {
		t.Fatal("普通错误不应识别为唯一键冲突")
	}
	if isDuplicateKey(nil) {
		t.Fatal("nil 不应识别为唯一键冲突")
	}
}

// TestUpdateStatusSQLIsCAS 状态更新必须是带前置状态的单条 CAS。
func TestUpdateStatusSQLIsCAS(t *testing.T) {
	query := updateArticleStatusSQL
	if !strings.Contains(query, "WHERE id = ?") || !strings.Contains(query, "AND status = ?") {
		t.Fatal("UpdateStatus 必须以 id + 前置状态做 CAS")
	}
	if !strings.Contains(query, "deleted_at IS NULL") {
		t.Fatal("已软删文章不允许改状态，SQL 必须带 deleted_at IS NULL")
	}
	for _, col := range []string{"publish_at = ?", "last_published_at = ?", "updated_by = ?"} {
		if !strings.Contains(query, col) {
			t.Fatalf("CAS 必须一并写回 %q（接口要求两个发布时刻与操作人）", col)
		}
	}
	if n := strings.Count(query, "status = ?"); n != 2 {
		t.Fatalf("status 应出现两次（SET 新值 + WHERE 前置值），实际 %d", n)
	}
}

// TestInsertArticleSQLShape 列数与占位符数必须一致（防两处漂移）。
func TestInsertArticleSQLShape(t *testing.T) {
	if got := strings.Count(insertArticleSQL, "?"); got != 23 {
		t.Fatalf("INSERT 占位符应为 23 个，实际 %d", got)
	}
	columns := columnCount(articleSelectColumns)
	if columns != 26 {
		t.Fatalf("文章列表列数应为 26，实际 %d（scanArticleListRow 必须同步）", columns)
	}
	if got := strings.Count(mediaSelectColumns, ",") + 1; got != 14 {
		t.Fatalf("媒体列数应为 14，实际 %d（scanMediaRow 必须同步）", got)
	}
}

// TestPublicListAndCountSharePredicate **核心契约**：列表与计数的 WHERE 必须逐字一致。
//
// 不一致会让「共 N 篇」与「本页内容」自相矛盾（分页出现空末页）。
// 定时发布条件（publish_at IS NULL OR publish_at <= ?）也必须在两侧同时存在。
func TestPublicListAndCountSharePredicate(t *testing.T) {
	pairs := []struct {
		name  string
		list  string
		count string
	}{
		{"全部分类", listPublicArticlesSQL, countPublicArticlesSQL},
		{"按分类", listPublicArticlesByCategorySQL, countPublicArticlesByCategorySQL},
	}
	for _, p := range pairs {
		whereList := extractWhere(p.list, true)
		whereCount := extractWhere(p.count, false)
		if whereList == "" || whereCount == "" {
			t.Fatalf("%s: 未能提取 WHERE 片段", p.name)
		}
		if whereList != whereCount {
			t.Fatalf("%s: 列表与计数的过滤条件不一致\n列表: %q\n计数: %q", p.name, whereList, whereCount)
		}
		for _, fragment := range []string{"status = 1", "deleted_at IS NULL", "publish_at IS NULL OR publish_at <="} {
			if !strings.Contains(whereList, fragment) {
				t.Fatalf("%s: 过滤条件缺少 %q", p.name, fragment)
			}
		}
	}
	if !strings.Contains(listPublicArticlesByCategorySQL, "category_id = ?") {
		t.Fatal("按分类列表必须过滤 category_id")
	}
	if !strings.Contains(listPublicArticlesSQL, "is_pinned DESC, sort_order ASC, publish_at DESC, id DESC") {
		t.Fatal("公开列表排序必须是 is_pinned DESC, sort_order ASC, publish_at DESC, id DESC")
	}
}

// TestMediaListSQLShape 媒体列表的排序与分组过滤口径。
func TestMediaListSQLShape(t *testing.T) {
	for _, query := range []string{listMediaFilesSQL, listMediaFilesByGroupSQL} {
		if !strings.Contains(query, "ORDER BY created_at DESC, id DESC") {
			t.Fatal("媒体列表必须按 created_at DESC, id DESC 排序（ID 兜底防分页重行）")
		}
	}
	if strings.Contains(listMediaFilesSQL, "group_name = ?") {
		t.Fatal("不过滤分组的 SQL 不得带 group_name 条件")
	}
	if !strings.Contains(countMediaFilesSQL, "COUNT(*)") || strings.Contains(countMediaFilesSQL, "WHERE") {
		t.Fatal("不过滤分组的计数不得带 WHERE（必须与 List 一致）")
	}
	if !strings.Contains(countMediaFilesByGroupSQL, "group_name = ?") {
		t.Fatal("按分组计数必须过滤 group_name（必须与 List 一致）")
	}
	if !strings.Contains(listMediaFilesByGroupSQL, "group_name = ?") {
		t.Fatal("按分组列表必须过滤 group_name")
	}
}

// TestMediaDigestMatches 两种公开指纹形式都必须能命中。
func TestMediaDigestMatches(t *testing.T) {
	file := &content.MediaFile{
		Disk:     content.MediaDiskLocal,
		Path:     "/uploads/content/a.png",
		URL:      "/uploads/content/a.png",
		Filename: "a.png",
	}
	if !mediaDigestMatches(file, file.Digest()) {
		t.Fatal("Base64URL 指纹应命中")
	}
	if !mediaDigestMatches(file, file.HexDigest()) {
		t.Fatal("十六进制指纹应命中")
	}
	if !mediaDigestMatches(file, strings.ToUpper(file.HexDigest())) {
		t.Fatal("十六进制比较应大小写不敏感")
	}
	if mediaDigestMatches(file, "not-the-digest") {
		t.Fatal("不同指纹不应命中")
	}
	if mediaDigestMatches(nil, "x") || mediaDigestMatches(file, "") {
		t.Fatal("nil 文件或空指纹必须返回 false")
	}
	other := &content.MediaFile{Disk: content.MediaDiskLocal, Path: "/uploads/content/b.png", URL: "/uploads/content/b.png", Filename: "b.png"}
	if mediaDigestMatches(other, file.Digest()) {
		t.Fatal("不同文件不应共用指纹")
	}
}

// ─────────────────────────────────────────────────────────────
// 测试工具
// ─────────────────────────────────────────────────────────────

// columnCount 数出以逗号分隔的列名个数。
func columnCount(columns string) int {
	if strings.TrimSpace(columns) == "" {
		return 0
	}
	return strings.Count(columns, ",") + 1
}

// extractWhere 取出 WHERE 子句（到 ORDER BY 之前），并归一空白便于比对。
// stripOrderBy 为 false 时取到结尾。
func extractWhere(query string, stripOrderBy bool) string {
	idx := strings.Index(query, "WHERE ")
	if idx < 0 {
		return ""
	}
	body := query[idx+len("WHERE "):]
	if stripOrderBy {
		if end := strings.Index(body, "ORDER BY"); end >= 0 {
			body = body[:end]
		}
	}
	return strings.Join(strings.Fields(body), " ")
}
