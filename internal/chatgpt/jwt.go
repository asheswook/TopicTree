package chatgpt

import (
	"context"
	"crypto"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"slices"
	"strings"
	"time"
)

// idClaims are the id_token claims Login and refresh check.
type idClaims struct {
	Issuer   string          `json:"iss"`
	Subject  string          `json:"sub"`
	Audience json.RawMessage `json:"aud"`
	Expires  float64         `json:"exp"`
	Nonce    string          `json:"nonce"`
	Email    string          `json:"email"`
}

func (c idClaims) audiences() []string {
	var one string
	if json.Unmarshal(c.Audience, &one) == nil {
		return []string{one}
	}
	var many []string
	_ = json.Unmarshal(c.Audience, &many) // a malformed aud matches nothing
	return many
}

// verifyIDToken checks an RS256 id_token against the issuer's JWKS: the
// signature, iss, aud (clientID), exp and sub. The nonce is the caller's to
// check.
func (c *Client) verifyIDToken(ctx context.Context, token, clientID string) (idClaims, error) {
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return idClaims{}, errors.New("id_token is not a JWS")
	}
	var header struct {
		Alg string `json:"alg"`
		Kid string `json:"kid"`
	}
	if err := decodeSegment(parts[0], &header); err != nil {
		return idClaims{}, fmt.Errorf("id_token header: %w", err)
	}
	if header.Alg != "RS256" {
		return idClaims{}, fmt.Errorf("id_token alg %q: want RS256", header.Alg)
	}
	sig, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil {
		return idClaims{}, fmt.Errorf("id_token signature: %w", err)
	}
	keys, err := c.jwks(ctx)
	if err != nil {
		return idClaims{}, err
	}
	sum := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	verified := false
	for _, k := range keys {
		if header.Kid != "" && k.kid != header.Kid {
			continue
		}
		if rsa.VerifyPKCS1v15(k.key, crypto.SHA256, sum[:], sig) == nil {
			verified = true
			break
		}
	}
	if !verified {
		return idClaims{}, errors.New("id_token signature does not verify")
	}
	var claims idClaims
	if err := decodeSegment(parts[1], &claims); err != nil {
		return idClaims{}, fmt.Errorf("id_token claims: %w", err)
	}
	switch {
	case claims.Issuer != c.issuer():
		return idClaims{}, fmt.Errorf("id_token iss %q: want %q", claims.Issuer, c.issuer())
	case !slices.Contains(claims.audiences(), clientID):
		return idClaims{}, errors.New("id_token aud does not name the client")
	case claims.Expires == 0 || time.Unix(int64(claims.Expires), 0).Before(c.now()):
		return idClaims{}, errors.New("id_token expired")
	case claims.Subject == "":
		return idClaims{}, errors.New("id_token has no sub")
	}
	return claims, nil
}

func decodeSegment(seg string, v any) error {
	data, err := base64.RawURLEncoding.DecodeString(seg)
	if err != nil {
		return err
	}
	return json.Unmarshal(data, v)
}

type jwk struct {
	kid string
	key *rsa.PublicKey
}

// jwks fetches the issuer's RSA signing keys.
func (c *Client) jwks(ctx context.Context) ([]jwk, error) {
	var set struct {
		Keys []struct {
			Kty, Kid, Use, N, E string
		} `json:"keys"`
	}
	if err := c.getJSON(ctx, c.issuer()+"/.well-known/jwks.json", &set); err != nil {
		return nil, fmt.Errorf("jwks: %w", err)
	}
	var out []jwk
	for _, k := range set.Keys {
		if k.Kty != "RSA" || (k.Use != "" && k.Use != "sig") {
			continue
		}
		n, err1 := base64.RawURLEncoding.DecodeString(k.N)
		e, err2 := base64.RawURLEncoding.DecodeString(k.E)
		if err1 != nil || err2 != nil || len(e) > 4 {
			continue
		}
		out = append(out, jwk{kid: k.Kid, key: &rsa.PublicKey{N: new(big.Int).SetBytes(n), E: int(new(big.Int).SetBytes(e).Int64())}})
	}
	if len(out) == 0 {
		return nil, errors.New("jwks: no RSA signing keys")
	}
	return out, nil
}
