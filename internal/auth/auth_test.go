package auth

import (
	"encoding/base64"
	"os"
	"testing"
)

func TestAPIKeysAreSavedPrivatelyAndRemoved(t *testing.T) {
	s := StoreAt(t.TempDir())
	if changed, err := s.SetAPIKey("X_KEY", "secret"); err != nil || !changed {
		t.Fatal(err)
	}
	st, err := os.Stat(s.Path)
	if err != nil || st.Mode().Perm()&0o077 != 0 {
		t.Fatalf("auth.json mode %v %v", st.Mode(), err)
	}
	if s.APIKeys()["X_KEY"] != "secret" {
		t.Fatal("key not kept")
	}
	if changed, _ := s.SetAPIKey("X_KEY", ""); !changed || len(s.APIKeys()) != 0 {
		t.Fatal("key not removed")
	}
}

func TestJWTClaims(t *testing.T) {
	payload := base64.RawURLEncoding.EncodeToString([]byte(`{"sub":"abc","exp":1}`))
	claims, err := JWTClaims("h." + payload + ".s")
	if err != nil || claims["sub"] != "abc" {
		t.Fatalf("%v %v", claims, err)
	}
	if _, err := JWTClaims("not-a-token"); err == nil {
		t.Fatal("want an error")
	}
}
