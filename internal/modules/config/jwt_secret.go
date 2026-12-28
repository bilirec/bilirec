package config

import (
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"
)

const (
	jwtSecretFileName     = "_jwt_secret"
	jwtSecretRandomBytes  = 32 // 256 bits -> 43 chars in base64.RawURLEncoding
	jwtSecretMinLength    = 32 // RFC 7518 §3.2 minimum 256-bit key for HS256
	legacyWeakJWTSecret   = "bilirec_secret"
	jwtSecretMaxFileSize  = 4096
	jwtSecretReadRetries  = 10
	jwtSecretRetryBackoff = 15 * time.Millisecond
)

// resolveJWTSecret resolves the JWT signing secret with precedence:
//  1. Non-empty JWT_SECRET environment variable (trimmed) — transitional compatibility
//     override only; planned for future deprecation/removal in favor of solely
//     auto-generating SECRET_DIR/_jwt_secret when the file does not exist.
//  2. Auto-load or generate a 32-byte crypto/rand secret persisted to SECRET_DIR/_jwt_secret (0600).
//
// In production mode, known legacy default or secrets shorter than 32 bytes fail fast.
func resolveJWTSecret(secretDir, rawEnv string, productionMode bool) (string, error) {
	if envSecret := strings.TrimSpace(rawEnv); envSecret != "" {
		if err := validateJWTSecret(envSecret, productionMode); err != nil {
			return "", err
		}
		return envSecret, nil
	}

	secret, created, err := loadOrCreateJWTSecret(secretDir)
	if err != nil {
		return "", err
	}
	if created {
		log.Infof("未设置 JWT_SECRET，已自动生成随机密钥并保存至 %s", filepath.Join(secretDir, jwtSecretFileName))
	}
	if err := validateJWTSecret(secret, productionMode); err != nil {
		return "", err
	}
	return secret, nil
}

// validateJWTSecret enforces minimum strength in production mode and warns in non-production mode.
// It must never log or include the secret value itself in error messages.
func validateJWTSecret(secret string, productionMode bool) error {
	isLegacy := secret == legacyWeakJWTSecret
	isTooShort := len(secret) < jwtSecretMinLength

	if !productionMode {
		if isLegacy {
			log.Warn("JWT_SECRET 正在使用已知的旧默认值，存在伪造会话风险；建议移除该环境变量以自动生成随机密钥，或设置为至少 32 字符的随机字符串")
		} else if isTooShort {
			log.Warnf("JWT_SECRET 长度不足（当前 %d 字节，建议至少 %d 字节）", len(secret), jwtSecretMinLength)
		}
		return nil
	}

	if isLegacy {
		return fmt.Errorf("配置无效：PRODUCTION_MODE=true 时禁止使用已知的旧默认 JWT_SECRET；请移除 JWT_SECRET 环境变量以启用自动生成，或设置为至少 %d 字节的随机字符串", jwtSecretMinLength)
	}
	if isTooShort {
		return fmt.Errorf("配置无效：PRODUCTION_MODE=true 时 JWT_SECRET 长度不能少于 %d 字节（当前 %d 字节）；请移除 JWT_SECRET 环境变量以启用自动生成，或设置更长的随机字符串", jwtSecretMinLength, len(secret))
	}
	return nil
}

func loadOrCreateJWTSecret(secretDir string) (secret string, created bool, err error) {
	secretPath := filepath.Join(secretDir, jwtSecretFileName)

	existing, exists, err := readJWTSecretFile(secretPath)
	if err != nil {
		return "", false, err
	}
	if existing != "" {
		return existing, false, nil
	}

	if err := os.MkdirAll(secretDir, 0700); err != nil {
		return "", false, fmt.Errorf("创建密钥目录失败：%w", err)
	}

	generated, err := generateJWTSecret()
	if err != nil {
		return "", false, err
	}

	if !exists {
		createdSecret, didCreate, err := createJWTSecretExclusive(secretPath, generated)
		if err != nil {
			return "", false, err
		}
		return createdSecret, didCreate, nil
	}

	// File existed on disk but was empty/whitespace-only: overwrite and tighten permissions.
	if err := os.WriteFile(secretPath, []byte(generated), 0600); err != nil {
		return "", false, fmt.Errorf("写入 JWT 密钥文件失败：%w", err)
	}
	_ = os.Chmod(secretPath, 0600)
	return generated, true, nil
}

func createJWTSecretExclusive(secretPath, generated string) (string, bool, error) {
	f, err := os.OpenFile(secretPath, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err == nil {
		_, writeErr := f.Write([]byte(generated))
		closeErr := f.Close()
		if writeErr != nil {
			_ = os.Remove(secretPath)
			return "", false, fmt.Errorf("写入 JWT 密钥文件失败：%w", writeErr)
		}
		if closeErr != nil {
			_ = os.Remove(secretPath)
			return "", false, fmt.Errorf("关闭 JWT 密钥文件失败：%w", closeErr)
		}
		return generated, true, nil
	}

	if !errors.Is(err, os.ErrExist) {
		return "", false, fmt.Errorf("创建 JWT 密钥文件失败：%w", err)
	}

	// Another process/goroutine won the O_EXCL race; wait briefly for its 43-byte write to become visible.
	for range jwtSecretReadRetries {
		existing, _, readErr := readJWTSecretFile(secretPath)
		if readErr != nil {
			return "", false, readErr
		}
		if existing != "" {
			return existing, false, nil
		}
		time.Sleep(jwtSecretRetryBackoff)
	}
	return "", false, fmt.Errorf("JWT 密钥文件 %s 已存在但内容为空", secretPath)
}

func readJWTSecretFile(secretPath string) (secret string, exists bool, err error) {
	f, err := os.Open(secretPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return "", false, nil
		}
		return "", false, fmt.Errorf("打开 JWT 密钥文件失败：%w", err)
	}
	defer f.Close()

	raw, err := io.ReadAll(io.LimitReader(f, jwtSecretMaxFileSize+1))
	if err != nil {
		return "", true, fmt.Errorf("读取 JWT 密钥文件失败：%w", err)
	}
	if len(raw) > jwtSecretMaxFileSize {
		return "", true, fmt.Errorf("JWT 密钥文件大小超过限制（%d 字节）", jwtSecretMaxFileSize)
	}
	return strings.TrimSpace(string(raw)), true, nil
}

func generateJWTSecret() (string, error) {
	buf := make([]byte, jwtSecretRandomBytes)
	if _, err := rand.Read(buf); err != nil {
		return "", fmt.Errorf("生成随机 JWT 密钥失败：%w", err)
	}
	return base64.RawURLEncoding.EncodeToString(buf), nil
}
