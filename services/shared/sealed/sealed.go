// Package sealed encrypts what users and admins trust slipway with (GitHub tokens, API keys, the GitHub App secret, SSH
// keys) before it goes into Postgres, so a database dump or backup alone reveals none of it.
//
// AES-256-GCM. Each value is bound to its purpose and subject (the additional data), so a value copied to another user's
// row, or from one column to another, does not open. The key comes from a Kubernetes Secret as a file, one key a line:
//
//	<key id>:<base64 of 32 random bytes>
//
// The first key seals; every key opens. To rotate, put a new line first and keep the old ones: a value keeps the key it
// was sealed with until it is saved again.
package sealed

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"os"
	"regexp"
	"strings"
)

const version = 1 // first byte of a sealed value

var (
	keyID   = regexp.MustCompile(`^[a-z0-9-]{1,32}$`)
	errOpen = errors.New("sealed value does not open")
)

type Box struct {
	first string // the key that seals
	keys  map[string]cipher.AEAD
}

// Load reads the key file.
func Load(path string) (*Box, error) {
	b, err := os.ReadFile(path) //nolint:gosec // operator-configured path of the mounted encryption Secret
	if err != nil {
		return nil, err
	}
	return New(string(b))
}

// New parses a key file's contents. Errors name the line, never its content.
func New(keys string) (*Box, error) {
	box := &Box{keys: map[string]cipher.AEAD{}}
	for i, line := range strings.Split(keys, "\n") {
		if line = strings.TrimSpace(line); line == "" {
			continue
		}
		id, enc, _ := strings.Cut(line, ":")
		raw, err := base64.StdEncoding.DecodeString(enc)
		if !keyID.MatchString(id) || err != nil || len(raw) != 32 {
			return nil, fmt.Errorf("encryption key line %d is not <id>:<base64 of 32 bytes>", i+1)
		}
		if _, dup := box.keys[id]; dup {
			return nil, fmt.Errorf("encryption key line %d repeats an id", i+1)
		}
		block, err := aes.NewCipher(raw)
		if err != nil {
			return nil, err
		}
		if box.keys[id], err = cipher.NewGCMWithRandomNonce(block); err != nil {
			return nil, err
		}
		if box.first == "" {
			box.first = id
		}
	}
	if box.first == "" {
		return nil, errors.New("no encryption keys")
	}
	return box, nil
}

// bound is the additional data: both parts are length-prefixed, so no two (purpose, subject) pairs look the same.
func bound(purpose, subject string) []byte {
	return fmt.Appendf(nil, "slipway:%d:%s:%d:%s", len(purpose), purpose, len(subject), subject)
}

// Seal encrypts plaintext for purpose and subject (a user id; "" for install-wide values).
func (b *Box) Seal(purpose, subject string, plaintext []byte) []byte {
	out := append([]byte{version, byte(len(b.first))}, b.first...)            //nolint:gosec // an id has at most 32 characters
	return b.keys[b.first].Seal(out, nil, plaintext, bound(purpose, subject)) //nolint:gosec // NewGCMWithRandomNonce makes the nonce itself and takes nil
}

// Open decrypts what Seal returned for the same purpose and subject.
func (b *Box) Open(purpose, subject string, value []byte) ([]byte, error) {
	if len(value) < 2 || value[0] != version || len(value) < 2+int(value[1]) {
		return nil, errOpen
	}
	id, rest := string(value[2:2+int(value[1])]), value[2+int(value[1]):]
	key, ok := b.keys[id]
	if !ok {
		return nil, fmt.Errorf("sealed with key %q, which is not in the encryption Secret", id)
	}
	pt, err := key.Open(nil, nil, rest, bound(purpose, subject))
	if err != nil {
		return nil, errOpen
	}
	return pt, nil
}

// NewKey is a fresh line for the key file.
func NewKey(id string) string {
	raw := make([]byte, 32)
	_, _ = rand.Read(raw) // never fails (crypto/rand)
	return id + ":" + base64.StdEncoding.EncodeToString(raw)
}
