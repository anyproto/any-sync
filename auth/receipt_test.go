package auth

import (
	"crypto/ed25519"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"

	"github.com/anyproto/any-sync/auth/authproto"
	"github.com/anyproto/any-sync/coordinator/coordinatorproto"
	"github.com/anyproto/any-sync/net/secureservice/handshake"
	"github.com/anyproto/any-sync/util/crypto"
)

var updateVectors = flag.Bool("update", false, "rewrite testdata/vectors.json")

const vectorsPath = "testdata/vectors.json"

type vectorGrant struct {
	Perms      []int32  `json:"perms"`
	ValidUntil uint64   `json:"validUntil"`
	AllSpaces  bool     `json:"allSpaces,omitempty"`
	Spaces     []string `json:"spaces,omitempty"`
}

type vectorReceipt struct {
	Name       string        `json:"name"`
	IssuedAt   uint64        `json:"issuedAt"`
	ValidUntil uint64        `json:"validUntil"`
	Grants     []vectorGrant `json:"grants"`
	Payload    string        `json:"payloadHex"`
	Signature  string        `json:"signatureHex"`
	Raw        string        `json:"rawHex"`
}

type vectorGrantsEntry struct {
	Source   string        `json:"source"`
	Revision uint64        `json:"revision"`
	Grants   []vectorGrant `json:"grants"`
}

// vectorRejected is bytes a verifier must refuse.
type vectorRejected struct {
	Name string `json:"name"`
	Raw  string `json:"rawHex"`
}

type vectors struct {
	NetworkKeySeed  string              `json:"networkKeySeedHex"`
	AccountKeySeed  string              `json:"accountKeySeedHex"`
	NetworkId       string              `json:"networkId"`
	AccountIdentity string              `json:"accountIdentity"`
	AccountKeyProto string              `json:"accountKeyProtoHex"`
	SignedPrefix    string              `json:"signedPrefixHex"`
	Receipts        []vectorReceipt     `json:"receipts"`
	Rejected        []vectorRejected    `json:"rejectedReceipts"`
	GrantsEntries   []vectorGrantsEntry `json:"accountGrantsSetEntries"`
	GrantsRequest   string              `json:"accountGrantsSetRequestHex"`
}

// signedRaw returns a SignedReceipt of the payload bytes with the key's signature over signed.
func signedRaw(t *testing.T, key crypto.PrivKey, payload, signed []byte) []byte {
	sign, err := key.Sign(signed)
	require.NoError(t, err)
	raw, err := (&authproto.SignedReceipt{Payload: payload, Signature: sign}).MarshalVT()
	require.NoError(t, err)
	return raw
}

// rejectedVectors builds receipts the network key signed and a verifier still refuses.
func rejectedVectors(t *testing.T, networkKey crypto.PrivKey, account crypto.PubKey) []vectorRejected {
	identity, err := account.Marshall()
	require.NoError(t, err)
	payload := func(change func(p *authproto.ReceiptPayload)) []byte {
		p := &authproto.ReceiptPayload{
			Version:         ReceiptVersion,
			NetworkId:       networkKey.GetPublic().Network(),
			AccountIdentity: identity,
			IssuedAt:        1767225600,
			ValidUntil:      1767312000,
		}
		change(p)
		data, err := p.MarshalVT()
		require.NoError(t, err)
		return data
	}
	valid := payload(func(*authproto.ReceiptPayload) {})
	properly := func(data []byte) []byte { return signedRaw(t, networkKey, data, signedBytes(data)) }
	var res []vectorRejected
	for _, v := range []struct {
		name string
		raw  []byte
	}{
		{"signature over the payload without the prefix", signedRaw(t, networkKey, valid, valid)},
		{"version 0", properly(payload(func(p *authproto.ReceiptPayload) { p.Version = 0 }))},
		{"version 2", properly(payload(func(p *authproto.ReceiptPayload) { p.Version = 2 }))},
		{"another network in the payload", properly(payload(func(p *authproto.ReceiptPayload) { p.NetworkId = "other" }))},
		{"no account", properly(payload(func(p *authproto.ReceiptPayload) { p.AccountIdentity = nil }))},
		{"a payload that is no message", properly([]byte{0xff, 0xff, 0xff})},
	} {
		res = append(res, vectorRejected{Name: v.name, Raw: hex.EncodeToString(v.raw)})
	}
	return res
}

func (g vectorGrant) proto() *authproto.Grant {
	res := &authproto.Grant{ValidUntil: g.ValidUntil}
	for _, p := range g.Perms {
		res.Perms = append(res.Perms, authproto.Permission(p))
	}
	switch {
	case g.AllSpaces:
		res.Scope = &authproto.Grant_AllSpaces{AllSpaces: true}
	case len(g.Spaces) > 0:
		res.Scope = &authproto.Grant_Spaces{Spaces: &authproto.SpaceList{SpaceIds: g.Spaces}}
	}
	return res
}

func vectorGrants(grants []vectorGrant) []*authproto.Grant {
	var res []*authproto.Grant
	for _, g := range grants {
		res = append(res, g.proto())
	}
	return res
}

func keyFromSeed(t *testing.T, seedHex string) crypto.PrivKey {
	seed, err := hex.DecodeString(seedHex)
	require.NoError(t, err)
	require.Len(t, seed, ed25519.SeedSize)
	return crypto.NewEd25519PrivKey(ed25519.NewKeyFromSeed(seed))
}

// TestVectors pins the bytes other implementations must produce and accept.
func TestVectors(t *testing.T) {
	data, err := os.ReadFile(vectorsPath)
	require.NoError(t, err)
	var v vectors
	require.NoError(t, json.Unmarshal(data, &v))

	networkKey := keyFromSeed(t, v.NetworkKeySeed)
	accountKey := keyFromSeed(t, v.AccountKeySeed)
	accountProto, err := accountKey.GetPublic().Marshall()
	require.NoError(t, err)

	got := v
	got.NetworkId = networkKey.GetPublic().Network()
	got.AccountIdentity = accountKey.GetPublic().Account()
	got.AccountKeyProto = hex.EncodeToString(accountProto)
	got.SignedPrefix = hex.EncodeToString([]byte(receiptDomain))
	got.Receipts = nil
	for _, r := range v.Receipts {
		raw, err := IssueReceipt(networkKey, ReceiptParams{
			Account:    accountKey.GetPublic(),
			Grants:     vectorGrants(r.Grants),
			IssuedAt:   r.IssuedAt,
			ValidUntil: r.ValidUntil,
		})
		require.NoError(t, err)
		signed := &authproto.SignedReceipt{}
		require.NoError(t, signed.UnmarshalVT(raw))
		r.Payload = hex.EncodeToString(signed.Payload)
		r.Signature = hex.EncodeToString(signed.Signature)
		r.Raw = hex.EncodeToString(raw)
		got.Receipts = append(got.Receipts, r)
	}
	got.Rejected = rejectedVectors(t, networkKey, accountKey.GetPublic())
	req := &coordinatorproto.AccountGrantsSetRequest{}
	for _, e := range v.GrantsEntries {
		req.Entries = append(req.Entries, &coordinatorproto.AccountGrantsEntry{
			Identity: accountKey.GetPublic().Account(),
			Source:   e.Source,
			Grants:   vectorGrants(e.Grants),
			Revision: e.Revision,
		})
	}
	reqData, err := req.MarshalVT()
	require.NoError(t, err)
	got.GrantsRequest = hex.EncodeToString(reqData)

	if *updateVectors {
		out, err := json.MarshalIndent(got, "", "  ")
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(vectorsPath, append(out, '\n'), 0o644))
		return
	}
	require.Equal(t, v, got, "run `go test ./auth -run TestVectors -update` only for a deliberate format change")

	for _, r := range v.Receipts {
		raw, err := hex.DecodeString(r.Raw)
		require.NoError(t, err)
		payload, err := VerifyReceipt(v.NetworkId, raw)
		require.NoError(t, err, r.Name)
		assert.Equal(t, r.IssuedAt, payload.IssuedAt, r.Name)
		assert.Equal(t, r.ValidUntil, payload.ValidUntil, r.Name)
		assert.Len(t, payload.Grants, len(r.Grants), r.Name)
		assert.Equal(t, accountProto, payload.AccountIdentity, r.Name)
	}
	require.NotEmpty(t, v.Rejected)
	for _, r := range v.Rejected {
		raw, err := hex.DecodeString(r.Raw)
		require.NoError(t, err)
		_, err = VerifyReceipt(v.NetworkId, raw)
		assert.Error(t, err, r.Name)
	}
}

// The network key's signature is not enough: what it signed is checked too.
func TestVerifyReceipt_SignedButRefused(t *testing.T) {
	fx := newReceiptFixture(t)
	identity, err := fx.account.Marshall()
	require.NoError(t, err)
	signed := func(p *authproto.ReceiptPayload) []byte {
		data, err := p.MarshalVT()
		require.NoError(t, err)
		return signedRaw(t, fx.networkKey, data, signedBytes(data))
	}
	valid := func() *authproto.ReceiptPayload {
		return &authproto.ReceiptPayload{Version: ReceiptVersion, NetworkId: fx.networkId, AccountIdentity: identity, IssuedAt: 1, ValidUntil: 2}
	}
	_, err = VerifyReceipt(fx.networkId, signed(valid()))
	require.NoError(t, err)

	for name, tc := range map[string]struct {
		raw      []byte
		expected error
	}{
		"version 0":       {signed(&authproto.ReceiptPayload{NetworkId: fx.networkId, AccountIdentity: identity}), ErrReceiptVersion},
		"version 2":       {signed(&authproto.ReceiptPayload{Version: 2, NetworkId: fx.networkId, AccountIdentity: identity}), ErrReceiptVersion},
		"another network": {signed(&authproto.ReceiptPayload{Version: ReceiptVersion, NetworkId: "other", AccountIdentity: identity}), ErrReceiptNetwork},
		"no network":      {signed(&authproto.ReceiptPayload{Version: ReceiptVersion, AccountIdentity: identity}), ErrReceiptNetwork},
		"no account":      {signed(&authproto.ReceiptPayload{Version: ReceiptVersion, NetworkId: fx.networkId}), ErrReceiptMalformed},
		"no message":      {signedRaw(t, fx.networkKey, []byte{0xff, 0xff}, signedBytes([]byte{0xff, 0xff})), ErrReceiptMalformed},
		"signed without the prefix": {func() []byte {
			data, err := valid().MarshalVT()
			require.NoError(t, err)
			return signedRaw(t, fx.networkKey, data, data)
		}(), ErrReceiptSignature},
	} {
		_, err := VerifyReceipt(fx.networkId, tc.raw)
		assert.ErrorIs(t, err, tc.expected, name)
	}
}

type receiptFixture struct {
	networkKey crypto.PrivKey
	account    crypto.PubKey
	networkId  string
}

func newReceiptFixture(t *testing.T) *receiptFixture {
	networkKey, networkPub, err := crypto.GenerateRandomEd25519KeyPair()
	require.NoError(t, err)
	_, account, err := crypto.GenerateRandomEd25519KeyPair()
	require.NoError(t, err)
	return &receiptFixture{networkKey: networkKey, account: account, networkId: networkPub.Network()}
}

func (fx *receiptFixture) params() ReceiptParams {
	return ReceiptParams{
		Account:    fx.account,
		IssuedAt:   1_800_000_000,
		ValidUntil: 1_800_086_400,
		Grants: []*authproto.Grant{{
			Perms:      []authproto.Permission{authproto.Permission_SyncWrite, authproto.Permission_FileWrite},
			ValidUntil: 1_800_086_400,
			Scope:      &authproto.Grant_AllSpaces{AllSpaces: true},
		}},
	}
}

func TestIssueAndVerifyReceipt(t *testing.T) {
	fx := newReceiptFixture(t)
	raw, err := IssueReceipt(fx.networkKey, fx.params())
	require.NoError(t, err)

	t.Run("valid", func(t *testing.T) {
		payload, err := VerifyReceipt(fx.networkId, raw)
		require.NoError(t, err)
		assert.Equal(t, uint32(ReceiptVersion), payload.Version)
		assert.Equal(t, fx.networkId, payload.NetworkId)
		identity, err := fx.account.Marshall()
		require.NoError(t, err)
		assert.Equal(t, identity, payload.AccountIdentity)
		require.Len(t, payload.Grants, 1)
		assert.True(t, payload.Grants[0].GetAllSpaces())
	})
	t.Run("parse gives the same payload unverified", func(t *testing.T) {
		verified, err := VerifyReceipt(fx.networkId, raw)
		require.NoError(t, err)
		parsed, err := ParseReceipt(raw)
		require.NoError(t, err)
		assert.True(t, proto.Equal(verified, parsed))
	})
	t.Run("other network", func(t *testing.T) {
		other := newReceiptFixture(t)
		_, err := VerifyReceipt(other.networkId, raw)
		assert.ErrorIs(t, err, ErrReceiptSignature)
	})
	t.Run("bad network id", func(t *testing.T) {
		_, err := VerifyReceipt("not a network id", raw)
		assert.ErrorIs(t, err, ErrReceiptNetwork)
	})
	t.Run("changed payload", func(t *testing.T) {
		signed := &authproto.SignedReceipt{}
		require.NoError(t, signed.UnmarshalVT(raw))
		signed.Payload[len(signed.Payload)-1] ^= 1
		changed, err := signed.MarshalVT()
		require.NoError(t, err)
		_, err = VerifyReceipt(fx.networkId, changed)
		assert.ErrorIs(t, err, ErrReceiptSignature)
	})
	t.Run("empty and garbage", func(t *testing.T) {
		_, err := VerifyReceipt(fx.networkId, nil)
		assert.ErrorIs(t, err, ErrReceiptMalformed)
		_, err = VerifyReceipt(fx.networkId, []byte{0xff, 0xff, 0xff})
		assert.ErrorIs(t, err, ErrReceiptMalformed)
		_, err = ParseReceipt([]byte{0xff, 0xff, 0xff})
		assert.ErrorIs(t, err, ErrReceiptMalformed)
	})
	t.Run("empty bytes are no receipt", func(t *testing.T) {
		noPayload, err := (&authproto.SignedReceipt{Signature: []byte("sig")}).MarshalVT()
		require.NoError(t, err)
		noSignature, err := (&authproto.SignedReceipt{Payload: []byte("payload")}).MarshalVT()
		require.NoError(t, err)
		zeroPayload, err := (&authproto.ReceiptPayload{IssuedAt: 1}).MarshalVT()
		require.NoError(t, err)
		zeroVersion, err := (&authproto.SignedReceipt{Payload: zeroPayload, Signature: []byte("sig")}).MarshalVT()
		require.NoError(t, err)
		for name, data := range map[string][]byte{
			"nil":          nil,
			"empty":        {},
			"no payload":   noPayload,
			"no signature": noSignature,
			"zero version": zeroVersion,
		} {
			_, err := ParseReceipt(data)
			assert.ErrorIs(t, err, ErrReceiptMalformed, name)
			_, err = VerifyReceipt(fx.networkId, data)
			assert.Error(t, err, name)
		}
	})
}

func TestSignReceiptRejects(t *testing.T) {
	fx := newReceiptFixture(t)
	t.Run("version", func(t *testing.T) {
		_, err := SignReceipt(fx.networkKey, &authproto.ReceiptPayload{Version: 2, NetworkId: fx.networkId})
		assert.ErrorIs(t, err, ErrReceiptVersion)
	})
	t.Run("network", func(t *testing.T) {
		_, err := SignReceipt(fx.networkKey, &authproto.ReceiptPayload{Version: ReceiptVersion, NetworkId: "other"})
		assert.ErrorIs(t, err, ErrReceiptNetwork)
	})
	t.Run("no account", func(t *testing.T) {
		_, err := IssueReceipt(fx.networkKey, ReceiptParams{})
		assert.ErrorIs(t, err, ErrReceiptMalformed)
		_, err = SignReceipt(fx.networkKey, &authproto.ReceiptPayload{Version: ReceiptVersion, NetworkId: fx.networkId})
		assert.ErrorIs(t, err, ErrReceiptMalformed)
	})
	t.Run("no network key", func(t *testing.T) {
		_, err := IssueReceipt(nil, fx.params())
		assert.ErrorIs(t, err, ErrReceiptNetwork)
		_, err = SignReceipt(nil, &authproto.ReceiptPayload{Version: ReceiptVersion})
		assert.ErrorIs(t, err, ErrReceiptNetwork)
	})
}

// The network key also signs bare payloads elsewhere (space receipts, acl records).
// A signature over the bare receipt payload must not make a receipt.
func TestReceiptDomainSeparation(t *testing.T) {
	fx := newReceiptFixture(t)
	identity, err := fx.account.Marshall()
	require.NoError(t, err)
	data, err := (&authproto.ReceiptPayload{
		Version:         ReceiptVersion,
		NetworkId:       fx.networkId,
		AccountIdentity: identity,
		IssuedAt:        1_800_000_000,
		ValidUntil:      1_800_086_400,
	}).MarshalVT()
	require.NoError(t, err)
	bareSign, err := fx.networkKey.Sign(data)
	require.NoError(t, err)
	raw, err := (&authproto.SignedReceipt{Payload: data, Signature: bareSign}).MarshalVT()
	require.NoError(t, err)
	_, err = VerifyReceipt(fx.networkId, raw)
	assert.ErrorIs(t, err, ErrReceiptSignature)

	assert.Equal(t, byte(0), receiptDomain[0], "the signed bytes start with an illegal protobuf tag")
	assert.Error(t, (&authproto.ReceiptPayload{}).UnmarshalVT(signedBytes(data)))
}

// A receipt from a newer coordinator keeps working: unknown fields are skipped,
// an unknown permission stays in the grant, an unknown scope leaves the grant without one.
func TestReceiptForwardCompatibility(t *testing.T) {
	fx := newReceiptFixture(t)
	identity, err := fx.account.Marshall()
	require.NoError(t, err)

	var futureGrant []byte
	futureGrant = protowire.AppendTag(futureGrant, 1, protowire.BytesType)
	futureGrant = protowire.AppendBytes(futureGrant, []byte{byte(authproto.Permission_SyncWrite), 77})
	futureGrant = protowire.AppendTag(futureGrant, 2, protowire.VarintType)
	futureGrant = protowire.AppendVarint(futureGrant, 1_800_086_400)
	futureGrant = protowire.AppendTag(futureGrant, 9, protowire.BytesType)
	futureGrant = protowire.AppendBytes(futureGrant, []byte("future scope"))

	data, err := (&authproto.ReceiptPayload{
		Version:         ReceiptVersion,
		NetworkId:       fx.networkId,
		AccountIdentity: identity,
		IssuedAt:        1_800_000_000,
		ValidUntil:      1_800_086_400,
	}).MarshalVT()
	require.NoError(t, err)
	data = protowire.AppendTag(data, 6, protowire.BytesType)
	data = protowire.AppendBytes(data, futureGrant)
	data = protowire.AppendTag(data, 42, protowire.BytesType)
	data = protowire.AppendBytes(data, []byte("future field"))

	sign, err := fx.networkKey.Sign(signedBytes(data))
	require.NoError(t, err)
	raw, err := (&authproto.SignedReceipt{Payload: data, Signature: sign}).MarshalVT()
	require.NoError(t, err)

	payload, err := VerifyReceipt(fx.networkId, raw)
	require.NoError(t, err)
	require.Len(t, payload.Grants, 1)
	assert.Equal(t, []authproto.Permission{authproto.Permission_SyncWrite, 77}, payload.Grants[0].Perms)
	assert.Nil(t, payload.Grants[0].Scope)
}

func TestReceiptSize(t *testing.T) {
	fx := newReceiptFixture(t)
	raw, err := IssueReceipt(fx.networkKey, fx.params())
	require.NoError(t, err)
	assert.Less(t, len(raw), 256, "a receipt with the two write grants stays small in the handshake")

	// a receipt no handshake can carry is not issued
	spaces := func(n int) *authproto.Grant {
		ids := make([]string, n)
		for i := range ids {
			ids[i] = fmt.Sprintf("bafyreigv2q3ozl4yjkxfh5e3bq7qqk6m3q4z5q2f7vqk2z7x3e5w6n%04d.2lhdbvetdrq52", i)
		}
		return &authproto.Grant{Perms: []authproto.Permission{authproto.Permission_SyncWrite}, ValidUntil: fx.params().ValidUntil,
			Scope: &authproto.Grant_Spaces{Spaces: &authproto.SpaceList{SpaceIds: ids}}}
	}
	issue := func(n int) (raw []byte, err error) {
		p := fx.params()
		p.Grants = []*authproto.Grant{spaces(n)}
		return IssueReceipt(fx.networkKey, p)
	}
	fits := 1
	for ; ; fits++ {
		if _, err = issue(fits + 1); err != nil {
			break
		}
	}
	assert.ErrorIs(t, err, ErrReceiptSize)
	raw, err = issue(fits)
	require.NoError(t, err)
	assert.LessOrEqual(t, len(raw), MaxReceiptSize)
	assert.True(t, handshake.HeadersFit(map[string][]byte{HeaderSyncReceipt: raw}))
	assert.Greater(t, fits, 50, "a list of spaces fits")
}
