package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

const maxAttachmentBytes = 100 << 20

type messageFileRef struct {
	ID         string `json:"id,omitempty"`
	CipherID   string `json:"cipher_id,omitempty"`
	Encryption string `json:"encryption,omitempty"`
	Name       string `json:"name"`
	Size       int    `json:"size"`
	MediaType  string `json:"media_type,omitempty"`
	URL        string `json:"url,omitempty"`
}

type messageFile struct {
	messageFileRef
	Data []byte `json:"data"`
}

func loadMessageFile(ctx context.Context, client profile, workspaceID, path string) (*messageFile, error) {
	if path == "" {
		return nil, errors.New("--attach requires a file path")
	}
	var limit struct {
		MaxBytes int64 `json:"max_bytes"`
	}
	if err := request(ctx, client, http.MethodGet, inWorkspace("/api/v1/attachments/limits", workspaceID)+"&large_attachments=1", nil, &limit); err != nil {
		return nil, fmt.Errorf("read attachment limit: %w", err)
	}
	if limit.MaxBytes <= 0 || limit.MaxBytes > maxAttachmentBytes {
		return nil, errors.New("invalid attachment limit")
	}
	info, err := os.Stat(path)
	if err != nil {
		return nil, fmt.Errorf("find attachment: %w", err)
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("attachment %q must be a regular file", path)
	}
	file, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("open attachment: %w", err)
	}
	defer file.Close()
	data, err := io.ReadAll(io.LimitReader(file, limit.MaxBytes+1))
	if err != nil {
		return nil, fmt.Errorf("read attachment: %w", err)
	}
	if len(data) == 0 {
		return nil, fmt.Errorf("attachment %q is empty", path)
	}
	if int64(len(data)) > limit.MaxBytes {
		return nil, fmt.Errorf("attachment %q exceeds the %d-byte limit", path, limit.MaxBytes)
	}
	return &messageFile{messageFileRef: messageFileRef{Name: filepath.Base(path), Size: len(data)}, Data: data}, nil
}

func postMessage(ctx context.Context, client profile, path string, input any, key string, file *messageFile) (*http.Response, error) {
	if file == nil {
		return doRequest(ctx, client, http.MethodPost, path, input, key, 20*time.Second)
	}
	var body bytes.Buffer
	form := multipart.NewWriter(&body)
	part, err := form.CreateFormField("message")
	if err != nil {
		return nil, err
	}
	if err := json.NewEncoder(part).Encode(input); err != nil {
		return nil, err
	}
	part, err = form.CreateFormFile("attachment", file.Name)
	if err != nil {
		return nil, err
	}
	if _, err := part.Write(file.Data); err != nil {
		return nil, err
	}
	if err := form.Close(); err != nil {
		return nil, err
	}
	timeout := 45 * time.Second
	if len(file.Data) > 30<<20 {
		timeout = 4 * time.Minute
	}
	return doRequestBody(ctx, client, http.MethodPost, path, &body, form.FormDataContentType(), key, timeout)
}

func saveMessageFile(dir, name string, data []byte) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	file, err := os.CreateTemp(dir, ".notily-*")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	defer file.Close()
	if _, err := file.Write(data); err != nil {
		return err
	}
	if err := file.Sync(); err != nil {
		return err
	}
	if err := file.Close(); err != nil {
		return err
	}
	return os.Rename(file.Name(), filepath.Join(dir, name))
}

func messageAttachmentLink(server, value string) (*url.URL, error) {
	origin, err := serverURL(server)
	if err != nil {
		return nil, err
	}
	link, err := origin.Parse(value)
	if err != nil || link.Scheme != origin.Scheme || link.Host != origin.Host ||
		link.User != nil || link.Fragment != "" || link.RawPath != "" {
		return nil, errors.New("invalid Notily attachment URL")
	}
	if code, ok := strings.CutPrefix(strings.TrimPrefix(link.Path, "/api"), "/a/"); ok {
		decoded, err := base64.RawURLEncoding.Strict().DecodeString(code)
		if len(code) == 22 && err == nil && len(decoded) == 16 {
			return link, nil
		}
	}
	if id, ok := strings.CutPrefix(link.Path, "/api/v1/e2ee/files/"); ok {
		if id, ok := strings.CutSuffix(id, "/download"); ok && endpointUUID.MatchString(id) {
			return link, nil
		}
	}
	id, prefix := strings.CutPrefix(link.Path, "/api/v1/messages/")
	id, suffix := strings.CutSuffix(id, "/attachment")
	if !prefix || !suffix || !dispatchID.MatchString(id) {
		return nil, errors.New("invalid Notily attachment URL")
	}
	return link, nil
}

func downloadMessageFile(ctx context.Context, client profile, value, destination string) error {
	return downloadWithDescriptor(ctx, client, value, destination, nil)
}
func downloadWithDescriptor(ctx context.Context, client profile, value, destination string, descriptor *fileDescriptor) error {
	link, err := messageAttachmentLink(client.Server, value)
	if err != nil {
		return err
	}
	if descriptor == nil && strings.HasPrefix(link.Path, "/api/v1/e2ee/files/") {
		return errors.New("encrypted attachment key unavailable")
	}
	if descriptor != nil && strings.HasPrefix(link.Path, "/api/v1/e2ee/files/") {
		response, err := doRequestBody(ctx, client, "GET", link.RequestURI(), nil, "", "", 4*time.Minute)
		if err != nil {
			return err
		}
		defer response.Body.Close()
		if response.StatusCode != 200 {
			return readRequestError(response)
		}
		data, err := io.ReadAll(io.LimitReader(response.Body, int64(descriptor.CiphertextSize)+1))
		if err != nil {
			return err
		}
		plain, err := decryptFile(data, *descriptor)
		if err != nil {
			return err
		}
		target, err := os.OpenFile(destination, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
		if err != nil {
			return err
		}
		saved := false
		defer func() {
			target.Close()
			if !saved {
				os.Remove(destination)
			}
		}()
		if _, err = target.Write(plain); err != nil {
			return err
		}
		if err = target.Close(); err != nil {
			return err
		}
		saved = true
		return nil
	}
	query := link.Query()
	query.Set("link", "1")
	query.Del("preview")
	link.RawQuery = query.Encode()
	var signed struct {
		URL string `json:"url"`
	}
	if err := request(ctx, client, http.MethodGet, link.RequestURI(), nil, &signed); err != nil {
		return err
	}
	download, err := http.NewRequestWithContext(ctx, http.MethodGet, signed.URL, nil)
	if err != nil || download.URL.Scheme != "https" || download.URL.Host == "" || download.URL.User != nil {
		return errors.New("invalid download URL")
	}
	file, err := os.OpenFile(destination, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	saved := false
	defer func() {
		_ = file.Close()
		if !saved {
			_ = os.Remove(destination)
		}
	}()
	response, err := http.DefaultClient.Do(download)
	if err != nil {
		return errors.New("could not download the attachment")
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return fmt.Errorf("download failed (HTTP %d)", response.StatusCode)
	}
	if descriptor != nil {
		data, err := io.ReadAll(io.LimitReader(response.Body, int64(descriptor.CiphertextSize)+1))
		if err != nil {
			return err
		}
		plain, err := decryptFile(data, *descriptor)
		if err != nil {
			return err
		}
		if _, err = file.Write(plain); err != nil {
			return err
		}
	} else if _, err := io.Copy(file, response.Body); err != nil {
		return fmt.Errorf("save attachment: %w", err)
	}
	if err := file.Close(); err != nil {
		return err
	}
	saved = true
	return nil
}

func lockInbox(path string) (func(), error) {
	lock, err := os.OpenFile(path+".lock", os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	for {
		err = syscall.Flock(int(lock.Fd()), syscall.LOCK_EX)
		if !errors.Is(err, syscall.EINTR) {
			break
		}
	}
	if err != nil {
		lock.Close()
		return nil, err
	}
	if err := recoverReceipt(path); err != nil {
		lock.Close()
		return nil, fmt.Errorf("recover pending message receipt: %w", err)
	}
	if err := finishInboxClear(path); err != nil {
		lock.Close()
		return nil, fmt.Errorf("finish clearing local inbox: %w", err)
	}
	return func() { _ = lock.Close() }, nil
}
