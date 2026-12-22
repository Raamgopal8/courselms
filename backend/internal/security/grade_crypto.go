package security

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"time"
)

// GradePayload represents the sensitive grade data encrypted between server endpoints
type GradePayload struct {
	UID          string  `json:"uid"`
	CourseID     string  `json:"course_id"`
	ChapterID    string  `json:"chapter_id"`
	GradePercent float64 `json:"grade_percent"`
	Passed       bool    `json:"passed"`
	IssuedAt     int64   `json:"issued_at"`
}

func deriveAESKey(secret string) []byte {
	hash := sha256.Sum256([]byte(secret))
	return hash[:] // 32 bytes for AES-256
}

// EncryptGradePayload encrypts a GradePayload using AES-256-GCM
func EncryptGradePayload(secret string, payload GradePayload) (string, error) {
	if payload.IssuedAt == 0 {
		payload.IssuedAt = time.Now().UTC().Unix()
	}

	plaintext, err := json.Marshal(payload)
	if err != nil {
		return "", err
	}

	block, err := aes.NewCipher(deriveAESKey(secret))
	if err != nil {
		return "", err
	}

	aesGCM, err := cipher.NewGCM(block)
	if err != nil {
		return "", err
	}

	nonce := make([]byte, aesGCM.NonceSize())
	if _, err := io.ReadFull(rand.Reader, nonce); err != nil {
		return "", err
	}

	ciphertext := aesGCM.Seal(nonce, nonce, plaintext, nil)
	return base64.RawURLEncoding.EncodeToString(ciphertext), nil
}

// DecryptGradePayload decrypts and authenticates an AES-256-GCM encrypted grade token
func DecryptGradePayload(secret string, token string) (*GradePayload, error) {
	if token == "" {
		return nil, errors.New("empty encrypted grade token")
	}

	raw, err := base64.RawURLEncoding.DecodeString(token)
	if err != nil {
		return nil, errors.New("invalid base64url grade token")
	}

	block, err := aes.NewCipher(deriveAESKey(secret))
	if err != nil {
		return nil, err
	}

	aesGCM, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}

	nonceSize := aesGCM.NonceSize()
	if len(raw) < nonceSize {
		return nil, errors.New("malformed encrypted grade payload")
	}

	nonce, ciphertext := raw[:nonceSize], raw[nonceSize:]
	plaintext, err := aesGCM.Open(nil, nonce, ciphertext, nil)
	if err != nil {
		return nil, errors.New("grade token authentication/decryption failed")
	}

	var payload GradePayload
	if err := json.Unmarshal(plaintext, &payload); err != nil {
		return nil, err
	}

	return &payload, nil
}
