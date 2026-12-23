package modelauth

import (
	"context"
	"crypto"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"math/big"
	"strings"
	"time"
)

type identity struct {
	Issuer          string          `json:"iss"`
	Subject         string          `json:"sub"`
	Audience        json.RawMessage `json:"aud"`
	AuthorizedParty string          `json:"azp"`
	Nonce           string          `json:"nonce"`
	Expires         int64           `json:"exp"`
	Email           string          `json:"email"`
}

func (m *Manager) verifyIdentity(ctx context.Context, token, audience, nonce string) (identity, error) {
	invalid := errors.New("OpenAI returned an invalid identity token")
	var claims identity
	parts := strings.Split(token, ".")
	if len(parts) != 3 || len(token) > 32<<10 {
		return claims, invalid
	}
	decode := base64.RawURLEncoding.DecodeString
	header, err := decode(parts[0])
	var algorithm struct {
		Name  string `json:"alg"`
		KeyID string `json:"kid"`
	}
	if err != nil || json.Unmarshal(header, &algorithm) != nil || algorithm.Name != "RS256" || algorithm.KeyID == "" {
		return claims, invalid
	}
	signature, err := decode(parts[2])
	if err != nil {
		return claims, invalid
	}

	var jwks struct {
		Keys []struct {
			ID                  string `json:"kid"`
			Kty, N, E, Alg, Use string
		}
	}
	// OpenAI publishes its signing keys at this fixed issuer endpoint.
	if err := m.readJSON(ctx, "GET", m.issuer+"/.well-known/jwks.json", "", nil, "", &jwks); err != nil {
		return claims, err
	}
	digest := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	valid := false
	for _, key := range jwks.Keys {
		if key.ID != algorithm.KeyID || key.Kty != "RSA" || (key.Alg != "" && key.Alg != "RS256") || (key.Use != "" && key.Use != "sig") {
			continue
		}
		modulus, nErr := decode(key.N)
		exponent, eErr := decode(key.E)
		if nErr != nil || eErr != nil || len(modulus) < 256 || len(modulus) > 1024 || len(exponent) == 0 || len(exponent) > 4 {
			continue
		}
		e := new(big.Int).SetBytes(exponent).Int64()
		if e < 3 || e > 1<<31-1 || e%2 == 0 {
			continue
		}
		pub := &rsa.PublicKey{N: new(big.Int).SetBytes(modulus), E: int(e)}
		if rsa.VerifyPKCS1v15(pub, crypto.SHA256, digest[:], signature) == nil {
			valid = true
			break
		}
	}
	if !valid {
		return claims, invalid
	}
	payload, err := decode(parts[1])
	if err != nil || json.Unmarshal(payload, &claims) != nil || claims.Issuer != m.issuer ||
		claims.Subject == "" || claims.Expires <= time.Now().Unix() ||
		subtle.ConstantTimeCompare([]byte(claims.Nonce), []byte(nonce)) != 1 {
		return identity{}, invalid
	}
	var audienceList []string
	var only string
	if json.Unmarshal(claims.Audience, &only) == nil {
		audienceList = []string{only}
	} else if json.Unmarshal(claims.Audience, &audienceList) != nil {
		return identity{}, invalid
	}
	if !contains(audienceList, audience) || (len(audienceList) > 1 && claims.AuthorizedParty == "") ||
		(claims.AuthorizedParty != "" && claims.AuthorizedParty != audience) {
		return identity{}, invalid
	}
	return claims, nil
}
