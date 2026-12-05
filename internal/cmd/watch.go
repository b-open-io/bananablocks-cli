package cmd

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/gorilla/websocket"
	"github.com/spf13/cobra"
)

var watchNoReconnect bool

const (
	// maxBackoff caps the reconnect delay (clamped after doubling so it never
	// overshoots the intended ceiling).
	maxBackoff = 30 * time.Second
	// pongWait is how long a read may sit idle before the connection is
	// considered dead; pingPeriod (< pongWait) is how often we ping to keep a
	// healthy connection's read deadline fresh.
	pongWait   = 60 * time.Second
	pingPeriod = (pongWait * 9) / 10
	writeWait  = 10 * time.Second
	// healthyConn is the minimum time a connection must stay up before the
	// backoff resets. A server that accepts the upgrade then immediately drops
	// stays below this, so it can't pin the reconnect loop at a busy ~1s spin.
	healthyConn = 5 * time.Second
)

var watchCmd = &cobra.Command{
	Use:   "watch [channel...]",
	Short: "Stream live events over WebSocket (blocks, mempool, lock:address:<addr>, ...)",
	Long: `Subscribe to the server's WebSocket hub and print each event as one JSON
line. Default channel is "blocks". The channels are:

  blocks                     new blocks and block-stats updates
  mempool                    mempool activity
  lock:address:<addr>        transactions paying to an address
  spend:address:<addr>       transactions spending from an address
  lock:scripthash:<hash>     transactions paying to a script hash (64 lowercase hex)
  spend:scripthash:<hash>    transactions spending from a script hash
  tx:<txid>                  updates for one transaction (64 lowercase hex)

A channel name the server rejects ends the command with its error. At most
100 distinct channels can be watched at once (the server's per-connection
subscription cap).

The connection is re-established automatically unless --no-reconnect is
set. Interrupt (Ctrl-C) to stop.`,
	Example: `  bb watch
  bb watch blocks mempool
  bb watch lock:address:1A1zP1eP5QGefi2DMPTfTL5SLmv7DivfNa`,
	RunE: func(cmd *cobra.Command, args []string) error {
		channels, err := watchChannels(args)
		if err != nil {
			return err
		}

		wsURL, err := websocketURL(host())
		if err != nil {
			return err
		}

		ctx := cmd.Context()
		backoff := time.Second
		for {
			uptime, err := streamOnce(cmd, wsURL, channels)
			if ctx.Err() != nil {
				return nil // interrupted
			}
			var rejected *channelRejectedError
			var originRejected *originRejectedError
			if watchNoReconnect || errors.As(err, &rejected) || errors.As(err, &originRejected) {
				return err
			}
			// A connection that stayed up long enough to be healthy resets the
			// backoff, so a long-lived stream that later drops reconnects promptly
			// rather than inheriting the backoff grown during an earlier outage.
			// Requiring real uptime (not just a successful dial) prevents an
			// accept-then-drop server from pinning the loop at a ~1s spin.
			if uptime >= healthyConn {
				backoff = time.Second
			}
			fmt.Fprintf(cmd.ErrOrStderr(), "connection lost (%v); reconnecting in %s\n", err, backoff)
			select {
			case <-ctx.Done():
				return nil
			case <-time.After(backoff):
			}
			if backoff *= 2; backoff > maxBackoff {
				backoff = maxBackoff
			}
		}
	},
}

// maxWatchChannels mirrors the server's per-client subscription cap
// (maxSubscriptionsPerClient). Past it the server answers
// "subscription rejected for: <ch>" and the channel silently receives nothing,
// so bb refuses locally instead. Each connection is a fresh client and bb never
// unsubscribes, so at or under this cap neither server cap can fire.
const maxWatchChannels = 100

// watchChannels validates and de-duplicates the requested channels (the server
// accepts a repeated subscription without counting it), defaulting to blocks.
func watchChannels(args []string) ([]string, error) {
	if len(args) == 0 {
		return []string{"blocks"}, nil
	}
	seen := make(map[string]bool, len(args))
	channels := make([]string, 0, len(args))
	for _, ch := range args {
		if err := validateWatchChannel(ch); err != nil {
			return nil, err
		}
		if !seen[ch] {
			seen[ch] = true
			channels = append(channels, ch)
		}
	}
	if len(channels) > maxWatchChannels {
		return nil, fmt.Errorf("too many channels: %d distinct (the server allows at most %d per connection)", len(channels), maxWatchChannels)
	}
	return channels, nil
}

// websocketURL converts the HTTP base URL into the /ws endpoint URL.
func websocketURL(base string) (string, error) {
	u, err := url.Parse(base)
	if err != nil {
		return "", err
	}
	switch u.Scheme {
	case "https":
		u.Scheme = "wss"
	case "http":
		u.Scheme = "ws"
	default:
		return "", fmt.Errorf("unsupported scheme %q", u.Scheme)
	}
	u.Path = strings.TrimRight(u.Path, "/") + "/ws"
	return u.String(), nil
}

// streamOnce connects, subscribes, and pumps messages until the connection
// drops or the context is cancelled. The returned duration reports how long the
// connection was actually established (zero if the dial failed), so the caller
// can reset its backoff only for connections that stayed up long enough to be
// healthy.
func streamOnce(cmd *cobra.Command, wsURL string, channels []string) (time.Duration, error) {
	ctx := cmd.Context()
	dialer := websocket.Dialer{HandshakeTimeout: 15 * time.Second}
	// The server's CheckOrigin rejects origin-less upgrades (non-browser
	// clients must declare themselves) and accepts only a fixed allowlist of
	// bananablocks.com origins, whatever host serves it; see wsOrigin.
	hdr := http.Header{"Origin": {wsOrigin(host())}}
	conn, resp, err := dialer.DialContext(ctx, wsURL, hdr)
	if err != nil {
		if errors.Is(err, websocket.ErrBadHandshake) && resp != nil && resp.StatusCode == http.StatusForbidden {
			return 0, &originRejectedError{}
		}
		return 0, err
	}
	defer conn.Close()
	connectedAt := time.Now()

	for _, ch := range channels {
		// Bound each subscribe write so a stalled server can't block here
		// indefinitely (the ping goroutine below applies the same deadline).
		if err := conn.SetWriteDeadline(time.Now().Add(writeWait)); err != nil {
			return time.Since(connectedAt), err
		}
		if err := conn.WriteMessage(websocket.TextMessage, []byte("subscribe:"+ch)); err != nil {
			return time.Since(connectedAt), err
		}
	}
	fmt.Fprintf(cmd.ErrOrStderr(), "connected to %s, subscribed: %s\n", wsURL, strings.Join(channels, ", "))

	// Keepalive: bound each read with a deadline that pongs refresh, so a
	// silently dropped connection (half-open TCP, no FIN) surfaces an error
	// within pongWait instead of blocking ReadMessage forever and defeating the
	// reconnect loop.
	if err := conn.SetReadDeadline(time.Now().Add(pongWait)); err != nil {
		return time.Since(connectedAt), err
	}
	conn.SetPongHandler(func(string) error {
		return conn.SetReadDeadline(time.Now().Add(pongWait))
	})

	// A single writer goroutine: it pings on a period and closes the connection
	// when the context is cancelled so ReadMessage unblocks promptly on Ctrl-C.
	// gorilla/websocket forbids concurrent writers, so all writes after
	// subscription live here (the read loop below only reads).
	done := make(chan struct{})
	defer close(done)
	go func() {
		ticker := time.NewTicker(pingPeriod)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				conn.Close()
				return
			case <-done:
				return
			case <-ticker.C:
				_ = conn.SetWriteDeadline(time.Now().Add(writeWait))
				if err := conn.WriteMessage(websocket.PingMessage, nil); err != nil {
					return
				}
			}
		}
	}()

	for {
		_, msg, err := conn.ReadMessage()
		if err != nil {
			return time.Since(connectedAt), err
		}
		if err := rejectedChannel(msg); err != nil {
			return time.Since(connectedAt), err
		}
		fmt.Fprintln(cmd.OutOrStdout(), string(msg))
	}
}

// wsAllowedOrigins mirrors the server's fixed WebSocket CheckOrigin
// allowlist. It does not follow the host serving the hub: a testnet node or a
// self-hosted instance at http://<ip>:8080 accepts these origins too, and
// rejects its own.
var wsAllowedOrigins = map[string]bool{
	"https://bananablocks.com":      true,
	"https://www.bananablocks.com":  true,
	"https://dev.bananablocks.com":  true,
	"https://test.bananablocks.com": true,
}

// wsOrigin picks the Origin to send for host: the host's own origin when the
// server allowlists it, otherwise https://bananablocks.com, which every
// deployment accepts.
func wsOrigin(h string) string {
	if u, err := url.Parse(h); err == nil && u.Scheme != "" && u.Host != "" {
		if o := strings.ToLower(u.Scheme + "://" + u.Host); wsAllowedOrigins[o] {
			return o
		}
	}
	return defaultHost
}

// originRejectedError is a 403 on the WebSocket handshake: the server refused
// the Origin. Reconnecting sends the same Origin, so the watch loop exits.
type originRejectedError struct{}

func (e *originRejectedError) Error() string {
	return "server rejected the WebSocket Origin (403); see /api/docs#websocket"
}

// channelRejectedError is the server refusing a subscribe channel's name.
// Reconnecting cannot fix it, so the watch loop exits instead of idling on a
// subscription that never receives events.
type channelRejectedError struct{ msg string }

func (e *channelRejectedError) Error() string { return "server rejected the subscription: " + e.msg }

// rejectedChannel reports a server error frame that rejects a channel name
// ({"error":"invalid subscribe channel: <ch>"}); every other frame is nil.
func rejectedChannel(msg []byte) error {
	var frame struct {
		Error string `json:"error"`
	}
	if json.Unmarshal(msg, &frame) != nil || !strings.HasPrefix(frame.Error, "invalid subscribe channel: ") {
		return nil
	}
	return &channelRejectedError{msg: frame.Error}
}

// validateWatchChannel checks a channel against the server's subscribe grammar
// (blocks, mempool, lock|spend:address:<addr>, lock|spend:scripthash:<hex>,
// tx:<hex>) so a misspelt name fails before connecting. Address checksums are
// left to the server, whose rejection also ends the command.
func validateWatchChannel(ch string) error {
	ok := false
	switch {
	case ch == "blocks", ch == "mempool":
		ok = true
	case strings.HasPrefix(ch, "tx:"):
		ok = isLowerHex64(strings.TrimPrefix(ch, "tx:"))
	case strings.HasPrefix(ch, "lock:"), strings.HasPrefix(ch, "spend:"):
		_, sel, _ := strings.Cut(ch, ":")
		if addr, isAddr := strings.CutPrefix(sel, "address:"); isAddr {
			ok = addr != ""
		} else if sh, isSH := strings.CutPrefix(sel, "scripthash:"); isSH {
			ok = isLowerHex64(sh)
		}
	}
	if !ok {
		return fmt.Errorf("invalid channel %q: want blocks, mempool, lock:address:<addr>, spend:address:<addr>, lock:scripthash:<hash>, spend:scripthash:<hash> or tx:<txid> (hashes and txids in 64 lowercase hex)", truncateArg(ch))
	}
	return nil
}

func isLowerHex64(s string) bool {
	return len(s) == 64 && hexRe.MatchString(s) && s == strings.ToLower(s)
}

func init() {
	watchCmd.Flags().BoolVar(&watchNoReconnect, "no-reconnect", false, "exit when the connection drops")
	rootCmd.AddCommand(watchCmd)
}
