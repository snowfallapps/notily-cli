package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/hkdf"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"
)

const recordSize = 65536
const recordPlain = recordSize - 17

type fileDescriptor struct {
	FileID          string `json:"file_id"`
	CipherID        string `json:"cipher_id"`
	Format          string `json:"format"`
	Key             string `json:"key"`
	SHA256          string `json:"sha256"`
	Size            int    `json:"size"`
	CiphertextSize  int    `json:"ciphertext_size"`
	Name            string `json:"name"`
	MediaType       string `json:"media_type"`
	MetadataVersion int    `json:"metadata_version"`
}

func fileAEAD(key, salt []byte) (cipher.AEAD, []byte, error) {
	k, err := hkdf.Key(sha256.New, key, salt, "Content-Encoding: aes128gcm\x00", 16)
	if err != nil {
		return nil, nil, err
	}
	nonce, err := hkdf.Key(sha256.New, key, salt, "Content-Encoding: nonce\x00", 12)
	if err != nil {
		return nil, nil, err
	}
	block, err := aes.NewCipher(k)
	if err != nil {
		return nil, nil, err
	}
	aead, err := cipher.NewGCM(block)
	return aead, nonce, err
}
func fileNonce(base []byte, seq uint64) []byte {
	n := append([]byte(nil), base...)
	var s [8]byte
	binary.BigEndian.PutUint64(s[:], seq)
	for i := range s {
		n[4+i] ^= s[i]
	}
	return n
}
func encryptFile(data, key, salt []byte, id string) ([]byte, error) {
	if len(data) == 0 || len(data) > maxAttachmentBytes || len(key) != 32 || len(salt) != 16 || !endpointUUID.MatchString(id) {
		return nil, errors.New("invalid encrypted attachment")
	}
	aead, base, err := fileAEAD(key, salt)
	if err != nil {
		return nil, err
	}
	out := append([]byte(nil), salt...)
	out = binary.BigEndian.AppendUint32(out, recordSize)
	out = append(out, 36)
	out = append(out, []byte(id)...)
	for seq := uint64(0); len(data) > 0; seq++ {
		n := min(len(data), recordPlain)
		plain := append([]byte(nil), data[:n]...)
		data = data[n:]
		marker := byte(1)
		if len(data) == 0 {
			marker = 2
		}
		plain = append(plain, marker)
		out = aead.Seal(out, fileNonce(base, seq), plain, nil)
	}
	return out, nil
}
func digest64(data []byte) string {
	h := sha256.Sum256(data)
	return base64.RawURLEncoding.EncodeToString(h[:])
}
func decryptFile(data []byte, d fileDescriptor) ([]byte, error) {
	key, err := base64.RawURLEncoding.DecodeString(d.Key)
	if err != nil || len(key) != 32 || d.Format != "rfc8188-aes128gcm" || d.MetadataVersion < 1 || d.Size <= 0 || d.Size > maxAttachmentBytes || !endpointUUID.MatchString(d.FileID) || !endpointUUID.MatchString(d.CipherID) || len(data) != d.CiphertextSize || len(data) != d.Size+57+17*((d.Size+recordPlain-1)/recordPlain) || len(data) < 74 || digest64(data) != d.SHA256 {
		return nil, errors.New("attachment authentication failed")
	}
	if binary.BigEndian.Uint32(data[16:20]) != recordSize || data[20] != 36 || string(data[21:57]) != d.CipherID {
		return nil, errors.New("invalid encrypted attachment header")
	}
	aead, base, err := fileAEAD(key, data[:16])
	if err != nil {
		return nil, err
	}
	data = data[57:]
	out := make([]byte, 0, d.Size)
	for seq := uint64(0); len(data) > 0; seq++ {
		n := min(len(data), recordSize)
		p, err := aead.Open(nil, fileNonce(base, seq), data[:n], nil)
		if err != nil || len(p) < 2 {
			return nil, errors.New("attachment authentication failed")
		}
		data = data[n:]
		expected := byte(1)
		if len(data) == 0 {
			expected = 2
		}
		if p[len(p)-1] != expected || expected == 1 && len(p) != recordPlain+1 {
			return nil, errors.New("invalid encrypted attachment record")
		}
		out = append(out, p[:len(p)-1]...)
	}
	if len(out) != d.Size {
		return nil, errors.New("attachment length mismatch")
	}
	return out, nil
}
func stageEncryptedFile(ctx context.Context, client profile, prep preparedMessage, file *messageFile) (*fileDescriptor, error) {
	if file == nil {
		return nil, nil
	}
	var stage struct {
		FileID   string `json:"file_id"`
		CipherID string `json:"cipher_id"`
	}
	if err := request(ctx, client, "POST", "/api/v1/e2ee/files/prepare", map[string]any{"workspace": prep.Workspace, "purpose": "message", "prepare_id": prep.ID, "storage": "shared"}, &stage); err != nil {
		return nil, err
	}
	if !endpointUUID.MatchString(stage.FileID) || !endpointUUID.MatchString(stage.CipherID) {
		return nil, errors.New("invalid encrypted file stage")
	}
	key := make([]byte, 32)
	salt := make([]byte, 16)
	if _, err := rand.Read(key); err != nil {
		return nil, err
	}
	if _, err := rand.Read(salt); err != nil {
		return nil, err
	}
	encrypted, err := encryptFile(file.Data, key, salt, stage.CipherID)
	if err != nil {
		return nil, err
	}
	mediaType := file.MediaType
	if mediaType == "" {
		mediaType = http.DetectContentType(file.Data)
	}
	d := &fileDescriptor{stage.FileID, stage.CipherID, "rfc8188-aes128gcm", base64.RawURLEncoding.EncodeToString(key), digest64(encrypted), len(file.Data), len(encrypted), file.Name, mediaType, 1}
	path := "/api/v1/e2ee/files/" + stage.FileID
	response, err := doRequestBody(ctx, client, "PUT", inWorkspace(path+"/ciphertext", prep.Workspace), bytes.NewReader(encrypted), "application/octet-stream", "", 4*time.Minute)
	if err != nil {
		return nil, err
	}
	defer response.Body.Close()
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		return nil, readRequestError(response)
	}
	var result struct {
		FileID   string `json:"file_id"`
		CipherID string `json:"cipher_id"`
		Size     int    `json:"ciphertext_size"`
		Hash     string `json:"sha256"`
	}
	if json.NewDecoder(io.LimitReader(response.Body, 1<<20)).Decode(&result) != nil || result.FileID != d.FileID || result.CipherID != d.CipherID || result.Size != d.CiphertextSize || result.Hash != d.SHA256 {
		return nil, errors.New("encrypted file storage verification failed")
	}
	return d, nil
}

func uploadExternalFile(ctx context.Context, client profile, path string, data []byte, mediaType, disposition string) error {
	server, err := serverURL(client.Server)
	if err != nil {
		return err
	}
	server.Path, server.RawQuery, _ = strings.Cut(path, "?")
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, server.String(), bytes.NewReader(data))
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+client.Token)
	req.Header.Set("Content-Type", mediaType)
	req.Header.Set("Content-Disposition", disposition)
	httpClient := &http.Client{Timeout: 4 * time.Minute, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	response, err := httpClient.Do(req)
	if err != nil {
		return err
	}
	defer response.Body.Close()
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		return readRequestError(response)
	}
	return nil
}

func validFileMediaType(value string) bool {
	if len(value) == 0 || len(value) > 255 || strings.IndexFunc(value, func(r rune) bool { return r < 32 || r > 126 }) >= 0 {
		return false
	}
	mediaType, _, err := mime.ParseMediaType(value)
	if err != nil {
		return false
	}
	major, minor, ok := strings.Cut(mediaType, "/")
	return ok && major != "" && minor != "" && !strings.ContainsAny(major+minor, "/*")
}
func validFileDescriptor(d fileDescriptor) bool {
	key, err := base64.RawURLEncoding.DecodeString(d.Key)
	hash, e := base64.RawURLEncoding.DecodeString(d.SHA256)
	return err == nil && len(key) == 32 && e == nil && len(hash) == 32 && d.Format == "rfc8188-aes128gcm" && d.MetadataVersion >= 1 && d.Size > 0 && d.Size <= maxAttachmentBytes && d.Name != "" && validFileMediaType(d.MediaType) && endpointUUID.MatchString(d.FileID) && endpointUUID.MatchString(d.CipherID) && d.CiphertextSize == d.Size+57+17*((d.Size+recordPlain-1)/recordPlain)
}

func findDownloadDescriptor(inbox, settingsPath, server, value string) (*fileDescriptor, error) {
	target, err := messageAttachmentLink(server, value)
	if err != nil {
		return nil, err
	}
	unlock, err := lockInbox(inbox)
	if err != nil {
		return nil, err
	}
	defer unlock()
	match := func(ref *messageFileRef, d *fileDescriptor) bool {
		if ref == nil || d == nil {
			return false
		}
		link, err := messageAttachmentLink(server, ref.URL)
		return err == nil && link.String() == target.String()
	}
	file, err := os.Open(inbox)
	if err == nil {
		defer file.Close()
		scanner := bufio.NewScanner(file)
		scanner.Buffer(make([]byte, 4096), 2<<20)
		for scanner.Scan() {
			var e receivedEvent
			if json.Unmarshal(scanner.Bytes(), &e) == nil && match(e.Attachment, e.EncryptedAttachment) {
				return e.EncryptedAttachment, nil
			}
		}
		if err := scanner.Err(); err != nil {
			return nil, err
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	files, err := os.ReadDir(sentDirectory(settingsPath))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	for _, f := range files {
		if f.IsDir() || !strings.HasSuffix(f.Name(), ".json") {
			continue
		}
		data, err := os.ReadFile(filepath.Join(sentDirectory(settingsPath), f.Name()))
		if err != nil {
			return nil, err
		}
		var e sentMessage
		if json.Unmarshal(data, &e) == nil && match(e.Attachment, e.EncryptedAttachment) {
			return e.EncryptedAttachment, nil
		}
	}
	return nil, nil
}

func stageExternalCopy(ctx context.Context, client profile, prep preparedMessage, d *fileDescriptor, file *messageFile) error {
	disposition := mime.FormatMediaType("attachment", map[string]string{"filename": d.Name})
	return uploadExternalFile(ctx, client, inWorkspace("/api/v1/e2ee/files/"+d.FileID+"/external", prep.Workspace), file.Data, d.MediaType, disposition)
}
