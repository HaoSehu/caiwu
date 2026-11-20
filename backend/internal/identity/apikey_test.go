package identity

// API 密钥的 HTTP 层测试。
//
// 覆盖四类：成功路径、越权（他人的密钥必须 404）、参数校验、依赖故障。
// **不测创建**：它还没实现（返回明确的错误），实现后再补。

import (
	"context"
	"errors"
	"net/http"
	"testing"
	"time"

	"caiwu/reconstruction/internal/platform/authz"
	"caiwu/reconstruction/internal/platform/errs"
)

// memAPIKeys 是 APIKeyRepository 的内存实现。
type memAPIKeys struct {
	items   []APIKey
	listErr error
	setErr  error
	// setCalls 记录 SetDisabled 的入参，用于验证「带 user_id」。
	setCalls []struct {
		UserID, KeyID uint64
		Disabled      bool
	}
}

func (m *memAPIKeys) ListByUser(_ context.Context, userID uint64, limit, offset int32) ([]APIKey, int64, error) {
	if m.listErr != nil {
		return nil, 0, m.listErr
	}
	var mine []APIKey
	for _, k := range m.items {
		if k.UserID == userID {
			mine = append(mine, k)
		}
	}
	total := int64(len(mine))
	if int(offset) >= len(mine) {
		return []APIKey{}, total, nil
	}
	end := int(offset) + int(limit)
	if end > len(mine) {
		end = len(mine)
	}
	return mine[offset:end], total, nil
}

func (m *memAPIKeys) SetDisabled(_ context.Context, userID, keyID uint64, disabled bool) (int64, error) {
	if m.setErr != nil {
		return 0, m.setErr
	}
	m.setCalls = append(m.setCalls, struct {
		UserID, KeyID uint64
		Disabled      bool
	}{userID, keyID, disabled})
	for i := range m.items {
		if m.items[i].ID == keyID && m.items[i].UserID == userID {
			if disabled {
				now := time.Now().UTC()
				m.items[i].DisabledAt = &now
			} else {
				m.items[i].DisabledAt = nil
			}
			return 1, nil
		}
	}
	return 0, nil
}

// apiKeyFixture 构造一个已注入 APIKeyRepository 的 fixture。
//
// newHTTPFixture 内部用固定依赖表构造 handler，无法从外部注入；这里在它
// 建好之后替换 handler（其它依赖原样复用），避免改动既有 fixture 签名。
func apiKeyFixture(t *testing.T, keys ...APIKey) *httpFixture {
	t.Helper()
	f := newHTTPFixture(t, testHash(t, "passw0rd-x"))
	f.apiKeys = &memAPIKeys{items: keys}
	rebuilt, err := NewHandler(HandlerDeps{
		Users:                 newUserSvc(t, f.users, f.sessions),
		Admins:                newAdminSvc(t, f.admins, f.sessions),
		Directory:             f.directory,
		Profiles:              f.profiles,
		UserServices:          f.services,
		VerificationDirectory: f.verifDir,
		UserDetails:           f.userDetail,
		Verifications:         f.verifSvc,
		APIKeys:               f.apiKeys,
		ClaimsFrom: func(context.Context) (*authz.Claims, bool) {
			if f.claims == nil {
				return nil, false
			}
			return f.claims, true
		},
		Issuer:  f.issuer,
		Revoker: f.revoker,
	})
	if err != nil {
		t.Fatalf("NewHandler: %v", err)
	}
	f.handler = rebuilt
	return f
}

func TestClientListAPIKeysOwn(t *testing.T) {
	mine := APIKey{ID: 1, UserID: 508, Name: "我的密钥", ApiID: "AKID1", SecretHint: "abcd"}
	other := APIKey{ID: 2, UserID: 999, Name: "别人的", ApiID: "AKID2", SecretHint: "efgh"}
	f := apiKeyFixture(t, mine, other)
	f.asClient("508")

	w := f.do(t, http.MethodGet, "/client/api_keys", "")
	if w.Code != http.StatusOK {
		t.Fatalf("期望 200，实际 %d（%s）", w.Code, w.Body.String())
	}
	var body struct {
		List []apikeyDTO `json:"list"`
	}
	decodeData(t, w, &body)
	if len(body.List) != 1 {
		t.Fatalf("应只返回自己的 1 把密钥，实际 %d（%s）", len(body.List), w.Body.String())
	}
	if body.List[0].Name != "我的密钥" {
		t.Fatalf("密钥名称有误: %+v", body.List[0])
	}
}

// TestClientListAPIKeysRequiresClaims 缺 claims 一律 401。
func TestClientListAPIKeysRequiresClaims(t *testing.T) {
	f := apiKeyFixture(t)
	w := f.do(t, http.MethodGet, "/client/api_keys", "")
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("缺 claims 应 401，实际 %d（%s）", w.Code, w.Body.String())
	}
	if got := problemCode(t, w); got != errs.CodeIDNUnauthenticated {
		t.Fatalf("错误码应为 %s，实际 %s", errs.CodeIDNUnauthenticated, got)
	}
}

// TestClientListAPIKeysRepoError 仓储故障归一为 500。
func TestClientListAPIKeysRepoError(t *testing.T) {
	f := apiKeyFixture(t)
	f.apiKeys.listErr = errors.New("db down")
	f.asClient("508")

	w := f.do(t, http.MethodGet, "/client/api_keys", "")
	if w.Code != http.StatusInternalServerError {
		t.Fatalf("仓储故障应 500，实际 %d（%s）", w.Code, w.Body.String())
	}
}

// TestClientDisableAPIKeyOtherUserIs404 他人的密钥 404，且更新语句带 user_id。
func TestClientDisableAPIKeyOtherUserIs404(t *testing.T) {
	other := APIKey{ID: 7, UserID: 999, Name: "别人的", ApiID: "AKID7", SecretHint: "zzzz"}
	f := apiKeyFixture(t, other)
	f.asClient("508")

	w := f.do(t, http.MethodPost, "/client/api_keys/7/disable", "")
	if w.Code != http.StatusNotFound {
		t.Fatalf("他人的密钥应 404，实际 %d（%s）", w.Code, w.Body.String())
	}

	if len(f.apiKeys.setCalls) != 1 {
		t.Fatalf("应调用一次 SetDisabled，实际 %d", len(f.apiKeys.setCalls))
	}
	if c := f.apiKeys.setCalls[0]; c.UserID != 508 || c.KeyID != 7 {
		t.Fatalf("SetDisabled 必须带请求方 user_id(508)，实际 %+v", c)
	}
}

// TestClientDisableAPIKeyRejectsBadID 非法 ID 422。
func TestClientDisableAPIKeyRejectsBadID(t *testing.T) {
	f := apiKeyFixture(t)
	f.asClient("508")
	for _, bad := range []string{"0", "abc", "-1"} {
		w := f.do(t, http.MethodPost, "/client/api_keys/"+bad+"/disable", "")
		if w.Code != http.StatusUnprocessableEntity {
			t.Fatalf("ID %q 应 422，实际 %d", bad, w.Code)
		}
	}
}

// TestClientEnableAPIKeyClearsDisabled 启用会清掉 disabled_at。
func TestClientEnableAPIKeyClearsDisabled(t *testing.T) {
	now := time.Now().UTC()
	key := APIKey{ID: 3, UserID: 508, Name: "k", ApiID: "AKID3", SecretHint: "aaaa"}
	key.DisabledAt = &now
	f := apiKeyFixture(t, key)
	f.asClient("508")

	w := f.do(t, http.MethodPost, "/client/api_keys/3/enable", "")
	if w.Code != http.StatusNoContent {
		t.Fatalf("启用应 204，实际 %d（%s）", w.Code, w.Body.String())
	}
	if f.apiKeys.items[0].DisabledAt != nil {
		t.Fatal("启用后 disabled_at 应为 nil")
	}
}
