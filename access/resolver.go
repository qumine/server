package access

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"uuid"

	"github.com/qumine/server/fetch"
)

// Resolver looks up the UUID of a player name. It returns ErrNoAccount
// when no account has the name; any other error is a failed lookup.
type Resolver interface {
	Resolve(ctx context.Context, name string) (string, error)
}

var ErrNoAccount = errors.New("no Minecraft account has this name")

// MojangResolver resolves names with Mojang's profile API.
type MojangResolver struct {
	Client    *http.Client
	UserAgent string
	// BaseURLs are tried in order; the defaults are Mojang's endpoints.
	BaseURLs []string
}

var defaultProfileURLs = []string{
	"https://api.minecraftservices.com/minecraft/profile/lookup/name/",
	"https://api.mojang.com/users/profiles/minecraft/",
}

// Resolve returns the canonical UUID of a player name.
func (r *MojangResolver) Resolve(ctx context.Context, name string) (string, error) {
	client := r.Client
	if client == nil {
		client = fetch.HTTPClient()
	}
	bases := r.BaseURLs
	if len(bases) == 0 {
		bases = defaultProfileURLs
	}
	var lastErr error
	for _, base := range bases {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+url.PathEscape(name), nil)
		if err != nil {
			return "", err
		}
		req.Header.Set("User-Agent", r.UserAgent)
		resp, err := client.Do(req)
		if err != nil {
			lastErr = err
			continue
		}
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
		resp.Body.Close()
		if resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusNoContent {
			return "", fmt.Errorf("%q: %w", name, ErrNoAccount)
		}
		if resp.StatusCode != http.StatusOK {
			lastErr = fmt.Errorf("profile lookup: HTTP %d", resp.StatusCode)
			continue
		}
		var p struct {
			ID string `json:"id"`
		}
		if err := json.Unmarshal(body, &p); err != nil {
			lastErr = err
			continue
		}
		id, err := uuid.Parse(p.ID)
		if err != nil {
			lastErr = fmt.Errorf("profile lookup: %w", err)
			continue
		}
		return id.String(), nil
	}
	return "", lastErr
}
