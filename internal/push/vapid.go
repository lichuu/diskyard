package push

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"time"
)

// TokenLifetime is how far ahead a VAPID token expires. RFC 8292 allows up
// to 24 hours; 12 keeps clear of clock differences.
const TokenLifetime = 12 * time.Hour

// b64 is base64url without padding, as Web Push uses everywhere.
var b64 = base64.RawURLEncoding

// Key is the server's VAPID key pair (ECDSA P-256). The browser is given
// the public key when it subscribes and accepts only messages signed with
// the private key.
type Key struct {
	priv *ecdsa.PrivateKey
	pub  []byte // uncompressed point, 65 bytes
}

// GenerateKey makes a new key pair.
func GenerateKey() (*Key, error) {
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, err
	}
	return newKey(priv)
}

func newKey(priv *ecdsa.PrivateKey) (*Key, error) {
	pub, err := priv.PublicKey.ECDH()
	if err != nil {
		return nil, err
	}
	return &Key{priv: priv, pub: pub.Bytes()}, nil
}

// ParseKey reads a key written by MarshalPEM: a PKCS #8 "PRIVATE KEY" block
// holding a P-256 key. Errors never contain the key.
func ParseKey(data []byte) (*Key, error) {
	block, rest := pem.Decode(data)
	if block == nil || block.Type != "PRIVATE KEY" {
		return nil, errors.New("it does not hold a PEM \"PRIVATE KEY\" block")
	}
	if len(bytes.TrimSpace(rest)) != 0 {
		return nil, errors.New("it holds more than one PEM block")
	}
	k, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	if err != nil {
		return nil, errors.New("its PEM block is not a PKCS #8 private key")
	}
	priv, ok := k.(*ecdsa.PrivateKey)
	if !ok || priv.Curve != elliptic.P256() {
		return nil, errors.New("it does not hold an ECDSA P-256 key")
	}
	return newKey(priv)
}

// MarshalPEM writes the private key as a PKCS #8 PEM block, readable with
// openssl.
func (k *Key) MarshalPEM() ([]byte, error) {
	der, err := x509.MarshalPKCS8PrivateKey(k.priv)
	if err != nil {
		return nil, err
	}
	return pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}), nil
}

// PublicKey is the public key as the browser wants it for
// applicationServerKey: the uncompressed point, base64url without padding.
func (k *Key) PublicKey() string { return b64.EncodeToString(k.pub) }

// Token signs a VAPID JWT (ES256) for the push service at aud, an origin
// such as "https://fcm.googleapis.com", expiring at exp, with sub as the
// contact.
func (k *Key) Token(aud, sub string, exp time.Time) (string, error) {
	header := b64.EncodeToString([]byte(`{"typ":"JWT","alg":"ES256"}`))
	claims, err := json.Marshal(struct {
		Aud string `json:"aud"`
		Exp int64  `json:"exp"`
		Sub string `json:"sub"`
	}{aud, exp.Unix(), sub})
	if err != nil {
		return "", err
	}
	input := header + "." + b64.EncodeToString(claims)
	sum := sha256.Sum256([]byte(input))
	r, s, err := ecdsa.Sign(rand.Reader, k.priv, sum[:])
	if err != nil {
		return "", err
	}
	// JWS wants the raw r || s, 32 bytes each, not ASN.1.
	sig := make([]byte, 64)
	r.FillBytes(sig[:32])
	s.FillBytes(sig[32:])
	return input + "." + b64.EncodeToString(sig), nil
}

// Authorization is the header value of RFC 8292 section 3: "vapid t=<JWT>,
// k=<public key>".
func (k *Key) Authorization(aud, sub string, exp time.Time) (string, error) {
	t, err := k.Token(aud, sub, exp)
	if err != nil {
		return "", fmt.Errorf("could not sign the VAPID token: %w", err)
	}
	return "vapid t=" + t + ", k=" + k.PublicKey(), nil
}
