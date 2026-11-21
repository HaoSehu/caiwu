// Laravel `Crypt::encryptString` 的解密实现。
//
// # 为什么需要它
//
// `identity_api_keys.secret_ciphertext` 不是 Go 侧 cw1 信封，而是旧 Laravel
// 写入的 `Crypt` 密文。开放 API 要验签就必须先把它解成明文。
//
// # 格式（Laravel 12, `Illuminate\Encryption\Encrypter`）
//
//	base64( json{
//	  "iv":    base64(16 字节随机 IV),
//	  "value": base64(AES-256-CBC 密文),
//	  "mac":   hex(HMAC-SHA256(iv || value, key))
//	} )
//
// key 是 `APP_KEY` 去掉 `base64:` 前缀后的 base64 解码值（32 字节）。
//
// # MAC 先于解密的理由
//
// 先校验 MAC 再解密：AES-CBC 在密文被篡改时可能产生「看起来正常」的明文
// （padding oracle 的前提），而 MAC 校验能确定性拒绝。顺序反过来就等于
// 把可预测的 padding 错误暴露给攻击者。
//
// # fail-closed
//
// 任何一步失败都返回错误，**绝不回退明文或密文原文**。解不开的密钥应当被
// 当作「该密钥不可用」，而不是「密钥就是那串乱码，签名自然对不上」——
// 后者会把配置错误伪装成用户错误，排查方向完全跑偏。
package apauth

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
)

// CryptError 是解密失败的分类错误。
//
// 对外一律按验签失败处理（401）；分类只为服务端日志，便于区分
// 「APP_KEY 配错」与「列被篡改」。
type CryptError struct {
	Reason string
}

func (e *CryptError) Error() string { return "apauth: Laravel 密文解密失败: " + e.Reason }

func cryptErr(reason string) error { return &CryptError{Reason: reason} }

// laravelPayload 是 `Crypt::encryptString` 的 JSON 结构。
type laravelPayload struct {
	IV    string `json:"iv"`
	Value string `json:"value"`
	MAC   string `json:"mac"`
}

// CryptDecrypter 持有一组候选密钥（当前 + 轮换前的旧密钥）。
//
// 轮换支持是必需的：APP_KEY 轮换后，库里仍有大量用旧密钥加密的行，
// 只认新密钥会让这些行全部「突然不可用」。
type CryptDecrypter struct {
	keys [][]byte
}

// NewCryptDecrypter 从 `APP_KEY` 与 `APP_PREVIOUS_KEYS` 构造。
//
// 两者都支持 `base64:` 前缀（Laravel 的约定）。空串会跳过；
// 全部为空时返回错误——没有密钥就不该构造出解密器，
// 否则每个请求都在运行时才发现「解不开」，把启动期错误拖成运行期错误。
func NewCryptDecrypter(appKey string, previousKeys []string) (*CryptDecrypter, error) {
	var keys [][]byte
	for _, raw := range append([]string{appKey}, previousKeys...) {
		if strings.TrimSpace(raw) == "" {
			continue
		}
		k, err := decodeLaravelKey(raw)
		if err != nil {
			return nil, err
		}
		keys = append(keys, k)
	}
	if len(keys) == 0 {
		return nil, errors.New("apauth: 未配置 APP_KEY，无法解密 API 密钥")
	}
	return &CryptDecrypter{keys: keys}, nil
}

// decodeLaravelKey 把 `base64:xxxx` 解成原始字节。
//
// 不做长度校验以外的任何「修复」：Laravel 要求 32 字节 (AES-256)，
// 长度不符说明配置错了，此时报错比在运行期解密失败更早也更清楚。
func decodeLaravelKey(raw string) ([]byte, error) {
	s := strings.TrimSpace(raw)
	s = strings.TrimPrefix(s, "base64:")
	k, err := base64.StdEncoding.DecodeString(s)
	if err != nil {
		return nil, fmt.Errorf("apauth: APP_KEY 不是合法 base64: %w", err)
	}
	if len(k) != 32 {
		return nil, fmt.Errorf("apauth: APP_KEY 解码后应为 32 字节，实际 %d", len(k))
	}
	return k, nil
}

// Decrypt 依次尝试当前密钥与旧密钥，任意一把成功即返回明文。
//
// 尝试顺序是「当前密钥优先」：轮换后绝大多数行用新密钥，
// 把命中率最高的放前面能减少平均 CPU 开销。
//
// # 为什么返回聚合错误（红队 L-2）
//
// 配置 3 把密钥而密文全部解不开时，只返回最后一把的错误会让人误以为
// 「最后一把不匹配」。排查「轮换是否漏配」时，真正需要知道的是
// **哪一把试过、各自为什么失败**。聚合错误里带密钥序号（不含密钥本身），
// 这样日志能定位到具体配置项。
//
// 单密钥场景保持原样返回：没有歧义时不必包一层。
func (d *CryptDecrypter) Decrypt(ciphertext string) (string, error) {
	if d == nil || len(d.keys) == 0 {
		return "", cryptErr("解密器未初始化")
	}
	if strings.TrimSpace(ciphertext) == "" {
		return "", cryptErr("密文为空")
	}
	if len(d.keys) == 1 {
		return decryptWithKey(d.keys[0], ciphertext)
	}

	// 多密钥：收集每一把的失败原因
	reasons := make([]string, 0, len(d.keys))
	for i, key := range d.keys {
		plain, err := decryptWithKey(key, ciphertext)
		if err == nil {
			return plain, nil
		}
		// 序号从 1 开始：与「第 1 把是当前密钥」的运维说法一致。
		// **只记序号与原因类别，不记密钥内容**。
		reasons = append(reasons, fmt.Sprintf("第 %d 把: %s", i+1, simplifyCryptReason(err)))
	}
	return "", cryptErr("全部 " + strconv.Itoa(len(d.keys)) + " 把候选密钥均失败（" +
		strings.Join(reasons, "；") + "）")
}

// simplifyCryptReason 把 *CryptError 压缩成一句原因，避免聚合错误过长。
//
// 非 *CryptError 的错误原样返回其文本——它只可能来自内部逻辑
// （如 AES 构造失败），文本本身不含敏感信息。
func simplifyCryptReason(err error) string {
	var ce *CryptError
	if errors.As(err, &ce) {
		return ce.Reason
	}
	return err.Error()
}

// decryptWithKey 用单把密钥解密。
func decryptWithKey(key []byte, ciphertext string) (string, error) {
	raw, err := base64.StdEncoding.DecodeString(strings.TrimSpace(ciphertext))
	if err != nil {
		return "", cryptErr("密文不是合法 base64")
	}

	var payload laravelPayload
	if err := json.Unmarshal(raw, &payload); err != nil {
		return "", cryptErr("密文不是 Laravel 信封 JSON")
	}

	iv, err := base64.StdEncoding.DecodeString(payload.IV)
	if err != nil || len(iv) != aes.BlockSize {
		return "", cryptErr("IV 缺失或长度不为 16")
	}
	cipherBytes, err := base64.StdEncoding.DecodeString(payload.Value)
	if err != nil {
		return "", cryptErr("value 字段不是合法 base64")
	}
	if len(cipherBytes) == 0 || len(cipherBytes)%aes.BlockSize != 0 {
		return "", cryptErr("密文长度不是块大小的整数倍")
	}
	providedMAC, err := hex.DecodeString(payload.MAC)
	if err != nil {
		return "", cryptErr("mac 字段不是合法 hex")
	}

	// **MAC 先于解密**：见包注释。恒定时间比较，避免逐字节猜 MAC。
	//
	// 输入是 JSON 里的 base64 字符串本身（不是解码后的字节）——
	// 这是 Laravel `Encrypter::encrypt()` 的实际行为，见 computeLaravelMAC。
	expected := computeLaravelMAC(key, payload.IV, payload.Value)
	if !hmac.Equal(expected, providedMAC) {
		return "", cryptErr("MAC 校验失败（APP_KEY 不匹配或密文被篡改）")
	}

	block, err := aes.NewCipher(key)
	if err != nil {
		return "", cryptErr("AES 密钥不合法")
	}
	if len(cipherBytes)%aes.BlockSize != 0 {
		return "", cryptErr("密文长度异常")
	}
	plain := make([]byte, len(cipherBytes))
	cipher.NewCBCDecrypter(block, iv).CryptBlocks(plain, cipherBytes)

	unpadded, err := pkcs7Unpad(plain, aes.BlockSize)
	if err != nil {
		// MAC 已通过还出现 padding 错误，说明实现与 Laravel 不一致（极罕见）。
		return "", cryptErr("PKCS7 去填充失败")
	}
	return string(unpadded), nil
}

// computeLaravelMAC 复现 Laravel 的 MAC：HMAC-SHA256(iv_b64 || value_b64, key)。
//
// # 拼接的是 **base64 字符串**，不是解码后的原始字节
//
// Laravel 12 `Encrypter::encrypt()`（vendor/laravel/framework/src/Illuminate/
// Encryption/Encrypter.php:117-122）：
//
//	$iv = base64_encode($iv);
//	$value = openssl_encrypt(...);      // 返回的本身就是 base64 字符串
//	$mac = $this->hash($iv, $value, $key);   // 传的是上面两个 base64 串
//
// 而 `hash()` 只做 `hash_hmac('sha256', $iv.$value, $key)`。
// 因此正确输入是**信封 JSON 里那两个字符串本身**，而不是他们解码后的字节。
//
// # 这条曾经写错过
//
// 初版按「原始字节」实现，连测试一起写错（测试用自己的实现生成密文，
// 两边同一个 bug 就自证通过）。第一道冷审查用 Laravel 真实 `Encrypter`
// 生成密文比对才发现：Go 算的 MAC 与密文里的 `mac` 永远不等，
// 生产上表现为**所有开放 API 请求 100% 验签失败**。
// 现有互操作向量（`TestDecryptPythonGeneratedVectors`）已改为同样按
// base64 字符串计算，与 Laravel 逐字一致。
func computeLaravelMAC(key []byte, ivB64, valueB64 string) []byte {
	mac := hmac.New(sha256.New, key)
	mac.Write([]byte(ivB64))
	mac.Write([]byte(valueB64))
	return mac.Sum(nil)
}

// pkcs7Unpad 去除 PKCS#7 填充。
//
// 严格校验填充字节：每个填充字节都必须等于填充长度。
// 只检查最后一个字节是常见简化，但那样会放过部分损坏的密文。
func pkcs7Unpad(data []byte, blockSize int) ([]byte, error) {
	if len(data) == 0 || len(data)%blockSize != 0 {
		return nil, errors.New("pkcs7: 数据长度非法")
	}
	pad := int(data[len(data)-1])
	if pad == 0 || pad > blockSize {
		return nil, errors.New("pkcs7: 填充长度非法")
	}
	for i := len(data) - pad; i < len(data); i++ {
		if int(data[i]) != pad {
			return nil, errors.New("pkcs7: 填充字节不一致")
		}
	}
	return data[:len(data)-pad], nil
}
