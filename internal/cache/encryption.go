package cache

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/base64"
	"fmt"

	"github.com/grafana/synthetic-monitoring-agent/internal/error_types"
)

const (
	// EncryptionKeySize is the size in bytes of the key used to encrypt
	// values stored in memcached (AES-256).
	EncryptionKeySize = 32

	// ErrInvalidEncryptionKey is returned when the encryption key is not
	// valid.
	ErrInvalidEncryptionKey = error_types.BasicError("invalid cache encryption key")

	// ErrDecryptionFailed is returned when a value read from the cache
	// cannot be decrypted. This happens if the value was written without
	// encryption (e.g. by an agent that doesn't have the key), with a
	// different key, for a different cache key, or if it was tampered with.
	ErrDecryptionFailed = error_types.BasicError("cannot decrypt cached value")
)

// encryptedHeader is prepended to every encrypted value. It identifies the
// format (and its version) and is authenticated together with the cache
// key, so that values cannot be moved between keys.
var encryptedHeader = []byte("SMe1")

// encryptor encrypts and decrypts cache values using AES-256-GCM.
//
// The stored format is:
//
//	header (4 bytes) || nonce (12 bytes) || ciphertext || tag (16 bytes)
//
// The header and the cache key are used as additional authenticated data.
type encryptor struct {
	aead cipher.AEAD
}

// ParseEncryptionKey decodes a standard base64-encoded encryption key (e.g.
// the output of `openssl rand -base64 32`) and verifies that it has the
// expected size.
func ParseEncryptionKey(s string) ([]byte, error) {
	key, err := base64.StdEncoding.DecodeString(s)
	if err != nil {
		return nil, fmt.Errorf("%w: not valid base64", ErrInvalidEncryptionKey)
	}

	if len(key) != EncryptionKeySize {
		return nil, fmt.Errorf("%w: expecting %d bytes, got %d", ErrInvalidEncryptionKey, EncryptionKeySize, len(key))
	}

	return key, nil
}

func newEncryptor(key []byte) (*encryptor, error) {
	if len(key) != EncryptionKeySize {
		return nil, fmt.Errorf("%w: expecting %d bytes, got %d", ErrInvalidEncryptionKey, EncryptionKeySize, len(key))
	}

	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrInvalidEncryptionKey, err)
	}

	aead, err := cipher.NewGCM(block)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrInvalidEncryptionKey, err)
	}

	return &encryptor{aead: aead}, nil
}

func additionalData(cacheKey string) []byte {
	ad := make([]byte, 0, len(encryptedHeader)+len(cacheKey))
	ad = append(ad, encryptedHeader...)
	ad = append(ad, cacheKey...)

	return ad
}

func (e *encryptor) encrypt(cacheKey string, plaintext []byte) ([]byte, error) {
	nonceSize := e.aead.NonceSize()
	out := make([]byte, len(encryptedHeader)+nonceSize, len(encryptedHeader)+nonceSize+len(plaintext)+e.aead.Overhead())
	copy(out, encryptedHeader)

	nonce := out[len(encryptedHeader):]
	if _, err := rand.Read(nonce); err != nil {
		return nil, fmt.Errorf("generating nonce: %w", err)
	}

	return e.aead.Seal(out, nonce, plaintext, additionalData(cacheKey)), nil
}

func (e *encryptor) decrypt(cacheKey string, data []byte) ([]byte, error) {
	nonceSize := e.aead.NonceSize()

	if len(data) < len(encryptedHeader)+nonceSize+e.aead.Overhead() || !bytes.Equal(data[:len(encryptedHeader)], encryptedHeader) {
		return nil, ErrDecryptionFailed
	}

	nonce := data[len(encryptedHeader) : len(encryptedHeader)+nonceSize]
	ciphertext := data[len(encryptedHeader)+nonceSize:]

	plaintext, err := e.aead.Open(nil, nonce, ciphertext, additionalData(cacheKey))
	if err != nil {
		return nil, ErrDecryptionFailed
	}

	return plaintext, nil
}
