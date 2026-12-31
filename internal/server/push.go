package server

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/ecdh"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/hkdf"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"homeport/internal/state"
)

// MARK: Web Push
//
// Alerts reach a phone or computer through its browser's maker (Google, Mozilla, Apple, Microsoft), encrypted so that
// only that browser can read them.

// pushHosts are the browser makers' services. Nothing is ever sent to another address a browser gives.
var pushHosts = []string{"fcm.googleapis.com", "updates.push.services.mozilla.com", ".push.apple.com", ".notify.windows.com"}

func pushable(endpoint string) bool {
	u, err := url.Parse(endpoint)
	return err == nil && len(endpoint) < 2000 && u.Scheme == "https" && u.User == nil && (u.Port() == "" || u.Port() == "443") &&
		slices.ContainsFunc(pushHosts, func(h string) bool {
			return u.Hostname() == h || h[0] == '.' && strings.HasSuffix(u.Hostname(), h)
		})
}

var url64 = base64.RawURLEncoding

// checkDevice says whether a browser's keys and address can be used.
func checkDevice(d state.AlertDevice) error {
	key, err := url64.DecodeString(d.Key)
	if err == nil {
		_, err = ecdh.P256().NewPublicKey(key)
	}
	secret, serr := url64.DecodeString(d.Auth)
	if err != nil || serr != nil || len(secret) != 16 || !pushable(d.Endpoint) {
		return errors.New("this browser's notifications aren't supported")
	}
	return nil
}

// pushKey is what this server signs its alerts with, kept in push.key. A new one would silence every device.
type pushKey struct {
	mu  sync.Mutex
	key *ecdsa.PrivateKey
}

func (s *Server) signingKey() (*ecdsa.PrivateKey, error) {
	s.push.mu.Lock()
	defer s.push.mu.Unlock()
	if s.push.key != nil {
		return s.push.key, nil
	}
	path := filepath.Join(s.stateDir(), "push.key")
	b, err := os.ReadFile(path)
	if err == nil {
		s.push.key, err = ecdsa.ParseRawPrivateKey(elliptic.P256(), b)
		return s.push.key, err
	}
	if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, err
	}
	if b, err = key.Bytes(); err != nil {
		return nil, err
	}
	if err := os.WriteFile(path, b, 0o600); err != nil {
		return nil, err
	}
	s.push.key = key
	return key, nil
}

func pushPublic(key *ecdsa.PrivateKey) string {
	b, err := key.PublicKey.Bytes()
	if err != nil {
		return ""
	}
	return url64.EncodeToString(b)
}

// seal encrypts a message for a device (RFC 8291, aes128gcm).
func seal(msg, device, secret []byte, mine *ecdh.PrivateKey, salt []byte) ([]byte, error) {
	theirs, err := ecdh.P256().NewPublicKey(device)
	if err != nil {
		return nil, err
	}
	shared, err := mine.ECDH(theirs)
	if err != nil {
		return nil, err
	}
	me := mine.PublicKey().Bytes()
	ikm, err := hkdf.Key(sha256.New, shared, secret, "WebPush: info\x00"+string(device)+string(me), 32)
	if err != nil {
		return nil, err
	}
	key, err := hkdf.Key(sha256.New, ikm, salt, "Content-Encoding: aes128gcm\x00", 16)
	if err != nil {
		return nil, err
	}
	nonce, err := hkdf.Key(sha256.New, ikm, salt, "Content-Encoding: nonce\x00", 12)
	if err != nil {
		return nil, err
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	out := binary.BigEndian.AppendUint32(slices.Clone(salt), 4096)
	out = append(append(out, byte(len(me))), me...)
	return gcm.Seal(out, nonce, append(slices.Clone(msg), 2), nil), nil
}

// ticket says to a push service who is sending (RFC 8292).
func ticket(key *ecdsa.PrivateKey, endpoint string) (string, error) {
	u, err := url.Parse(endpoint)
	if err != nil {
		return "", err
	}
	claims, _ := json.Marshal(map[string]any{"aud": u.Scheme + "://" + u.Host, "exp": time.Now().Add(12 * time.Hour).Unix(),
		"sub": "https://github.com/moreno001-create/homeport"})
	text := url64.EncodeToString([]byte(`{"typ":"JWT","alg":"ES256"}`)) + "." + url64.EncodeToString(claims)
	sum := sha256.Sum256([]byte(text))
	r, sig, err := ecdsa.Sign(rand.Reader, key, sum[:])
	if err != nil {
		return "", err
	}
	raw := make([]byte, 64)
	r.FillBytes(raw[:32])
	sig.FillBytes(raw[32:])
	return "vapid t=" + text + "." + url64.EncodeToString(raw) + ", k=" + pushPublic(key), nil
}

// alertClient sends alerts. It follows no redirects: an alert only goes where it was meant to.
var alertClient = &http.Client{Timeout: 20 * time.Second,
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}

// errDeviceGone: notifications were turned off in the browser.
var errDeviceGone = errors.New("this device doesn't take notifications any more")

// pushTo sends one message to one device.
func (s *Server) pushTo(ctx context.Context, d state.AlertDevice, msg []byte) error {
	if err := checkDevice(d); err != nil {
		return err
	}
	device, _ := url64.DecodeString(d.Key)
	secret, _ := url64.DecodeString(d.Auth)
	mine, err := ecdh.P256().GenerateKey(rand.Reader)
	if err != nil {
		return err
	}
	salt := make([]byte, 16)
	_, _ = rand.Read(salt)
	body, err := seal(msg, device, secret, mine, salt)
	if err != nil {
		return err
	}
	key, err := s.signingKey()
	if err != nil {
		return err
	}
	pass, err := ticket(key, d.Endpoint)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, "POST", d.Endpoint, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", pass)
	req.Header.Set("Content-Encoding", "aes128gcm")
	req.Header.Set("Content-Type", "application/octet-stream")
	req.Header.Set("TTL", "86400")
	req.Header.Set("Urgency", "high")
	res, err := alertClient.Do(req)
	if err != nil {
		return errors.New("the push service can't be reached")
	}
	defer res.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(res.Body, 4096))
	switch {
	case res.StatusCode == http.StatusNotFound || res.StatusCode == http.StatusGone:
		return errDeviceGone
	case res.StatusCode >= 300:
		return fmt.Errorf("the push service answered %d", res.StatusCode)
	}
	return nil
}
