package api

import (
	"context"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	apipb "github.com/usememos/memos/proto/gen/api"
	"github.com/usememos/memos/store"
)

// maxBatchArchiveUserNotifications bounds the explicit-name target of a batch
// archive request. The all-unread mode has no fixed cap because every
// notification is already held by one user.
const maxBatchArchiveUserNotifications = 500

// BatchArchiveUserNotifications archives a set of the caller's notifications
// atomically. In explicit-name mode every name must resolve to a notification
// the caller owns and can still access; a single invalid name fails the whole
// request. In all-unread mode every unread notification the caller can
// currently access is archived, and inaccessible ones are skipped the same way
// ListUserNotifications omits them.
func (s *APIService) BatchArchiveUserNotifications(ctx context.Context, request *apipb.BatchArchiveUserNotificationsRequest) (*apipb.BatchArchiveUserNotificationsResponse, error) {
	user, err := s.resolveUserFromName(ctx, request.Parent)
	if err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "invalid user name: %v", err)
	}

	currentUser, err := s.fetchCurrentUser(ctx)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "failed to get current user: %v", err)
	}
	if currentUser == nil {
		return nil, status.Errorf(codes.Unauthenticated, "user not authenticated")
	}
	if currentUser.ID != user.ID {
		return nil, status.Errorf(codes.PermissionDenied, "permission denied")
	}

	target := request.GetTarget()
	if target == nil {
		return nil, status.Errorf(codes.InvalidArgument, "a target is required: set names or all_unread")
	}

	var inboxIDs []int32
	switch t := target.(type) {
	case *apipb.BatchArchiveUserNotificationsRequest_Names:
		inboxIDs, err = s.resolveBatchArchiveNotificationIDs(ctx, currentUser, t.Names.GetNames())
	case *apipb.BatchArchiveUserNotificationsRequest_AllUnread:
		inboxIDs, err = s.resolveAccessibleUnreadNotificationIDs(ctx, currentUser)
	default:
		return nil, status.Errorf(codes.InvalidArgument, "unsupported archive target")
	}
	if err != nil {
		return nil, err
	}

	if len(inboxIDs) == 0 {
		return &apipb.BatchArchiveUserNotificationsResponse{ArchivedCount: 0}, nil
	}

	archivedCount, err := s.Store.ArchiveInboxes(ctx, &store.ArchiveInboxes{
		ReceiverID: currentUser.ID,
		IDs:        inboxIDs,
	})
	if err != nil {
		return nil, status.Errorf(codes.Internal, "failed to archive notifications: %v", err)
	}
	return &apipb.BatchArchiveUserNotificationsResponse{ArchivedCount: archivedCount}, nil
}

// resolveBatchArchiveNotificationIDs validates an explicit-name target. Every
// name must belong to the caller, exist, and stay accessible. Already archived
// notifications are accepted so resubmission stays idempotent.
func (s *APIService) resolveBatchArchiveNotificationIDs(ctx context.Context, currentUser *store.User, names []string) ([]int32, error) {
	if len(names) == 0 {
		return nil, status.Errorf(codes.InvalidArgument, "notification names are required")
	}
	if len(names) > maxBatchArchiveUserNotifications {
		return nil, status.Errorf(codes.InvalidArgument, "too many notification names; max %d", maxBatchArchiveUserNotifications)
	}

	inboxByID := make(map[int32]*store.Inbox, len(names))
	idsInOrder := make([]int32, 0, len(names))
	for _, name := range names {
		owner, notificationID, err := s.resolveUserAndNotificationIDFromName(ctx, name)
		if err != nil {
			return nil, status.Errorf(codes.InvalidArgument, "invalid notification name: %v", err)
		}
		if owner.ID != currentUser.ID {
			return nil, status.Errorf(codes.PermissionDenied, "permission denied")
		}
		if _, exists := inboxByID[notificationID]; exists {
			continue
		}
		inboxes, err := s.Store.ListInboxes(ctx, &store.FindInbox{ID: &notificationID})
		if err != nil {
			return nil, status.Errorf(codes.Internal, "failed to get notification: %v", err)
		}
		if len(inboxes) == 0 {
			return nil, status.Errorf(codes.NotFound, "notification not found")
		}
		inbox := inboxes[0]
		if inbox.ReceiverID != currentUser.ID {
			return nil, status.Errorf(codes.NotFound, "notification not found")
		}
		inboxByID[notificationID] = inbox
		idsInOrder = append(idsInOrder, notificationID)
	}

	memosByID, err := s.listMemosByID(ctx, collectInboxMemoIDs(mapInboxValues(inboxByID)))
	if err != nil {
		return nil, status.Errorf(codes.Internal, "failed to list notification memos: %v", err)
	}
	spaceContext, err := s.loadSpaceInvitationNotificationContext(ctx, currentUser, mapInboxValues(inboxByID))
	if err != nil {
		return nil, status.Errorf(codes.Internal, "failed to list notification spaces: %v", err)
	}
	for _, id := range idsInOrder {
		accessible, err := s.canAccessNotification(ctx, currentUser, inboxByID[id], memosByID, spaceContext)
		if err != nil {
			return nil, status.Errorf(codes.Internal, "failed to authorize notification: %v", err)
		}
		if !accessible {
			return nil, status.Errorf(codes.NotFound, "notification not found")
		}
	}
	return idsInOrder, nil
}

// resolveAccessibleUnreadNotificationIDs returns the IDs of every unread
// notification the caller can currently access. Inaccessible notifications are
// skipped, matching the visibility rules of ListUserNotifications.
func (s *APIService) resolveAccessibleUnreadNotificationIDs(ctx context.Context, currentUser *store.User) ([]int32, error) {
	unread := store.UNREAD
	inboxes, err := s.Store.ListInboxes(ctx, &store.FindInbox{
		ReceiverID: &currentUser.ID,
		Status:     &unread,
	})
	if err != nil {
		return nil, status.Errorf(codes.Internal, "failed to list notifications: %v", err)
	}
	if len(inboxes) == 0 {
		return nil, nil
	}

	memosByID, err := s.listMemosByID(ctx, collectInboxMemoIDs(inboxes))
	if err != nil {
		return nil, status.Errorf(codes.Internal, "failed to list notification memos: %v", err)
	}
	spaceContext, err := s.loadSpaceInvitationNotificationContext(ctx, currentUser, inboxes)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "failed to list notification spaces: %v", err)
	}

	ids := make([]int32, 0, len(inboxes))
	for _, inbox := range inboxes {
		accessible, err := s.canAccessNotification(ctx, currentUser, inbox, memosByID, spaceContext)
		if err != nil {
			return nil, status.Errorf(codes.Internal, "failed to authorize notification: %v", err)
		}
		if accessible {
			ids = append(ids, inbox.ID)
		}
	}
	return ids, nil
}

func mapInboxValues(inboxByID map[int32]*store.Inbox) []*store.Inbox {
	inboxes := make([]*store.Inbox, 0, len(inboxByID))
	for _, inbox := range inboxByID {
		inboxes = append(inboxes, inbox)
	}
	return inboxes
}
