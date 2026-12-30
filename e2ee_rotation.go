package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	jose "github.com/go-jose/go-jose/v4"
)

const rotationType = "notily-e2ee-rotation+jws"

type identityRotation struct {
	Old      e2eeIdentity `json:"old_identity"`
	New      e2eeIdentity `json:"new_identity"`
	OldProof string       `json:"old_proof"`
	NewProof string       `json:"new_proof"`
}
type pendingRotation struct {
	Old        e2eeIdentity `json:"old_identity"`
	NewPrivate e2eePrivate  `json:"new_private"`
	OldProof   string       `json:"old_proof"`
	NewProof   string       `json:"new_proof"`
}
type rotationClaims struct {
	Version          int    `json:"v"`
	Purpose          string `json:"purpose"`
	Endpoint         string `json:"endpoint_id"`
	OldVersion       int    `json:"old_version"`
	OldKid           string `json:"old_signing_kid"`
	NewEncryptionKid string `json:"new_encryption_kid"`
	NewSigningKid    string `json:"new_signing_kid"`
}

func verifyProof(keyJSON json.RawMessage, kid, typ, proof string, expected any) error {
	if err := checkHeader(proof, map[string]string{"alg": "ES256", "kid": kid, "typ": typ}); err != nil {
		return err
	}
	key, err := parsePublic(keyJSON, kid)
	if err != nil {
		return err
	}
	signed, err := jose.ParseSigned(proof, []jose.SignatureAlgorithm{jose.ES256})
	if err != nil {
		return err
	}
	data, err := signed.Verify(key.Key)
	if err != nil {
		return err
	}
	actual, err := strictObject(data)
	if err != nil {
		return err
	}
	wantBytes, err := json.Marshal(expected)
	if err != nil {
		return err
	}
	want, err := strictObject(wantBytes)
	if err != nil || len(want) != len(actual) {
		return errors.New("rotation proof claims mismatch")
	}
	for k, v := range want {
		var a, b any
		if json.Unmarshal(v, &a) != nil || json.Unmarshal(actual[k], &b) != nil || a != b {
			return errors.New("rotation proof claims mismatch")
		}
	}
	return nil
}
func verifyRotation(old e2eeIdentity, rotation identityRotation) error {
	n := rotation.New
	if !sameIdentity(old, rotation.Old) || n.validate() != nil || n.EndpointID != old.EndpointID || n.Version != old.Version+1 {
		return errors.New("invalid encryption rotation chain")
	}
	claims := rotationClaims{1, "rotate", old.EndpointID, old.Version, old.SigningKid, n.EncryptionKid, n.SigningKid}
	if err := verifyProof(old.SigningKey, old.SigningKid, rotationType, rotation.OldProof, claims); err != nil {
		return err
	}
	return verifyProof(n.SigningKey, n.SigningKid, identityType, rotation.NewProof, map[string]any{"v": 1, "purpose": "register", "endpoint_id": n.EndpointID, "encryption_kid": n.EncryptionKid, "signing_kid": n.SigningKid})
}
func rotateLocalIdentity(ctx context.Context, client profile, path string) error {
	dir := e2eeDir(path, client)
	if err := ensureE2EEDirectory(dir); err != nil {
		return err
	}
	unlock, err := lockInbox(filepath.Join(dir, "rotation"))
	if err != nil {
		return err
	}
	defer unlock()
	pendingPath := filepath.Join(dir, "identity.pending.json")
	var pending pendingRotation
	raw, err := readProtectedKeyFile(pendingPath)
	if err == nil {
		if json.Unmarshal(raw, &pending) != nil {
			return errors.New("invalid pending encryption rotation")
		}
	} else if errors.Is(err, os.ErrNotExist) {
		old, oldID, err := registerE2EE(ctx, client, path)
		if err != nil {
			return err
		}
		p, err := newE2EEPrivate()
		if err != nil {
			return err
		}
		p.Version = oldID.Version + 1
		next, err := p.identity(client.ID)
		if err != nil {
			return err
		}
		oldProof, err := compactSign(old, oldID.SigningKid, rotationType, rotationClaims{1, "rotate", oldID.EndpointID, oldID.Version, oldID.SigningKid, next.EncryptionKid, next.SigningKid})
		if err != nil {
			return err
		}
		newProof, err := identityProof(p, next)
		if err != nil {
			return err
		}
		pending = pendingRotation{oldID, p, oldProof, newProof}
		if err := saveJSON(pendingPath, pending); err != nil {
			return err
		}
	} else {
		return err
	}
	next, err := pending.NewPrivate.identity(client.ID)
	if err != nil {
		return err
	}
	if err := verifyRotation(pending.Old, identityRotation{pending.Old, next, pending.OldProof, pending.NewProof}); err != nil {
		return err
	}
	var response e2eeIdentity
	input := map[string]any{"encryption_key": next.EncryptionKey, "signing_key": next.SigningKey, "proof": pending.NewProof, "old_proof": pending.OldProof}
	err = request(ctx, client, "PUT", "/api/v1/e2ee/identity/rotate", input, &response)
	if err != nil {
		// Recovery if the server committed the rotation and its response was lost.
		if e := request(ctx, client, "PUT", "/api/v1/e2ee/identity", map[string]any{"encryption_key": next.EncryptionKey, "signing_key": next.SigningKey, "proof": pending.NewProof}, &response); e != nil {
			return err
		}
	}
	if !sameIdentity(next, response) || response.validate() != nil {
		return errors.New("rotation response did not match the prepared identity")
	}
	// Keep the old identity in protected storage until an explicit recovery policy
	// removes it; rotation cannot destroy access to previously encrypted files.
	current, err := loadE2EEPrivate(path, client)
	if err != nil {
		return err
	}
	currentID, err := current.identity(client.ID)
	if err != nil {
		return err
	}
	if sameIdentity(currentID, pending.Old) {
		if err := saveJSON(filepath.Join(dir, "identity-version-"+strconv.Itoa(currentID.Version)+".json"), current); err != nil {
			return err
		}
	} else if !sameIdentity(currentID, next) {
		return errors.New("local encryption identity changed during rotation")
	}
	if err := saveJSON(filepath.Join(dir, "identity.json"), pending.NewPrivate); err != nil {
		return err
	}
	if err := updateOwnPins(dir, pending.Old, next); err != nil {
		return err
	}
	if err := os.Remove(pendingPath); err != nil {
		return err
	}
	fmt.Println("Encryption keys rotated.")
	return nil
}
func trustRemoteRotation(ctx context.Context, client profile, path, endpoint string) error {
	if !endpointUUID.MatchString(endpoint) {
		return errors.New("enter the Endpoint ID to verify")
	}
	workspaces, err := joinedWorkspaces(ctx, client)
	if err != nil {
		return err
	}
	workspace, err := pickWorkspace(workspaces)
	if err != nil {
		return err
	}
	pinPath := filepath.Join(e2eeDir(path, client), "pin-"+workspace.ID+"-"+endpoint+".json")
	unlock, err := lockInbox(pinPath)
	if err != nil {
		return err
	}
	defer unlock()
	data, err := os.ReadFile(pinPath)
	if err != nil {
		return errors.New("no previous trusted encryption identity")
	}
	var old e2eeIdentity
	if json.Unmarshal(data, &old) != nil || old.validate() != nil {
		return errors.New("invalid trusted encryption identity")
	}
	var chain struct {
		Rotations []identityRotation `json:"rotations"`
	}
	query := "?workspace=" + url.QueryEscape(workspace.ID) + "&endpoint=" + url.QueryEscape(endpoint)
	if err := request(ctx, client, "GET", "/api/v1/e2ee/identity/rotations"+query+"&after_version="+strconv.Itoa(old.Version), nil, &chain); err != nil {
		return err
	}
	next := old
	for _, rotation := range chain.Rotations {
		if err := verifyRotation(next, rotation); err != nil {
			return err
		}
		next = rotation.New
	}
	var actual e2eeIdentity
	if err := request(ctx, client, "GET", "/api/v1/e2ee/identity"+query, nil, &actual); err != nil {
		return err
	}
	if !sameIdentity(next, actual) || actual.validate() != nil || next.Version <= old.Version {
		return errors.New("no complete signed encryption rotation chain")
	}
	if err := saveJSON(pinPath, next); err != nil {
		return err
	}
	fmt.Printf("Verified and trusted encryption identity version %d.\n", next.Version)
	return nil
}
func runEncryption(ctx context.Context, client profile, path string, args []string) error {
	if len(args) == 2 && args[0] == "rotate" && args[1] == "--yes" {
		return rotateLocalIdentity(ctx, client, path)
	}
	if len(args) == 3 && args[0] == "trust-rotation" && args[2] == "--yes" {
		return trustRemoteRotation(ctx, client, path, args[1])
	}
	return errors.New("use notily encryption rotate --yes or notily encryption trust-rotation ENDPOINT --yes")
}

func readProtectedKeyFile(path string) ([]byte, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || info.Mode().Perm() != 0600 {
		return nil, errors.New("unsafe local encryption key permissions")
	}
	return os.ReadFile(path)
}
func updateOwnPins(dir string, old, next e2eeIdentity) error {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasPrefix(entry.Name(), "pin-") || !strings.HasSuffix(entry.Name(), "-"+next.EndpointID+".json") {
			continue
		}
		path := filepath.Join(dir, entry.Name())
		unlock, err := lockInbox(path)
		if err != nil {
			return err
		}
		raw, err := os.ReadFile(path)
		if err == nil {
			var pin e2eeIdentity
			err = json.Unmarshal(raw, &pin)
			if err == nil {
				if sameIdentity(pin, old) {
					err = saveJSON(path, next)
				} else if !sameIdentity(pin, next) {
					err = errors.New("local device pin conflicts with explicit rotation")
				}
			}
		}
		unlock()
		if err != nil {
			return err
		}
	}
	return nil
}
