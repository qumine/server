package dist

import (
	"errors"
	"net/http"
	"net/url"
	"strings"
)

// A hosting provider can cache these public, hash-pinned URLs by origin
// and path. Never send management requests, credentials or customer URLs.
func proxiedRequest(req *http.Request, client *http.Client, proxy string) (*http.Client, error) {
	base, err := url.Parse(proxy)
	if err != nil || (base.Scheme != "http" && base.Scheme != "https") || base.Hostname() == "" || base.User != nil || base.RawQuery != "" || base.Fragment != "" {
		return nil, errors.New("QUMINE_DOWNLOAD_PROXY must be an HTTP(S) base URL without credentials, query or fragment")
	}
	origin := req.URL
	base.RawPath = strings.TrimRight(base.EscapedPath(), "/") + "/" + origin.Host + origin.EscapedPath()
	base.Path = strings.TrimRight(base.Path, "/") + "/" + origin.Host + origin.Path
	base.RawQuery = origin.RawQuery
	req.URL = base
	req.Host = base.Host
	proxied := *client
	proxied.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return &proxied, nil
}

// Count only an explicit indication from the mirror. In particular a
// successful transfer proves nothing about the upstream cache.
func mirrorResult(h http.Header) string {
	switch strings.ToUpper(strings.TrimSpace(h.Get("X-Cache"))) {
	case "HIT":
		return "hit"
	case "MISS":
		return "miss"
	}
	return ""
}
