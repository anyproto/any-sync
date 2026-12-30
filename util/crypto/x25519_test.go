package crypto

import (
	"crypto/rand"
	"fmt"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const testDerivePath = "m/SLIP-0021/anysync/test"

func TestInvalidSharedKey(t *testing.T) {
	t.Run("fails with invalid pkey with error", func(t *testing.T) {
		privKeyA, _, _ := GenerateEd25519Key(rand.Reader)
		pubKeyB := NewEd25519PubKey([]byte{1, 2, 3})
		_, err := GenerateSharedKey(privKeyA, pubKeyB, testDerivePath)
		require.Error(t, err)

		pubKeyB = NewEd25519PubKey([]byte{1, 2, 3, 4, 5, 6, 7, 8, 1, 2, 3, 4, 5, 6, 7, 8, 1, 2, 3, 4, 5, 6, 7, 8, 1, 2, 3, 4, 5, 6, 7, 8})
		_, err = GenerateSharedKey(privKeyA, pubKeyB, testDerivePath)
		require.Error(t, err)
	})
}

func TestGenerateSharedKey(t *testing.T) {
	privKeyA, pubKeyA, _ := GenerateEd25519Key(rand.Reader)
	privKeyB, pubKeyB, _ := GenerateEd25519Key(rand.Reader)

	sharedSkA, err := GenerateSharedKey(privKeyA, pubKeyB, testDerivePath)
	require.NoError(t, err)

	sharedSkB, err := GenerateSharedKey(privKeyB, pubKeyA, testDerivePath)
	require.NoError(t, err)

	t.Run("both keys, derived for A and for B are equal", func(t *testing.T) {
		assert.Equal(t, sharedSkA, sharedSkB)

	})
	t.Run("A and B decrypt results are consistent", func(t *testing.T) {
		spkA := sharedSkA.GetPublic()
		spkB := sharedSkB.GetPublic()

		msg := []byte{1, 0, 1, 0, 1}
		encryptedA, err := spkA.Encrypt(msg)
		require.NoError(t, err)
		encryptedB, err := spkB.Encrypt(msg)
		require.NoError(t, err)

		assert.NotEqual(t, encryptedA, encryptedB)

		decryptedA, err := sharedSkA.Decrypt(encryptedB)
		require.NoError(t, err)
		decryptedB, err := sharedSkB.Decrypt(encryptedA)
		require.NoError(t, err)

		assert.Equal(t, decryptedA, decryptedB)
		assert.Equal(t, decryptedA, msg)

	})
	t.Run("C, generated with different path is different", func(t *testing.T) {
		spkA := sharedSkA.GetPublic()

		msg := []byte{1, 0, 1, 0, 1}
		encryptedA, err := spkA.Encrypt(msg)
		require.NoError(t, err)

		sharedSkC, err := GenerateSharedKey(privKeyB, pubKeyA, fmt.Sprintf("%s-two", testDerivePath))
		require.NoError(t, err)
		_, err = sharedSkC.Decrypt(encryptedA)
		require.Error(t, err)
	})
}

func TestEncryptDecryptX25519_EmptyMessage(t *testing.T) {
	priv, pub, err := GenerateEd25519Key(rand.Reader)
	require.NoError(t, err)

	for _, tc := range []struct {
		name string
		msg  []byte
	}{
		{"nil", nil},
		{"empty", []byte{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			encrypted, err := pub.Encrypt(tc.msg)
			require.NoError(t, err)
			assert.Len(t, encrypted, X25519Overhead)

			decrypted, err := priv.Decrypt(encrypted)
			require.NoError(t, err)
			assert.Empty(t, decrypted)
		})
	}
}

func TestDecryptX25519_ShortAndInvalidInputs(t *testing.T) {
	priv, pub, err := GenerateEd25519Key(rand.Reader)
	require.NoError(t, err)

	rawPriv, err := priv.Raw()
	require.NoError(t, err)
	rawPub, err := pub.Raw()
	require.NoError(t, err)
	privCurve := (*[32]byte)(Ed25519PrivateKeyToCurve25519(rawPriv))
	pubCurveBytes, err := Ed25519PublicKeyToCurve25519(rawPub)
	require.NoError(t, err)
	pubCurve := (*[32]byte)(pubCurveBytes)

	valid, err := pub.Encrypt([]byte("payload"))
	require.NoError(t, err)

	t.Run("nil ciphertext", func(t *testing.T) {
		_, err := DecryptX25519(privCurve, pubCurve, nil)
		require.ErrorIs(t, err, ErrX25519DecryptionFailed)

		_, err = priv.Decrypt(nil)
		require.ErrorIs(t, err, ErrX25519DecryptionFailed)
	})

	t.Run("lengths below overhead", func(t *testing.T) {
		for n := range X25519Overhead {
			in := make([]byte, n)
			_, err := DecryptX25519(privCurve, pubCurve, in)
			require.ErrorIs(t, err, ErrX25519DecryptionFailed, "length %d", n)

			_, err = priv.Decrypt(in)
			require.ErrorIs(t, err, ErrX25519DecryptionFailed, "length %d", n)
		}
	})

	t.Run("zero ciphertext at overhead length", func(t *testing.T) {
		in := make([]byte, X25519Overhead)
		_, err := DecryptX25519(privCurve, pubCurve, in)
		require.ErrorIs(t, err, ErrX25519DecryptionFailed)

		_, err = priv.Decrypt(in)
		require.ErrorIs(t, err, ErrX25519DecryptionFailed)
	})

	t.Run("truncated valid ciphertext", func(t *testing.T) {
		for n := range len(valid) {
			_, err := DecryptX25519(privCurve, pubCurve, valid[:n])
			require.ErrorIs(t, err, ErrX25519DecryptionFailed, "prefix %d", n)

			_, err = priv.Decrypt(valid[:n])
			require.ErrorIs(t, err, ErrX25519DecryptionFailed, "prefix %d", n)
		}
	})

	t.Run("nil keys", func(t *testing.T) {
		_, err := DecryptX25519(nil, pubCurve, valid)
		require.ErrorIs(t, err, ErrX25519DecryptionFailed)

		_, err = DecryptX25519(privCurve, nil, valid)
		require.ErrorIs(t, err, ErrX25519DecryptionFailed)
	})

	t.Run("malformed ed25519 private key", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			raw  []byte
		}{
			{"nil", nil},
			{"short", []byte{1, 2, 3}},
			{"63 bytes", make([]byte, 63)},
			{"65 bytes", make([]byte, 65)},
		} {
			t.Run(tc.name, func(t *testing.T) {
				badPriv := NewEd25519PrivKey(tc.raw)
				_, err1 := badPriv.Decrypt(valid)
				require.ErrorContains(t, err1, "expected ed25519 private key size")
				_, err2 := badPriv.Decrypt(valid)
				assert.Equal(t, err1, err2)
			})
		}
	})

	t.Run("concurrent decrypt", func(t *testing.T) {
		freshPriv := NewEd25519PrivKey(rawPriv)
		freshBadPriv := NewEd25519PrivKey([]byte{1, 2, 3})
		var wg sync.WaitGroup
		for range 8 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				dec, err := freshPriv.Decrypt(valid)
				assert.NoError(t, err)
				assert.Equal(t, []byte("payload"), dec)
				_, err = freshPriv.Decrypt([]byte("short"))
				assert.ErrorIs(t, err, ErrX25519DecryptionFailed)
				_, err = freshBadPriv.Decrypt(valid)
				assert.ErrorContains(t, err, "expected ed25519 private key size")
			}()
		}
		wg.Wait()
	})
}
