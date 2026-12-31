package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
)

type frame struct {
	Encryption    string          `json:"encryption,omitempty"`
	E2EE          *encryptedFrame `json:"e2ee,omitempty"`
	Type          string          `json:"type"`
	ID            string          `json:"id"`
	To            string          `json:"to,omitempty"`
	From          string          `json:"from,omitempty"`
	Text          string          `json:"text,omitempty"`
	Title         string          `json:"title,omitempty"`
	Content       string          `json:"content,omitempty"`
	Code          string          `json:"code,omitempty"`
	WorkspaceID   string          `json:"workspace_id,omitempty"`
	WorkspaceName string          `json:"workspace_name,omitempty"`
	FromEndpoint  *endpointRef    `json:"from_endpoint,omitempty"`
	ToEndpoint    *endpointRef    `json:"to_endpoint,omitempty"`
	Topics        []namedRef      `json:"topics,omitempty"`
	FromName      string          `json:"from_name,omitempty"`
	CreatedAt     *time.Time      `json:"created_at,omitempty"`
	CorrelationID string          `json:"correlation_id,omitempty"`
	ReplyTo       string          `json:"reply_to,omitempty"`
	Attachment    *messageFileRef `json:"attachment,omitempty"`
}

// Release builds set version with the Go linker's -X flag.
var version = "dev"

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := run(ctx, os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, err)
		var outcome sendExit
		switch {
		case errors.As(err, &outcome):
			os.Exit(outcome.code)
		case len(os.Args) > 1 && os.Args[1] == "send":
			os.Exit(3)
		default:
			os.Exit(1)
		}
	}
}

func openStream(ctx context.Context, client profile, mode string) (*websocket.Conn, error) {
	server, err := serverURL(client.Server)
	if err != nil {
		return nil, err
	}
	if server.Scheme == "https" {
		server.Scheme = "wss"
	} else {
		server.Scheme = "ws"
	}
	server.Path = "/api/stream"
	query := url.Values{"mode": {mode}}
	server.RawQuery = query.Encode()
	dialCtx, finishDial := context.WithTimeout(ctx, 5*time.Second)
	defer finishDial()
	conn, response, err := websocket.Dial(dialCtx, server.String(), &websocket.DialOptions{
		HTTPHeader: http.Header{"Authorization": {"Bearer " + client.Token}},
	})
	if err != nil {
		if response != nil && response.StatusCode == http.StatusUnauthorized {
			return nil, errUnauthorized
		}
		if response != nil && response.StatusCode == http.StatusConflict {
			if mode == "presence" {
				return nil, requestStatusError{response.StatusCode, errors.New("this endpoint is already online through another connection")}
			}
			return nil, requestStatusError{response.StatusCode, errors.New("the receiving connection is unavailable")}
		}
		if response != nil {
			return nil, requestStatusError{response.StatusCode, fmt.Errorf("connect endpoint: %w", err)}
		}
		return nil, fmt.Errorf("connect endpoint: %w", err)
	}
	conn.SetReadLimit(64 << 10)
	return conn, nil
}

func write(ctx context.Context, conn *websocket.Conn, value frame) error {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	return wsjson.Write(ctx, conn, value)
}
