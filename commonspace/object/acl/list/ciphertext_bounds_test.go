package list

import (
	"bytes"
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/anyproto/any-sync/commonspace/object/accountdata"
	"github.com/anyproto/any-sync/commonspace/object/acl/aclrecordproto"
	"github.com/anyproto/any-sync/commonspace/object/acl/list/listtest"
	"github.com/anyproto/any-sync/commonspace/object/acl/recordverifier"
	"github.com/anyproto/any-sync/consensus/consensusproto"
	"github.com/anyproto/any-sync/util/crypto"
)

func TestValidateCiphertextBounds_Metadata(t *testing.T) {
	shortInputs := []struct {
		name string
		data []byte
	}{
		{"nil", nil},
		{"5 bytes", bytes.Repeat([]byte{0x01}, 5)},
		{"31 bytes", bytes.Repeat([]byte{0x02}, 31)},
		{"32 bytes", bytes.Repeat([]byte{0x03}, 32)},
		{"overhead minus one", bytes.Repeat([]byte{0x04}, MinMetadataLen-1)},
	}

	makeRequestJoin := func(t *testing.T, fx *aclFixture, meta []byte) (*consensusproto.RawRecord, *consensusproto.RawRecordWithId) {
		content := requestJoinContent(t, fx)
		content.GetRequestJoin().Metadata = meta
		return signTestAclRecord(t, fx.accountKeys, fx.ownerAcl.AclState().LastRecordId(), content)
	}

	makeInviteJoin := func(t *testing.T, fx *aclFixture, meta []byte) (*consensusproto.RawRecord, *consensusproto.RawRecordWithId) {
		inv, err := fx.ownerAcl.RecordBuilder().BuildInviteAnyone(AclPermissionsWriter)
		require.NoError(t, err)
		fx.addRec(t, listtest.WrapAclRecord(inv.InviteRec))

		joinRaw, err := fx.accountAcl.RecordBuilder().BuildInviteJoinWithoutApprove(InviteJoinPayload{
			InviteKey:   inv.InviteKey,
			Permissions: AclPermissionsWriter,
			Metadata:    mockMetadata,
		})
		require.NoError(t, err)
		content := singleContent(t, joinRaw)
		content.GetInviteJoin().Metadata = meta
		return signTestAclRecord(t, fx.accountKeys, fx.ownerAcl.AclState().LastRecordId(), content)
	}

	makeAccountsAdd := func(t *testing.T, fx *aclFixture, meta []byte) (*consensusproto.RawRecord, *consensusproto.RawRecordWithId) {
		addRaw, err := fx.ownerAcl.RecordBuilder().BuildAccountsAdd(AccountsAddPayload{
			Additions: []AccountAdd{{
				Identity:    fx.accountKeys.SignKey.GetPublic(),
				Permissions: AclPermissionsWriter,
				Metadata:    mockMetadata,
			}},
		})
		require.NoError(t, err)
		content := singleContent(t, addRaw)
		content.GetAccountsAdd().Additions[0].Metadata = meta
		return signTestAclRecord(t, fx.ownerKeys, fx.ownerAcl.AclState().LastRecordId(), content)
	}

	builders := []struct {
		name  string
		build func(t *testing.T, fx *aclFixture, meta []byte) (*consensusproto.RawRecord, *consensusproto.RawRecordWithId)
	}{
		{"request join", makeRequestJoin},
		{"invite join", makeInviteJoin},
		{"accounts add", makeAccountsAdd},
	}

	failAfterValid := func(t *testing.T) func(*AclState) error {
		return func(*AclState) error {
			t.Fatal("afterValid ran for a rejected record")
			return nil
		}
	}

	for _, b := range builders {
		t.Run(b.name+"/short metadata rejected", func(t *testing.T) {
			for _, tc := range shortInputs {
				t.Run(tc.name, func(t *testing.T) {
					fx := newFixture(t)
					raw, wrapped := b.build(t, fx, tc.data)
					head := fx.ownerAcl.AclState().LastRecordId()

					require.ErrorIs(t, fx.ownerAcl.ValidateRawRecord(raw, failAfterValid(t)), ErrMetadataTooShort)
					assert.Equal(t, head, fx.ownerAcl.AclState().LastRecordId())

					require.ErrorIs(t, fx.ownerAcl.AddRawRecord(wrapped), ErrMetadataTooShort)
					assert.Equal(t, head, fx.ownerAcl.AclState().LastRecordId())
				})
			}
		})

		t.Run(b.name+"/oversized metadata rejected", func(t *testing.T) {
			fx := newFixture(t)
			raw, wrapped := b.build(t, fx, bytes.Repeat([]byte{0x05}, MaxMetadataLen+1))
			head := fx.ownerAcl.AclState().LastRecordId()

			require.ErrorIs(t, fx.ownerAcl.ValidateRawRecord(raw, failAfterValid(t)), ErrMetadataTooLarge)
			require.ErrorIs(t, fx.ownerAcl.AddRawRecord(wrapped), ErrMetadataTooLarge)
			assert.Equal(t, head, fx.ownerAcl.AclState().LastRecordId())
		})
	}

	t.Run("direct helper checks non-nil empty slice", func(t *testing.T) {
		v := &contentValidator{}
		require.ErrorIs(t, v.validateMetadata([]byte{}), ErrMetadataTooShort)
		require.ErrorIs(t, v.validateEncryptedReadKey([]byte{}), ErrIncorrectReadKey)
	})

	t.Run("multi-entry accounts add with second entry invalid", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			meta []byte
			err  error
		}{
			{"short metadata", []byte("short"), ErrMetadataTooShort},
			{"oversized metadata", bytes.Repeat([]byte{0x06}, MaxMetadataLen+1), ErrMetadataTooLarge},
		} {
			t.Run(tc.name, func(t *testing.T) {
				fx := newFixture(t)
				secondKeys, err := accountdata.NewRandom()
				require.NoError(t, err)
				addRaw, err := fx.ownerAcl.RecordBuilder().BuildAccountsAdd(AccountsAddPayload{
					Additions: []AccountAdd{
						{
							Identity:    fx.accountKeys.SignKey.GetPublic(),
							Permissions: AclPermissionsWriter,
							Metadata:    mockMetadata,
						},
						{
							Identity:    secondKeys.SignKey.GetPublic(),
							Permissions: AclPermissionsReader,
							Metadata:    mockMetadata,
						},
					},
				})
				require.NoError(t, err)
				content := singleContent(t, addRaw)
				content.GetAccountsAdd().Additions[1].Metadata = tc.meta
				head := fx.ownerAcl.AclState().LastRecordId()
				raw, wrapped := signTestAclRecord(t, fx.ownerKeys, head, content)

				require.ErrorIs(t, fx.ownerAcl.ValidateRawRecord(raw, failAfterValid(t)), tc.err)
				require.ErrorIs(t, fx.ownerAcl.AddRawRecord(wrapped), tc.err)
				assert.Equal(t, head, fx.ownerAcl.AclState().LastRecordId())
				assert.True(t, fx.ownerAcl.AclState().Permissions(fx.accountKeys.SignKey.GetPublic()).NoPermissions())
				assert.True(t, fx.ownerAcl.AclState().Permissions(secondKeys.SignKey.GetPublic()).NoPermissions())
			})
		}
	})

	t.Run("mixed content with short metadata rejected atomically", func(t *testing.T) {
		for _, validFirst := range []bool{true, false} {
			name := "short then valid"
			if validFirst {
				name = "valid then short"
			}
			t.Run(name, func(t *testing.T) {
				fx := newFixture(t)
				addRaw, err := fx.ownerAcl.RecordBuilder().BuildAccountsAdd(AccountsAddPayload{
					Additions: []AccountAdd{{
						Identity:    fx.accountKeys.SignKey.GetPublic(),
						Permissions: AclPermissionsWriter,
						Metadata:    mockMetadata,
					}},
				})
				require.NoError(t, err)
				badAdd := singleContent(t, addRaw)
				badAdd.GetAccountsAdd().Additions[0].Metadata = []byte("short")

				validInvite := requestToJoinInviteContent(t)
				contents := []*aclrecordproto.AclContentValue{badAdd, validInvite}
				if validFirst {
					contents = []*aclrecordproto.AclContentValue{validInvite, badAdd}
				}

				head := fx.ownerAcl.AclState().LastRecordId()
				raw, wrapped := signTestAclRecord(t, fx.ownerKeys, head, contents...)
				require.ErrorIs(t, fx.ownerAcl.ValidateRawRecord(raw, failAfterValid(t)), ErrMetadataTooShort)
				require.ErrorIs(t, fx.ownerAcl.AddRawRecord(wrapped), ErrMetadataTooShort)
				assert.Equal(t, head, fx.ownerAcl.AclState().LastRecordId())
				assert.Empty(t, fx.ownerAcl.AclState().Invites())
				assert.True(t, fx.ownerAcl.AclState().Permissions(fx.accountKeys.SignKey.GetPublic()).NoPermissions())
			})
		}
	})

	t.Run("request join on anyone-can-join invite preserves invite error precedence", func(t *testing.T) {
		fx := newFixture(t)
		inv, err := fx.ownerAcl.RecordBuilder().BuildInviteAnyone(AclPermissionsWriter)
		require.NoError(t, err)
		invRec := listtest.WrapAclRecord(inv.InviteRec)
		fx.addRec(t, invRec)

		rawId, err := fx.accountKeys.SignKey.GetPublic().Raw()
		require.NoError(t, err)
		sig, err := inv.InviteKey.Sign(rawId)
		require.NoError(t, err)
		protoId, err := fx.accountKeys.SignKey.GetPublic().Marshall()
		require.NoError(t, err)
		content := &aclrecordproto.AclContentValue{
			Value: &aclrecordproto.AclContentValue_RequestJoin{
				RequestJoin: &aclrecordproto.AclAccountRequestJoin{
					InviteIdentity:          protoId,
					InviteRecordId:          invRec.Id,
					InviteIdentitySignature: sig,
					Metadata:                []byte("short"),
				},
			},
		}
		raw, _ := signTestAclRecord(t, fx.accountKeys, fx.ownerAcl.AclState().LastRecordId(), content)
		require.ErrorIs(t, fx.ownerAcl.ValidateRawRecord(raw, failAfterValid(t)), ErrNoSuchInvite)
	})

	t.Run("exact boundary plaintexts round-trip", func(t *testing.T) {
		maxPlaintext := bytes.Repeat([]byte{'m'}, MaxMetadataLen-MinMetadataLen)
		for _, tc := range []struct {
			name    string
			plain   []byte
			wantLen int
		}{
			{"empty plaintext at min boundary", nil, MinMetadataLen},
			{"max plaintext at max boundary", maxPlaintext, MaxMetadataLen},
		} {
			t.Run(tc.name+"/request join", func(t *testing.T) {
				fx := newFixture(t)
				inv, err := fx.ownerAcl.RecordBuilder().BuildInvite()
				require.NoError(t, err)
				fx.addRec(t, listtest.WrapAclRecord(inv.InviteRec))

				raw, err := fx.accountAcl.RecordBuilder().BuildRequestJoin(RequestJoinPayload{
					InviteKey: inv.InviteKey,
					Metadata:  tc.plain,
				})
				require.NoError(t, err)
				assert.Len(t, singleContent(t, raw).GetRequestJoin().Metadata, tc.wantLen)
				require.NoError(t, fx.ownerAcl.ValidateRawRecord(raw, nil))
				fx.addRec(t, listtest.WrapAclRecord(raw))

				meta, err := fx.ownerAcl.AclState().GetMetadata(fx.accountKeys.SignKey.GetPublic(), true)
				require.NoError(t, err)
				if tc.plain == nil {
					assert.Empty(t, meta)
				} else {
					assert.Equal(t, tc.plain, meta)
				}
			})

			t.Run(tc.name+"/invite join", func(t *testing.T) {
				fx := newFixture(t)
				inv, err := fx.ownerAcl.RecordBuilder().BuildInviteAnyone(AclPermissionsWriter)
				require.NoError(t, err)
				fx.addRec(t, listtest.WrapAclRecord(inv.InviteRec))

				raw, err := fx.accountAcl.RecordBuilder().BuildInviteJoinWithoutApprove(InviteJoinPayload{
					InviteKey:   inv.InviteKey,
					Permissions: AclPermissionsWriter,
					Metadata:    tc.plain,
				})
				require.NoError(t, err)
				assert.Len(t, singleContent(t, raw).GetInviteJoin().Metadata, tc.wantLen)
				require.NoError(t, fx.ownerAcl.ValidateRawRecord(raw, nil))
				fx.addRec(t, listtest.WrapAclRecord(raw))

				meta, err := fx.ownerAcl.AclState().GetMetadata(fx.accountKeys.SignKey.GetPublic(), true)
				require.NoError(t, err)
				if tc.plain == nil {
					assert.Empty(t, meta)
				} else {
					assert.Equal(t, tc.plain, meta)
				}
			})

			t.Run(tc.name+"/accounts add", func(t *testing.T) {
				fx := newFixture(t)
				raw, err := fx.ownerAcl.RecordBuilder().BuildAccountsAdd(AccountsAddPayload{
					Additions: []AccountAdd{{
						Identity:    fx.accountKeys.SignKey.GetPublic(),
						Permissions: AclPermissionsWriter,
						Metadata:    tc.plain,
					}},
				})
				require.NoError(t, err)
				assert.Len(t, singleContent(t, raw).GetAccountsAdd().Additions[0].Metadata, tc.wantLen)
				require.NoError(t, fx.ownerAcl.ValidateRawRecord(raw, nil))
				fx.addRec(t, listtest.WrapAclRecord(raw))

				meta, err := fx.ownerAcl.AclState().GetMetadata(fx.accountKeys.SignKey.GetPublic(), true)
				require.NoError(t, err)
				if tc.plain == nil {
					assert.Empty(t, meta)
				} else {
					assert.Equal(t, tc.plain, meta)
				}
			})
		}
	})
}

func TestValidateCiphertextBounds_EncryptedReadKey(t *testing.T) {
	shortKeys := []struct {
		name string
		data []byte
	}{
		{"nil", nil},
		{"5 bytes", bytes.Repeat([]byte{0x01}, 5)},
		{"overhead minus one", bytes.Repeat([]byte{0x02}, crypto.X25519Overhead-1)},
	}

	newKeyChange := func(t *testing.T) ReadKeyChangePayload {
		mdKey, _, err := crypto.GenerateRandomEd25519KeyPair()
		require.NoError(t, err)
		return ReadKeyChangePayload{
			MetadataKey: mdKey,
			ReadKey:     crypto.NewAES(),
		}
	}

	failAfterValid := func(t *testing.T) func(*AclState) error {
		return func(*AclState) error {
			t.Fatal("afterValid ran for a rejected record")
			return nil
		}
	}

	findAccountKeyIndex := func(t *testing.T, keys []*aclrecordproto.AclEncryptedReadKey, target crypto.PubKey) int {
		t.Helper()
		idx := slices.IndexFunc(keys, func(k *aclrecordproto.AclEncryptedReadKey) bool {
			pk, err := crypto.UnmarshalEd25519PublicKeyProto(k.Identity)
			require.NoError(t, err)
			return pk.Equals(target)
		})
		require.NotEqual(t, -1, idx, "target identity not found in AccountKeys")
		return idx
	}

	cases := []struct {
		name  string
		build func(t *testing.T, fx *aclFixture, encKey []byte) (*consensusproto.RawRecord, *consensusproto.RawRecordWithId)
	}{
		{
			name: "invite anyone",
			build: func(t *testing.T, fx *aclFixture, encKey []byte) (*consensusproto.RawRecord, *consensusproto.RawRecordWithId) {
				inv, err := fx.ownerAcl.RecordBuilder().BuildInviteAnyone(AclPermissionsWriter)
				require.NoError(t, err)
				content := singleContent(t, inv.InviteRec)
				content.GetInvite().EncryptedReadKey = encKey
				return signTestAclRecord(t, fx.ownerKeys, fx.ownerAcl.AclState().LastRecordId(), content)
			},
		},
		{
			name: "invite join",
			build: func(t *testing.T, fx *aclFixture, encKey []byte) (*consensusproto.RawRecord, *consensusproto.RawRecordWithId) {
				inv, err := fx.ownerAcl.RecordBuilder().BuildInviteAnyone(AclPermissionsWriter)
				require.NoError(t, err)
				fx.addRec(t, listtest.WrapAclRecord(inv.InviteRec))
				joinRaw, err := fx.accountAcl.RecordBuilder().BuildInviteJoinWithoutApprove(InviteJoinPayload{
					InviteKey:   inv.InviteKey,
					Permissions: AclPermissionsWriter,
					Metadata:    mockMetadata,
				})
				require.NoError(t, err)
				content := singleContent(t, joinRaw)
				content.GetInviteJoin().EncryptedReadKey = encKey
				return signTestAclRecord(t, fx.accountKeys, fx.ownerAcl.AclState().LastRecordId(), content)
			},
		},
		{
			name: "accounts add second entry",
			build: func(t *testing.T, fx *aclFixture, encKey []byte) (*consensusproto.RawRecord, *consensusproto.RawRecordWithId) {
				secondKeys, err := accountdata.NewRandom()
				require.NoError(t, err)
				addRaw, err := fx.ownerAcl.RecordBuilder().BuildAccountsAdd(AccountsAddPayload{
					Additions: []AccountAdd{
						{
							Identity:    fx.accountKeys.SignKey.GetPublic(),
							Permissions: AclPermissionsWriter,
							Metadata:    mockMetadata,
						},
						{
							Identity:    secondKeys.SignKey.GetPublic(),
							Permissions: AclPermissionsReader,
							Metadata:    mockMetadata,
						},
					},
				})
				require.NoError(t, err)
				content := singleContent(t, addRaw)
				content.GetAccountsAdd().Additions[1].EncryptedReadKey = encKey
				return signTestAclRecord(t, fx.ownerKeys, fx.ownerAcl.AclState().LastRecordId(), content)
			},
		},
		{
			name: "request accept",
			build: func(t *testing.T, fx *aclFixture, encKey []byte) (*consensusproto.RawRecord, *consensusproto.RawRecordWithId) {
				inv, err := fx.ownerAcl.RecordBuilder().BuildInvite()
				require.NoError(t, err)
				fx.addRec(t, listtest.WrapAclRecord(inv.InviteRec))
				joinRaw, err := fx.accountAcl.RecordBuilder().BuildRequestJoin(RequestJoinPayload{
					InviteKey: inv.InviteKey,
					Metadata:  mockMetadata,
				})
				require.NoError(t, err)
				joinRec := listtest.WrapAclRecord(joinRaw)
				fx.addRec(t, joinRec)

				acceptRaw, err := fx.ownerAcl.RecordBuilder().BuildRequestAccept(RequestAcceptPayload{
					RequestRecordId: joinRec.Id,
					Permissions:     AclPermissionsWriter,
				})
				require.NoError(t, err)
				content := singleContent(t, acceptRaw)
				content.GetRequestAccept().EncryptedReadKey = encKey
				return signTestAclRecord(t, fx.ownerKeys, fx.ownerAcl.AclState().LastRecordId(), content)
			},
		},
		{
			name: "read key change non-first account key",
			build: func(t *testing.T, fx *aclFixture, encKey []byte) (*consensusproto.RawRecord, *consensusproto.RawRecordWithId) {
				fx.inviteAccount(t, AclPermissionsWriter)
				rkRaw, err := fx.ownerAcl.RecordBuilder().BuildReadKeyChange(newKeyChange(t))
				require.NoError(t, err)
				content := singleContent(t, rkRaw)
				rkc := content.GetReadKeyChange()
				require.Len(t, rkc.AccountKeys, 2)
				// Ensure the non-owner entry sits at index 1 so index 0 stays valid and the loop is exercised deterministically.
				writerIdx := findAccountKeyIndex(t, rkc.AccountKeys, fx.accountKeys.SignKey.GetPublic())
				if writerIdx == 0 {
					rkc.AccountKeys[0], rkc.AccountKeys[1] = rkc.AccountKeys[1], rkc.AccountKeys[0]
				}
				rkc.AccountKeys[1].EncryptedReadKey = encKey
				return signTestAclRecord(t, fx.ownerKeys, fx.ownerAcl.AclState().LastRecordId(), content)
			},
		},
		{
			name: "read key change non-first invite key",
			build: func(t *testing.T, fx *aclFixture, encKey []byte) (*consensusproto.RawRecord, *consensusproto.RawRecordWithId) {
				inv1, err := fx.ownerAcl.RecordBuilder().BuildInviteAnyone(AclPermissionsReader)
				require.NoError(t, err)
				fx.addRec(t, listtest.WrapAclRecord(inv1.InviteRec))
				inv2, err := fx.ownerAcl.RecordBuilder().BuildInviteAnyone(AclPermissionsWriter)
				require.NoError(t, err)
				fx.addRec(t, listtest.WrapAclRecord(inv2.InviteRec))
				rkRaw, err := fx.ownerAcl.RecordBuilder().BuildReadKeyChange(newKeyChange(t))
				require.NoError(t, err)
				content := singleContent(t, rkRaw)
				rkc := content.GetReadKeyChange()
				require.Len(t, rkc.InviteKeys, 2)
				rkc.InviteKeys[1].EncryptedReadKey = encKey
				return signTestAclRecord(t, fx.ownerKeys, fx.ownerAcl.AclState().LastRecordId(), content)
			},
		},
		{
			name: "account remove read key change non-first account key",
			build: func(t *testing.T, fx *aclFixture, encKey []byte) (*consensusproto.RawRecord, *consensusproto.RawRecordWithId) {
				fx.inviteAccount(t, AclPermissionsWriter)
				thirdKeys, err := accountdata.NewRandom()
				require.NoError(t, err)
				addRaw, err := fx.ownerAcl.RecordBuilder().BuildAccountsAdd(AccountsAddPayload{
					Additions: []AccountAdd{{
						Identity:    thirdKeys.SignKey.GetPublic(),
						Permissions: AclPermissionsReader,
						Metadata:    mockMetadata,
					}},
				})
				require.NoError(t, err)
				fx.addRec(t, listtest.WrapAclRecord(addRaw))

				remRaw, err := fx.ownerAcl.RecordBuilder().BuildAccountRemove(AccountRemovePayload{
					Identities: []crypto.PubKey{fx.accountKeys.SignKey.GetPublic()},
					Change:     newKeyChange(t),
				})
				require.NoError(t, err)
				content := singleContent(t, remRaw)
				rkc := content.GetAccountRemove().ReadKeyChange
				require.Len(t, rkc.AccountKeys, 2)
				thirdIdx := findAccountKeyIndex(t, rkc.AccountKeys, thirdKeys.SignKey.GetPublic())
				if thirdIdx == 0 {
					rkc.AccountKeys[0], rkc.AccountKeys[1] = rkc.AccountKeys[1], rkc.AccountKeys[0]
				}
				rkc.AccountKeys[1].EncryptedReadKey = encKey
				return signTestAclRecord(t, fx.ownerKeys, fx.ownerAcl.AclState().LastRecordId(), content)
			},
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			for _, tc := range shortKeys {
				t.Run(tc.name, func(t *testing.T) {
					fx := newFixture(t)
					raw, wrapped := c.build(t, fx, tc.data)
					head := fx.ownerAcl.AclState().LastRecordId()

					require.ErrorIs(t, fx.ownerAcl.ValidateRawRecord(raw, failAfterValid(t)), ErrIncorrectReadKey)
					require.ErrorIs(t, fx.ownerAcl.AddRawRecord(wrapped), ErrIncorrectReadKey)
					assert.Equal(t, head, fx.ownerAcl.AclState().LastRecordId())
				})
			}

			// Exact X25519Overhead length satisfies the validator bound for non-self entries.
			t.Run("exact overhead length accepted by validator", func(t *testing.T) {
				fx := newFixture(t)
				raw, _ := c.build(t, fx, bytes.Repeat([]byte{0x09}, crypto.X25519Overhead))
				require.NoError(t, fx.ownerAcl.ValidateRawRecord(raw, nil))
			})
		})
	}

	t.Run("request-to-join invite allows nil encrypted read key", func(t *testing.T) {
		fx := newFixture(t)
		inv, err := fx.ownerAcl.RecordBuilder().BuildInvite()
		require.NoError(t, err)
		assert.Nil(t, singleContent(t, inv.InviteRec).GetInvite().EncryptedReadKey)
		require.NoError(t, fx.ownerAcl.ValidateRawRecord(inv.InviteRec, nil))
	})

	t.Run("mixed content with short encrypted read key rejected atomically", func(t *testing.T) {
		fx := newFixture(t)
		inv, err := fx.ownerAcl.RecordBuilder().BuildInviteAnyone(AclPermissionsWriter)
		require.NoError(t, err)
		badInv := singleContent(t, inv.InviteRec)
		badInv.GetInvite().EncryptedReadKey = []byte("short")

		validInv := requestToJoinInviteContent(t)
		head := fx.ownerAcl.AclState().LastRecordId()
		raw, wrapped := signTestAclRecord(t, fx.ownerKeys, head, validInv, badInv)
		require.ErrorIs(t, fx.ownerAcl.ValidateRawRecord(raw, failAfterValid(t)), ErrIncorrectReadKey)
		require.ErrorIs(t, fx.ownerAcl.AddRawRecord(wrapped), ErrIncorrectReadKey)
		assert.Equal(t, head, fx.ownerAcl.AclState().LastRecordId())
		assert.Empty(t, fx.ownerAcl.AclState().Invites())
	})
}

// TestCiphertextBounds_AcceptedLogReplaysAndDecryptReturnsError verifies that accepted logs containing
// out-of-bounds ciphertexts replay and rebuild across verifiers, and decrypting short metadata returns an error.
func TestCiphertextBounds_AcceptedLogReplaysAndDecryptReturnsError(t *testing.T) {
	shortSamples := []struct {
		name string
		data []byte
	}{
		{"empty", nil},
		{"5 bytes", []byte("12345")},
		{"31 bytes", bytes.Repeat([]byte{0x07}, 31)},
	}

	netPriv, netPub, err := crypto.GenerateRandomEd25519KeyPair()
	require.NoError(t, err)
	netPubProto, err := netPub.Marshall()
	require.NoError(t, err)

	acceptWithNetKey := func(t *testing.T, raw *consensusproto.RawRecord) *consensusproto.RawRecordWithId {
		t.Helper()
		cp := &consensusproto.RawRecord{
			Payload:          raw.Payload,
			Signature:        raw.Signature,
			AcceptorIdentity: netPubProto,
		}
		sig, err := netPriv.Sign(cp.Payload)
		require.NoError(t, err)
		cp.AcceptorSignature = sig
		return listtest.WrapAclRecord(cp)
	}

	newNetFixture := func(t *testing.T) (*aclFixture, *accountdata.AccountKeys) {
		t.Helper()
		fx := newFixture(t)
		inv, err := fx.ownerAcl.RecordBuilder().BuildInvite()
		require.NoError(t, err)
		invRec := acceptWithNetKey(t, inv.InviteRec)
		fx.addRec(t, invRec)

		joinRaw, err := fx.accountAcl.RecordBuilder().BuildRequestJoin(RequestJoinPayload{
			InviteKey: inv.InviteKey,
			Metadata:  mockMetadata,
		})
		require.NoError(t, err)
		joinRec := acceptWithNetKey(t, joinRaw)
		fx.addRec(t, joinRec)

		acceptRaw, err := fx.ownerAcl.RecordBuilder().BuildRequestAccept(RequestAcceptPayload{
			RequestRecordId: joinRec.Id,
			Permissions:     AclPermissionsWriter,
		})
		require.NoError(t, err)
		fx.addRec(t, acceptWithNetKey(t, acceptRaw))

		outsiderKeys, err := accountdata.NewRandom()
		require.NoError(t, err)
		return fx, outsiderKeys
	}

	type decryptCheck struct {
		storage      Storage
		keys         *accountdata.AccountKeys
		target       crypto.PubKey
		rawMeta      []byte
		pending      bool
		wantDecrypt  error
		wantPlainRaw []byte
	}

	rebuildAndCheck := func(t *testing.T, c decryptCheck) {
		t.Helper()
		verifiers := []struct {
			name     string
			verifier recordverifier.AcceptorVerifier
		}{
			{"validating", recordverifier.NewValidateFull()},
			{"accepted log", recordverifier.NewValidateAcceptedLog()},
			{"network", recordverifier.New(netPub)},
			{"no validate", noValidateVerifier{}},
		}
		for _, v := range verifiers {
			rebuilt, err := BuildAclListWithIdentity(c.keys, c.storage, v.verifier)
			require.NoError(t, err, v.name)
			st := rebuilt.AclState()

			gotRaw, err := st.GetMetadata(c.target, false)
			require.NoError(t, err, v.name)
			assert.Equal(t, c.rawMeta, gotRaw, v.name)

			gotPlain, err := st.GetMetadata(c.target, true)
			if c.wantDecrypt != nil {
				require.ErrorIs(t, err, c.wantDecrypt, v.name)
			} else {
				require.NoError(t, err, v.name)
				assert.Equal(t, c.wantPlainRaw, gotPlain, v.name)
			}

			if c.pending {
				recs, err := st.JoinRecords(false)
				require.NoError(t, err, v.name)
				require.Len(t, recs, 1, v.name)
				assert.Equal(t, c.rawMeta, recs[0].RequestMetadata, v.name)

				_, err = st.JoinRecords(true)
				require.ErrorIs(t, err, c.wantDecrypt, v.name)

				rec, err := st.JoinRecord(c.target, false)
				require.NoError(t, err, v.name)
				assert.Equal(t, c.rawMeta, rec.RequestMetadata, v.name)

				_, err = st.JoinRecord(c.target, true)
				require.ErrorIs(t, err, c.wantDecrypt, v.name)
			}
		}
	}

	for _, sample := range shortSamples {
		t.Run("request join, decline, and accept/"+sample.name, func(t *testing.T) {
			fx, outsiderKeys := newNetFixture(t)
			joinerKeys, err := accountdata.NewRandom()
			require.NoError(t, err)

			inv, err := fx.ownerAcl.RecordBuilder().BuildInvite()
			require.NoError(t, err)
			fx.addRec(t, acceptWithNetKey(t, inv.InviteRec))

			joinerAcl, err := BuildAclListWithIdentity(joinerKeys, emptyStorage(t, fx), recordverifier.New(netPub))
			require.NoError(t, err)
			recs, err := fx.ownerAcl.RecordsAfter(t.Context(), fx.ownerAcl.Id())
			require.NoError(t, err)
			require.NoError(t, joinerAcl.AddRawRecords(recs))

			joinRaw, err := joinerAcl.RecordBuilder().BuildRequestJoin(RequestJoinPayload{
				InviteKey: inv.InviteKey,
				Metadata:  mockMetadata,
			})
			require.NoError(t, err)
			content := singleContent(t, joinRaw)
			content.GetRequestJoin().Metadata = sample.data
			badJoinRaw, _ := signTestAclRecord(t, joinerKeys, fx.ownerAcl.AclState().LastRecordId(), content)
			badJoin := acceptWithNetKey(t, badJoinRaw)

			// Ingest under accepted-log and network verifiers for owner and writer.
			ownerAccepted, err := BuildAclListWithIdentity(fx.ownerKeys, fx.ownerAcl.storage, recordverifier.NewValidateAcceptedLog())
			require.NoError(t, err)
			require.NoError(t, ownerAccepted.AddRawRecord(badJoin))

			writerNet, err := BuildAclListWithIdentity(fx.accountKeys, fx.accountAcl.storage, recordverifier.New(netPub))
			require.NoError(t, err)
			require.NoError(t, writerNet.AddRawRecord(badJoin))

			joinerPub := joinerKeys.SignKey.GetPublic()
			rebuildAndCheck(t, decryptCheck{storage: fx.ownerAcl.storage, keys: fx.ownerKeys, target: joinerPub, rawMeta: sample.data, pending: true, wantDecrypt: crypto.ErrX25519DecryptionFailed})
			rebuildAndCheck(t, decryptCheck{storage: fx.accountAcl.storage, keys: fx.accountKeys, target: joinerPub, rawMeta: sample.data, pending: true, wantDecrypt: crypto.ErrX25519DecryptionFailed})
			// Viewer without MetadataPrivKey gets ErrFailedToDecrypt.
			rebuildAndCheck(t, decryptCheck{storage: fx.ownerAcl.storage, keys: outsiderKeys, target: joinerPub, rawMeta: sample.data, pending: true, wantDecrypt: ErrFailedToDecrypt})

			// After decline, GetMetadata reads the retained entry and returns ErrX25519DecryptionFailed on decrypt.
			declineRaw, err := ownerAccepted.RecordBuilder().BuildRequestDecline(badJoin.Id)
			require.NoError(t, err)
			declineRec := acceptWithNetKey(t, declineRaw)
			require.NoError(t, ownerAccepted.AddRawRecord(declineRec))
			require.NoError(t, writerNet.AddRawRecord(declineRec))

			rebuildAndCheck(t, decryptCheck{storage: fx.ownerAcl.storage, keys: fx.ownerKeys, target: joinerPub, rawMeta: sample.data, pending: false, wantDecrypt: crypto.ErrX25519DecryptionFailed})
			rebuildAndCheck(t, decryptCheck{storage: fx.accountAcl.storage, keys: fx.accountKeys, target: joinerPub, rawMeta: sample.data, pending: false, wantDecrypt: crypto.ErrX25519DecryptionFailed})
			rebuildAndCheck(t, decryptCheck{storage: fx.ownerAcl.storage, keys: outsiderKeys, target: joinerPub, rawMeta: sample.data, pending: false, wantDecrypt: ErrFailedToDecrypt})

			// A second join request with short metadata accepted into active membership keeps the same behavior.
			joiner2Keys, err := accountdata.NewRandom()
			require.NoError(t, err)
			joiner2Acl, err := BuildAclListWithIdentity(joiner2Keys, emptyStorage(t, fx), recordverifier.New(netPub))
			require.NoError(t, err)
			recs, err = ownerAccepted.RecordsAfter(t.Context(), ownerAccepted.Id())
			require.NoError(t, err)
			require.NoError(t, joiner2Acl.AddRawRecords(recs))

			join2Raw, err := joiner2Acl.RecordBuilder().BuildRequestJoin(RequestJoinPayload{
				InviteKey: inv.InviteKey,
				Metadata:  mockMetadata,
			})
			require.NoError(t, err)
			content2 := singleContent(t, join2Raw)
			content2.GetRequestJoin().Metadata = sample.data
			badJoin2Raw, _ := signTestAclRecord(t, joiner2Keys, ownerAccepted.AclState().LastRecordId(), content2)
			badJoin2 := acceptWithNetKey(t, badJoin2Raw)
			require.NoError(t, ownerAccepted.AddRawRecord(badJoin2))
			require.NoError(t, writerNet.AddRawRecord(badJoin2))

			accept2Raw, err := ownerAccepted.RecordBuilder().BuildRequestAccept(RequestAcceptPayload{
				RequestRecordId: badJoin2.Id,
				Permissions:     AclPermissionsReader,
			})
			require.NoError(t, err)
			accept2Rec := acceptWithNetKey(t, accept2Raw)
			require.NoError(t, ownerAccepted.AddRawRecord(accept2Rec))
			require.NoError(t, writerNet.AddRawRecord(accept2Rec))

			joiner2Pub := joiner2Keys.SignKey.GetPublic()
			rebuildAndCheck(t, decryptCheck{storage: fx.ownerAcl.storage, keys: fx.ownerKeys, target: joiner2Pub, rawMeta: sample.data, pending: false, wantDecrypt: crypto.ErrX25519DecryptionFailed})
			rebuildAndCheck(t, decryptCheck{storage: fx.accountAcl.storage, keys: fx.accountKeys, target: joiner2Pub, rawMeta: sample.data, pending: false, wantDecrypt: crypto.ErrX25519DecryptionFailed})
		})

		t.Run("invite join/"+sample.name, func(t *testing.T) {
			fx, _ := newNetFixture(t)
			joinerKeys, err := accountdata.NewRandom()
			require.NoError(t, err)

			inv, err := fx.ownerAcl.RecordBuilder().BuildInviteAnyone(AclPermissionsWriter)
			require.NoError(t, err)
			fx.addRec(t, acceptWithNetKey(t, inv.InviteRec))

			joinerAcl, err := BuildAclListWithIdentity(joinerKeys, emptyStorage(t, fx), recordverifier.New(netPub))
			require.NoError(t, err)
			recs, err := fx.ownerAcl.RecordsAfter(t.Context(), fx.ownerAcl.Id())
			require.NoError(t, err)
			require.NoError(t, joinerAcl.AddRawRecords(recs))

			joinRaw, err := joinerAcl.RecordBuilder().BuildInviteJoinWithoutApprove(InviteJoinPayload{
				InviteKey:   inv.InviteKey,
				Permissions: AclPermissionsWriter,
				Metadata:    mockMetadata,
			})
			require.NoError(t, err)
			content := singleContent(t, joinRaw)
			content.GetInviteJoin().Metadata = sample.data
			badJoinRaw, _ := signTestAclRecord(t, joinerKeys, fx.ownerAcl.AclState().LastRecordId(), content)
			badJoin := acceptWithNetKey(t, badJoinRaw)

			ownerAccepted, err := BuildAclListWithIdentity(fx.ownerKeys, fx.ownerAcl.storage, recordverifier.NewValidateAcceptedLog())
			require.NoError(t, err)
			require.NoError(t, ownerAccepted.AddRawRecord(badJoin))

			writerNet, err := BuildAclListWithIdentity(fx.accountKeys, fx.accountAcl.storage, recordverifier.New(netPub))
			require.NoError(t, err)
			require.NoError(t, writerNet.AddRawRecord(badJoin))

			joinerPub := joinerKeys.SignKey.GetPublic()
			rebuildAndCheck(t, decryptCheck{storage: fx.ownerAcl.storage, keys: fx.ownerKeys, target: joinerPub, rawMeta: sample.data, pending: false, wantDecrypt: crypto.ErrX25519DecryptionFailed})
			rebuildAndCheck(t, decryptCheck{storage: fx.accountAcl.storage, keys: fx.accountKeys, target: joinerPub, rawMeta: sample.data, pending: false, wantDecrypt: crypto.ErrX25519DecryptionFailed})
		})

		t.Run("accounts add/"+sample.name, func(t *testing.T) {
			fx, _ := newNetFixture(t)
			addedKeys, err := accountdata.NewRandom()
			require.NoError(t, err)

			addRaw, err := fx.ownerAcl.RecordBuilder().BuildAccountsAdd(AccountsAddPayload{
				Additions: []AccountAdd{{
					Identity:    addedKeys.SignKey.GetPublic(),
					Permissions: AclPermissionsWriter,
					Metadata:    mockMetadata,
				}},
			})
			require.NoError(t, err)
			content := singleContent(t, addRaw)
			content.GetAccountsAdd().Additions[0].Metadata = sample.data
			badAddRaw, _ := signTestAclRecord(t, fx.ownerKeys, fx.ownerAcl.AclState().LastRecordId(), content)
			badAdd := acceptWithNetKey(t, badAddRaw)

			ownerAccepted, err := BuildAclListWithIdentity(fx.ownerKeys, fx.ownerAcl.storage, recordverifier.NewValidateAcceptedLog())
			require.NoError(t, err)
			require.NoError(t, ownerAccepted.AddRawRecord(badAdd))

			writerNet, err := BuildAclListWithIdentity(fx.accountKeys, fx.accountAcl.storage, recordverifier.New(netPub))
			require.NoError(t, err)
			require.NoError(t, writerNet.AddRawRecord(badAdd))

			addedPub := addedKeys.SignKey.GetPublic()
			rebuildAndCheck(t, decryptCheck{storage: fx.ownerAcl.storage, keys: fx.ownerKeys, target: addedPub, rawMeta: sample.data, pending: false, wantDecrypt: crypto.ErrX25519DecryptionFailed})
			rebuildAndCheck(t, decryptCheck{storage: fx.accountAcl.storage, keys: fx.accountKeys, target: addedPub, rawMeta: sample.data, pending: false, wantDecrypt: crypto.ErrX25519DecryptionFailed})
		})
	}

	t.Run("oversized metadata in accepted log replays and decrypts", func(t *testing.T) {
		fx, _ := newNetFixture(t)
		addedKeys, err := accountdata.NewRandom()
		require.NoError(t, err)

		mkPub, err := fx.ownerAcl.AclState().CurrentMetadataKey()
		require.NoError(t, err)
		largePlain := bytes.Repeat([]byte{'L'}, 1000)
		largeEnc, err := mkPub.Encrypt(largePlain)
		require.NoError(t, err)
		require.Greater(t, len(largeEnc), MaxMetadataLen)

		addRaw, err := fx.ownerAcl.RecordBuilder().BuildAccountsAdd(AccountsAddPayload{
			Additions: []AccountAdd{{
				Identity:    addedKeys.SignKey.GetPublic(),
				Permissions: AclPermissionsWriter,
				Metadata:    mockMetadata,
			}},
		})
		require.NoError(t, err)
		content := singleContent(t, addRaw)
		content.GetAccountsAdd().Additions[0].Metadata = largeEnc
		oversizedRaw, _ := signTestAclRecord(t, fx.ownerKeys, fx.ownerAcl.AclState().LastRecordId(), content)
		oversizedAdd := acceptWithNetKey(t, oversizedRaw)

		ownerAccepted, err := BuildAclListWithIdentity(fx.ownerKeys, fx.ownerAcl.storage, recordverifier.NewValidateAcceptedLog())
		require.NoError(t, err)
		require.NoError(t, ownerAccepted.AddRawRecord(oversizedAdd))

		writerNet, err := BuildAclListWithIdentity(fx.accountKeys, fx.accountAcl.storage, recordverifier.New(netPub))
		require.NoError(t, err)
		require.NoError(t, writerNet.AddRawRecord(oversizedAdd))

		addedPub := addedKeys.SignKey.GetPublic()
		rebuildAndCheck(t, decryptCheck{storage: fx.ownerAcl.storage, keys: fx.ownerKeys, target: addedPub, rawMeta: largeEnc, wantPlainRaw: largePlain})
		rebuildAndCheck(t, decryptCheck{storage: fx.accountAcl.storage, keys: fx.accountKeys, target: addedPub, rawMeta: largeEnc, wantPlainRaw: largePlain})
	})

	t.Run("short encrypted read key in accepted log", func(t *testing.T) {
		t.Run("invite anyone replays, rebuilds, and decrypts with error", func(t *testing.T) {
			fx, _ := newNetFixture(t)
			inv, err := fx.ownerAcl.RecordBuilder().BuildInviteAnyone(AclPermissionsWriter)
			require.NoError(t, err)
			content := singleContent(t, inv.InviteRec)
			content.GetInvite().EncryptedReadKey = []byte("12345")
			badInvRaw, _ := signTestAclRecord(t, fx.ownerKeys, fx.ownerAcl.AclState().LastRecordId(), content)
			badInvite := acceptWithNetKey(t, badInvRaw)

			ownerAccepted, err := BuildAclListWithIdentity(fx.ownerKeys, fx.ownerAcl.storage, recordverifier.NewValidateAcceptedLog())
			require.NoError(t, err)
			require.NoError(t, ownerAccepted.AddRawRecord(badInvite))

			rebuilt, err := BuildAclListWithIdentity(fx.ownerKeys, fx.ownerAcl.storage, recordverifier.NewValidateFull())
			require.NoError(t, err)
			_, err = rebuilt.AclState().decryptReadKeyFromInviteWithoutApprove(inv.InviteKey)
			require.ErrorIs(t, err, ErrFailedToDecrypt)
		})

		t.Run("accounts add replays for other member and returns ErrFailedToDecrypt for self", func(t *testing.T) {
			fx, _ := newNetFixture(t)
			targetKeys, err := accountdata.NewRandom()
			require.NoError(t, err)

			addRaw, err := fx.ownerAcl.RecordBuilder().BuildAccountsAdd(AccountsAddPayload{
				Additions: []AccountAdd{{
					Identity:    targetKeys.SignKey.GetPublic(),
					Permissions: AclPermissionsWriter,
					Metadata:    mockMetadata,
				}},
			})
			require.NoError(t, err)
			content := singleContent(t, addRaw)
			content.GetAccountsAdd().Additions[0].EncryptedReadKey = []byte("12345")
			badAddRaw, _ := signTestAclRecord(t, fx.ownerKeys, fx.ownerAcl.AclState().LastRecordId(), content)
			badAdd := acceptWithNetKey(t, badAddRaw)

			ownerAccepted, err := BuildAclListWithIdentity(fx.ownerKeys, fx.ownerAcl.storage, recordverifier.NewValidateAcceptedLog())
			require.NoError(t, err)
			require.NoError(t, ownerAccepted.AddRawRecord(badAdd))

			_, err = BuildAclListWithIdentity(fx.ownerKeys, fx.ownerAcl.storage, recordverifier.NewValidateFull())
			require.NoError(t, err)

			_, err = BuildAclListWithIdentity(targetKeys, fx.ownerAcl.storage, recordverifier.New(netPub))
			require.ErrorIs(t, err, ErrFailedToDecrypt)
		})

		t.Run("request accept replays for other member and returns ErrFailedToDecrypt for self", func(t *testing.T) {
			fx, _ := newNetFixture(t)
			joinerKeys, err := accountdata.NewRandom()
			require.NoError(t, err)

			inv, err := fx.ownerAcl.RecordBuilder().BuildInvite()
			require.NoError(t, err)
			fx.addRec(t, acceptWithNetKey(t, inv.InviteRec))

			joinerAcl, err := BuildAclListWithIdentity(joinerKeys, emptyStorage(t, fx), recordverifier.New(netPub))
			require.NoError(t, err)
			recs, err := fx.ownerAcl.RecordsAfter(t.Context(), fx.ownerAcl.Id())
			require.NoError(t, err)
			require.NoError(t, joinerAcl.AddRawRecords(recs))

			joinRaw, err := joinerAcl.RecordBuilder().BuildRequestJoin(RequestJoinPayload{
				InviteKey: inv.InviteKey,
				Metadata:  mockMetadata,
			})
			require.NoError(t, err)
			joinRec := acceptWithNetKey(t, joinRaw)
			fx.addRec(t, joinRec)

			acceptRaw, err := fx.ownerAcl.RecordBuilder().BuildRequestAccept(RequestAcceptPayload{
				RequestRecordId: joinRec.Id,
				Permissions:     AclPermissionsWriter,
			})
			require.NoError(t, err)
			content := singleContent(t, acceptRaw)
			content.GetRequestAccept().EncryptedReadKey = []byte("12345")
			badAcceptRaw, _ := signTestAclRecord(t, fx.ownerKeys, fx.ownerAcl.AclState().LastRecordId(), content)
			badAccept := acceptWithNetKey(t, badAcceptRaw)

			ownerAccepted, err := BuildAclListWithIdentity(fx.ownerKeys, fx.ownerAcl.storage, recordverifier.NewValidateAcceptedLog())
			require.NoError(t, err)
			require.NoError(t, ownerAccepted.AddRawRecord(badAccept))

			_, err = BuildAclListWithIdentity(fx.ownerKeys, fx.ownerAcl.storage, recordverifier.NewValidateFull())
			require.NoError(t, err)

			_, err = BuildAclListWithIdentity(joinerKeys, fx.ownerAcl.storage, recordverifier.New(netPub))
			require.ErrorIs(t, err, ErrFailedToDecrypt)
		})

		t.Run("invite join replays for other member and returns ErrFailedToDecrypt for self", func(t *testing.T) {
			fx, _ := newNetFixture(t)
			joinerKeys, err := accountdata.NewRandom()
			require.NoError(t, err)

			inv, err := fx.ownerAcl.RecordBuilder().BuildInviteAnyone(AclPermissionsWriter)
			require.NoError(t, err)
			fx.addRec(t, acceptWithNetKey(t, inv.InviteRec))

			joinerAcl, err := BuildAclListWithIdentity(joinerKeys, emptyStorage(t, fx), recordverifier.New(netPub))
			require.NoError(t, err)
			recs, err := fx.ownerAcl.RecordsAfter(t.Context(), fx.ownerAcl.Id())
			require.NoError(t, err)
			require.NoError(t, joinerAcl.AddRawRecords(recs))

			joinRaw, err := joinerAcl.RecordBuilder().BuildInviteJoinWithoutApprove(InviteJoinPayload{
				InviteKey:   inv.InviteKey,
				Permissions: AclPermissionsWriter,
				Metadata:    mockMetadata,
			})
			require.NoError(t, err)
			content := singleContent(t, joinRaw)
			content.GetInviteJoin().EncryptedReadKey = []byte("12345")
			badJoinRaw, _ := signTestAclRecord(t, joinerKeys, fx.ownerAcl.AclState().LastRecordId(), content)
			badJoin := acceptWithNetKey(t, badJoinRaw)

			ownerAccepted, err := BuildAclListWithIdentity(fx.ownerKeys, fx.ownerAcl.storage, recordverifier.NewValidateAcceptedLog())
			require.NoError(t, err)
			require.NoError(t, ownerAccepted.AddRawRecord(badJoin))

			_, err = BuildAclListWithIdentity(fx.ownerKeys, fx.ownerAcl.storage, recordverifier.NewValidateFull())
			require.NoError(t, err)

			_, err = BuildAclListWithIdentity(joinerKeys, fx.ownerAcl.storage, recordverifier.New(netPub))
			require.ErrorIs(t, err, ErrFailedToDecrypt)
		})

		t.Run("read key change replays for other member and returns ErrFailedToDecrypt for affected member", func(t *testing.T) {
			fx, _ := newNetFixture(t)
			inv, err := fx.ownerAcl.RecordBuilder().BuildInviteAnyone(AclPermissionsReader)
			require.NoError(t, err)
			fx.addRec(t, acceptWithNetKey(t, inv.InviteRec))

			mdKey, _, err := crypto.GenerateRandomEd25519KeyPair()
			require.NoError(t, err)
			rkRaw, err := fx.ownerAcl.RecordBuilder().BuildReadKeyChange(ReadKeyChangePayload{
				MetadataKey: mdKey,
				ReadKey:     crypto.NewAES(),
			})
			require.NoError(t, err)
			content := singleContent(t, rkRaw)
			rkc := content.GetReadKeyChange()
			for _, ak := range rkc.AccountKeys {
				pk, err := crypto.UnmarshalEd25519PublicKeyProto(ak.Identity)
				require.NoError(t, err)
				if pk.Equals(fx.accountKeys.SignKey.GetPublic()) {
					ak.EncryptedReadKey = []byte("12345")
				}
			}
			rkc.InviteKeys[0].EncryptedReadKey = []byte("12345")
			badRkRaw, _ := signTestAclRecord(t, fx.ownerKeys, fx.ownerAcl.AclState().LastRecordId(), content)
			badRk := acceptWithNetKey(t, badRkRaw)

			ownerAccepted, err := BuildAclListWithIdentity(fx.ownerKeys, fx.ownerAcl.storage, recordverifier.NewValidateAcceptedLog())
			require.NoError(t, err)
			require.NoError(t, ownerAccepted.AddRawRecord(badRk))

			rebuiltOwner, err := BuildAclListWithIdentity(fx.ownerKeys, fx.ownerAcl.storage, recordverifier.NewValidateFull())
			require.NoError(t, err)
			_, err = rebuiltOwner.AclState().decryptReadKeyFromInviteWithoutApprove(inv.InviteKey)
			require.ErrorIs(t, err, ErrFailedToDecrypt)

			// Network verifier exercises keepidentity partial decode for the affected member.
			_, err = BuildAclListWithIdentity(fx.accountKeys, fx.ownerAcl.storage, recordverifier.New(netPub))
			require.ErrorIs(t, err, ErrFailedToDecrypt)
		})
	})
}
