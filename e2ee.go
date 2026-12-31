package main

import (
	"bytes"
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf8"

	jose "github.com/go-jose/go-jose/v4"
)

const identityType = "notily-e2ee-identity+jws"
const messageType = "notily-e2ee-message+jws"

type e2eeIdentity struct {
	EndpointID    string          `json:"endpoint_id"`
	Version       int             `json:"version"`
	EncryptionKey json.RawMessage `json:"encryption_key"`
	SigningKey    json.RawMessage `json:"signing_key"`
	EncryptionKid string          `json:"encryption_kid"`
	SigningKid    string          `json:"signing_kid"`
}
type e2eePrivate struct {
	Version    int             `json:"version,omitempty"`
	Encryption jose.JSONWebKey `json:"encryption"`
	Signing    jose.JSONWebKey `json:"signing"`
}
type e2eeClaims struct {
	Attachment    *fileDescriptor `json:"attachment,omitempty"`
	Version       int             `json:"v"`
	ID            string          `json:"id"`
	Workspace     string          `json:"workspace_id"`
	From          string          `json:"from"`
	To            string          `json:"to"`
	Issued        string          `json:"issued_at"`
	Expires       string          `json:"expires_at"`
	SenderKid     string          `json:"sender_signing_kid"`
	RecipientKid  string          `json:"recipient_encryption_kid"`
	Title         string          `json:"title"`
	Content       string          `json:"content"`
	CorrelationID string          `json:"correlation_id,omitempty"`
	ReplyTo       string          `json:"reply_to,omitempty"`
}

func thumb(key jose.JSONWebKey) (string, error) {
	h, err := key.Thumbprint(crypto.SHA256)
	return base64.RawURLEncoding.EncodeToString(h), err
}
func parsePublic(raw json.RawMessage, kid string) (jose.JSONWebKey, error) {
	var fields map[string]string
	var key jose.JSONWebKey
	if _, err := strictObject(raw); err != nil {
		return key, err
	}
	if json.Unmarshal(raw, &fields) != nil || len(fields) != 4 || fields["kty"] != "EC" || fields["crv"] != "P-256" {
		return key, errors.New("invalid encryption identity")
	}
	for _, part := range []string{"x", "y"} {
		b, e := base64.RawURLEncoding.DecodeString(fields[part])
		if e != nil || len(b) != 32 || base64.RawURLEncoding.EncodeToString(b) != fields[part] {
			return key, errors.New("invalid encryption identity")
		}
	}
	if json.Unmarshal(raw, &key) != nil || !key.Valid() || !key.IsPublic() {
		return key, errors.New("invalid encryption identity")
	}
	pub, ok := key.Key.(*ecdsa.PublicKey)
	if !ok || pub.Curve != elliptic.P256() {
		return key, errors.New("invalid encryption identity")
	}
	got, e := thumb(key)
	if e != nil || got != kid {
		return key, errors.New("invalid encryption identity fingerprint")
	}
	return key, nil
}
func (i e2eeIdentity) validate() error {
	if !endpointUUID.MatchString(i.EndpointID) || i.Version < 1 || i.EncryptionKid == i.SigningKid {
		return errors.New("invalid encryption identity")
	}
	if _, err := parsePublic(i.EncryptionKey, i.EncryptionKid); err != nil {
		return err
	}
	_, err := parsePublic(i.SigningKey, i.SigningKid)
	return err
}
func (p e2eePrivate) identity(endpoint string) (e2eeIdentity, error) {
	if !p.Encryption.Valid() || !p.Signing.Valid() || p.Encryption.IsPublic() || p.Signing.IsPublic() {
		return e2eeIdentity{}, errors.New("invalid local encryption keys")
	}
	en, sg := p.Encryption.Public(), p.Signing.Public()
	ek, err := thumb(en)
	if err != nil {
		return e2eeIdentity{}, err
	}
	sk, err := thumb(sg)
	if err != nil {
		return e2eeIdentity{}, err
	}
	e, err := json.Marshal(en)
	if err != nil {
		return e2eeIdentity{}, err
	}
	s, err := json.Marshal(sg)
	if err != nil {
		return e2eeIdentity{}, err
	}
	version := p.Version
	if version == 0 {
		version = 1
	}
	id := e2eeIdentity{endpoint, version, e, s, ek, sk}
	return id, id.validate()
}
func newE2EEPrivate() (e2eePrivate, error) {
	e, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return e2eePrivate{}, err
	}
	s, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	return e2eePrivate{Encryption: jose.JSONWebKey{Key: e}, Signing: jose.JSONWebKey{Key: s}, Version: 1}, err
}
func e2eeDir(path string, client profile) string {
	raw := sha256.Sum256([]byte(strings.TrimRight(client.Server, "/") + "\x00" + client.ID))
	return filepath.Join(filepath.Dir(path), "e2ee", hex.EncodeToString(raw[:]))
}
func loadE2EEPrivate(path string, client profile) (e2eePrivate, error) {
	var p e2eePrivate
	dir := e2eeDir(path, client)
	if err := ensureE2EEDirectory(dir); err != nil {
		return p, err
	}
	keyFile := filepath.Join(dir, "identity.json")
	unlock, err := lockInbox(keyFile)
	if err != nil {
		return p, err
	}
	defer unlock()
	if info, err := os.Lstat(keyFile); err == nil {
		if !info.Mode().IsRegular() || info.Mode().Perm() != 0600 {
			return p, errors.New("unsafe local encryption key permissions")
		}
		data, err := os.ReadFile(keyFile)
		if err != nil {
			return p, err
		}
		if len(data) > 8192 || json.Unmarshal(data, &p) != nil {
			return p, errors.New("invalid local encryption keys")
		}
		_, err = p.identity(client.ID)
		return p, err
	} else if !errors.Is(err, os.ErrNotExist) {
		return p, err
	}
	p, err = newE2EEPrivate()
	if err != nil {
		return p, err
	}
	return p, saveJSON(keyFile, p)
}
func compactSign(p e2eePrivate, kid, typ string, payload any) (string, error) {
	data, err := json.Marshal(payload)
	if err != nil {
		return "", err
	}
	opts := (&jose.SignerOptions{}).WithType(jose.ContentType(typ)).WithHeader("kid", kid)
	signer, err := jose.NewSigner(jose.SigningKey{Algorithm: jose.ES256, Key: p.Signing.Key}, opts)
	if err != nil {
		return "", err
	}
	signed, err := signer.Sign(data)
	if err != nil {
		return "", err
	}
	return signed.CompactSerialize()
}
func registerE2EE(ctx context.Context, client profile, path string) (e2eePrivate, e2eeIdentity, error) {
	if _, err := os.Stat(filepath.Join(e2eeDir(path, client), "identity.pending.json")); err == nil {
		return e2eePrivate{}, e2eeIdentity{}, errors.New("encryption rotation pending; run notily encryption rotate --yes")
	} else if !errors.Is(err, os.ErrNotExist) {
		return e2eePrivate{}, e2eeIdentity{}, err
	}
	p, err := loadE2EEPrivate(path, client)
	if err != nil {
		return p, e2eeIdentity{}, err
	}
	id, err := p.identity(client.ID)
	if err != nil {
		return p, id, err
	}
	proof, err := identityProof(p, id)
	if err != nil {
		return p, id, err
	}
	var response e2eeIdentity
	err = request(ctx, client, "PUT", "/api/v1/e2ee/identity", map[string]any{"encryption_key": id.EncryptionKey, "signing_key": id.SigningKey, "proof": proof}, &response)
	if err != nil {
		return p, id, err
	}
	if response.validate() != nil || !sameIdentity(id, response) {
		return p, id, errors.New("encryption identity changed")
	}
	return p, id, nil
}
func identityProof(p e2eePrivate, id e2eeIdentity) (string, error) {
	return compactSign(p, id.SigningKid, identityType, map[string]any{"v": 1, "purpose": "register", "endpoint_id": id.EndpointID, "encryption_kid": id.EncryptionKid, "signing_kid": id.SigningKid})
}
func sameIdentity(a, b e2eeIdentity) bool {
	return a.EndpointID == b.EndpointID && a.Version == b.Version && a.EncryptionKid == b.EncryptionKid && a.SigningKid == b.SigningKid
}
func pinIdentity(path string, client profile, workspace string, id e2eeIdentity) error {
	if !endpointUUID.MatchString(workspace) || id.validate() != nil {
		return errors.New("invalid encryption directory identity")
	}
	pinPath := filepath.Join(e2eeDir(path, client), "pin-"+workspace+"-"+id.EndpointID+".json")
	unlock, err := lockInbox(pinPath)
	if err != nil {
		return err
	}
	defer unlock()
	data, err := os.ReadFile(pinPath)
	if err == nil {
		var old e2eeIdentity
		if json.Unmarshal(data, &old) != nil || !sameIdentity(old, id) {
			return errors.New("encryption key changed; verify the recipient")
		}
		return nil
	}
	if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return saveJSON(pinPath, id)
}
func verifyDirectory(ctx context.Context, client profile, path, workspace string, id e2eeIdentity) error {
	var current e2eeIdentity
	if err := request(ctx, client, "GET", "/api/v1/e2ee/identity?workspace="+url.QueryEscape(workspace)+"&endpoint="+url.QueryEscape(id.EndpointID), nil, &current); err != nil {
		return err
	}
	if !sameIdentity(current, id) || current.validate() != nil {
		return errors.New("encryption directory changed")
	}
	return pinIdentity(path, client, workspace, current)
}
func sealE2EE(p e2eePrivate, claims e2eeClaims, target e2eeIdentity) (string, error) {
	if target.validate() != nil || target.EncryptionKid != claims.RecipientKid || target.EndpointID != claims.To {
		return "", errors.New("invalid recipient encryption identity")
	}
	return sealJOSE(p, claims.SenderKid, messageType, claims, target)
}

func sealJOSE(p e2eePrivate, kid, typ string, claims any, target e2eeIdentity) (string, error) {
	public, err := parsePublic(target.EncryptionKey, target.EncryptionKid)
	if err != nil {
		return "", err
	}
	jws, err := compactSign(p, kid, typ, claims)
	if err != nil {
		return "", err
	}
	opts := (&jose.EncrypterOptions{}).WithContentType("JOSE")
	enc, err := jose.NewEncrypter(jose.A256GCM, jose.Recipient{Algorithm: jose.ECDH_ES_A256KW, Key: public.Key, KeyID: target.EncryptionKid}, opts)
	if err != nil {
		return "", err
	}
	encrypted, err := enc.Encrypt([]byte(jws))
	if err != nil {
		return "", err
	}
	out, err := encrypted.CompactSerialize()
	if len(out) > 131072 {
		return "", errors.New("encrypted message too large")
	}
	return out, err
}
func checkHeader(compact string, allowed map[string]string, names ...string) error {
	head, _, ok := strings.Cut(compact, ".")
	if !ok {
		return errors.New("invalid encrypted message header")
	}
	data, err := base64.RawURLEncoding.DecodeString(head)
	if err != nil {
		return err
	}
	values, err := strictObject(data)
	if err != nil {
		return err
	}
	for k, v := range allowed {
		var got string
		if json.Unmarshal(values[k], &got) != nil || got != v {
			return errors.New("invalid encrypted message header")
		}
		delete(values, k)
	}
	for _, name := range names {
		if name == "epk" {
			fields, err := strictObject(values[name])
			if err != nil {
				return err
			}
			if raw, ok := fields["kid"]; ok {
				var id string
				// JOSESwift supplies a random uppercase UUID for the optional
				// ephemeral JWK kid. It is not an endpoint ID or a trust input.
				if json.Unmarshal(raw, &id) != nil || !endpointUUID.MatchString(strings.ToLower(id)) {
					return errors.New("invalid ephemeral encryption key ID")
				}
				delete(fields, "kid")
			}
			public, err := json.Marshal(fields)
			if err != nil {
				return err
			}
			var key jose.JSONWebKey
			if json.Unmarshal(public, &key) != nil {
				return errors.New("invalid ephemeral encryption key")
			}
			kid, err := thumb(key)
			if err != nil {
				return err
			}
			if _, err = parsePublic(public, kid); err != nil {
				return err
			}
		}
		delete(values, name)
	}
	if len(values) != 0 {
		return errors.New("unsupported encrypted message header")
	}
	return nil
}
func openE2EE(p e2eePrivate, envelope string, sender e2eeIdentity, expected e2eeClaims, now time.Time) (e2eeClaims, error) {
	var c e2eeClaims
	if len(envelope) > 131072 || sender.validate() != nil || sender.SigningKid != expected.SenderKid || sender.EndpointID != expected.From {
		return c, errors.New("invalid encrypted message")
	}
	if err := checkHeader(envelope, map[string]string{"alg": "ECDH-ES+A256KW", "enc": "A256GCM", "kid": expected.RecipientKid, "cty": "JOSE"}, "epk"); err != nil {
		return c, err
	}
	jwe, err := jose.ParseEncrypted(envelope, []jose.KeyAlgorithm{jose.ECDH_ES_A256KW}, []jose.ContentEncryption{jose.A256GCM})
	if err != nil {
		return c, errors.New("invalid encrypted message")
	}
	clear, err := jwe.Decrypt(p.Encryption.Key)
	if err != nil {
		return c, errors.New("cannot decrypt message")
	}
	compact := string(clear)
	if err := checkHeader(compact, map[string]string{"alg": "ES256", "kid": expected.SenderKid, "typ": messageType}); err != nil {
		return c, err
	}
	jws, err := jose.ParseSigned(compact, []jose.SignatureAlgorithm{jose.ES256})
	if err != nil {
		return c, errors.New("invalid signed message")
	}
	key, err := parsePublic(sender.SigningKey, sender.SigningKid)
	if err != nil {
		return c, err
	}
	claims, err := jws.Verify(key.Key)
	if err != nil {
		return c, errors.New("message signature invalid")
	}
	fields, err := strictObject(claims)
	if err != nil {
		return c, err
	}
	for _, k := range []string{"v", "id", "workspace_id", "from", "to", "issued_at", "expires_at", "sender_signing_kid", "recipient_encryption_kid", "title", "content"} {
		if len(fields[k]) == 0 || string(fields[k]) == "null" {
			return c, errors.New("missing signed message claim")
		}
		delete(fields, k)
	}
	for _, k := range []string{"correlation_id", "reply_to", "attachment"} {
		delete(fields, k)
	}
	if len(fields) != 0 {
		return c, errors.New("unsupported signed message claim")
	}
	if json.Unmarshal(claims, &c) != nil {
		return c, errors.New("invalid signed message claims")
	}
	if c.Version != 1 || c.ID != expected.ID || c.Workspace != expected.Workspace || c.From != expected.From || c.To != expected.To || c.Issued != expected.Issued || c.Expires != expected.Expires || c.SenderKid != expected.SenderKid || c.RecipientKid != expected.RecipientKid || c.CorrelationID != expected.CorrelationID || c.ReplyTo != expected.ReplyTo {
		return c, errors.New("encrypted message context mismatch")
	}
	if utf8.RuneCountInString(c.Title) > maxTitleCharacters || utf8.RuneCountInString(c.Content) > maxContentCharacters || !utf8.ValidString(c.Title) || !utf8.ValidString(c.Content) {
		return c, errors.New("invalid encrypted message size")
	}
	if !dispatchID.MatchString(c.ID) || !endpointUUID.MatchString(c.Workspace) || !endpointUUID.MatchString(c.To) || !endpointUUID.MatchString(c.From) {
		return c, errors.New("invalid signed message claims")
	}
	issue, e := time.Parse(time.RFC3339, c.Issued)
	expire, e2 := time.Parse(time.RFC3339, c.Expires)
	if e != nil || e2 != nil || expire.Sub(issue) < time.Minute || expire.Sub(issue) > 24*time.Hour || !now.Before(expire) || issue.After(now.Add(time.Minute)) {
		return c, errors.New("encrypted message expired or invalid")
	}
	return c, nil
}

func strictObject(data []byte) (map[string]json.RawMessage, error) {
	d := json.NewDecoder(bytes.NewReader(data))
	token, err := d.Token()
	if err != nil || token != json.Delim('{') {
		return nil, errors.New("invalid encrypted message JSON")
	}
	obj := map[string]json.RawMessage{}
	for d.More() {
		k, err := d.Token()
		if err != nil {
			return nil, err
		}
		key, ok := k.(string)
		if !ok {
			return nil, errors.New("invalid JSON key")
		}
		if _, ok = obj[key]; ok {
			return nil, errors.New("duplicate JSON key")
		}
		var raw json.RawMessage
		if err = d.Decode(&raw); err != nil {
			return nil, err
		}
		obj[key] = raw
	}
	if t, e := d.Token(); e != nil || t != json.Delim('}') {
		return nil, errors.New("invalid JSON object")
	}
	if d.Decode(new(any)) != io.EOF {
		return nil, errors.New("trailing JSON data")
	}
	return obj, nil
}

func ensureE2EEDirectory(dir string) error {
	// Never follow a symlink in the managed encryption directory.
	for _, path := range []string{filepath.Dir(dir), dir} {
		if err := os.Mkdir(path, 0700); err != nil && !errors.Is(err, os.ErrExist) {
			return err
		}
		info, err := os.Lstat(path)
		if err != nil {
			return err
		}
		if !info.IsDir() || info.Mode().Perm() != 0700 {
			return errors.New("unsafe local encryption directory permissions")
		}
	}
	return nil
}
