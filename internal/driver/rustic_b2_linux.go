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

// b2Error is an answer other than 200.
type b2Error struct {
	status        int
	code, message string
}

func (e *b2Error) Error() string {
	return strings.TrimSpace(fmt.Sprintf("B2 answered %d %s %s", e.status, e.code, e.message))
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
	client := &http.Client{Timeout: storageCallTimeout, CheckRedirect: func(*http.Request, []*http.Request) error {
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
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxStorageAnswer))
	if err != nil {
		return err
	}
	if resp.StatusCode != http.StatusOK {
		var e struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		}
		_ = json.Unmarshal(data, &e)
		mask := &toolSession{secrets: []string{strings.TrimPrefix(req.Header.Get("Authorization"), "Basic ")}}
		return &b2Error{status: resp.StatusCode, code: mask.mask(e.Code), message: mask.mask(strings.TrimSpace(e.Message))}
	}
	return json.Unmarshal(data, out)
}

// b2Session is a signed-in B2 key: the API address to use and its token.
type b2Session struct {
	accountID, api, token string
	bucketID              string // set when the key is limited to the bucket
}

func (b *b2Bucket) signIn(ctx context.Context) (b2Session, error) {
	if b.keyID == "" || b.key == "" {
		return b2Session{}, errors.New("the B2 repository needs its application key ID and key")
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
		return b2Session{}, fmt.Errorf("looking up B2 bucket %s: %w", b.name, err)
	}
	s := b2Session{accountID: auth.AccountID, token: auth.Token}
	if auth.Allowed.BucketName == b.name && b2IDRe.MatchString(auth.Allowed.BucketID) {
		s.bucketID = auth.Allowed.BucketID
	}
	api, err := url.Parse(auth.APIURL)
	if err == nil && auth.Token != "" && api.User == nil && api.Path == "" && ((api.Scheme == "https" && b2APIHostRe.MatchString(api.Host)) ||
		(b2LocalAPI && api.Scheme == "http" && strings.HasPrefix(api.Host, "127.0.0.1:"))) {
		s.api = api.Scheme + "://" + api.Host
	}
	return s, nil
}

// call asks B2's API for name.
func (s b2Session) call(ctx context.Context, name string, body, out any) error {
	if s.api == "" {
		return errors.New("B2 gave an API address Diskyard does not use")
	}
	return b2Call(ctx, http.MethodPost, s.api+"/b2api/v2/"+name, body,
		func(r *http.Request) { r.Header.Set("Authorization", s.token) }, out)
}

// find is the bucket's ID.
func (b *b2Bucket) find(ctx context.Context, s b2Session) (string, error) {
	if s.bucketID != "" {
		return s.bucketID, nil
	}
	var list struct {
		Buckets []struct {
			BucketID   string `json:"bucketId"`
			BucketName string `json:"bucketName"`
		} `json:"buckets"`
	}
	if err := s.call(ctx, "b2_list_buckets", map[string]string{"accountId": s.accountID, "bucketName": b.name}, &list); err != nil {
		return "", fmt.Errorf("looking up B2 bucket %s: %w", b.name, err)
	}
	for _, bk := range list.Buckets {
		if bk.BucketName == b.name && b2IDRe.MatchString(bk.BucketID) {
			return bk.BucketID, nil
		}
	}
	return "", fmt.Errorf("B2 has no bucket %s that this key can read", b.name)
}

// lookup asks B2 for the bucket's ID.
func (b *b2Bucket) lookup(ctx context.Context) (string, error) {
	s, err := b.signIn(ctx)
	if err != nil {
		return "", err
	}
	return b.find(ctx, s)
}
