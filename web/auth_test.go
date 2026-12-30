package web

import (
	"bytes"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"math/big"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"testing"
	"time"
)

func signTestJWT(t *testing.T, key *rsa.PrivateKey, kid string, claims map[string]any) string {
	t.Helper()
	headerRaw, err := json.Marshal(map[string]string{"alg": "RS256", "kid": kid, "typ": "JWT"})
	if err != nil {
		t.Fatal(err)
	}
	payloadRaw, err := json.Marshal(claims)
	if err != nil {
		t.Fatal(err)
	}
	signingInput := base64.RawURLEncoding.EncodeToString(headerRaw) + "." + base64.RawURLEncoding.EncodeToString(payloadRaw)
	sum := sha256.Sum256([]byte(signingInput))
	sig, err := rsa.SignPKCS1v15(rand.Reader, key, crypto.SHA256, sum[:])
	if err != nil {
		t.Fatal(err)
	}
	return signingInput + "." + base64.RawURLEncoding.EncodeToString(sig)
}

func startMockJWKS(t *testing.T, kid string, pub *rsa.PublicKey) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "public, max-age=300")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"keys": []map[string]string{
				{
					"kid": kid,
					"kty": "RSA",
					"use": "sig",
					"alg": "RS256",
					"n":   base64.RawURLEncoding.EncodeToString(pub.N.Bytes()),
					"e":   base64.RawURLEncoding.EncodeToString(big.NewInt(int64(pub.E)).Bytes()),
				},
			},
		})
	}))
}

func TestGoogleAuthRequiresDomainOrEmail(t *testing.T) {
	root, _, roRepo := setupTestRoot(t)
	_, err := NewServer(Config{
		RootDir: root,
		DbRepo:  roRepo,
		Auth: AuthConfig{
			GoogleClientID: "test-client.apps.googleusercontent.com",
		},
	})
	if err == nil {
		t.Fatal("expected error when GoogleClientID is set without allowed domains or emails")
	}
}

func TestGoogleAuthFlowDomainCheckNonceAndLogout(t *testing.T) {
	root, rwRepo, roRepo := setupTestRoot(t)
	if err := rwRepo.CreateJob("run-auth", "causalfoundry/microset", "deploy", "main", "abcdef12", "Dex"); err != nil {
		t.Fatal(err)
	}

	privKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	const (
		kid      = "test-kid-1"
		clientID = "test-client.apps.googleusercontent.com"
	)
	jwks := startMockJWKS(t, kid, &privKey.PublicKey)
	defer jwks.Close()

	srv, err := NewServer(Config{
		RootDir: root,
		DbRepo:  roRepo,
		Auth: AuthConfig{
			GoogleClientID: clientID,
			AllowedDomains: []string{"causalfoundry.ai"},
			JWKSURL:        jwks.URL,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	jar, _ := cookiejar.New(nil)
	client := &http.Client{Jar: jar}

	// Unauthenticated API request must return 401; healthz & auth config stay open.
	resp, err := client.Get(ts.URL + "/api/jobs")
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("unauthenticated /api/jobs status=%d, want 401", resp.StatusCode)
	}

	resp, err = client.Get(ts.URL + "/healthz")
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("/healthz status=%d, want 200", resp.StatusCode)
	}

	getNonce := func() string {
		r, err := client.Post(ts.URL+"/api/auth/google/nonce", "", nil)
		if err != nil {
			t.Fatal(err)
		}
		defer r.Body.Close()
		var out struct {
			Nonce string `json:"nonce"`
		}
		if err := json.NewDecoder(r.Body).Decode(&out); err != nil || out.Nonce == "" {
			t.Fatalf("failed to decode nonce: err=%v nonce=%q", err, out.Nonce)
		}
		return out.Nonce
	}

	// Personal Gmail account must be rejected with 403.
	badJWT := signTestJWT(t, privKey, kid, map[string]any{
		"iss":            "https://accounts.google.com",
		"aud":            clientID,
		"sub":            "sub-gmail",
		"nonce":          getNonce(),
		"email":          "outsider@gmail.com",
		"email_verified": true,
		"exp":            time.Now().Add(time.Hour).Unix(),
	})
	body, _ := json.Marshal(map[string]string{"credential": badJWT})
	resp, err = client.Post(ts.URL+"/api/auth/google", "application/json", bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("unauthorized domain status=%d, want 403", resp.StatusCode)
	}

	// Valid @causalfoundry.ai account succeeds and sets session cookie.
	goodNonce := getNonce()
	goodJWT := signTestJWT(t, privKey, kid, map[string]any{
		"iss":            "https://accounts.google.com",
		"aud":            clientID,
		"sub":            "sub-cf-1",
		"nonce":          goodNonce,
		"email":          "dexian@causalfoundry.ai",
		"email_verified": true,
		"hd":             "causalfoundry.ai",
		"exp":            time.Now().Add(time.Hour).Unix(),
	})
	body, _ = json.Marshal(map[string]string{"credential": goodJWT})
	resp, err = client.Post(ts.URL+"/api/auth/google", "application/json", bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("valid Google sign-in status=%d, want 200", resp.StatusCode)
	}

	// Replay of the same JWT must be rejected (nonce already consumed).
	resp, err = http.Post(ts.URL+"/api/auth/google", "application/json", bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("replayed JWT status=%d, want 401", resp.StatusCode)
	}

	// Authenticated client can now access /api/jobs and /api/info.
	resp, err = client.Get(ts.URL + "/api/info")
	if err != nil {
		t.Fatal(err)
	}
	var info struct {
		AuthRequired bool   `json:"auth_required"`
		User         string `json:"user"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&info); err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !info.AuthRequired || info.User != "dexian@causalfoundry.ai" {
		t.Fatalf("unexpected authenticated /api/info: status=%d info=%+v", resp.StatusCode, info)
	}

	resp, err = client.Get(ts.URL + "/api/jobs")
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("authenticated /api/jobs status=%d, want 200", resp.StatusCode)
	}

	// Logout clears cookie so /api/jobs returns 401 again.
	resp, err = client.Post(ts.URL+"/api/auth/logout", "", nil)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("logout status=%d, want 200", resp.StatusCode)
	}

	resp, err = client.Get(ts.URL + "/api/jobs")
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("post-logout /api/jobs status=%d, want 401", resp.StatusCode)
	}
}
