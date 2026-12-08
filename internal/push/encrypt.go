package push

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/ecdh"
	"crypto/hkdf"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
)

const (
	// recordSize is the aes128gcm record size: one record holds the whole
	// message, so this is also the most the body may be.
	recordSize = 4096
	// headerSize is salt (16), rs (4), idlen (1) and the 65-byte key.
	headerSize = 16 + 4 + 1 + 65
	// MaxPlaintext is the most one message can carry (RFC 8291 section
	// 4): 4096 minus the header, the 16-byte tag and the padding delimiter.
	MaxPlaintext = recordSize - headerSize - 16 - 1
)

// Encrypt encrypts plaintext for the browser whose subscription keys are
// uaPublic (the p256dh point) and authSecret (auth), as RFC 8291 says, with
// a fresh ephemeral key and salt. The result is the request body, sent with
// "Content-Encoding: aes128gcm".
func Encrypt(plaintext, uaPublic, authSecret []byte) ([]byte, error) {
	eph, err := ecdh.P256().GenerateKey(rand.Reader)
	if err != nil {
		return nil, err
	}
	salt := make([]byte, 16)
	if _, err := rand.Read(salt); err != nil {
		return nil, err
	}
	return encrypt(plaintext, uaPublic, authSecret, eph, salt)
}

// encrypt is Encrypt with the ephemeral key and salt given, so the test
// vector of RFC 8291 Appendix A can be checked exactly.
func encrypt(plaintext, uaPublic, authSecret []byte, eph *ecdh.PrivateKey, salt []byte) ([]byte, error) {
	if len(plaintext) > MaxPlaintext {
		return nil, fmt.Errorf("the message is %d bytes, more than the %d one Web Push message can carry", len(plaintext), MaxPlaintext)
	}
	if len(salt) != 16 {
		return nil, errors.New("the salt must be 16 bytes")
	}
	if len(authSecret) != 16 {
		return nil, errors.New("the auth secret must be 16 bytes")
	}
	ua, err := ecdh.P256().NewPublicKey(uaPublic)
	if err != nil {
		return nil, errors.New("the subscription's p256dh key is not a P-256 point")
	}
	secret, err := eph.ECDH(ua)
	if err != nil {
		return nil, err
	}
	cek, nonce, err := deriveKeys(secret, authSecret, uaPublic, eph.PublicKey().Bytes(), salt)
	if err != nil {
		return nil, err
	}
	block, err := aes.NewCipher(cek)
	if err != nil {
		return nil, err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	// One record, the last, so the padding delimiter is 0x02 and no
	// padding follows.
	padded := append(append(make([]byte, 0, len(plaintext)+1), plaintext...), 0x02)

	body := make([]byte, 0, headerSize+len(padded)+gcm.Overhead())
	body = append(body, salt...)
	body = binary.BigEndian.AppendUint32(body, recordSize)
	asPublic := eph.PublicKey().Bytes()
	body = append(body, byte(len(asPublic)))
	body = append(body, asPublic...)
	return gcm.Seal(body, nonce, padded, nil), nil
}

// deriveKeys works out the content encryption key and nonce (RFC 8291
// section 3.4 and RFC 8188 section 2.2).
func deriveKeys(ecdhSecret, authSecret, uaPublic, asPublic, salt []byte) (cek, nonce []byte, err error) {
	// PRK_key = HMAC-SHA-256(auth_secret, ecdh_secret)
	prkKey, err := hkdf.Extract(sha256.New, ecdhSecret, authSecret)
	if err != nil {
		return nil, nil, err
	}
	// IKM = HKDF-Expand(PRK_key, "WebPush: info" || 0x00 || ua_public || as_public, 32)
	keyInfo := "WebPush: info\x00" + string(uaPublic) + string(asPublic)
	ikm, err := hkdf.Expand(sha256.New, prkKey, keyInfo, 32)
	if err != nil {
		return nil, nil, err
	}
	prk, err := hkdf.Extract(sha256.New, ikm, salt)
	if err != nil {
		return nil, nil, err
	}
	cek, err = hkdf.Expand(sha256.New, prk, "Content-Encoding: aes128gcm\x00", 16)
	if err != nil {
		return nil, nil, err
	}
	nonce, err = hkdf.Expand(sha256.New, prk, "Content-Encoding: nonce\x00", 12)
	return cek, nonce, err
}
