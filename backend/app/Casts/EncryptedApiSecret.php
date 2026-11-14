<?php

declare(strict_types=1);

namespace App\Casts;

use Illuminate\Contracts\Database\Eloquent\CastsAttributes;
use Illuminate\Contracts\Encryption\DecryptException;
use Illuminate\Support\Facades\Crypt;

/**
 * 开放 API 密钥明文的加密 cast（fail-closed）。
 *
 * 与 LegacyEncrypted 的关键区别：后者为兼容历史明文数据，解密失败时回退原文；
 * 这里必须 fail-closed —— 密钥密文解不开（APP_KEY 轮换错配、列被篡改）时宁可抛
 * DecryptException 让请求以 50000 失败，也不能把密文当明文拿去参与 HMAC 比对，
 * 否则「签名永远算不对」会被误判成用户配置错误，掩盖真实的密钥不可用。
 *
 * @implements CastsAttributes<string, string>
 */
class EncryptedApiSecret implements CastsAttributes
{
    /**
     * 解密失败不捕获：向上抛 DecryptException，绝不回退密文原文。
     *
     * @param  array<string, mixed>  $attributes
     *
     * @throws DecryptException
     */
    public function get(mixed $model, string $key, mixed $value, array $attributes): string
    {
        if ($value === null || $value === '') {
            return '';
        }

        return Crypt::decryptString((string) $value);
    }

    /**
     * @param  array<string, mixed>  $attributes
     */
    public function set(mixed $model, string $key, mixed $value, array $attributes): string
    {
        if ($value === null || $value === '') {
            return '';
        }

        return Crypt::encryptString((string) $value);
    }
}
