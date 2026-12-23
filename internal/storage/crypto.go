package storage

import (
	"crypto/aes"
	"crypto/cipher"
	"errors"
	"fmt"
)

const cipherVersion = 1

var errDecrypt = errors.New("cannot decrypt value")

// box encrypts values with AES-256-GCM. The label binds a value to its row and
// column, so a ciphertext cannot be moved to another profile.
type box struct{ aead cipher.AEAD }

func newBox(key []byte) (*box, error) {
	if len(key) != 32 {
		return nil, errors.New("encryption key must be 32 bytes")
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, fmt.Errorf("create cipher: %w", err)
	}
	aead, err := cipher.NewGCMWithRandomNonce(block)
	if err != nil {
		return nil, fmt.Errorf("create gcm: %w", err)
	}
	return &box{aead: aead}, nil
}

func (b *box) seal(plain, label string) []byte {
	// The nonce is generated and prepended by the AEAD itself.
	return b.aead.Seal([]byte{cipherVersion}, nil, []byte(plain), []byte(label)) // #nosec G407 -- this AEAD requires a nil nonce and generates a random one
}

func (b *box) open(data []byte, label string) (string, error) {
	if len(data) < 1 || data[0] != cipherVersion {
		return "", errDecrypt
	}
	plain, err := b.aead.Open(nil, nil, data[1:], []byte(label))
	if err != nil {
		return "", errDecrypt
	}
	return string(plain), nil
}

func label(column string, profileID int64) string { return fmt.Sprintf("%s:%d", column, profileID) }
