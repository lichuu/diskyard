package domain

import (
	"fmt"
	"sort"
	"strings"
)

// RemoteField is one rclone setting of a cloud remote the page can set.
// Key is the rclone config key. Obscure marks the fields rclone stores
// obscured (rclone's own "IsPassword" options); the rest are stored as
// typed, which is what rclone expects for B2 and S3 keys.
type RemoteField struct {
	Key       string   `json:"key"`
	Label     string   `json:"label"`
	Secret    bool     `json:"secret,omitempty"`
	Required  bool     `json:"required,omitempty"`
	Obscure   bool     `json:"obscure,omitempty"`
	Multiline bool     `json:"multiline,omitempty"`
	Choices   []string `json:"choices,omitempty"`
	Help      string   `json:"help,omitempty"`
}

// CloudProviderFields are the providers the page can create and the fields
// each needs to work. Remotes of any other type (Google Drive, OneDrive,
// Dropbox, crypt, ...) are made with `rclone config` and imported.
var CloudProviderFields = map[string][]RemoteField{
	"b2": {
		{Key: "account", Label: "Application key ID (keyID)", Required: true},
		{Key: "key", Label: "Application key", Secret: true, Required: true},
		{Key: "hard_delete", Label: "Delete old file versions too", Choices: []string{"", "true", "false"}},
	},
	"s3": {
		{Key: "provider", Label: "S3 provider", Required: true,
			Choices: []string{"AWS", "Cloudflare", "Wasabi", "Minio", "Ceph", "DigitalOcean", "Scaleway", "IDrive", "Other"}},
		{Key: "access_key_id", Label: "Access key ID", Required: true},
		{Key: "secret_access_key", Label: "Secret access key", Secret: true, Required: true},
		{Key: "endpoint", Label: "Endpoint", Help: "The provider's S3 URL, such as https://s3.eu-central-003.backblazeb2.com. Not needed for AWS."},
		{Key: "region", Label: "Region", Help: "For example us-east-1. Cloudflare R2 uses auto."},
		{Key: "force_path_style", Label: "Path-style URLs", Choices: []string{"", "true", "false"}, Help: "MinIO and Ceph usually need true."},
	},
	"sftp": {
		{Key: "host", Label: "Host", Required: true},
		{Key: "user", Label: "User", Required: true},
		{Key: "port", Label: "Port"},
		{Key: "pass", Label: "Password", Secret: true, Obscure: true, Help: "Give a password or a private key."},
		{Key: "key_pem", Label: "Private key (PEM)", Secret: true, Multiline: true},
	},
	"webdav": {
		{Key: "url", Label: "URL", Required: true},
		{Key: "vendor", Label: "Server", Choices: []string{"other", "nextcloud", "owncloud", "sharepoint"}},
		{Key: "user", Label: "User"},
		{Key: "pass", Label: "Password", Secret: true, Obscure: true},
	},
	"local": {},
}

// RemoteFieldFor returns the field of provider named key.
func RemoteFieldFor(provider, key string) (RemoteField, bool) {
	for _, f := range CloudProviderFields[provider] {
		if f.Key == key {
			return f, true
		}
	}
	return RemoteField{}, false
}

// LegacyRemoteSecret maps the single "secret" the API took before
// per-field secrets onto the provider's main secret field.
func LegacyRemoteSecret(provider, secret string) map[string]string {
	if secret == "" {
		return nil
	}
	key := "pass"
	switch provider {
	case "s3":
		key = "secret_access_key"
	case "b2":
		key = "key"
	}
	return map[string]string{key: secret}
}

// NormalizeCloudRemote folds the remote's Endpoint, Region and Bucket
// shortcuts into Options, so one map holds every non-secret setting.
func NormalizeCloudRemote(r CloudRemote) CloudRemote {
	opts := map[string]string{}
	for k, v := range r.Options {
		opts[k] = strings.TrimSpace(v)
	}
	if r.Endpoint != "" && opts["endpoint"] == "" && r.Provider == "s3" {
		opts["endpoint"] = strings.TrimSpace(r.Endpoint)
	}
	if r.Region != "" && opts["region"] == "" && r.Provider == "s3" {
		opts["region"] = strings.TrimSpace(r.Region)
	}
	if r.Endpoint != "" && opts["url"] == "" && r.Provider == "webdav" {
		opts["url"] = strings.TrimSpace(r.Endpoint)
	}
	for k, v := range opts {
		if v == "" {
			delete(opts, k)
		}
	}
	r.Options = opts
	return r
}

// ValidateCloudRemote checks a remote the page creates or edits: a known
// provider, only that provider's fields, every required field present
// (a secret may already be stored: storedSecrets names those), and values
// that cannot add lines to rclone's config file.
func ValidateCloudRemote(r CloudRemote, secrets map[string]string, storedSecrets []string) error {
	if !RemoteNameRe.MatchString(r.Name) {
		return fmt.Errorf("invalid remote name %q", r.Name)
	}
	fields, ok := CloudProviderFields[r.Provider]
	if !ok {
		names := make([]string, 0, len(CloudProviderFields))
		for p := range CloudProviderFields {
			names = append(names, p)
		}
		sort.Strings(names)
		return fmt.Errorf("unsupported cloud provider %q (the page can create %s; add others with rclone config and import them)", r.Provider, strings.Join(names, ", "))
	}
	stored := map[string]bool{}
	for _, k := range storedSecrets {
		stored[k] = true
	}
	for k, v := range r.Options {
		f, ok := RemoteFieldFor(r.Provider, k)
		if !ok || f.Secret {
			return fmt.Errorf("%s remotes do not take option %q", r.Provider, k)
		}
		if strings.HasPrefix(v, "-") || strings.ContainsAny(v, "\x00\r\n") {
			return fmt.Errorf("invalid value for %s", f.Label)
		}
		if len(f.Choices) > 0 && !containsString(f.Choices, v) {
			return fmt.Errorf("%s must be one of %s", f.Label, strings.Join(f.Choices, ", "))
		}
	}
	for k, v := range secrets {
		f, ok := RemoteFieldFor(r.Provider, k)
		if !ok || !f.Secret {
			return fmt.Errorf("%s remotes do not take secret %q", r.Provider, k)
		}
		if strings.ContainsRune(v, 0) || (!f.Multiline && strings.ContainsAny(v, "\r\n")) {
			return fmt.Errorf("invalid value for %s", f.Label)
		}
	}
	var missing []string
	for _, f := range fields {
		if !f.Required {
			continue
		}
		if f.Secret {
			if secrets[f.Key] == "" && !stored[f.Key] {
				missing = append(missing, f.Label)
			}
		} else if r.Options[f.Key] == "" {
			missing = append(missing, f.Label)
		}
	}
	if r.Provider == "s3" && r.Options["provider"] != "AWS" && r.Options["endpoint"] == "" {
		missing = append(missing, "Endpoint")
	}
	if r.Provider == "sftp" && secrets["pass"] == "" && secrets["key_pem"] == "" && !stored["pass"] && !stored["key_pem"] {
		missing = append(missing, "Password or private key")
	}
	if len(missing) > 0 {
		return fmt.Errorf("%s remote %q needs: %s", r.Provider, r.Name, strings.Join(missing, ", "))
	}
	return nil
}

func containsString(list []string, v string) bool {
	for _, s := range list {
		if s == v {
			return true
		}
	}
	return false
}
