package ping

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"time"
)

// BedrockCard is the public NetherNet signaling response. It can confirm
// a server's name and observed player count, not a particular client's path.
type BedrockCard struct {
	Name       string `json:"name"`
	Level      string `json:"level"`
	Version    string `json:"version"`
	Protocol   int    `json:"protocol"`
	Players    int32  `json:"players"`
	MaxPlayers int32  `json:"maxPlayers"`
}

// Bedrock reads the same NetherNet server card as the Bedrock client.
// A listening socket alone does not mean the level is ready.
func Bedrock(ctx context.Context, addr string) (*Status, error) {
	card, err := ReadBedrockCard(ctx, addr)
	if err != nil {
		return nil, err
	}
	var st Status
	st.Version.Name, st.Version.Protocol = card.Version, card.Protocol
	st.Players.Online, st.Players.Max = card.Players, card.MaxPlayers
	return &st, nil
}

// ReadBedrockCard requests the same HTTP endpoint as Bedrock clients.
func ReadBedrockCard(ctx context.Context, addr string) (*BedrockCard, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+addr+"/v1/join", nil)
	if err != nil {
		return nil, err
	}
	req.Close = true
	client := http.Client{Timeout: 5 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("Bedrock status: %s", resp.Status)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxResponse+1))
	if err != nil {
		return nil, err
	}
	var card BedrockCard
	if len(body) > maxResponse || json.Unmarshal(body, &card) != nil || card.Version == "" || card.Protocol <= 0 || card.MaxPlayers <= 0 || card.Players < 0 {
		return nil, errors.New("invalid Bedrock server card")
	}
	return &card, nil
}
