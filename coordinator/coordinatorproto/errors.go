package coordinatorproto

import (
	"errors"

	"github.com/anyproto/any-sync/net/rpc/rpcerr"
)

var (
	errGroup = rpcerr.ErrGroup(ErrorCodes_ErrorOffset)

	ErrUnexpected                     = errGroup.Register(errors.New("unexpected error"), uint64(ErrorCodes_Unexpected))
	ErrSpaceIsCreated                 = errGroup.Register(errors.New("space is missing"), uint64(ErrorCodes_SpaceCreated))
	ErrSpaceIsDeleted                 = errGroup.Register(errors.New("space is deleted"), uint64(ErrorCodes_SpaceDeleted))
	ErrSpaceDeletionPending           = errGroup.Register(errors.New("space is set out for deletion"), uint64(ErrorCodes_SpaceDeletionPending))
	ErrSpaceNotExists                 = errGroup.Register(errors.New("space not exists"), uint64(ErrorCodes_SpaceNotExists))
	ErrSpaceLimitReached              = errGroup.Register(errors.New("space limit reached"), uint64(ErrorCodes_SpaceLimitReached))
	ErrAccountIsDeleted               = errGroup.Register(errors.New("account is deleted"), uint64(ErrorCodes_AccountDeleted))
	ErrForbidden                      = errGroup.Register(errors.New("forbidden"), uint64(ErrorCodes_Forbidden))
	ErrAclHeadIsMissing               = errGroup.Register(errors.New("acl head is missing"), uint64(ErrorCodes_AclHeadIsMissing))
	ErrAclNonEmpty                    = errGroup.Register(errors.New("acl is not empty"), uint64(ErrorCodes_AclNonEmpty))
	ErrSpaceNotShareable              = errGroup.Register(errors.New("space not shareable"), uint64(ErrorCodes_SpaceNotShareable))
	ErrInboxMessageVerifyFailed       = errGroup.Register(errors.New("inbox message verification failed"), uint64(ErrorCodes_InboxMessageVerifyFailed))
	ErrSubscribePeerAlreadySubscribed = errGroup.Register(errors.New("peer already subscribed"), uint64(ErrorCodes_SubscribePeerAlreadySubscribed))
	ErrInviteStillActive              = errGroup.Register(errors.New("invite is still active"), uint64(ErrorCodes_InviteStillActive))
	ErrParentSpaceNotAvailable        = errGroup.Register(errors.New("parent space is not available"), uint64(ErrorCodes_ParentSpaceNotAvailable))
	ErrParentSpaceInvalid             = errGroup.Register(errors.New("parent space is invalid"), uint64(ErrorCodes_ParentSpaceInvalid))
	ErrParentPermissionDenied         = errGroup.Register(errors.New("parent space permission denied"), uint64(ErrorCodes_ParentPermissionDenied))
	ErrChildSpacesLimitReached        = errGroup.Register(errors.New("child spaces limit reached"), uint64(ErrorCodes_ChildSpacesLimitReached))
	ErrNotParentMember                = errGroup.Register(errors.New("not a member of the parent space"), uint64(ErrorCodes_NotParentMember))
	ErrSpaceHasChildren               = errGroup.Register(errors.New("space has child spaces"), uint64(ErrorCodes_SpaceHasChildren))
	ErrGuestRoleNotAllowed            = errGroup.Register(errors.New("the space has no guest role"), uint64(ErrorCodes_GuestRoleNotAllowed))
	ErrParentSpaceDeleted             = errGroup.Register(errors.New("parent space is deleted"), uint64(ErrorCodes_ParentSpaceDeleted))
)
