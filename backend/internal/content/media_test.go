package content

// 媒体服务单测：登记 / 读取 / 分页 / 指纹 / path-URL 一致性。
//
// 拒绝路径重点：
//   - 存储路径与 URL 指向不同文件（上传层写错列）必须拒绝；
//   - 适配器漏写分组过滤时，服务层的二次过滤必须兜住；
//   - 指纹对 nil 与空值不得 panic。

import (
	"context"
	"errors"
	"testing"
	"time"

	"caiwu/reconstruction/internal/platform/errs"
)

// memMedia 是 MediaRepository 的内存替身。
type memMedia struct {
	rows map[uint64]*MediaFile
	// nextID 模拟 AUTO_INCREMENT 回填
	nextID uint64
	// digests 记录登记时写入的指纹，供 FindByDigest 命中
	digests map[string]*MediaFile

	insertErr error
	getErr    error
	listErr   error
	countErr  error
	findErr   error
	// leakGroup 为 true 时 List 无视 group 参数（模拟适配器漏写 WHERE）
	leakGroup bool
	// mismatchedID 非 0 时 GetByID 返回该 ID 的记录（模拟读取错位）
	mismatchedID uint64
}

func newMemMedia(rows ...MediaFile) *memMedia {
	m := &memMedia{
		rows:    make(map[uint64]*MediaFile),
		nextID:  300,
		digests: make(map[string]*MediaFile),
	}
	for i := range rows {
		row := rows[i]
		m.rows[row.ID] = &row
		if row.ID >= m.nextID {
			m.nextID = row.ID + 1
		}
	}
	return m
}

func (m *memMedia) Insert(_ context.Context, file *MediaFile) error {
	if m.insertErr != nil {
		return m.insertErr
	}
	file.ID = m.nextID
	m.nextID++
	file.CreatedAt = fixedNow()
	file.UpdatedAt = fixedNow()
	cp := *file
	m.rows[file.ID] = &cp
	m.digests[file.Digest()] = &cp
	return nil
}

func (m *memMedia) GetByID(_ context.Context, id uint64) (*MediaFile, error) {
	if m.getErr != nil {
		return nil, m.getErr
	}
	if m.mismatchedID != 0 {
		if row, ok := m.rows[m.mismatchedID]; ok {
			cp := *row
			return &cp, nil
		}
	}
	row, ok := m.rows[id]
	if !ok {
		return nil, ErrMediaFileNotFound
	}
	cp := *row
	return &cp, nil
}

func (m *memMedia) List(_ context.Context, group MediaGroup, limit, offset int32) ([]MediaFile, error) {
	if m.listErr != nil {
		return nil, m.listErr
	}
	all := make([]MediaFile, 0, len(m.rows))
	for _, row := range m.rows {
		if !m.leakGroup && group != "" && row.Group != group {
			continue
		}
		all = append(all, *row)
	}
	// 稳定顺序：按 ID 升序（真实适配器按 created_at DESC, id DESC；
	// 这里只需保证分页断言可复现）。
	sortMediaByID(all)
	if int(offset) >= len(all) {
		return []MediaFile{}, nil
	}
	end := int(offset) + int(limit)
	if end > len(all) {
		end = len(all)
	}
	return append([]MediaFile(nil), all[offset:end]...), nil
}

func sortMediaByID(items []MediaFile) {
	for i := 1; i < len(items); i++ {
		for j := i; j > 0 && items[j].ID < items[j-1].ID; j-- {
			items[j], items[j-1] = items[j-1], items[j]
		}
	}
}

func (m *memMedia) Count(_ context.Context, group MediaGroup) (int64, error) {
	if m.countErr != nil {
		return 0, m.countErr
	}
	var n int64
	for _, row := range m.rows {
		if group != "" && row.Group != group {
			continue
		}
		n++
	}
	return n, nil
}

func (m *memMedia) FindByDigest(_ context.Context, digest string) (*MediaFile, error) {
	if m.findErr != nil {
		return nil, m.findErr
	}
	row, ok := m.digests[digest]
	if !ok {
		return nil, nil
	}
	cp := *row
	return &cp, nil
}

func mustMediaService(t *testing.T, repo MediaRepository) *MediaService {
	t.Helper()
	svc, err := NewMediaService(repo)
	if err != nil {
		t.Fatalf("构造 MediaService 失败: %v", err)
	}
	return svc
}

func mediaRow(id uint64, group MediaGroup) MediaFile {
	return MediaFile{
		ID:         id,
		Filename:   "file-" + itoaU64(id) + ".png",
		Path:       "/uploads/content/file-" + itoaU64(id) + ".png",
		URL:        "/uploads/content/file-" + itoaU64(id) + ".png",
		Group:      group,
		Disk:       MediaDiskLocal,
		UploadedBy: 7,
		CreatedAt:  fixedNow(),
		UpdatedAt:  fixedNow(),
	}
}

// ── 构造器 ──

func TestNewMediaServiceRejectsNil(t *testing.T) {
	if _, err := NewMediaService(nil); err == nil {
		t.Fatal("nil 仓储应拒绝构造")
	}
}

func TestMediaServiceZeroValueRejected(t *testing.T) {
	var svc MediaService
	if _, err := svc.Register(context.Background(), validLocalMediaInput()); err == nil {
		t.Fatal("零值服务 Register 应报错")
	}
	if _, err := svc.Get(context.Background(), 1); err == nil {
		t.Fatal("零值服务 Get 应报错")
	}
	if _, err := svc.List(context.Background(), "", 1, 20); err == nil {
		t.Fatal("零值服务 List 应报错")
	}
	if _, err := svc.FindByDigest(context.Background(), "x"); err == nil {
		t.Fatal("零值服务 FindByDigest 应报错")
	}
}

// ── 登记 ──

func TestRegisterHappy(t *testing.T) {
	repo := newMemMedia()
	svc := mustMediaService(t, repo)
	got, err := svc.Register(context.Background(), validLocalMediaInput())
	if err != nil {
		t.Fatalf("合法登记不应报错: %v", err)
	}
	if got.ID == 0 {
		t.Fatal("应回填 ID")
	}
	if got.Group != MediaGroupContent {
		t.Fatalf("分组应保留，实际 %q", got.Group)
	}
}

func TestRegisterRejectsInvalidInput(t *testing.T) {
	svc := mustMediaService(t, newMemMedia())
	in := validLocalMediaInput()
	in.UploadedBy = 0
	requireValidationError(t, mustErr(svc.Register(context.Background(), in)), "上传人为 0")
}

func TestRegisterRejectsPathURLMismatch(t *testing.T) {
	// 上传层把 path 与 url 写到不同文件：记录合法、页面能显示，
	// 但删除时按 path 找文件会遇到另一个对象。
	svc := mustMediaService(t, newMemMedia())
	in := validLocalMediaInput()
	in.URL = "/uploads/content/20260419/other.png"
	requireValidationError(t, mustErr(svc.Register(context.Background(), in)), "path/URL 不一致")
}

func TestRegisterAcceptsPercentEncodedURL(t *testing.T) {
	// 中文文件名在 URL 里是百分号编码的；校验必须先解码再比对，
	// 否则合法登记会被全拒。
	svc := mustMediaService(t, newMemMedia())
	in := validLocalMediaInput()
	in.Filename = "封面.png"
	in.Path = "/uploads/content/封面.png"
	in.URL = "/uploads/content/%E5%B0%81%E9%9D%A2.png"
	if _, err := svc.Register(context.Background(), in); err != nil {
		t.Fatalf("百分号编码的 URL 不应被拒: %v", err)
	}
}

func TestRegisterRejectsBadPercentEncoding(t *testing.T) {
	svc := mustMediaService(t, newMemMedia())
	in := validLocalMediaInput()
	in.URL = "/uploads/content/%ZZ.png"
	// %ZZ 非法：url.PathUnescape 会报错，登记必须拒绝而不是把原串存下来。
	err := mustErr(svc.Register(context.Background(), in))
	if errs.As(err) == nil {
		t.Fatalf("应返回业务错误，实际 %T", err)
	}
}

func TestRegisterInsertErrorPropagates(t *testing.T) {
	repo := newMemMedia()
	repo.insertErr = errors.New("db down")
	svc := mustMediaService(t, repo)
	err := mustErr(svc.Register(context.Background(), validLocalMediaInput()))
	if !errors.Is(err, repo.insertErr) {
		t.Fatalf("应保留原始原因，实际 %v", err)
	}
}

func TestRegisterMissingIDIsInternal(t *testing.T) {
	repo := &noIDMedia{}
	svc, err := NewMediaService(repo)
	if err != nil {
		t.Fatalf("构造失败: %v", err)
	}
	e := errs.As(mustErr(svc.Register(context.Background(), validLocalMediaInput())))
	if e == nil || e.Code != errs.CodePLTInternal {
		t.Fatalf("未回填 ID 应报 PLT_INTERNAL，实际 %v", err)
	}
}

// noIDMedia 模拟未实现 Insert 后置条件的适配器。
type noIDMedia struct{}

func (n *noIDMedia) Insert(context.Context, *MediaFile) error { return nil }
func (n *noIDMedia) GetByID(context.Context, uint64) (*MediaFile, error) {
	return nil, ErrMediaFileNotFound
}
func (n *noIDMedia) List(context.Context, MediaGroup, int32, int32) ([]MediaFile, error) {
	return nil, nil
}
func (n *noIDMedia) Count(context.Context, MediaGroup) (int64, error) { return 0, nil }
func (n *noIDMedia) FindByDigest(context.Context, string) (*MediaFile, error) {
	return nil, nil
}

// ── 读取 ──

func TestGetHappy(t *testing.T) {
	svc := mustMediaService(t, newMemMedia(mediaRow(1, MediaGroupContent)))
	got, err := svc.Get(context.Background(), 1)
	if err != nil {
		t.Fatalf("不应报错: %v", err)
	}
	if got.ID != 1 {
		t.Fatalf("应返回记录 1，实际 %d", got.ID)
	}
}

func TestGetNotFound(t *testing.T) {
	svc := mustMediaService(t, newMemMedia())
	requireNotFoundError(t, mustErr(svc.Get(context.Background(), 99)), "媒体不存在")
}

func TestGetRejectsZeroID(t *testing.T) {
	svc := mustMediaService(t, newMemMedia())
	requireValidationError(t, mustErr(svc.Get(context.Background(), 0)), "ID 为 0")
}

func TestGetRepoErrorPropagates(t *testing.T) {
	repo := newMemMedia()
	repo.getErr = errors.New("db down")
	svc := mustMediaService(t, repo)
	err := mustErr(svc.Get(context.Background(), 1))
	if !errors.Is(err, repo.getErr) {
		t.Fatalf("应保留原始原因，实际 %v", err)
	}
}

func TestGetMismatchedIDIsInternal(t *testing.T) {
	repo := newMemMedia(mediaRow(1, MediaGroupContent), mediaRow(2, MediaGroupContent))
	repo.mismatchedID = 2
	svc := mustMediaService(t, repo)
	got, gotErr := svc.Get(context.Background(), 1)
	e := errs.As(mustErr(got, gotErr))
	if e == nil || e.Code != errs.CodePLTInternal {
		t.Fatalf("读取错位应报 PLT_INTERNAL，实际 %v", gotErr)
	}
}

// ── 列表 ──

func TestListFiltersGroup(t *testing.T) {
	repo := newMemMedia(
		mediaRow(1, MediaGroupContent),
		mediaRow(2, MediaGroupAvatar),
		mediaRow(3, MediaGroupContent),
	)
	svc := mustMediaService(t, repo)

	all, err := svc.List(context.Background(), "", 1, 20)
	if err != nil {
		t.Fatalf("不应报错: %v", err)
	}
	if all.Total != 3 || len(all.Items) != 3 {
		t.Fatalf("不过滤分组应返回 3 条，实际 total=%d items=%d", all.Total, len(all.Items))
	}

	content, err := svc.List(context.Background(), MediaGroupContent, 1, 20)
	if err != nil {
		t.Fatalf("不应报错: %v", err)
	}
	if content.Total != 2 || len(content.Items) != 2 {
		t.Fatalf("content 分组应返回 2 条，实际 total=%d items=%d", content.Total, len(content.Items))
	}
	for _, item := range content.Items {
		if item.Group != MediaGroupContent {
			t.Fatalf("过滤结果混入了 %q 分组", item.Group)
		}
	}
}

func TestListSecondFilterDropsLeakedRows(t *testing.T) {
	repo := newMemMedia(
		mediaRow(1, MediaGroupContent),
		mediaRow(2, MediaGroupAvatar),
	)
	repo.leakGroup = true // 适配器无视 group
	svc := mustMediaService(t, repo)

	page, err := svc.List(context.Background(), MediaGroupAvatar, 1, 20)
	if err != nil {
		t.Fatalf("不应报错: %v", err)
	}
	for _, item := range page.Items {
		if item.Group != MediaGroupAvatar {
			t.Fatalf("二次过滤应兜住漏写的 WHERE，实际混入 %q", item.Group)
		}
	}
}

func TestListNormalizesGroup(t *testing.T) {
	svc := mustMediaService(t, newMemMedia(mediaRow(1, MediaGroupBrand)))
	page, err := svc.List(context.Background(), "  BRAND  ", 1, 20)
	if err != nil {
		t.Fatalf("分组大小写/空白应被归一: %v", err)
	}
	if len(page.Items) != 1 {
		t.Fatalf("应命中 1 条，实际 %d", len(page.Items))
	}
}

func TestListRejectsBadGroup(t *testing.T) {
	svc := mustMediaService(t, newMemMedia())
	requireValidationError(t, mustErr(svc.List(context.Background(), "bad group", 1, 20)), "非法分组")
}

func TestListEmptyAndOvershoot(t *testing.T) {
	svc := mustMediaService(t, newMemMedia())
	page, err := svc.List(context.Background(), "", 1, 20)
	if err != nil {
		t.Fatalf("空库不应报错: %v", err)
	}
	if page.Items == nil {
		t.Fatal("空列表必须是 [] 而不是 nil")
	}

	repo := newMemMedia(mediaRow(1, MediaGroupContent))
	svc2 := mustMediaService(t, repo)
	page2, err := svc2.List(context.Background(), "", 5, 20)
	if err != nil {
		t.Fatalf("越界页不应报错: %v", err)
	}
	if page2.Total != 1 || len(page2.Items) != 0 {
		t.Fatalf("越界页应返回空列表与 total=1，实际 %+v", page2)
	}
}

func TestListNegativeCountIsInternal(t *testing.T) {
	repo := newMemMedia()
	repo.countErr = nil
	neg := &negativeCountMedia{}
	svc, err := NewMediaService(neg)
	if err != nil {
		t.Fatalf("构造失败: %v", err)
	}
	e := errs.As(mustErr(svc.List(context.Background(), "", 1, 20)))
	if e == nil || e.Code != errs.CodePLTInternal {
		t.Fatalf("负计数应报 PLT_INTERNAL，实际 %v", err)
	}
}

// negativeCountMedia 模拟适配器返回负计数。
type negativeCountMedia struct{}

func (n *negativeCountMedia) Insert(context.Context, *MediaFile) error { return nil }
func (n *negativeCountMedia) GetByID(context.Context, uint64) (*MediaFile, error) {
	return nil, ErrMediaFileNotFound
}
func (n *negativeCountMedia) List(context.Context, MediaGroup, int32, int32) ([]MediaFile, error) {
	return nil, nil
}
func (n *negativeCountMedia) Count(context.Context, MediaGroup) (int64, error) { return -1, nil }
func (n *negativeCountMedia) FindByDigest(context.Context, string) (*MediaFile, error) {
	return nil, nil
}

func TestListErrorsPropagate(t *testing.T) {
	repo := newMemMedia()
	repo.countErr = errors.New("count down")
	svc := mustMediaService(t, repo)
	if err := mustErr(svc.List(context.Background(), "", 1, 20)); !errors.Is(err, repo.countErr) {
		t.Fatalf("计数错误应保留原始原因，实际 %v", err)
	}

	repo2 := newMemMedia(mediaRow(1, MediaGroupContent))
	repo2.listErr = errors.New("list down")
	svc2 := mustMediaService(t, repo2)
	if err := mustErr(svc2.List(context.Background(), "", 1, 20)); !errors.Is(err, repo2.listErr) {
		t.Fatalf("列表错误应保留原始原因，实际 %v", err)
	}
}

// ── 指纹 ──

func TestDigestStableAndDistinct(t *testing.T) {
	a := mediaRow(1, MediaGroupContent)
	b := mediaRow(1, MediaGroupContent)
	if a.Digest() == "" {
		t.Fatal("指纹不应为空")
	}
	if a.Digest() != b.Digest() {
		t.Fatal("相同定位信息应产生相同指纹")
	}
	if a.HexDigest() == "" {
		t.Fatal("十六进制指纹不应为空")
	}
	if len(a.HexDigest()) != 32 {
		t.Fatalf("十六进制指纹应为 32 字符（128 位），实际 %d", len(a.HexDigest()))
	}

	c := mediaRow(2, MediaGroupContent)
	if a.Digest() == c.Digest() {
		t.Fatal("不同路径不应产生相同指纹")
	}

	// disk 参与指纹：同一路径换存储后端是两个不同对象
	remote := mediaRow(1, MediaGroupContent)
	remote.Disk = MediaDisk("s3")
	if remote.Digest() == a.Digest() {
		t.Fatal("disk 应参与指纹")
	}
}

func TestDigestNilSafe(t *testing.T) {
	var f *MediaFile
	if f.Digest() != "" || f.HexDigest() != "" {
		t.Fatal("nil 媒体的指纹应为空字符串且不 panic")
	}
}

func TestFindByDigest(t *testing.T) {
	repo := newMemMedia()
	svc := mustMediaService(t, repo)
	registered, err := svc.Register(context.Background(), validLocalMediaInput())
	if err != nil {
		t.Fatalf("登记失败: %v", err)
	}

	// 命中
	hit, err := svc.FindByDigest(context.Background(), registered.Digest())
	if err != nil {
		t.Fatalf("不应报错: %v", err)
	}
	if hit == nil || hit.ID != registered.ID {
		t.Fatalf("应按指纹命中登记记录，实际 %+v", hit)
	}

	// 未命中：返回 (nil, nil)，不是错误
	miss, err := svc.FindByDigest(context.Background(), "unknown-digest")
	if err != nil {
		t.Fatalf("未命中不应报错: %v", err)
	}
	if miss != nil {
		t.Fatalf("未命中应返回 nil，实际 %+v", miss)
	}
}

func TestFindByDigestRejections(t *testing.T) {
	svc := mustMediaService(t, newMemMedia())
	requireValidationError(t, mustErr(svc.FindByDigest(context.Background(), "")), "空指纹")
	requireValidationError(t,
		mustErr(svc.FindByDigest(context.Background(), string(make([]byte, 200)))), "超长指纹")
}

func TestFindByDigestErrors(t *testing.T) {
	repo := newMemMedia()
	repo.findErr = errors.New("db down")
	svc := mustMediaService(t, repo)
	if err := mustErr(svc.FindByDigest(context.Background(), "abc")); !errors.Is(err, repo.findErr) {
		t.Fatalf("应保留原始原因，实际 %v", err)
	}

	// 指纹查询返回未初始化 ID：适配器缺陷，必须报内部错误
	bad := &badDigestMedia{}
	svc2, err := NewMediaService(bad)
	if err != nil {
		t.Fatalf("构造失败: %v", err)
	}
	e := errs.As(mustErr(svc2.FindByDigest(context.Background(), "abc")))
	if e == nil || e.Code != errs.CodePLTInternal {
		t.Fatalf("未初始化 ID 应报 PLT_INTERNAL，实际 %v", err)
	}
}

// badDigestMedia 返回 ID 为 0 的记录。
type badDigestMedia struct{}

func (b *badDigestMedia) Insert(context.Context, *MediaFile) error { return nil }
func (b *badDigestMedia) GetByID(context.Context, uint64) (*MediaFile, error) {
	return nil, ErrMediaFileNotFound
}
func (b *badDigestMedia) List(context.Context, MediaGroup, int32, int32) ([]MediaFile, error) {
	return nil, nil
}
func (b *badDigestMedia) Count(context.Context, MediaGroup) (int64, error) { return 0, nil }
func (b *badDigestMedia) FindByDigest(context.Context, string) (*MediaFile, error) {
	return &MediaFile{}, nil
}

// ── RegisteredBefore ──

func TestRegisteredBefore(t *testing.T) {
	f := mediaRow(1, MediaGroupContent)
	f.CreatedAt = fixedNow()
	if !f.RegisteredBefore(fixedNow().Add(time.Hour)) {
		t.Fatal("早于 cutoff 的记录应返回 true")
	}
	if f.RegisteredBefore(fixedNow().Add(-time.Hour)) {
		t.Fatal("晚于 cutoff 的记录应返回 false")
	}
	var nilFile *MediaFile
	if nilFile.RegisteredBefore(fixedNow()) {
		t.Fatal("nil 应返回 false")
	}
	zero := &MediaFile{}
	if zero.RegisteredBefore(fixedNow()) {
		t.Fatal("零值时间的记录不应被视为「早于」（旧库 NULL 语义）")
	}
}

// TestGetRepoErrorKeepsCause 读取故障必须保留原始原因。
func TestGetRepoErrorKeepsCause(t *testing.T) {
	boom := errors.New("db down")
	repo := newMemMedia()
	repo.getErr = boom
	svc := mustMediaService(t, repo)
	if err := mustErr(svc.Get(context.Background(), 1)); !errors.Is(err, boom) {
		t.Fatalf("应保留原始原因，实际 %v", err)
	}
}

// TestValidatePathURLAgreementFileOnly 只有文件名参与比对，
// 前缀（域名/目录）允许被 CDN 改写。
func TestValidatePathURLAgreementFileOnly(t *testing.T) {
	if err := validatePathURLAgreement("/uploads/a/b.png", "https://cdn.example.com/x/y/b.png"); err != nil {
		t.Fatalf("文件名一致时不应报错: %v", err)
	}
	if err := validatePathURLAgreement("/uploads/a/b.png", "https://cdn.example.com/x/y/c.png"); err == nil {
		t.Fatal("文件名不一致应报错")
	}
	// 裸后缀不算一致：xcat.png 与 cat.png 是两个不同对象。
	if err := validatePathURLAgreement("/uploads/a/cat.png", "/uploads/xcat.png"); err == nil {
		t.Fatal("仅后缀相同不应通过（必须整段文件名一致）")
	}
	// 路径无文件名（以 / 结尾）
	if err := validatePathURLAgreement("/uploads/a/", "/uploads/a/"); err == nil {
		t.Fatal("路径以 / 结尾时应报错（无法比对文件名）")
	}
}
