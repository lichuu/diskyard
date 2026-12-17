package driver

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"
)

// Rustic reads B2 through OpenDAL, which needs the bucket's ID besides
// its name; restic, and so a Diskyard repository address, gives only the
// name. The agent asks B2 for the ID with the repository's own key, from
// Backblaze's fixed address, the first time Rustic is run.

var (
	// b2AuthorizeURL is B2's sign-in; tests point it at a local server.
	b2AuthorizeURL = "https://api.backblazeb2.com/b2api/v2/b2_authorize_account"
	// b2APIHostRe is the API address B2 may send the key's token to.
	b2APIHostRe = regexp.MustCompile(`^api[0-9]*\.backblazeb2\.com$`)
	// b2LocalAPI lets tests use an http API on the loopback address.
	b2LocalAPI = false
	b2IDRe     = regexp.MustCompile(`^[A-Za-z0-9]{1,64}$`)
)

// b2Bucket is a B2 bucket whose ID is still to be looked up.
type b2Bucket struct {
	name, keyID, key string
}

func b2Call(ctx context.Context, method, u string, body any, auth func(*http.Request), out any) error {
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return err
		}
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, u, rd)
	if err != nil {
		return err
	}
	auth(req)
	client := &http.Client{Timeout: 30 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}}
	resp, err := client.Do(req)
	if err != nil {
		var ue *url.Error
		if errors.As(err, &ue) {
			err = ue.Err
		}
		return err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return err
	}
	if resp.StatusCode != http.StatusOK {
		var e struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		}
		_ = json.Unmarshal(data, &e)
		return fmt.Errorf("B2 answered %d %s %s", resp.StatusCode, e.Code, strings.TrimSpace(e.Message))
	}
	return json.Unmarshal(data, out)
}

// lookup asks B2 for the bucket's ID.
func (b *b2Bucket) lookup(ctx context.Context) (string, error) {
	if b.keyID == "" || b.key == "" {
		return "", errors.New("the B2 repository needs its application key ID and key")
	}
	var auth struct {
		AccountID string `json:"accountId"`
		APIURL    string `json:"apiUrl"`
		Token     string `json:"authorizationToken"`
		Allowed   struct {
			BucketID   string `json:"bucketId"`
			BucketName string `json:"bucketName"`
		} `json:"allowed"`
	}
	err := b2Call(ctx, http.MethodGet, b2AuthorizeURL, nil, func(r *http.Request) { r.SetBasicAuth(b.keyID, b.key) }, &auth)
	if err != nil {
		return "", fmt.Errorf("looking up B2 bucket %s: %w", b.name, err)
	}
	if auth.Allowed.BucketName == b.name && b2IDRe.MatchString(auth.Allowed.BucketID) {
		return auth.Allowed.BucketID, nil
	}
	api, err := url.Parse(auth.APIURL)
	okAPI := err == nil && api.User == nil && api.Path == "" && ((api.Scheme == "https" && b2APIHostRe.MatchString(api.Host)) ||
		(b2LocalAPI && api.Scheme == "http" && strings.HasPrefix(api.Host, "127.0.0.1:")))
	if !okAPI || auth.Token == "" {
		return "", fmt.Errorf("looking up B2 bucket %s: B2 gave an API address Diskyard does not use", b.name)
	}
	var list struct {
		Buckets []struct {
			BucketID   string `json:"bucketId"`
			BucketName string `json:"bucketName"`
		} `json:"buckets"`
	}
	err = b2Call(ctx, http.MethodPost, api.Scheme+"://"+api.Host+"/b2api/v2/b2_list_buckets",
		map[string]string{"accountId": auth.AccountID, "bucketName": b.name},
		func(r *http.Request) { r.Header.Set("Authorization", auth.Token) }, &list)
	if err != nil {
		return "", fmt.Errorf("looking up B2 bucket %s: %w", b.name, err)
	}
	for _, bk := range list.Buckets {
		if bk.BucketName == b.name && b2IDRe.MatchString(bk.BucketID) {
			return bk.BucketID, nil
		}
	}
	return "", fmt.Errorf("B2 has no bucket %s that this key can read", b.name)
}
