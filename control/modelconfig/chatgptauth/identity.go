package chatgptauth

import (
	"context"
	"crypto"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"math/big"
	"net/http"
	"slices"
	"strings"
)

func fetchJSON(ctx context.Context, client *http.Client, target string, dst any) error {
	resp, err := request(ctx, client, target, nil)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return errors.New("ChatGPT issuer metadata unavailable")
	}
	return json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(dst)
}

var errInvalidIDToken = errors.New("invalid ChatGPT ID token")

func (m *Manager) verifyID(ctx context.Context, client *http.Client, token, id, nonce string) (string, error) {
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return "", errInvalidIDToken
	}
	decode := base64.RawURLEncoding.DecodeString
	header, err := decode(parts[0])
	var h struct{ Alg, Kid string }
	if err != nil || json.Unmarshal(header, &h) != nil || h.Alg != "RS256" || h.Kid == "" {
		return "", errInvalidIDToken
	}
	var keys struct {
		Keys []struct{ Kty, Alg, Use, Kid, N, E string }
	}
	if err = fetchJSON(ctx, client, m.issuer+"/.well-known/jwks.json", &keys); err != nil {
		return "", err
	}
	var key *rsa.PublicKey
	for _, k := range keys.Keys {
		if k.Kid != h.Kid {
			continue
		}
		n, nerr := decode(k.N)
		e, eerr := decode(k.E)
		if key != nil || k.Kty != "RSA" || (k.Alg != "" && k.Alg != "RS256") || (k.Use != "" && k.Use != "sig") || nerr != nil || eerr != nil || len(e) > 4 {
			return "", errInvalidIDToken
		}
		key = &rsa.PublicKey{N: new(big.Int).SetBytes(n), E: int(new(big.Int).SetBytes(e).Int64())}
	}
	sig, err := decode(parts[2])
	digest := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	if key == nil || key.N.BitLen() < 2048 || err != nil || rsa.VerifyPKCS1v15(key, crypto.SHA256, digest[:], sig) != nil {
		return "", errInvalidIDToken
	}
	var claims struct {
		Iss, Sub, Nonce, Azp string
		Exp, Iat, Nbf        int64
		Aud                  json.RawMessage
	}
	raw, err := decode(parts[1])
	now := m.now().Unix()
	if err != nil || json.Unmarshal(raw, &claims) != nil || claims.Iss != m.issuer || strings.TrimSpace(claims.Sub) == "" || claims.Exp <= now || claims.Iat > now+5 || claims.Nbf > now+5 || (nonce != "" && claims.Nonce != nonce) || (claims.Azp != "" && claims.Azp != id) {
		return "", errInvalidIDToken
	}
	var audience string
	var audiences []string
	if json.Unmarshal(claims.Aud, &audience) != nil || audience != id {
		if json.Unmarshal(claims.Aud, &audiences) != nil || !slices.Contains(audiences, id) || (len(audiences) > 1 && claims.Azp != id) {
			return "", errInvalidIDToken
		}
	}
	return claims.Sub, nil
}
