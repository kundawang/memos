package test

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/fieldmaskpb"

	apipb "github.com/usememos/memos/proto/gen/api"
	"github.com/usememos/memos/store"
)

// createCommentNotification creates one public memo owned by owner and one
// public comment by commenter, producing a single owner notification.
func createCommentNotification(ctx context.Context, t *testing.T, ts *TestService, owner, commenter *store.User, label string) *apipb.Memo {
	t.Helper()
	memo, err := ts.Service.CreateMemo(ts.CreateUserContext(ctx, owner.ID), &apipb.CreateMemoRequest{
		Memo: &apipb.Memo{Content: "Base memo " + label, Visibility: apipb.Visibility_PUBLIC},
	})
	require.NoError(t, err)
	parent := memo.Name
	_, err = ts.Service.CreateMemo(ts.CreateUserContext(ctx, commenter.ID), &apipb.CreateMemoRequest{
		Memo: &apipb.Memo{
			Parent:     &parent,
			Content:    "Comment " + label,
			Visibility: apipb.Visibility_PUBLIC,
		},
	})
	require.NoError(t, err)
	return memo
}

func listNotificationNames(ctx context.Context, t *testing.T, ts *TestService, user *store.User) []*apipb.UserNotification {
	t.Helper()
	resp, err := ts.Service.ListUserNotifications(ctx, &apipb.ListUserNotificationsRequest{
		Parent: fmt.Sprintf("users/%s", user.Username),
	})
	require.NoError(t, err)
	return resp.Notifications
}

func TestBatchArchiveUserNotificationsExplicitNames(t *testing.T) {
	ctx := context.Background()
	ts := NewTestService(t)
	defer ts.Cleanup()

	owner, err := ts.CreateRegularUser(ctx, "batch-archive-owner")
	require.NoError(t, err)
	ownerCtx := ts.CreateUserContext(ctx, owner.ID)
	commenter, err := ts.CreateRegularUser(ctx, "batch-archive-commenter")
	require.NoError(t, err)

	// Mixed read/unread state: four notifications, the second pre-archived.
	for _, label := range []string{"one", "two", "three", "four"} {
		createCommentNotification(ctx, t, ts, owner, commenter, label)
	}
	initial := listNotificationNames(ownerCtx, t, ts, owner)
	require.Len(t, initial, 4)
	preArchived := initial[1]
	_, err = ts.Service.UpdateUserNotification(ownerCtx, &apipb.UpdateUserNotificationRequest{
		Notification: &apipb.UserNotification{Name: preArchived.Name, Status: apipb.UserNotification_ARCHIVED},
		UpdateMask:   &fieldmaskpb.FieldMask{Paths: []string{"status"}},
	})
	require.NoError(t, err)

	// Explicit set covering three unread plus one already archived.
	names := []string{initial[0].Name, preArchived.Name, initial[2].Name, initial[3].Name}
	resp, err := ts.Service.BatchArchiveUserNotifications(ownerCtx, &apipb.BatchArchiveUserNotificationsRequest{
		Parent: fmt.Sprintf("users/%s", owner.Username),
		Target: &apipb.BatchArchiveUserNotificationsRequest_Names{
			Names: &apipb.BatchArchiveUserNotificationsNames{Names: names},
		},
	})
	require.NoError(t, err)
	// Only the three UNREAD rows actually changed.
	require.Equal(t, int32(3), resp.ArchivedCount)

	after := listNotificationNames(ownerCtx, t, ts, owner)
	require.Len(t, after, 4)
	for _, notification := range after {
		require.Equal(t, apipb.UserNotification_ARCHIVED, notification.Status)
	}

	// Idempotent: resubmitting the same set changes nothing and reports zero.
	retry, err := ts.Service.BatchArchiveUserNotifications(ownerCtx, &apipb.BatchArchiveUserNotificationsRequest{
		Parent: fmt.Sprintf("users/%s", owner.Username),
		Target: &apipb.BatchArchiveUserNotificationsRequest_Names{
			Names: &apipb.BatchArchiveUserNotificationsNames{Names: names},
		},
	})
	require.NoError(t, err)
	require.Equal(t, int32(0), retry.ArchivedCount)
}

func TestBatchArchiveUserNotificationsDeduplicatesNames(t *testing.T) {
	ctx := context.Background()
	ts := NewTestService(t)
	defer ts.Cleanup()

	owner, err := ts.CreateRegularUser(ctx, "batch-dedup-owner")
	require.NoError(t, err)
	ownerCtx := ts.CreateUserContext(ctx, owner.ID)
	commenter, err := ts.CreateRegularUser(ctx, "batch-dedup-commenter")
	require.NoError(t, err)
	createCommentNotification(ctx, t, ts, owner, commenter, "only")

	initial := listNotificationNames(ownerCtx, t, ts, owner)
	require.Len(t, initial, 1)

	resp, err := ts.Service.BatchArchiveUserNotifications(ownerCtx, &apipb.BatchArchiveUserNotificationsRequest{
		Parent: fmt.Sprintf("users/%s", owner.Username),
		Target: &apipb.BatchArchiveUserNotificationsRequest_Names{
			Names: &apipb.BatchArchiveUserNotificationsNames{Names: []string{initial[0].Name, initial[0].Name}},
		},
	})
	require.NoError(t, err)
	require.Equal(t, int32(1), resp.ArchivedCount)
}

func TestBatchArchiveUserNotificationsAllUnread(t *testing.T) {
	ctx := context.Background()
	ts := NewTestService(t)
	defer ts.Cleanup()

	owner, err := ts.CreateRegularUser(ctx, "batch-all-owner")
	require.NoError(t, err)
	ownerCtx := ts.CreateUserContext(ctx, owner.ID)
	commenter, err := ts.CreateRegularUser(ctx, "batch-all-commenter")
	require.NoError(t, err)

	for _, label := range []string{"a", "b", "c"} {
		createCommentNotification(ctx, t, ts, owner, commenter, label)
	}
	initial := listNotificationNames(ownerCtx, t, ts, owner)
	require.Len(t, initial, 3)
	// Archive one first, leaving two unread.
	_, err = ts.Service.UpdateUserNotification(ownerCtx, &apipb.UpdateUserNotificationRequest{
		Notification: &apipb.UserNotification{Name: initial[0].Name, Status: apipb.UserNotification_ARCHIVED},
		UpdateMask:   &fieldmaskpb.FieldMask{Paths: []string{"status"}},
	})
	require.NoError(t, err)

	resp, err := ts.Service.BatchArchiveUserNotifications(ownerCtx, &apipb.BatchArchiveUserNotificationsRequest{
		Parent: fmt.Sprintf("users/%s", owner.Username),
		Target: &apipb.BatchArchiveUserNotificationsRequest_AllUnread{AllUnread: true},
	})
	require.NoError(t, err)
	require.Equal(t, int32(2), resp.ArchivedCount)

	after := listNotificationNames(ownerCtx, t, ts, owner)
	require.Len(t, after, 3)
	for _, notification := range after {
		require.Equal(t, apipb.UserNotification_ARCHIVED, notification.Status)
	}

	// No unread left: a second call is a no-op.
	retry, err := ts.Service.BatchArchiveUserNotifications(ownerCtx, &apipb.BatchArchiveUserNotificationsRequest{
		Parent: fmt.Sprintf("users/%s", owner.Username),
		Target: &apipb.BatchArchiveUserNotificationsRequest_AllUnread{AllUnread: true},
	})
	require.NoError(t, err)
	require.Equal(t, int32(0), retry.ArchivedCount)
}

func TestBatchArchiveUserNotificationsRejectsOtherUsersNotifications(t *testing.T) {
	ctx := context.Background()
	ts := NewTestService(t)
	defer ts.Cleanup()

	owner, err := ts.CreateRegularUser(ctx, "batch-owner-a")
	require.NoError(t, err)
	ownerCtx := ts.CreateUserContext(ctx, owner.ID)
	other, err := ts.CreateRegularUser(ctx, "batch-owner-b")
	require.NoError(t, err)
	commenter, err := ts.CreateRegularUser(ctx, "batch-owner-commenter")
	require.NoError(t, err)

	createCommentNotification(ctx, t, ts, owner, commenter, "owner-memo")
	createCommentNotification(ctx, t, ts, other, commenter, "other-memo")

	ownerNotifications := listNotificationNames(ownerCtx, t, ts, owner)
	require.Len(t, ownerNotifications, 1)
	otherCtx := ts.CreateUserContext(ctx, other.ID)
	otherNotifications := listNotificationNames(otherCtx, t, ts, other)
	require.Len(t, otherNotifications, 1)

	// A set mixing an own notification with someone else's must fail atomically.
	resp, err := ts.Service.BatchArchiveUserNotifications(ownerCtx, &apipb.BatchArchiveUserNotificationsRequest{
		Parent: fmt.Sprintf("users/%s", owner.Username),
		Target: &apipb.BatchArchiveUserNotificationsRequest_Names{
			Names: &apipb.BatchArchiveUserNotificationsNames{Names: []string{ownerNotifications[0].Name, otherNotifications[0].Name}},
		},
	})
	require.Error(t, err)
	require.Nil(t, resp)
	require.Contains(t, []codes.Code{codes.NotFound, codes.PermissionDenied}, status.Code(err))

	// Nothing changed for either user.
	ownerAfter := listNotificationNames(ownerCtx, t, ts, owner)
	require.Len(t, ownerAfter, 1)
	require.Equal(t, apipb.UserNotification_UNREAD, ownerAfter[0].Status)
	otherAfter := listNotificationNames(otherCtx, t, ts, other)
	require.Len(t, otherAfter, 1)
	require.Equal(t, apipb.UserNotification_UNREAD, otherAfter[0].Status)

	// A name under another user's parent is rejected outright.
	foreignName := fmt.Sprintf("users/%s/notifications/%s", other.Username, lastNotificationID(otherNotifications[0].Name))
	_, err = ts.Service.BatchArchiveUserNotifications(ownerCtx, &apipb.BatchArchiveUserNotificationsRequest{
		Parent: fmt.Sprintf("users/%s", owner.Username),
		Target: &apipb.BatchArchiveUserNotificationsRequest_Names{
			Names: &apipb.BatchArchiveUserNotificationsNames{Names: []string{foreignName}},
		},
	})
	require.Equal(t, codes.PermissionDenied, status.Code(err))
}

func TestBatchArchiveUserNotificationsRejectsMissingNotification(t *testing.T) {
	ctx := context.Background()
	ts := NewTestService(t)
	defer ts.Cleanup()

	owner, err := ts.CreateRegularUser(ctx, "batch-missing-owner")
	require.NoError(t, err)
	ownerCtx := ts.CreateUserContext(ctx, owner.ID)
	commenter, err := ts.CreateRegularUser(ctx, "batch-missing-commenter")
	require.NoError(t, err)
	createCommentNotification(ctx, t, ts, owner, commenter, "present")

	initial := listNotificationNames(ownerCtx, t, ts, owner)
	require.Len(t, initial, 1)
	missingName := fmt.Sprintf("users/%s/notifications/99999999", owner.Username)

	resp, err := ts.Service.BatchArchiveUserNotifications(ownerCtx, &apipb.BatchArchiveUserNotificationsRequest{
		Parent: fmt.Sprintf("users/%s", owner.Username),
		Target: &apipb.BatchArchiveUserNotificationsRequest_Names{
			Names: &apipb.BatchArchiveUserNotificationsNames{Names: []string{initial[0].Name, missingName}},
		},
	})
	require.Equal(t, codes.NotFound, status.Code(err))
	require.Nil(t, resp)

	// The valid notification in the same request must stay unread.
	after := listNotificationNames(ownerCtx, t, ts, owner)
	require.Len(t, after, 1)
	require.Equal(t, apipb.UserNotification_UNREAD, after[0].Status)
}

func TestBatchArchiveUserNotificationsRejectsInaccessibleSubject(t *testing.T) {
	ctx := context.Background()
	ts := NewTestService(t)
	defer ts.Cleanup()

	owner, err := ts.CreateRegularUser(ctx, "batch-inaccessible-owner")
	require.NoError(t, err)
	ownerCtx := ts.CreateUserContext(ctx, owner.ID)
	commenter, err := ts.CreateRegularUser(ctx, "batch-inaccessible-commenter")
	require.NoError(t, err)

	memo := createCommentNotification(ctx, t, ts, owner, commenter, "doomed")
	initial := listNotificationNames(ownerCtx, t, ts, owner)
	require.Len(t, initial, 1)

	// Removing the subject memo makes the notification no longer accessible.
	_, err = ts.Service.DeleteMemo(ownerCtx, &apipb.DeleteMemoRequest{Name: memo.Name})
	require.NoError(t, err)
	require.Empty(t, listNotificationNames(ownerCtx, t, ts, owner))

	// The inbox row still exists; explicit mode must fail instead of archiving it.
	inboxes, err := ts.Store.ListInboxes(ctx, &store.FindInbox{ReceiverID: &owner.ID})
	require.NoError(t, err)
	require.Len(t, inboxes, 1)
	staleName := fmt.Sprintf("users/%s/notifications/%d", owner.Username, inboxes[0].ID)

	resp, err := ts.Service.BatchArchiveUserNotifications(ownerCtx, &apipb.BatchArchiveUserNotificationsRequest{
		Parent: fmt.Sprintf("users/%s", owner.Username),
		Target: &apipb.BatchArchiveUserNotificationsRequest_Names{
			Names: &apipb.BatchArchiveUserNotificationsNames{Names: []string{staleName}},
		},
	})
	require.Equal(t, codes.NotFound, status.Code(err))
	require.Nil(t, resp)

	// all_unread silently skips the inaccessible notification.
	allResp, err := ts.Service.BatchArchiveUserNotifications(ownerCtx, &apipb.BatchArchiveUserNotificationsRequest{
		Parent: fmt.Sprintf("users/%s", owner.Username),
		Target: &apipb.BatchArchiveUserNotificationsRequest_AllUnread{AllUnread: true},
	})
	require.NoError(t, err)
	require.Equal(t, int32(0), allResp.ArchivedCount)
}

func TestBatchArchiveUserNotificationsRejectsWrongParent(t *testing.T) {
	ctx := context.Background()
	ts := NewTestService(t)
	defer ts.Cleanup()

	owner, err := ts.CreateRegularUser(ctx, "batch-parent-owner")
	require.NoError(t, err)
	ownerCtx := ts.CreateUserContext(ctx, owner.ID)
	other, err := ts.CreateRegularUser(ctx, "batch-parent-other")
	require.NoError(t, err)

	_, err = ts.Service.BatchArchiveUserNotifications(ownerCtx, &apipb.BatchArchiveUserNotificationsRequest{
		Parent: fmt.Sprintf("users/%s", other.Username),
		Target: &apipb.BatchArchiveUserNotificationsRequest_AllUnread{AllUnread: true},
	})
	require.Equal(t, codes.PermissionDenied, status.Code(err))
}

func TestBatchArchiveUserNotificationsRequiresTarget(t *testing.T) {
	ctx := context.Background()
	ts := NewTestService(t)
	defer ts.Cleanup()

	owner, err := ts.CreateRegularUser(ctx, "batch-target-owner")
	require.NoError(t, err)
	ownerCtx := ts.CreateUserContext(ctx, owner.ID)

	_, err = ts.Service.BatchArchiveUserNotifications(ownerCtx, &apipb.BatchArchiveUserNotificationsRequest{
		Parent: fmt.Sprintf("users/%s", owner.Username),
	})
	require.Equal(t, codes.InvalidArgument, status.Code(err))

	_, err = ts.Service.BatchArchiveUserNotifications(ownerCtx, &apipb.BatchArchiveUserNotificationsRequest{
		Parent: fmt.Sprintf("users/%s", owner.Username),
		Target: &apipb.BatchArchiveUserNotificationsRequest_Names{
			Names: &apipb.BatchArchiveUserNotificationsNames{Names: nil},
		},
	})
	require.Equal(t, codes.InvalidArgument, status.Code(err))
}

func TestBatchArchiveUserNotificationsUnauthenticated(t *testing.T) {
	ctx := context.Background()
	ts := NewTestService(t)
	defer ts.Cleanup()

	owner, err := ts.CreateRegularUser(ctx, "batch-anon-owner")
	require.NoError(t, err)

	_, err = ts.Service.BatchArchiveUserNotifications(ctx, &apipb.BatchArchiveUserNotificationsRequest{
		Parent: fmt.Sprintf("users/%s", owner.Username),
		Target: &apipb.BatchArchiveUserNotificationsRequest_AllUnread{AllUnread: true},
	})
	require.Equal(t, codes.Unauthenticated, status.Code(err))
}

func TestBatchArchiveUserNotificationsAllUnreadScopedToOwner(t *testing.T) {
	ctx := context.Background()
	ts := NewTestService(t)
	defer ts.Cleanup()

	owner, err := ts.CreateRegularUser(ctx, "batch-scope-owner")
	require.NoError(t, err)
	ownerCtx := ts.CreateUserContext(ctx, owner.ID)
	other, err := ts.CreateRegularUser(ctx, "batch-scope-other")
	require.NoError(t, err)
	otherCtx := ts.CreateUserContext(ctx, other.ID)
	commenter, err := ts.CreateRegularUser(ctx, "batch-scope-commenter")
	require.NoError(t, err)

	createCommentNotification(ctx, t, ts, owner, commenter, "owner")
	createCommentNotification(ctx, t, ts, other, commenter, "other")

	resp, err := ts.Service.BatchArchiveUserNotifications(ownerCtx, &apipb.BatchArchiveUserNotificationsRequest{
		Parent: fmt.Sprintf("users/%s", owner.Username),
		Target: &apipb.BatchArchiveUserNotificationsRequest_AllUnread{AllUnread: true},
	})
	require.NoError(t, err)
	require.Equal(t, int32(1), resp.ArchivedCount)

	// The other user's notification must be untouched.
	otherAfter := listNotificationNames(otherCtx, t, ts, other)
	require.Len(t, otherAfter, 1)
	require.Equal(t, apipb.UserNotification_UNREAD, otherAfter[0].Status)
}

// TestBatchArchiveUserNotificationsConcurrentInsert verifies that a
// notification arriving while an all-unread archive is running either appears
// in the archived set or stays unread, and never gets lost or double-counted.
func TestBatchArchiveUserNotificationsConcurrentInsert(t *testing.T) {
	ctx := context.Background()
	ts := NewTestService(t)
	defer ts.Cleanup()

	owner, err := ts.CreateRegularUser(ctx, "batch-concurrent-owner")
	require.NoError(t, err)
	ownerCtx := ts.CreateUserContext(ctx, owner.ID)
	commenter, err := ts.CreateRegularUser(ctx, "batch-concurrent-commenter")
	require.NoError(t, err)

	for _, label := range []string{"seed-1", "seed-2", "seed-3"} {
		createCommentNotification(ctx, t, ts, owner, commenter, label)
	}
	before := listNotificationNames(ownerCtx, t, ts, owner)
	require.Len(t, before, 3)

	var wg sync.WaitGroup
	var archiveResp *apipb.BatchArchiveUserNotificationsResponse
	var archiveErr error
	wg.Go(func() {
		archiveResp, archiveErr = ts.Service.BatchArchiveUserNotifications(ownerCtx, &apipb.BatchArchiveUserNotificationsRequest{
			Parent: fmt.Sprintf("users/%s", owner.Username),
			Target: &apipb.BatchArchiveUserNotificationsRequest_AllUnread{AllUnread: true},
		})
	})
	wg.Go(func() {
		createCommentNotification(ctx, t, ts, owner, commenter, "concurrent")
	})
	wg.Wait()
	require.NoError(t, archiveErr)

	after := listNotificationNames(ownerCtx, t, ts, owner)
	require.Len(t, after, 4)
	archived := 0
	unread := 0
	for _, notification := range after {
		switch notification.Status {
		case apipb.UserNotification_ARCHIVED:
			archived++
		case apipb.UserNotification_UNREAD:
			unread++
		default:
			t.Fatalf("unexpected notification status: %v", notification.Status)
		}
	}
	// The three seeds are always archived; the concurrent notification is
	// either included (4 archived) or arrives afterwards (1 unread).
	require.Equal(t, 4, archived+unread, "every notification is either archived or unread")
	require.GreaterOrEqual(t, archived, 3)
	require.LessOrEqual(t, unread, 1)
	require.Equal(t, int32(archived), archiveResp.ArchivedCount, "the reported count matches rows actually changed")

	// A follow-up archive drains anything the race left unread.
	drain, err := ts.Service.BatchArchiveUserNotifications(ownerCtx, &apipb.BatchArchiveUserNotificationsRequest{
		Parent: fmt.Sprintf("users/%s", owner.Username),
		Target: &apipb.BatchArchiveUserNotificationsRequest_AllUnread{AllUnread: true},
	})
	require.NoError(t, err)
	require.Equal(t, int32(unread), drain.ArchivedCount)
	final := listNotificationNames(ownerCtx, t, ts, owner)
	for _, notification := range final {
		require.Equal(t, apipb.UserNotification_ARCHIVED, notification.Status)
	}
}

func lastNotificationID(name string) string {
	parts := strings.Split(name, "/")
	return parts[len(parts)-1]
}
