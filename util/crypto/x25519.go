package crypto

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"crypto/sha512"
	"errors"
	"fmt"
	"io"

	"filippo.io/edwards25519"
	"github.com/anyproto/go-slip21"
	"golang.org/x/crypto/blake2b"
	"golang.org/x/crypto/curve25519"
	"golang.org/x/crypto/hkdf"
	"golang.org/x/crypto/nacl/box"
)

const (
	x25519EphemeralKeySize = 32
	// X25519Overhead is the byte overhead of EncryptX25519 (32-byte ephemeral public key + box.Overhead).
	X25519Overhead = x25519EphemeralKeySize + box.Overhead
)

var ErrX25519DecryptionFailed = errors.New("failed decryption with x25519 key")

// Ed25519PublicKeyToCurve25519 converts an Ed25519 public key to a Curve25519 public key
func Ed25519PublicKeyToCurve25519(pk ed25519.PublicKey) ([]byte, error) {
	// Unmarshalling public key into edwards curve point
	epk, err := (&edwards25519.Point{}).SetBytes(pk)
	if err != nil {
		return nil, err
	}
	// converting to curve25519 (see here for more details https://github.com/golang/go/issues/20504)
	return epk.BytesMontgomery(), nil
}

// ISC License
//
// Copyright (c) 2013-2020
// Frank Denis <j at pureftpd dot org>
//
// Permission to use, copy, modify, and/or distribute this software for any
// purpose with or without fee is hereby granted, provided that the above
// copyright notice and this permission notice appear in all copies.
//
// THE SOFTWARE IS PROVIDED "AS IS" AND THE AUTHOR DISCLAIMS ALL WARRANTIES
// WITH REGARD TO THIS SOFTWARE INCLUDING ALL IMPLIED WARRANTIES OF
// MERCHANTABILITY AND FITNESS. IN NO EVENT SHALL THE AUTHOR BE LIABLE FOR
// ANY SPECIAL, DIRECT, INDIRECT, OR CONSEQUENTIAL DAMAGES OR ANY DAMAGES
// WHATSOEVER RESULTING FROM LOSS OF USE, DATA OR PROFITS, WHETHER IN AN
// ACTION OF CONTRACT, NEGLIGENCE OR OTHER TORTIOUS ACTION, ARISING OUT OF
// OR IN CONNECTION WITH THE USE OR PERFORMANCE OF THIS SOFTWARE.
// https://github.com/jedisct1/libsodium/blob/master/src/libsodium/crypto_sign/ed25519/ref10/keypair.c#L69-L83

// Ed25519PrivateKeyToCurve25519 converts an Ed25519 private key to a Curve25519 private key
// This code is originally taken from here https://github.com/jorrizza/ed2curve25519/blob/master/ed2curve25519.go
func Ed25519PrivateKeyToCurve25519(pk ed25519.PrivateKey) []byte {
	h := sha512.New()
	h.Write(pk.Seed())
	out := h.Sum(nil)

	// used in libsodium
	out[0] &= 248
	out[31] &= 127
	out[31] |= 64

	return out[:curve25519.ScalarSize]
}

// EncryptX25519 takes a x25519 public key and encrypts the message
func EncryptX25519(pubKey *[32]byte, msg []byte) []byte {
	// see discussion here https://github.com/golang/go/issues/29128
	var nonce [24]byte
	epk, esk, _ := box.GenerateKey(rand.Reader)
	// nonce logic is taken from libsodium https://github.com/jedisct1/libsodium/blob/master/src/libsodium/crypto_box/crypto_box_seal.c
	nonceWriter, _ := blake2b.New(24, nil)
	nonceSlice := nonceWriter.Sum(append(epk[:], pubKey[:]...))
	copy(nonce[:], nonceSlice)

	return box.Seal(epk[:], msg, &nonce, pubKey, esk)
}

// DecryptX25519 takes a x25519 private and public key and decrypts the message
func DecryptX25519(privKey, pubKey *[32]byte, encrypted []byte) ([]byte, error) {
	if privKey == nil || pubKey == nil || len(encrypted) < X25519Overhead {
		return nil, ErrX25519DecryptionFailed
	}
	var epk [x25519EphemeralKeySize]byte
	var nonce [24]byte
	copy(epk[:], encrypted[:x25519EphemeralKeySize])

	nonceWriter, _ := blake2b.New(24, nil)
	nonceSlice := nonceWriter.Sum(append(epk[:], pubKey[:]...))
	copy(nonce[:], nonceSlice)

	decrypted, ok := box.Open(nil, encrypted[x25519EphemeralKeySize:], &nonce, &epk, privKey)
	if !ok {
		return nil, ErrX25519DecryptionFailed
	}
	return decrypted, nil
}

//

func buildSortedContext(a, b []byte) []byte {
	// add label here so that we can distinguish from other potential implementations
	label := []byte("joined-identity-v1")
	if bytes.Compare(a, b) <= 0 {
		return append(append([]byte{}, label...), append(a, b...)...)
	}
	return append(append([]byte{}, label...), append(b, a...)...)
}

// GenerateSharedKey derives an asymmetric key from a private key A (Alice), a public key B (Bob) and a derivation path.
// It uses X25519 key exchange to derive a shared secret. Resulting key pair is identical both for Alice and for Bob.
func GenerateSharedKey(aPrivKey PrivKey, bPubKey PubKey, derivePath string) (PrivKey, error) {
	if derivePath == "" {
		return nil, fmt.Errorf("GenerateSharedKey: derivePath must be not empty")
	} else if !slip21.IsValidPath(derivePath) {
		return nil, fmt.Errorf("GenerateSharedKey: derivePath must be valid slip21 path, but got: %s", derivePath)
	}

	aPrivKeyRaw, err := aPrivKey.Raw()
	if err != nil {
		return nil, err
	}
	aPrivKeyCurve := Ed25519PrivateKeyToCurve25519(aPrivKeyRaw)

	bPubKeyRaw, err := bPubKey.Raw()
	if err != nil {
		return nil, err
	}

	bPubKeyCurve, err := Ed25519PublicKeyToCurve25519(bPubKeyRaw)
	if err != nil {
		return nil, err
	}

	shared, err := curve25519.X25519(aPrivKeyCurve, bPubKeyCurve[:])
	if err != nil {
		return nil, err
	}

	aPubKeyRaw, err := aPrivKey.GetPublic().Raw()
	if err != nil {
		return nil, err
	}

	// build the stable context information for key derivation
	ctx := buildSortedContext(aPubKeyRaw, bPubKeyRaw)
	h := hkdf.New(sha256.New, shared, nil, ctx)
	var seed [32]byte
	if _, err := io.ReadFull(h, seed[:]); err != nil {
		return nil, err
	}

	node, err := slip21.DeriveForPath(derivePath, seed[:])
	if err != nil {
		return nil, err
	}
	child := node.SymmetricKey()
	copy(seed[:], child)

	jointPriv := ed25519.NewKeyFromSeed(seed[:])

	return NewEd25519PrivKey(jointPriv), nil
}
