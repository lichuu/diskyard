package web

import (
	"crypto/pbkdf2"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"fmt"
	"strconv"
	"strings"
)

// PasswordActor is who a session signed in with the admin password acts
// as, in the audit log and as the approver of the apps it connects.
const PasswordActor = "admin"

const (
	hashScheme     = "pbkdf2-sha256"
	hashIterations = 600000
	saltLen        = 16
	keyLen         = 32
)

// HashPassword returns pbkdf2-sha256$<iterations>$<salt b64>$<hash b64>.
func HashPassword(password string) (string, error) {
	salt := make([]byte, saltLen)
	if _, err := rand.Read(salt); err != nil {
		return "", err
	}
	key, err := pbkdf2.Key(sha256.New, password, salt, hashIterations, keyLen)
	if err != nil {
		return "", err
	}
	b64 := base64.RawStdEncoding
	return fmt.Sprintf("%s$%d$%s$%s", hashScheme, hashIterations, b64.EncodeToString(salt), b64.EncodeToString(key)), nil
}

// CheckPassword reports whether password matches a hash made by HashPassword.
// A malformed hash is an error, not a mismatch, so a broken config is noticed.
func CheckPassword(hash, password string) (bool, error) {
	parts := strings.Split(hash, "$")
	if len(parts) != 4 || parts[0] != hashScheme {
		return false, errors.New("admin password hash is not in pbkdf2-sha256 format")
	}
	iter, err := strconv.Atoi(parts[1])
	// The lower bound stops a hand-edited config from quietly weakening the
	// hash; the upper bound stops it from making every login hang.
	if err != nil || iter < 100000 || iter > 10000000 {
		return false, errors.New("admin password hash has an unusable iteration count")
	}
	b64 := base64.RawStdEncoding
	salt, err1 := b64.DecodeString(parts[2])
	want, err2 := b64.DecodeString(parts[3])
	if err1 != nil || err2 != nil || len(salt) < 8 || len(want) < 16 {
		return false, errors.New("admin password hash is damaged")
	}
	got, err := pbkdf2.Key(sha256.New, password, salt, iter, len(want))
	if err != nil {
		return false, err
	}
	return subtle.ConstantTimeCompare(got, want) == 1, nil
}
