package adapter

// 易支付配置加载器测试。
//
// 重点在两条容易被忽略的语义：
//   - 插件未安装/未启用 → (nil, nil)，这是正常状态，不是错误；
//   - 凭据解密失败 → 上抛错误，不能降级成「未配置」（否则会把密钥环问题
//     伪装成「没装插件」）。

import (
	"context"
	"database/sql"
	"regexp"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
)

// newYipayConfigFixture 构造 SQLMock 与解密器。
func newYipayConfigFixture(t *testing.T) (*YipayConfigSource, sqlmock.Sqlmock, *LaravelCryptCipher) {
	t.Helper()
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("sqlmock.New: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })

	cipher, err := NewLaravelCryptCipher("base64:YWJjZGVmZ2hpamtsbW5vcHFyc3R1dnd4eXoxMjM0NTY=")
	if err != nil {
		t.Fatalf("NewLaravelCryptCipher: %v", err)
	}
	secrets, err := NewPluginSecretRepo(db, cipher)
	if err != nil {
		t.Fatalf("NewPluginSecretRepo: %v", err)
	}
	src, err := NewYipayConfigSource(db, secrets)
	if err != nil {
		t.Fatalf("NewYipayConfigSource: %v", err)
	}
	return src, mock, cipher
}

// TestYipayConfigLoadNotInstalled 插件不存在 → (nil, nil)。
func TestYipayConfigLoadNotInstalled(t *testing.T) {
	src, mock, _ := newYipayConfigFixture(t)
	mock.ExpectQuery(regexp.QuoteMeta("SELECT p.id, p.name, c.config_json")).
		WithArgs("yipay").
		WillReturnError(sql.ErrNoRows)

	cfg, err := src.Load(context.Background())
	if err != nil {
		t.Fatalf("未安装不应报错: %v", err)
	}
	if cfg != nil {
		t.Fatalf("未安装应返回 nil，实际 %+v", cfg)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("SQL 期望未满足: %v", err)
	}
}

// TestYipayConfigLoadStorageFailure 存储故障 → 上抛（不得降级成未安装）。
func TestYipayConfigLoadStorageFailure(t *testing.T) {
	src, mock, _ := newYipayConfigFixture(t)
	mock.ExpectQuery(regexp.QuoteMeta("SELECT p.id, p.name, c.config_json")).
		WithArgs("yipay").
		WillReturnError(sql.ErrConnDone)

	if _, err := src.Load(context.Background()); err == nil {
		t.Fatal("存储故障必须上抛")
	}
}

// TestYipayConfigLoadFull 非敏感 + 凭据齐全时的翻译。
func TestYipayConfigLoadFull(t *testing.T) {
	src, mock, cipher := newYipayConfigFixture(t)

	nonSecret := `{"merchant_id":"1001","api_endpoint":"https://pay.example","sign_type":"MD5","payment_types":["alipay","wxpay"],"enabled":true}`
	secretPlain := `{"merchant_key":"secret-key"}`
	cipherText, err := cipher.Encrypt(secretPlain)
	if err != nil {
		t.Fatalf("Encrypt: %v", err)
	}

	mock.ExpectQuery(regexp.QuoteMeta("SELECT p.id, p.name, c.config_json")).
		WithArgs("yipay").
		WillReturnRows(sqlmock.NewRows([]string{"id", "name", "config_json"}).
			AddRow(uint64(9), "易支付", []byte(nonSecret)))
	mock.ExpectQuery(regexp.QuoteMeta("SELECT ciphertext")).
		WithArgs(uint64(9), "credentials").
		WillReturnRows(sqlmock.NewRows([]string{"ciphertext"}).AddRow([]byte(cipherText)))

	cfg, lerr := src.Load(context.Background())
	if lerr != nil {
		t.Fatalf("Load: %v", lerr)
	}
	yc := cfg.ToYipayConfig("https://api.example.com/cb", "")
	if yc.MerchantID != "1001" || yc.APIEndpoint != "https://pay.example" {
		t.Fatalf("非敏感项翻译错误: %+v", yc)
	}
	if yc.MerchantKey != "secret-key" {
		t.Fatalf("凭据应来自 secret：%+v", yc)
	}
	if yc.NotifyURL != "https://api.example.com/cb" {
		t.Fatalf("notifyURL 应由装配层传入: %q", yc.NotifyURL)
	}
	if err := yc.Ready(); err != nil {
		t.Fatalf("完整配置应 ready: %v", err)
	}
	if types := cfg.PaymentTypes(); len(types) != 2 || types[0] != "alipay" || types[1] != "wxpay" {
		t.Fatalf("payment_types = %v", types)
	}
}

// TestYipayConfigSecretDecryptFailure 解密失败 → 上抛，不得当成「没配凭据」。
func TestYipayConfigSecretDecryptFailure(t *testing.T) {
	src, mock, _ := newYipayConfigFixture(t)
	mock.ExpectQuery(regexp.QuoteMeta("SELECT p.id, p.name, c.config_json")).
		WithArgs("yipay").
		WillReturnRows(sqlmock.NewRows([]string{"id", "name", "config_json"}).
			AddRow(uint64(9), "易支付", []byte(`{}`)))
	mock.ExpectQuery(regexp.QuoteMeta("SELECT ciphertext")).
		WithArgs(uint64(9), "credentials").
		WillReturnRows(sqlmock.NewRows([]string{"ciphertext"}).AddRow([]byte("这不是合法密文")))

	if _, err := src.Load(context.Background()); err == nil {
		t.Fatal("凭据解密失败必须上抛（否则密钥环问题会被伪装成未配置）")
	}
}

// TestYipayConfigNoSecret 有插件但没配凭据 → 正常返回，ready() 报缺项。
func TestYipayConfigNoSecret(t *testing.T) {
	src, mock, _ := newYipayConfigFixture(t)
	mock.ExpectQuery(regexp.QuoteMeta("SELECT p.id, p.name, c.config_json")).
		WithArgs("yipay").
		WillReturnRows(sqlmock.NewRows([]string{"id", "name", "config_json"}).
			AddRow(uint64(9), "易支付", []byte(`{"merchant_id":"1001","api_endpoint":"https://x","sign_type":"MD5"}`)))
	mock.ExpectQuery(regexp.QuoteMeta("SELECT ciphertext")).
		WithArgs(uint64(9), "credentials").
		WillReturnError(sql.ErrNoRows)

	cfg, err := src.Load(context.Background())
	if err != nil {
		t.Fatalf("无凭据不应报错: %v", err)
	}
	yc := cfg.ToYipayConfig("", "")
	if err := yc.Ready(); err == nil {
		t.Fatal("缺 MD5 密钥时 ready() 必须报错")
	}
}

// TestYipayPaymentTypesParsing payment_types 三种存法都要接受。
func TestYipayPaymentTypesParsing(t *testing.T) {
	cases := []struct {
		name string
		raw  any
		want []string
	}{
		{"数组", []any{"alipay", "wxpay"}, []string{"alipay", "wxpay"}},
		{"逗号串", "alipay,wxpay", []string{"alipay", "wxpay"}},
		{"JSON 串", `["wxpay"]`, []string{"wxpay"}},
		{"缺省回落 alipay", nil, []string{"alipay"}},
		{"脏数据被丢弃", []any{"wechat", "bogus"}, []string{"alipay"}},
		{"去重", []any{"alipay", "alipay"}, []string{"alipay"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			cfg := &yipayPluginConfig{NonSecret: map[string]any{}}
			if c.raw != nil {
				cfg.NonSecret["payment_types"] = c.raw
			}
			got := cfg.PaymentTypes()
			if len(got) != len(c.want) {
				t.Fatalf("got %v, want %v", got, c.want)
			}
			for i := range got {
				if got[i] != c.want[i] {
					t.Fatalf("got %v, want %v", got, c.want)
				}
			}
		})
	}
}

// TestYipayConfigEnabled 缺省启用、显式关闭两种情况。
func TestYipayConfigEnabled(t *testing.T) {
	on := &yipayPluginConfig{NonSecret: map[string]any{}}
	if !on.Enabled() {
		t.Fatal("缺省应视为启用")
	}
	off := &yipayPluginConfig{NonSecret: map[string]any{"enabled": false}}
	if off.Enabled() {
		t.Fatal("显式 false 应为停用")
	}
	var nilCfg *yipayPluginConfig
	if nilCfg.Enabled() {
		t.Fatal("nil 配置不得判为启用")
	}
}

// 让 time 包在该文件中保持被使用（构造器里没有直接引用 time 的导出符号）。
var _ = time.Second
