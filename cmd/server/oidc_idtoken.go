package main

import (
	"crypto"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"strings"
	"sync"
	"time"
)

// OIDC ID Token validation (JWKS + iss/aud/exp/nonce). Fail-closed when id_token present
// or required; used by the OIDC callback path.

type oidcDiscovery struct {
	AuthorizationEndpoint string `json:"authorization_endpoint"`
	TokenEndpoint         string `json:"token_endpoint"`
	UserinfoEndpoint      string `json:"userinfo_endpoint"`
	JWKSURI               string `json:"jwks_uri"`
}

type oidcJWKS struct {
	Keys []oidcJWK `json:"keys"`
}

type oidcJWK struct {
	Kty string `json:"kty"`
	Kid string `json:"kid"`
	Use string `json:"use"`
	Alg string `json:"alg"`
	N   string `json:"n"`
	E   string `json:"e"`
}

type oidcIDClaims struct {
	Iss               string          `json:"iss"`
	Sub               string          `json:"sub"`
	Aud               json.RawMessage `json:"aud"`
	Exp               int64           `json:"exp"`
	Iat               int64           `json:"iat"`
	Nonce             string          `json:"nonce"`
	Email             string          `json:"email"`
	Name              string          `json:"name"`
	PreferredUsername string          `json:"preferred_username"`
	// Raw holds every claim of the validated token (e.g. the configured group
	// claim, which has no fixed name). Never serialized.
	Raw map[string]any `json:"-"`
}

var (
	jwksCacheMu sync.Mutex
	jwksCache   = map[string]cachedJWKS{}

	discoveryCacheMu sync.Mutex
	discoveryCache   = map[string]cachedDiscovery{}
)

type cachedJWKS struct {
	keys      map[string]*rsa.PublicKey
	expiresAt int64
	fetchedAt int64
}

type cachedDiscovery struct {
	doc       oidcDiscovery
	expiresAt int64
}

const (
	oidcJWKSCacheSec      = 600 // normal JWKS cache lifetime
	oidcJWKSMinRefetchSec = 30  // at most one forced refetch per JWKS URI in this window
	oidcDiscoveryCacheSec = 600 // discovery documents change rarely
)

// fetchOIDCDiscovery returns the issuer's discovery document, cached for
// oidcDiscoveryCacheSec: /auth/oidc/login is public, and an uncached outbound
// fetch on every anonymous hit made it an amplifier against the IdP.
func fetchOIDCDiscovery(issuer string) (oidcDiscovery, error) {
	issuer = strings.TrimRight(strings.TrimSpace(issuer), "/")
	var d oidcDiscovery
	if issuer == "" {
		return d, fmt.Errorf("empty issuer")
	}
	now := time.Now().Unix()
	discoveryCacheMu.Lock()
	if c, ok := discoveryCache[issuer]; ok && now < c.expiresAt {
		discoveryCacheMu.Unlock()
		return c.doc, nil
	}
	discoveryCacheMu.Unlock()
	client := &http.Client{Timeout: 10 * time.Second}
	resp, err := client.Get(issuer + "/.well-known/openid-configuration")
	if err != nil {
		return d, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return d, fmt.Errorf("discovery status %d", resp.StatusCode)
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&d); err != nil {
		return d, err
	}
	if d.AuthorizationEndpoint == "" || d.TokenEndpoint == "" {
		return d, fmt.Errorf("incomplete discovery document")
	}
	discoveryCacheMu.Lock()
	if len(discoveryCache) > 64 { // a handful of issuers at most; never grow unbounded
		discoveryCache = map[string]cachedDiscovery{}
	}
	discoveryCache[issuer] = cachedDiscovery{doc: d, expiresAt: now + oidcDiscoveryCacheSec}
	discoveryCacheMu.Unlock()
	return d, nil
}

// validateOIDCIDToken verifies RS256 signature via JWKS and standard claims.
// Returns parsed claims on success.
func validateOIDCIDToken(raw, issuer, clientID, nonce, jwksURI string) (oidcIDClaims, error) {
	var claims oidcIDClaims
	parts := strings.Split(raw, ".")
	if len(parts) != 3 {
		return claims, fmt.Errorf("malformed id_token")
	}
	hdrJSON, err := base64.RawURLEncoding.DecodeString(parts[0])
	if err != nil {
		return claims, fmt.Errorf("id_token header: %w", err)
	}
	var hdr struct {
		Alg string `json:"alg"`
		Kid string `json:"kid"`
		Typ string `json:"typ"`
	}
	if err := json.Unmarshal(hdrJSON, &hdr); err != nil {
		return claims, err
	}
	if hdr.Alg != "RS256" {
		return claims, fmt.Errorf("unsupported id_token alg %s", hdr.Alg)
	}
	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return claims, fmt.Errorf("id_token payload: %w", err)
	}
	sig, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil {
		return claims, fmt.Errorf("id_token sig: %w", err)
	}
	if jwksURI == "" {
		return claims, fmt.Errorf("no jwks_uri")
	}
	pubs, err := lookupOIDCJWKs(jwksURI, hdr.Kid)
	if err != nil {
		return claims, err
	}
	sum := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	verified := false
	for _, pub := range pubs {
		if rsa.VerifyPKCS1v15(pub, crypto.SHA256, sum[:], sig) == nil {
			verified = true
			break
		}
	}
	if !verified {
		return claims, fmt.Errorf("id_token signature invalid")
	}
	if err := json.Unmarshal(payload, &claims); err != nil {
		return claims, err
	}
	var rawClaims map[string]any
	if err := json.Unmarshal(payload, &rawClaims); err == nil {
		claims.Raw = rawClaims
	}
	iss := strings.TrimRight(strings.TrimSpace(issuer), "/")
	gotIss := strings.TrimRight(strings.TrimSpace(claims.Iss), "/")
	if gotIss == "" || !strings.EqualFold(gotIss, iss) {
		return claims, fmt.Errorf("id_token iss mismatch")
	}
	if !oidcAudContains(claims.Aud, clientID) {
		return claims, fmt.Errorf("id_token aud mismatch")
	}
	now := time.Now().Unix()
	if claims.Exp == 0 || now > claims.Exp+60 {
		return claims, fmt.Errorf("id_token expired")
	}
	if nonce != "" && claims.Nonce != nonce {
		return claims, fmt.Errorf("id_token nonce mismatch")
	}
	if claims.Sub == "" {
		return claims, fmt.Errorf("id_token missing sub")
	}
	return claims, nil
}

func oidcAudContains(raw json.RawMessage, clientID string) bool {
	clientID = strings.TrimSpace(clientID)
	if clientID == "" || len(raw) == 0 {
		return false
	}
	var one string
	if err := json.Unmarshal(raw, &one); err == nil {
		return one == clientID
	}
	var many []string
	if err := json.Unmarshal(raw, &many); err == nil {
		for _, a := range many {
			if a == clientID {
				return true
			}
		}
	}
	return false
}

// lookupOIDCJWKs returns the candidate verification keys for kid. An unknown
// kid usually means the IdP just rotated its signing key, so the cached JWKS is
// refetched once (rate-limited per URI) before giving up — otherwise logins
// failed for up to the whole cache lifetime after every IdP key rotation. With
// no kid in the header every RSA key is a candidate (map order is random, so
// picking "the first" made multi-key JWKS verification flaky).
func lookupOIDCJWKs(jwksURI, kid string) ([]*rsa.PublicKey, error) {
	keys, err := loadOIDCJWKS(jwksURI, false)
	if err != nil {
		return nil, err
	}
	if kid != "" {
		if k, ok := keys[kid]; ok {
			return []*rsa.PublicKey{k}, nil
		}
		if keys, err = loadOIDCJWKS(jwksURI, true); err != nil {
			return nil, err
		}
		if k, ok := keys[kid]; ok {
			return []*rsa.PublicKey{k}, nil
		}
		return nil, fmt.Errorf("jwks kid not found")
	}
	out := make([]*rsa.PublicKey, 0, len(keys))
	for _, k := range keys {
		out = append(out, k)
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("empty jwks")
	}
	return out, nil
}

// loadOIDCJWKS returns the JWKS for jwksURI from cache, fetching when the cache
// is cold or expired. force bypasses a still-valid cache entry, but at most once
// per oidcJWKSMinRefetchSec so forged kids cannot turn logins into a fetch flood.
func loadOIDCJWKS(jwksURI string, force bool) (map[string]*rsa.PublicKey, error) {
	now := time.Now().Unix()
	jwksCacheMu.Lock()
	if c, ok := jwksCache[jwksURI]; ok && now < c.expiresAt {
		if !force || now-c.fetchedAt < oidcJWKSMinRefetchSec {
			out := c.keys
			jwksCacheMu.Unlock()
			return out, nil
		}
	}
	jwksCacheMu.Unlock()

	client := &http.Client{Timeout: 10 * time.Second}
	resp, err := client.Get(jwksURI)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode != 200 {
		return nil, fmt.Errorf("jwks status %d", resp.StatusCode)
	}
	var doc oidcJWKS
	if err := json.Unmarshal(raw, &doc); err != nil {
		return nil, err
	}
	keys := map[string]*rsa.PublicKey{}
	for _, k := range doc.Keys {
		if !strings.EqualFold(k.Kty, "RSA") {
			continue
		}
		pub, err := jwkToRSAPublic(k)
		if err != nil {
			continue
		}
		id := k.Kid
		if id == "" {
			id = fmt.Sprintf("key-%d", len(keys))
		}
		keys[id] = pub
	}
	if len(keys) == 0 {
		return nil, fmt.Errorf("no RSA keys in jwks")
	}
	jwksCacheMu.Lock()
	jwksCache[jwksURI] = cachedJWKS{keys: keys, expiresAt: now + oidcJWKSCacheSec, fetchedAt: now}
	jwksCacheMu.Unlock()
	return keys, nil
}

func jwkToRSAPublic(k oidcJWK) (*rsa.PublicKey, error) {
	nb, err := base64.RawURLEncoding.DecodeString(k.N)
	if err != nil {
		return nil, err
	}
	eb, err := base64.RawURLEncoding.DecodeString(k.E)
	if err != nil {
		return nil, err
	}
	var eInt int
	for _, b := range eb {
		eInt = eInt<<8 | int(b)
	}
	if eInt == 0 {
		eInt = 65537
	}
	return &rsa.PublicKey{N: new(big.Int).SetBytes(nb), E: eInt}, nil
}
