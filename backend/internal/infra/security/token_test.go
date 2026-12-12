package security

import (
	"crypto/rand"
	"github.com/golang-jwt/jwt/v5"
	"testing"
	"time"
)

func TestClientKeyFormat(t *testing.T) {
	raw := FormatClientKey("abc123", "secret_value")
	if raw != "g2a_abc123_secret_value" {
		t.Fatalf("formatted key = %q", raw)
	}
	prefix, ok := SplitClientKey(raw)
	if !ok || prefix != "abc123" {
		t.Fatalf("SplitClientKey(%q) = %q, %v", raw, prefix, ok)
	}
	for _, value := range []string{"", "g2a_", "g2a__secret", "other_abc123_secret", "gbp_abc123_old_secret"} {
		if _, ok := SplitClientKey(value); ok {
			t.Fatalf("SplitClientKey(%q) unexpectedly succeeded", value)
		}
	}
}

func TestAdminTokenRequiresConsistentSubjectAndExpiry(t *testing.T) {
	s := NewTokenService(rand.Text() + rand.Text())
	raw, _, err := s.CreateAccessToken(9, 2, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if identity, err := s.ParseAccessToken(raw); err != nil || identity.AdminID != 9 || identity.SessionID != 2 {
		t.Fatal(identity, err)
	}
	for _, claims := range []jwt.RegisteredClaims{
		{Issuer: s.issuer, Subject: "9"},
		{Issuer: s.issuer, Subject: "10", ExpiresAt: jwt.NewNumericDate(time.Now().Add(time.Hour))},
	} {
		testToken, err := jwt.NewWithClaims(jwt.SigningMethodHS256, adminClaims{AdminID: 9, SessionID: 2, RegisteredClaims: claims}).SignedString(s.secret)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := s.ParseAccessToken(testToken); err == nil {
			t.Fatal("invalid claims accepted")
		}
	}
	for _, size := range []int{0, -1} {
		for _, create := range []func(int) (string, error){NewOpaqueToken, NewHexToken} {
			if _, err := create(size); err == nil {
				t.Fatal("invalid token size accepted")
			}
		}
	}
}
