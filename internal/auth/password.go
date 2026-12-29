package auth

import (
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"fmt"
	"net/netip"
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
		return "", InputError{errors.New("password must be 8-256 bytes")}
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

// limitKey counts IPv6 clients by /64, which one host commonly holds.
func limitKey(ip string) string {
	a, err := netip.ParseAddr(ip)
	if err != nil {
		return ip
	}
	a = a.Unmap().WithZone("")
	if a.Is6() {
		p, _ := a.Prefix(64)
		return p.String()
	}
	return a.String()
}

// Allow reserves one attempt for ip, or reports that it has none left. The
// attempt counts as failed from the start, so guesses sent at the same time
// cannot all pass before the first is judged; Release gives back one that
// did not fail.
func (rl *RateLimiter) Allow(ip string) bool {
	ip = limitKey(ip)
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
	if len(recent) >= rl.maxFail {
		rl.attempts[ip] = recent
		return false
	}
	rl.attempts[ip] = append(recent, now)
	return true
}

// Release gives back the attempt Allow reserved. Earlier failures stay, so
// signing in to one account does not buy more guesses at another.
func (rl *RateLimiter) Release(ip string) {
	ip = limitKey(ip)
	rl.mu.Lock()
	defer rl.mu.Unlock()
	if ts := rl.attempts[ip]; len(ts) > 1 {
		rl.attempts[ip] = ts[:len(ts)-1]
	} else {
		delete(rl.attempts, ip)
	}
}

// AcquireSlot limits parallel Argon2id derivations to prevent memory exhaustion
// without serializing all callers behind a single global mutex.
func (rl *RateLimiter) AcquireSlot() func() {
	rl.sem <- struct{}{}
	return func() { <-rl.sem }
}
