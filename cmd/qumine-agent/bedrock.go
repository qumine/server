package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"net"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/qumine/server/ping"
)

// Run from outside the cluster. Only signed-in game clients can exercise
// gameplay; the command observes their presence on the same server card.
func bedrockCheck(args []string) int {
	fs := flag.NewFlagSet("bedrock-check", flag.ContinueOnError)
	addr := fs.String("address", "", "Bedrock server host:port, usually port 19132")
	name := fs.String("name", "", "expected server name (optional)")
	minPlayers := fs.Int("players", 0, "minimum number of players on the server card")
	wait := fs.Duration("timeout", 10*time.Second, "how long to wait for the card and player count")
	if err := fs.Parse(args); err != nil {
		return flagExit(err)
	}
	host, port, err := net.SplitHostPort(*addr)
	n, portErr := strconv.ParseUint(port, 10, 16)
	if err != nil || host == "" || strings.ContainsAny(host, "/?#@\\ \t\r\n") || portErr != nil || n == 0 || fs.NArg() != 0 || *wait <= 0 || *minPlayers < 0 {
		fs.Usage()
		return 2
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	ctx, cancel := context.WithTimeout(ctx, *wait)
	defer cancel()
	for {
		card, err := ping.ReadBedrockCard(ctx, *addr)
		if err == nil {
			if *name != "" && card.Name != *name {
				fmt.Fprintf(os.Stderr, "unexpected server %q, wanted %q\n", card.Name, *name)
				return 1
			}
			if int(card.Players) >= *minPlayers {
				if err := json.NewEncoder(os.Stdout).Encode(card); err != nil {
					fmt.Fprintln(os.Stderr, err)
					return 1
				}
				return 0
			}
			err = fmt.Errorf("observed %d players on %q, waiting for %d", card.Players, card.Name, *minPlayers)
		}
		select {
		case <-ctx.Done():
			fmt.Fprintln(os.Stderr, "Bedrock check failed:", err)
			return 1
		case <-time.After(2 * time.Second):
		}
	}
}
