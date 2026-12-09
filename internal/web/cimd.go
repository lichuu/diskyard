package web

// Client ID Metadata Documents (draft-ietf-oauth-client-id-metadata-document):
// a client whose client_id is an https URL is described by the JSON document
// at that URL. Fetching a URL a stranger names, from a daemon that runs as
// root on the local network, is a server-side request forgery risk, so the
// fetch is fenced in: https on port 443 only, no proxy, no redirect, a
// connection only to a public unicast address (checked on the address
// actually dialled, so a name that resolves to a private address, or changes
// its answer between lookups, is refused), at most 5 KiB, 5 seconds, and
// 10 fetches a minute from one client address and 60 over all.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net"
	"net/http"
	"net/netip"
	"syscall"
	"time"

	"diskyard/internal/app"
)

const (
	maxMetadataDoc = 5 << 10
	metadataWait   = 5 * time.Second
)

// notPublic are the address ranges that are not on the public internet, on
// top of what netip classifies (loopback, private, link-local, multicast,
// unspecified): IPv4-compatible IPv6 (::/96), shared address space
// (carrier-grade NAT, and Tailscale), documentation and benchmarking
// ranges, IPv4 reserved, and the IPv6 prefixes that carry an IPv4 address
// inside (NAT64, 6to4, Teredo), which could reach a private IPv4 address
// through a translator.
var notPublic = []netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"),
	netip.MustParsePrefix("::/96"),
	netip.MustParsePrefix("100.64.0.0/10"),
	netip.MustParsePrefix("192.0.0.0/24"),
	netip.MustParsePrefix("192.0.2.0/24"),
	netip.MustParsePrefix("198.18.0.0/15"),
	netip.MustParsePrefix("198.51.100.0/24"),
	netip.MustParsePrefix("203.0.113.0/24"),
	netip.MustParsePrefix("240.0.0.0/4"),
	netip.MustParsePrefix("64:ff9b::/96"),
	netip.MustParsePrefix("64:ff9b:1::/48"),
	netip.MustParsePrefix("100::/64"),
	netip.MustParsePrefix("2001::/32"),
	netip.MustParsePrefix("2001:db8::/32"),
	netip.MustParsePrefix("2002::/16"),
	netip.MustParsePrefix("fec0::/10"),
}

// publicAddress reports whether ip is a public unicast address.
func publicAddress(ip netip.Addr) bool {
	ip = ip.Unmap()
	if !ip.IsValid() || !ip.IsGlobalUnicast() || ip.IsPrivate() || ip.IsLoopback() || ip.IsLinkLocalUnicast() {
		return false
	}
	for _, p := range notPublic {
		if p.Contains(ip) {
			return false
		}
	}
	return true
}

// dialPublicOnly is the dialer's Control hook: it runs for each address the
// dialer is about to connect to, after the name was resolved, so it sees
// exactly where the connection would go.
func dialPublicOnly(_, address string, _ syscall.RawConn) error {
	host, port, err := net.SplitHostPort(address)
	if err != nil {
		return err
	}
	ip, err := netip.ParseAddr(host)
	if err != nil || !publicAddress(ip) {
		return fmt.Errorf("%s is not a public address", host)
	}
	if port != "443" {
		return fmt.Errorf("port %s is not 443", port)
	}
	return nil
}

// metadataClient is the HTTP client for client metadata documents.
func metadataClient() *http.Client {
	dialer := &net.Dialer{Timeout: metadataWait, Control: dialPublicOnly}
	return &http.Client{
		Timeout: metadataWait,
		Transport: &http.Transport{
			Proxy:                  nil, // never through a proxy, which would dial for us
			DialContext:            dialer.DialContext,
			TLSHandshakeTimeout:    metadataWait,
			ResponseHeaderTimeout:  metadataWait,
			MaxResponseHeaderBytes: 16 << 10,
			DisableKeepAlives:      true,
		},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}

// metadataError is a refusal shown to the person in the UI; the detail for
// the admin goes to the log.
type metadataError struct{ msg string }

func (e metadataError) Error() string { return e.msg }

// clientFromMetadata fetches and checks the metadata document of a client
// whose client_id is a URL, and returns the client it describes. It is
// fetched once per authorization request and not cached, so a document the
// client changes takes effect at its next request.
func (s *Server) clientFromMetadata(r *http.Request, id string) (app.OAuthClient, error) {
	if err := app.CheckClientMetadataURL(id); err != nil {
		return app.OAuthClient{}, metadataError{"The app's client id is a web address diskyard will not read: " + err.Error() + "."}
	}
	if ok, _, global := s.oauth.fetches.allow(s.Now(), limitKey(s.clientAddr(r)), fetchPerMinute, fetchPerMinuteAll); !ok {
		if global {
			return app.OAuthClient{}, metadataError{"Too many apps are connecting at once; try again in a minute."}
		}
		return app.OAuthClient{}, metadataError{"Too many apps are connecting from this address; try again in a minute."}
	}
	client := s.MetadataClient
	if client == nil {
		client = metadataClient()
	}
	ctx, cancel := context.WithTimeout(r.Context(), metadataWait)
	defer cancel()
	c, err := fetchMetadata(ctx, client, id)
	if err != nil {
		s.Log.Printf("oauth client metadata %q: %s", id, err)
		var me metadataError
		if errors.As(err, &me) {
			return app.OAuthClient{}, err
		}
		return app.OAuthClient{}, metadataError{"diskyard could not read the app's description at " + id + ". Try again; if it keeps failing, the app's publisher has a problem."}
	}
	return c, nil
}

func fetchMetadata(ctx context.Context, client *http.Client, id string) (app.OAuthClient, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, id, nil)
	if err != nil {
		return app.OAuthClient{}, err
	}
	req.Header.Set("Accept", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		return app.OAuthClient{}, err
	}
	defer func() { _ = resp.Body.Close() }() // read-only; nothing to lose on close
	if resp.StatusCode != http.StatusOK {
		return app.OAuthClient{}, fmt.Errorf("status %d", resp.StatusCode)
	}
	if mt, _, _ := mime.ParseMediaType(resp.Header.Get("Content-Type")); mt != "application/json" {
		return app.OAuthClient{}, fmt.Errorf("content type %q, not application/json", resp.Header.Get("Content-Type"))
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxMetadataDoc+1))
	if err != nil {
		return app.OAuthClient{}, err
	}
	if len(data) > maxMetadataDoc {
		return app.OAuthClient{}, metadataError{"The app's description is larger than 5 KiB, the most diskyard reads."}
	}
	var doc struct {
		ClientID      string   `json:"client_id"`
		ClientName    string   `json:"client_name"`
		ClientURI     string   `json:"client_uri"`
		RedirectURIs  []string `json:"redirect_uris"`
		AuthMethod    string   `json:"token_endpoint_auth_method"`
		GrantTypes    []string `json:"grant_types"`
		ResponseTypes []string `json:"response_types"`
	}
	if err := json.Unmarshal(data, &doc); err != nil {
		return app.OAuthClient{}, metadataError{"The app's description is not valid JSON of the expected types."}
	}
	// A simple string comparison, as the draft asks: the document must name
	// itself.
	if doc.ClientID != id {
		return app.OAuthClient{}, metadataError{"The app's description names another client id than its own address."}
	}
	if doc.AuthMethod != "" && doc.AuthMethod != "none" {
		return app.OAuthClient{}, metadataError{"The app's description asks for client authentication (" + doc.AuthMethod + "); diskyard accepts public clients only."}
	}
	if doc.GrantTypes != nil && !contains(doc.GrantTypes, "authorization_code") {
		return app.OAuthClient{}, metadataError{"The app's description does not use the authorization_code grant."}
	}
	if doc.ResponseTypes != nil && !contains(doc.ResponseTypes, "code") {
		return app.OAuthClient{}, metadataError{"The app's description does not use response_type code."}
	}
	if err := app.CheckOAuthClient(doc.ClientName, doc.ClientURI, doc.RedirectURIs); err != nil {
		return app.OAuthClient{}, metadataError{"The app's description is not acceptable: " + err.Error() + "."}
	}
	return app.OAuthClient{ID: id, Name: doc.ClientName, URI: doc.ClientURI, RedirectURIs: doc.RedirectURIs, Metadata: true}, nil
}
