package heartbeat

import (
	"errors"
	"fmt"
	"path/filepath"
	"regexp"
	"time"

	"diskyard/internal/fileutil"
)

// Config is the top-level "heartbeat" block: diskyard itself reports its
// overall health to a monitor every few minutes, so a dead diskyard (or a
// dead host) shows there as a missed heartbeat.
//
//	"heartbeat": {"kind": "gatus", "url_file": "/etc/diskyard/heartbeat.url",
//	              "token_file": "/etc/diskyard/heartbeat.token",
//	              "endpoint": "nas_diskyard", "interval_minutes": 5}
type Config struct {
	// Kind is gatus, healthchecks or uptime-kuma.
	Kind string `json:"kind"`
	// URLFile holds the URL: the Gatus base URL, the Healthchecks.io ping
	// URL or the Uptime Kuma push URL. A secret, so it lives in a root-only
	// file (mode 0600), read at every push.
	URLFile string `json:"url_file"`
	// TokenFile holds the Gatus external-endpoint token (gatus only).
	TokenFile string `json:"token_file,omitempty"`
	// Endpoint is the Gatus external endpoint's key (gatus only).
	Endpoint string `json:"endpoint,omitempty"`
	// IntervalMinutes is how often to push: absent or 0 means 5; 1 to 1440.
	IntervalMinutes int `json:"interval_minutes,omitempty"`
	// FailOnDegraded reports a degraded health as a failure. Off (the
	// default), degraded is a success whose message names the problems;
	// failed is always a failure.
	FailOnDegraded bool `json:"fail_on_degraded,omitempty"`
}

// DefaultInterval is how often diskyard pushes without interval_minutes.
const DefaultInterval = 5 * time.Minute

var endpointRe = regexp.MustCompile(`^[A-Za-z0-9._-]{1,128}$`)

func checkFile(label, p string) error {
	if !filepath.IsAbs(p) || filepath.Clean(p) != p {
		return fmt.Errorf("config: heartbeat %s must be a clean absolute path, got %q", label, p)
	}
	return nil
}

// Validate checks the shape of the block. It reads no file: a missing or
// loose one shows when pushing.
func (c Config) Validate() error {
	switch c.Kind {
	case KindGatus, KindHealthchecks, KindUptimeKuma:
	default:
		return fmt.Errorf("config: heartbeat kind must be gatus, healthchecks or uptime-kuma, got %q", c.Kind)
	}
	if c.URLFile == "" {
		return errors.New("config: heartbeat url_file is required: a root-only file (mode 0600) holding the URL to push to")
	}
	if err := checkFile("url_file", c.URLFile); err != nil {
		return err
	}
	if c.Kind == KindGatus {
		if c.TokenFile == "" {
			return errors.New("config: heartbeat token_file is required for gatus: a root-only file holding the external endpoint's token")
		}
		if err := checkFile("token_file", c.TokenFile); err != nil {
			return err
		}
		if !endpointRe.MatchString(c.Endpoint) {
			return fmt.Errorf("config: heartbeat endpoint must be the Gatus endpoint key, 1-128 of A-Z a-z 0-9 . _ -, got %q", c.Endpoint)
		}
	} else if c.TokenFile != "" || c.Endpoint != "" {
		return fmt.Errorf("config: heartbeat token_file and endpoint are for gatus only; %s takes the whole URL in url_file", c.Kind)
	}
	if c.IntervalMinutes < 0 || c.IntervalMinutes > 1440 {
		return fmt.Errorf("config: heartbeat interval_minutes must be between 1 and 1440 (absent means 5), got %d", c.IntervalMinutes)
	}
	return nil
}

// Interval is how often to push.
func (c Config) Interval() time.Duration {
	if c.IntervalMinutes <= 0 {
		return DefaultInterval
	}
	return time.Duration(c.IntervalMinutes) * time.Minute
}

// Target reads the secret files and returns where to push. Errors name the
// files, never what they hold.
func (c Config) Target() (*Target, error) {
	raw, err := fileutil.ReadSecret("url_file", c.URLFile)
	if err != nil {
		return nil, err
	}
	if err := CheckURL(raw); err != nil {
		return nil, fmt.Errorf("the URL in %s %s", c.URLFile, err.Error())
	}
	t := &Target{Kind: c.Kind, URL: raw, Endpoint: c.Endpoint}
	if c.Kind == KindGatus {
		if t.Token, err = fileutil.ReadSecret("token_file", c.TokenFile); err != nil {
			return nil, err
		}
	}
	return t, nil
}
