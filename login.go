package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"runtime"
	"strconv"
	"strings"
	"time"
)

type deviceAuthorization struct {
	DeviceCode      string `json:"device_code"`
	UserCode        string `json:"user_code"`
	VerificationURI string `json:"verification_uri"`
	ExpiresIn       int    `json:"expires_in"`
	Interval        int    `json:"interval"`
}

// loginSession is the server's redeemed session. Keep the display name out of
// the saved profile so it is always taken from the current server identity.
type loginSession struct {
	profile
	EndpointName string `json:"endpoint_name"`
}

func writeLoginIdentity(w io.Writer, status, name, id string) {
	fmt.Fprintf(w, "✅ %s\nEndpoint name: %s\nEndpoint ID:   %s\n", status, name, id)
}

func login(ctx context.Context, path, address, name string, force bool, connect func(context.Context, string, string) error) error {
	previous, err := loadProfile(path)
	if err != nil && !errors.Is(err, errNotSignedIn) {
		return fmt.Errorf("load login: %w", err)
	}
	if address == "" {
		address = previous.Server
		if address == "" {
			address = defaultServer
		}
	}
	server, err := serverURL(address)
	if err != nil {
		return err
	}
	priorServer, err := serverURL(previous.Server)
	sameServer := err == nil && priorServer.Scheme == server.Scheme && strings.EqualFold(priorServer.Host, server.Host)
	if sameServer && !force {
		endpointName, err := currentName(ctx, previous)
		if err == nil {
			writeLoginIdentity(os.Stdout, "Already signed in.", endpointName, previous.ID)
			return connect(ctx, path, previous.ID)
		}
		if !errors.Is(err, errUnauthorized) {
			return fmt.Errorf("check saved login: %w", err)
		}
	}

	installation, err := deviceBinding(ctx)
	if err != nil {
		return err
	}
	if name == "" {
		name = defaultEndpointName(ctx)
	}
	var authorization deviceAuthorization
	err = request(ctx, profile{Server: address}, http.MethodPost, "/api/auth/device/start?verification_uri_version=2", map[string]string{
		"platform": runtime.GOOS, "name": name, "installation": installation,
	}, &authorization)
	if err != nil {
		return fmt.Errorf("start browser authorization: %w", err)
	}
	if !authorization.valid() {
		return errors.New("invalid browser authorization response")
	}
	fmt.Fprintf(os.Stderr, "Open %s in a browser and authorize the endpoint.\n", authorization.verificationLink())

	session, err := waitForDeviceAuthorization(ctx, address, authorization)
	if err != nil {
		return err
	}
	client := session.profile
	saved := false
	defer func() {
		if !saved {
			cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
			defer cancel()
			_ = request(cleanup, client, http.MethodPost, "/api/auth/logout", nil, nil)
		}
	}()
	if err := stopPresence(ctx, path); err != nil {
		return err
	}
	if err := saveProfile(path, client); err != nil {
		return fmt.Errorf("save login: %w", err)
	}
	saved = true

	if sameServer && previous.Token != client.Token {
		err := request(ctx, previous, http.MethodPost, "/api/auth/logout", nil, nil)
		if err != nil && !errors.Is(err, errUnauthorized) {
			fmt.Fprintf(os.Stderr, "Could not revoke the previous login: %v\n", err)
		}
	}
	writeLoginIdentity(os.Stdout, "Signed in.", session.EndpointName, client.ID)
	return connect(ctx, path, client.ID)
}

func connectAfterLogin(ctx context.Context, path, endpointID string) error {
	if err := startPresence(ctx, path, endpointID); err != nil {
		return fmt.Errorf("signed in, but could not start receiving messages: %w. Run `notily login` to try again", err)
	}
	if runtime.GOOS == "darwin" || runtime.GOOS == "linux" {
		if err := enableStartup(ctx, path); err != nil {
			if ctx.Err() != nil {
				fmt.Fprintln(os.Stderr, startupCanceledMessage)
			} else if !errors.Is(err, errTemporaryExecutable) {
				fmt.Fprintf(os.Stderr, "Could not enable automatic startup: %v. You can still send and receive messages during this boot. To enable automatic startup later, run `notily autostart enable`.\n", err)
			}
		}
	}
	return nil
}

func (authorization deviceAuthorization) verificationLink() string {
	// The short-lived user code identifies the approval request. The private
	// device credential stays in the CLI and is never placed in a browser URL.
	uri, _ := url.Parse(authorization.VerificationURI)
	uri.Fragment = url.Values{"code": {authorization.UserCode}}.Encode()
	return uri.String()
}

func (authorization deviceAuthorization) valid() bool {
	if len(authorization.DeviceCode) != 43 || len(authorization.UserCode) != 9 || authorization.UserCode[4] != '-' ||
		strings.Trim(authorization.UserCode[:4]+authorization.UserCode[5:], "ABCDEFGHJKLMNPQRSTUVWXYZ23456789") != "" ||
		authorization.ExpiresIn <= 0 || authorization.ExpiresIn > 900 ||
		authorization.Interval <= 0 || authorization.Interval > authorization.ExpiresIn {
		return false
	}
	uri, err := url.Parse(authorization.VerificationURI)
	if err != nil || (uri.Path != "/authorize-device" && uri.Path != "/device") || uri.RawQuery != "" || uri.ForceQuery || uri.Fragment != "" {
		return false
	}
	uri.Path, uri.RawPath = "", ""
	_, err = serverURL(uri.String())
	return err == nil
}

func waitForDeviceAuthorization(ctx context.Context, address string, authorization deviceAuthorization) (loginSession, error) {
	waitCtx, cancel := context.WithTimeout(ctx, time.Duration(authorization.ExpiresIn)*time.Second)
	defer cancel()

	interval := time.Duration(authorization.Interval) * time.Second
	delay := interval
	for {
		timer := time.NewTimer(delay)
		select {
		case <-waitCtx.Done():
			timer.Stop()
			if ctx.Err() != nil {
				return loginSession{}, ctx.Err()
			}
			return loginSession{}, errors.New("device authorization expired; run notily login again")
		case <-timer.C:
		}

		response, err := doRequest(waitCtx, profile{Server: address}, http.MethodPost, "/api/auth/device/redeem",
			map[string]string{"device_code": authorization.DeviceCode}, "", 10*time.Second)
		if err != nil {
			delay = max(interval, min(30*time.Second, delay*2))
			continue
		}
		status := response.StatusCode
		if status == http.StatusOK {
			client := loginSession{profile: profile{Server: address}}
			err := json.NewDecoder(io.LimitReader(response.Body, 1<<20)).Decode(&client)
			response.Body.Close()
			if err != nil {
				// The server returns the same session when a successful response is lost.
				delay = max(interval, min(30*time.Second, delay*2))
				continue
			}
			if !endpointUUID.MatchString(client.ID) || len(client.Token) != 43 || client.Server != address || client.EndpointName == "" {
				return loginSession{}, errors.New("incomplete login response")
			}
			return client, nil
		}
		response.Body.Close()
		switch {
		case status == http.StatusAccepted || status == http.StatusTooManyRequests:
			delay = interval
			if seconds, err := strconv.Atoi(response.Header.Get("Retry-After")); err == nil &&
				seconds > 0 && seconds <= authorization.ExpiresIn {
				delay = max(delay, time.Duration(seconds)*time.Second)
			}
		case status >= 500:
			delay = max(interval, min(30*time.Second, delay*2))
		case status == http.StatusGone:
			return loginSession{}, errors.New("device authorization expired or is no longer available; run notily login again")
		case status == http.StatusForbidden:
			return loginSession{}, errors.New("this endpoint is unavailable")
		default:
			return loginSession{}, fmt.Errorf("redeem browser authorization: server returned %s", response.Status)
		}
	}
}
