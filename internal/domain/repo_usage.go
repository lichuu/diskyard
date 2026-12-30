package domain

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"net/url"
	"regexp"
	"strings"
)

// How big a backup repository is at the storage provider, and about what it
// costs. A provider with versioning or Object Lock keeps, and bills, files
// that the backup program deleted; the program itself cannot see them.

// How a repository was measured.
const (
	RepoMeasuredS3Versions = "s3-versions" // every object version listed
	RepoMeasuredS3List     = "s3-list"     // the current objects only: the server refused its versions
	RepoMeasuredB2Versions = "b2-versions"
	RepoMeasuredFiles      = "files" // the files of a local folder
	RepoMeasuredRestic     = "restic"
	RepoMeasuredRustic     = "rustic"
)

// RepoSize is one measurement of a repository.
type RepoSize struct {
	CurrentBytes int64 `json:"currentBytes"`
	// OldBytes is what old versions and deleted files still take; nil when
	// the storage does not say.
	OldBytes *int64 `json:"oldBytes,omitempty"`
	Method   string `json:"method"`
}

func (s RepoSize) String() string {
	switch {
	case s.OldBytes == nil:
		return DecimalSize(s.CurrentBytes) + ", old versions unknown"
	case *s.OldBytes == 0:
		return DecimalSize(s.CurrentBytes)
	}
	return DecimalSize(s.CurrentBytes) + ", and " + DecimalSize(*s.OldBytes) + " in old versions"
}

// NormalizeRepo compares repositories the way a user would: surrounding
// space and a trailing slash do not make a different repository.
func NormalizeRepo(repo string) string {
	r := strings.TrimSpace(repo)
	if len(r) > 1 {
		r = strings.TrimRight(r, "/")
	}
	return r
}

// RepoWithoutLogin is a repository's normalized address without the user
// name and password a URL can hold. An sftp user name stays: it says whose
// home folder a relative path starts in.
func RepoWithoutLogin(repo string) string {
	r := NormalizeRepo(repo)
	head, login, host, ok := cutRepoLogin(r)
	if !ok {
		return r
	}
	user, _, _ := strings.Cut(login, ":")
	if strings.HasPrefix(r, "sftp:") && user != "" {
		return head + user + "@" + host
	}
	return head + host
}

// HideRepoLogin is a repository's address with *** for the user name and
// password a URL can hold.
func HideRepoLogin(repo string) string {
	if head, _, host, ok := cutRepoLogin(repo); ok {
		return head + "***@" + host
	}
	return mistypedLoginRe.ReplaceAllString(repo, "${1}***@")
}

// mistypedLoginRe finds a user name and password behind a mistyped "://", as
// in sftp//user:pass@host/dir: such an address ends up in an error.
var mistypedLoginRe = regexp.MustCompile(`^((?:[a-z0-9]+:)?(?:https?(?:/+|:/?)|sftp(?:/+|:/)))[^/:]*:.*@`)

// HideRepoLoginIn hides repo's login, and that of any other address, in text.
func HideRepoLoginIn(text, repo string) string {
	if r := NormalizeRepo(repo); r != "" {
		text = strings.ReplaceAll(text, r, HideRepoLogin(r))
	}
	return RedactURLUserinfo(text)
}

// cutRepoLogin splits a repository's URL around its login, and reports
// whether it has one.
func cutRepoLogin(repo string) (head, login, host string, ok bool) {
	i := strings.Index(repo, "://")
	if i < 0 {
		return "", "", "", false
	}
	head, rest := repo[:i+3], repo[i+3:]
	authority, _, _ := strings.Cut(rest, "/")
	at := strings.LastIndex(authority, "@")
	if at < 0 {
		// A password with a slash in it cuts the host short: what is left
		// before the slash then ends in something that is no port.
		_, port, colon := strings.Cut(authority, ":")
		if colon && !strings.HasPrefix(authority, "[") && strings.Trim(port, "0123456789") != "" {
			at = strings.LastIndex(rest, "@")
		}
	}
	if at < 0 {
		return "", "", "", false
	}
	return head, rest[:at], rest[at+1:], true
}

// RepoID names a repository where its address does not belong, as in the
// name of a metrics series.
func RepoID(repo string) string {
	sum := sha256.Sum256([]byte(RepoWithoutLogin(repo)))
	return hex.EncodeToString(sum[:8])
}

// RepoPrice is what a repository's storage costs.
type RepoPrice struct {
	// PerTB is US dollars per TB (1000^4 bytes) a month; nil when unknown.
	PerTB *float64 `json:"pricePerTB,omitempty"`
	// FreeGB is how many GB (1000^3 bytes) cost nothing.
	FreeGB float64 `json:"freeGB"`
}

// Backblaze B2's pay-as-you-go list price as of December 2026: $6.95 per TB
// a month, and the first 10 GB of an account free.
const (
	b2PricePerTB = 6.95
	b2FreeGB     = 10
)

// DefaultRepoPrice is the price a repository has until somebody sets one:
// Backblaze B2's list price, by its own or its S3 address, and none for any
// other storage.
func DefaultRepoPrice(repo string) RepoPrice {
	host := ""
	switch RepoBackend("restic", repo) {
	case "b2":
		host = "backblazeb2.com"
	case "s3":
		host = s3RepoHost(repo)
	}
	if host == "backblazeb2.com" || strings.HasSuffix(host, ".backblazeb2.com") {
		p := b2PricePerTB
		return RepoPrice{PerTB: &p, FreeGB: b2FreeGB}
	}
	return RepoPrice{}
}

// s3RepoHost is the server of an s3: address, without its port.
func s3RepoHost(repo string) string {
	rest := strings.TrimPrefix(strings.TrimSpace(repo), "s3:")
	rest = strings.TrimPrefix(rest, "//")
	if !strings.Contains(rest, "://") {
		rest = "https://" + rest
	}
	u, err := url.Parse(rest)
	if err != nil {
		return ""
	}
	return strings.ToLower(u.Hostname())
}

// Validate refuses a price that is no price.
func (p RepoPrice) Validate() error {
	for _, v := range []struct {
		what string
		n    float64
		max  float64
	}{{"the price per TB", p.perTB(), 100_000}, {"the free allowance", p.FreeGB, 1e9}} {
		if math.IsNaN(v.n) || v.n < 0 || v.n > v.max {
			return fmt.Errorf("%s must be between 0 and %.0f", v.what, v.max)
		}
	}
	if p.PerTB == nil && p.FreeGB != 0 {
		return errors.New("a free allowance needs a price per TB")
	}
	return nil
}

func (p RepoPrice) perTB() float64 {
	if p.PerTB == nil {
		return 0
	}
	return *p.PerTB
}

// Monthly is about what bytes cost a month, nil without a price. The free
// allowance is taken off here, once per repository: a provider gives it once
// per account, so of several repositories in one account only one should
// have it.
func (p RepoPrice) Monthly(bytes int64) *float64 {
	if p.PerTB == nil {
		return nil
	}
	billed := math.Max(0, float64(bytes)-p.FreeGB*1e9)
	cost := billed / 1e12 * *p.PerTB
	return &cost
}

// MonthlyWords says an estimated cost.
func MonthlyWords(cost float64) string {
	switch {
	case cost <= 0:
		return "$0 a month"
	case cost < 0.01:
		return "under $0.01 a month"
	case cost < 9.995:
		return fmt.Sprintf("about $%.2f a month", cost)
	}
	return fmt.Sprintf("about $%.0f a month", cost)
}

// DecimalSize writes a size in the units storage providers bill in: 1 GB is
// 1000^3 bytes.
func DecimalSize(n int64) string {
	if n < 1000 {
		return fmt.Sprintf("%d B", n)
	}
	v, units := float64(n), []string{"B", "kB", "MB", "GB", "TB", "PB"}
	i := 0
	// 999.95 would be written as 1000.0.
	for v >= 999.95 && i < len(units)-1 {
		v /= 1000
		i++
	}
	return fmt.Sprintf("%.1f %s", v, units[i])
}

// RepoUsage is what Diskyard knows of a repository's size and cost.
type RepoUsage struct {
	Repo string `json:"repo" doc:"The repository's address, without a password"`
	// CurrentBytes is nil until the repository has been measured.
	CurrentBytes *int64             `json:"currentBytes,omitempty" doc:"Bytes stored now; missing until the repository was measured"`
	OldBytes     *int64             `json:"oldBytes,omitempty" doc:"Bytes in old versions and deleted files that the storage still keeps; missing when unknown"`
	Method       string             `json:"method,omitempty" doc:"How it was measured: s3-versions, s3-list, b2-versions, files, restic or rustic"`
	MeasuredAt   string             `json:"measuredAt,omitempty" doc:"RFC 3339"`
	Measuring    bool               `json:"measuring" doc:"A measurement is running"`
	Error        string             `json:"error,omitempty" doc:"Why the last measurement failed, when it did"`
	Price        RepoPrice          `json:"price"`
	MonthlyCost  *float64           `json:"monthlyCost,omitempty" doc:"Estimated US dollars a month; missing without a price or a size"`
	Jobs         []RepoUsageJob     `json:"jobs" doc:"The backup jobs that write to it"`
	History      []RepoUsageHistory `json:"history,omitempty" doc:"The last measurement of each day, oldest first"`
}

// RepoUsageJob is a job's part in a repository.
type RepoUsageJob struct {
	ID         string `json:"id"`
	Name       string `json:"name"`
	AddedBytes *int64 `json:"addedBytes,omitempty" doc:"Bytes its last successful run added to the repository"`
	AddedAt    string `json:"addedAt,omitempty"`
}

// RepoUsageHistory is one day's measurement.
type RepoUsageHistory struct {
	TS           int64  `json:"ts" doc:"Start of the day in UTC, Unix seconds"`
	CurrentBytes int64  `json:"currentBytes"`
	OldBytes     *int64 `json:"oldBytes,omitempty"`
}
