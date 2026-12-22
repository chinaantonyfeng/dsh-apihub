package crypto

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"io"
	"os"
)

// Box 提供 AES-GCM 对称加解密，用于数据库里的上游 API Key。
type Box struct {
	gcm cipher.AEAD
}

// New 从密钥文件加载 32 字节密钥；文件不存在则生成（权限 600）。
func New(keyFile string) (*Box, error) {
	raw, err := os.ReadFile(keyFile)
	if errors.Is(err, os.ErrNotExist) {
		raw = make([]byte, 32)
		if _, e := io.ReadFull(rand.Reader, raw); e != nil {
			return nil, e
		}
		if e := os.MkdirAll(dirOf(keyFile), 0o755); e != nil {
			return nil, e
		}
		if e := os.WriteFile(keyFile, raw, 0o600); e != nil {
			return nil, e
		}
	} else if err != nil {
		return nil, err
	}
	if len(raw) != 32 {
		return nil, errors.New("密钥文件必须是 32 字节")
	}
	block, err := aes.NewCipher(raw)
	if err != nil {
		return nil, err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	return &Box{gcm: gcm}, nil
}

// Encrypt 加密明文，返回 base64(nonce|密文)。
func (b *Box) Encrypt(plain string) (string, error) {
	nonce := make([]byte, b.gcm.NonceSize())
	if _, err := io.ReadFull(rand.Reader, nonce); err != nil {
		return "", err
	}
	sealed := b.gcm.Seal(nonce, nonce, []byte(plain), nil)
	return base64.StdEncoding.EncodeToString(sealed), nil
}

// Decrypt 解密 base64(nonce|密文)。
func (b *Box) Decrypt(enc string) (string, error) {
	raw, err := base64.StdEncoding.DecodeString(enc)
	if err != nil {
		return "", err
	}
	ns := b.gcm.NonceSize()
	if len(raw) < ns {
		return "", errors.New("密文长度不足")
	}
	out, err := b.gcm.Open(nil, raw[:ns], raw[ns:], nil)
	if err != nil {
		return "", err
	}
	return string(out), nil
}

func dirOf(p string) string {
	for i := len(p) - 1; i >= 0; i-- {
		if p[i] == '/' {
			return p[:i]
		}
	}
	return "."
}
