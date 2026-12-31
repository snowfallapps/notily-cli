package main

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"time"
)

const defaultServer = "https://api.notily.app"

type profile struct {
	Server string `json:"server"`
	ID     string `json:"endpoint_id"`
	Token  string `json:"token"`
}

var (
	macUUID      = regexp.MustCompile(`"IOPlatformUUID" = "([a-fA-F0-9-]{36})"`)
	endpointUUID = regexp.MustCompile(`^[a-f0-9]{8}(-[a-f0-9]{4}){3}-[a-f0-9]{12}$`)
)

func run(ctx context.Context, args []string) error {
	if len(args) == 3 && args[0] == "__presence" && args[2] == "--service" {
		err := runPresence(ctx, args[1], false)
		if errors.Is(err, errNotSignedIn) || errors.Is(err, errUnauthorized) {
			return nil
		}
		return err
	}
	if len(args) == 2 && args[0] == "__presence" {
		if err := runPresence(ctx, args[1], true); err != nil {
			fmt.Fprintln(os.Stdout, "error: "+err.Error())
			return err
		}
		return nil
	}
	if len(args) == 0 || args[0] == "--help" || args[0] == "-h" {
		printHelp()
		return nil
	}
	if len(args) == 1 && args[0] == "--version" {
		fmt.Println("notily", version)
		return nil
	}
	if args[0] == "help" {
		return commandHelp(strings.Join(args[1:], " "))
	}
	if len(args) > 1 && args[1] == "help" && len(commandActions[args[0]]) > 0 {
		return commandHelp(strings.Join(append([]string{args[0]}, args[2:]...), " "))
	}
	if len(args) == 2 || len(args) == 3 && len(commandActions[args[0]]) > 0 {
		last := args[len(args)-1]
		if last == "--help" || last == "-h" {
			return commandHelp(strings.Join(args[:len(args)-1], " "))
		}
	}
	if err := validateCommand(args); err != nil {
		return err
	}

	path := os.Getenv("NOTILY_CLI_CONFIG")
	if path == "" {
		dir, err := os.UserConfigDir()
		if err != nil {
			return err
		}
		path = filepath.Join(dir, "notily", "endpoint.json")
	}

	if args[0] == "doctor" {
		return runDoctor(ctx, path, args[1:])
	}
	if args[0] == "hooks" {
		return runHooks(ctx, path, args[1:])
	}
	if args[0] == "name" && len(args) == 1 {
		return commandHelp("name")
	}
	if args[0] == "autostart" && len(args) == 1 {
		return commandHelp("autostart")
	}

	if args[0] == "login" {
		flags := flag.NewFlagSet("login", flag.ContinueOnError)
		address := flags.String("server", "", "Notily server URL (defaults to the saved server or local server)")
		name := flags.String("name", "", "endpoint name (defaults to the computer name)")
		force := flags.Bool("force-reauth", false, "authorize again even if the saved session is valid")
		if err := parseFlags(flags, args[1:]); err != nil {
			if errors.Is(err, flag.ErrHelp) {
				return nil
			}
			return err
		}
		if flags.NArg() != 0 {
			return errors.New("use notily login [--server URL] [--name NAME] [--force-reauth]")
		}
		return login(ctx, path, *address, *name, *force, connectAfterLogin)
	}

	client, err := loadProfile(path)
	if args[0] == "status" && errors.Is(err, errNotSignedIn) {
		fmt.Println("✅ Signed out.")
		return nil
	}
	if err != nil {
		return err
	}

	settingsPath := defaultsPath(path, client.ID)
	switch args[0] {
	case "encryption":
		return runEncryption(ctx, client, path, args[1:])
	case "autostart":
		if len(args) != 2 || args[1] != "enable" {
			return errors.New("use notily autostart enable")
		}
		if err := enableStartup(ctx, path); err != nil {
			if ctx.Err() != nil {
				return errors.New(startupCanceledMessage)
			}
			return fmt.Errorf("could not enable automatic startup: %w", err)
		}
		fmt.Println("Notily CLI will launch automatically at startup.")
		return nil
	case "name":
		return runName(ctx, client, args[1:])
	case "status":
		if len(args) != 1 {
			return errors.New("status does not take arguments")
		}
		return printStatus(ctx, path, client)
	case "messages":
		return runMessages(ctx, client, path, settingsPath, args[1:])
	case "logs":
		return runWorkspaceLogs(ctx, client, args[1:])
	case "defaults":
		return runDefaults(ctx, client, settingsPath, args[1:])
	case "topics":
		return runTopic(ctx, client, settingsPath, args[1:])
	case "endpoints":
		if len(args) == 1 {
			return commandHelp("endpoints")
		}
		if args[1] != "list" {
			return errors.New("use notily endpoints list")
		}
		return runDestinationList(ctx, client, settingsPath, "endpoint", args[2:])
	case "send":
		return runSend(ctx, client, settingsPath, args[1:])
	case "logout":
		if len(args) != 1 {
			return errors.New("logout does not take arguments")
		}
		if err := stopPresence(ctx, path); err != nil {
			return err
		}
		err := request(ctx, client, http.MethodPost, "/api/auth/logout", nil, nil)
		if err != nil && !errors.Is(err, errUnauthorized) {
			return err
		}
		if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		fmt.Println("Signed out.")
	}
	return nil
}

func serverURL(address string) (*url.URL, error) {
	parsed, err := url.Parse(address)
	if err != nil || parsed.Host == "" || parsed.User != nil || parsed.RawQuery != "" || parsed.Fragment != "" ||
		(parsed.Path != "" && parsed.Path != "/") {
		return nil, errors.New("server must be an HTTPS origin or a local HTTP origin")
	}
	host := strings.ToLower(parsed.Hostname())
	loopback := host == "localhost" || strings.HasSuffix(host, ".localhost") || net.ParseIP(host).IsLoopback()
	if parsed.Scheme != "https" && !(parsed.Scheme == "http" && loopback) {
		return nil, errors.New("use an HTTPS server URL or a local HTTP URL")
	}
	return parsed, nil
}

func defaultEndpointName(ctx context.Context) string {
	device, name := "Linux", ""
	if runtime.GOOS == "darwin" {
		device = "Mac"
		output, err := exec.CommandContext(ctx, "/usr/sbin/scutil", "--get", "ComputerName").Output()
		if err == nil {
			name = strings.TrimSpace(string(output))
		}
	} else {
		hostname, _ := os.Hostname()
		name, _, _ = strings.Cut(hostname, ".")
	}
	if name == "" {
		name = "Device"
	}
	displayName := []rune(device + " · CLI · " + name)
	return string(displayName[:min(len(displayName), 80)])
}

func deviceBinding(ctx context.Context) (string, error) {
	var id string
	switch runtime.GOOS {
	case "darwin":
		output, err := exec.CommandContext(ctx, "/usr/sbin/ioreg", "-rd1", "-c", "IOPlatformExpertDevice").Output()
		if err != nil {
			return "", fmt.Errorf("read Mac device identity: %w", err)
		}
		if match := macUUID.FindSubmatch(output); len(match) == 2 {
			id = strings.ToLower(string(match[1]))
		}
	case "linux":
		for _, path := range []string{"/etc/machine-id", "/var/lib/dbus/machine-id"} {
			data, err := os.ReadFile(path)
			if err != nil {
				continue
			}
			candidate := strings.ToLower(strings.TrimSpace(string(data)))
			if decoded, err := hex.DecodeString(candidate); err == nil && len(decoded) == 16 &&
				candidate != strings.Repeat("0", 32) {
				id = candidate
				break
			}
		}
	default:
		return "", errors.New("device binding supports macOS and Linux")
	}
	if id == "" {
		return "", errors.New("could not read a stable device identity")
	}
	// Keep the binding namespace stable across executable renames.
	hash := hmac.New(sha256.New, []byte("notily-cli/device-binding/v1"))
	_, _ = hash.Write([]byte(runtime.GOOS + ":" + id))
	return hex.EncodeToString(hash.Sum(nil)), nil
}

var errUnauthorized = errors.New("sign-in rejected or expired; run `notily login` to sign in again")

func request(ctx context.Context, client profile, method, path string, input, output any) error {
	response, err := doRequest(ctx, client, method, path, input, "", 10*time.Second)
	if err != nil {
		return fmt.Errorf("could not reach the Notily server: %w", err)
	}
	defer response.Body.Close()
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		return requestStatusError{response.StatusCode, readRequestError(response)}
	}
	if output == nil {
		return nil
	}
	if err := json.NewDecoder(io.LimitReader(response.Body, 1<<20)).Decode(output); err != nil {
		return fmt.Errorf("could not read the Notily server response: %w", err)
	}
	return nil
}

func doRequest(ctx context.Context, client profile, method, path string, input any, key string, timeout time.Duration) (*http.Response, error) {
	var body io.Reader
	var contentType string
	if input != nil {
		data, err := json.Marshal(input)
		if err != nil {
			return nil, err
		}
		body = bytes.NewReader(data)
		contentType = "application/json"
	}
	return doRequestBody(ctx, client, method, path, body, contentType, key, timeout)
}

func doRequestBody(ctx context.Context, client profile, method, path string, body io.Reader, contentType, key string, timeout time.Duration) (*http.Response, error) {
	server, err := serverURL(client.Server)
	if err != nil {
		return nil, err
	}
	server.Path, server.RawQuery, _ = strings.Cut(path, "?")
	req, err := http.NewRequestWithContext(ctx, method, server.String(), body)
	if err != nil {
		return nil, err
	}
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	if client.Token != "" {
		req.Header.Set("Authorization", "Bearer "+client.Token)
	}

	if key != "" {
		req.Header.Set("Idempotency-Key", key)
	}
	// Go can replay a POST with an Idempotency-Key on a reused connection.
	// Only the sender decides whether to submit another message attempt.
	if method == http.MethodPost && strings.HasPrefix(path, "/api/v1/messages") {
		req.GetBody = nil
	}
	httpClient := &http.Client{Timeout: timeout, CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}}
	return httpClient.Do(req)
}

var errNotSignedIn = errors.New("run notily login first")

func loadProfile(path string) (profile, error) {
	var client profile
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return client, errNotSignedIn
	}
	if err != nil {
		return client, err
	}
	if json.Unmarshal(data, &client) != nil || client.Token == "" || !endpointUUID.MatchString(client.ID) {
		return client, errNotSignedIn
	}
	if server, err := serverURL(client.Server); err == nil && server.Scheme == "https" {
		switch strings.ToLower(server.Host) {
		case "login.notily.app", "console.notily.app", "login.notily.app:443", "console.notily.app:443":
			client.Server = defaultServer
		}
	}
	return client, nil
}

func saveProfile(path string, client profile) error {
	return saveJSON(path, client)
}

func saveJSON(path string, value any) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	file, err := os.CreateTemp(dir, ".notily-*")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	if err := json.NewEncoder(file).Encode(value); err != nil {
		file.Close()
		return err
	}
	if err := file.Sync(); err != nil {
		file.Close()
		return err
	}
	if err := file.Close(); err != nil {
		return err
	}
	if err := os.Rename(file.Name(), path); err != nil {
		return err
	}
	parent, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer parent.Close()
	return parent.Sync()
}
