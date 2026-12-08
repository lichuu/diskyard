package fileutil

import (
	"fmt"
	"io"
	"os"
	"strings"
)

// ReadSecret reads a secret file: a regular file of at most 4 KiB that group
// and others cannot read, as for the OIDC client secret. Surrounding white
// space is dropped and an empty file is an error. Errors name label and the
// path, never the content.
func ReadSecret(label, path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", fmt.Errorf("%s: %w", label, err)
	}
	defer func() { _ = f.Close() }() // read-only; nothing to lose on close
	fi, err := f.Stat()
	if err != nil {
		return "", fmt.Errorf("%s: %w", label, err)
	}
	if !fi.Mode().IsRegular() {
		return "", fmt.Errorf("%s %s is not a regular file", label, path)
	}
	if fi.Mode().Perm()&0o077 != 0 {
		return "", fmt.Errorf("%s %s is readable by group or others (mode %04o); run chmod 600 on it", label, path, fi.Mode().Perm())
	}
	data, err := io.ReadAll(io.LimitReader(f, 4097))
	if err != nil {
		return "", fmt.Errorf("%s: %w", label, err)
	}
	if len(data) > 4096 {
		return "", fmt.Errorf("%s %s is larger than 4 KiB", label, path)
	}
	s := strings.TrimSpace(string(data))
	if s == "" {
		return "", fmt.Errorf("%s %s is empty", label, path)
	}
	return s, nil
}
