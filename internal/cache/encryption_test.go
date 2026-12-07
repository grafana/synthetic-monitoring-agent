package cache

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"strings"
	"testing"
	"time"

	"github.com/bradfitz/gomemcache/memcache"
	"github.com/stretchr/testify/require"
)

func testEncryptionKey(t *testing.T) []byte {
	t.Helper()

	key := make([]byte, EncryptionKeySize)
	_, err := rand.Read(key)
	require.NoError(t, err)

	return key
}

func TestParseEncryptionKey(t *testing.T) {
	valid := testEncryptionKey(t)

	testcases := map[string]struct {
		input     string
		expectErr bool
	}{
		"valid":       {input: base64.StdEncoding.EncodeToString(valid)},
		"empty":       {input: "", expectErr: true},
		"not base64":  {input: "not base64!", expectErr: true},
		"too short":   {input: base64.StdEncoding.EncodeToString(valid[:16]), expectErr: true},
		"too long":    {input: base64.StdEncoding.EncodeToString(append(valid, 0)), expectErr: true},
		"raw base64":  {input: base64.RawStdEncoding.EncodeToString(valid), expectErr: true},
		"raw 32 char": {input: "0123456789abcdef0123456789abcdef", expectErr: true},
	}

	for name, tc := range testcases {
		t.Run(name, func(t *testing.T) {
			key, err := ParseEncryptionKey(tc.input)
			if tc.expectErr {
				require.ErrorIs(t, err, ErrInvalidEncryptionKey)
				// The key must not end up in the error message.
				if tc.input != "" {
					require.NotContains(t, err.Error(), tc.input)
				}

				return
			}

			require.NoError(t, err)
			require.Equal(t, valid, key)
		})
	}
}

func TestNewEncryptorInvalidKey(t *testing.T) {
	for _, size := range []int{0, 16, 24, 31, 33} {
		_, err := newEncryptor(make([]byte, size))
		require.ErrorIs(t, err, ErrInvalidEncryptionKey, "size %d", size)
	}
}

func TestEncryptor(t *testing.T) {
	enc, err := newEncryptor(testEncryptionKey(t))
	require.NoError(t, err)

	plaintext, err := encode(map[string]string{"token": "super-secret-access-token"})
	require.NoError(t, err)

	const cacheKey = "tenant:42"

	t.Run("round trip", func(t *testing.T) {
		ciphertext, err := enc.encrypt(cacheKey, plaintext)
		require.NoError(t, err)
		require.True(t, bytes.HasPrefix(ciphertext, encryptedHeader))
		require.NotContains(t, string(ciphertext), "super-secret-access-token")

		decrypted, err := enc.decrypt(cacheKey, ciphertext)
		require.NoError(t, err)
		require.Equal(t, plaintext, decrypted)

		var result map[string]string
		require.NoError(t, decode(decrypted, &result))
		require.Equal(t, "super-secret-access-token", result["token"])
	})

	t.Run("nonce is random", func(t *testing.T) {
		a, err := enc.encrypt(cacheKey, plaintext)
		require.NoError(t, err)
		b, err := enc.encrypt(cacheKey, plaintext)
		require.NoError(t, err)
		require.NotEqual(t, a, b)
	})

	t.Run("empty plaintext", func(t *testing.T) {
		ciphertext, err := enc.encrypt(cacheKey, nil)
		require.NoError(t, err)

		decrypted, err := enc.decrypt(cacheKey, ciphertext)
		require.NoError(t, err)
		require.Empty(t, decrypted)
	})

	t.Run("different key", func(t *testing.T) {
		other, err := newEncryptor(testEncryptionKey(t))
		require.NoError(t, err)

		ciphertext, err := enc.encrypt(cacheKey, plaintext)
		require.NoError(t, err)

		_, err = other.decrypt(cacheKey, ciphertext)
		require.ErrorIs(t, err, ErrDecryptionFailed)
	})

	t.Run("value moved to a different cache key", func(t *testing.T) {
		ciphertext, err := enc.encrypt(cacheKey, plaintext)
		require.NoError(t, err)

		_, err = enc.decrypt("tenant:43", ciphertext)
		require.ErrorIs(t, err, ErrDecryptionFailed)
	})

	t.Run("tampered", func(t *testing.T) {
		ciphertext, err := enc.encrypt(cacheKey, plaintext)
		require.NoError(t, err)

		for i := range ciphertext {
			tampered := bytes.Clone(ciphertext)
			tampered[i] ^= 0x01

			_, err = enc.decrypt(cacheKey, tampered)
			require.ErrorIs(t, err, ErrDecryptionFailed, "byte %d", i)
		}
	})

	t.Run("truncated", func(t *testing.T) {
		ciphertext, err := enc.encrypt(cacheKey, plaintext)
		require.NoError(t, err)

		for i := range len(ciphertext) {
			_, err = enc.decrypt(cacheKey, ciphertext[:i])
			require.ErrorIs(t, err, ErrDecryptionFailed, "length %d", i)
		}
	})

	t.Run("unencrypted value", func(t *testing.T) {
		// Values written by agents without the key must be rejected:
		// anyone able to reach memcached could write them.
		_, err := enc.decrypt(cacheKey, plaintext)
		require.ErrorIs(t, err, ErrDecryptionFailed)
	})

	t.Run("encrypted value is not decodable as plaintext", func(t *testing.T) {
		// This is what agents without the key see.
		ciphertext, err := enc.encrypt(cacheKey, plaintext)
		require.NoError(t, err)

		var result map[string]string
		require.Error(t, decode(ciphertext, &result))
	})
}

// TestMemcachedEncryption checks the behaviour of agents with and without the
// key sharing the same memcached servers. It requires a running memcached.
func TestMemcachedEncryption(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}

	newClient := func(t *testing.T, key []byte) *MemcachedClient {
		t.Helper()

		client, err := NewMemcachedClient(t.Context(), MemcachedConfig{
			Servers:       []string{"localhost:11211"},
			Logger:        testLogger(),
			EncryptionKey: key,
		})
		require.NoError(t, err)

		if err := client.mc.Ping(); err != nil {
			t.Skipf("memcached not available: %v", err)
		}

		t.Cleanup(func() { _ = client.Close() })

		return client
	}

	type value struct {
		Token string
	}

	ctx := context.Background()
	key := testEncryptionKey(t)
	encrypted := newClient(t, key)
	sameKey := newClient(t, key)
	otherKey := newClient(t, testEncryptionKey(t))
	plain := newClient(t, nil)

	const cacheKey = "test:encryption"

	t.Cleanup(func() { _ = plain.Delete(ctx, cacheKey) })

	t.Run("agents with the same key", func(t *testing.T) {
		require.NoError(t, encrypted.Set(ctx, cacheKey, value{Token: "secret"}, time.Minute))

		var result value
		require.NoError(t, sameKey.Get(ctx, cacheKey, &result))
		require.Equal(t, "secret", result.Token)
	})

	t.Run("stored value is not readable", func(t *testing.T) {
		require.NoError(t, encrypted.Set(ctx, cacheKey, value{Token: "secret"}, time.Minute))

		_, err := plain.mc.Get(cacheKey)
		require.ErrorIs(t, err, memcache.ErrCacheMiss, "the encrypted value must not be stored under the plain key")

		item, err := plain.mc.Get(encryptedKeyPrefix + cacheKey)
		require.NoError(t, err)
		require.NotContains(t, string(item.Value), "secret")
		require.True(t, bytes.HasPrefix(item.Value, encryptedHeader))
	})

	t.Run("agents with and without key don't see each other's values", func(t *testing.T) {
		// This is what happens while agents are being rolled out with the
		// key: each of them keeps its own value, and neither overwrites nor
		// fails to read the other one's.
		t.Cleanup(func() { _ = encrypted.Delete(ctx, cacheKey) })

		require.NoError(t, encrypted.Set(ctx, cacheKey, value{Token: "encrypted"}, time.Minute))

		var result value
		require.ErrorIs(t, plain.Get(ctx, cacheKey, &result), ErrCacheMiss)

		require.NoError(t, plain.Set(ctx, cacheKey, value{Token: "plain"}, time.Minute))

		require.NoError(t, encrypted.Get(ctx, cacheKey, &result))
		require.Equal(t, "encrypted", result.Token)

		require.NoError(t, plain.Get(ctx, cacheKey, &result))
		require.Equal(t, "plain", result.Token)

		require.NoError(t, plain.Delete(ctx, cacheKey))
		require.NoError(t, encrypted.Get(ctx, cacheKey, &result))
		require.Equal(t, "encrypted", result.Token)
	})

	t.Run("unencrypted value written under the encrypted key", func(t *testing.T) {
		// Anyone who can reach memcached can write values; those must not
		// be accepted.
		data, err := encode(value{Token: "forged"})
		require.NoError(t, err)
		require.NoError(t, plain.mc.Set(&memcache.Item{Key: encryptedKeyPrefix + cacheKey, Value: data}))

		var result value

		err = encrypted.Get(ctx, cacheKey, &result)
		require.ErrorIs(t, err, ErrDecryptionFailed)
		require.Empty(t, result.Token)
	})

	t.Run("agent with a different key", func(t *testing.T) {
		require.NoError(t, encrypted.Set(ctx, cacheKey, value{Token: "secret"}, time.Minute))

		var result value

		err := otherKey.Get(ctx, cacheKey, &result)
		require.ErrorIs(t, err, ErrDecryptionFailed)
	})

	t.Run("prefixed key too long", func(t *testing.T) {
		// memcached rejects keys that are too long once prefixed.
		longKey := strings.Repeat("k", MaxKeyLength)
		require.NoError(t, plain.Set(ctx, longKey, value{}, time.Minute))
		require.NoError(t, plain.Delete(ctx, longKey))
		require.Error(t, encrypted.Set(ctx, longKey, value{}, time.Minute))

		var result value
		require.Error(t, encrypted.Get(ctx, longKey, &result))
		require.Error(t, encrypted.Delete(ctx, longKey))
	})

	t.Run("miss is still a miss", func(t *testing.T) {
		require.NoError(t, encrypted.Delete(ctx, cacheKey))

		var result value
		require.ErrorIs(t, encrypted.Get(ctx, cacheKey, &result), ErrCacheMiss)
	})
}

func TestNewMemcachedClientInvalidEncryptionKey(t *testing.T) {
	_, err := NewMemcachedClient(t.Context(), MemcachedConfig{
		Servers:       []string{"localhost:11211"},
		Logger:        testLogger(),
		EncryptionKey: []byte("short"),
	})
	require.ErrorIs(t, err, ErrInvalidEncryptionKey)
}
