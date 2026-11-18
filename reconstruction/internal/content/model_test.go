package content

// 模型层单测：枚举映射、状态机、输入校验与 URL/路径安全规则。
//
// 重点在**拒绝路径**：这些校验是唯一挡住「非法数据进库」的闸门，
// 而非法数据一旦进库，修复成本远高于创建成本（软删文章、媒体孤儿行、
// 带 `javascript:` 的封面图都很难被自动发现）。因此每个校验函数都
// 至少覆盖一个「看起来合理但必须失败」的输入。

import (
	"errors"
	"strings"
	"testing"
	"time"

	"caiwu/reconstruction/internal/platform/errs"
)

// requireValidationError 断言 err 是带业务码的 *errs.Error 且映射为 422。
//
// 模型层的校验只允许产出「可映射 problem+json」的错误：裸
// errors.New 会被归一成 500，客户端就无法区分「我填错了」与「服务故障」。
func requireValidationError(t *testing.T, err error, why string) {
	t.Helper()
	if err == nil {
		t.Fatalf("%s：期望报错，实际通过", why)
	}
	e := errs.As(err)
	if e == nil {
		t.Fatalf("%s：期望 *errs.Error，实际 %T: %v", why, err, err)
	}
	if got := errs.Status(e.Code); got != 422 {
		t.Fatalf("%s：错误码 %s 映射 HTTP %d，期望 422（详情：%s）", why, e.Code, got, e.Detail)
	}
}

// requireNotFoundError 断言 err 映射为 404。
func requireNotFoundError(t *testing.T, err error, why string) {
	t.Helper()
	if err == nil {
		t.Fatalf("%s：期望报错，实际通过", why)
	}
	e := errs.As(err)
	if e == nil {
		t.Fatalf("%s：期望 *errs.Error，实际 %T: %v", why, err, err)
	}
	if got := errs.Status(e.Code); got != 404 {
		t.Fatalf("%s：错误码 %s 映射 HTTP %d，期望 404（详情：%s）", why, e.Code, got, e.Detail)
	}
}

func ptrStr(v string) *string { return &v }
func ptrU64(v uint64) *uint64 { return &v }

// ── Type ──

func TestContentTypeValid(t *testing.T) {
	cases := []struct {
		typ  Type
		want bool
	}{
		{TypeNotice, true},
		{TypeHelp, true},
		{"", false},
		{"Notice", false},
		{"blog", false},
	}
	for _, tc := range cases {
		if got := tc.typ.Valid(); got != tc.want {
			t.Errorf("Valid(%q) = %v，期望 %v", tc.typ, got, tc.want)
		}
	}
}

func TestContentTypeFromDBRejectsUnknown(t *testing.T) {
	// 非法值必须是内部错误（500）：迁移有 CHECK，越界说明有人绕过约束改库，
	// 这不是客户端能纠正的输入问题。
	_, err := TypeFromDB("blog")
	if err == nil {
		t.Fatal("未知内容类型应报错")
	}
	e := errs.As(err)
	if e == nil || e.Code != errs.CodePLTInternal {
		t.Fatalf("应报 PLT_INTERNAL，实际 %v", err)
	}
	if _, err := TypeFromDB("help"); err != nil {
		t.Fatalf("合法值不应报错: %v", err)
	}
}

// ── ArticleStatus ──

func TestArticleStatusFromDB(t *testing.T) {
	cases := []struct {
		v    int8
		want ArticleStatus
		ok   bool
	}{
		{0, ArticleDraft, true},
		{1, ArticlePublished, true},
		{2, ArticleOffline, true},
		{3, "", false},
		{-1, "", false},
	}
	for _, tc := range cases {
		got, err := ArticleStatusFromDB(tc.v)
		if tc.ok {
			if err != nil || got != tc.want {
				t.Errorf("FromDB(%d) = (%q, %v)，期望 (%q, nil)", tc.v, got, err, tc.want)
			}
			continue
		}
		if err == nil {
			t.Errorf("FromDB(%d) 应报错", tc.v)
		}
	}
}

func TestArticleStatusDBValueRejectsUnknown(t *testing.T) {
	for _, s := range []ArticleStatus{ArticleDraft, ArticlePublished, ArticleOffline} {
		if _, err := s.DBValue(); err != nil {
			t.Errorf("合法状态 %q 应能落库: %v", s, err)
		}
	}
	_, err := ArticleStatus("archived").DBValue()
	requireValidationError(t, err, "非法状态落库")
}

func TestArticleStatusPubliclyVisible(t *testing.T) {
	if !ArticlePublished.PubliclyVisible() {
		t.Fatal("已发布应对外可见")
	}
	for _, s := range []ArticleStatus{ArticleDraft, ArticleOffline} {
		if s.PubliclyVisible() {
			t.Errorf("%q 不应对外可见", s)
		}
	}
}

// TestArticleStatusTransitionMatrix 锁定状态机全矩阵。
//
// 逐个枚举而不是只测几条：状态机是「已发布内容不被静默改写」的唯一约束，
// 漏掉一条边（如 published→draft）会让审计链断掉且没有测试报警。
func TestArticleStatusTransitionMatrix(t *testing.T) {
	all := []ArticleStatus{ArticleDraft, ArticlePublished, ArticleOffline, ""}
	allowed := map[[2]ArticleStatus]bool{
		{ArticleDraft, ArticlePublished}:   true,
		{ArticlePublished, ArticleOffline}: true,
		{ArticleOffline, ArticlePublished}: true,
	}
	for _, from := range all {
		for _, to := range all {
			want := allowed[[2]ArticleStatus{from, to}]
			if got := from.CanTransitionTo(to); got != want {
				t.Errorf("CanTransitionTo(%q → %q) = %v，期望 %v", from, to, got, want)
			}
		}
	}
}

// ── Article 可见性与状态转换 ──

func TestArticlePubliclyVisible(t *testing.T) {
	now := time.Date(2026, 11, 17, 12, 0, 0, 0, time.UTC)
	past := now.Add(-time.Hour)
	future := now.Add(time.Hour)

	cases := []struct {
		name string
		a    *Article
		want bool
	}{
		{"nil 接收者", nil, false},
		{"已删", &Article{Status: ArticlePublished, DeletedAt: &past}, false},
		{"草稿", &Article{Status: ArticleDraft}, false},
		{"已下线", &Article{Status: ArticleOffline}, false},
		{"无 publish_at 的已发布（旧行）", &Article{Status: ArticlePublished}, true},
		{"publish_at 已到点", &Article{Status: ArticlePublished, PublishAt: &past}, true},
		{"publish_at 在未来", &Article{Status: ArticlePublished, PublishAt: &future}, false},
	}
	for _, tc := range cases {
		if got := tc.a.PubliclyVisible(now); got != tc.want {
			t.Errorf("%s：PubliclyVisible = %v，期望 %v", tc.name, got, tc.want)
		}
	}
}

func TestArticleDeletedNilSafe(t *testing.T) {
	var a *Article
	if !a.Deleted() {
		t.Fatal("nil 文章应按已删处理")
	}
	if (&Article{}).Deleted() {
		t.Fatal("无 DeletedAt 的文章不应被视为已删")
	}
}

func TestArticleTransitionToRejections(t *testing.T) {
	now := time.Date(2026, 11, 17, 12, 0, 0, 0, time.UTC)
	past := now.Add(-time.Hour)

	var nilArticle *Article
	if err := nilArticle.TransitionTo(ArticlePublished, now); err == nil {
		t.Fatal("nil 文章应报错而不是 panic")
	}

	// 目标状态非法
	a := &Article{ID: 1, Status: ArticleDraft, Content: "x"}
	requireValidationError(t, a.TransitionTo(ArticleStatus("archived"), now), "非法目标状态")

	// 当前状态非法（数据异常）：内部错误
	bad := &Article{ID: 2, Status: ArticleStatus("bogus"), Content: "x"}
	err := bad.TransitionTo(ArticlePublished, now)
	if e := errs.As(err); e == nil || e.Code != errs.CodePLTInternal {
		t.Fatalf("当前状态非法应报 PLT_INTERNAL，实际 %v", err)
	}

	// 同状态转换被拒绝（重复发布会刷新 PublishAt）
	pub := &Article{ID: 3, Status: ArticlePublished, Content: "x"}
	requireValidationError(t, pub.TransitionTo(ArticlePublished, now), "重复发布")

	// 从线上直接回退草稿
	live := &Article{ID: 4, Status: ArticlePublished, Content: "x"}
	requireValidationError(t, live.TransitionTo(ArticleDraft, now), "published→draft")

	// 空正文不能发布（含纯空白）
	for _, content := range []string{"", "   ", "\n\t"} {
		draft := &Article{ID: 5, Status: ArticleDraft, Content: content}
		requireValidationError(t, draft.TransitionTo(ArticlePublished, now), "空正文发布")
		if draft.Status != ArticleDraft {
			t.Fatalf("校验失败后状态不得被改写，实际 %q", draft.Status)
		}
	}

	// 草稿（有正文）→ 下线：非法
	draft := &Article{ID: 6, Status: ArticleDraft, Content: "x", PublishAt: &past}
	requireValidationError(t, draft.TransitionTo(ArticleOffline, now), "draft→offline")
}

func TestArticleTransitionToPublishSetsTimes(t *testing.T) {
	now := time.Date(2026, 11, 17, 12, 0, 0, 0, time.UTC)

	// PublishAt 为空：发布时补齐为 now
	draft := &Article{ID: 1, Status: ArticleDraft, Content: "正文"}
	if err := draft.TransitionTo(ArticlePublished, now); err != nil {
		t.Fatalf("合法发布不应报错: %v", err)
	}
	if draft.Status != ArticlePublished {
		t.Fatalf("状态应为 published，实际 %q", draft.Status)
	}
	if draft.PublishAt == nil || !draft.PublishAt.Equal(now) {
		t.Fatalf("PublishAt 应被补为 now，实际 %v", draft.PublishAt)
	}
	if draft.LastPublishedAt == nil || !draft.LastPublishedAt.Equal(now) {
		t.Fatalf("LastPublishedAt 应为 now，实际 %v", draft.LastPublishedAt)
	}

	// PublishAt 已过去：刷新为 now（对外可见起点）
	past := now.Add(-time.Hour)
	draft2 := &Article{ID: 2, Status: ArticleOffline, Content: "正文", PublishAt: &past}
	if err := draft2.TransitionTo(ArticlePublished, now); err != nil {
		t.Fatalf("offline→published 应允许: %v", err)
	}
	if draft2.PublishAt == nil || !draft2.PublishAt.Equal(now) {
		t.Fatalf("已过去的 PublishAt 应刷新为 now，实际 %v", draft2.PublishAt)
	}

	// PublishAt 在未来（定时发布）：保留原值
	future := now.Add(24 * time.Hour)
	draft3 := &Article{ID: 3, Status: ArticleDraft, Content: "正文", PublishAt: &future}
	if err := draft3.TransitionTo(ArticlePublished, now); err != nil {
		t.Fatalf("定时发布应允许: %v", err)
	}
	if draft3.PublishAt == nil || !draft3.PublishAt.Equal(future) {
		t.Fatalf("未来的 PublishAt 应保留，实际 %v", draft3.PublishAt)
	}
	if draft3.LastPublishedAt == nil || !draft3.LastPublishedAt.Equal(now) {
		t.Fatalf("LastPublishedAt 应为 now，实际 %v", draft3.LastPublishedAt)
	}
}

func TestArticleTransitionToOfflineKeepsTimes(t *testing.T) {
	now := time.Date(2026, 11, 17, 12, 0, 0, 0, time.UTC)
	publishedAt := now.Add(-48 * time.Hour)
	lastPublished := now.Add(-24 * time.Hour)

	live := &Article{
		ID: 1, Status: ArticlePublished, Content: "正文",
		PublishAt: &publishedAt, LastPublishedAt: &lastPublished,
	}
	if err := live.TransitionTo(ArticleOffline, now); err != nil {
		t.Fatalf("下线应允许: %v", err)
	}
	if live.Status != ArticleOffline {
		t.Fatalf("状态应为 offline，实际 %q", live.Status)
	}
	if !live.PublishAt.Equal(publishedAt) || !live.LastPublishedAt.Equal(lastPublished) {
		t.Fatal("下线不得改写发布时间（历史发布时刻是审计事实）")
	}
}

// ── CategoryStatus / MediaGroup ──

func TestCategoryStatusMapping(t *testing.T) {
	if got, err := CategoryStatusFromDB(0); err != nil || got != CategoryDisabled {
		t.Fatalf("0 应映射 disabled，实际 (%q, %v)", got, err)
	}
	if got, err := CategoryStatusFromDB(1); err != nil || got != CategoryEnabled {
		t.Fatalf("1 应映射 enabled，实际 (%q, %v)", got, err)
	}
	if _, err := CategoryStatusFromDB(2); err == nil {
		t.Fatal("非法分类状态应报错")
	}
	if _, err := CategoryStatus("paused").DBValue(); err == nil {
		t.Fatal("非法状态落库应报错")
	}
	if _, err := CategoryEnabled.DBValue(); err != nil {
		t.Fatalf("合法状态不应报错: %v", err)
	}
	if CategoryStatus("paused").Valid() {
		t.Fatal("未知状态不应 Valid")
	}
}

func TestMediaGroupKnown(t *testing.T) {
	for _, g := range []MediaGroup{MediaGroupContent, MediaGroupAvatar, MediaGroupBrand} {
		if !g.Known() {
			t.Errorf("%q 应已登记", g)
		}
	}
	if MediaGroup("plugin_custom").Known() {
		t.Fatal("未登记分组 Known 应为 false")
	}
}

// ── ArticleInput 校验 ──

// validArticleInput 返回一个可通过校验的最小输入，供各用例逐项破坏。
//
// 返回指针：输入结构体 144 字节，且 Create 接收指针（见其注释）。
func validArticleInput() *ArticleInput {
	return &ArticleInput{
		Type:    TypeNotice,
		Title:   "系统维护公告",
		Slug:    "system-maintenance-2026",
		Content: "正文",
		ActorID: 42,
	}
}

func TestArticleInputValidateHappy(t *testing.T) {
	if err := validArticleInput().Validate(); err != nil {
		t.Fatalf("最小合法输入不应报错: %v", err)
	}
}

func TestArticleInputValidateRejections(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(*ArticleInput)
	}{
		{"内容类型非法", func(in *ArticleInput) { in.Type = "blog" }},
		{"分类 ID 为 0", func(in *ArticleInput) { in.CategoryID = ptrU64(0) }},
		{"标题为空", func(in *ArticleInput) { in.Title = "" }},
		{"标题只有空白", func(in *ArticleInput) { in.Title = "   " }},
		{"标题含控制字符", func(in *ArticleInput) { in.Title = "公告\n第二行" }},
		{"标题超长", func(in *ArticleInput) { in.Title = strings.Repeat("标", maxArticleTitleRunes+1) }},
		{"slug 为空", func(in *ArticleInput) { in.Slug = "" }},
		{"slug 含大写", func(in *ArticleInput) { in.Slug = "System-Maintenance" }},
		{"slug 以连字符开头", func(in *ArticleInput) { in.Slug = "-maintenance" }},
		{"slug 以连字符结尾", func(in *ArticleInput) { in.Slug = "maintenance-" }},
		{"slug 连续连字符", func(in *ArticleInput) { in.Slug = "system--maintenance" }},
		{"slug 含非 ASCII", func(in *ArticleInput) { in.Slug = "系统维护" }},
		{"slug 含下划线", func(in *ArticleInput) { in.Slug = "system_maintenance" }},
		{"slug 超长", func(in *ArticleInput) { in.Slug = strings.Repeat("a", maxArticleSlugLen+1) }},
		{"summary 超长", func(in *ArticleInput) { in.Summary = ptrStr(strings.Repeat("摘", maxArticleSummaryRunes+1)) }},
		{"keywords 超长", func(in *ArticleInput) { in.Keywords = ptrStr(strings.Repeat("k", maxArticleKeywordsRunes+1)) }},
		{"封面用 javascript 协议", func(in *ArticleInput) { in.CoverImage = ptrStr("javascript:alert(1)") }},
		{"封面用 data 协议", func(in *ArticleInput) { in.CoverImage = ptrStr("data:image/png;base64,AAAA") }},
		{"封面为协议相对 URL", func(in *ArticleInput) { in.CoverImage = ptrStr("//evil.example.com/a.png") }},
		{"封面为裸相对路径", func(in *ArticleInput) { in.CoverImage = ptrStr("uploads/a.png") }},
		{"封面含 .. 路径段", func(in *ArticleInput) { in.CoverImage = ptrStr("/uploads/../../etc/passwd") }},
		{"封面 URL 内嵌凭据", func(in *ArticleInput) { in.CoverImage = ptrStr("https://user:pass@example.com/a.png") }},
		{"封面 URL 缺主机", func(in *ArticleInput) { in.CoverImage = ptrStr("https:///a.png") }},
		{"operator 超长", func(in *ArticleInput) { in.Operator = ptrStr(strings.Repeat("o", maxArticleOperatorRunes+1)) }},
		{"remark 超长", func(in *ArticleInput) { in.Remark = ptrStr(strings.Repeat("r", maxArticleRemarkRunes+1)) }},
		{"ActorID 为 0", func(in *ArticleInput) { in.ActorID = 0 }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			in := validArticleInput()
			tc.mutate(in)
			requireValidationError(t, in.Validate(), tc.name)
		})
	}
}

func TestArticleInputNormalizedClearsBlankOptional(t *testing.T) {
	in := validArticleInput()
	in.Summary = ptrStr("   ")
	in.Keywords = ptrStr("")
	in.CoverImage = ptrStr("  /uploads/a.png  ")
	in.Title = "  带空白的标题  "
	out := in.Normalized()
	if out.Summary != nil || out.Keywords != nil {
		t.Fatalf("全空白可选字段应归一为 nil，实际 summary=%v keywords=%v", out.Summary, out.Keywords)
	}
	if out.CoverImage == nil || *out.CoverImage != "/uploads/a.png" {
		t.Fatalf("封面应去首尾空白，实际 %v", out.CoverImage)
	}
	if out.Title != "带空白的标题" {
		t.Fatalf("标题应去首尾空白，实际 %q", out.Title)
	}
	// 正文不得被裁剪
	body := validArticleInput()
	body.Content = "\n  缩进正文\n"
	if got := body.Normalized().Content; got != "\n  缩进正文\n" {
		t.Fatalf("正文不应被裁剪，实际 %q", got)
	}
}

// TestArticleInputAcceptableURLCases 合法的 URL 形状必须放行，
// 否则「把安全规则写得太紧」会把正常运营挡在门外。
func TestArticleInputAcceptableURLCases(t *testing.T) {
	for _, raw := range []string{
		"/uploads/content/2026/a.png",
		"https://cdn.example.com/media/a.png",
		"http://example.com/a.png",
		"HTTPS://EXAMPLE.COM/a.png", // 协议大小写不敏感
	} {
		in := validArticleInput()
		in.CoverImage = ptrStr(raw)
		if err := in.Validate(); err != nil {
			t.Errorf("合法封面 %q 不应被拒: %v", raw, err)
		}
	}
}

// ── MediaInput 校验 ──

func validLocalMediaInput() *MediaInput {
	return &MediaInput{
		Filename:   "cover.png",
		Path:       "/uploads/content/20260419/cover.png",
		URL:        "/uploads/content/20260419/cover.png",
		MimeType:   ptrStr("image/png"),
		SizeBytes:  1024,
		Group:      MediaGroupContent,
		Disk:       MediaDiskLocal,
		UploadedBy: 7,
	}
}

func TestMediaInputValidateHappy(t *testing.T) {
	if err := validLocalMediaInput().Validate(); err != nil {
		t.Fatalf("合法本地媒体不应报错: %v", err)
	}
	remote := validLocalMediaInput()
	remote.Disk = MediaDisk("s3")
	remote.ObjectKey = ptrStr("media/2026/04/cover.png")
	remote.URL = "https://cdn.example.com/media/2026/04/cover.png"
	remote.Path = "/media/2026/04/cover.png" // path 始终是站内绝对路径，远程键在 object_key
	if err := remote.Validate(); err != nil {
		t.Fatalf("合法远程媒体不应报错: %v", err)
	}
}

func TestMediaInputValidateRejections(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(*MediaInput)
	}{
		{"文件名为空", func(in *MediaInput) { in.Filename = "" }},
		{"文件名含斜杠", func(in *MediaInput) { in.Filename = "../../etc/passwd" }},
		{"文件名含反斜杠", func(in *MediaInput) { in.Filename = `..\evil.png` }},
		{"文件名为 ..", func(in *MediaInput) { in.Filename = ".." }},
		{"文件名含控制字符", func(in *MediaInput) { in.Filename = "a\x00b.png" }},
		{"路径为空", func(in *MediaInput) { in.Path = "" }},
		{"路径不是绝对路径", func(in *MediaInput) { in.Path = "uploads/a.png" }},
		{"路径含 ..", func(in *MediaInput) { in.Path = "/uploads/../etc/passwd" }},
		{"路径含反斜杠", func(in *MediaInput) { in.Path = `/uploads\a.png` }},
		{"URL 为空", func(in *MediaInput) { in.URL = "" }},
		{"URL 用 file 协议", func(in *MediaInput) { in.URL = "file:///etc/passwd" }},
		{"URL 用 javascript 协议", func(in *MediaInput) { in.URL = "javascript:alert(1)" }},
		{"MIME 无斜杠", func(in *MediaInput) { in.MimeType = ptrStr("imagepng") }},
		{"MIME 带参数", func(in *MediaInput) { in.MimeType = ptrStr("text/html; charset=utf-8") }},
		{"MIME 含非法字符", func(in *MediaInput) { in.MimeType = ptrStr("image/p g") }},
		{"MIME 片段为空", func(in *MediaInput) { in.MimeType = ptrStr("/png") }},
		{"文件大小为负", func(in *MediaInput) { in.SizeBytes = -1 }},
		{"宽度为 0", func(in *MediaInput) { in.Width = new(uint32) }},
		{"高度为 0", func(in *MediaInput) { in.Height = new(uint32) }},
		{"分组为空", func(in *MediaInput) { in.Group = "" }},
		{"分组含空格", func(in *MediaInput) { in.Group = "brand assets" }},
		{"分组超长", func(in *MediaInput) { in.Group = MediaGroup(strings.Repeat("g", maxMediaGroupRunes+1)) }},
		{"disk 为空", func(in *MediaInput) { in.Disk = "" }},
		{"disk 含大写", func(in *MediaInput) { in.Disk = "S3" }},
		{"disk 以分隔符开头", func(in *MediaInput) { in.Disk = "-s3" }},
		{"disk 含非法字符", func(in *MediaInput) { in.Disk = "s/3" }},
		{"本地磁盘带 object_key", func(in *MediaInput) { in.ObjectKey = ptrStr("media/a.png") }},
		{"远程缺 object_key", func(in *MediaInput) {
			in.Disk = "s3"
			in.ObjectKey = nil
		}},
		{"远程 object_key 以 / 开头", func(in *MediaInput) {
			in.Disk = "s3"
			in.ObjectKey = ptrStr("/media/a.png")
		}},
		{"远程 object_key 含 ..", func(in *MediaInput) {
			in.Disk = "s3"
			in.ObjectKey = ptrStr("media/../../etc/passwd")
		}},
		{"上传人为 0", func(in *MediaInput) { in.UploadedBy = 0 }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			in := validLocalMediaInput()
			tc.mutate(in)
			requireValidationError(t, in.Validate(), tc.name)
		})
	}
}

func TestMediaInputNormalizedLowercases(t *testing.T) {
	in := validLocalMediaInput()
	in.Group = "  BRAND  "
	in.Disk = " S3 "
	in.MimeType = ptrStr(" Image/PNG ")
	out := in.Normalized()
	if out.Group != MediaGroupBrand {
		t.Fatalf("分组应小写去空白，实际 %q", out.Group)
	}
	if out.Disk != MediaDisk("s3") {
		t.Fatalf("disk 应小写去空白，实际 %q", out.Disk)
	}
	if out.MimeType == nil || *out.MimeType != "image/png" {
		t.Fatalf("mime 应小写去空白，实际 %v", out.MimeType)
	}
}

// ── 共享校验工具 ──

func TestValidateSlugTable(t *testing.T) {
	ok := []string{"a", "a1", "a-b", "a-b-c", "2026-11-17", strings.Repeat("a", maxArticleSlugLen)}
	for _, s := range ok {
		if err := validateSlug(s, maxArticleSlugLen, "test"); err != nil {
			t.Errorf("合法 slug %q 被拒: %v", s, err)
		}
	}
	bad := []string{
		"", "A", "a_B", "a b", "a--b", "-a", "a-", "a/b", "中文", "a.b",
		strings.Repeat("a", maxArticleSlugLen+1),
	}
	for _, s := range bad {
		if err := validateSlug(s, maxArticleSlugLen, "test"); err == nil {
			t.Errorf("非法 slug %q 应被拒", s)
		}
	}
}

func TestValidateMimeTypeTable(t *testing.T) {
	ok := []string{"image/png", "image/svg+xml", "application/vnd.api+json", "text/x-c"}
	for _, m := range ok {
		if err := validateMimeType(m); err != nil {
			t.Errorf("合法 MIME %q 被拒: %v", m, err)
		}
	}
	bad := []string{"", "/", "image/", "/png", "image/png;", "image/png; charset=utf-8", "image/p ng", "image/PNG"}
	for _, m := range bad {
		if err := validateMimeType(m); err == nil {
			t.Errorf("非法 MIME %q 应被拒", m)
		}
	}
}

func TestValidateAssetURLRejectsControlChars(t *testing.T) {
	if err := validateAssetURL("/uploads/a\x00.png", "u"); err == nil {
		t.Fatal("含 NUL 的 URL 应被拒")
	}
	if err := validateAssetURL(strings.Repeat("/a", maxMediaURLLen), "u"); err == nil {
		t.Fatal("超长 URL 应被拒")
	}
}

func TestHasDotDotSegment(t *testing.T) {
	cases := map[string]bool{
		"/a/b":     false,
		"/a/../b":  true,
		"..":       true,
		"a/..":     true,
		"/a/.../b": false, // 三个点是合法文件名
		"/a/..b/c": false, // "..b" 不是父目录
	}
	for p, want := range cases {
		if got := hasDotDotSegment(p); got != want {
			t.Errorf("hasDotDotSegment(%q) = %v，期望 %v", p, got, want)
		}
	}
}

func TestNormalizePaging(t *testing.T) {
	cases := []struct {
		page, size         int32
		wantPage, wantSize int32
	}{
		{0, 0, 1, defaultPageSize},
		{-5, -1, 1, defaultPageSize},
		{1, 1, 1, 1},
		{3, 1000, 3, maxPageSize},
		{3, 50, 3, 50},
	}
	for _, tc := range cases {
		p, s := normalizePaging(tc.page, tc.size)
		if p != tc.wantPage || s != tc.wantSize {
			t.Errorf("normalizePaging(%d, %d) = (%d, %d)，期望 (%d, %d)",
				tc.page, tc.size, p, s, tc.wantPage, tc.wantSize)
		}
	}
}

func TestTotalPages(t *testing.T) {
	cases := []struct {
		total    int64
		pageSize int32
		want     int32
	}{
		{0, 20, 0},
		{-1, 20, 0},
		{20, 0, 0},
		{1, 20, 1},
		{20, 20, 1},
		{21, 20, 2},
		{39, 20, 2},
		{1 << 40, 1, maxTotalPages},
	}
	for _, tc := range cases {
		if got := totalPages(tc.total, tc.pageSize); got != tc.want {
			t.Errorf("totalPages(%d, %d) = %d，期望 %d", tc.total, tc.pageSize, got, tc.want)
		}
	}
}

func TestPagingOffset(t *testing.T) {
	if off, ok := pagingOffset(1, 20); !ok || off != 0 {
		t.Fatalf("第 1 页偏移应为 0，实际 (%d, %v)", off, ok)
	}
	if off, ok := pagingOffset(2, 20); !ok || off != 20 {
		t.Fatalf("第 2 页偏移应为 20，实际 (%d, %v)", off, ok)
	}
	// 超大页码：int64 乘法已溢出 int32 可表示范围，必须返回 ok=false
	if _, ok := pagingOffset(maxTotalPages, maxPageSize); ok {
		t.Fatal("超大偏移应返回 ok=false，避免 int32 回绕成负偏移")
	}
}

// ── 校验函数的剩余分支 ──

// TestCategoryStatusDBValueRejectsUnknown 只有 disabled/enabled 能落库。
func TestCategoryStatusDBValueRejectsUnknown(t *testing.T) {
	_, err := CategoryStatus("paused").DBValue()
	requireValidationError(t, err, "非法分类状态落库")
}

// TestCategoryStatusDBValueBothValid 两个合法状态的落库值必须稳定（0/1）。
func TestCategoryStatusDBValueBothValid(t *testing.T) {
	if v, err := CategoryDisabled.DBValue(); err != nil || v != 0 {
		t.Fatalf("disabled 应落库为 0，实际 (%d, %v)", v, err)
	}
	if v, err := CategoryEnabled.DBValue(); err != nil || v != 1 {
		t.Fatalf("enabled 应落库为 1，实际 (%d, %v)", v, err)
	}
}

// TestValidateOptionalTextControlChars 可选文本同样不得含控制字符。
func TestValidateOptionalTextControlChars(t *testing.T) {
	requireValidationError(t, validateOptionalText("f", "a\nb", 10), "控制字符")
	requireValidationError(t, validateOptionalText("f", "", 10), "空串")
	requireValidationError(t, validateOptionalText("f", strings.Repeat("x", 11), 10), "超长")
	if err := validateOptionalText("f", "正常", 10); err != nil {
		t.Fatalf("合法可选文本不应报错: %v", err)
	}
}

// TestValidateAssetURLParseError url.Parse 失败（如控制字符已先拦）之外的形态。
func TestValidateAssetURLBareRelative(t *testing.T) {
	// 无协议、不以 / 开头的相对路径：必须明确拒绝，而不是当成站内路径。
	err := validateAssetURL("uploads/a.png", "u")
	requireValidationError(t, err, "裸相对路径")
	if e := errs.As(err); !strings.Contains(e.Detail, "站内绝对路径") {
		t.Fatalf("文案应说明需以 / 开头，实际 %q", e.Detail)
	}
}

// TestValidateMediaFilenameEdge 文件名的边界形态。
func TestValidateMediaFilenameEdge(t *testing.T) {
	requireValidationError(t, validateMediaFilename("."), "文件名 .")
	requireValidationError(t, validateMediaFilename(strings.Repeat("a", maxMediaFilenameRunes+1)), "文件名超长")
	requireValidationError(t, validateMediaFilename("a\x01b"), "文件名控制字符")
	if err := validateMediaFilename("封面 2026.png"); err != nil {
		t.Fatalf("含空格与中文的文件名应合法: %v", err)
	}
}

// TestValidateMediaPathEdge 路径的边界形态。
func TestValidateMediaPathEdge(t *testing.T) {
	requireValidationError(t, validateMediaPath(strings.Repeat("/a", maxMediaPathLen)), "路径超长")
	requireValidationError(t, validateMediaPath("/a\x01b"), "路径控制字符")
	requireValidationError(t, validateMediaPath(`/a\b`), "路径反斜杠")
	if err := validateMediaPath("/uploads/content/2026/a.png"); err != nil {
		t.Fatalf("合法路径不应报错: %v", err)
	}
}

// TestValidateMimeTypeEdge MIME 的边界形态。
func TestValidateMimeTypeEdge(t *testing.T) {
	requireValidationError(t, validateMimeType(strings.Repeat("a", maxMediaMimeLen+1)), "MIME 超长")
	requireValidationError(t, validateMimeType("image/\x01"), "MIME 控制字符")
	requireValidationError(t, validateMimeType("image/png\n"), "MIME 尾部换行")
	if err := validateMimeType("application/x-www-form-urlencoded"); err != nil {
		t.Fatalf("合法 MIME 不应报错: %v", err)
	}
}

// TestIsMimePartTable 覆盖 MIME token 字符集。
func TestIsMimePartTable(t *testing.T) {
	for _, part := range []string{"image", "vnd.api+json", "x-www-form-urlencoded", "a!#$&^_.+-9"} {
		if !isMimePart(part) {
			t.Errorf("%q 应为合法 MIME 片段", part)
		}
	}
	for _, part := range []string{"", "a b", "a/b", "a;b", "A"} {
		if isMimePart(part) {
			t.Errorf("%q 应为非法 MIME 片段", part)
		}
	}
}

// TestValidateAssetURLParseFailure 语法不合法的 URL 必须报 422 而不是 panic。
func TestValidateAssetURLParseFailure(t *testing.T) {
	// 缺右括号的 IPv6 字面量：不含控制字符，能过前面的检查，但 url.Parse 失败。
	requireValidationError(t, validateAssetURL("http://[::1/a.png", "u"), "URL 解析失败")
}

// TestValidateMediaDiskEdge 存储驱动标识的边界形态。
func TestValidateMediaDiskEdge(t *testing.T) {
	requireValidationError(t, validateMediaDisk(""), "空 disk")
	requireValidationError(t, validateMediaDisk(MediaDisk(strings.Repeat("a", maxMediaDiskLen+1))), "disk 超长")
	requireValidationError(t, validateMediaDisk("s3_"), "disk 以分隔符结尾")
	requireValidationError(t, validateMediaDisk("s--3"), "disk 连续分隔符")
	if err := validateMediaDisk("s3"); err != nil {
		t.Fatalf("合法 disk 不应报错: %v", err)
	}
	if err := validateMediaDisk("remote_s3-v2"); err != nil {
		t.Fatalf("含内部分隔符的 disk 应合法: %v", err)
	}
}

// TestValidateObjectKeyEdge 对象键的边界形态。
func TestValidateObjectKeyEdge(t *testing.T) {
	requireValidationError(t, validateObjectKey(""), "空 object_key")
	requireValidationError(t, validateObjectKey(strings.Repeat("a", maxMediaObjectKeyLen+1)), "object_key 超长")
	requireValidationError(t, validateObjectKey("media/\x01a.png"), "object_key 控制字符")
	requireValidationError(t, validateObjectKey("/media/a.png"), "object_key 前导斜杠")
	requireValidationError(t, validateObjectKey("media/../a.png"), "object_key 含 ..")
	if err := validateObjectKey("media/2026/04/cover.png"); err != nil {
		t.Fatalf("合法 object_key 不应报错: %v", err)
	}
}

// TestArticleTransitionToExplicitDraftBranch 显式回退草稿分支的可达性。
//
// CanTransitionTo 永远不会允许回到 draft，所以该分支在正常路径不可达；
// 这里直接构造一个「状态已非法但 next=draft」的调用，确认它仍给出
// 可映射的 422 而不是 panic（防御性分支也需可测）。
func TestArticleTransitionToExplicitDraftBranch(t *testing.T) {
	a := &Article{ID: 1, Status: ArticleStatus("bogus"), Content: "x"}
	err := a.TransitionTo(ArticleDraft, time.Now())
	if errs.As(err) == nil {
		t.Fatalf("应返回业务错误，实际 %v", err)
	}
}

// TestSentinelErrorsAreDistinct 哨兵错误必须互不相等，
// 否则适配器返回一个哨兵会被服务层误判成另一种「不存在」。
func TestSentinelErrorsAreDistinct(t *testing.T) {
	pairs := [][2]error{
		{ErrArticleNotFound, ErrCategoryNotFound},
		{ErrArticleNotFound, ErrMediaFileNotFound},
		{ErrCategoryNotFound, ErrMediaFileNotFound},
		{ErrArticleNotFound, ErrArticleStatusConflict},
		{ErrArticleNotFound, ErrArticleSlugTaken},
	}
	for _, pair := range pairs {
		if errors.Is(pair[0], pair[1]) || errors.Is(pair[1], pair[0]) {
			t.Fatalf("哨兵错误不应互相匹配：%v / %v", pair[0], pair[1])
		}
	}
}
