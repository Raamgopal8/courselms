package security

import (
	"errors"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"
)

type UserClaims struct {
	UID         string   `json:"uid"`
	Email       string   `json:"email"`
	Name        string   `json:"name"`
	Role        string   `json:"role"`
	Allocations []string `json:"allocations"`
	Scope       string   `json:"scope"`
	jwt.RegisteredClaims
}

type TokenManager struct {
	secretKey     []byte
	issuer        string
	tokenDuration time.Duration
}

func NewTokenManager(secret string, duration time.Duration) *TokenManager {
	if duration <= 0 {
		duration = 24 * time.Hour
	}
	return &TokenManager{
		secretKey:     []byte(secret),
		issuer:        "courselms-macroservice",
		tokenDuration: duration,
	}
}

// GenerateAccessToken produces a cryptographically signed JWT bound to the user's UID
func (m *TokenManager) GenerateAccessToken(
	uid string,
	email string,
	name string,
	role string,
	allocations []string,
) (string, int64, error) {
	if uid == "" {
		// Auto-generate UUID if not provided
		uid = uuid.New().String()
	}

	now := time.Now().UTC()
	expiresAt := now.Add(m.tokenDuration)
	jwtID := uuid.New().String()

	claims := UserClaims{
		UID:         uid,
		Email:       email,
		Name:        name,
		Role:        role,
		Allocations: allocations,
		Scope:       "resources:read resources:progress",
		RegisteredClaims: jwt.RegisteredClaims{
			Issuer:    m.issuer,
			Subject:   uid,
			Audience:  jwt.ClaimStrings{"courselms-app"},
			ExpiresAt: jwt.NewNumericDate(expiresAt),
			IssuedAt:  jwt.NewNumericDate(now),
			NotBefore: jwt.NewNumericDate(now),
			ID:        jwtID,
		},
	}

	token := jwt.NewWithClaims(jwt.SigningMethodHS256, claims)
	tokenString, err := token.SignedString(m.secretKey)
	if err != nil {
		return "", 0, err
	}

	return tokenString, expiresAt.Unix(), nil
}

// ValidateToken parses and validates the token signature and returns claims
func (m *TokenManager) ValidateToken(tokenString string) (*UserClaims, error) {
	token, err := jwt.ParseWithClaims(tokenString, &UserClaims{}, func(t *jwt.Token) (interface{}, error) {
		if _, ok := t.Method.(*jwt.SigningMethodHMAC); !ok {
			return nil, errors.New("unexpected signing method")
		}
		return m.secretKey, nil
	})

	if err != nil {
		return nil, err
	}

	if claims, ok := token.Claims.(*UserClaims); ok && token.Valid {
		return claims, nil
	}

	return nil, errors.New("invalid or expired token")
}
