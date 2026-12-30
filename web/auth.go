package web

import (
	"context"
	"crypto"
	"crypto/hmac"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	defaultGoogleJWKSURL = "https://www.googleapis.com/oauth2/v3/certs"
	sessionCookieName    = "refci_session"
	defaultSessionTTL    = 7 * 24 * time.Hour
	nonceTTL             = 5 * time.Minute
	maxPendingNonces     = 4096
)

// AuthConfig configures optional Google Identity Services (GSI) login for the web UI.
type AuthConfig struct {
	GoogleClientID string
	AllowedDomains []string
	AllowedEmails  []string
	SessionSecret  string
	SessionTTL     time.Duration
	JWKSURL        string
	HTTPClient     *http.Client
	Now            func() time.Time
}

func (c AuthConfig) enabled() bool {
	return strings.TrimSpace(c.GoogleClientID) != ""
}

type authManager struct {
	clientID       string
	allowedDomains []string
	allowedEmails  map[string]struct{}
	sessionKey     []byte
	sessionTTL     time.Duration
	jwksURL        string
	httpClient     *http.Client
	now            func() time.Time

	nonceMu sync.Mutex
	nonces  map[string]time.Time

	keyMu      sync.Mutex
	keys       map[string]*rsa.PublicKey
	keysExpire time.Time
}

func newAuthManager(cfg AuthConfig, rootDir string) (*authManager, error) {
	if !cfg.enabled() {
		return nil, nil
	}

	domains := make([]string, 0, len(cfg.AllowedDomains))
	for _, d := range cfg.AllowedDomains {
		d = strings.ToLower(strings.TrimSpace(strings.TrimPrefix(d, "@")))
		if d != "" {
			domains = append(domains, d)
		}
	}
	emails := make(map[string]struct{}, len(cfg.AllowedEmails))
	for _, e := range cfg.AllowedEmails {
		e = strings.ToLower(strings.TrimSpace(e))
		if e != "" {
			emails[e] = struct{}{}
		}
	}
	if len(domains) == 0 && len(emails) == 0 {
		return nil, errors.New("google auth requires at least one allowed domain or email")
	}

	secret, err := resolveSessionKey(cfg.SessionSecret, rootDir)
	if err != nil {
		return nil, err
	}

	ttl := cfg.SessionTTL
	if ttl <= 0 {
		ttl = defaultSessionTTL
	}
	jwksURL := strings.TrimSpace(cfg.JWKSURL)
	if jwksURL == "" {
		jwksURL = defaultGoogleJWKSURL
	}
	client := cfg.HTTPClient
	if client == nil {
		client = &http.Client{Timeout: 10 * time.Second}
	}
	nowFn := cfg.Now
	if nowFn == nil {
		nowFn = time.Now
	}

	return &authManager{
		clientID:       strings.TrimSpace(cfg.GoogleClientID),
		allowedDomains: domains,
		allowedEmails:  emails,
		sessionKey:     secret,
		sessionTTL:     ttl,
		jwksURL:        jwksURL,
		httpClient:     client,
		now:            nowFn,
		nonces:         make(map[string]time.Time),
	}, nil
}

func resolveSessionKey(configured, rootDir string) ([]byte, error) {
	if s := strings.TrimSpace(configured); s != "" {
		sum := sha256.Sum256([]byte(s))
		return sum[:], nil
	}
	if strings.TrimSpace(rootDir) != "" {
		keyPath := filepath.Join(rootDir, ".refci-web-session-key")
		if raw, err := os.ReadFile(keyPath); err == nil {
			if decoded, decErr := hex.DecodeString(strings.TrimSpace(string(raw))); decErr == nil && len(decoded) >= 32 {
				return decoded, nil
			}
		}
		buf := make([]byte, 32)
		if _, err := rand.Read(buf); err != nil {
			return nil, fmt.Errorf("generate session key: %w", err)
		}
		if err := os.WriteFile(keyPath, []byte(hex.EncodeToString(buf)+"\n"), 0o600); err != nil {
			// Fall back to ephemeral in-memory key if rootDir is read-only.
			return buf, nil
		}
		return buf, nil
	}
	buf := make([]byte, 32)
	if _, err := rand.Read(buf); err != nil {
		return nil, fmt.Errorf("generate session key: %w", err)
	}
	return buf, nil
}

func (a *authManager) issueNonce() (string, error) {
	buf := make([]byte, 24)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	raw := base64.RawURLEncoding.EncodeToString(buf)
	now := a.now()

	a.nonceMu.Lock()
	defer a.nonceMu.Unlock()
	for k, exp := range a.nonces {
		if !exp.After(now) {
			delete(a.nonces, k)
		}
	}
	if len(a.nonces) >= maxPendingNonces {
		return "", errors.New("too many pending sign-in attempts")
	}
	a.nonces[sha256Hex(raw)] = now.Add(nonceTTL)
	return raw, nil
}

func (a *authManager) consumeNonce(raw string) bool {
	if strings.TrimSpace(raw) == "" {
		return false
	}
	key := sha256Hex(raw)
	now := a.now()

	a.nonceMu.Lock()
	defer a.nonceMu.Unlock()
	exp, ok := a.nonces[key]
	if !ok {
		return false
	}
	delete(a.nonces, key)
	return exp.After(now)
}

type googleIDClaims struct {
	Iss           string `json:"iss"`
	Aud           string `json:"aud"`
	Sub           string `json:"sub"`
	Nonce         string `json:"nonce"`
	Email         string `json:"email"`
	EmailVerified bool   `json:"email_verified"`
	HD            string `json:"hd"`
	Name          string `json:"name"`
	Exp           int64  `json:"exp"`
	Nbf           int64  `json:"nbf"`
}

func (a *authManager) verifyGoogleCredential(ctx context.Context, rawJWT string) (googleIDClaims, error) {
	var claims googleIDClaims
	parts := strings.Split(strings.TrimSpace(rawJWT), ".")
	if len(parts) != 3 {
		return claims, errors.New("malformed credential")
	}
	var header struct {
		Alg string `json:"alg"`
		Kid string `json:"kid"`
	}
	hdrBytes, err := base64.RawURLEncoding.Strict().DecodeString(parts[0])
	if err != nil || json.Unmarshal(hdrBytes, &header) != nil || header.Alg != "RS256" || header.Kid == "" {
		return claims, errors.New("unsupported credential header")
	}
	sig, err := base64.RawURLEncoding.Strict().DecodeString(parts[2])
	if err != nil {
		return claims, errors.New("invalid credential signature encoding")
	}
	pubKey := a.googleKey(ctx, header.Kid)
	if pubKey == nil {
		return claims, errors.New("unable to resolve signing key")
	}
	sum := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	if err := rsa.VerifyPKCS1v15(pubKey, crypto.SHA256, sum[:], sig); err != nil {
		return claims, errors.New("invalid credential signature")
	}

	payloadBytes, err := base64.RawURLEncoding.Strict().DecodeString(parts[1])
	if err != nil || json.Unmarshal(payloadBytes, &claims) != nil {
		return claims, errors.New("invalid credential payload")
	}

	nowUnix := a.now().Unix()
	validIss := claims.Iss == "https://accounts.google.com" || claims.Iss == "accounts.google.com"
	email := strings.ToLower(strings.TrimSpace(claims.Email))
	if !validIss || claims.Aud != a.clientID || claims.Sub == "" || email == "" || !claims.EmailVerified {
		return claims, errors.New("invalid credential claims")
	}
	if claims.Exp <= nowUnix || (claims.Nbf > 0 && claims.Nbf > nowUnix+30) {
		return claims, errors.New("credential expired or not yet valid")
	}
	if !a.consumeNonce(claims.Nonce) {
		return claims, errors.New("sign-in nonce expired; please try again")
	}
	if !a.isAuthorized(email, claims.HD) {
		return claims, errEmailNotAllowed
	}
	claims.Email = email
	return claims, nil
}

var errEmailNotAllowed = errors.New("email domain is not authorized")

func (a *authManager) isAuthorized(email, hd string) bool {
	if _, ok := a.allowedEmails[email]; ok {
		return true
	}
	_, emailDomain, ok := strings.Cut(email, "@")
	if !ok || emailDomain == "" {
		return false
	}
	hdNorm := strings.ToLower(strings.TrimSpace(hd))
	for _, allowed := range a.allowedDomains {
		if strings.EqualFold(emailDomain, allowed) && strings.EqualFold(hdNorm, allowed) {
			return true
		}
	}
	return false
}

func (a *authManager) googleKey(ctx context.Context, kid string) *rsa.PublicKey {
	a.keyMu.Lock()
	defer a.keyMu.Unlock()

	if k := a.keys[kid]; k != nil && a.now().Before(a.keysExpire) {
		return k
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, a.jwksURL, nil)
	if err != nil {
		return nil
	}
	res, err := a.httpClient.Do(req)
	if err != nil {
		return nil
	}
	defer res.Body.Close()

	var jwks struct {
		Keys []struct {
			Kid string `json:"kid"`
			Kty string `json:"kty"`
			Use string `json:"use"`
			Alg string `json:"alg"`
			N   string `json:"n"`
			E   string `json:"e"`
		} `json:"keys"`
	}
	if res.StatusCode != http.StatusOK || json.NewDecoder(io.LimitReader(res.Body, 1<<20)).Decode(&jwks) != nil {
		return nil
	}

	keys := make(map[string]*rsa.PublicKey, len(jwks.Keys))
	for _, j := range jwks.Keys {
		if j.Kty != "RSA" || (j.Use != "" && j.Use != "sig") || (j.Alg != "" && j.Alg != "RS256") {
			continue
		}
		nb, err := base64.RawURLEncoding.DecodeString(j.N)
		if err != nil {
			continue
		}
		eb, err := base64.RawURLEncoding.DecodeString(j.E)
		if err != nil || len(eb) > 4 {
			continue
		}
		n := new(big.Int).SetBytes(nb)
		e := int(new(big.Int).SetBytes(eb).Int64())
		if n.BitLen() < 2048 || n.BitLen() > 8192 || e < 3 || e%2 == 0 {
			continue
		}
		keys[j.Kid] = &rsa.PublicKey{N: n, E: e}
	}

	ttl := 300
	for _, part := range strings.Split(res.Header.Get("Cache-Control"), ",") {
		if v, ok := strings.CutPrefix(strings.TrimSpace(part), "max-age="); ok {
			if sec, err := strconv.Atoi(v); err == nil {
				ttl = min(max(sec, 60), 3600)
			}
		}
	}
	a.keys = keys
	a.keysExpire = a.now().Add(time.Duration(ttl) * time.Second)
	return keys[kid]
}

type sessionPayload struct {
	Email string `json:"email"`
	Exp   int64  `json:"exp"`
}

func (a *authManager) signSession(email string) (string, error) {
	payload := sessionPayload{
		Email: strings.ToLower(strings.TrimSpace(email)),
		Exp:   a.now().Add(a.sessionTTL).Unix(),
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return "", err
	}
	encoded := base64.RawURLEncoding.EncodeToString(raw)
	mac := hmac.New(sha256.New, a.sessionKey)
	_, _ = mac.Write([]byte(encoded))
	sig := base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
	return encoded + "." + sig, nil
}

func (a *authManager) verifySession(cookieVal string) (string, bool) {
	encoded, sig, ok := strings.Cut(strings.TrimSpace(cookieVal), ".")
	if !ok || encoded == "" || sig == "" {
		return "", false
	}
	mac := hmac.New(sha256.New, a.sessionKey)
	_, _ = mac.Write([]byte(encoded))
	expected := base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
	if !hmac.Equal([]byte(sig), []byte(expected)) {
		return "", false
	}
	raw, err := base64.RawURLEncoding.Strict().DecodeString(encoded)
	if err != nil {
		return "", false
	}
	var payload sessionPayload
	if json.Unmarshal(raw, &payload) != nil || payload.Email == "" || payload.Exp <= a.now().Unix() {
		return "", false
	}
	return payload.Email, true
}

func (a *authManager) sessionEmail(r *http.Request) (string, bool) {
	c, err := r.Cookie(sessionCookieName)
	if err != nil {
		return "", false
	}
	return a.verifySession(c.Value)
}

func (a *authManager) setSessionCookie(w http.ResponseWriter, r *http.Request, email string) error {
	val, err := a.signSession(email)
	if err != nil {
		return err
	}
	http.SetCookie(w, &http.Cookie{
		Name:     sessionCookieName,
		Value:    val,
		Path:     "/",
		MaxAge:   int(a.sessionTTL.Seconds()),
		HttpOnly: true,
		Secure:   isHTTPSRequest(r),
		SameSite: http.SameSiteLaxMode,
	})
	return nil
}

func (a *authManager) clearSessionCookie(w http.ResponseWriter, r *http.Request) {
	http.SetCookie(w, &http.Cookie{
		Name:     sessionCookieName,
		Value:    "",
		Path:     "/",
		MaxAge:   -1,
		HttpOnly: true,
		Secure:   isHTTPSRequest(r),
		SameSite: http.SameSiteLaxMode,
	})
}

func isHTTPSRequest(r *http.Request) bool {
	if r.TLS != nil {
		return true
	}
	proto := strings.ToLower(strings.TrimSpace(r.Header.Get("X-Forwarded-Proto")))
	return proto == "https"
}

func sha256Hex(v string) string {
	sum := sha256.Sum256([]byte(v))
	return hex.EncodeToString(sum[:])
}
