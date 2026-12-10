package system

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"diskyard/internal/alert"
	"diskyard/internal/fileutil"
	"diskyard/internal/heartbeat"
	"diskyard/internal/model"
	"diskyard/internal/push"
)

// Config is the site-specific part of an install. Nothing about a particular
// host is compiled in; it all comes from this file.
type Config struct {
	// Listen is the address the web UI is served on. Keep it on loopback and
	// put a TLS-terminating reverse proxy in front, or set TLSCert and
	// TLSKey and listen where browsers can reach it.
	Listen string `json:"listen"`
	// ShareRoots are the only directories shares may live in.
	ShareRoots []string `json:"share_roots"`
	// StateFile is where the share definitions are stored.
	StateFile string `json:"state_file"`
	// SambaInclude is the generated file; SambaMain must include it.
	SambaInclude string `json:"samba_include"`
	SambaMain    string `json:"samba_main"`
	// NFSExports is the generated exports file, read by exportfs from
	// /etc/exports.d.
	NFSExports string `json:"nfs_exports"`
	// AdminPasswordHash is written by "diskyard passwd".
	AdminPasswordHash string `json:"admin_password_hash"`
	// SecureCookies marks the session cookie HTTPS-only. Turn it off only for
	// plain-HTTP testing on loopback.
	SecureCookies bool `json:"secure_cookies"`
	// ShareHost is the host people type before a share's name, such as
	// "nas" or "files.example.com". Empty means the machine's own host
	// name, which diskyard reads from the host.
	ShareHost string `json:"share_host,omitempty"`
	// OIDC, when set, offers single sign-on through an OpenID provider.
	OIDC *OIDCConfig `json:"oidc,omitempty"`
	// Backups are the backups whose state diskyard reports (internal/backup).
	// A restic entry with a job is also run by diskyard (internal/job).
	Backups []BackupConfig `json:"backups,omitempty"`
	// Maintenance schedules pool maintenance: ZFS scrubs, md checks,
	// SnapRAID syncs and scrubs (internal/maint). Every pool offers its
	// operations by hand without an entry.
	Maintenance []MaintenanceConfig `json:"maintenance,omitempty"`
	// Snapshots schedules the snapshots of shares whose folder is a ZFS
	// dataset or Btrfs subvolume of its own, with how many of each period
	// to keep (see DESIGN.md, "Datasets, limits and snapshots").
	Snapshots []SnapshotConfig `json:"snapshots,omitempty"`
	// Mirrors keep a copy of a share's folder at a cloud provider with
	// rclone (internal/mirror), run by diskyard-mirror@.service.
	Mirrors []MirrorConfig `json:"mirrors,omitempty"`
	// RcloneConfig is root's rclone config file, when it is not where
	// rclone looks by itself (~/.config/rclone/rclone.conf). diskyard only
	// ever reads it through rclone; it never writes it.
	RcloneConfig string `json:"rclone_config,omitempty"`
	// Replications send a share's snapshots to another pool or another
	// server (see DESIGN.md, "Replication to another server").
	Replications []ReplicationConfig `json:"replications,omitempty"`
	// Alerts, when set, sends problems to webhooks or email
	// (internal/alert). Only "diskyard serve" sends them.
	Alerts *alert.Config `json:"alerts,omitempty"`
	// Heartbeat, when set, pushes diskyard's overall health to a monitor
	// (Gatus, Healthchecks.io or Uptime Kuma) every few minutes, so a dead
	// diskyard shows there as a missed heartbeat (internal/heartbeat). Only
	// "diskyard serve" sends it.
	Heartbeat *heartbeat.Config `json:"heartbeat,omitempty"`
	// Push tunes Web Push notifications to browsers and the installed app
	// (internal/push). Optional: notifications work without it.
	Push *push.Config `json:"push,omitempty"`
	// MCPAllowChanges offers the changing MCP tools over HTTP (POST /mcp) to
	// admin API keys. Off, every key gets the read-only tools only. The
	// stdio server ("diskyard mcp") has its own --allow-changes flag.
	MCPAllowChanges bool `json:"mcp_allow_changes"`
	// TrustedProxies are the reverse proxies (addresses or networks) whose
	// X-Forwarded-For header names the client in sign-in log lines. Empty,
	// the header is ignored and the client is the connection's peer.
	TrustedProxies []string `json:"trusted_proxies,omitempty"`
	// PublicURL is the address people and programs reach diskyard at, such
	// as https://shares.example.com, through the reverse proxy. It names
	// diskyard to OAuth clients (the issuer and the resources), so OAuth
	// for MCP clients is on only when it is known: from this field, or
	// failing that from oidc.redirect_url.
	PublicURL string `json:"public_url,omitempty"`
	// TLSCert and TLSKey, both set, make serve answer HTTPS on listen with
	// this certificate and key (PEM files), so no reverse proxy is needed.
	// The key must not be readable by group or others. Both are read again
	// when they change, so a renewal needs no restart.
	TLSCert string `json:"tls_cert,omitempty"`
	TLSKey  string `json:"tls_key,omitempty"`
}

// TLS reports whether serve answers HTTPS itself.
func (c *Config) TLS() bool { return c.TLSCert != "" && c.TLSKey != "" }

func (c *Config) validateTLS() error {
	switch {
	case c.TLSCert == "" && c.TLSKey == "":
		return nil
	case c.TLSKey == "":
		return errors.New("config: tls_cert is set but tls_key is not; set tls_key to the certificate's private key file, or remove tls_cert to serve plain HTTP")
	case c.TLSCert == "":
		return errors.New("config: tls_key is set but tls_cert is not; set tls_cert to the certificate file (with its chain), or remove tls_key to serve plain HTTP")
	}
	for label, p := range map[string]string{"tls_cert": c.TLSCert, "tls_key": c.TLSKey} {
		if !filepath.IsAbs(p) || filepath.Clean(p) != p {
			return fmt.Errorf("config: %s must be a clean absolute path, got %q", label, p)
		}
	}
	return nil
}

// publicPathRe is what the path of public_url may hold: the characters of a
// plain URL path, none that the web server's route patterns treat
// specially.
var publicPathRe = regexp.MustCompile(`^(/[A-Za-z0-9._~-]+)*$`)

// checkPublicURL accepts an absolute https URL (http only to this machine)
// without query, fragment or credentials, whose path is plain; it returns
// it without a trailing slash.
func checkPublicURL(label, raw string) (string, error) {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || strings.Contains(raw, "#") || u.User != nil || u.Opaque != "" {
		return "", fmt.Errorf("config: %s %q must be an absolute URL without query, fragment or credentials", label, raw)
	}
	switch u.Scheme {
	case "https":
	case "http":
		if !IsLoopbackHost(u.Hostname()) {
			return "", fmt.Errorf("config: %s %q must use https (plain http is allowed only for localhost)", label, raw)
		}
	default:
		return "", fmt.Errorf("config: %s %q must be an https URL", label, raw)
	}
	path := strings.TrimSuffix(u.Path, "/")
	if !publicPathRe.MatchString(path) || u.RawPath != "" || strings.Contains(path+"/", "/./") || strings.Contains(path+"/", "/../") {
		return "", fmt.Errorf("config: %s %q may hold only letters, digits, dot, dash, underscore and tilde in its path", label, raw)
	}
	return strings.ToLower(u.Scheme) + "://" + strings.ToLower(u.Host) + path, nil
}

// PublicBase is the public address without a trailing slash: public_url,
// or the part of oidc.redirect_url before /api/oidc/callback, or "" when
// neither is set (and OAuth is then off).
func (c *Config) PublicBase() string {
	if c.PublicURL != "" {
		base, err := checkPublicURL("public_url", c.PublicURL)
		if err != nil {
			return ""
		}
		return base
	}
	if c.OIDC != nil && strings.HasSuffix(c.OIDC.RedirectURL, oidcCallbackPath) {
		base, err := checkPublicURL("oidc redirect_url", strings.TrimSuffix(c.OIDC.RedirectURL, oidcCallbackPath))
		if err == nil {
			return base
		}
	}
	return ""
}

// OIDCConfig describes the OpenID Connect provider used for single sign-on.
type OIDCConfig struct {
	// Name labels the sign-in button.
	Name     string `json:"name,omitempty"`
	Issuer   string `json:"issuer"`
	ClientID string `json:"client_id"`
	// ClientSecretFile holds the client secret, kept out of this file so the
	// config can be shown or copied without leaking it. Empty means a public
	// client, protected by PKCE alone.
	ClientSecretFile string `json:"client_secret_file,omitempty"`
	RedirectURL      string `json:"redirect_url"`
	// A provider account becomes admin only if it matches one of these.
	AllowedSubjects []string `json:"allowed_subjects"`
	AllowedEmails   []string `json:"allowed_emails"`
	AllowedGroups   []string `json:"allowed_groups"`
	// A provider account on none of the lists above that matches one of
	// these becomes a viewer: it may look at everything and change nothing.
	ViewerSubjects []string `json:"viewer_subjects,omitempty"`
	ViewerEmails   []string `json:"viewer_emails,omitempty"`
	ViewerGroups   []string `json:"viewer_groups,omitempty"`
	// A provider account on none of the lists above that matches one of
	// these becomes a member: it may only manage the password of the share
	// account that is its own.
	MemberSubjects []string `json:"member_subjects,omitempty"`
	MemberEmails   []string `json:"member_emails,omitempty"`
	MemberGroups   []string `json:"member_groups,omitempty"`
	// DisablePassword turns password sign-in off, leaving only the provider.
	DisablePassword bool `json:"disable_password"`
}

const oidcCallbackPath = "/api/oidc/callback"

// HasAdminList reports whether any provider account can become admin.
func (o *OIDCConfig) HasAdminList() bool {
	return len(o.AllowedSubjects)+len(o.AllowedEmails)+len(o.AllowedGroups) > 0
}

// DisplayName is the provider's label, with a default.
func (o *OIDCConfig) DisplayName() string {
	if o.Name == "" {
		return "single sign-on"
	}
	return o.Name
}

// checkProviderURL accepts https, or plain http only to this machine, where
// nothing on the network can read or alter the exchange.
func checkProviderURL(label, raw string) (*url.URL, error) {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || u.RawQuery != "" || u.Fragment != "" || u.User != nil {
		return nil, fmt.Errorf("config: oidc %s %q must be an absolute URL without query, fragment or credentials", label, raw)
	}
	switch u.Scheme {
	case "https":
	case "http":
		if !IsLoopbackHost(u.Hostname()) {
			return nil, fmt.Errorf("config: oidc %s %q must use https (plain http is allowed only for localhost)", label, raw)
		}
	default:
		return nil, fmt.Errorf("config: oidc %s %q must be an https URL", label, raw)
	}
	return u, nil
}

// IsLoopbackHost reports whether host names this machine.
func IsLoopbackHost(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func (o *OIDCConfig) validate() error {
	if _, err := checkProviderURL("issuer", o.Issuer); err != nil {
		return err
	}
	ru, err := checkProviderURL("redirect_url", o.RedirectURL)
	if err != nil {
		return err
	}
	if !strings.HasSuffix(ru.Path, oidcCallbackPath) {
		return fmt.Errorf("config: oidc redirect_url must end in %s, the path diskyard answers on", oidcCallbackPath)
	}
	if o.ClientID == "" {
		return errors.New("config: oidc client_id is required")
	}
	if o.ClientSecretFile != "" && (!filepath.IsAbs(o.ClientSecretFile) || filepath.Clean(o.ClientSecretFile) != o.ClientSecretFile) {
		return fmt.Errorf("config: oidc client_secret_file must be a clean absolute path, got %q", o.ClientSecretFile)
	}
	if !o.HasAdminList() && o.viewerLists()+o.memberLists() == 0 {
		return errors.New("config: oidc needs at least one of allowed_subjects, allowed_emails, allowed_groups or the viewer_ or member_ lists; without one, anyone with an account at the provider could sign in")
	}
	if !o.HasAdminList() && o.DisablePassword {
		return errors.New("config: oidc has only viewer or member lists and disable_password is on, so nobody could be admin; add allowed_subjects, allowed_emails or allowed_groups, or turn disable_password off")
	}
	for _, list := range [][]string{o.AllowedSubjects, o.AllowedEmails, o.AllowedGroups, o.ViewerSubjects, o.ViewerEmails, o.ViewerGroups, o.MemberSubjects, o.MemberEmails, o.MemberGroups} {
		for _, v := range list {
			if strings.TrimSpace(v) == "" {
				return errors.New("config: oidc allow lists may not contain empty entries")
			}
		}
	}
	return nil
}

// viewerLists and memberLists count the entries of the lists that make
// someone a viewer or a member. Only a list of admin accounts can make
// someone admin, so these are never enough to start without a password.
func (o *OIDCConfig) viewerLists() int {
	return len(o.ViewerSubjects) + len(o.ViewerEmails) + len(o.ViewerGroups)
}

func (o *OIDCConfig) memberLists() int {
	return len(o.MemberSubjects) + len(o.MemberEmails) + len(o.MemberGroups)
}

// ReadOIDCSecret reads the client secret file. It must not be readable by
// group or others, since the secret lets anyone act as diskyard at the
// provider.
func ReadOIDCSecret(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", fmt.Errorf("oidc client secret: %w", err)
	}
	defer func() { _ = f.Close() }() // read-only; nothing to lose on close
	fi, err := f.Stat()
	if err != nil {
		return "", fmt.Errorf("oidc client secret: %w", err)
	}
	if !fi.Mode().IsRegular() {
		return "", fmt.Errorf("oidc client secret %s is not a regular file", path)
	}
	if fi.Mode().Perm()&0o077 != 0 {
		return "", fmt.Errorf("oidc client secret %s is readable by group or others (mode %04o); run chmod 600 on it", path, fi.Mode().Perm())
	}
	data, err := io.ReadAll(io.LimitReader(f, 4096))
	if err != nil {
		return "", fmt.Errorf("oidc client secret: %w", err)
	}
	secret := strings.TrimSpace(string(data))
	if secret == "" {
		return "", fmt.Errorf("oidc client secret %s is empty", path)
	}
	return secret, nil
}

func DefaultConfig() Config {
	return Config{
		Listen:        "127.0.0.1:8480",
		ShareRoots:    []string{"/mnt", "/srv"},
		StateFile:     "/var/lib/diskyard/state.json",
		SambaInclude:  "/etc/samba/diskyard.conf",
		SambaMain:     "/etc/samba/smb.conf",
		NFSExports:    "/etc/exports.d/diskyard.exports",
		SecureCookies: true,
	}
}

// DevConfig keeps every file under dir, for running without touching the host.
func DevConfig(dir string) Config {
	return Config{
		Listen:        "127.0.0.1:8480",
		ShareRoots:    []string{filepath.Join(dir, "mnt")},
		StateFile:     filepath.Join(dir, "state.json"),
		SambaInclude:  filepath.Join(dir, "etc/samba/diskyard.conf"),
		SambaMain:     filepath.Join(dir, "etc/samba/smb.conf"),
		NFSExports:    filepath.Join(dir, "etc/exports.d/diskyard.exports"),
		SecureCookies: false,
	}
}

// Validate checks the config; LoadConfig calls it, and so must anything that
// builds a Config in code.
func (c *Config) Validate() error {
	if c.ShareHost != "" {
		if err := model.ValidateShareHost(c.ShareHost); err != nil {
			return fmt.Errorf("config: share_host: %w", err)
		}
	}
	if c.OIDC != nil {
		if err := c.OIDC.validate(); err != nil {
			return err
		}
	}
	for label, p := range map[string]string{
		"state_file": c.StateFile, "samba_include": c.SambaInclude,
		"samba_main": c.SambaMain, "nfs_exports": c.NFSExports,
	} {
		if !filepath.IsAbs(p) || filepath.Clean(p) != p {
			return fmt.Errorf("config: %s must be a clean absolute path, got %q", label, p)
		}
	}
	if filepath.Ext(c.NFSExports) != ".exports" {
		return errors.New("config: nfs_exports must end in .exports or exportfs will ignore it")
	}
	if len(c.ShareRoots) == 0 {
		return errors.New("config: share_roots must list at least one directory")
	}
	for _, r := range c.ShareRoots {
		if !filepath.IsAbs(r) || filepath.Clean(r) != r || r == "/" {
			return fmt.Errorf("config: share root %q must be a clean absolute path other than /", r)
		}
	}
	if c.Listen == "" {
		return errors.New("config: listen is required")
	}
	if c.PublicURL != "" {
		if _, err := checkPublicURL("public_url", c.PublicURL); err != nil {
			return err
		}
	}
	if _, err := ParseTrustedProxies(c.TrustedProxies); err != nil {
		return err
	}
	if err := c.validateTLS(); err != nil {
		return err
	}
	if c.Alerts != nil {
		if err := c.Alerts.Validate(); err != nil {
			return err
		}
	}
	if c.Heartbeat != nil {
		if err := c.Heartbeat.Validate(); err != nil {
			return err
		}
	}
	if c.Push != nil {
		if err := c.Push.Validate(); err != nil {
			return err
		}
	}
	if err := ValidateBackups(c.Backups); err != nil {
		return err
	}
	if err := ValidateMirrors(c.Mirrors); err != nil {
		return err
	}
	if c.RcloneConfig != "" && !cleanAbs(c.RcloneConfig) {
		return fmt.Errorf("config: rclone_config must be a clean absolute path, got %q", c.RcloneConfig)
	}
	if err := ValidateMaintenance(c.Maintenance); err != nil {
		return err
	}
	if err := ValidateSnapshots(c.Snapshots); err != nil {
		return err
	}
	return ValidateReplications(c.Replications)
}

// LoadConfig reads a JSON config file on top of the defaults. Unknown keys are
// an error, so a typo is noticed instead of silently ignored.
func LoadConfig(path string) (Config, error) {
	c := DefaultConfig()
	data, err := os.ReadFile(path)
	if err != nil {
		return c, err
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&c); err != nil {
		return c, fmt.Errorf("config %s: %w", path, err)
	}
	return c, c.Validate()
}

// SaveConfig writes the config back, used by "diskyard passwd".
func SaveConfig(path string, c Config) error {
	data, err := json.MarshalIndent(c, "", "  ")
	if err != nil {
		return err
	}
	return WriteAtomic(path, append(data, '\n'), 0o600)
}

// WriteAtomic replaces path with data so a reader sees either the old file or
// the new one, never a partial write. See fileutil.WriteAtomic.
func WriteAtomic(path string, data []byte, perm os.FileMode) error {
	return fileutil.WriteAtomic(path, data, perm)
}
