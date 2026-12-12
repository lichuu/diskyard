package auth

import (
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/crypto/argon2"
)

const (
	argonTime    = 2
	argonMemory  = 64 * 1024 // 64 MiB (OWASP recommended)
	argonThreads = 1
	argonKeyLen  = 32
	argonSaltLen = 16
)

// HashPassword produces a standard PHC-formatted Argon2id hash.
func HashPassword(password string) (string, error) {
	if len(password) < 8 || len(password) > 256 {
		return "", errors.New("password must be 8-256 bytes")
	}
	salt := make([]byte, argonSaltLen)
	if _, err := rand.Read(salt); err != nil {
		return "", err
	}
	hash := argon2.IDKey([]byte(password), salt, argonTime, argonMemory, argonThreads, argonKeyLen)
	return fmt.Sprintf("$argon2id$v=%d$m=%d,t=%d,p=%d$%s$%s",
		argon2.Version, argonMemory, argonTime, argonThreads,
		base64.RawStdEncoding.EncodeToString(salt),
		base64.RawStdEncoding.EncodeToString(hash),
	), nil
}

// VerifyPassword checks a password against a PHC Argon2id hash in constant time.
func VerifyPassword(encoded, password string) (bool, error) {
	parts := strings.Split(encoded, "$")
	if len(parts) != 6 || parts[1] != "argon2id" {
		return false, errors.New("unsupported password hash format")
	}
	var mem, t uint32
	var p uint8
	for _, kv := range strings.Split(parts[3], ",") {
		k, v, ok := strings.Cut(kv, "=")
		if !ok {
			return false, errors.New("invalid argon2 parameters")
		}
		n, err := strconv.ParseUint(v, 10, 32)
		if err != nil {
			return false, errors.New("invalid argon2 parameter number")
		}
		switch k {
		case "m":
			mem = uint32(n)
		case "t":
			t = uint32(n)
		case "p":
			p = uint8(n)
		}
	}
	if mem < 8192 || mem > 512*1024 || t < 1 || t > 10 || p < 1 || p > 8 {
		return false, errors.New("argon2 parameters out of safe bounds")
	}
	salt, err := base64.RawStdEncoding.DecodeString(parts[4])
	if err != nil {
		return false, errors.New("invalid salt")
	}
	want, err := base64.RawStdEncoding.DecodeString(parts[5])
	if err != nil {
		return false, errors.New("invalid hash")
	}
	got := argon2.IDKey([]byte(password), salt, t, mem, p, uint32(len(want)))
	return subtle.ConstantTimeCompare(got, want) == 1, nil
}

// RateLimiter implements per-IP sliding-window throttling + bounded concurrency
// semaphore for Argon2id verification, avoiding v1's global loginMu DoS vector.
type RateLimiter struct {
	mu       sync.Mutex
	attempts map[string][]time.Time
	sem      chan struct{}
	maxFail  int
	window   time.Duration
}

func NewRateLimiter(maxFail int, window time.Duration, maxConcurrent int) *RateLimiter {
	if maxConcurrent <= 0 {
		maxConcurrent = 4
	}
	return &RateLimiter{
		attempts: make(map[string][]time.Time),
		sem:      make(chan struct{}, maxConcurrent),
		maxFail:  maxFail,
		window:   window,
	}
}

func (rl *RateLimiter) Allow(ip string) bool {
	now := time.Now()
	rl.mu.Lock()
	defer rl.mu.Unlock()
	if len(rl.attempts) > 4096 {
		for k, ts := range rl.attempts {
			if len(ts) == 0 || now.Sub(ts[len(ts)-1]) > rl.window {
				delete(rl.attempts, k)
			}
		}
	}
	recent := rl.attempts[ip][:0]
	for _, t := range rl.attempts[ip] {
		if now.Sub(t) < rl.window {
			recent = append(recent, t)
		}
	}
	rl.attempts[ip] = recent
	return len(recent) < rl.maxFail
}

func (rl *RateLimiter) RecordFailure(ip string) {
	rl.mu.Lock()
	defer rl.mu.Unlock()
	rl.attempts[ip] = append(rl.attempts[ip], time.Now())
}

func (rl *RateLimiter) Reset(ip string) {
	rl.mu.Lock()
	defer rl.mu.Unlock()
	delete(rl.attempts, ip)
}

// AcquireSlot limits parallel Argon2id derivations to prevent memory exhaustion
// without serializing all callers behind a single global mutex.
func (rl *RateLimiter) AcquireSlot() func() {
	rl.sem <- struct{}{}
	return func() { <-rl.sem }
}
