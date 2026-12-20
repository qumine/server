package backup

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/qumine/server/fetch"
)

// A private S3 service must be selected by the deployment, independently
// of the caller supplying the presigned URLs. Pinning also restricts public
// uploads to that single origin. Never include a signed URL in an error.
func uploadDestination(raw string) (*url.URL, error) {
	u, err := url.Parse(raw)
	if err != nil || u.Hostname() == "" || u.User != nil || u.Opaque != "" || strings.Contains(raw, "#") || (u.Scheme != "https" && u.Scheme != "http") {
		return nil, errors.New("expected an HTTP(S) upload URL without user info or fragment")
	}
	if origin := os.Getenv("QUMINE_BACKUP_ORIGIN"); origin != "" {
		if u.Scheme+"://"+u.Host != origin {
			return nil, errors.New("upload destination differs from QUMINE_BACKUP_ORIGIN")
		}
		return u, nil
	}
	if u.Scheme != "https" || (u.Port() != "" && u.Port() != "443") {
		return nil, errors.New("use public HTTPS on port 443 or configure QUMINE_BACKUP_ORIGIN")
	}
	if ip, err := netip.ParseAddr(u.Hostname()); err == nil && !publicIP(ip) {
		return nil, errors.New("private upload destination requires QUMINE_BACKUP_ORIGIN")
	}
	return u, nil
}

var sharedNetwork = netip.MustParsePrefix("100.64.0.0/10")

func publicIP(ip netip.Addr) bool {
	ip = ip.Unmap()
	return ip.IsGlobalUnicast() && !ip.IsPrivate() && !sharedNetwork.Contains(ip)
}

// Check the actual destination selected by the dialer on every new
// connection. Checking a separate DNS lookup would leave a resolution race.
var publicUploadClient = sync.OnceValue(func() *http.Client {
	transport := fetch.HTTPClient().Transport.(*http.Transport).Clone()
	dialer := net.Dialer{Timeout: 30 * time.Second, KeepAlive: 30 * time.Second,
		ControlContext: func(_ context.Context, _, addr string, _ syscall.RawConn) error {
			target, err := netip.ParseAddrPort(addr)
			if err != nil || !publicIP(target.Addr()) {
				return errors.New("private upload destination requires QUMINE_BACKUP_ORIGIN")
			}
			return nil
		},
	}
	transport.DialContext = dialer.DialContext
	return &http.Client{Transport: transport}
})
