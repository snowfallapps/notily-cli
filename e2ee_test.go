package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	jose "github.com/go-jose/go-jose/v4"
)

type vectorKey struct {
	Private jose.JSONWebKey `json:"private"`
	Public  json.RawMessage `json:"public"`
	Kid     string          `json:"kid"`
}
type vectorIdentity struct {
	Encryption vectorKey `json:"encryption"`
	Signing    vectorKey `json:"signing"`
}
type vectorFixture struct {
	Claims    e2eeClaims     `json:"claims"`
	Envelope  string         `json:"envelope"`
	Sender    vectorIdentity `json:"sender"`
	Recipient vectorIdentity `json:"recipient"`
	TestNow   time.Time      `json:"test_now"`
	Files     map[string]struct {
		Key        string `json:"key"`
		Salt       string `json:"salt"`
		CipherID   string `json:"cipher_id"`
		SHA        string `json:"sha256"`
		PlainSHA   string `json:"plaintext_sha256"`
		Size       int    `json:"size"`
		CipherSize int    `json:"ciphertext_size"`
		Fixture    string `json:"fixture"`
		PlainText  string `json:"plaintext_utf8"`
	} `json:"files"`
}

func loadVector(t *testing.T) vectorFixture {
	t.Helper()
	b, err := os.ReadFile("testdata/e2ee/v1.json")
	if err != nil {
		t.Fatal(err)
	}
	var v vectorFixture
	if err := json.Unmarshal(b, &v); err != nil {
		t.Fatal(err)
	}
	return v
}

// JOSESwift's ECKeyPair creates an uppercase UUID kid on its ephemeral JWK.
// It is optional metadata, not the canonical ID of a persistent endpoint.
func TestE2EEEphemeralJWKUUIDCase(t *testing.T) {
	v := loadVector(t)
	expected := map[string]string{"alg": "ECDH-ES+A256KW", "enc": "A256GCM", "kid": v.Claims.RecipientKid, "cty": "JOSE"}
	for _, tc := range []struct {
		name  string
		kid   any
		field string
		value any
		valid bool
	}{
		{name: "no kid", valid: true},
		{name: "lowercase UUID", kid: "12345678-abcd-4abc-8abc-123456789abc", valid: true},
		{name: "JOSESwift uppercase UUID", kid: "12345678-ABCD-4ABC-8ABC-123456789ABC", valid: true},
		{name: "mixed case UUID", kid: "12345678-aBcD-4AbC-8aBc-123456789aBc", valid: true},
		{name: "malformed UUID", kid: "12345678-ABCD-4ABC-8ABC-123456789ABZ"},
		{name: "non-string kid", kid: 42},
		{name: "private key forbidden", kid: "12345678-ABCD-4ABC-8ABC-123456789ABC", field: "d", value: "private"},
		{name: "invalid public point", kid: "12345678-ABCD-4ABC-8ABC-123456789ABC", field: "x", value: "invalid"},
		{name: "unexpected JWK field", kid: "12345678-ABCD-4ABC-8ABC-123456789ABC", field: "use", value: "enc"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var epk map[string]any
			if err := json.Unmarshal(v.Sender.Encryption.Public, &epk); err != nil {
				t.Fatal(err)
			}
			delete(epk, "kid")
			if tc.kid != nil {
				epk["kid"] = tc.kid
			}
			if tc.field != "" {
				epk[tc.field] = tc.value
			}
			header := map[string]any{"alg": expected["alg"], "enc": expected["enc"], "kid": expected["kid"], "cty": expected["cty"], "epk": epk}
			data, err := json.Marshal(header)
			if err != nil {
				t.Fatal(err)
			}
			err = checkHeader(base64.RawURLEncoding.EncodeToString(data)+".fixture", expected, "epk")
			if (err == nil) != tc.valid {
				t.Fatalf("header acceptance = %v, want %v (%v)", err == nil, tc.valid, err)
			}
		})
	}
	sender := e2eePrivate{Encryption: v.Sender.Encryption.Private, Signing: v.Sender.Signing.Private}
	identity, err := sender.identity(v.Claims.From)
	if err != nil {
		t.Fatal(err)
	}
	identity.EndpointID = "12345678-ABCD-4ABC-8ABC-123456789ABC"
	if identity.validate() == nil {
		t.Fatal("uppercase persistent endpoint ID must still be rejected")
	}
}

func TestE2EEInterop(t *testing.T) {
	v := loadVector(t)
	sender := e2eePrivate{Encryption: v.Sender.Encryption.Private, Signing: v.Sender.Signing.Private}
	recipient := e2eePrivate{Encryption: v.Recipient.Encryption.Private, Signing: v.Recipient.Signing.Private}
	id, err := sender.identity(v.Claims.From)
	if err != nil {
		t.Fatal(err)
	}
	target, err := recipient.identity(v.Claims.To)
	if err != nil {
		t.Fatal(err)
	}
	if id.SigningKid != v.Claims.SenderKid || target.EncryptionKid != v.Claims.RecipientKid {
		t.Fatal("fixture thumbprint mismatch")
	}
	jsBytes, err := os.ReadFile("testdata/e2ee/js-produced.json")
	if err != nil {
		t.Fatal(err)
	}
	var js vectorFixture
	if err := json.Unmarshal(jsBytes, &js); err != nil {
		t.Fatal(err)
	}
	generated, err := sealE2EE(sender, v.Claims, target)
	if err != nil {
		t.Fatal(err)
	}
	for _, envelope := range []string{v.Envelope, js.Envelope, generated} {
		got, err := openE2EE(recipient, envelope, id, v.Claims, v.TestNow)
		if err != nil || got.Title != v.Claims.Title || got.Content != v.Claims.Content {
			t.Fatalf("interop failed: %v", err)
		}
		for _, change := range []func(*e2eeClaims){func(c *e2eeClaims) { c.ID = "11112233445566778899aabbccddeeff" }, func(c *e2eeClaims) { c.Workspace = "00000000-0000-4000-8000-000000000009" }, func(c *e2eeClaims) { c.To = c.From }, func(c *e2eeClaims) { c.CorrelationID = "wrong" }} {
			wrong := v.Claims
			change(&wrong)
			if _, err := openE2EE(recipient, envelope, id, wrong, v.TestNow); err == nil {
				t.Fatal("accepted wrong context")
			}
		}
		if _, err := openE2EE(sender, envelope, id, v.Claims, v.TestNow); err == nil {
			t.Fatal("accepted wrong key")
		}
		if _, err := openE2EE(recipient, envelope, id, v.Claims, v.TestNow.Add(24*time.Hour)); err == nil {
			t.Fatal("accepted expired message")
		}
		parts := strings.Split(envelope, ".")
		cipher, _ := base64.RawURLEncoding.DecodeString(parts[3])
		cipher[0] ^= 1
		parts[3] = base64.RawURLEncoding.EncodeToString(cipher)
		if _, err := openE2EE(recipient, strings.Join(parts, "."), id, v.Claims, v.TestNow); err == nil {
			t.Fatal("accepted tampered ciphertext")
		}
	}
}
func TestFileInterop(t *testing.T) {
	v := loadVector(t)
	for name, f := range v.Files {
		t.Run(name, func(t *testing.T) {
			ciphertext, err := os.ReadFile(filepath.Join("testdata/e2ee", f.Fixture))
			if err != nil {
				t.Fatal(err)
			}
			d := fileDescriptor{FileID: f.CipherID, CipherID: f.CipherID, Format: "rfc8188-aes128gcm", Key: f.Key, SHA256: f.SHA, Size: f.Size, CiphertextSize: f.CipherSize, Name: "fixture", MediaType: "application/octet-stream", MetadataVersion: 1}
			plain, err := decryptFile(ciphertext, d)
			if err != nil || digest64(plain) != f.PlainSHA {
				t.Fatalf("file interop failed: %v", err)
			}
			key, _ := base64.RawURLEncoding.DecodeString(f.Key)
			salt, _ := base64.RawURLEncoding.DecodeString(f.Salt)
			generated, err := encryptFile(plain, key, salt, f.CipherID)
			if err != nil || digest64(generated) != f.SHA {
				t.Fatalf("file encryption mismatch: %v", err)
			}
			if _, err := decryptFile(ciphertext[:len(ciphertext)-1], d); err == nil {
				t.Fatal("accepted truncation")
			}
			broken := append([]byte(nil), ciphertext...)
			broken[len(broken)-1] ^= 1
			d.SHA256 = digest64(broken)
			if _, err := decryptFile(broken, d); err == nil {
				t.Fatal("accepted bad tag")
			}
		})
	}
}
func TestReplaySurvivesClear(t *testing.T) {
	dir := t.TempDir()
	path := inboxPath(filepath.Join(dir, "endpoint.json"), "00000000-0000-4000-8000-000000000001")
	event := receivedEvent{Type: "message.received", ID: "id", Replay: &replayMarker{"key", "digest", time.Now().Add(time.Hour)}}
	record := func(e receivedEvent) (bool, error) {
		unlock, err := lockInbox(path)
		if err != nil {
			return false, err
		}
		defer unlock()
		f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
		if err != nil {
			return false, err
		}
		defer f.Close()
		return recordAuthenticatedEvent(f, e)
	}
	first, err := record(event)
	if err != nil || !first {
		t.Fatalf("first: %v %v", first, err)
	}
	first, err = record(event)
	if err != nil || first {
		t.Fatalf("duplicate: %v %v", first, err)
	}
	unlock, err := lockInbox(path)
	if err != nil {
		t.Fatal(err)
	}
	err = clearInbox(path)
	unlock()
	if err != nil {
		t.Fatal(err)
	}
	first, err = record(event)
	if err != nil || first {
		t.Fatalf("post-clear replay: %v %v", first, err)
	}
	event.Replay.Digest = "conflict"
	if _, err := record(event); err == nil {
		t.Fatal("accepted conflicting replay")
	}
	if data, err := os.ReadFile(path); err != nil || len(data) != 0 {
		t.Fatal("replay restored cleared history")
	}
}
func TestHookRejectsUnauthenticatedAndWrongSource(t *testing.T) {
	v := loadVector(t)
	s := hookSettings{allowed: map[string]struct{}{v.Claims.From: {}}, allowedServerReadable: map[string]struct{}{}}
	for _, e := range []receivedEvent{{From: v.Claims.From}, {From: v.Claims.From, Encryption: "server_readable", AuthenticatedSource: "server"}, {From: v.Claims.From, Encryption: "server_readable", AuthenticatedSource: "device"}} {
		result, err := s.handleMessage(context.Background(), e)
		if err != nil || result != nil {
			t.Fatal("unexpected hook authorization")
		}
	}
}

func TestPreparedSendNeverTransmitsPurePlaintext(t *testing.T) {
	v := loadVector(t)
	targetPrivate := e2eePrivate{Encryption: v.Recipient.Encryption.Private, Signing: v.Recipient.Signing.Private}
	target, err := targetPrivate.identity(v.Claims.To)
	if err != nil {
		t.Fatal(err)
	}
	var sender e2eeIdentity
	var preparations atomic.Int32
	var mode atomic.Bool
	now := time.Now().UTC().Truncate(time.Second)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/v1/e2ee/identity":
			var input struct {
				EncryptionKey json.RawMessage `json:"encryption_key"`
				SigningKey    json.RawMessage `json:"signing_key"`
				Proof         string          `json:"proof"`
			}
			if json.NewDecoder(r.Body).Decode(&input) != nil {
				t.Error("invalid registration")
				w.WriteHeader(400)
				return
			}
			var ek, sk jose.JSONWebKey
			if json.Unmarshal(input.EncryptionKey, &ek) != nil || json.Unmarshal(input.SigningKey, &sk) != nil {
				t.Error("bad registration keys")
				w.WriteHeader(400)
				return
			}
			eKid, _ := thumb(ek)
			sKid, _ := thumb(sk)
			sender = e2eeIdentity{v.Claims.From, 1, input.EncryptionKey, input.SigningKey, eKid, sKid}
			if sender.validate() != nil {
				t.Error("invalid identity")
				w.WriteHeader(400)
				return
			}
			if err := checkHeader(input.Proof, map[string]string{"alg": "ES256", "kid": sKid, "typ": identityType}); err != nil {
				t.Error(err)
				w.WriteHeader(400)
				return
			}
			proof, err := jose.ParseSigned(input.Proof, []jose.SignatureAlgorithm{jose.ES256})
			if err != nil {
				t.Error(err)
				w.WriteHeader(400)
				return
			}
			if _, err = proof.Verify(sk.Key); err != nil {
				t.Error(err)
				w.WriteHeader(400)
				return
			}
			json.NewEncoder(w).Encode(sender)
		case "/api/v1/messages/prepare":
			preparations.Add(1)
			data, _ := io.ReadAll(r.Body)
			if bytes.Contains(data, []byte("private-message-canary")) {
				t.Error("prepare leaked plaintext")
			}
			ttl := 180
			prep := preparedMessage{ID: v.Claims.ID, Workspace: v.Claims.Workspace, From: endpointRef{namedRef: namedRef{ID: v.Claims.From}, Kind: "cli"}, Sender: sender, Issued: now.Format(time.RFC3339), Expires: now.Add(time.Duration(ttl) * time.Second).Format(time.RFC3339), PrepareExpires: now.Add(120 * time.Second).Format(time.RFC3339), To: []preparedRecipient{{endpointRef: endpointRef{namedRef: namedRef{ID: target.EndpointID}, Kind: "mobile"}, Encryption: "e2ee", Identity: &target}}}
			if mode.Load() {
				prep.To = append(prep.To, preparedRecipient{endpointRef: endpointRef{namedRef: namedRef{ID: "00000000-0000-4000-8000-000000000008", Name: "External fixture"}, Kind: "webhook"}, Encryption: "server_readable"})
			}
			json.NewEncoder(w).Encode(prep)
		default:
			t.Error("unexpected network route: " + r.URL.Path)
			w.WriteHeader(404)
		}
	}))
	defer srv.Close()
	dir := t.TempDir()
	client := profile{Server: srv.URL, ID: v.Claims.From, Token: "synthetic-token"}
	path := defaultsPath(filepath.Join(dir, "endpoint.json"), client.ID)
	inbox := inboxPath(path, client.ID)
	ttl := 180
	input := sendRequest{Workspace: v.Claims.Workspace, To: []string{target.EndpointID}, Title: "private-message-canary", Content: "private-message-canary", TTL: &ttl}
	first, err := preparedSendForKey(t.Context(), client, path, inbox, "", "same-key", input, nil)
	if err != nil {
		t.Fatal(err)
	}
	wire, err := json.Marshal(first)
	if err != nil || bytes.Contains(wire, []byte("private-message-canary")) {
		t.Fatal("pure device request contains private plaintext")
	}
	c := v.Claims
	c.Issued = now.Format(time.RFC3339)
	c.Expires = now.Add(time.Duration(ttl) * time.Second).Format(time.RFC3339)
	c.SenderKid = sender.SigningKid
	got, err := openE2EE(targetPrivate, first.E2EE.Envelopes[target.EndpointID], sender, c, now)
	if err != nil || got.Title != input.Title {
		t.Fatalf("could not decrypt prepared send: %v", err)
	}
	second, err := preparedSendForKey(t.Context(), client, path, inbox, "", "same-key", input, nil)
	if err != nil {
		t.Fatal(err)
	}
	if preparations.Load() != 1 || second.E2EE.Envelopes[target.EndpointID] != first.E2EE.Envelopes[target.EndpointID] {
		t.Fatal("idempotency re-encrypted original message")
	}
	cache := filepath.Join(sentDirectory(path), "prepared", digest64([]byte("same-key"))+".json")
	before := time.Now().Add(-23*time.Hour - 59*time.Minute)
	if err := os.Chtimes(cache, before, before); err != nil {
		t.Fatal(err)
	}
	within, err := preparedSendForKey(t.Context(), client, path, inbox, "", "same-key", input, nil)
	if err != nil || preparations.Load() != 1 || within.E2EE.Envelopes[target.EndpointID] != first.E2EE.Envelopes[target.EndpointID] {
		t.Fatalf("cache did not replay within 24 hours: %v", err)
	}
	after := time.Now().Add(-24*time.Hour - time.Minute)
	if err := os.Chtimes(cache, after, after); err != nil {
		t.Fatal(err)
	}
	newSend, err := preparedSendForKey(t.Context(), client, path, inbox, "", "same-key", input, nil)
	if err != nil || preparations.Load() != 2 || newSend.E2EE.Envelopes[target.EndpointID] == first.E2EE.Envelopes[target.EndpointID] {
		t.Fatalf("cache failed to prepare again after 24 hours: %v", err)
	}
	input.Title = "other-message"
	if _, err := preparedSendForKey(t.Context(), client, path, inbox, "", "same-key", input, nil); err == nil {
		t.Fatal("accepted changed idempotency request")
	}
	mode.Store(true)
	input.Title = "private-message-canary"
	if _, err := prepareEncryptedSend(t.Context(), client, path, input, false, nil); err == nil {
		t.Fatal("external recipient not explicitly authorized")
	}
	mixed, err := prepareEncryptedSend(t.Context(), client, path, input, true, nil)
	if err != nil || mixed.Title != input.Title || mixed.E2EE.Envelopes[target.EndpointID] == "" {
		t.Fatalf("mixed delivery preparation failed: %v", err)
	}
	input.To = []string{"topic-name:Alerts"}
	if _, err := prepareEncryptedSend(t.Context(), client, path, input, true, nil); err == nil {
		t.Fatal("unscoped approval allowed external Topic delivery")
	}
	input.ExternalScope = mixed.ExternalScope
	if _, err := prepareEncryptedSend(t.Context(), client, path, input, true, nil); err != nil {
		t.Fatalf("matching external routes rejected: %v", err)
	}
	input.ExternalScope = digest64([]byte("previous route"))
	if _, err := prepareEncryptedSend(t.Context(), client, path, input, true, nil); err == nil {
		t.Fatal("stale scope allowed external Topic delivery")
	}
}

func TestTopicConfirmationBindsEligibleExternalRoutes(t *testing.T) {
	first := preparedRecipient{
		endpointRef: endpointRef{namedRef: namedRef{ID: "one", Name: "Alerts"}, Kind: "webhook"},
		Encryption:  "server_readable", RouteVersion: 1,
	}
	second := preparedRecipient{
		endpointRef: endpointRef{namedRef: namedRef{ID: "two", Name: "Team"}, Kind: "email"},
		Encryption:  "server_readable", Code: "recipient_paused",
	}
	prep := preparedMessage{Workspace: "workspace", To: []preparedRecipient{first, second}}
	approved := externalScope(prep)
	if approved == "" {
		t.Fatal("missing approval scope")
	}
	prep.To = []preparedRecipient{first}
	if externalScope(prep) != approved {
		t.Fatal("paused recipient included in the approved scope")
	}
	second.Code = ""
	prep.To = []preparedRecipient{second, first}
	if externalScope(prep) == approved {
		t.Fatal("approval expanded to a new recipient")
	}
	first.RouteVersion++
	prep.To = []preparedRecipient{first}
	if externalScope(prep) == approved {
		t.Fatal("approval survived a routing change")
	}
}

func TestReceiptJournalCrashRecovery(t *testing.T) {
	for _, phase := range []string{"before append", "partial append", "after append", "after marker"} {
		t.Run(phase, func(t *testing.T) {
			dir := t.TempDir()
			path := inboxPath(filepath.Join(dir, "endpoint.json"), "00000000-0000-4000-8000-000000000001")
			old := []byte("{\"type\":\"message.received\"}\n")
			if err := os.WriteFile(path, old, 0600); err != nil {
				t.Fatal(err)
			}
			event := receivedEvent{Type: "message.received", ID: "id", Replay: &replayMarker{"key", "digest", time.Now().Add(time.Hour)}}
			if err := saveJSON(path+".receipt-pending", receiptJournal{int64(len(old)), event}); err != nil {
				t.Fatal(err)
			}
			line, _ := json.Marshal(event)
			line = append(line, '\n')
			file, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0600)
			if err != nil {
				t.Fatal(err)
			}
			switch phase {
			case "partial append":
				_, err = file.Write(line[:len(line)/2])
			case "after append", "after marker":
				_, err = file.Write(line)
			}
			file.Close()
			if err != nil {
				t.Fatal(err)
			}
			if phase == "after marker" {
				if err := saveJSON(receiptMarkerPath(path, event.Replay.Key), event.Replay); err != nil {
					t.Fatal(err)
				}
			}
			unlock, err := lockInbox(path)
			if err != nil {
				t.Fatal(err)
			}
			if err := clearInbox(path); err != nil {
				unlock()
				t.Fatal(err)
			}
			unlock()
			// Simulate the same authenticated delivery after recovery and history clear.
			unlock, err = lockInbox(path)
			if err != nil {
				t.Fatal(err)
			}
			defer unlock()
			file, err = os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0600)
			if err != nil {
				t.Fatal(err)
			}
			defer file.Close()
			if first, err := recordAuthenticatedEvent(file, event); err != nil || first {
				t.Fatalf("replayed crash-recovered receipt: %v %v", first, err)
			}
			data, err := os.ReadFile(path)
			if err != nil || len(data) != 0 {
				t.Fatal("replayed receipt restored cleared history")
			}
		})
	}
}
func TestConcurrentReceiptsOnlyOneFirst(t *testing.T) {
	path := inboxPath(filepath.Join(t.TempDir(), "endpoint.json"), "00000000-0000-4000-8000-000000000001")
	e := receivedEvent{Type: "message.received", ID: "id", Replay: &replayMarker{"key", "digest", time.Now().Add(time.Hour)}}
	var first atomic.Int32
	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			unlock, err := lockInbox(path)
			if err != nil {
				t.Error(err)
				return
			}
			defer unlock()
			f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
			if err != nil {
				t.Error(err)
				return
			}
			defer f.Close()
			ok, err := recordAuthenticatedEvent(f, e)
			if err != nil {
				t.Error(err)
			}
			if ok {
				first.Add(1)
			}
		}()
	}
	wg.Wait()
	if first.Load() != 1 {
		t.Fatalf("first receipts: %d", first.Load())
	}
}
func TestRotationChainRejectsForgedProof(t *testing.T) {
	v := loadVector(t)
	old := e2eePrivate{Encryption: v.Sender.Encryption.Private, Signing: v.Sender.Signing.Private}
	oldID, err := old.identity(v.Claims.From)
	if err != nil {
		t.Fatal(err)
	}
	next, err := newE2EEPrivate()
	if err != nil {
		t.Fatal(err)
	}
	next.Version = 2
	nextID, err := next.identity(v.Claims.From)
	if err != nil {
		t.Fatal(err)
	}
	oldProof, err := compactSign(old, oldID.SigningKid, rotationType, rotationClaims{1, "rotate", oldID.EndpointID, 1, oldID.SigningKid, nextID.EncryptionKid, nextID.SigningKid})
	if err != nil {
		t.Fatal(err)
	}
	newProof, err := identityProof(next, nextID)
	if err != nil {
		t.Fatal(err)
	}
	rotation := identityRotation{oldID, nextID, oldProof, newProof}
	if err := verifyRotation(oldID, rotation); err != nil {
		t.Fatal(err)
	}
	rotation.OldProof = newProof
	if err := verifyRotation(oldID, rotation); err == nil {
		t.Fatal("accepted forged old-key proof")
	}
}
func BenchmarkReceiptHistorySize(b *testing.B) {
	for _, size := range []int{3000, 10000} {
		b.Run(strconv.Itoa(size), func(b *testing.B) {
			path := inboxPath(filepath.Join(b.TempDir(), "endpoint.json"), "00000000-0000-4000-8000-000000000001")
			old := bytes.Repeat([]byte("{\"type\":\"message.received\"}\n"), size)
			if err := os.WriteFile(path, old, 0600); err != nil {
				b.Fatal(err)
			}
			f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0600)
			if err != nil {
				b.Fatal(err)
			}
			defer f.Close()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				unlock, err := lockInbox(path)
				if err != nil {
					b.Fatal(err)
				}
				event := receivedEvent{Type: "message.received", ID: "id", Replay: &replayMarker{strconv.Itoa(i), "digest", time.Now().Add(time.Hour)}}
				ok, err := recordAuthenticatedEvent(f, event)
				unlock()
				if err != nil || !ok {
					b.Fatalf("record failed: %v", err)
				}
			}
		})
	}
}

func TestLocalRotationRecoversLostResponse(t *testing.T) {
	v := loadVector(t)
	var current e2eeIdentity
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		var input struct {
			EncryptionKey json.RawMessage `json:"encryption_key"`
			SigningKey    json.RawMessage `json:"signing_key"`
			Proof         string          `json:"proof"`
			OldProof      string          `json:"old_proof"`
		}
		if json.NewDecoder(r.Body).Decode(&input) != nil {
			w.WriteHeader(400)
			return
		}
		var ek, sk jose.JSONWebKey
		if json.Unmarshal(input.EncryptionKey, &ek) != nil || json.Unmarshal(input.SigningKey, &sk) != nil {
			w.WriteHeader(400)
			return
		}
		eKid, _ := thumb(ek)
		sKid, _ := thumb(sk)
		next := e2eeIdentity{v.Claims.From, 1, input.EncryptionKey, input.SigningKey, eKid, sKid}
		switch r.URL.Path {
		case "/api/v1/e2ee/identity":
			if current.EndpointID == "" {
				current = next
			} else if current.EncryptionKid != next.EncryptionKid || current.SigningKid != next.SigningKid {
				w.WriteHeader(409)
				return
			}
			json.NewEncoder(w).Encode(current)
		case "/api/v1/e2ee/identity/rotate":
			next.Version = current.Version + 1
			if err := verifyRotation(current, identityRotation{current, next, input.OldProof, input.Proof}); err != nil {
				t.Error(err)
				w.WriteHeader(400)
				return
			}
			current = next
			// The server committed the rotation, but the reply is lost.
			w.WriteHeader(500)
			w.Write([]byte(`{"code":"internal_error"}`))
		default:
			t.Error("unexpected endpoint")
			w.WriteHeader(404)
		}
	}))
	defer srv.Close()
	client := profile{Server: srv.URL, ID: v.Claims.From, Token: "test-token"}
	path := filepath.Join(t.TempDir(), "endpoint.json")
	_, old, err := registerE2EE(t.Context(), client, path)
	if err != nil {
		t.Fatal(err)
	}
	if err := pinIdentity(path, client, v.Claims.Workspace, old); err != nil {
		t.Fatal(err)
	}
	if err := rotateLocalIdentity(t.Context(), client, path); err != nil {
		t.Fatal(err)
	}
	_, next, err := registerE2EE(t.Context(), client, path)
	if err != nil {
		t.Fatal(err)
	}
	if next.Version != 2 || sameIdentity(old, next) {
		t.Fatal("local rotation did not complete")
	}
	if _, err := os.Stat(filepath.Join(e2eeDir(path, client), "identity.pending.json")); !os.IsNotExist(err) {
		t.Fatal("pending rotation not cleared")
	}
	if data, err := readProtectedKeyFile(filepath.Join(e2eeDir(path, client), "identity-version-1.json")); err != nil || len(data) == 0 {
		t.Fatal("old identity not protected")
	}
	if err := pinIdentity(path, client, v.Claims.Workspace, next); err != nil {
		t.Fatal("explicit rotation did not update matching self pin")
	}
	if err := pinIdentity(path, client, v.Claims.Workspace, old); err == nil {
		t.Fatal("old key accepted after rotation")
	}
}
